package guard

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/GottZ/ctx/internal/blocktype"
	"github.com/GottZ/ctx/internal/embedmigration"
	"github.com/GottZ/ctx/internal/pgxdb"
	"github.com/GottZ/ctx/internal/store"
)

// The database side of the verdict pass (guard.verdict=llm): which blocks wait,
// which candidates and references each pair is judged with, and how a verdict
// is written. The pass reads without a lock and calls the model outside any
// transaction (the model never sits in a write path); ApplyVerdict then
// re-reads the block under its lock and writes only when the block still
// waits with the content the verdict was given on.

// The verdict codes, ASCII on purpose: they name the write-log decision
// ("verdict_" + code, VARCHAR(20)) and the metadata, which clients read.
const (
	VerdictSame      = "same"      // N and C carry the same essential information
	VerdictContained = "contained" // N adds nothing essential; C holds it and more
	VerdictUpdate    = "update"    // N is the newer or fuller version of C
	VerdictOverlap   = "overlap"   // same subject, each holds something the other lacks
	VerdictConflict  = "conflict"  // same subject, an essential statement contradicts
	VerdictDistinct  = "distinct"  // independent content
	VerdictUnsure    = "unsure"    // the two orders disagree: keep both
)

// The actions a pair verdict takes.
const (
	VerdictActionArchive = "archive" // N archived, guard_matched_id = C
	VerdictActionLink    = "link"    // pinned topical link N→C carrying the verdict
	VerdictActionNone    = "none"
)

// VerdictSource tells how a pair was judged.
const (
	VerdictSourceLLM      = "llm"
	VerdictSourceShortcut = "shortcut"
)

// VerdictDetailNotAsked is the key of a pair's detail that says why no model
// was asked about the pair: its prompt does not fit its budget (#733). Such a
// pair is in the plan and in the audit, unsure and without an action, but
// nothing judged it (PairVerdict.NotAsked).
const VerdictDetailNotAsked = "not_asked"

// VerdictNotArchivedSupersedes is the not_archived of a pair whose verdict would
// archive a block that replaces another by a supersedes link.
const VerdictNotArchivedSupersedes = "supersedes"

// VerdictNotArchivedKept is the not_archived of a pair whose verdict would
// archive a block a person kept (issue #481).
const VerdictNotArchivedKept = "kept"

// VerdictBlock is one side of a verdict pair: the block and the references the
// verdict reads (GUARD-LLM.md §1: type, category, tags, time, origin, links,
// neighbours — what a person would need to look up to tell the pair apart).
type VerdictBlock struct {
	ID           string
	Scope        string
	TypeName     string
	Category     string
	Title        string
	Content      string
	ContentHash  string
	Sensitivity  string
	Tags         []string
	CreatedAt    time.Time
	UpdatedAt    time.Time
	SupersededBy string
	Origin       VerdictOrigin
	Links        []VerdictLink
	// Neighbours are the nearest other blocks of the candidate circle (titles
	// and dates only), the series a pair may belong to.
	Neighbours []VerdictNeighbour
	// Similarity is the cosine to the checked block (candidates only).
	Similarity float64
	// Kept says that a person kept the block (guard_resolution "keep"): it
	// waits because its text was written since, and no verdict archives it
	// (ApplyVerdict reads it again under its lock). The prompt does not show
	// it, so it is not among the builder's inputs the call archive keeps.
	Kept bool `json:"-"`
	// Tries is how often a verdict on the block has been put off, counted
	// attempts and uncounted waits together (DeferVerdict), but for the waits
	// for a window (AwaitVerdictWindow), which the pick orders by as well. Not
	// shown and not archived, like Kept.
	Tries int `json:"-"`
}

// VerdictOrigin is the provenance part of a block's metadata.
type VerdictOrigin struct {
	Source, Kind, Platform, EvidenceDate, Session, Part, Parts string
}

// VerdictLink is one dream or structural link of a block.
type VerdictLink struct {
	Out          bool
	Relationship string
	OtherID      string
	OtherTitle   string
	OtherCreated time.Time
	// OtherSensitivity is the linked block's, whose title the prompt shows.
	OtherSensitivity string
	At               time.Time
}

// VerdictNeighbour is a near block of the candidate circle.
type VerdictNeighbour struct {
	ID          string
	Scope       string
	Title       string
	Sensitivity string
	CreatedAt   time.Time
	Similarity  float64
}

// verdictLinksShown is how many links per block the verdict reads (the most
// recent): the measured prompt showed eight.
const verdictLinksShown = 8

// verdictPendingSQL picks the blocks that wait for a verdict ($1 scopes, $2 the
// checked types, $3 limit): flagged by the batch, not archived, a current
// vector, not left to a person (store.GuardVerdictPersonSQL), not inside a
// retry pause, and below VerdictAttemptsMax attempts. A block a person kept is
// picked after the batch when the batch has yet to check its text
// (guardPendingIndexWhere; it is flagged already from the text before): the
// verdict can leave it needs_review, and the batch's check would then drop
// that verdict and put the same text up for a second one.
//
// They are two groups. The fresh ones no pass has tried yet, oldest flag
// first; and the deferred ones, whose pause has ended, fewest tries first —
// counted attempts and uncounted waits together (DeferVerdict) — then oldest
// flag. A pick holds a share for each: verdictDeferredShare of the limit for
// the deferred, the rest for the fresh. A share binds only while both groups
// compete for it: what one group leaves of its share goes to the other, so a
// pick is full whenever enough blocks wait. From a batch of two on, a steady
// inflow of fresh blocks therefore never keeps a due deferred block from its
// next try — a pass finishes its pick (issue #673: the scheduler waits for
// a gap before a block, it does not cut the pass); a pick of one holds no
// share and takes a fresh block first. In one order — fewest tries
// first, as before #645's follow-up — every fresh block went before every
// deferred one: with a steady inflow of a batch of fresh blocks a deferred
// block whose pause had long ended was never picked again, during a mass
// import for days (review of #642, follow-up of #645).
//
// The fresh come first in the answer, the deferred after them: a block that
// keeps being deferred never heads a pick, it stays bound to its pause and
// inside its share (review F3 of the C1–C6 wave). The flag time is
// guard_checked_at (FlaggedSQL's reading; a text that is no timestamp sorts
// first). Each order ends at the id: the flag time is cut to the second and a
// batch store gives its blocks one created_at, so blocks tie, and without a
// last key the pick of unchanged data differed between calls once the
// statement's plan changed (review of #675). idx_guard_status (guard_status <> 'active') carries the status
// test, once per group: each group is a top-$3 sort of its own, so the
// statement reads the waiting blocks twice and holds no more than twice the
// limit, whatever their number. Measured on 100 000 waiting blocks of one
// scope (40 000 of them deferred and due), in a test container: about 235 ms
// a pick, against about 170 ms for the one order it replaces; a pass picks
// once.
var verdictPendingSQL = verdictPendingQuery("")

// verdictPendingModelSQL is verdictPendingSQL of a pass bound to a serving
// model ($4 its labels, issue #651 point 1): only blocks whose vector is of
// that model (or a proven alias) wait for its verdict — their candidates are
// read in its space.
var verdictPendingModelSQL = verdictPendingQuery(" AND embed_model = ANY($4::text[])")

// verdictDeferredShare is the part of a verdict pick held for the deferred
// blocks whose pause has ended, while fresh blocks compete for the pick: one
// in verdictDeferredShare of the limit, at least one from a limit of two on.
// A pick of one has no share to hold and takes a fresh block first.
const verdictDeferredShare = 4

// verdictPendingQuery is verdictPendingSQL with cond (code-owned SQL) after
// the vector conditions.
func verdictPendingQuery(cond string) string {
	tries := `(` + store.GuardVerdictAttemptsSQL("metadata") + ` + ` + store.GuardVerdictWaitsSQL("metadata") + `)`
	// One group of the waiting blocks: its top $3 in its own order (a top-N
	// sort, bounded by the limit whatever the number of waiting blocks),
	// numbered in that order.
	group := func(deferred bool) string {
		op, order := `=`, `flagged NULLS FIRST, created_at, id`
		if deferred {
			op, order = `>`, `tries, flagged NULLS FIRST, created_at, id`
		}
		return `(SELECT t.id, ` + strconv.FormatBool(deferred) + ` AS deferred, row_number() OVER (ORDER BY ` + order + `) AS rn
		   FROM (SELECT id, created_at, ` + tries + ` AS tries,
		                CASE WHEN pg_input_is_valid(metadata->>'guard_checked_at', 'timestamptz')
		                     THEN (metadata->>'guard_checked_at')::timestamptz END AS flagged
		           FROM context_blocks
		          WHERE guard_status = 'needs_review'
		            AND NOT is_archived
		            AND embedding IS NOT NULL AND NOT embedding_stale` + cond + `
		            AND scope = ANY($1::text[])
		            AND type_name = ANY($2::text[])
		            AND NOT ` + store.GuardVerdictPersonSQL("metadata") + `
		            AND NOT (metadata->>'guard_resolution' IS NOT DISTINCT FROM 'keep' AND ` + guardPendingIndexWhere + `)
		            AND (CASE WHEN pg_input_is_valid(metadata->>'guard_verdict_retry_at', 'timestamptz')
		                      THEN (metadata->>'guard_verdict_retry_at')::timestamptz <= now() ELSE true END)
		            AND NOT (` + store.GuardVerdictExhaustedSQL("metadata") + `)
		            AND ` + tries + ` ` + op + ` 0
		          ORDER BY ` + order + `
		          LIMIT $3::int) t)`
	}
	return `WITH share AS (SELECT CASE WHEN $3::int >= 2 THEN greatest($3::int / ` + strconv.Itoa(verdictDeferredShare) + `, 1) ELSE 0 END AS deferred)
	SELECT p.id::text
	  FROM (SELECT g.id, g.deferred, g.rn
	          FROM (` + group(false) + ` UNION ALL ` + group(true) + `) g, share
	         ORDER BY g.rn > CASE WHEN g.deferred THEN share.deferred ELSE $3::int - share.deferred END,
	                  g.deferred, g.rn
	         LIMIT $3::int) p
	 ORDER BY p.deferred, p.rn`
}

