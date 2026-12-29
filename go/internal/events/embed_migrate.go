package events

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/config"
	"github.com/GottZ/ctx/internal/dream"
	"github.com/GottZ/ctx/internal/embedcache"
	"github.com/GottZ/ctx/internal/embedmigration"
	"github.com/GottZ/ctx/internal/pgxdb"
	"github.com/GottZ/ctx/internal/store"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Achse 04 W04-4 (design/04-reembed-migration.md §4.3): the re-embed
// MIGRATION scheduler arm — migrateOneEmbedding, structurally the sibling of
// backfillOneEmbedding (scheduler.go), with the §4.3 seam-table deviations:
// dual-column store (StoreEmbeddingNext), model_map key "embed_next" on the
// RoleEmbed chain, per-cycle Model-Guard, persistent peek cursor, batch
// counters (one UPDATE per cycle, §6.3), migration-scoped failure memos and
// runtime partial index (CONCURRENTLY + INVALID recovery, §3.3).

// embedMigrateInterval is the arm's ticker cadence in Run()'s select
// (design §4.3 Takt: "eigener Ticker-Fall"). Throughput is governed by
// embed_migration.batch_per_cycle (hot config) and, structurally, by the
// BACKGROUND admission class — the tick merely bounds the idle latency
// between two batches, so a fixed constant (guardInterval convention)
// suffices; nothing to tune per deployment.
const embedMigrateInterval = 15 * time.Second

// migrationPendingIndexName / DDL: the runtime partial index carrying the
// migration worker's peek (design §3.3 Migrations-Backfill row, E-04-5:
// runtime DDL, NOT a permanent index — outside a migration it would be an
// empty-set index still taxing every embedding write). CONCURRENTLY is
// mandatory: a plain CREATE INDEX holds SHARE over a full-table scan and a
// BACKGROUND arm must never cause a user-visible write outage at 10M rows.
// CIC runs outside any tx (PG requirement — pool.Exec sends it as a single
// autocommit statement, before the worker's cycle tx opens).
const (
	migrationPendingIndexName = "idx_embedding_next_pending"
	migrationPendingIndexDDL  = `CREATE INDEX CONCURRENTLY IF NOT EXISTS ` + migrationPendingIndexName + `
		ON context_blocks (created_at)
		WHERE embedding IS NOT NULL AND embedding_next IS NULL AND NOT is_archived`
)

// migratePendingWhere is the migration pending predicate (design §3.3,
// defined once): blocks that carry an old-space vector, no new-space vector
// yet, and are live. It matches migrationPendingIndexDDL's WHERE clause
// byte-for-byte in semantics — the planner needs that congruence to serve
// the peek from the partial index.
const migratePendingWhere = `embedding IS NOT NULL AND embedding_next IS NULL AND NOT is_archived`

// migratePeekSQL builds the lock-free peek of a round (embed_migrate_batch.go).
// POSITIONAL CONTRACT: $1 = migration id (store.
// EmbedMigrationFailureExcludedPredicate), $2 = cursor (only when
// withCursor), then the blocks other rounds of the cycle hold (uuid[], left
// out: the peek does not see their row locks) and the limit. The cursor
// clause is emitted conditionally instead of an `($2 IS NULL OR created_at >=
// $2)` OR-form: the OR defeats the index range condition — at 10M the peek
// MUST start its index scan AT the cursor (design §4.3 "Peek-Kosten
// O(Batch), nicht O(#Skips)"). The range includes the cursor itself (review
// of part B, finding 3): blocks that share the cursor's created_at and were
// not picked yet are taken in this pass, not left for the next; a block done
// at that time is no longer pending (embedding_next set, or a memo excludes
// it), so the cursor's own block is not taken twice. Besides the id it reads what the round plans
// with: sensitivity and scope (the chain), created_at (the cursor) and the
// byte length of the embedded text (the token budget of a list).
func migratePeekSQL(withCursor bool) string {
	sql := `SELECT id, sensitivity, scope, created_at, octet_length(title) + octet_length(content) + 2 FROM context_blocks
		WHERE ` + migratePendingWhere + store.EmbedMigrationFailureExcludedPredicate
	n := 2
	if withCursor {
		sql += `
		AND created_at >= $2`
		n = 3
	}
	return sql + fmt.Sprintf(`
		AND id <> ALL($%d::uuid[])
		ORDER BY created_at ASC
		LIMIT $%d`, n, n+1)
}

