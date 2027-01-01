package store

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/pgxdb"
)

// The passes over the call archive (migration 204, issue #677): the tenant
// delete's, the scope purge's and the clear's. Each deletes the rows a
// condition names, in batches, so that no lock and no WAL burst spans the
// whole table.
//
// The condition is read once, for the whole pass (#698 point J): a cursor
// WITH HOLD keeps the keys of its rows, on the pass's connection and past
// the read's transaction, so no snapshot stays open while the batches run.
// Before, every batch read the condition again from the first row on: a pass
// over a scope of 200 000 rows, half of them to stay, took 70 to 104 s (3.2 s
// since), and the time grew with the square of the rows. Rows that come in after that read
// are not the pass's: the writer writes none that the purge or the tenant
// delete would have to take (HoldArchiveScopes, TryRunTenant), the closing
// rounds of a tenant delete run the pass again, and a clear does not end
// recording.
//
// A batch locks its rows in the order of (created_at, id) before it deletes
// them: two passes that meet on rows of several scopes (point C: the rows of
// a /v1 consumer without a tenant scope name every scope of its tenant) wait
// for each other instead of closing a cycle. It finds them by the primary
// key within the batch's span of created_at, which keeps the statement on
// the chunks of that span; not by ctid: a ctid is unique only within one
// chunk, so "ctid IN (…)" would also hit rows of other chunks — rows of
// other tenants.
const (
	archiveDrainHead = `DECLARE archive_pass NO SCROLL CURSOR WITH HOLD FOR
 SELECT a.id::text, a.created_at FROM context_call_archive a WHERE `
	archiveDrainTail = `
  ORDER BY a.created_at, a.id`

	archiveBatchSQL = `WITH d AS MATERIALIZED (
 SELECT a.id, a.created_at FROM context_call_archive a
   JOIN unnest($1::uuid[], $2::timestamptz[]) AS k(id, created_at) ON a.id = k.id AND a.created_at = k.created_at
  WHERE a.created_at BETWEEN $3 AND $4
  ORDER BY a.created_at, a.id FOR UPDATE OF a
) DELETE FROM context_call_archive x USING d
  WHERE x.id = d.id AND x.created_at = d.created_at AND x.created_at BETWEEN $3 AND $4`
)

// archivePass runs the pass sql (archiveDrainHead, a condition over args,
// archiveDrainTail) to its end and returns how many rows it deleted; 0 on a
// schema before migration 204, which has no archive. first, nil for nothing, is
// the first step of every transaction of it, the erase lock the second.
//
// order, nil for a pass that writes none, is its erasure order
// (call_archive_erasure.go): opened in the transaction that reads the condition,
// complete in one after the last batch. Every one of them names the files that
// are there: a pass that stops leaves its order open, and a file that was packed
// between two batches holds the rows of the later ones. No scope of the order is
// the tenant's any more: the pass ends without a batch.
func archivePass(ctx context.Context, pool *pgxpool.Pool, first func(context.Context, pgx.Tx) error, order *archiveOrder, sql string, args ...any) (total int64, err error) {
	have, err := pruneExisting(ctx, pool, []string{"context_call_archive", "context_call_archive_erasures"})
	if err != nil {
		return 0, err
	}
	if !have["context_call_archive"] {
		return 0, nil
	}
	if !have["context_call_archive_erasures"] {
		order = nil
	}
	// step is one transaction of the pass.
	step := func(conn *pgxpool.Conn, s pgxdb.Stages, fn func(pgx.Tx) error) error {
		return pgxdb.Write(ctx, conn, s, func(tx pgx.Tx) error {
			if first != nil {
				if err := first(ctx, tx); err != nil {
					return err
				}
			}
			if err := holdEraseLock(ctx, tx); err != nil {
				return err
			}
			if err := fn(tx); err != nil || order == nil || order.id == "" {
				return err
			}
			return order.name(ctx, tx)
		})
	}
	conn, err := pool.Acquire(ctx)
	if err != nil {
		return 0, err
	}
	defer conn.Release()
	if err := step(conn, pgxdb.At("store: call archive pass"), func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, sql, args...); err != nil || order == nil {
			return err
		}
		return order.open(ctx, tx)
	}); err != nil {
		return 0, err
	}
	defer func() {
		// The cursor belongs to the session: a connection that cannot close
		// it does not go back to the pool.
		cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if _, cerr := conn.Exec(cctx, `CLOSE archive_pass`); cerr != nil {
			_ = conn.Conn().Close(cctx)
		}
	}()
	if order != nil && order.id == "" {
		return 0, nil
	}
	type key struct {
		ID string
		At time.Time
	}
	for {
		rows, err := conn.Query(ctx, `FETCH `+strconv.Itoa(pruneBatchSize)+` FROM archive_pass`)
		if err != nil {
			return total, err
		}
		keys, err := pgx.CollectRows(rows, pgx.RowToStructByPos[key])
		if err != nil {
			return total, err
		}
		if len(keys) == 0 {
			if order == nil {
				return total, nil
			}
			return total, step(conn, pgxdb.At("store: call archive pass: complete"), func(tx pgx.Tx) error { return order.complete(ctx, tx) })
		}
		ids, ats := make([]string, len(keys)), make([]time.Time, len(keys))
		for i, k := range keys {
			ids[i], ats[i] = k.ID, k.At
		}
		// Planned for each batch: the bounds keep the plan on the chunks of
		// the batch's span, and a plan kept for every value (PostgreSQL's
		// after five runs of a prepared statement) reads all of them.
		var n int64
		if err := step(conn, pgxdb.Stages{}, func(tx pgx.Tx) error {
			tag, err := tx.Exec(ctx, archiveBatchSQL, pgx.QueryExecModeCacheDescribe, ids, ats, ats[0], ats[len(ats)-1])
			n = tag.RowsAffected()
			return err
		}); err != nil {
			return total, err
		}
		total += n
	}
}

