package store

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// pruneCallArchiveSQL deletes up to $2 rows of the call archive (migration
// 204, issue #677) that name a scope of $1 the tenant $3 still owns — the
// pruneScopeDeletes form for a table whose rows name several scopes
// (scopes text[], GIN idx_call_archive_scopes). Keyed by the primary key,
// not by ctid: the table is a hypertable, and a ctid is unique only within
// one chunk, so "ctid IN (…)" would also hit rows of other chunks — rows of
// other tenants.
const pruneCallArchiveSQL = `DELETE FROM context_call_archive WHERE (id, created_at) IN (
 SELECT a.id, a.created_at FROM context_call_archive a
  WHERE a.scopes && $1::text[]
    AND a.scopes && ARRAY(SELECT ts.scope::text FROM context_tenant_scopes ts WHERE ts.tenant_id = $3::uuid AND ts.scope = ANY($1::text[]))
  LIMIT $2)`

// pruneCallArchive drains the call archive's rows that name one of the
// tenant's scopes, in batches (the prune's pass, after the scope-carried
// tables). A row of several tenants goes with the first of them deleted. A
// schema before migration 204 has no archive. The recorder writes a row only
// under the run gate of every tenant it names (callarchive/record), which the
// prune's first step took exclusively, so nothing arrives after this pass;
// the closing rounds sweep it once more anyway (pruneScopeSweeps).
func pruneCallArchive(ctx context.Context, pool *pgxpool.Pool, tenantID string, scopes []string) error {
	have, err := pruneExisting(ctx, pool, []string{"context_call_archive"})
	if err != nil {
		return err
	}
	if !have["context_call_archive"] {
		return nil
	}
	if err := pruneDrain(ctx, pool, pruneCallArchiveSQL, scopes, tenantID); err != nil {
		return fmt.Errorf("store: prune context_call_archive: %w", err)
	}
	return nil
}

// purgeCallArchiveSQL deletes up to $3 rows of the call archive that name the
// scope $1 and show a block that no longer exists. The rows of the blocks a
// purge deletes went with them in their batch (deleteArchiveOfBlocks); this
// pass is for the rest. A row without block_ids that predates the purge ($2)
// goes only when the purge takes the whole scope ($4): such a row is a call
// whose prompt shows no block (a query's translation or temporal check, a
// daily report of counts, #680), so a filtered purge has deleted nothing it
// shows. The recorder writes a row only while every block of it exists,
// under a key-share lock the purge's delete waits for (callarchive/record),
// so a row committed after this pass names no deleted block.
const purgeCallArchiveSQL = `DELETE FROM context_call_archive WHERE (id, created_at) IN (
 SELECT a.id, a.created_at FROM context_call_archive a
  WHERE a.scopes @> ARRAY[$1::text]
    AND CASE WHEN a.block_ids IS NULL THEN $4::bool AND a.created_at <= $2
             ELSE EXISTS (SELECT 1 FROM unnest(a.block_ids) AS x(id)
                           WHERE NOT EXISTS (SELECT 1 FROM context_blocks b WHERE b.id = x.id)) END
  LIMIT $3)`

// purgeCallArchive is the scope purge's pass over the call archive, after
// its blocks: it removes, in batches, every row that showed a block the
// purge deleted, and with unfiltered (the whole scope) the scope's rows that
// show no block; it returns how many. A filtered purge leaves the rows of
// the scope's other blocks and the rows that show none. A schema before
// migration 204 has no archive.
func purgeCallArchive(ctx context.Context, pool *pgxpool.Pool, scope string, asOf time.Time, unfiltered bool) (int64, error) {
	have, err := pruneExisting(ctx, pool, []string{"context_call_archive"})
	if err != nil {
		return 0, err
	}
	if !have["context_call_archive"] {
		return 0, nil
	}
	return drainBatched(ctx, pool, purgeCallArchiveSQL, scope, asOf, pruneBatchSize, unfiltered)
}

// ClearCallArchive deletes every call archive row that names one of scopes
// and returns how many — the explicit way to empty a tenant's or a scope's
// recorded calls (ctx-callarchive clear). An opt-out (archive.opt_out) only
// stops new rows; this removes the old ones. It does not stop recording: a
// tenant still listed in archive.tenants records again from its next call.
// Batched, so no lock or WAL burst spans the whole table.
func ClearCallArchive(ctx context.Context, pool *pgxpool.Pool, scopes []string) (int64, error) {
	if len(scopes) == 0 {
		return 0, nil
	}
	have, err := pruneExisting(ctx, pool, []string{"context_call_archive"})
	if err != nil {
		return 0, err
	}
	if !have["context_call_archive"] {
		return 0, nil
	}
	return drainBatched(ctx, pool, clearCallArchiveSQL, scopes, pruneBatchSize)
}

// clearCallArchiveSQL deletes up to $2 rows that name one of the scopes $1.
const clearCallArchiveSQL = `DELETE FROM context_call_archive WHERE (id, created_at) IN (
 SELECT a.id, a.created_at FROM context_call_archive a WHERE a.scopes && $1::text[] LIMIT $2)`

// archiveOfBlocksSQL deletes every call archive row that shows one of the
// blocks $1 — whichever scopes the row names: a block recorded in one scope
// and moved to another before its delete is found by its id
// (idx_call_archive_block_ids, GIN).
const archiveOfBlocksSQL = `DELETE FROM context_call_archive WHERE block_ids && $1::uuid[]`

// deleteArchiveOfBlocks is the hard block delete's own pass over the call
// archive (migration 204), in the delete's transaction: every row that shows
// one of ids goes with them (store.PurgeScope's batches, the tenant delete's
// block batches). The recorder writes a row under a key-share lock on every
// block it shows (callarchive/record), which the block DELETE waits for: a
// row committed before the delete is visible to this statement, which runs
// after it in the same READ COMMITTED transaction; a row after it finds a
// block gone and is not written. A schema before migration 204 has no
// archive. It returns the rows deleted.
func deleteArchiveOfBlocks(ctx context.Context, tx pgx.Tx, ids []string) (int64, error) {
	if len(ids) == 0 {
		return 0, nil
	}
	have, err := pruneExisting(ctx, tx, []string{"context_call_archive"})
	if err != nil {
		return 0, err
	}
	if !have["context_call_archive"] {
		return 0, nil
	}
	tag, err := tx.Exec(ctx, archiveOfBlocksSQL, ids)
	if err != nil {
		return 0, fmt.Errorf("store: delete the call archive rows of deleted blocks: %w", err)
	}
	return tag.RowsAffected(), nil
}