// migratePickSQL is the in-tx pick of a round: identical predicate + FOR NO
// KEY UPDATE SKIP LOCKED (Welle-49 tx-wrap doctrine — the row locks hold over
// the wire call so a concurrent picker lands on distinct rows). FOR NO KEY
// UPDATE is the lock of the round's own write (embedding_next is no key
// column): it holds off every other pick, write and delete of the row and
// lets a key-share lock through, so the call archive's rows of the round's
// own calls do not wait for its commit (backfillLockSQL, #751 point 1).
// Same positional contract for $1/$2 as migratePeekSQL; the limit follows (a
// round picks as many blocks as it holds units, embed_migrate_batch.go).
func migratePickSQL(withCursor bool) string {
	sql := `SELECT id, title, content, sensitivity, scope, created_at FROM context_blocks
		WHERE ` + migratePendingWhere + store.EmbedMigrationFailureExcludedPredicate
	n := 2
	if withCursor {
		sql += `
		AND created_at >= $2`
		n = 3
	}
	return sql + fmt.Sprintf(`
		ORDER BY created_at ASC
		LIMIT $%d
		FOR NO KEY UPDATE SKIP LOCKED`, n)
}

// migrateOutcome classifies one migrateOneEmbedding round (one block):
// migrated, skipped (infinity memo), failed (backoff memo), the end of the
// queue, or deferred (nothing done — a later cycle retries).
type migrateOutcome int

const (
	migrateOutcomeMigrated migrateOutcome = iota
	migrateOutcomeSkipped
	migrateOutcomeFailed
	migrateOutcomeQueueEnd
	migrateOutcomeDeferred
)

// migrateResult carries one round's outcome plus the picked block's
// created_at.
type migrateResult struct {
	kind     migrateOutcome
	pickedAt time.Time
}

// modelMismatchAttempt is the backend of the first attempt of a chain walk
// whose answer the register refused for its length, "" when there is none.
func modelMismatchAttempt(attempts []embedcache.WireAttempt) string {
	for _, a := range attempts {
		if a.Class == backends.ClassModelMismatch.String() {
			return a.Backend
		}
	}
	return ""
}

// errMigrationServedModelMismatch is the per-block fail-closed net behind
// the per-cycle Model-Guard (§4.2): the backend that ACTUALLY served the
// embed resolved a model other than to_model under the embed_next key —
// storing it would poison the new space with truthfully-labeled foreign
// vectors that only the verify gate would catch. The cycle treats it like a
// guard failure: pause with last_error, never store.
var errMigrationServedModelMismatch = errors.New("embed-migrate: served backend resolved a foreign model under embed_next")

// migrateFlushTimeout bounds a cycle's counter flush when the cycle's
// context has ended (a shutdown): long enough for one UPDATE of one row.
const migrateFlushTimeout = 10 * time.Second

// runEmbedMigrationLoop is the migration arm's own goroutine (embed-parallel
// part B; until then a case of Run()'s select): a cycle whose rounds took
// their full quota is followed by the next one at once, every other cycle
// (idle, deferred, stopped by interactive demand, an error) by
// embedMigrateInterval. The cycle takes its rounds in parallel and no longer
// holds the scheduler's select, so guard and digest run beside it.
func (s *Scheduler) runEmbedMigrationLoop(ctx context.Context) {
	for ctx.Err() == nil {
		if !s.runEmbedMigration(ctx) && !sleepUnlessDone(ctx, embedMigrateInterval) {
			return
		}
	}
}

// runEmbedMigration is one cycle of the loop: panic isolation +
// interactive-demand yield (the cycle starts only once interactive demand has
// cleared — under Enforcing the herald holds its units back anyway, without
// it the loop waits here, yieldToInteractive) + per-cycle config/router
// derivation, then the actual cycle. Global scope: the vector space is global
// and scope-free (§5 Bruchpfad 9) — the migration is never a per-tenant
// iteration. Reports whether the cycle was full (the next one starts at once).
func (s *Scheduler) runEmbedMigration(ctx context.Context) (full bool) {
	defer guardPanic("embed migration")

	if !s.yieldToInteractive(ctx, time.Time{}) {
		return false
	}

	cfg := s.cfg.SnapshotForTenant(ctx, store.GlobalScope)
	router := s.newRouter(cfg, store.GlobalScope)
	full, err := s.embedMigrationCycle(ctx, router, cfg, s.migrationFloor)
	switch {
	case err != nil && ctx.Err() != nil && errors.Is(err, context.Canceled):
		// The shutdown ended the cycle: its rounds in flight rolled back, what
		// committed is counted (the flush outlives the cancel) — a stop, not a
		// fault (deploy.sh counts every ERROR line after a deploy).
		slog.Info("scheduler: embed migration cycle ended by the shutdown", "error", err)
	case err != nil:
		slog.Error("scheduler: embed migration cycle error", "error", err)
	}
	return full && err == nil
}

