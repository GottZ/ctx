// forge_push.go — I-H push-side writes (Achse 02, Welle I-H; design/02 §4.5.2,
// lines 416/565). The push materialises ctx-ahead entities back onto the forge:
// it ENUMERATES push candidates (mappings whose block changed since the last base
// write, or local-only forge_id=0 drafts), FINALISES a create (forge_id 0→number,
// "#L<seq>"→"#<nr>" title rename + comment-title cascade + base rewrite in ONE
// Tx), and ADVANCES the base after a successful PATCH (base := ctxH). The wire
// calls themselves live in package forge; these are the DB primitives.
//
// Candidate filter (§6, 10k+ issues/repo): a mapping is a candidate only when
// forge_id=0 (a local draft, always) OR the block is not at the version its base
// was written for (aheadOfBaseSQL) — an in-sync block (last touched by the
// pull/base write, same transaction now()) can never satisfy that, so the
// enumeration is bounded to genuinely ctx-ahead rows, not the whole corpus. A listed row that projects to
// its base (a write that left the projection alone, e.g. tags) gets 0 wire
// writes and is advanced (AdvancePushBase), so it leaves the candidates.
package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/GottZ/ctx/internal/pgxdb"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// aheadOfBaseSQL is the condition under which the block b has been written since
// the base of its mapping m: every writer of a base leaves the updated_at of the
// version it is the base of in synced_at, and every later write of the block
// gives the row another one. The two are compared for being the same, not for
// which is later (issue #452): updated_at is the start of the writer's
// transaction, so a local write that began before the pull that wrote the base
// and took the row after it holds the earlier time, and a comparison by time
// never listed it. A synced_at of 'infinity' is the gate of a remote
// resolution, no version; '-infinity' is no version either and lists the row.
const aheadOfBaseSQL = `(b.updated_at <> m.synced_at AND m.synced_at <> 'infinity')`

// pushRefusedSQL is the condition under which the forge has refused what a push
// would send of the mapping m of the project p, whose block is b, as it is now:
// MarkPushRefused noted it, and neither the block nor the base has changed since,
// nor the repository. Such a mapping stays a push candidate, behind all others
// (ListRefusedPushes).
var pushRefusedSQL = `(m.metadata ? 'push_refused' AND m.metadata->'push_refused' @> jsonb_build_object('version', ` + utcJSON(`b.updated_at`) + `,
	'base', m.base_hash, 'repository', COALESCE(p.sync_cursor->'repository'->>'id', '')))`

// commentWaitsSQL is the condition under which a push does not send the new
// comment m: the mapping of its issue, pm, has no number yet, is not there or
// stands behind the push gate.
const commentWaitsSQL = `(m.entity_kind = 'comment' AND m.forge_id = 0 AND NOT COALESCE(pm.forge_id > 0 AND NOT pm.synced_at = 'infinity'::timestamptz, false))`

// IssuePushCandidate is one ctx-ahead issue mapping + the block fields the push
// field-diff needs. BaseFields is the last-synced canonical projection (nil on a
// legacy row); ForgeID 0 = a local draft (push-create).
type IssuePushCandidate struct {
	ForgeID    int64
	BaseHash   string
	BaseFields json.RawMessage
	ForgeStamp *time.Time // the mapping's forge_updated_at
	Mark       string     // of a draft: the mark of a create without a recorded outcome (PendingCreate), "" for none
	Block      Block      // ID, Title, Content, Metadata, Scope, WorkflowStatus, UpdatedAt
}

// CommentPushCandidate is one ctx-ahead comment mapping. ParentForgeID is the
// parent issue's forge number (0 = none: only for a comment that has its own
// number already, a drafted one is not listed then).
type CommentPushCandidate struct {
	ForgeID       int64
	BaseHash      string
	BaseFields    json.RawMessage
	ForgeStamp    *time.Time
	Mark          string // as IssuePushCandidate.Mark
	BlockID       string
	Content       string
	Metadata      map[string]any
	UpdatedAt     time.Time
	ParentForgeID int64
}

const issuePushCandidatesSQL = `
	SELECT m.forge_id, m.base_hash, m.metadata->'base_fields', m.forge_updated_at, COALESCE(m.metadata->'creating'->>'mark', ''),
	       b.id::text, b.title, b.content, b.metadata, b.scope, COALESCE(b.workflow_status,''), b.updated_at
	  FROM context_project_sync_map m
	  JOIN context_projects p ON p.id = m.project_id
	  JOIN context_blocks b ON b.id = m.block_id AND b.scope = p.scope
	 WHERE m.project_id = $1::uuid AND m.entity_kind = 'issue' AND m.ahead AND NOT m.conflict
	   AND NOT b.is_archived
	   AND (m.forge_id = 0 OR ` + aheadOfBaseSQL + `)`

// ListIssuePushCandidates returns up to `limit` ctx-ahead issue mappings for a
// project, forge_id ASC (drafts first). conflict rows are excluded (a conflict is
// the user's domain — 0 wire writes, §4.5.2), and so is a block that was moved
// out of the project's scope: the pull writes none, and what another scope holds
// is not the project's to send. What the forge refuses as it is stands in a list
// of its own (ListRefusedPushes): first in this one, it took the rate of the run,
// and from limit on the listing, from everything behind it in every run (issue
// #839).
func ListIssuePushCandidates(ctx context.Context, pool *pgxpool.Pool, projectID string, limit int) ([]IssuePushCandidate, error) {
	return issuePushCandidates(ctx, pool, ` AND NOT `+pushRefusedSQL+` ORDER BY m.forge_id ASC LIMIT $2`, projectID, limit)
}

// IssuePushCandidateOf is the candidate of one block, refused or not; none when
// it is no candidate any more.
func IssuePushCandidateOf(ctx context.Context, pool *pgxpool.Pool, projectID, blockID string) ([]IssuePushCandidate, error) {
	return issuePushCandidates(ctx, pool, ` AND m.block_id = $2::uuid`, projectID, blockID)
}

