package store

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/pgxdb"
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
// pass is for the rest. A row without block_ids that predates the purge ($2,
// the database's now(); a row's created_at is its start on the same clock,
// callarchive/record's dbClock) goes only when the purge takes the whole
// scope ($4): such a row is a call whose prompt shows no block (a query's
// translation or temporal check, a daily report of counts, #680), so a
// filtered purge has deleted nothing it shows. The recorder writes a row only while every block of it exists,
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
// migration 204 has no archive. A row without block ids still on its way to
// the writer when the pass runs is not written: the writer reads the
// purge's audit row under the scope's gate (HoldArchiveScopes), which the
// purge took exclusively before this pass (waitArchiveScope).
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
//
// Before its batches it waits for the inserts that hold the archive gate of
// a tenant owning one of scopes (waitArchiveTenants): a row that read the
// opt-out before it was set and is still on its way into the table —
// waiting for a lock on a block it shows — is committed before the first
// batch reads, and the batches delete it; every insert that takes the gate
// later reads an opt-out that committed before the clear began (#751 point
// 2).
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
	if err := waitArchiveTenants(ctx, pool, scopes); err != nil {
		return 0, err
	}
	return drainBatched(ctx, pool, clearCallArchiveSQL, scopes, pruneBatchSize)
}

// The archive gate of a tenant (#751 point 2): an advisory lock per tenant
// that marks the inserts of call archive rows in flight, so that a clear of
// the archive can wait for them. The writer takes it (shared, never
// contended: nothing takes it exclusively) for each tenant of a row
// (QueueArchiveTenantGates) before it reads whether one of them opted out
// (archive.opt_out), in a statement of its own after the gates, and holds it
// to its commit; the insert may wait after that read for a lock on a block
// the row shows. A clear reads which transactions hold the gate of a tenant
// of its scopes and waits until each of them has ended, before its first
// batch (waitArchiveTenants): their rows are committed by then and the
// batches see them, and an insert that took the gate after that read reads
// every opt-out that committed before the clear. The clear queues no lock:
// an exclusive request would hold every later insert of the tenant behind
// an insert that waits for a block (up to its insert timeout), and with
// them the writer's slots that every tenant shares. Only the writer's
// inserts hold this gate — not the run gate (HoldRunTenant), whose holders
// include runs that write for minutes. A hash collision of two tenants
// costs waiting, not a wrong answer.
const archiveTenantSharedSQL = `SELECT pg_advisory_xact_lock_shared(hashtext('ctx:archive-tenant'), hashtext($1::uuid::text))`

// QueueArchiveTenantGates queues, in b, the archive gate of each of tenants
// (shared) for the insert of a call archive row; the caller reads one
// result per tenant before its next statements. The gates hold until the
// transaction ends.
func QueueArchiveTenantGates(b *pgx.Batch, tenants []string) {
	for _, t := range tenants {
		b.Queue(archiveTenantSharedSQL, t)
	}
}

// archiveTenantHoldersSQL is the transactions (pg_locks.virtualtransaction,
// unique among the running ones) that hold the archive gate of one of the
// tenants owning a scope of $1 — a two-key advisory lock shows its keys as
// classid and objid, objsubid 2. With $2 (not NULL) only those of them.
// pg_locks shows the advisory locks of every database of the cluster, and
// only this database's are its archive's gates (#751 point 4): a holder of
// the same keys in another database made a clear wait for it.
const archiveTenantHoldersSQL = `SELECT DISTINCT l.virtualtransaction FROM pg_locks l
 WHERE l.locktype = 'advisory' AND l.granted AND l.objsubid = 2
   AND l.database = (SELECT oid FROM pg_database WHERE datname = current_database())
   AND l.classid = hashtext('ctx:archive-tenant')::oid
   AND l.objid IN (SELECT hashtext(ts.tenant_id::text)::oid FROM context_tenant_scopes ts WHERE ts.scope = ANY($1::text[]))
   AND ($2::text[] IS NULL OR l.virtualtransaction = ANY($2::text[]))`

// archiveTenantPoll is the interval at which a clear looks whether the
// inserts it waits for have ended; each ends within its insert timeout.
const archiveTenantPoll = 20 * time.Millisecond

// waitArchiveTenants waits until every transaction that holds the archive
// gate of a tenant owning one of scopes when it looks has ended: every
// insert of a row of those tenants that had taken its gate has committed
// (or rolled back) when it returns. It takes no lock and holds no later
// insert back. A scope of no tenant has no gate: the writer writes no row
// for it.
func waitArchiveTenants(ctx context.Context, pool *pgxpool.Pool, scopes []string) error {
	holders := func(of []string) ([]string, error) {
		rows, err := pool.Query(ctx, archiveTenantHoldersSQL, scopes, of)
		if err != nil {
			return nil, fmt.Errorf("store: clear archive gate: %w", err)
		}
		out, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			return nil, fmt.Errorf("store: clear archive gate: %w", err)
		}
		return out, nil
	}
	waiting, err := holders(nil)
	if err != nil {
		return err
	}
	tick := time.NewTicker(archiveTenantPoll)
	defer tick.Stop()
	for len(waiting) > 0 {
		select {
		case <-ctx.Done():
			return fmt.Errorf("store: clear archive gate: %d insert(s) in flight: %w", len(waiting), ctx.Err())
		case <-tick.C:
		}
		if waiting, err = holders(waiting); err != nil {
			return err
		}
	}
	return nil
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