// embedMigrationCycle is one worker cycle: status read (§4.1 — active in
// running AND verifying, the drain semantics; paused/pending idle; terminal
// or absent drops the runtime index), runtime index ensure (CIC + INVALID
// recovery, §3.3), Model-Guard (§4.2, before EVERY cycle), then up to
// batch_per_cycle migrateOneEmbedding rounds and ONE counter/cursor UPDATE
// (§6.3). Split from runEmbedMigration so tests drive it with an injected
// router/config (backfillOneEmbedding test convention).
// Reports whether the cycle was full: its rounds ended on the quota or the
// cycle's time, with blocks left to pick and nothing that stopped them.
//
// floor raises the router's floor to the one the cycle's sends take
// (migrationFloor in production) before the cycle sends anything: the
// check of the vector rows and the rounds. It runs only for a migration that
// works (running, verifying) and whose model guard passed, so an install
// without one pays nothing for it. Its error ends the cycle before any send
// (and before the verify runner is kicked); the next cycle tries again.
func (s *Scheduler) embedMigrationCycle(ctx context.Context, router *dream.Router, cfg *config.Config, floor migrationFloorFn) (bool, error) {
	mig, err := embedmigration.Active(ctx, s.pool)
	if err != nil {
		return false, err
	}
	if mig == nil {
		// No active migration (none ever, or the last one went terminal):
		// the runtime index must not survive into normal operation
		// (design §3.3 "Terminal-Status → Index droppen"; E-04-5).
		return false, s.dropMigrationPendingIndex(ctx)
	}

	switch mig.Status {
	case embedmigration.StatusRunning, embedmigration.StatusVerifying:
		// verifying is "running + Gate-Läufe", never a work stop (§4.1
		// drain semantics — the verify phase at 10M is long and organic
		// writes never stop).
	default:
		// pending/paused: idle. The index intentionally STAYS — a pause is
		// a resume candidate, and rebuilding a 10M-row index per
		// pause/resume round-trip would be pure churn.
		return false, nil
	}

	// Model-Guard, fail-closed, VOR JEDEM Zyklus (§4.2, §5 Bruchpfad 2):
	// ModelFor("embed_next") silently falls back to "default"/Model when
	// the key is missing — the OLD model — and the migration would relabel
	// old-space vectors as migrated (RED-proven by the guard test against
	// the guard-less intermediate build). Per cycle, not per start, so an
	// operator editing context_backends MID-migration is caught too. The
	// guard resolves the RESOLVED string on the chain head — failover
	// chains where several backends serve to_model stay allowed (§4.2).
	// A fully empty SensPublic chain (pool outage/eject) also pauses here:
	// fail-closed, and it keeps the per-block empty-chain branch below
	// unambiguous (there it can only mean the BLOCK's sensitivity).
	if msg, ok := migrationModelGuard(router, mig); !ok {
		s.pauseMigrationModelGuard(ctx, mig, msg)
		return false, nil
	}
	// The floor of the blocks the cycle sends (issue #750), from here on: the
	// migration picks the blocks of every scope, and the check of the rows
	// embeds an anchor block of any scope, so the floor is every tenant's
	// rows folded in, not the base configuration's alone. The guard above
	// sends nothing (it resolves the chain's head). A floor that cannot be
	// read sends nothing in this cycle, and the cycle ends there.
	if err := floor(ctx, router, cfg); err != nil {
		return false, err
	}
	// The rows that supply the vectors, checked against the migration's space
	// (embed_migrate_rows.go).
	if msg, ok := s.checkMigrationRows(ctx, router, mig); !ok {
		s.pauseMigrationModelGuard(ctx, mig, msg)
		return false, nil
	}

	if err := s.ensureMigrationPendingIndex(ctx, mig.ID); err != nil {
		if errors.Is(err, errRuntimeIndexBusy) {
			// Another session builds or drops a runtime index on
			// context_blocks (issue #332): this cycle neither builds beside it
			// nor picks without the index; the next tick asks again.
			slog.Info("scheduler: embed migration cycle deferred — another session is building a runtime index on context_blocks",
				"migration_id", mig.ID, "index", migrationPendingIndexName)
			return false, nil
		}
		if errors.Is(err, errRuntimeIndexUnwanted) {
			// The migration was confirmed after this cycle read it: no build,
			// no batch; the next tick finds no active migration.
			slog.Info("scheduler: embed migration cycle ends — the migration was confirmed after the cycle read it",
				"migration_id", mig.ID)
			return false, nil
		}
		return false, fmt.Errorf("embed-migrate: ensure pending index: %w", err)
	}

	batch := cfg.EmbedMigration.BatchPerCycle
	if batch <= 0 {
		return false, nil // explicit opt-out (config doc), arm inert
	}

	// W04-5: kick the verify run when the row sits in verifying WITHOUT a
	// verdict for the current watermark (§4.7), and with a verdict the index
	// stage alone when a _next index does not stand (issue #333).
	// Fire-and-forget goroutine — the arm keeps draining below while the gate
	// runs (drain semantics §4.1); the atomic start guard makes repeated ticks
	// harmless.
	s.maybeStartVerifyRunner(ctx, mig, cfg)

	b := s.runMigrationRounds(ctx, router, cfg, mig, batch)
	cycleErr := b.err

	// Flush the batch delta even when the loop broke on an error — work
	// that HAPPENED is counted (§6.3: the counters are bookkeeping of past
	// writes, not a progress promise).
	if b.dirty || b.migrated+b.failed+b.skipped > 0 {
		// The flush outlives a cancel of ctx (a shutdown in the middle of the
		// cycle, review of #657, round 2, finding 6): the rounds that
		// committed are counted, bounded by migrateFlushTimeout.
		flushCtx, cancelFlush := context.WithTimeout(context.WithoutCancel(ctx), migrateFlushTimeout)
		err := embedmigration.ApplyCycleDelta(flushCtx, s.pool, mig.ID, b.migrated, b.failed, b.skipped, b.cursor)
		cancelFlush()
		if err != nil {
			if cycleErr == nil {
				cycleErr = err
			} else {
				slog.Error("scheduler: embed migration delta flush failed after cycle error", "error", err)
			}
		}
	}

	// W04-5 automatic running → verifying (§4.1/§4.7): probe only on a
	// clean QueueEnd cycle — that is the sole moment the pending set can be
	// empty, and it keeps the probe off the hot path (early in a 10M
	// migration every cycle is a full batch, no QueueEnd, no count query;
	// once drained, the pending set — and with it this count — is small).
	if cycleErr == nil && mig.Status == embedmigration.StatusRunning && b.sawQueueEnd {
		if err := s.maybeEnterVerifying(ctx, mig); err != nil {
			cycleErr = err
		}
	}
	return b.full && cycleErr == nil, cycleErr
}