// PickVerdictPending returns the ids of up to limit blocks within scopes that
// wait for a verdict, of the types set checks. Empty scopes pick nothing
// (fail-closed). On a set bound to a serving model (BindServing) only blocks
// whose vector is of that model wait (issue #651, point 1).
func PickVerdictPending(ctx context.Context, q pgxdb.Querier, scopes []string, set *blocktype.Set, limit int) ([]string, error) {
	checkTypes := set.GuardCheckTypes()
	if len(scopes) == 0 || len(checkTypes) == 0 || limit <= 0 {
		return nil, nil
	}
	stmt, args := verdictPendingSQL, []any{scopes, checkTypes, limit}
	if labels := set.GuardServingLabels(); labels != nil {
		stmt, args = verdictPendingModelSQL, append(args, labels)
	}
	rows, err := q.Query(ctx, stmt, args...)
	if err != nil {
		return nil, fmt.Errorf("guard: verdict pick: %w", err)
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, fmt.Errorf("guard: verdict pick: %w", err)
	}
	return ids, nil
}

// verdictBlocksSQL loads blocks with their references in one statement.
var verdictBlocksSQL = `SELECT b.id::text, b.scope, b.type_name, b.category, b.title, b.content, b.content_hash,
	       COALESCE(b.sensitivity, ''), COALESCE(b.tags, '{}'), b.created_at, b.updated_at, COALESCE(b.superseded_by::text, ''),
	       COALESCE(b.metadata->>'source', ''), COALESCE(b.metadata->>'source_kind', ''), COALESCE(b.metadata->>'platform', ''),
	       COALESCE(b.metadata->>'evidence_date', ''), COALESCE(b.metadata->>'root_session_id', ''),
	       COALESCE(b.metadata->>'part', ''), COALESCE(b.metadata->>'parts', ''),
	       b.metadata->>'guard_resolution' IS NOT DISTINCT FROM 'keep', ` + store.GuardVerdictAttemptsSQL("b.metadata") + ` + greatest(` + store.GuardVerdictWaitsSQL("b.metadata") + ` - ` + store.GuardVerdictWindowWaitsSQL("b.metadata") + `, 0),
	       COALESCE((SELECT json_agg(l ORDER BY l.at DESC) FROM (
	           SELECT dl.source_block_id = b.id AS out, dl.relationship AS rel,
	                  CASE WHEN dl.source_block_id = b.id THEN dl.target_block_id ELSE dl.source_block_id END::text AS other,
	                  o.title AS otitle, o.created_at AS ocreated, COALESCE(o.sensitivity, '') AS osens, dl.created_at AS at
	             FROM context_dream_links dl
	             JOIN context_blocks o ON o.id = CASE WHEN dl.source_block_id = b.id THEN dl.target_block_id ELSE dl.source_block_id END
	            WHERE (dl.source_block_id = b.id OR dl.target_block_id = b.id) AND o.scope = b.scope
	           UNION ALL
	           SELECT sl.source_block_id = b.id, sl.link_class,
	                  CASE WHEN sl.source_block_id = b.id THEN sl.target_block_id ELSE sl.source_block_id END::text,
	                  o.title, o.created_at, COALESCE(o.sensitivity, ''), sl.created_at
	             FROM context_structural_links sl
	             JOIN context_blocks o ON o.id = CASE WHEN sl.source_block_id = b.id THEN sl.target_block_id ELSE sl.source_block_id END
	            WHERE (sl.source_block_id = b.id OR sl.target_block_id = b.id) AND o.scope = b.scope
	           ORDER BY at DESC LIMIT ` + strconv.Itoa(verdictLinksShown) + `) l), '[]'::json)
	  FROM context_blocks b
	 WHERE b.id = ANY($1::uuid[])`

// LoadVerdictBlocks reads blocks and their references by id. Links are read
// within the block's own scope only (dream and structural links never cross
// a scope; the filter keeps it so if one ever did).
func LoadVerdictBlocks(ctx context.Context, q pgxdb.Querier, ids []string) (map[string]*VerdictBlock, error) {
	out := make(map[string]*VerdictBlock, len(ids))
	if len(ids) == 0 {
		return out, nil
	}
	rows, err := q.Query(ctx, verdictBlocksSQL, ids)
	if err != nil {
		return nil, fmt.Errorf("guard: verdict blocks: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var (
			b     VerdictBlock
			links []byte
		)
		if err := rows.Scan(&b.ID, &b.Scope, &b.TypeName, &b.Category, &b.Title, &b.Content, &b.ContentHash,
			&b.Sensitivity, &b.Tags, &b.CreatedAt, &b.UpdatedAt, &b.SupersededBy,
			&b.Origin.Source, &b.Origin.Kind, &b.Origin.Platform, &b.Origin.EvidenceDate, &b.Origin.Session,
			&b.Origin.Part, &b.Origin.Parts, &b.Kept, &b.Tries, &links); err != nil {
			return nil, fmt.Errorf("guard: verdict blocks scan: %w", err)
		}
		var raw []struct {
			Out      bool      `json:"out"`
			Rel      string    `json:"rel"`
			Other    string    `json:"other"`
			OTitle   string    `json:"otitle"`
			OCreated time.Time `json:"ocreated"`
			OSens    string    `json:"osens"`
			At       time.Time `json:"at"`
		}
		if err := json.Unmarshal(links, &raw); err != nil {
			return nil, fmt.Errorf("guard: verdict links: %w", err)
		}
		for _, l := range raw {
			b.Links = append(b.Links, VerdictLink{Out: l.Out, Relationship: l.Rel, OtherID: l.Other,
				OtherTitle: l.OTitle, OtherCreated: l.OCreated, OtherSensitivity: l.OSens, At: l.At})
		}
		out[b.ID] = &b
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("guard: verdict blocks: %w", err)
	}
	return out, nil
}

// verdictNeighboursSQL is ctx_guard_check's candidate query as a top-n list
// ($1 the block's vector as text, $2 its id, $3 its scope, $4 the candidate
// types, $5 same scope only, $6 n): not archived, a current vector, no chunk,
// a candidate type, the own scope or a scope of the own tenant
// (migration 156) — the verdict never sees a block of another tenant.
var verdictNeighboursSQL = verdictNeighboursQuery("")

// verdictNeighboursModelSQL is verdictNeighboursSQL among the blocks of one
// embedding model ($7 its labels, issue #651 point 1).
var verdictNeighboursModelSQL = verdictNeighboursQuery("\n\t   AND c.embed_model = ANY($7::text[])")

// verdictNeighboursQuery is verdictNeighboursSQL with cond (code-owned SQL)
// after the vector conditions.
func verdictNeighboursQuery(cond string) string {
	return `SELECT c.id::text, c.scope, c.title, COALESCE(c.sensitivity, ''), c.created_at,
	       round((1 - (c.embedding::halfvec(1024) <=> $1::vector(1024)::halfvec(1024)))::numeric, 4)::float8
	  FROM context_blocks c
	 WHERE c.id != $2::uuid
	   AND NOT c.is_archived
	   AND c.embedding IS NOT NULL
	   AND NOT c.embedding_stale` + cond + `
	   AND c.lifecycle_state != 'chunk'
	   AND c.type_name = ANY($4::text[])
	   AND (NOT $5::boolean OR c.scope = $3)
	   AND (c.scope = $3 OR c.scope IN (
	         SELECT ts2.scope FROM context_tenant_scopes ts2
	          WHERE ts2.tenant_id = (SELECT ts.tenant_id FROM context_tenant_scopes ts WHERE ts.scope = $3)))
	 ORDER BY c.embedding::halfvec(1024) <=> $1::vector(1024)::halfvec(1024)
	 LIMIT $6`
}