// pruneCallArchiveSQL deletes the rows of the call archive that name a scope
// of $1 the tenant $2 still owns — the pruneScopeDeletes form for a table
// whose rows name several scopes (scopes text[], GIN idx_call_archive_scopes).
const pruneCallArchiveSQL = archiveDrainHead + `a.scopes && $1::text[]
    AND a.scopes && ARRAY(SELECT ts.scope::text FROM context_tenant_scopes ts WHERE ts.tenant_id = $2::uuid AND ts.scope = ANY($1::text[]))` + archiveDrainTail

// pruneCallArchive drains the call archive's rows that name one of the
// tenant's scopes, in batches (the prune's pass, after the scope-carried
// tables). A row of several tenants goes with the first of them deleted. The
// recorder writes a row only under the run gate of every tenant it names
// (callarchive/record), and the prune has marked the tenant and waited for
// its holders by then (awaitRunTenantWrites), so nothing arrives after this
// pass; the closing rounds sweep it once more
// anyway (pruneScopeSweeps).
func pruneCallArchive(ctx context.Context, pool *pgxpool.Pool, d archiveDeletion, scopes []string) error {
	order := &archiveOrder{archiveDeletion: d, covers: "scopes", scopes: scopes}
	if _, err := archivePass(ctx, pool, takePruneTurn, order, pruneCallArchiveSQL, scopes, d.tenantID); err != nil {
		return fmt.Errorf("store: prune context_call_archive: %w", err)
	}
	return nil
}

// ArchiveCallStartKey is the key of a call archive row's decode under which
// the writer puts the start of the row's call, on the database's clock, for
// a row without block ids (callarchive/record). created_at is the attempt's
// start: a fallback attempt that begins after a purge counted sends what its
// call read before it, and the purge's cutoff has to compare the call's
// start (#698 point G). A row written before the key existed carries none.
const ArchiveCallStartKey = "call_started_at"

// archiveCallStart is when the call of a row a without block ids began.
const archiveCallStart = `coalesce((a.decode->>'` + ArchiveCallStartKey + `')::timestamptz, a.created_at)`