// migrateBatchState is one cycle's account (counter deltas, the cursor that
// follows from its picks, wrap/queue-end signals, whether it was full) —
// carried out of the rounds in one piece so the cycle body stays a readable
// pipeline (runMigrationRounds, embed_migrate_batch.go).
type migrateBatchState struct {
	migrated, failed, skipped int64
	cursor                    *time.Time
	dirty                     bool
	sawQueueEnd               bool
	full                      bool
	err                       error
}

// maybeEnterVerifying counts the CURRENT pending set (the §4.7 Stufe-1
// predicate WITHOUT the watermark clause: live blocks that carry an
// old-space vector, no _next vector, and no infinity memo of this
// migration) and, at zero, performs the running → verifying CAS with a
// fresh watermark and a cleared verify_report (§4.7: the watermark scopes
// every completeness statement of verify AND confirm; clearing the report
// re-arms the verify runner). Blocks with a FINITE backoff memo still count
// as pending — only declared skips (infinity) are excepted, so the arm
// never enters verifying while retryable failures are outstanding. A block
// created between count and CAS is covered by the watermark scoping: it is
// younger than verify_started_at, outside the verify scope, and the arm
// keeps draining it in verifying (§4.1).
func (s *Scheduler) maybeEnterVerifying(ctx context.Context, mig *embedmigration.Migration) error {
	var pending int64
	if err := s.pool.QueryRow(ctx,
		`SELECT count(*) FROM context_blocks WHERE `+verifyCompletenessWhere(false),
		mig.ID).Scan(&pending); err != nil {
		return fmt.Errorf("embed-migrate: verifying-entry pending count: %w", err)
	}
	if pending != 0 {
		return nil
	}
	err := embedmigration.Transition(ctx, s.pool, mig.ID,
		embedmigration.StatusRunning, embedmigration.StatusVerifying,
		embedmigration.WithVerifyStartedAt(), embedmigration.WithVerifyReportCleared())
	if errors.Is(err, embedmigration.ErrTransitionRaceLost) {
		// Operator pause/abort won the race — their transition stands, the
		// next cycle re-reads the row (§4.1: never a silent double move).
		slog.Info("scheduler: embed migration verifying-entry lost CAS race", "migration_id", mig.ID)
		return nil
	}
	if err != nil {
		return fmt.Errorf("embed-migrate: enter verifying: %w", err)
	}
	slog.Info("scheduler: embed migration drained — entering verifying", "migration_id", mig.ID)
	return nil
}