// verdictCandidatesSQL is the verdict's candidate query ($1 the block's
// vector as text, $2 its id, $3 its scope, $4 the candidate types, $5 the
// ids no candidate may be — N's supersedes family —, $6 n, $7 the type's
// review threshold): the n nearest blocks that may be judged against N —
// in N's own scope, a candidate type, not archived, no chunk, a current
// vector, not in the family and not counting as replaced
// (store.SupersededSQL) — and of those, the ones at or above the threshold.
// The threshold and the order read the full cosine; the row carries it
// rounded to four decimals, the value the block's metadata and the audit row
// record (issue #764, point 7: rounded before the comparison, a cosine of
// 0.93497 passed a threshold of 0.935, and one of 0.93453 missed a threshold
// of 0.93452). The threshold is the one the batch compares with, a real read
// as its decimal, six significant digits (migration 207): a finer one stood
// between the two, and a cosine there was "clean" in the batch and a candidate
// here. A vector without length has no cosine: NaN, which sorts above every
// number and passes every threshold, is no candidate, as in the batch
// (guardCheckSourceExact).
// The eligibility is part of the nearest-neighbour statement, before its
// LIMIT (review of #641: filtered after the limit of the neighbour query, a
// circle of replaced or foreign-scope neighbours left N "clean" without a
// verdict although an eligible candidate above the threshold stood behind
// them). With hnsw.iterative_scan the index keeps scanning past ineligible
// rows until n eligible ones are found (up to hnsw.max_scan_tuples); the
// threshold is applied outside the LIMIT, so the scan stops at n eligible
// rows instead of searching for rows above it. The index scan follows the
// HNSW graph, which does not reach every block: measured with C (cosine 0.95)
// behind 1 000 nearer blocks of another scope, no setting of the scan found
// C. For a scope of at most guard.exact_max_candidates live blocks the
// statement therefore runs exactly (verdictCandidatesExactSQL, the distance
// order no index serves), as the guard batch does for a small circle.
var verdictCandidatesSQL = verdictCandidatesQuery("context_blocks", `c.embedding::halfvec(1024) <=> $1::vector(1024)::halfvec(1024)`, "")

// verdictCandidatesExactSQL is verdictCandidatesSQL computed exactly: "+ 0"
// keeps every index from serving the order (guardCheckSourceExact's device).
var verdictCandidatesExactSQL = verdictCandidatesQuery("context_blocks", `(c.embedding::halfvec(1024) <=> $1::vector(1024)::halfvec(1024)) + 0`, "")

// verdictCandidatesModelSQL and verdictCandidatesExactModelSQL are the two
// among the blocks of one embedding model ($8 its labels, issue #651 point
// 1).
var (
	verdictCandidatesModelSQL      = verdictCandidatesQuery("context_blocks", `c.embedding::halfvec(1024) <=> $1::vector(1024)::halfvec(1024)`, verdictModelCond)
	verdictCandidatesExactModelSQL = verdictCandidatesQuery("context_blocks", `(c.embedding::halfvec(1024) <=> $1::vector(1024)::halfvec(1024)) + 0`, verdictModelCond)
)

// verdictModelCond is the candidates' condition of a pass bound to a model.
const verdictModelCond = "\n\t   AND c.embed_model = ANY($8::text[])"

// verdictCandidatesAmongSQL and verdictCandidatesAmongModelSQL are the exact
// statement among the blocks named by the last parameter: the index's answer
// and the second source's candidates (secondsource.go, issue #783).
var (
	verdictCandidatesAmongSQL      = verdictCandidatesQuery(amongSQL("$8"), `(c.embedding::halfvec(1024) <=> $1::vector(1024)::halfvec(1024)) + 0`, "")
	verdictCandidatesAmongModelSQL = verdictCandidatesQuery(amongSQL("$9"), `(c.embedding::halfvec(1024) <=> $1::vector(1024)::halfvec(1024)) + 0`, verdictModelCond)
)

// verdictScopeLiveSQL counts the live blocks of a scope from the block
// counters (migration 170): the size of the verdict's candidate circle.
var verdictScopeLiveSQL = `SELECT COALESCE(sum(k.n), 0)::bigint FROM ` + store.BlockCountRowsSQL + ` k WHERE NOT k.is_archived AND k.scope = $1`

// verdictCandidatesQuery is the statement over the candidates of from
// (context_blocks, or the named ones of amongSQL) in order, with cond after
// the vector conditions; all three are code-owned SQL.
func verdictCandidatesQuery(from, order, cond string) string {
	return `SELECT x.id, x.scope, x.title, x.sensitivity, x.created_at, round(x.sim::numeric, 4)::float8 FROM (
	SELECT c.id::text AS id, c.scope, c.title, COALESCE(c.sensitivity, '') AS sensitivity, c.created_at,
	       1 - (c.embedding::halfvec(1024) <=> $1::vector(1024)::halfvec(1024)) AS sim
	  FROM ` + from + ` c
	 WHERE c.id != $2::uuid
	   AND c.scope = $3
	   AND NOT c.is_archived
	   AND c.embedding IS NOT NULL
	   AND NOT c.embedding_stale` + cond + `
	   AND c.lifecycle_state != 'chunk'
	   AND c.type_name = ANY($4::text[])
	   AND c.id <> ALL($5::uuid[])
	   AND NOT ` + store.SupersededSQL("c") + `
	 ORDER BY ` + order + `
	 LIMIT $6) x
	WHERE x.sim >= $7::float8::real::numeric::float8 AND x.sim <> 'NaN'::float8
	ORDER BY x.sim DESC`
}

// VerdictCandidates returns the candidates block id is judged against
// (verdictCandidatesSQL): up to n, most similar first, each at or above
// floor, in a read-only transaction of its own — exactly when N's scope has
// at most exactMax live blocks, else through the HNSW index with the guard's
// search window (efSearch), the iterative scan and the index plan the batch
// pins (guardIndexPlanOn), together with the candidates of the second source
// (secondsource.go, bounded by exactMax), as the batch's check: a block the
// batch flagged for a neighbour the graph misses would otherwise reach the
// verdict without it and be written clean.
func VerdictCandidates(ctx context.Context, pool pgxdb.Beginner, set *blocktype.Set, id string, n, efSearch, exactMax int, floor float64, exclude []string) ([]VerdictNeighbour, error) {
	if exclude == nil {
		exclude = []string{}
	}
	labels := set.GuardServingLabels()
	return verdictNearest(ctx, pool, "guard: verdict candidates", id, set.GuardServingModel(), labels, efSearch, func(tx pgx.Tx, vec, scope, _ string) ([]VerdictNeighbour, error) {
		var live int64
		if err := tx.QueryRow(ctx, verdictScopeLiveSQL, scope).Scan(&live); err != nil {
			return nil, err
		}
		stmt, exactStmt, amongStmt := verdictCandidatesSQL, verdictCandidatesExactSQL, verdictCandidatesAmongSQL
		args := []any{vec, id, scope, set.GuardCandidateTypes(), exclude, n, floor}
		if labels != nil {
			stmt, exactStmt, amongStmt = verdictCandidatesModelSQL, verdictCandidatesExactModelSQL, verdictCandidatesAmongModelSQL
			args = append(args, labels)
		}
		if live <= int64(exactMax) {
			if _, err := tx.Exec(ctx, guardIndexPlanOff); err != nil {
				return nil, err
			}
			return collectNeighbours(tx.Query(ctx, exactStmt, args...))
		}
		found, err := collectNeighbours(tx.Query(ctx, stmt, args...))
		if err != nil {
			return nil, err
		}
		if _, err := tx.Exec(ctx, guardIndexPlanOff); err != nil {
			return nil, err
		}
		ids, err := secondSourceIDs(ctx, tx, id, set.GuardCandidateTypes(), true, exactMax)
		if err != nil {
			return nil, err
		}
		known := len(found)
		for _, f := range found {
			if !slices.Contains(ids, f.ID) {
				ids = append(ids, f.ID)
			}
		}
		if len(ids) == known {
			return found, nil // the second source names no other block
		}
		return collectNeighbours(tx.Query(ctx, amongStmt, append(args, ids)...))
	})
}

// collectNeighbours reads the rows of a verdict's nearest-neighbour query.
func collectNeighbours(rows pgx.Rows, err error) ([]VerdictNeighbour, error) {
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (VerdictNeighbour, error) {
		var v VerdictNeighbour
		err := r.Scan(&v.ID, &v.Scope, &v.Title, &v.Sensitivity, &v.CreatedAt, &v.Similarity)
		return v, err
	})
}

// VerdictNeighbours returns the n nearest candidates of block id (its type's
// candidate policy), most similar first, read through the HNSW index in a
// read-only transaction of its own with the guard's search window
// (efSearch) and the index plan the batch pins (guardIndexPlanOn).
func VerdictNeighbours(ctx context.Context, pool pgxdb.Beginner, set *blocktype.Set, id string, n, efSearch int) ([]VerdictNeighbour, error) {
	labels := set.GuardServingLabels()
	return verdictNearest(ctx, pool, "guard: verdict neighbours", id, set.GuardServingModel(), labels, efSearch, func(tx pgx.Tx, vec, scope, typeName string) ([]VerdictNeighbour, error) {
		if labels != nil {
			return collectNeighbours(tx.Query(ctx, verdictNeighboursModelSQL, vec, id, scope, set.GuardCandidateTypes(), set.GuardSameScopeOnly(typeName), n, labels))
		}
		return collectNeighbours(tx.Query(ctx, verdictNeighboursSQL, vec, id, scope, set.GuardCandidateTypes(), set.GuardSameScopeOnly(typeName), n))
	})
}