// purgeCallArchiveSQL deletes the rows of the call archive that name the
// scope $1 and show a block that no longer exists. The rows of the blocks a
// purge deletes went with them in their batch (deleteArchiveOfBlocks); this
// pass is for the rest. A row without block_ids whose call began before the
// purge counted ($2, the database's now(); a row's times are on the same
// clock, callarchive/record's dbClock) goes only when the purge takes the
// whole scope ($3): such a row is a call whose prompt shows no block (a
// query's translation or temporal check, a daily report of counts, #680), so
// a filtered purge has deleted nothing it shows. The recorder writes a row
// only while every block of it exists,
// under a key-share lock the purge's delete waits for (callarchive/record),
// so a row committed after this pass names no deleted block. The blocks of
// the scope's rows that are gone are looked up once, as a set (as a rule it is
// empty: the rows of a deleted block went with it), not per row.
const purgeCallArchiveSQL = archiveDrainHead + `a.scopes @> ARRAY[$1::text]
    AND CASE WHEN a.block_ids IS NULL THEN $3::bool AND ` + archiveCallStart + ` <= $2
             ELSE a.block_ids && ARRAY(SELECT DISTINCT u.id FROM context_call_archive s CROSS JOIN LATERAL unnest(s.block_ids) AS u(id)
                                        WHERE s.scopes @> ARRAY[$1::text]
                                          AND NOT EXISTS (SELECT 1 FROM context_blocks b WHERE b.id = u.id)) END` + archiveDrainTail

// purgeCallArchive is the scope purge's pass over the call archive, after
// its blocks: it removes, in batches, every row that showed a block the
// purge deleted, and with unfiltered (the whole scope) the scope's rows that
// show no block; it returns how many. A filtered purge leaves the rows of
// the scope's other blocks and the rows that show none. A row without block
// ids still on its way to the writer when the pass runs is not written: the
// writer reads the purge's audit row under the scope's gate
// (HoldArchiveScopes), which the purge took exclusively before this pass
// (waitArchiveScope).
//
// The erasure order of an unfiltered purge covers the rows without block ids.
// The rows of the blocks have theirs from their batch, and those the pass finds
// by a block that is gone have none (call_archive_erasure.go).
func purgeCallArchive(ctx context.Context, pool *pgxpool.Pool, d archiveDeletion, scope string, asOf time.Time, unfiltered bool) (int64, error) {
	var order *archiveOrder
	if unfiltered {
		order = &archiveOrder{archiveDeletion: d, covers: "scopes_without_blocks", scopes: []string{scope}, asOf: &asOf}
	}
	return archivePass(ctx, pool, nil, order, purgeCallArchiveSQL, scope, asOf, unfiltered)
}

// ArchiveClear is one clear of the call archive.
type ArchiveClear struct {
	// TenantID is the tenant whose scopes Scopes are. Empty: the clear names a
	// scope and not whose it is, which a server admin alone may.
	TenantID string
	Scopes   []string
	Stamp    AuditStamp
	// AsOf: take only what was there at that time; nil: what is there now. It is for a
	// clear that is run again on a database that was restored from an older dump.
	AsOf *time.Time
}

// ArchiveCleared is what a clear deleted, and the files that hold more of it
// (nil: they could not be counted).
type ArchiveCleared struct {
	Rows         int64
	ColdArchives *ColdArchives
	// DeletionID is that of its orders; "": it gave none.
	DeletionID string
	// AsOf is up to when it took rows: what the same clear is given to be run again.
	// Zero: nothing was asked for, or the tenant had none of the scopes any more.
	AsOf time.Time
	// LeftByAsOf: with ArchiveClear.AsOf, the rows (call_archive) and the files
	// (cold_archives) of the scopes that it left for that time: none without a scope.
	LeftByAsOf LeftByAsOf
}