// migrationModelGuard resolves the RoleEmbed chain at the weakest
// sensitivity (SensPublic — the broadest chain; the per-block FloorSens
// re-resolve stays binding for every actual pick) and checks the chain
// head's embed_next resolution against to_model (§4.2), and that to_model
// has its register row in the snapshot the chain comes from (migration 200):
// the prefixes a document is embedded under are looked up there, and a
// snapshot read before the register write would embed every block under the
// built-in prefixes and store the vectors as to_model's. The database holds
// the row (create requires it, the migration row's foreign key keeps it), so
// a miss is a snapshot older than the register write. Returns the
// last_error message on a failure and whether the guard passes.
func migrationModelGuard(router *dream.Router, mig *embedmigration.Migration) (string, bool) {
	chain, _, err := router.EmbedChain(router.FloorSens(backends.SensPublic, store.GlobalScope))
	if err != nil || len(chain) == 0 {
		return fmt.Sprintf("model guard: resolved %q, expected %q", "", mig.ToModel), false
	}
	resolved := chain[0].ModelFor(embedmigration.ModelMapKeyEmbedNext).Model
	if resolved != mig.ToModel {
		return fmt.Sprintf("model guard: resolved %q, expected %q", resolved, mig.ToModel), false
	}
	if _, ok := chain[0].EmbedProfile(mig.ToModel); !ok {
		return migrationRegisterGuardMessage(mig.ToModel, chain[0].Name), false
	}
	return "", true
}

// migrationRegisterGuardMessage is the last_error of a guard that found
// to_model without its register row in the backend pool snapshot.
func migrationRegisterGuardMessage(model, backend string) string {
	return fmt.Sprintf("model guard: %q has no register row in the backend pool snapshot of backend %s "+
		"(this instance has not reloaded since the model was registered; a backend or register write, "+
		"or the listener's reconnect, reloads it) — resume once it has", model, backend)
}

// pauseMigrationModelGuard is the fail-closed CAS `running|verifying →
// paused` with last_error (§4.2). A lost CAS race is logged, not escalated:
// it means another transition (operator pause/abort) already moved the row
// — the guard's goal ("no wrong-space write") is met either way, the worker
// simply stops.
func (s *Scheduler) pauseMigrationModelGuard(ctx context.Context, mig *embedmigration.Migration, msg string) {
	slog.Warn("scheduler: embed migration model guard tripped — pausing", "migration_id", mig.ID, "detail", msg)
	if err := embedmigration.Transition(ctx, s.pool, mig.ID, mig.Status, embedmigration.StatusPaused,
		embedmigration.WithLastError(msg)); err != nil {
		slog.Error("scheduler: embed migration pause transition failed", "migration_id", mig.ID, "error", err)
	}
}