// verdictNearest runs a nearest-neighbour query of block id (query, given
// the block's vector, scope and type) in a read-only transaction with the
// guard's search window, the iterative scan and the pinned index plan. With
// labels set (a pass bound to a serving model) the block's own vector must
// carry one of them: one of another model has no neighbours in its space,
// and the block is stale for this pass (ErrVerdictStale, issue #651 point 1).
// The serving model is read again after the block (whose read takes the lock
// a swap's renames wait for, held to the end of this transaction): when it is
// not model, the pass was bound before a swap, its floor and labels belong to
// the other space, and the block is stale too (points 6 and 12).
func verdictNearest(ctx context.Context, pool pgxdb.Beginner, at, id, model string, labels []string, efSearch int, query func(tx pgx.Tx, vec, scope, typeName string) ([]VerdictNeighbour, error)) ([]VerdictNeighbour, error) {
	var out []VerdictNeighbour
	err := pgxdb.WriteOpts(ctx, pool, pgx.TxOptions{IsoLevel: pgx.ReadCommitted, AccessMode: pgx.ReadOnly},
		pgxdb.At(at), func(tx pgx.Tx) error {
			var vec, scope, typeName, label string
			if err := tx.QueryRow(ctx, `SELECT embedding::text, scope, type_name, COALESCE(embed_model, '') FROM context_blocks WHERE id = $1::uuid AND embedding IS NOT NULL`, id).
				Scan(&vec, &scope, &typeName, &label); err != nil {
				if errors.Is(err, pgx.ErrNoRows) {
					return nil
				}
				return err
			}
			if err := servingUnmoved(ctx, tx, model); err != nil {
				return err
			}
			if labels != nil && !slices.Contains(labels, label) {
				return fmt.Errorf("%w: the block's vector is of %q, the pass is bound to %v", ErrVerdictStale, label, labels)
			}
			if _, err := tx.Exec(ctx, guardSearchSQL, strconv.Itoa(efSearch)); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, "SET LOCAL hnsw.iterative_scan = 'relaxed_order'; "+guardIndexPlanOn); err != nil {
				return err
			}
			var err error
			out, err = query(tx, vec, scope, typeName)
			return err
		})
	if err != nil {
		return nil, fmt.Errorf("%s: %w", at, err)
	}
	return out, nil
}

// PairVerdict is the verdict on one pair (N, candidate).
type PairVerdict struct {
	CandidateID string
	// Candidate is C as the verdict was given on it: ApplyVerdict writes only
	// while C still stands so (review H3).
	Candidate  VerdictState
	Similarity float64
	Verdict    string
	Action     string
	Source     string
	// Detail is the audit record of the pair: probabilities per order,
	// model, backend, prompt identity, shortcut kind, references shown.
	Detail map[string]any
}

// NotAsked reports whether neither the shortcut nor a model judged the pair:
// its prompt did not fit its budget (VerdictDetailNotAsked).
func (p PairVerdict) NotAsked() bool {
	_, ok := p.Detail[VerdictDetailNotAsked]
	return ok
}

// planNotAsked reports whether plan has pairs and none of them was judged
// (PairVerdict.NotAsked): ApplyVerdict then leaves the block to a person
// instead of writing it clean.
func planNotAsked(plan VerdictPlan) bool {
	return len(plan.Pairs) > 0 && !slices.ContainsFunc(plan.Pairs, func(p PairVerdict) bool { return !p.NotAsked() })
}

// VerdictState is the part of a block a verdict was given on: a write that
// finds the block otherwise is stale (ErrVerdictStale) and the block is
// judged again (review H3/M1 of #635). It is the text and where it stands —
// content, title, type, category, scope — not updated_at (review B6 of #635,
// round 2): a write of tags or metadata moves updated_at as well, and a
// block written that often made every verdict on it stale, a full model call
// each time and never a verdict. Whether N's information is in C is a
// question of the text; the references the prompt shows around it (tags,
// origin, links, neighbours) did not change a verdict measurably once the
// model thinks (GUARD-LLM.md §1.2), and the one reference that must hold at
// the write, a supersedes link from N, is read under the write's locks
// (ApplyVerdict).
type VerdictState struct {
	Scope, ContentHash, Title, TypeName, Category string
}

// State is b's VerdictState.
func (b *VerdictBlock) State() VerdictState {
	return VerdictState{Scope: b.Scope, ContentHash: b.ContentHash, Title: b.Title, TypeName: b.TypeName, Category: b.Category}
}

// VerdictPlan is what the pass decided for one waiting block.
type VerdictPlan struct {
	BlockID string
	// Block is N as the verdict was given on it.
	Block       VerdictState
	ContentHash string
	// Pairs are every judged candidate, most similar first.
	Pairs []PairVerdict
	// Archive is the index into Pairs of the pair that archives N, -1 for none.
	Archive int
	// Unasked says that N has candidates no pair stands for: the archive
	// settles N without them. A plan whose archive the write finds barred is
	// no verdict on N then, and N is read again.
	Unasked bool
	// Model is the serving model the pass was bound to when it read the
	// candidates (blocktype.Set.GuardServingModel; "" = none named).
	Model string
}

// servingUnmoved reads the serving model in tx and refuses with
// ErrVerdictStale when it is not model — the one a verdict pass was bound to
// ("" = none named): a swap or a naming moved the pointer since the binding,
// and what the pass read or decided belongs to the other space or the
// values of before (issue #651, points 6 and 12; issue #706). The caller has
// taken a lock on context_blocks first, which the swap's renames wait for,
// so the answer holds to its commit; a writer takes the lock its writes
// take (ApplyVerdict), which a naming's SHARE lock waits for as well. A
// reader's ACCESS SHARE (verdictNearest) does not hold a naming back: what
// it reads is a plan, and its write checks again.
func servingUnmoved(ctx context.Context, tx pgx.Tx, model string) error {
	now, err := embedmigration.ReadServingModel(ctx, tx)
	if err != nil {
		return fmt.Errorf("guard: verdict: serving model: %w", err)
	}
	if now != model {
		return fmt.Errorf("%w: the serving model is %q now, the pass was bound to %q", ErrVerdictStale, now, model)
	}
	return nil
}

// ErrVerdictStale: the block no longer waits with the content the verdict was
// given on (written, resolved by a person, archived) or another transaction
// holds it; nothing was written and the next pass looks again.
var ErrVerdictStale = errors.New("guard: verdict stale")

// verdictLockSQL re-reads the block under its lock: still waiting, the same
// text as judged (VerdictState), not left to a person
// (store.GuardVerdictPersonSQL). It answers whether a person kept the block
// (keptByPersonSQL), which then waits because its text was written since. SKIP
// LOCKED: the pass waits for no row.
var verdictLockSQL = `SELECT scope, type_name, metadata->>'guard_resolution' IS NOT DISTINCT FROM 'keep' FROM context_blocks
	WHERE id = $1::uuid AND content_hash = $2 AND NOT is_archived AND guard_status = 'needs_review'
	  AND NOT ` + store.GuardVerdictPersonSQL("metadata") + `
	  AND title = $3 AND type_name = $4 AND scope = $5 AND category = $6 AND NOT embedding_stale
	FOR NO KEY UPDATE SKIP LOCKED`

// verdictCandidateLockSQL re-reads a judged candidate under a share lock (a
// writer of C waits for the verdict's short transaction; one that holds C
// already makes the verdict stale): live, in N's scope, its text as judged
// (VerdictState). It answers whether C counts as replaced
// (store.SupersededSQL). The answer holds for the write: the share lock keeps
// a reconcile from setting superseded_by until the verdict commits (it locks
// C FOR NO KEY UPDATE); a plan that archives holds the scope's guess lock
// shared, so no dream batch adds or raises a supersedes link meanwhile, and
// the scope's supersedes lock shared, so no declaration or confirm runs
// (both hold it exclusively) — ApplyVerdict.
var verdictCandidateLockSQL = `SELECT ` + store.SupersededSQL("cb") + ` FROM context_blocks cb
	WHERE cb.id = $1::uuid AND NOT cb.is_archived AND cb.scope = $2
	  AND cb.content_hash = $3 AND cb.title = $4 AND cb.type_name = $5 AND cb.category = $6
	FOR SHARE OF cb SKIP LOCKED`

// verdictMetaSQL is the guard_verdict object a written verdict leaves on the
// block ($1 verdict, $2 action, $3 candidate or ”, $4 source, $5 detail). A
// write that names the candidate as guard_matched_id says guard_is_cross_scope
// false with it: a candidate is of the block's own scope (ApplyVerdict locks
// it there), and the batch's flag is about the match it replaces.
const verdictMetaSQL = `jsonb_build_object('verdict', $3::text, 'action', $4::text, 'candidate', $5::text,
	'source', $6::text, 'at', ` + flagStampSQL + `, 'pairs', $7::int) || $8::jsonb`