// ClearCallArchive deletes every call archive row that names one of c.Scopes
// and returns how many — the explicit way to empty a tenant's or a scope's
// recorded calls (ctx-callarchive clear). An opt-out (archive.opt_out) only
// stops new rows; this removes the old ones. It does not stop recording: a
// tenant still listed in archive.tenants records again from its next call.
// Batched, so no lock or WAL burst spans the whole table.
//
// Before its batches it waits for the inserts that hold the archive gate of
// a tenant owning one of scopes (waitArchiveTenants): a row that read the
// opt-out before it was set and is still on its way into the table is
// committed before the first batch reads, and the batches delete it; every
// insert that takes the gate later reads an opt-out that committed before the
// clear began (#751 point 2). A row that waits aside for a held lock
// (callarchive/record, park) holds no gate, and the clear does not wait for
// it: it reads the opt-out when it is tried again, and without one it is
// written after the clear like any later row.
func ClearCallArchive(ctx context.Context, pool *pgxpool.Pool, c ArchiveClear) (res ArchiveCleared, err error) {
	res.ColdArchives = &ColdArchives{}
	if c.AsOf != nil {
		res.LeftByAsOf = LeftByAsOf{"call_archive": 0, "cold_archives": 0}
	}
	if len(c.Scopes) == 0 {
		return res, nil
	}
	have, err := pruneExisting(ctx, pool, []string{"context_call_archive"})
	if err != nil {
		return res, err
	}
	if !have["context_call_archive"] {
		return res, nil
	}
	if err := CheckAsOf(ctx, pool, c.AsOf); err != nil {
		return res, err
	}
	if err := waitArchiveTenants(ctx, pool, c.Scopes); err != nil {
		return res, err
	}
	d, err := newArchiveDeletion(ctx, pool, "clear", c.TenantID, c.Stamp)
	if err != nil {
		return res, err
	}
	order := &archiveOrder{archiveDeletion: d, covers: "scopes", scopes: c.Scopes}
	order.upTo = c.AsOf
	res.Rows, err = archivePass(ctx, pool, nil, order, clearCallArchiveSQL, c.Scopes, c.TenantID, c.AsOf)
	res.AsOf, res.DeletionID = order.at, order.archiveDeletion.id
	res.ColdArchives = coldArchives(ctx, pool, countDeletionFilesSQL, order.archiveDeletion.id)
	if err == nil && c.AsOf != nil {
		rows, uncounted := countCallArchive(ctx, pool, `SELECT count(*) FROM context_call_archive a WHERE `+clearedScopes, c.Scopes, c.TenantID)
		var files int64
		if uncounted == nil {
			files, uncounted = laterFiles(ctx, pool, laterDeletionFilesSQL, order.archiveDeletion.id)
		}
		res.LeftByAsOf = LeftByAsOf{"call_archive": rows, "cold_archives": files}.orWarn(uncounted, order.archiveDeletion.id)
	}
	return res, err
}

// The archive gate of a tenant (#751 point 2): an advisory lock per tenant
// that marks the inserts of call archive rows in flight, so that a clear of
// the archive can wait for them. The writer takes it (shared, never
// contended: nothing takes it exclusively) for each tenant of a row
// (QueueArchiveTenantGates) before it reads whether one of them opted out
// (archive.opt_out), in a statement of its own after the gates, and holds it
// to its commit, or to its rollback when the row has to step aside. A clear
// reads which transactions hold the gate of a tenant
// of its scopes and waits until each of them has ended, before its first
// batch (waitArchiveTenants): their rows are committed by then and the
// batches see them, and an insert that took the gate after that read reads
// every opt-out that committed before the clear. The clear queues no lock:
// an exclusive request would hold every later insert of the tenant behind
// one that is slow (up to its insert timeout), and with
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

// archiveTenantHoldersSQL is the transactions that hold the archive gate of
// one of the tenants owning a scope of $1. With $2 (not NULL) only those of
// them.
const archiveTenantHoldersSQL = `SELECT DISTINCT l.virtualtransaction FROM pg_locks l
 WHERE ` + advisoryHeldSQL + `
   AND l.classid = hashtext('ctx:archive-tenant')::oid
   AND l.objid IN (SELECT hashtext(ts.tenant_id::text)::oid FROM context_tenant_scopes ts WHERE ts.scope = ANY($1::text[]))
   AND ($2::text[] IS NULL OR l.virtualtransaction = ANY($2::text[]))`