// migrateWireFailure handles a failed EmbedChain walk under the held pick
// tx: Q-I3 defer on a busy follow-up target or when every peer answered
// busy (F-W10, deferredEmbed: fateDeferred, nothing written), otherwise
// Fehler-Memo statt Blind-Retry (§4.4) — the memo lands in the SAME tx that
// holds the row lock and the round ends on a COMMIT (never on a rollback) so
// it persists although the embed failed. exceed_context_size 400s classify
// as oversize → infinity park + skipped; everything else is a transient wire
// failure → exponential backoff + failed.
func (s *Scheduler) migrateWireFailure(ctx context.Context, tx pgx.Tx, cfg *config.Config, mig *embedmigration.Migration, blockID string, wireErr error) (migrateFate, error) {
	if why := deferredEmbed(wireErr); why != "" {
		// Retry in a later cycle, no memo (deferredEmbed).
		slog.Info("scheduler: embed migration deferred — "+why, "block_id", blockID)
		return fateDeferred, nil
	}
	class, normalized := store.ClassifyEmbedError(wireErr)
	if ferr := store.RecordEmbedFailureForMigration(ctx, tx, blockID, mig.ID, class, normalized,
		cfg.EmbedMigration.BackoffBase, cfg.EmbedMigration.BackoffCap); ferr != nil {
		return fateReturned, fmt.Errorf("embed-migrate: embed: %w (memo write also failed: %w)", wireErr, ferr)
	}
	if class == store.EmbedFailureOversize {
		return fateSkipped, nil
	}
	return fateFailed, nil
}

// ensureConcurrentIndexValid is the shared CIC lifecycle helper (design
// §3.3, reused by the W04-5 verify gate for the HNSW + sister indexes): a
// VALID index of that name whose definition is the one ddl builds is reused
// as-is (indexActionReused — the §4.7 idempotent re-run doctrine: an
// existing valid idx_embedding_next_hnsw is never rebuilt); a VALID index of
// another definition (a DDL changed by a release while a migration was in
// flight, issue #312) and an INVALID leftover of a crashed/canceled CIC are
// dropped CONCURRENTLY and rebuilt; a missing index is created via ddl
// (which MUST be a CREATE INDEX CONCURRENTLY IF NOT EXISTS statement on
// context_blocks; it runs as a single autocommit statement outside any tx —
// PG requirement). When the definition cannot be compared
// (expectedIndexDefinition), the index is left as it is and the error says
// why: neither a rebuild nor a reuse on an unknown definition.
//
// Only the DDL takes the runtime index lock (issue #332): the reuse of a
// valid index of the DDL's definition, the common case on every migration
// cycle and every verify re-run, reads the catalog without it. Every other
// outcome is decided again under the lock (withRuntimeIndexLock), on the
// connection that holds it; when another session holds it, the helper
// returns errRuntimeIndexBusy without any DDL.
//
// Callers pass runtime names only (the _next twins and the pending index),
// never a serving index: the cutover renames the _next twins away from
// these names, and the DROP resolves the name when it runs.
//
// wanted, when not nil, is asked under the lock on the lock's connection right
// before the DDL (issue #370): whether the row still waits for this index. A
// confirm that committed between the caller's own row check and the lock has
// renamed the _next twins away and re-added an empty embedding_next pair; a
// build after it would put a _next index on that empty pair (or the pending
// index on the swapped columns). The confirm takes the same lock in its swap
// transaction, so between this check and the end of the DDL no confirm
// commits. false ends the call with errRuntimeIndexUnwanted and no DDL.
func (s *Scheduler) ensureConcurrentIndexValid(ctx context.Context, name, ddl string, wanted runtimeIndexWanted) (string, error) {
	st, err := readRuntimeIndex(ctx, s.pool, name)
	if err != nil {
		return "", fmt.Errorf("embed-migrate: index validity probe (%s): %w", name, err)
	}
	if st.exists && st.valid {
		same, _, _, err := s.runtimeIndexDefinitionSame(ctx, s.pool, name, ddl, st.def)
		if err != nil {
			return "", fmt.Errorf("embed-migrate: index %s left as it is: %w", name, err)
		}
		if same {
			return indexActionReused, nil
		}
	}
	if runtimeIndexDDLHook != nil {
		runtimeIndexDDLHook(runtimeIndexStageUnlocked, name)
	}
	var action string
	err = withRuntimeIndexLock(ctx, s.pool, func(conn *pgxpool.Conn) error {
		var lerr error
		action, lerr = s.ensureRuntimeIndexLocked(ctx, conn, name, ddl, wanted)
		return lerr
	})
	if errors.Is(err, errRuntimeIndexBusy) {
		return "", fmt.Errorf("embed-migrate: index %s: %w", name, err)
	}
	return action, err
}