// countArchiveWithoutBlocksSQL counts the rows of the scope $1 without block
// ids that predate $2: what an unfiltered purge's pass deletes beyond the
// rows of its blocks (GIN idx_call_archive_scopes).
const countArchiveWithoutBlocksSQL = `SELECT count(*) FROM context_call_archive a
 WHERE a.scopes @> ARRAY[$1::text] AND a.block_ids IS NULL AND a.created_at <= $2`

// countCallArchiveWithoutBlocks is the dry run's count of the rows above
// (PurgeCounts.CallArchive); 0 on a schema before migration 204.
func countCallArchiveWithoutBlocks(ctx context.Context, pool *pgxpool.Pool, scope string, asOf time.Time) (int64, error) {
	have, err := pruneExisting(ctx, pool, []string{"context_call_archive"})
	if err != nil {
		return 0, err
	}
	if !have["context_call_archive"] {
		return 0, nil
	}
	var n int64
	if err := pool.QueryRow(ctx, countArchiveWithoutBlocksSQL, scope, asOf).Scan(&n); err != nil {
		return 0, fmt.Errorf("store: purge count call archive: %w", err)
	}
	return n, nil
}

// The archive gate of a scope (#716): an advisory lock per scope name that
// orders an unfiltered scope purge against the inserts of call archive rows
// without block ids. A row that shows blocks needs none: the writer holds
// its blocks (key share) and a purge's delete of one of them waits for it.
// A row without block ids holds nothing a purge deletes, so before this
// gate a row that began before the purge's as_of and reached the writer
// after the purge's archive pass stayed. The writer takes the gate shared
// for each scope of such a row (HoldArchiveScopes) and then reads, in a
// statement of its own, whether an unfiltered purge of one of them counted
// at or after the row's start; the purge writes that audit row before its
// first delete and takes the gate exclusively once (waitArchiveScope)
// before its archive pass. An insert that held the gate before commits
// before the pass and the pass deletes its row; an insert after it reads
// the audit row and is not written. A hash collision of two scopes costs
// waiting, not a wrong answer.
const (
	archiveScopeSharedSQL    = `SELECT pg_advisory_xact_lock_shared(hashtext('ctx:archive-scope'), hashtext($1::text))`
	archiveScopeExclusiveSQL = `SELECT pg_advisory_xact_lock(hashtext('ctx:archive-scope'), hashtext($1::text))`
)

// archiveScopePurgedSQL: an unfiltered purge (its audit row's filter is
// empty) of one of the scopes $1 counted at or after $2. The audit row is
// written after the count, so its created_at bounds the range of
// idx_settings_audit_key (entity_key, created_at).
const archiveScopePurgedSQL = `SELECT EXISTS (SELECT 1 FROM context_settings_audit a
 WHERE a.entity_key = ANY($1::text[]) AND a.entity_type = 'scope_purge' AND a.action = 'purge'
   AND a.created_at >= $2 AND a.new_value->'filter' = '{}'::jsonb
   AND (a.new_value->>'as_of')::timestamptz >= $2)`

// ErrArchiveScopePurged: an unfiltered purge of a scope of the row counted
// after the row's call began; the row is not written.
var ErrArchiveScopePurged = errors.New("store: an unfiltered purge of the row's scope ran after its call began")

// HoldArchiveScopes takes, in tx, the archive gate of each of scopes
// (shared, in name order) for the insert of a call archive row without
// block ids whose call began at start (on the database's clock, the clock
// of a purge's as_of: callarchive/record's dbClock), and answers
// ErrArchiveScopePurged when an unfiltered purge of one of them counted at
// or after start (the row predates its as_of, and the purge's pass deletes
// such rows). The gates hold until tx ends.
func HoldArchiveScopes(ctx context.Context, tx pgx.Tx, scopes []string, start time.Time) error {
	sorted := slices.Sorted(slices.Values(scopes))
	sorted = slices.Compact(sorted)
	// One round trip (HoldRunTenant's form): the gates, then the read in a
	// statement of its own, whose snapshot is taken after every gate was
	// granted.
	b := &pgx.Batch{}
	for _, sc := range sorted {
		b.Queue(archiveScopeSharedSQL, sc)
	}
	b.Queue(archiveScopePurgedSQL, sorted, start)
	br := tx.SendBatch(ctx, b)
	var lockErr error
	for range sorted {
		if _, err := br.Exec(); err != nil && lockErr == nil {
			lockErr = err
		}
	}
	var purged bool
	readErr := br.QueryRow().Scan(&purged)
	closeErr := br.Close()
	switch {
	case lockErr != nil:
		return fmt.Errorf("store: archive scope gate: %w", lockErr)
	case readErr != nil:
		return fmt.Errorf("store: archive scope purged: %w", readErr)
	case closeErr != nil:
		return fmt.Errorf("store: archive scope gate: %w", closeErr)
	case purged:
		return ErrArchiveScopePurged
	}
	return nil
}

// waitArchiveScope takes the scope's archive gate exclusively and lets it go:
// every insert that held it shared has committed (or rolled back) when it
// returns, and every later one reads the purge's audit row.
func waitArchiveScope(ctx context.Context, pool *pgxpool.Pool, scope string) error {
	return pgxdb.Write(ctx, pool, pgxdb.At("store: purge archive gate"), func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, archiveScopeExclusiveSQL, scope); err != nil {
			return fmt.Errorf("store: purge archive gate: %w", err)
		}
		return nil
	})
}
