package guard

import (
	"context"
	"fmt"
	"log/slog"
	"math"
	"slices"

	"github.com/jackc/pgx/v5"
)

// The second candidate source of a check through the HNSW index (issue
// #783). A graph search can miss a neighbour whatever its window: an element
// without an incoming edge is out of its reach, and a window ends in a local
// minimum (#381). The check then answers clean and the duplicate stays. The
// second source reads no graph: it takes the blocks that carry the checked
// block's content or a title close to its title, and the exact statement
// decides between them and the graph's answer by the same cosine, thresholds
// and candidate predicates. So the answer is never farther than the graph's,
// and a duplicate is missed only when both sources miss it.
//
// It finds no rewording: a duplicate with another content under an unrelated
// title is the graph's alone.
//
// Both are looked up by keys: ctx_guard_keys(title, content_hash) gives a
// block one key of its content and up to nine of its title's trigram set, and
// idx_blocks_guard_keys holds them (migration 208). pg_trgm's own operators
// would need no index of their own and cost more than the check they back:
// measured at 1 000 000 rows on the production image, `title % $1` took
// 130-270 ms through the GIN index idx_trgm_title and about 1 s through the
// GiST index idx_trgm_title_gist, which the planner prefers, against 28 ms of
// the index check on the same machine.
//
// The budget is guard.exact_max_candidates, the circle whose exact check
// costs what an index check costs. A probe examines at most that many live
// rows and keeps at most a guardKeysMax-th of it, so at most about budget
// candidates get an exact cosine. Behind a key that more rows carry, the
// index scan hands the probe a random sample of about the budget
// (gin_fuzzy_search_limit, a soft limit): an old block and a new one are
// found alike, and what no VACUUM has removed yet, old row versions and
// archived copies, takes its share of the sample. The scan still walks the
// key's list, a few bytes a row, but the bitmap stays small. Without the
// sample the bitmap of a key 75 000 rows carry went over a work_mem of 4 MB,
// lost its row addresses, and the recheck computed the keys of every row on
// the pages it named (measured: 381 ms for nine probes at 300 000 rows).

// guardKeysMax is the most keys ctx_guard_keys gives a block, and so the most
// probes of a check: one of the content, one of the title's whole trigram set
// and eight of a part of it each (migration 208).
const guardKeysMax = 10

// guardKeysReadySQL tells whether the statement's plan can read
// idx_blocks_guard_keys: it stands as migration 208 builds it (valid, ready,
// the deparsed definition the migration adopts; the migration does not build
// it above its row threshold, nor over anything else that holds the name),
// and no transaction older than its build is left that the planner would keep
// it from (indcheckxmin). It is a condition of the source's own statement, not
// a reading before it: without the index a probe would compute the keys of
// every block of the store, and an index dropped between a reading and the
// statement would do just that.
const guardKeysReadySQL = `EXISTS (SELECT 1 FROM pg_index
	                      WHERE indexrelid = to_regclass('public.idx_blocks_guard_keys') AND indisvalid AND indisready
	                        AND (NOT indcheckxmin OR age(xmin) > age(pg_snapshot_xmin(pg_current_snapshot())::xid))
	                        AND pg_get_indexdef(indexrelid) = 'CREATE INDEX idx_blocks_guard_keys ON public.context_blocks USING gin (ctx_guard_keys(title, (content_hash)::text)) WITH (fastupdate=off) WHERE ((NOT is_archived) AND ((lifecycle_state)::text <> ''chunk''::text))')`

// secondSourceSQL returns the ids of block $1's candidates by key: of the
// candidate types $2, in the circle of the check ($3 = same scope only, as in
// guardCheckSourceExact), each probe examining at most $4 rows and keeping at
// most $5. The rows the inner LIMIT examines are of any tenant — the bound
// holds against a title every tenant uses —, the scope is filtered behind it.
// What else makes a row a candidate (its vector, its model, a supersedes
// link) the exact statement checks, which repeats these conditions too.
const secondSourceSQL = `SELECT DISTINCT p.id::text
	  FROM (SELECT cb.title, cb.content_hash,
	               CASE WHEN $3::boolean IS NOT FALSE THEN ARRAY[cb.scope]
	                    ELSE ARRAY[cb.scope] || ARRAY(
	                         SELECT ts2.scope FROM context_tenant_scopes ts2
	                          WHERE ts2.tenant_id = (SELECT ts.tenant_id FROM context_tenant_scopes ts
	                                                  WHERE ts.scope = cb.scope))
	               END AS circle
	          FROM context_blocks cb
	         WHERE cb.id = $1::uuid AND cb.embedding IS NOT NULL) b
	 CROSS JOIN LATERAL (
	   SELECT DISTINCT unnest(ctx_guard_keys(b.title, b.content_hash)) AS key
	    WHERE (SELECT ` + guardKeysReadySQL + `)) k
	 CROSS JOIN LATERAL (
	   SELECT r.id
	     FROM (SELECT cb.id, cb.scope, cb.type_name
	             FROM context_blocks cb
	            WHERE ctx_guard_keys(cb.title, cb.content_hash) @> ARRAY[k.key]
	              AND NOT cb.is_archived AND cb.lifecycle_state <> 'chunk'
	            LIMIT $4) r
	    WHERE r.id <> $1::uuid AND r.type_name = ANY($2::text[]) AND r.scope = ANY(b.circle)
	    LIMIT $5) p`