// ApplyVerdict writes plan in one short transaction. Lock order: the scope's
// supersedes lock — SHARED, or EXCLUSIVE when a pair of the plan links (below)
// — then context_blocks in ROW EXCLUSIVE mode, both waited for; every lock
// after the table lock without a wait: the block row (SKIP
// LOCKED: ErrVerdictStale when held, gone or changed), the judged candidates
// (FOR SHARE SKIP LOCKED), then by plan:
//   - archive: the guard batch's own claim (claimArchive — pair advisory locks,
//     supersedes guess lock and targets, all try-locks), the archive, the
//     reconcile of the block's supersedes targets; a flag-mode type (issue)
//     is flagged possible_duplicate instead, never archived. A block with an
//     outgoing supersedes link is never archived (review B4 of #635, round
//     2): it is the declared or found newer statement of another block, and
//     its archive would make that block current again. The link is read
//     after the claim's guess lock, under which no dream batch adds one, and
//     under the block's row lock, which a declaration from it waits for; the
//     pair is then kept, with the verdict and not_archived "supersedes" in
//     its record. Nor is N archived against a C that another block
//     supersedes (not_archived "candidate_superseded", review C1 of #635,
//     round 3), read with C's share lock. Nor is a block a person kept
//     (issue #481): it waits because its text was written since, and a plan
//     that would archive it puts it up for that person instead
//     (applyVerdictReview, not_archived "kept");
//   - otherwise: a pinned topical link N→C for each pair whose action is link
//     — same scope and both types dream-linkable, the candidate held by a
//     key-share lock taken without waiting (a candidate held otherwise loses
//     its link, never the verdict) — and status clean;
//   - but a plan none of whose pairs was judged (every pair not asked, its
//     prompt over its budget, planNotAsked) is no verdict: the block stays
//     needs_review for a person (applyVerdictNotAsked), never clean (review of
//     #743: not judged is not clean).
//
// The advisory locks of lockVerdictScope come first, then context_blocks in
// ROW EXCLUSIVE mode (guardBindLockSQL, the lock the writes take anyway,
// taken before the pointer is read): the only locks waited for. The table
// lock waits behind a holder of SHARE or stronger (a naming of the serving
// model, a swap's renames, a migration's CREATE INDEX) and behind a request
// for one queued before it; the verdict's first UPDATE waited for the same
// before issue #706, later and with the block's row held. A dream link
// batch holds the scope lock shared while it inserts link rows and then locks their
// targets for the reconcile; a verdict that held a candidate FOR SHARE and
// then inserted the same link row closed a cycle with it (40P01, review B8 of
// #635, round 2). A plan that links therefore takes the scope lock
// exclusively and waits, with nothing held, for the batches of the scope in
// flight; a plan that writes no link takes it shared, like the batches (an
// archive, move or declaration of the scope holds it exclusively and is
// waited for with nothing held).
//
// Every pair gets its context_write_log row (decision verdict_<code>), the
// block its guard_verdict object. A claim another transaction holds returns
// ErrVerdictStale with nothing written. archived reports whether N was
// archived (or, for a flag-mode type, flagged possible_duplicate) — false
// for a kept block, a barred archive included.
func ApplyVerdict(ctx context.Context, pool interface {
	pgxdb.Beginner
	pgxdb.Rower
}, set *blocktype.Set, plan VerdictPlan) (archived bool, err error) {
	if set == nil {
		return false, fmt.Errorf("guard: apply verdict: nil block-type policy set")
	}
	var scope string
	if err := pool.QueryRow(ctx, `SELECT scope FROM context_blocks WHERE id = $1::uuid`, plan.BlockID).Scan(&scope); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return false, ErrVerdictStale
		}
		return false, fmt.Errorf("guard: apply verdict: scope: %w", err)
	}
	err = pgxdb.Write(ctx, pool, pgxdb.Stages{Begin: "guard: verdict begin tx", Commit: "guard: verdict commit tx"}, func(tx pgx.Tx) error {
		plan := plan // a retried transaction decides afresh
		archived = false
		if err := lockVerdictScope(ctx, tx, scope, plan); err != nil {
			return err
		}
		// The lock the verdict's writes take, before the pointer is read
		// (servingUnmoved): a swap's renames and a naming of the serving
		// model (SHARE, issue #706) wait for this write from here on, and
		// one in progress is waited for here.
		if _, err := tx.Exec(ctx, guardBindLockSQL); err != nil {
			return fmt.Errorf("guard: apply verdict: lock context_blocks: %w", err)
		}
		var lockedScope, typeName string
		var kept bool
		b := plan.Block
		if err := tx.QueryRow(ctx, verdictLockSQL, plan.BlockID, plan.ContentHash, b.Title, b.TypeName, b.Scope, b.Category).
			Scan(&lockedScope, &typeName, &kept); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return ErrVerdictStale
			}
			return fmt.Errorf("guard: apply verdict: lock: %w", err)
		}
		if lockedScope != scope {
			return ErrVerdictStale // moved between the two reads: the next pass decides in its new scope
		}
		// The plan was made in the space of plan.Model; a swap or a naming
		// since makes it stale (issue #651, point 12; issue #706). Read after
		// the lock above, which both wait for.
		if err := servingUnmoved(ctx, tx, plan.Model); err != nil {
			return err
		}
		// Every judged candidate as it was judged, in N's scope (review H3).
		superseded := make([]bool, len(plan.Pairs))
		for i, p := range plan.Pairs {
			c := p.Candidate
			err := tx.QueryRow(ctx, verdictCandidateLockSQL, p.CandidateID, scope, c.ContentHash, c.Title, c.TypeName, c.Category).Scan(&superseded[i])
			if errors.Is(err, pgx.ErrNoRows) || (err == nil && c.Scope != scope) {
				return ErrVerdictStale
			}
			if err != nil {
				return fmt.Errorf("guard: apply verdict: candidate: %w", err)
			}
		}
		done, err := writeVerdict(ctx, tx, set, plan, scope, typeName, superseded, kept)
		if err != nil {
			return err
		}
		archived = done
		return nil
	})
	if err != nil {
		return false, err
	}
	return archived, nil
}

// writeVerdict is ApplyVerdict's write under its locks: superseded says of
// each pair's candidate whether it counts as replaced, kept whether a person
// kept N (verdictLockSQL).
func writeVerdict(ctx context.Context, tx pgx.Tx, set *blocktype.Set, plan VerdictPlan, scope, typeName string, superseded []bool, kept bool) (archived bool, err error) {
	// N is never archived against a C that counts as replaced (review C1
	// of #635, round 3; F1 of its follow-up: by the query's definition,
	// store.SupersededSQL, not the column alone): C "port 8080", D
	// replaces C with 9090, N says 8080 again — the same text as C, and
	// the only current statement of it. The pass judges no such
	// candidate; this covers a C replaced while the model was asked.
	if plan.Archive >= 0 && superseded[plan.Archive] {
		if plan.Unasked || kept && slices.ContainsFunc(plan.Pairs, PairVerdict.NotAsked) {
			// The archive, or the review, this C stood for left another
			// candidate unasked (dream.judgeCandidates). Without it N would
			// be clean beside that one: read N again.
			return false, ErrVerdictStale
		}
		plan = keepInstead(plan, "candidate_superseded")
	}
	review := -1 // the pair whose archive a person's keep bars
	if plan.Archive >= 0 && kept {
		review, plan = plan.Archive, keepInstead(plan, VerdictNotArchivedKept)
	}
	if plan.Archive >= 0 {
		if archived, err = applyVerdictArchive(ctx, tx, set, plan, typeName); err != nil {
			return false, err
		}
		if !archived && plan.Unasked {
			return false, ErrVerdictStale // the link came while the model was asked: the next pass judges the others too
		}
		if !archived {
			plan = keepInstead(plan, VerdictNotArchivedSupersedes)
		}
	}
	switch {
	case review >= 0:
		if err := applyVerdictReview(ctx, tx, set, plan, plan.Pairs[review], scope, typeName); err != nil {
			return false, err
		}
	case plan.Archive < 0:
		if err := applyVerdictKept(ctx, tx, set, plan, scope, typeName); err != nil {
			return false, err
		}
	}
	for _, p := range plan.Pairs {
		if err := writeVerdictAudit(ctx, tx, plan.BlockID, p); err != nil {
			return false, err
		}
	}
	return archived, nil
}

// lockVerdictScope takes ApplyVerdict's first locks, waiting with nothing
// held. A plan that archives first holds the scope's supersedes guesses
// shared (the order of a dream batch: guess lock, then scope lock): no
// supersedes link that hides C — written or raised by a dream guess —
// appears between the verdict's read of C and its commit (review F1 of the
// C1–C6 wave; the share lock on C covers superseded_by only). Then the
// scope's supersedes lock: exclusive for a plan that links, shared otherwise.
func lockVerdictScope(ctx context.Context, tx pgx.Tx, scope string, plan VerdictPlan) error {
	if plan.Archive >= 0 {
		if err := store.ShareSupersedesGuesses(ctx, tx, scope); err != nil {
			return err
		}
	}
	if planLinks(plan) {
		return store.LockSupersedesScope(ctx, tx, scope)
	}
	return store.ShareSupersedesScope(ctx, tx, scope)
}

// planLinks reports whether a pair of plan has the link action: written when N
// is kept, also when an archive is barred (keepInstead).
func planLinks(plan VerdictPlan) bool {
	for _, p := range plan.Pairs {
		if p.Action == VerdictActionLink {
			return true
		}
	}
	return false
}

// keepInstead is plan with its archive barred: the archiving pair keeps its
// verdict, takes no action and records why (detail not_archived), and the
// block is kept.
func keepInstead(plan VerdictPlan, why string) VerdictPlan {
	pairs := slices.Clone(plan.Pairs)
	p := pairs[plan.Archive]
	p.Detail = maps.Clone(p.Detail)
	if p.Detail == nil {
		p.Detail = map[string]any{}
	}
	p.Action, p.Detail["not_archived"] = VerdictActionNone, why
	pairs[plan.Archive] = p
	plan.Pairs, plan.Archive = pairs, -1
	return plan
}

// verdictSupersedesSourceSQL: the block is the source of a supersedes link.
const verdictSupersedesSourceSQL = `SELECT EXISTS (SELECT 1 FROM context_dream_links
	WHERE source_block_id = $1::uuid AND relationship = 'supersedes')`

// VerdictArchiveBarred reports whether a supersedes link from n bars its archive
// (applyVerdictArchive): n replaces another block. A block of a flag-mode type
// is flagged and not archived, so nothing bars it.
func VerdictArchiveBarred(ctx context.Context, q pgxdb.Rower, set *blocktype.Set, n *VerdictBlock) (barred bool, err error) {
	if set.GuardMode(n.TypeName) == blocktype.GuardModeFlag {
		return false, nil
	}
	if err := q.QueryRow(ctx, verdictSupersedesSourceSQL, n.ID).Scan(&barred); err != nil {
		return false, fmt.Errorf("guard: verdict: supersedes source: %w", err)
	}
	return barred, nil
}