// ensureRuntimeIndexLocked decides and runs the DDL of index name on conn,
// the connection that holds the runtime index lock. The catalog is read
// again: between the caller's read and the lock another session may have
// finished a build (then the index is reused) or died in one (an INVALID
// leftover, which no living session builds any more: a build runs on the
// session that holds the lock, so its lock ends with it).
func (s *Scheduler) ensureRuntimeIndexLocked(ctx context.Context, conn *pgxpool.Conn, name, ddl string, wanted runtimeIndexWanted) (action string, err error) {
	st, err := readRuntimeIndex(ctx, conn, name)
	if err != nil {
		return "", fmt.Errorf("embed-migrate: index validity probe (%s): %w", name, err)
	}
	action = indexActionCreated
	switch {
	case !st.exists:
		// fall through to create
	case !st.valid:
		slog.Warn("scheduler: embed migration index INVALID — dropping for rebuild", "index", name)
		action = indexActionRebuiltInvalid
	default:
		same, live, expected, err := s.runtimeIndexDefinitionSame(ctx, conn, name, ddl, st.def)
		if err != nil {
			return "", fmt.Errorf("embed-migrate: index %s left as it is: %w", name, err)
		}
		if same {
			return indexActionReused, nil
		}
		slog.Warn("scheduler: embed migration index definition differs from its DDL — dropping for rebuild",
			"index", name, "live_definition", live, "expected_definition", expected)
		action = indexActionRebuiltDefinition
	}
	if wanted != nil {
		still, err := wanted(ctx, conn)
		if err != nil {
			return "", fmt.Errorf("embed-migrate: index %s: row check under the lock: %w", name, err)
		}
		if !still {
			return "", fmt.Errorf("embed-migrate: index %s: %w", name, errRuntimeIndexUnwanted)
		}
	}
	if runtimeIndexDDLHook != nil {
		runtimeIndexDDLHook(runtimeIndexStageLocked, name)
	}
	if action != indexActionCreated {
		// The index found on context_blocks, by schema and name: the bare
		// name would resolve through the session's search_path and could
		// meet a same-named index of another schema first.
		if _, err := conn.Exec(ctx,
			`DROP INDEX CONCURRENTLY IF EXISTS `+st.qualifiedName(name)); err != nil {
			return "", fmt.Errorf("embed-migrate: drop index for rebuild (%s): %w", name, err)
		}
	}
	if _, err := conn.Exec(ctx, ddl); err != nil {
		return "", fmt.Errorf("embed-migrate: create index (%s): %w", name, err)
	}
	if err := s.runtimeIndexBuilt(ctx, conn, name, ddl); err != nil {
		return "", err
	}
	slog.Info("scheduler: embed migration index ready", "index", name, "action", action)
	return action, nil
}

// runtimeIndexBuilt reads the index back after its build. CREATE INDEX ...
// IF NOT EXISTS skips without an error when the name is already taken in the
// schema of context_blocks — by an index on another table, or by another
// session's build of that name, which the CREATE waits for (a session that
// does not take the runtime index lock, e.g. an older release, or a failed
// build left INVALID) — so a build is reported only when a valid index of
// the definition ddl builds stands on context_blocks. One catalog read and
// one probe per build.
func (s *Scheduler) runtimeIndexBuilt(ctx context.Context, conn *pgxpool.Conn, name, ddl string) error {
	st, err := readRuntimeIndex(ctx, conn, name)
	if err != nil {
		return fmt.Errorf("embed-migrate: index %s read after the build: %w", name, err)
	}
	if !st.exists || !st.valid {
		return fmt.Errorf("embed-migrate: index %s after the build: exists=%t, valid=%t on context_blocks — the name is taken by another index or another session's build",
			name, st.exists, st.valid)
	}
	live, expected, same, err := runtimeIndexMatches(ctx, conn, name, ddl, st.def)
	if err != nil {
		return fmt.Errorf("embed-migrate: index %s after the build: %w", name, err)
	}
	if !same {
		return fmt.Errorf("embed-migrate: index %s after the build has the definition %q, its DDL builds %q — another session built it",
			name, live, expected)
	}
	s.runtimeIndexDefOK.Store(name, st.def)
	return nil
}