func issuePushCandidates(ctx context.Context, pool *pgxpool.Pool, which string, args ...any) ([]IssuePushCandidate, error) {
	rows, err := pool.Query(ctx, issuePushCandidatesSQL+which, args...)
	if err != nil {
		return nil, fmt.Errorf("store: list issue push candidates: %w", err)
	}
	defer rows.Close()
	var out []IssuePushCandidate
	for rows.Next() {
		var c IssuePushCandidate
		if err := rows.Scan(&c.ForgeID, &c.BaseHash, &c.BaseFields, &c.ForgeStamp, &c.Mark,
			&c.Block.ID, &c.Block.Title, &c.Block.Content, &c.Block.Metadata, &c.Block.Scope, &c.Block.WorkflowStatus, &c.Block.UpdatedAt); err != nil {
			return nil, fmt.Errorf("store: scan issue push candidate: %w", err)
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

const commentPushCandidatesSQL = `
	SELECT m.forge_id, m.base_hash, m.metadata->'base_fields', m.forge_updated_at, COALESCE(m.metadata->'creating'->>'mark', ''),
	       b.id::text, b.content, b.metadata, b.updated_at, COALESCE(pm.forge_id, 0)
	  FROM context_project_sync_map m
	  JOIN context_projects p ON p.id = m.project_id
	  JOIN context_blocks b ON b.id = m.block_id AND b.scope = p.scope
	  LEFT JOIN context_project_sync_map pm
	         ON pm.block_id = b.parent_id AND pm.project_id = m.project_id AND pm.entity_kind = 'issue'
	 WHERE m.project_id = $1::uuid AND m.entity_kind = 'comment' AND m.ahead AND NOT m.conflict
	   AND NOT b.is_archived
	   AND (m.forge_id = 0 OR ` + aheadOfBaseSQL + `)
	   AND NOT ` + commentWaitsSQL

// ListCommentPushCandidates returns up to `limit` ctx-ahead comment mappings for a
// project, forge_id ASC. It resolves each comment's parent issue forge number via
// the parent block's issue mapping (0 = parent not pushed yet). Run AFTER the
// issue leg so a freshly written parent number is visible (§4.5.2 issue-first).
// Of the project's scope alone and without what the forge refuses as it is, as
// the issues.
//
// A drafted comment whose issue has no number yet, or stands behind the push
// gate, is not listed: the push sends none of them, and as the first in the order
// they took the places of the comments behind them, all of a run's from limit on
// (issue #509). CountPushLeft counts them.
func ListCommentPushCandidates(ctx context.Context, pool *pgxpool.Pool, projectID string, limit int) ([]CommentPushCandidate, error) {
	return commentPushCandidates(ctx, pool, ` AND NOT `+pushRefusedSQL+` ORDER BY m.forge_id ASC LIMIT $2`, projectID, limit)
}

// CommentPushCandidateOf is IssuePushCandidateOf for a comment.
func CommentPushCandidateOf(ctx context.Context, pool *pgxpool.Pool, projectID, blockID string) ([]CommentPushCandidate, error) {
	return commentPushCandidates(ctx, pool, ` AND m.block_id = $2::uuid`, projectID, blockID)
}

func commentPushCandidates(ctx context.Context, pool *pgxpool.Pool, which string, args ...any) ([]CommentPushCandidate, error) {
	rows, err := pool.Query(ctx, commentPushCandidatesSQL+which, args...)
	if err != nil {
		return nil, fmt.Errorf("store: list comment push candidates: %w", err)
	}
	defer rows.Close()
	var out []CommentPushCandidate
	for rows.Next() {
		var c CommentPushCandidate
		if err := rows.Scan(&c.ForgeID, &c.BaseHash, &c.BaseFields, &c.ForgeStamp, &c.Mark,
			&c.BlockID, &c.Content, &c.Metadata, &c.UpdatedAt, &c.ParentForgeID); err != nil {
			return nil, fmt.Errorf("store: scan comment push candidate: %w", err)
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// FinalizePushCreateIssue closes a push-create in ONE transaction (§4.5.2 line
// 416): forge_id 0→number on the mapping, base := ctxH + the base-field snapshot,
// the "#L<seq>"→"#<nr>" block-title rename, AND the comment-title cascade
// ("#L<seq>.cL<n>"→"#<nr>.cL<n>", ONE UPDATE over all the issue's comments —
// identity-neutral, the mapping is the identity). Idempotent: a re-run never
// reaches here (after this the mapping is forge_id>0 and updated_at==synced_at, so
// the candidate filter drops it — no double-rename, no base drift). The prefix
// regex `^#L?\d+` rewrites both the local draft "#L5" and (defensively) a stale
// "#5" to the authoritative number. The title is part of the embed input, so
// every block whose title the rename changed has its vector invalidated in this
// transaction (InvalidateEmbeddingTx, issue #236): kept searchable, marked
// stale until the backfill embeds the new title. Locks: the gate of the
// project's tenant (pushCreated.finalize), the issue row and its mapping, the
// comment rows (the cascade) and theirs, then their backfill memos — block
// before memo, the backfill's order.
//
// The GitHub POST happened BEFORE this Tx (a wire create can not roll back). If it
// fails, the number is recorded without it (pushCreated.finalize), and where the
// connection is lost with it, on another one (RecordPushCreate). Where the
// answer to the POST is lost, the database takes nothing any more, or the process
// ends between the two, the mapping keeps the mark of the create (MarkCreate), by
// which the entity is found at the forge, and this runs for it then. A mapping that
// has the number by then, because another instance found the entity, is left as it
// is: a pull may have decided over the entity since.
//
// forgeUpdatedAt is the forge's updated_at the create's answer carried (nil:
// none it could read): the mapping's forge stamp, as a pull records it
// (issue #509).
//
// The POST ran without a lock on the block. A block that no longer projects to
// ctxHash (project) once it is locked here, since a write committed meanwhile
// or since the create left a state behind that is still to be sent, stays a push
// candidate (synced_at -infinity), as in AdvancePushBase (issue #452).
func FinalizePushCreateIssue(ctx context.Context, db pushDB, projectID, blockID string, number int64, ctxHash string, ctxFields json.RawMessage, forgeUpdatedAt *time.Time, project PushProjection) error {
	return pushCreated{kind: "issue", blockID: blockID, forgeID: number, hash: ctxHash, fields: ctxFields, stamp: forgeUpdatedAt}.finalizeIssue(ctx, db, projectID, project)
}

func (c pushCreated) finalizeIssue(ctx context.Context, db pushDB, projectID string, project PushProjection) error {
	blockID, number, ctxHash, ctxFields := c.blockID, c.forgeID, c.hash, c.fields
	return c.finalize(ctx, db, projectID,
		pgxdb.Stages{Begin: "store: finalize push create begin", Commit: "store: finalize push create commit"},
		func(tx pgx.Tx) error {
			_, holds, err := lockPushed(ctx, tx, blockID, ctxHash, project)
			if err != nil {
				return fmt.Errorf("store: finalize push create: %w", err)
			}
			if err := shareSyncMaps(ctx, tx, blockID); err != nil {
				return err
			}
			// The rename below gives the row this transaction's now(), so its
			// time here is of no account.
			if known, err := c.record(ctx, tx, holds, nil); err != nil || known {
				return err
			}
			// A block that was moved out of the project's scope since it was sent
			// is not the project's to write; neither is what moved with it.
			var moved bool
			if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM context_projects p JOIN context_blocks b ON b.scope <> p.scope
				WHERE p.id = $1::uuid AND b.id = $2::uuid)`, projectID, blockID).Scan(&moved); err != nil || moved {
				if err != nil {
					return fmt.Errorf("store: finalize push create: %w", err)
				}
				return nil
			}
			// Block title rename "#L<seq>"→"#<nr>" ($2 is the fully built "#<nr>" prefix,
			// passed as text to avoid an int→text concat encode).
			newPrefix := fmt.Sprintf("#%d", number)
			renamed, err := renamedBlockIDs(ctx, tx, `
			UPDATE context_blocks
			   SET title = regexp_replace(title, '^#L?\d+', $2), updated_at = now()
			 WHERE id = $1::uuid
			RETURNING id::text, old.title IS DISTINCT FROM new.title`, blockID, newPrefix)
			if err != nil {
				return fmt.Errorf("store: finalize push create rename: %w", err)
			}
			// Comment-title cascade — ONE UPDATE over all comments of this issue. Comment
			// base_hash is title-INDEPENDENT (projection {body}, §3.6), so only the titles
			// cascade; the "defensiv base rewrite" of §4.5.2 is a no-op for comments by
			// construction (the issue's own base was rewritten above). A comment
			// moved out of the issue's scope is not the project's to write.
			cascaded, err := renamedBlockIDs(ctx, tx, `
			UPDATE context_blocks
			   SET title = regexp_replace(title, '^#L?\d+', $2), updated_at = now()
			 WHERE id = ANY(ARRAY(SELECT c.id FROM context_blocks c JOIN context_blocks i ON i.id = c.parent_id AND i.scope = c.scope
			                       WHERE c.parent_id = $1::uuid AND c.type_name = 'comment' ORDER BY c.id FOR NO KEY UPDATE OF c))
			RETURNING id::text, old.title IS DISTINCT FROM new.title`, blockID, newPrefix)
			if err != nil {
				return fmt.Errorf("store: finalize push create comment cascade: %w", err)
			}
			for _, id := range append(renamed, cascaded...) {
				if err := InvalidateEmbeddingTx(ctx, tx, id); err != nil {
					return fmt.Errorf("store: finalize push create: %w", err)
				}
			}
			// The forge state the create left, open: a close is a push of its
			// own (issue #491).
			return StampForgeState(ctx, tx, blockID, ctxFields)
		})
}

// pushCreated is what a push knows of an issue or a comment the forge has just
// created for a draft: the block, the forge's id, the version sent and the
// forge's stamp.
type pushCreated struct {
	kind    string
	blockID string
	forgeID int64
	hash    string
	fields  json.RawMessage
	stamp   *time.Time

	mark  string // RecordFound: the create it was found for; "" for the push that got the answer
	wrote *bool  // RecordFound: whether the last record wrote the number
}

// record writes the mapping: forge_id 0→id, base := the version sent, keyed on
// block_id (the per-block unique index), so the change of the primary key is a
// plain UPDATE. holds says that the block is still at that version, at its
// updated_at (nil: the transaction's now()); it stays a push candidate else. The
// mark of the create goes. A mapping that has the number by now is left alone
// (known): the entity was found by its mark, and what a pull wrote since, a newer
// base or a flag, stands. Another number than this one is an error: the draft is at
// the forge twice.
//
// With a mark it writes only while the mapping waits for that very create: the draft
// can have been sent again since the entity was seen.
func (c pushCreated) record(ctx context.Context, db createdDB, holds bool, at *time.Time) (known bool, err error) {
	tag, err := db.Exec(ctx, `
		UPDATE context_project_sync_map
		   SET forge_id = $2, base_hash = $3, synced_at = CASE WHEN $6 THEN COALESCE($7::timestamptz, now()) ELSE '-infinity' END,
		       conflict = false, conflict_at = NULL,
		       metadata = (metadata - 'creating') || $4::jsonb,
		       forge_updated_at = COALESCE($5::timestamptz, forge_updated_at)
		 WHERE block_id = $1::uuid AND entity_kind = $8 AND forge_id = 0 AND ($9::text = '' OR metadata->'creating'->>'mark' = $9)`,
		c.blockID, c.forgeID, c.hash, baseFieldsMeta(c.fields), c.stamp, holds, at, c.kind, c.mark)
	if c.wrote != nil {
		*c.wrote = err == nil && tag.RowsAffected() > 0
	}
	if err != nil {
		return false, fmt.Errorf("store: finalize push create %s mapping: %w", c.kind, err)
	}
	if tag.RowsAffected() > 0 {
		return false, nil
	}
	if c.mark != "" {
		return true, nil // it has its number, or waits for another create
	}
	var has int64
	err = db.QueryRow(ctx, `SELECT forge_id FROM context_project_sync_map WHERE block_id = $1::uuid AND entity_kind = $2`, c.blockID, c.kind).Scan(&has)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return false, nil // the mapping is gone, or its project syncs with another repository
	case err != nil:
		return false, fmt.Errorf("store: finalize push create %s mapping: %w", c.kind, err)
	case has != c.forgeID:
		return false, fmt.Errorf("store: finalize push create: the forge created %s %d for block %s, which has the number %d already", c.kind, c.forgeID, c.blockID, has)
	}
	return true, nil
}

// pushDB is what a finalize writes on: the connection that holds the push lock
// of the entity, with no transaction open, or a pool.
type pushDB interface {
	pgxdb.Beginner
	createdDB
}

// createdDB is what pushCreated.record writes on: also a transaction.
type createdDB interface {
	pgxdb.Execer
	pgxdb.Rower
}

// finalize runs fn behind the gate of the project's tenant (HoldProjectTenant).
// Where that fails the mapping is written alone, one row in a statement of its
// own, and the answer is still the error: the create is at the forge by then,
// and a draft that stayed one is created there again by the next push. A tenant
// whose delete has begun is one case (ErrTenantOffboarding: its status can be set
// back), a rename the identity's index does not take another (issue #509). The
// block stays a push candidate, and the next push finds it in sync.
func (c pushCreated) finalize(ctx context.Context, db pushDB, projectID string, s pgxdb.Stages, fn func(tx pgx.Tx) error) error {
	err := pgxdb.Write(ctx, db, s, func(tx pgx.Tx) error {
		if err := HoldProjectTenant(ctx, tx, projectID); err != nil {
			return err
		}
		return fn(tx)
	})
	if err != nil {
		_, alone := c.record(ctx, db, false, nil)
		return errors.Join(err, alone)
	}
	return nil
}

// RecordPushCreate writes the mapping of an entity (kind issue or comment) the
// forge created for a draft and whose finalize failed, as finalize does where
// the connection still stands: the push calls it on another connection. A mapping
// that has its number already is left as it is.
func RecordPushCreate(ctx context.Context, db createdDB, kind, blockID string, forgeID int64, ctxHash string, ctxFields json.RawMessage, forgeUpdatedAt *time.Time) error {
	_, err := pushCreated{kind: kind, blockID: blockID, forgeID: forgeID, hash: ctxHash, fields: ctxFields, stamp: forgeUpdatedAt}.record(ctx, db, false, nil)
	return err
}

// renamedBlockIDs runs a title UPDATE that returns (id, title changed) per row
// and answers the ids whose title it changed.
func renamedBlockIDs(ctx context.Context, tx pgx.Tx, sql string, args ...any) ([]string, error) {
	rows, err := tx.Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	var ids []string
	for rows.Next() {
		var id string
		var changed bool
		if err := rows.Scan(&id, &changed); err != nil {
			rows.Close()
			return nil, err
		}
		if changed {
			ids = append(ids, id)
		}
	}
	rows.Close()
	return ids, rows.Err()
}

// FinalizePushCreateComment closes a comment push-create: forge_id 0→id, base :=
// ctxH + snapshot, and the forge's updated_at of the create's answer as the
// forge stamp (nil keeps the row's, issue #509). No title rename (the finalize of
// the parent issue cascades the comment titles to "#<nr>.cL<n>"; where that
// failed they keep their "#L<seq>.cL<n>"). Keyed on block_id. The block as it is once locked decides whether the
// comment stays a push candidate, as for an issue.
func FinalizePushCreateComment(ctx context.Context, db pushDB, projectID, blockID string, commentID int64, ctxHash string, ctxFields json.RawMessage, forgeUpdatedAt *time.Time, project PushProjection) error {
	return pushCreated{kind: "comment", blockID: blockID, forgeID: commentID, hash: ctxHash, fields: ctxFields, stamp: forgeUpdatedAt}.finalizeComment(ctx, db, projectID, project)
}

func (c pushCreated) finalizeComment(ctx context.Context, db pushDB, projectID string, project PushProjection) error {
	return c.finalize(ctx, db, projectID, pgxdb.At("store: finalize push create comment"), func(tx pgx.Tx) error {
		at, holds, err := lockPushed(ctx, tx, c.blockID, c.hash, project)
		if err != nil {
			return fmt.Errorf("store: finalize push create comment: %w", err)
		}
		_, err = c.record(ctx, tx, holds, &at)
		return err
	})
}

// lockPushed locks the block of a mapping whose version of hash ctxHash the
// forge now holds (FOR NO KEY UPDATE) and reports whether the block still
// projects to it, with its updated_at. A block that is gone holds nothing.
func lockPushed(ctx context.Context, tx pgx.Tx, blockID, ctxHash string, project PushProjection) (at time.Time, holds bool, err error) {
	var b Block
	err = tx.QueryRow(ctx, `
		SELECT title, content, metadata, COALESCE(workflow_status, ''), updated_at
		  FROM context_blocks WHERE id = $1::uuid
		   FOR NO KEY UPDATE`, blockID).Scan(&b.Title, &b.Content, &b.Metadata, &b.WorkflowStatus, &at)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return at, false, nil
	case err != nil:
		return at, false, fmt.Errorf("lock block: %w", err)
	}
	return at, project(&b) == ctxHash, nil
}

// UnknownBaseHash is the base_hash of a mapping whose base an advance found
// moved off the base its listing read (AdvancePushBase, issue #486): neither
// side's version is known to be what the forge holds. Projection hashes are
// 64 lowercase hex digits (sha256), so no block or forge projection can equal
// it, and the 3-way decision sees both sides moved — converged when they
// agree, a conflict otherwise. It fits base_hash (VARCHAR(64) NOT NULL).
const UnknownBaseHash = "unknown"

// PushProjection hashes a block the way the push projected the version it
// listed (forge.CtxIssueBase / CtxCommentBase): AdvancePushBase compares it
// with the hash the push wrote. It reads Title, Content, Metadata and
// WorkflowStatus.
type PushProjection func(b *Block) string

// AdvancePushBase advances base := ctxH (+ snapshot) after a successful PATCH (the
// push made forge == the listed version). Also used for the 0-wire cases: only
// a never-pushed field (milestone) diverged, or the listed block projects to
// its base already (in sync).
//
// synced_at decides whether the next run lists the row again (candidate filter
// aheadOfBaseSQL), and the PATCH ran without a lock on the block,
// so a local write may have changed the block since the listing (issue #452). The
// advance therefore locks the block FOR NO KEY UPDATE — it waits for a writer
// still holding the row, and it may write the row's forge state below — and
// projects it again:
//
//   - The block still projects to ctxHash: synced_at := the block's updated_at,
//     the time of the version the forge now holds, not now(). A write that
//     takes the row after this advance stores another updated_at, earlier or
//     later (it is its transaction's start), and stays a candidate.
//   - It does not (a write committed while the PATCH was on the wire, or it
//     is gone): synced_at := -infinity, so the row stays a candidate whatever
//     updated_at the write carried, and the next run diffs the block against
//     the base this advance wrote — the version the forge holds.
//
// The base is written only while the mapping still holds listedBase, the base
// the listing read (issue #486), or ctxHash itself: another instance's pull
// that ran after the PATCH landed found block and forge at the sent version
// and converged on it, which is what this advance records anyway (issue
// #491). Another ctxd instance on the same database can also move it to a
// third base between the section's check (TryLockPushEntity) and this
// advance: its pull converges on what the PATCH sent and then pulls a remote
// edit. (Its push cannot: the section keeps other pushes of the entity out,
// issue #491.) What the forge holds is then unknown — keeping the moved base
// is wrong when this advance's PATCH landed after the pulled edit, writing
// the listed base is wrong when the pulled edit is newer. So the
// advance records UnknownBaseHash, drops base_fields and flags the mapping
// (conflict, conflict_at): the push lists no flagged mapping, and the next
// pull's 3-way decision converges when block and forge agree (base := their
// hash, flag cleared) and keeps the conflict otherwise. The returned moved
// reports that case. synced_at is then of no account: the push lists no
// flagged mapping, and the convergence that clears the flag sets it.
//
// synced_at is compared in SQL only (the candidate filter): '-infinity' is a
// valid timestamptz, but pgx cannot scan it into a time.Time, so a reader that
// selects the column has to cast or filter it in SQL
// (TestSyncedAtIsComparedInSQLOnly holds every mention to an assignment or
// the filter).
//
// A base it writes is the version the PATCH made the forge hold, so it also
// writes that version's state into the block's metadata.forge_state
// (StampForgeState, issue #491); an unknown base writes none.
//
// With that base it records forgeUpdatedAt, the forge's updated_at the
// PATCH's answer carried, as the mapping's forge stamp (issue #509), never
// one older than the row records (GREATEST: a pull may have recorded a later
// observation of the same version meanwhile); nil — the answer carried none
// it could read, or nothing was sent — keeps the row's. Before, the stamp
// stayed at the version a pull last saw, and with the same stamp and an
// unmoved base the pull's matrix decided about a fetch older than this
// push: a spurious conflict after a later local edit, a local revert to the
// older version lost, or a step back of the block. Now such a fetch is
// older than the row's observation and writes nothing (forge.olderOrUnordered).
// A remote edit that lands in the second of the PATCH (GitHub's updated_at
// has whole seconds) carries the recorded stamp: the next pull reads the
// mapping after this advance, finds the base unmoved and pulls it; a pull
// that read the mapping before this advance and writes after it cannot
// order the two versions of that second and flags the mapping, and the pull
// after it pulls the edit and clears the flag (block and base still at the
// pushed version; the flagging run saves its cursor no further than the
// entity's stamp and no ETag, so that pull lists the entity again —
// forge.legCursor).
//
// What the row's base says of its body (body_cut) stays where the base this
// writes has the same body: a pull can have found since the section's check that
// the forge's, unsent or sent and converged on, is longer than ctx holds it.
//
// The push gate (GateSyncMap) stays as well where a pull set it since the
// section's check: it could not take in a version that landed after the PATCH,
// and the next push would send a local change over it.
//
// Locks: the block row (FOR NO KEY UPDATE, the lock StampForgeState's UPDATE
// takes — no lock upgrade), then the mapping row — the order of the pull's
// writes. The mapping row's base is compared in the UPDATE itself, on
// the row version the UPDATE locks. A mapping that is gone is no error.
// Tx-bound: the push runs it in a short transaction after the wire write, on
// the connection that holds the entity's push lock (TryLockPushEntity, issue
// #491).
//
// A flag a pull set since the section's check stays, whatever the block
// holds (issue #509): the advance knows what the forge held in the fields
// its PATCH sent when it answered, not what the forge holds since. Such a
// flag can stand for a remote edit that landed after the PATCH, which the
// flagging run fetched; that run saved its cursor no further than the
// entity's stamp and no ETag (forge.legCursor), so the next pull lists the
// entity again and decides on it — it pulls the edit and clears the flag
// where block and base hold the sent version, and clears the flag alone
// where block, base and forge agree. An advance that cleared the flag (the
// first form of this change, where the block still held the sent version)
// left the remote edit behind a 304 or a since past it, and a later local
// edit was pushed over it without a flag.
//
// A row it writes loses its forge snapshot (metadata.forge_seen, issue
// #509): a pull that flagged the row while the PATCH was on the wire saw a
// forge version from before or after the PATCH landed, and which one the
// forge holds now is not known — a resolution then keeps the local version
// against an unknown base (a full push) instead of a stale one.
//
// A remote edit that brought the forge back to the listed base after the
// PATCH landed, seen by a pull before this advance, is flagged here (issue
// #509): the row still holds the listed base, and its forge_updated_at — the
// pull recorded that observation (a ctx-ahead read with a newer fetch) — is
// later than the PATCH's answer, so the forge held the base's content after
// this write. The base becomes the sent version as always, the flag goes on,
// and the flag's forge snapshot is that observation (the listed base's
// fields, hash and stamp), so the resolve surface lists both sides and
// keeping the local version pushes it again. The pull that saw it held its
// leg's cursor and its next run pulls the revert and clears the flag; when
// another run of that instance read the entity again before this advance
// (the same stamp, no hold) and saved its cursor past it, the flag keeps the
// revert visible instead of the sent version standing over it unseen. moved
// reports this case too (the push counts a conflict).
//
// sent says that a wire write carried ctxHash (false: the advance alone, the
// listed block projecting to its base already, or only a never-pushed field
// diverging). An advance without a wire write writes only while the row still holds
// listedBase (issue #509): it sent nothing, so a base a pull moved since the
// section's check is the forge's own, and there is nothing to record, flag
// or stamp — before, it recorded the base unknown and flagged the mapping as
// if a PATCH had been on the wire. It stamps metadata.forge_state only with
// a base it wrote.
//
// An observation of the forge younger than the PATCH's answer survives the
// advance (issue #509, the follow-up list of 2026-11-23): a forge snapshot
// whose stamp lies after forgeUpdatedAt — a pull flagged the row over a
// remote edit that landed after the PATCH — stays as the flag's forge side,
// so the resolve surface lists it and keeping the local version diffs the
// block against it and pushes it. Dropped, a local resolution kept the sent
// version as the base, and the next fetch of the remote edit — at the stamp
// the row records, the base unmoved — pulled it over the block although the
// local version was chosen. Where the base moved to a third version, that
// version is such an observation when its stamp lies after the answer (a
// pull applied or converged on it after the PATCH landed), and it becomes
// the flag's forge side unless a younger snapshot is there. An observation
// at or before the answer's stamp, or any without an answer stamp, is
// dropped as before: what the forge holds since the PATCH is not known.
//
// hold is set when the advance recorded the base unknown: the stamp of the
// newest forge version the row and the PATCH's answer know (the later of
// the two; zero for none). The caller holds the entity's fetch leg there
// (store.HoldFetchCursor, issue #509): another instance's run that listed
// the entity between the PATCH's landing and this advance found nothing to
// decide and may have saved its cursor past it, and the flag on a row whose
// block and forge agree — or whose forge version no flag recorded — stood
// for good; the held listing converges or records the forge's version.
// The advance also marks that hold as pending on the row it writes
// (metadata.hold_pending: the same stamp, null for zero), in its own
// transaction: the hold takes the project row, which may not come after the
// block and the mapping row, so it is written in a transaction of its own
// after this one — and a hold write that fails, or a process that ends
// between the two, leaves the mark, from which the next run of any instance
// sets the hold (LockPendingHolds, issue #509). The hold write drops it.
func AdvancePushBase(ctx context.Context, tx pgx.Tx, blockID, listedBase, ctxHash string, ctxFields json.RawMessage, forgeUpdatedAt *time.Time, sent bool, project PushProjection) (moved bool, hold *time.Time, err error) {
	at, holds, err := lockPushed(ctx, tx, blockID, ctxHash, project)
	if err != nil {
		return false, nil, fmt.Errorf("store: advance push base: %w", err)
	}
	// In SET every column reference reads the row as it was before this
	// UPDATE, so every expression tests the stored base: the listed one ($6)
	// or the version the PATCH sent ($2), on which another instance's pull
	// may have converged in the meantime.
	// reverted (R below): a pull saw the forge after this PATCH landed — its
	// observation is later than the PATCH's answer — holding the listed
	// base's content, while the row still holds that base (issue #509).
	// Only an observation of the base's content counts: a flag the pull set
	// in the window raises the stamp too, over other content, and keeps it
	// in forge_seen — that is a divergence, not a revert. So is the version a
	// pull could not take in, which raises the stamp behind the gate
	// (GateSyncMap). A row without a forge stamp (a stamp reset, a mapping from
	// before stamps were kept) holds no observation: the comparison is false,
	// not NULL — a NULL here made conflict NULL and the advance failed (23502)
	// after the PATCH.
	// The SET expressions read the row as it was; RETURNING reads the row
	// as written unless a column is old-qualified, and there base_hash is
	// the sent version already — so the RETURNING copy reads old.
	revertedOf := func(row string) string {
		return `($9 AND ` + row + `base_hash = $6 AND ` + row + `base_hash <> $2 AND COALESCE(` + row + `forge_updated_at > $8::timestamptz, false)
		AND COALESCE(` + row + `metadata->'forge_seen'->>'hash', ` + row + `base_hash) = ` + row + `base_hash
		AND NOT ` + row + `synced_at = 'infinity'::timestamptz)`
	}
	reverted := revertedOf("")
	const written = `(metadata || CASE WHEN metadata->'base_fields' ? 'body_cut' AND metadata->'base_fields'->'body' = $3::jsonb->'base_fields'->'body'
		THEN jsonb_set($3::jsonb, '{base_fields,body_cut}', metadata->'base_fields'->'body_cut') ELSE $3::jsonb END)`
	// younger (Y below): the row's forge snapshot, or for a moved base the
	// base itself, is an observation later than the PATCH's answer
	// ($8; none without an answer stamp — the comparison is false, not NULL).
	const seenYounger = `COALESCE((metadata->'forge_seen'->>'at')::timestamptz > $8::timestamptz, false)`
	const baseYounger = `COALESCE(forge_updated_at > $8::timestamptz, false)`
	var revert bool
	var newest *time.Time
	err = tx.QueryRow(ctx, `
		UPDATE context_project_sync_map
		   SET base_hash = CASE WHEN base_hash IN ($6, $2) THEN $2 ELSE $7 END,
		       synced_at = CASE WHEN synced_at = 'infinity'::timestamptz THEN 'infinity'::timestamptz
		                        WHEN $4 THEN $5::timestamptz ELSE '-infinity'::timestamptz END,
		       metadata = CASE WHEN `+reverted+`
		                       THEN `+written+` || jsonb_build_object('forge_seen', jsonb_build_object(
		                              'fields', metadata->'base_fields', 'hash', base_hash, 'at', `+utcJSON(`forge_updated_at`)+`))
		                       WHEN base_hash IN ($6, $2) AND `+seenYounger+` THEN `+written+`
		                       WHEN base_hash IN ($6, $2) THEN `+written+` - 'forge_seen'
		                       WHEN `+seenYounger+` THEN metadata - 'base_fields'
		                       WHEN `+baseYounger+`
		                       THEN (metadata - 'base_fields') || jsonb_build_object('forge_seen', jsonb_build_object(
		                              'fields', metadata->'base_fields', 'hash', base_hash, 'at', `+utcJSON(`forge_updated_at`)+`))
		                       ELSE (metadata - 'base_fields') - 'forge_seen' END
		                  || CASE WHEN base_hash NOT IN ($6, $2)
		                          THEN jsonb_build_object('hold_pending', `+utcJSON(`GREATEST(forge_updated_at, $8::timestamptz)`)+`)
		                          ELSE '{}'::jsonb END,
		       forge_updated_at = CASE WHEN base_hash IN ($6, $2) THEN GREATEST(forge_updated_at, $8::timestamptz) ELSE forge_updated_at END,
		       conflict = conflict OR base_hash NOT IN ($6, $2) OR `+reverted+`,
		       conflict_at = CASE WHEN base_hash IN ($6, $2) AND NOT `+reverted+` THEN conflict_at ELSE COALESCE(conflict_at, now()) END
		 WHERE block_id = $1::uuid AND ($9 OR base_hash = $6)
		RETURNING old.base_hash NOT IN ($6, $2), `+revertedOf("old.")+`, GREATEST(old.forge_updated_at, $8::timestamptz)`,
		blockID, ctxHash, baseFieldsMeta(ctxFields), holds, at, listedBase, UnknownBaseHash, forgeUpdatedAt, sent).Scan(&moved, &revert, &newest)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		// The mapping is gone, or an advance without a wire write found the
		// base moved off the listed one: nothing to record.
		return false, nil, nil
	case err != nil:
		return false, nil, fmt.Errorf("store: advance push base: %w", err)
	}
	if moved {
		if newest == nil {
			newest = &time.Time{}
		}
		return true, newest, nil
	}
	return revert, nil, StampForgeState(ctx, tx, blockID, ctxFields)
}

// PendingHold is a hold a push advance marked on a mapping row
// (metadata.hold_pending, AdvancePushBase) that no hold write has set yet:
// the entity's kind and the stamp to hold its fetch leg at (zero: the whole
// leg).
type PendingHold struct {
	BlockID, EntityKind string
	At                  time.Time
}

// pendingHoldsWhere selects a project's pending holds. A mark is only ever
// on a flagged row (the advance that sets it flags the row, and every write
// that clears a flag drops it), so the partial index idx_sync_map_conflict
// (project_id) WHERE conflict reads only the project's flagged rows — not a
// scan of its mappings.
const pendingHoldsWhere = `project_id = $1::uuid AND conflict AND metadata ? 'hold_pending'`

// HasPendingHolds reports whether a project has a pending hold — the check
// each sync run makes before it reads its cursor.
func HasPendingHolds(ctx context.Context, pool *pgxpool.Pool, projectID string) (bool, error) {
	var found bool
	if err := pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM context_project_sync_map WHERE `+pendingHoldsWhere+`)`, projectID).Scan(&found); err != nil {
		return false, fmt.Errorf("store: pending holds: %w", err)
	}
	return found, nil
}

// LockPendingHolds locks a project's mapping rows that carry a pending hold
// (FOR NO KEY UPDATE) and returns their holds. The caller holds the project
// row (LockProjectForCursor) — the mapping rows come after it, the order of
// a resolution and a stamp reset — sets the holds (HoldFetchCursor) and
// drops the marks (DropPendingHolds) in the same transaction.
func LockPendingHolds(ctx context.Context, tx pgx.Tx, projectID string) ([]PendingHold, error) {
	if err := lockSyncMaps(ctx, tx, projectID); err != nil {
		return nil, err
	}
	rows, err := tx.Query(ctx, `
		SELECT block_id::text, entity_kind, (metadata->>'hold_pending')::timestamptz
		  FROM context_project_sync_map WHERE `+pendingHoldsWhere+`
		   FOR NO KEY UPDATE`, projectID)
	if err != nil {
		return nil, fmt.Errorf("store: lock pending holds: %w", err)
	}
	defer rows.Close()
	var out []PendingHold
	for rows.Next() {
		var h PendingHold
		var at *time.Time
		if err := rows.Scan(&h.BlockID, &h.EntityKind, &at); err != nil {
			return nil, fmt.Errorf("store: lock pending holds: %w", err)
		}
		if at != nil {
			h.At = *at
		}
		out = append(out, h)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: lock pending holds: %w", err)
	}
	return out, nil
}

// PendingHoldOf is the pending hold of one mapping row the caller locked
// (ok=false for none).
func PendingHoldOf(ctx context.Context, tx pgx.Tx, blockID string) (at time.Time, ok bool, err error) {
	var stamp *time.Time
	err = tx.QueryRow(ctx, `
		SELECT (metadata->>'hold_pending')::timestamptz FROM context_project_sync_map
		 WHERE block_id = $1::uuid AND metadata ? 'hold_pending'`, blockID).Scan(&stamp)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return time.Time{}, false, nil
	case err != nil:
		return time.Time{}, false, fmt.Errorf("store: pending hold: %w", err)
	}
	if stamp != nil {
		at = *stamp
	}
	return at, true, nil
}

// DropPendingHolds drops the pending-hold marks of the given mapping rows
// once their holds are set, in the caller's transaction.
func DropPendingHolds(ctx context.Context, tx pgx.Tx, blockIDs []string) error {
	if _, err := tx.Exec(ctx, `
		UPDATE context_project_sync_map SET metadata = metadata - 'hold_pending'
		 WHERE block_id = ANY($1::uuid[]) AND metadata ? 'hold_pending'`, blockIDs); err != nil {
		return fmt.Errorf("store: drop pending holds: %w", err)
	}
	return nil
}

// PushSkip names why a push section leaves an entity to the next run; ""
// means the section may write (TryLockPushEntity).
type PushSkip string

const (
	// PushSkipInFlight: another session holds the entity's push lock — an
	// instance whose wire write of the entity may be on its way now.
	PushSkipInFlight PushSkip = "in flight"
	// PushSkipOvertaken: the mapping's base moved since the push listed the
	// entity — another instance wrote it since, or a pull moved it or found its
	// body to be cut.
	PushSkipOvertaken PushSkip = "overtaken"
	// PushSkipFlagged: the mapping was flagged since the listing (a pull saw
	// both sides move).
	PushSkipFlagged PushSkip = "flagged"
	// PushSkipGone: the mapping row is gone.
	PushSkipGone PushSkip = "gone"
	// PushSkipGated: a remote resolution since the listing keeps the push
	// away until a pull decided over the entity (issue #509) — the base the
	// resolution wrote can equal the listed one, so the base check alone
	// lets a pass that listed the entity before it send its listing.
	PushSkipGated PushSkip = "gated"
	// PushSkipCreating: a create of the draft was sent, and the forge does not
	// say yet what became of it (PendingCreate).
	PushSkipCreating PushSkip = "creating"
)

// pushLockSQL and pushUnlockSQL take and give back the advisory lock of one
// entity's push section: the two-key form, class key first, keyed on the
// block id in its canonical spelling (::uuid::text), so an id sent in upper
// case names the lock the push holds (issue #509) — the key of a lower-case
// id is the one the release before took.
const (
	pushLockSQL   = `SELECT pg_try_advisory_lock(hashtext('ctx:forge-push'), hashtext($1::uuid::text))`
	pushUnlockSQL = `SELECT pg_advisory_unlock(hashtext('ctx:forge-push'), hashtext($1::uuid::text))`
)

// TryLockPushEntity opens the push's section of one entity on conn, a
// connection the caller holds out of the pool with no transaction open on
// it: it takes the entity's push lock — a session-level advisory lock keyed
// on the block id — without waiting, and answers why the section may not
// write (skip, "" when it may): the lock was held by another session, or the
// mapping row is no longer the candidate the push's listing read — at
// listedBase, the base the listing saw, its body cut only where the listing
// knew it (listedCut: no hash carries it), and not conflict-flagged (issue
// #491). locked reports that this call holds the lock now; the caller gives
// it back with UnlockPushEntity on the same connection, whatever skip says.
//
// The push writes an entity to the forge and records that write (the
// advance) under the lock, so two ctxd instances never have the writes of
// one entity in flight at once. Without it, B's PATCH and advance of a newer
// local version could run while A's PATCH of an older one was on the wire;
// A's landing last left the forge at the older version, and a pull in
// between found the block at B's base and the forge ahead of it, and wrote
// the older version over the newer one on both sides.
//
// A session-level lock, not a transaction-level one: the wire write runs
// between the lock and the advance, and a transaction kept open across it
// held a snapshot (backend_xmin, the vacuum horizon of the whole database)
// and an AccessShareLock on context_project_sync_map for as long as the
// forge took to answer — an ALTER TABLE on the table queued behind it, and
// every later access of the table behind the ALTER. The base check below
// runs in a statement of its own after the lock is held, so it sees the row
// as the previous holder left it.
//
// A skip leaves the entity to the caller's next run, which lists it again
// against the row it finds. Not waiting is the bound: no push leg waits on
// another one's wire call, however long that one hangs. err with locked =
// false means the lock statement's outcome is unknown; the caller closes the
// connection, so a lock it may hold ends with the session.
func TryLockPushEntity(ctx context.Context, conn *pgxpool.Conn, blockID, listedBase string, listedCut bool) (locked bool, skip PushSkip, err error) {
	if err := conn.QueryRow(ctx, pushLockSQL, blockID).Scan(&locked); err != nil {
		return false, "", fmt.Errorf("store: push lock: %w", err)
	}
	if !locked {
		return false, PushSkipInFlight, nil
	}
	var base string
	var conflict, gated, cut bool
	err = conn.QueryRow(ctx,
		`SELECT base_hash, conflict, COALESCE((metadata->'base_fields'->>'body_cut')::boolean, false), synced_at = 'infinity'::timestamptz FROM context_project_sync_map WHERE block_id = $1::uuid`, blockID).Scan(&base, &conflict, &cut, &gated)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return true, PushSkipGone, nil
	case err != nil:
		return true, "", fmt.Errorf("store: push lock: read base: %w", err)
	case base != listedBase || cut && !listedCut:
		return true, PushSkipOvertaken, nil
	case conflict:
		return true, PushSkipFlagged, nil
	case gated:
		return true, PushSkipGated, nil
	}
	return true, "", nil
}

// TryPushLock takes the entity's push lock on conn without waiting — the
// lock a push section holds from before its wire write until its advance
// committed (TryLockPushEntity) — and answers whether this session holds it
// now. The resolve surface takes it before it writes the mapping (issue
// #509), so no resolution lands while a PATCH of the entity is on the wire.
// err means the outcome is unknown; the caller closes the connection.
func TryPushLock(ctx context.Context, conn *pgxpool.Conn, blockID string) (bool, error) {
	var locked bool
	if err := conn.QueryRow(ctx, pushLockSQL, blockID).Scan(&locked); err != nil {
		return false, fmt.Errorf("store: push lock: %w", err)
	}
	return locked, nil
}

// UnlockPushEntity gives back the push lock TryLockPushEntity took on conn
// and answers whether the session held it.
func UnlockPushEntity(ctx context.Context, conn *pgxpool.Conn, blockID string) (bool, error) {
	var released bool
	if err := conn.QueryRow(ctx, pushUnlockSQL, blockID).Scan(&released); err != nil {
		return false, fmt.Errorf("store: push unlock: %w", err)
	}
	return released, nil
}

// FlagPushConflict flags a mapping conflict from the push side (a truncated body
// that diverged locally — pushing it would overwrite up to ~15 KB of forge
// content, §4.5.2 data-loss guard). Reuses the 3-way conflict primitive so the
// surface (forge-sync-status/CLI/UI) is identical to a pull-side conflict.
func FlagPushConflict(ctx context.Context, pool *pgxpool.Pool, blockID string, at time.Time) error {
	return pgxdb.Write(ctx, pool, pgxdb.Stages{}, func(tx pgx.Tx) error {
		return FlagSyncMapConflict(ctx, tx, blockID, at, nil)
	})
}