// applyVerdictArchive archives N against the archiving pair's candidate.
// archived is false, with nothing written, when N is the source of a
// supersedes link (ApplyVerdict): the caller keeps it instead.
func applyVerdictArchive(ctx context.Context, tx pgx.Tx, set *blocktype.Set, plan VerdictPlan, typeName string) (archived bool, err error) {
	p := plan.Pairs[plan.Archive]
	detail, err := json.Marshal(verdictDetail(p))
	if err != nil {
		return false, fmt.Errorf("guard: verdict detail: %w", err)
	}
	if set.GuardMode(typeName) == blocktype.GuardModeFlag {
		_, err := tx.Exec(ctx, `UPDATE context_blocks SET guard_status = 'possible_duplicate',
			metadata = COALESCE(metadata, '{}'::jsonb) - `+store.GuardVerdictWaitKeysSQL+` || jsonb_build_object(
				'guard_status', 'possible_duplicate', 'guard_checked_at', `+flagStampSQL+`,
				'guard_similarity', $2::float8, 'guard_matched_id', $9::text, 'guard_is_cross_scope', false,
				'guard_verdict', `+verdictMetaSQL+`)
			WHERE id = $1::uuid`,
			plan.BlockID, p.Similarity, p.Verdict, p.Action, p.CandidateID, p.Source, len(plan.Pairs), detail, p.CandidateID)
		if err != nil {
			return false, fmt.Errorf("guard: verdict flag: %w", err)
		}
		return true, nil
	}
	matched := p.CandidateID
	targets, ok, failed := claimArchive(ctx, tx, plan.BlockID, &GuardResult{BlockID: plan.BlockID, MatchedID: &matched})
	if failed {
		return false, fmt.Errorf("guard: verdict archive claim failed")
	}
	if !ok {
		return false, ErrVerdictStale
	}
	var source bool
	if err := tx.QueryRow(ctx, verdictSupersedesSourceSQL, plan.BlockID).Scan(&source); err != nil {
		return false, fmt.Errorf("guard: verdict archive: supersedes source: %w", err)
	}
	if source {
		return false, nil
	}
	// The column says who archived it: archived_verdict, not the cosine's
	// archived_dup nor a person's (store.GuardStatusArchivedVerdict).
	if _, err := tx.Exec(ctx, `UPDATE context_blocks SET is_archived = true, guard_status = '`+store.GuardStatusArchivedVerdict+`',
			metadata = COALESCE(metadata, '{}'::jsonb) - `+store.GuardVerdictWaitKeysSQL+` || jsonb_build_object(
				'guard_status', 'near_duplicate', 'guard_checked_at', `+flagStampSQL+`,
				'guard_similarity', $2::float8, 'guard_matched_id', $9::text, 'guard_is_cross_scope', false,
				'guard_verdict', `+verdictMetaSQL+`),
			updated_at = now()
		WHERE id = $1::uuid`,
		plan.BlockID, p.Similarity, p.Verdict, p.Action, p.CandidateID, p.Source, len(plan.Pairs), detail, matched); err != nil {
		return false, fmt.Errorf("guard: verdict archive: %w", err)
	}
	if _, err := store.ReconcileSupersedesTargets(ctx, tx, targets, ""); err != nil {
		return false, fmt.Errorf("guard: verdict archive reconcile: %w", err)
	}
	return true, nil
}

// applyVerdictReview leaves N, which a person kept before its text changed,
// to a person: the pair p would archive it (issue #481). N stays needs_review
// with the batch's flag time, by which the review queue ages it, and carries
// p's verdict and candidate; with a verdict on its text no pass takes it
// again (store.GuardVerdictPersonSQL), until its text is written again. N
// stays live, so the links of the plan's other pairs are written, as for every
// barred archive.
func applyVerdictReview(ctx context.Context, tx pgx.Tx, set *blocktype.Set, plan VerdictPlan, p PairVerdict, scope, typeName string) error {
	for _, other := range plan.Pairs {
		if err := writeVerdictLink(ctx, tx, set, plan.BlockID, other, scope, typeName); err != nil {
			return err
		}
	}
	detail, err := json.Marshal(verdictDetail(p))
	if err != nil {
		return fmt.Errorf("guard: verdict detail: %w", err)
	}
	if _, err := tx.Exec(ctx, `UPDATE context_blocks SET
			metadata = COALESCE(metadata, '{}'::jsonb) - `+store.GuardVerdictWaitKeysSQL+` || jsonb_build_object(
				'guard_similarity', $2::float8, 'guard_matched_id', $5::text, 'guard_is_cross_scope', false,
				'guard_verdict', `+verdictMetaSQL+`)
		WHERE id = $1::uuid`,
		plan.BlockID, p.Similarity, p.Verdict, p.Action, p.CandidateID, p.Source, len(plan.Pairs), detail); err != nil {
		return fmt.Errorf("guard: verdict review: %w", err)
	}
	return nil
}

// verdictLinkSQL writes the verdict's link ($1 N, $2 C, $3 scope, $4 the
// confidence, $5 metadata): pinned, so a dream batch's replace sweep keeps
// it. A link the pair already has stays as it is when it is someone's
// statement — pinned: a writer's declaration, a person's confirm, an earlier
// verdict — or a supersedes guess (pinned, it would hide C). Any other row is
// a dream guess, and the verdict takes it over as its own link (review F4 of
// the C1–C6 wave, the form of #642): left unpinned, the next dream cycle
// without the pair swept the only link away; pinned with the guess's
// confidence (0.3), it stayed below the graph's gate (graph.min_confidence
// 0.75) and showed nothing. The row becomes the verdict's topical link with
// the verdict's probability, never lower than the guess had. The guess's
// relationship goes: the verdict's probability is about an update or a
// conflict, and carried over to a causal or factual guess it would turn an
// unconfirmed claim into a strong one.
const verdictLinkSQL = `INSERT INTO context_dream_links AS l
		(source_block_id, target_block_id, relationship, confidence, raw_confidence, scope, metadata, pinned)
	VALUES ($1::uuid, $2::uuid, 'topical', $4::real, $4::real, $3, $5::jsonb, true)
	ON CONFLICT (source_block_id, target_block_id) DO UPDATE SET
		relationship = EXCLUDED.relationship,
		confidence = GREATEST(l.confidence, EXCLUDED.confidence),
		raw_confidence = GREATEST(l.raw_confidence, EXCLUDED.raw_confidence),
		metadata = EXCLUDED.metadata,
		pinned = true,
		created_at = now()
	WHERE NOT l.pinned AND l.relationship <> 'supersedes'`

// applyVerdictKept writes a plan that keeps N: clean with the links of its
// pairs (applyVerdictKeep), or, when none of its pairs was judged
// (planNotAsked), left to a person (applyVerdictNotAsked).
func applyVerdictKept(ctx context.Context, tx pgx.Tx, set *blocktype.Set, plan VerdictPlan, scope, typeName string) error {
	if planNotAsked(plan) {
		return applyVerdictNotAsked(ctx, tx, plan.BlockID)
	}
	return applyVerdictKeep(ctx, tx, set, plan, scope, typeName)
}

// applyVerdictNotAsked leaves N to a person when no pair of its plan was
// judged (planNotAsked): N stays needs_review with the code no_room
// (VerdictDeferNoRoom), which exhausts it at once
// (store.GuardVerdictExhaustedSQL) — the pass does not take it again: while
// its pairs stay as they are they would not fit their budget on the next
// pass either, and a change of a candidate does not bring the block back by
// itself (a person's retry does), so there is no retry to wait for and no
// loop — and its pause goes. Its attempts and
// waits stay as they were. It is the state the guard gives a review case
// when no model judges (guard.verdict = off): needs_review, on the review
// list (guard-list status=verdict_exhausted lists it, guard-stats counts it),
// until a person resolves it, guard-resolve retry hands it back, a new text
// or the next check of the guard batch drops the code. No guard_checked_at
// is written: the block keeps the batch's flag time, by which the review
// queue ages it. The pairs' audit rows (ApplyVerdict) say not_asked.
func applyVerdictNotAsked(ctx context.Context, tx pgx.Tx, blockID string) error {
	if _, err := tx.Exec(ctx, `UPDATE context_blocks
			SET metadata = COALESCE(metadata, '{}'::jsonb) - 'guard_verdict_retry_at'
				|| jsonb_build_object('guard_verdict_deferred', $2::text)
		WHERE id = $1::uuid`, blockID, string(VerdictDeferNoRoom)); err != nil {
		return fmt.Errorf("guard: verdict not asked: %w", err)
	}
	return nil
}