// runtimeIndexDefinitionSame reports whether the valid index name, whose
// pg_get_indexdef is liveDef, has the definition ddl builds (issue #312),
// with both comparable forms when it was compared. A live definition this
// process has already found equal is not probed again: the pending index is
// ensured on every migration cycle, and its definition can only change by
// an index of another definition taking the name, which changes liveDef.
func (s *Scheduler) runtimeIndexDefinitionSame(ctx context.Context, db pgxdb.Beginner, name, ddl, liveDef string) (same bool, live, expected string, err error) {
	if known, ok := s.runtimeIndexDefOK.Load(name); ok && known.(string) == liveDef {
		return true, "", "", nil
	}
	live, expected, same, err = runtimeIndexMatches(ctx, db, name, ddl, liveDef)
	if err != nil {
		return false, "", "", err
	}
	if same {
		s.runtimeIndexDefOK.Store(name, liveDef)
	}
	return same, live, expected, nil
}

// ensureMigrationPendingIndex creates the runtime partial index if missing
// and recovers from an INVALID leftover (design §3.3: a crashed/canceled
// CIC leaves an INVALID index — detect via pg_index.indisvalid, DROP
// CONCURRENTLY, rebuild; §5 Bruchpfad 7: the index state is part of the
// deterministically checkable recovery state, no dedicated recovery code).
//
// The DDL runs only while migration id has not been confirmed, asked under
// the lock (issue #370): a cycle that read the row before a confirm committed
// would otherwise rebuild the index on the swapped columns, where its
// predicate matches every live row.
func (s *Scheduler) ensureMigrationPendingIndex(ctx context.Context, id string) error {
	_, err := s.ensureConcurrentIndexValid(ctx, migrationPendingIndexName, migrationPendingIndexDDL,
		func(ctx context.Context, db pgxdb.Rower) (bool, error) { return migrationUnswapped(ctx, db, id) })
	return err
}

// migrationUnswapped reports whether migration id exists and has not been
// confirmed (status neither done nor rolled_back): the embedding_next pair
// and the runtime indexes are still those of this migration. A pause or an
// abort after the cycle read the row is not checked here — only the swap moves
// the columns under the cycle; a round that stores looks for an abort before
// its commit (migrationOpenAtCommit).
func migrationUnswapped(ctx context.Context, db pgxdb.Rower, id string) (bool, error) {
	var unswapped bool
	if err := db.QueryRow(ctx,
		`SELECT EXISTS (SELECT 1 FROM context_embed_migrations
		 WHERE id = $1::uuid AND status NOT IN ($2, $3))`,
		id, string(embedmigration.StatusDone), string(embedmigration.StatusRolledBack)).Scan(&unswapped); err != nil {
		return false, fmt.Errorf("embed-migrate: migration not confirmed yet: %w", err)
	}
	return unswapped, nil
}

// dropMigrationPendingIndex removes the runtime index once no migration is
// active (terminal cleanup, §3.3). Existence-probe first so the common case
// (no migration ever — years of normal operation) costs one catalog lookup
// per tick, never a DDL statement. The drop is runtime index DDL on
// context_blocks and takes the runtime index lock (issue #332): beside a
// build of another session (the verify gate of an instance that has not
// seen the abort yet) it waits for the next tick instead. Probe and drop name
// the index on context_blocks by its schema (issue #366, open since #331):
// the bare name resolves through the session's search_path and could meet a
// same-named index of another schema first.
func (s *Scheduler) dropMigrationPendingIndex(ctx context.Context) error {
	st, err := readRuntimeIndex(ctx, s.pool, migrationPendingIndexName)
	if err != nil {
		return fmt.Errorf("embed-migrate: index existence probe: %w", err)
	}
	if !st.exists {
		return nil
	}
	err = withRuntimeIndexLock(ctx, s.pool, func(conn *pgxpool.Conn) error {
		st, err := readRuntimeIndex(ctx, conn, migrationPendingIndexName)
		if err != nil || !st.exists {
			return err
		}
		_, err = conn.Exec(ctx, `DROP INDEX CONCURRENTLY IF EXISTS `+st.qualifiedName(migrationPendingIndexName))
		return err
	})
	if errors.Is(err, errRuntimeIndexBusy) {
		slog.Debug("scheduler: embed migration pending index drop deferred — another session is building a runtime index on context_blocks",
			"index", migrationPendingIndexName)
		return nil
	}
	if err != nil {
		return fmt.Errorf("embed-migrate: drop pending index: %w", err)
	}
	slog.Info("scheduler: embed migration pending index dropped (no active migration)",
		"index", migrationPendingIndexName)
	return nil
}