// secondSourceOn is what the source's statement runs with: the sample size of
// a probe (budget, capped at what the setting takes), and bitmap scans, the
// only way into a GIN index, whatever the session's default says.
// secondSourceOff ends it.
func secondSourceOn(budget int) string {
	return fmt.Sprintf("SET LOCAL gin_fuzzy_search_limit = %d; SET LOCAL enable_bitmapscan = on", min(budget, math.MaxInt32))
}

const secondSourceOff = "SET LOCAL gin_fuzzy_search_limit TO DEFAULT; SET LOCAL enable_bitmapscan TO DEFAULT"

// secondSourceIDs returns the ids the second source finds for block id,
// within budget (guard.exact_max_candidates); 0 is no source.
func secondSourceIDs(ctx context.Context, tx pgx.Tx, id string, candidateTypes []string, sameScopeOnly bool, budget int) ([]string, error) {
	if budget <= 0 {
		return nil, nil
	}
	if _, err := tx.Exec(ctx, secondSourceOn(budget)); err != nil {
		return nil, fmt.Errorf("guard: second source settings: %w", err)
	}
	rows, err := tx.Query(ctx, secondSourceSQL, id, candidateTypes, sameScopeOnly, budget, max(1, budget/guardKeysMax))
	if err != nil {
		return nil, fmt.Errorf("guard: second source: %w", err)
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, fmt.Errorf("guard: second source: %w", err)
	}
	if _, err := tx.Exec(ctx, secondSourceOff); err != nil {
		return nil, fmt.Errorf("guard: second source settings end: %w", err)
	}
	return ids, nil
}

// amongSQL are the blocks named by the parameter ids, as the rows a statement
// draws its candidates from. The OFFSET 0 keeps the statement's other
// conditions out of it, so they are read through the primary key: with the
// scope among them the planner took idx_context_scope, alone or beside the
// key, and read the whole circle (654 000 entries, 160 ms, for a tenant of
// that size at 1 000 000 rows).
func amongSQL(ids string) string {
	return `(SELECT * FROM context_blocks WHERE id = ANY(` + ids + `::uuid[]) OFFSET 0)`
}

// The exact statement (guardCheckSourceExact) among the blocks named by the
// last parameter, without and with a serving model.
var (
	guardCheckAmongSQL      = guardCheckSQL(guardCheckSourceExactWith(amongSQL("$6"), ""))
	guardCheckAmongModelSQL = guardCheckSQL(guardCheckSourceExactWith(amongSQL("$7"), "\n\t       AND cb.embed_model = ANY($6::text[])"))
)

// checkSecondSource answers a check through the index (found) from both
// sources: the exact statement among found's match and the second source's
// candidates, with found's thresholds. When the source names no other block,
// found stands.
func checkSecondSource(ctx context.Context, tx pgx.Tx, found *GuardResult, candidateTypes []string, sameScopeOnly bool, labels []string, budget int) (*GuardResult, error) {
	ids, err := secondSourceIDs(ctx, tx, found.BlockID, candidateTypes, sameScopeOnly, budget)
	if err != nil {
		return nil, err
	}
	if found.MatchedID != nil {
		ids = slices.DeleteFunc(ids, func(id string) bool { return id == *found.MatchedID })
	}
	if len(ids) == 0 {
		return found, nil
	}
	if found.MatchedID != nil {
		ids = append(ids, *found.MatchedID)
	}
	stmt, args := guardCheckAmongSQL, []any{found.BlockID, found.ThresholdDuplicate, found.ThresholdReview, candidateTypes, sameScopeOnly}
	if labels != nil {
		stmt, args = guardCheckAmongModelSQL, append(args, labels)
	}
	result, err := scanCheck(tx.QueryRow(ctx, stmt, append(args, ids)...), found.BlockID, found.ThresholdDuplicate, found.ThresholdReview)
	if err != nil {
		return nil, fmt.Errorf("guard: check among the second source's candidates: %w", err)
	}
	if result.Decision != found.Decision && result.Similarity >= found.Similarity {
		slog.Info("guard: the vector index missed a nearer neighbour that changes the verdict",
			"block_id", found.BlockID, "index_decision", found.Decision, "index_similarity", found.Similarity,
			"decision", result.Decision, "similarity", result.Similarity)
	}
	return result, nil
}