// writeVerdictLink writes the link N→C of a pair whose action is link
// (verdictLinkSQL); any other pair writes none.
func writeVerdictLink(ctx context.Context, tx pgx.Tx, set *blocktype.Set, blockID string, p PairVerdict, scope, typeName string) error {
	linkable := func(name string) bool { p, ok := set.Resolve(name); return ok && p.Dream.Linkable }
	// The link is a topical dream link, so N's type must allow that class
	// (dream.link_classes; empty allows all), as for a link dream writes
	// (dream.WriteLinks): a type without it gets no link, the verdict stands
	// (the form of #642).
	topical := func(name string) bool {
		p, ok := set.Resolve(name)
		return ok && (len(p.Dream.LinkClasses) == 0 || slices.Contains(p.Dream.LinkClasses, "topical"))
	}
	if p.Action != VerdictActionLink || !linkable(typeName) || !topical(typeName) {
		return nil
	}
	var cScope, cType string
	err := tx.QueryRow(ctx, `SELECT scope, type_name FROM context_blocks WHERE id = $1::uuid AND NOT is_archived FOR KEY SHARE SKIP LOCKED`,
		p.CandidateID).Scan(&cScope, &cType)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil // gone, archived or held: the verdict stands, the link is not written
	}
	if err != nil {
		return fmt.Errorf("guard: verdict link candidate: %w", err)
	}
	if cScope != scope || !linkable(cType) {
		return nil
	}
	meta, err := json.Marshal(map[string]any{"origin": "guard-verdict", "guard_verdict": p.Verdict})
	if err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, verdictLinkSQL, blockID, p.CandidateID, scope, verdictLinkConfidence(p), meta); err != nil {
		return fmt.Errorf("guard: verdict link: %w", err)
	}
	return nil
}