// waitArchiveTenants waits until every transaction that holds the archive
// gate of a tenant owning one of scopes when it looks has ended: every
// insert of a row of those tenants that had taken its gate has committed
// (or rolled back) when it returns; each ends within its insert timeout. It
// takes no lock and holds no later insert back (waitLockHolders). A scope of
// no tenant has no gate: the writer writes no row for it.
func waitArchiveTenants(ctx context.Context, pool *pgxpool.Pool, scopes []string) error {
	return waitLockHolders(ctx, pool, "store: clear archive gate: inserts", archiveTenantHoldersSQL, scopes)
}

// clearedScopes are the rows that name one of the scopes $1 which the tenant $2 still
// owns, as the erasure order of a clear has it; with $2 empty the names count, whoever
// owns them.
const clearedScopes = `a.scopes && $1::text[]
    AND ($2 = '' OR a.scopes && ARRAY(SELECT ts.scope::text FROM context_tenant_scopes ts WHERE ts.tenant_id = NULLIF($2, '')::uuid AND ts.scope = ANY($1::text[])))`

// clearCallArchiveSQL deletes them. With $3 it takes only the rows that were there at
// that time (ArchiveOrder.takesScopes): their id says when they were written.
const clearCallArchiveSQL = archiveDrainHead + clearedScopes + `
    AND ($3::timestamptz IS NULL OR a.created_at <= $3 AND coalesce(CASE WHEN uuid_extract_version(a.id) = 7 THEN uuid_extract_timestamp(a.id) END, a.created_at) <= $3)` + archiveDrainTail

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
//
// It writes the erasure order of ids for the deletion d itself
// (call_archive_erasure.go), so no caller can leave it out, and takes the erase
// lock itself. A caller that holds a lock on a block takes it before that one.
func deleteArchiveOfBlocks(ctx context.Context, tx pgx.Tx, d archiveDeletion, ids []string) (int64, error) {
	if len(ids) == 0 {
		return 0, nil
	}
	have, err := pruneExisting(ctx, tx, []string{"context_call_archive", "context_call_archive_erasures"})
	if err != nil {
		return 0, err
	}
	if !have["context_call_archive"] {
		return 0, nil
	}
	if err := holdEraseLock(ctx, tx); err != nil {
		return 0, err
	}
	tag, err := tx.Exec(ctx, archiveOfBlocksSQL, ids)
	if err != nil {
		return 0, fmt.Errorf("store: delete the call archive rows of deleted blocks: %w", err)
	}
	if have["context_call_archive_erasures"] {
		if err := d.orderBlocks(ctx, tx, ids); err != nil {
			return 0, err
		}
	}
	return tag.RowsAffected(), nil
}

// countArchiveWithoutBlocksSQL counts the rows of the scope $1 without block
// ids whose call began at or before $2: what an unfiltered purge's pass
// deletes beyond the rows of its blocks (GIN idx_call_archive_scopes).
// countLaterWithoutBlocksSQL counts the others, whose call began after $2.
const (
	archiveWithoutBlocks         = `SELECT count(*) FROM context_call_archive a WHERE a.scopes @> ARRAY[$1::text] AND a.block_ids IS NULL AND ` + archiveCallStart
	countArchiveWithoutBlocksSQL = archiveWithoutBlocks + ` <= $2`
	countLaterWithoutBlocksSQL   = archiveWithoutBlocks + ` > $2`
)

// countCallArchive counts rows of the archive's table, such as the dry run's
// (PurgeCounts.CallArchive); 0 on a schema before migration 204. It looks for
// rows to delete, so it holds the erase lock as the run does: beside a day that
// is being dropped it would wait for a chunk that is gone afterwards.
func countCallArchive(ctx context.Context, pool *pgxpool.Pool, sql string, args ...any) (int64, error) {
	have, err := pruneExisting(ctx, pool, []string{"context_call_archive"})
	if err != nil {
		return 0, err
	}
	if !have["context_call_archive"] {
		return 0, nil
	}
	var n int64
	err = pgxdb.Read(ctx, pool, pgxdb.At("store: count call archive"), func(tx pgx.Tx) error {
		if err := holdEraseLock(ctx, tx); err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, sql, args...).Scan(&n); err != nil {
			return fmt.Errorf("store: count call archive: %w", err)
		}
		return nil
	})
	return n, err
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