// applyVerdictKeep keeps N: links for the pairs that link, status clean.
func applyVerdictKeep(ctx context.Context, tx pgx.Tx, set *blocktype.Set, plan VerdictPlan, scope, typeName string) error {
	verdict, action, candidate, source := VerdictDistinct, VerdictActionNone, "", VerdictSourceLLM
	var summary PairVerdict
	// A pair no model was asked about says nothing about the block: where a
	// pair was judged, the unasked one stays in the audit but never names the
	// block's verdict (review of #743; its unsure outranked a judged
	// distinct). A plan of unasked pairs alone does not get here
	// (planNotAsked).
	judged := slices.ContainsFunc(plan.Pairs, func(p PairVerdict) bool { return !p.NotAsked() })
	for _, p := range plan.Pairs {
		if (!judged || !p.NotAsked()) && (summary.Verdict == "" || verdictRank(p.Verdict) > verdictRank(summary.Verdict)) {
			summary = p
		}
		if err := writeVerdictLink(ctx, tx, set, plan.BlockID, p, scope, typeName); err != nil {
			return err
		}
	}
	if summary.Verdict != "" {
		verdict, action, candidate, source = summary.Verdict, summary.Action, summary.CandidateID, summary.Source
	}
	detail, err := json.Marshal(verdictDetail(summary))
	if err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE context_blocks SET guard_status = 'clean',
			metadata = COALESCE(metadata, '{}'::jsonb) - `+store.GuardVerdictWaitKeysSQL+` || jsonb_build_object(
				'guard_status', 'clean', 'guard_checked_at', `+flagStampSQL+`,
				'guard_similarity', $2::float8, 'guard_verdict', `+verdictMetaSQL+`)
				|| CASE WHEN $5::text <> '' THEN jsonb_build_object('guard_matched_id', $5::text, 'guard_is_cross_scope', false) ELSE '{}'::jsonb END
		WHERE id = $1::uuid`,
		plan.BlockID, summary.Similarity, verdict, action, candidate, source, len(plan.Pairs), detail); err != nil {
		return fmt.Errorf("guard: verdict keep: %w", err)
	}
	return nil
}

// verdictRank orders the verdicts by how much they say about the pair, for
// the summary a kept block carries.
func verdictRank(v string) int {
	switch v {
	case VerdictUpdate:
		return 6
	case VerdictConflict:
		return 5
	case VerdictOverlap:
		return 4
	case VerdictUnsure:
		return 3
	case VerdictDistinct:
		return 2
	default:
		return 1
	}
}

// verdictLinkConfidence is the link's confidence: the probability the model
// gave its verdict (detail "p"), 0.5 when none was read.
func verdictLinkConfidence(p PairVerdict) float64 {
	if v, ok := p.Detail["p"].(float64); ok && v > 0 && v <= 1 {
		return v
	}
	return 0.5
}

// verdictDetail is the part of a pair's audit the block's metadata carries.
func verdictDetail(p PairVerdict) map[string]any {
	out := map[string]any{"similarity": p.Similarity}
	for _, k := range []string{"model", "backend", "prompt_id", "prompt_version", "shortcut", "thought", VerdictDetailNotAsked} {
		if v, ok := p.Detail[k]; ok {
			out[k] = v
		}
	}
	return out
}

// writeVerdictAudit writes one pair's context_write_log row. The candidate is
// key-shared first without waiting (neighbourKeyShare): held against it, the
// whole verdict waits for the next pass (ErrVerdictStale).
func writeVerdictAudit(ctx context.Context, tx pgx.Tx, blockID string, p PairVerdict) error {
	var title, category, scope string
	if err := tx.QueryRow(ctx, `SELECT title, category, scope FROM context_blocks WHERE id = $1::uuid`, blockID).
		Scan(&title, &category, &scope); err != nil {
		return fmt.Errorf("guard: verdict audit: %w", err)
	}
	var matched any
	if p.CandidateID != "" {
		if err := neighbourKeyShare(ctx, tx, p.CandidateID); err != nil {
			if errors.Is(err, errVerdictDeferred) {
				return ErrVerdictStale
			}
			return err
		}
		matched = p.CandidateID
	}
	meta := map[string]any{"verdict": p.Verdict, "action": p.Action, "source": p.Source}
	for k, v := range p.Detail {
		meta[k] = v
	}
	raw, err := json.Marshal(meta)
	if err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `INSERT INTO context_write_log
			(block_id, matched_block_id, decision, similarity, scope, block_title, block_category, metadata)
		VALUES ($1::uuid, $2::uuid, $3, $4, $5, $6, $7, $8::jsonb)`,
		blockID, matched, "verdict_"+p.Verdict, p.Similarity, scope, title, category, raw); err != nil {
		return fmt.Errorf("guard: verdict audit: %w", err)
	}
	return nil
}

// VerdictDeferReason is why a block still waits for its verdict, the value of
// metadata.guard_verdict_deferred: one of a fixed set of codes, never a text
// of the backend's — an error answer can quote the prompt (a 400 that echoes
// the input) or name an internal address, and the key is block metadata every
// reader of the block gets (review B2 of #635, round 2). The full error goes
// to the server log only, sealed (no byte of the backend's answer).
type VerdictDeferReason string

// The reasons; store.GuardVerdictDeferCodes is the same set, for the read
// paths that drop any other value.
const (
	// VerdictDeferBackend: the chain gave no answer — no eligible backend, a
	// wire error, a timeout.
	VerdictDeferBackend VerdictDeferReason = "backend"
	// VerdictDeferCut: the answer stopped at the token cap.
	VerdictDeferCut VerdictDeferReason = "cut"
	// VerdictDeferNoLetter: the answer holds no readable letter.
	VerdictDeferNoLetter VerdictDeferReason = "no_letter"
	// VerdictDeferStale: the pair changed while it was judged, or another
	// transaction held it at the write.
	VerdictDeferStale VerdictDeferReason = "stale"
	// VerdictDeferStore: reading the pair or writing the verdict failed in
	// the database.
	VerdictDeferStore VerdictDeferReason = "store"
	// VerdictDeferRejected: the backend refused the request itself — HTTP
	// 400, 413 or 422, a prompt too long for the model: deterministic for
	// this pair, so it counts and the block is given up after
	// VerdictAttemptsMax attempts, visibly (verdict_exhausted), instead of
	// waiting for good as if no backend were there.
	VerdictDeferRejected VerdictDeferReason = "rejected"
	// VerdictDeferNoBackend: no model was reached — the dream chain has no
	// backend the pair's sensitivity admits, admission refused the call, or
	// every attempt ended at the backend before a model could have got it (a
	// refused connection, 401/403/404, a rate limit, a gateway error). Never
	// counted (review C3 of #635, round 3; F2 of its follow-up), but it
	// doubles the pause as a wait (DeferVerdict).
	VerdictDeferNoBackend VerdictDeferReason = "no_backend"
	// VerdictDeferPreempted: the dispatcher took the call's unit for
	// interactive work while the model answered (issue #673). Written by
	// PreemptVerdict alone: neither an attempt nor a wait.
	VerdictDeferPreempted VerdictDeferReason = "preempted"
	// VerdictDeferNoRoom: no pair of the block could be asked, no pair's
	// prompt fits its budget (#733). Written by ApplyVerdict alone
	// (applyVerdictNotAsked), with the pairs' audit: no pause, the block is
	// exhausted at once and left to a person (review of #743).
	VerdictDeferNoRoom VerdictDeferReason = store.GuardVerdictDeferNoRoom
)

// DeferVerdict leaves a block waiting and pauses it (review M5): the model
// gave no readable verdict (no chain, a wire error, an answer without a
// letter, an answer cut at the cap), the verdict could not be read or written
// in the database, or the pair changed while it was judged (stale). An
// attempt that asked a model is counted (counted; review B5/B6 of #635,
// round 2: an uncounted stale pair cost a full call every two minutes for
// good); one that asked none — no eligible backend, a refused admission, a
// database error before the call — is not (review C3, round 3: sixteen
// passes without a backend used up a block that no model ever saw); it
// counts as a wait (guard_verdict_waits). The pause doubles from base with
// every attempt and every wait up to verdictPauseMax — the caller picks the
// base by reason, short for stale — and the pick orders by both, so a block
// that keeps waiting falls behind new ones (review F3 of the C1–C6 wave). After
// VerdictAttemptsMax counted attempts the pick leaves the block alone
// (verdictPendingSQL). Nothing else about the block changes; it stays
// visible and flagged, and the pick takes blocks with fewer attempts first,
// so a pair that keeps failing never holds the new ones back. A block no
// longer waiting is left alone. reason is stored as it is: one of the
// VerdictDeferReason codes, anything else is refused.
func DeferVerdict(ctx context.Context, q pgxdb.Execer, blockID string, base time.Duration, reason VerdictDeferReason, counted bool) error {
	return deferVerdict(ctx, q, blockID, base, reason, counted, false)
}

// AwaitVerdictWindow is DeferVerdict for a block one of whose pairs no row's
// window holds (issue #745): an uncounted wait with the reason no_backend,
// which guard_verdict_window_waits counts as well. That wait has no end, and
// the tries after which a long pair is no longer held for the row that shows
// it whole (VerdictBlock.Tries, #674) are not used up by it.
func AwaitVerdictWindow(ctx context.Context, q pgxdb.Execer, blockID string, base time.Duration) error {
	return deferVerdict(ctx, q, blockID, base, VerdictDeferNoBackend, false, true)
}

func deferVerdict(ctx context.Context, q pgxdb.Execer, blockID string, base time.Duration, reason VerdictDeferReason, counted, window bool) error {
	if !slices.Contains(store.GuardVerdictDeferCodes, string(reason)) {
		return fmt.Errorf("guard: defer verdict: %q is no reason code", reason)
	}
	// The exponent stops at verdictPauseDoublings: base × 2^n is computed
	// before least() caps it, and from 34 attempts on 15 minutes × 2^(n-1)
	// left the interval range (22008) — the pause was never written and the
	// block was judged again on every pass (review B5 of #635, round 2).
	// Counted attempts (n) and uncounted waits (w) both double the pause and
	// order the pick (verdictPendingSQL), so a block no model can be asked
	// about falls back behind new blocks and waits up to verdictPauseMax
	// between tries; only n exhausts it (review F3 of the C1–C6 wave: waits
	// stayed at 0 attempts and took the head of every pick).
	if _, err := q.Exec(ctx, `UPDATE context_blocks
		SET metadata = COALESCE(metadata, '{}'::jsonb) || jsonb_build_object(
			'guard_verdict_attempts', a.n,
			'guard_verdict_waits', a.w,
			'guard_verdict_retry_at', to_char((now() + least($2::interval * power(2, least(greatest(a.n + a.w - 1, 0), $5::int)), $3::interval)) AT TIME ZONE 'UTC',
				'YYYY-MM-DD"T"HH24:MI:SS"Z"'),
			'guard_verdict_deferred', $4::text)
			|| CASE WHEN $9::boolean THEN jsonb_build_object('guard_verdict_window_waits', a.ww + 1) ELSE '{}'::jsonb END
		FROM (SELECT least(greatest(`+store.GuardVerdictWindowWaitsSQL("metadata")+`, 0), $8::int) AS ww,
		             least(greatest(`+store.GuardVerdictAttemptsSQL("metadata")+`, 0), $6::int) + CASE WHEN $7::boolean THEN 1 ELSE 0 END AS n,
		             least(greatest(`+store.GuardVerdictWaitsSQL("metadata")+`, 0), $8::int) + CASE WHEN $7::boolean THEN 0 ELSE 1 END AS w
		        FROM context_blocks WHERE id = $1::uuid) a
		WHERE id = $1::uuid AND guard_status = 'needs_review' AND NOT is_archived`,
		blockID, base.String(), verdictPauseMax.String(), string(reason), verdictPauseDoublings, VerdictAttemptsMax, counted, verdictWaitsMax, window); err != nil {
		return fmt.Errorf("guard: defer verdict: %w", err)
	}
	return nil
}

// PreemptVerdict leaves a block waiting after a call the dispatcher
// preempted for interactive work (issue #673): it writes the reason
// (VerdictDeferPreempted) and a pause of exactly pause, and no count. Not an
// attempt — the block is not at fault, and counted, sixteen preempts on a
// busy instance used a healthy block up for good — and not a wait either:
// DeferVerdict doubles every later pause by attempts and waits together, so
// a few preempts would have stretched the pause after the block's next real
// failure to hours. The pause is fixed, never doubled: the block keeps its
// counts and its group in the pick (#675: a fresh block stays fresh, a
// deferred one deferred) and its flag time, so without a pause a block that
// keeps being preempted — a long text, many candidates, steady load on a
// target with preempt_background — would head its group in every pass, and
// with guard.verdict_batch = 1 hold the whole queue. A block no longer
// waiting is left alone.
func PreemptVerdict(ctx context.Context, q pgxdb.Execer, blockID string, pause time.Duration) error {
	if _, err := q.Exec(ctx, `UPDATE context_blocks
		SET metadata = COALESCE(metadata, '{}'::jsonb) || jsonb_build_object(
			'guard_verdict_deferred', $2::text,
			'guard_verdict_retry_at', to_char((now() + $3::interval) AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS"Z"'))
		WHERE id = $1::uuid AND guard_status = 'needs_review' AND NOT is_archived`,
		blockID, string(VerdictDeferPreempted), pause.String()); err != nil {
		return fmt.Errorf("guard: preempt verdict: %w", err)
	}
	return nil
}

// verdictPauseMax caps the doubling pause of DeferVerdict.
const verdictPauseMax = 24 * time.Hour

// verdictWaitsMax bounds the stored count of uncounted waits; past
// verdictPauseDoublings it changes no pause, only keeps the integer small.
const verdictWaitsMax = 1000

// verdictPauseDoublings bounds the exponent of the pause: 2^10 times any base
// the pass uses (2 or 15 minutes) is past verdictPauseMax already.
const verdictPauseDoublings = 10

// VerdictAttemptsMax is how many counted attempts — each with a model
// asked — a waiting block gets: the pick leaves a block with this many alone
// (review B6 of #635, round 2: a pair that never yields a verdict must not
// cost calls for good). With the doubling pause that is about nine days of
// retries after a 15-minute base, about a week after the 2-minute stale
// base. Such a block is exhausted: it stays flagged and visible, guard-stats
// counts it (verdict_exhausted), guard-list status=verdict_exhausted lists it,
// and guard-resolve retry — like a new text (InvalidateEmbeddingTx) or the
// next check of the guard batch — starts the count afresh (review C3, round
// 3; store.GuardVerdictAttemptsMax is the same number for the readers).
const VerdictAttemptsMax = store.GuardVerdictAttemptsMax

// verdictSupersedesFamilySQL is every block joined to $1 by a chain of
// supersedes links, in either direction, transitively (depth bounded by
// verdictSupersedesDepth): a correction, its predecessor, the predecessor's
// predecessor. The links carry the supersedes state (ReconcileSupersedesTargets
// sets superseded_by from them), so the pointer needs no walk of its own.
// Both link indexes serve a step (the primary key by source,
// idx_dream_links_target by target).
const verdictSupersedesFamilySQL = `WITH RECURSIVE fam(id, d) AS (
		SELECT $1::uuid, 0
		UNION
		SELECT CASE WHEN l.source_block_id = fam.id THEN l.target_block_id ELSE l.source_block_id END, fam.d + 1
		  FROM fam JOIN context_dream_links l
		    ON l.relationship = 'supersedes' AND (l.source_block_id = fam.id OR l.target_block_id = fam.id)
		 WHERE fam.d < $2)
	SELECT DISTINCT id::text FROM fam WHERE id <> $1::uuid`

// verdictSupersedesDepth bounds the family walk; chains in a store are short.
const verdictSupersedesDepth = 16

// VerdictSupersedesFamily returns the blocks joined to id by supersedes links
// (VerdictSupersedesFamilySQL). They are never a candidate of id's verdict
// (review H2 of #635): the supersedes relation already says how the two
// stand, and an archive of a correction against its predecessor restores the
// predecessor — the batch's supersedesPair exemption covered only its top-1.
func VerdictSupersedesFamily(ctx context.Context, q pgxdb.Querier, id string) (map[string]bool, error) {
	rows, err := q.Query(ctx, verdictSupersedesFamilySQL, id, verdictSupersedesDepth)
	if err != nil {
		return nil, fmt.Errorf("guard: verdict supersedes family: %w", err)
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, fmt.Errorf("guard: verdict supersedes family: %w", err)
	}
	out := make(map[string]bool, len(ids))
	for _, x := range ids {
		out[x] = true
	}
	return out, nil
}

// VerdictPairLinked reports whether a and b are joined by any dream or
// structural link, in either direction: such a pair never takes the
// shortcut (VerdictShortcut) — a declared relation is the model's to read.
func VerdictPairLinked(ctx context.Context, q pgxdb.Rower, a, b string) (bool, error) {
	var linked bool
	if err := q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM context_dream_links
			WHERE (source_block_id = $1::uuid AND target_block_id = $2::uuid) OR (source_block_id = $2::uuid AND target_block_id = $1::uuid))
		OR EXISTS (SELECT 1 FROM context_structural_links
			WHERE (source_block_id = $1::uuid AND target_block_id = $2::uuid) OR (source_block_id = $2::uuid AND target_block_id = $1::uuid))`,
		a, b).Scan(&linked); err != nil {
		return false, fmt.Errorf("guard: verdict pair linked: %w", err)
	}
	return linked, nil
}
