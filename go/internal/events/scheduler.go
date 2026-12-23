// Package events implements the background scheduler for guard, digest, and dream jobs.
// Uses pgxlisten for PG LISTEN/NOTIFY with auto-reconnect, backlog handling,
// and demand interruption (query priority over background work).
package events

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/blocktype"
	"github.com/GottZ/ctx/internal/config"
	"github.com/GottZ/ctx/internal/digest"
	"github.com/GottZ/ctx/internal/dispatch"
	"github.com/GottZ/ctx/internal/dream"
	"github.com/GottZ/ctx/internal/embedcache"
	"github.com/GottZ/ctx/internal/gatewaylimits"
	"github.com/GottZ/ctx/internal/graphcache"
	"github.com/GottZ/ctx/internal/guard"
	"github.com/GottZ/ctx/internal/llm"
	"github.com/GottZ/ctx/internal/llmlog"
	"github.com/GottZ/ctx/internal/modelalias"
	"github.com/GottZ/ctx/internal/overview"
	"github.com/GottZ/ctx/internal/rootmap"
	"github.com/GottZ/ctx/internal/store"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// guardInterval is the fallback interval for guard checks. A var, not a
// const, for the dreamYieldWait reason: the guard arm's demand gate (issue
// #673) is observable in the scheduler's own loop only on a short tick.
var guardInterval = 60 * time.Second

// guardYieldWait is how soon the guard arm looks again after interactive
// demand turned a pending batch away, and how often a verdict pass in the
// dispatcher's fallback looks for a gap (issue #673): the dreamYieldWait
// cadence, in a var of its own so the gate suite shortens it without writing
// a value that unjoined arms of an earlier test's loop still read.
var guardYieldWait = 2 * time.Second

const (
	// digestDebounce is the debounce duration after last write before running digest.
	digestDebounce = 60 * time.Second

	// dreamIdleWaitDefault is the default wait duration when dream has no blocks to process.
	dreamIdleWaitDefault = 20 * time.Second

	// embedCacheEvictInterval is how often the embed cache is pruned.
	embedCacheEvictInterval = 6 * time.Hour

	// pendingWriteEvictInterval is the F6-C6 staging-store janitor cadence
	// (D-W3). Deliberately its OWN minute ticker, not the 6h janitor tick
	// (D2-M1): confirm_ttl is minute-scale (default 10m) and the 089 chunks
	// are 1h wide — a 6h cadence would let expired stages linger for hours.
	// A constant (embedCacheEvictInterval precedent): the tick is one cheap
	// catalog query and the measured stage rate (D-W0: ≪ 0.01 QPS) makes the
	// cadence uncritical — nothing to tune.
	pendingWriteEvictInterval = time.Minute
	// embedCacheTTLDays: entries not accessed within this window are evicted.
	embedCacheTTLDays = 30
	// embedCacheMaxRows: size cap — oldest rows above this are pruned.
	embedCacheMaxRows = 50000

	// overviewYieldWait is the re-check cadence while the overview rebuild
	// defers to active queries (B-W1 demand interruption). Coarser than
	// dreamYieldWait: a rebuild burns minutes of CPU, so it should not slip
	// into a brief lull between two interactive queries.
	overviewYieldWait = 30 * time.Second

	// guardBatchLimit is the max blocks per guard cycle.
	guardBatchLimit = 100

	// DreamModeOn runs dream cycles back-to-back (full throttle).
	DreamModeOn int32 = 0
	// DreamModeThrottled throttles between GPU-intensive steps (cooldown).
	DreamModeThrottled int32 = 1
	// DreamModeOff disables dream completely (maintenance/dev).
	DreamModeOff int32 = 2

	// dreamThrottleDefault is the default interval for throttled mode.
	dreamThrottleDefault = 20 * time.Second
)

// dreamYieldWait is the wait duration when dream/audit yield to interactive
// demand (the legacy fallback loop AND the MW17 vor-pick skip cadence). A var,
// not a const, so the launch-skip gate can shorten it and actually observe a
// fall-through past the vor-pick check (with the 2 s production value every
// test ctx cancels inside the skip select, masking a missing continue).
var dreamYieldWait = 2 * time.Second

// StartupConfig holds the restart-only scheduler parameters. They stay
// constructor arguments — never snapshot reads — because they cannot take
// effect without a process restart by nature and must not look hot (§2.3):
//
//   - DSN: the dedicated pgxlisten connection is established once per process
//     and only ever auto-reconnects to the same target; re-pointing it
//     requires a restart (and must match the pool main built).
//   - DreamEnabled / DreamParallelism: the dream worker goroutines are
//     spawned exactly once at the top of Run; their existence and count
//     cannot change afterwards.
//   - ReconnectDelay: captured by the pgxlisten listener at construction
//     (0 = 5s default).
//
// Everything hot (scopes, dream/embed backends, idle wait, back-off policy)
// comes from the config store snapshot per cycle/run — F1-W6 deleted the old
// events.Config boot copy.
type StartupConfig struct {
	DSN              string
	DreamEnabled     bool
	DreamParallelism int
	ReconnectDelay   time.Duration
}

// dreamCycleFunc is the seam between the scheduler's per-cycle derivation
// and the dream pipeline. Production value is dream.RunDreamCycle; the
// capture regression test swaps it to observe which backend-pool generation
// each cycle's router resolves against without needing a database for the
// pick/keyword/RRF stages.
type dreamCycleFunc func(ctx context.Context, pool *pgxpool.Pool, r *dream.Router, opts llm.Options, backoff dream.BackoffConfig, readScopes []string, throttle dream.Throttle) (int, error)

// Scheduler orchestrates Guard + Digest as background jobs.
// Reacts to LISTEN/NOTIFY events via pgxlisten and uses time-based fallbacks.
type Scheduler struct {
	// migRows: the configurations of the rows that supply the re-embed
	// migration's vectors this instance has checked (embed_migrate_rows.go).
	migRows migrationRowChecks
	// bfHeld are the blocks the backfill picks of this process hold under
	// their transactions (backfill_batch.go): a peek leaves them out.
	bfHeld backfillHeld
	// bgUnits is the share of each target's slots the batched embed rounds
	// of this process hold together (unitBudget, backfill_admission.go).
	bgUnits unitBudget
	// armTx bounds the batched embed rounds of this process in a
	// transaction, all arms together (armTxSlots, embed_migrate_batch.go);
	// armCapLogged remembers per arm the bound it last logged (armCapNote).
	armTx        armTxSlots
	armCapLogged sync.Map

	pool        *pgxpool.Pool
	cfg         *config.Store       // hot config: one Snapshot per cycle/run
	backendPool *backends.Pool      // F3 pool; listener reloads it on context_backends NOTIFYs
	blocktypes  *blocktype.Registry // WF T3: the listener hot-reloads it on context_block_types NOTIFYs; nil until SetBlocktypeRegistry
	projectHub  *ProjectHub         // W9: the listener forwards ctx_project_write NOTIFYs to it; nil until SetProjectHub (then the channel is inert)
	webhookSync WebhookSyncTrigger  // W13: the inbox arm fires this per drained project; mu-guarded (wired from NewRouter post-Run); inbox arm inert while nil
	startup     StartupConfig
	runCycle    dreamCycleFunc

	// modelAliases: W02-03, the listener reloads it on context_model_aliases
	// NOTIFYs and on every backlog; nil until SetModelAliasRegistry (then the
	// alias entity branch is inert).
	modelAliases *modelalias.Registry

	// gatewayLimits: W06-15, the listener reloads it on context_gateway_limits
	// NOTIFYs and on every backlog; nil until SetGatewayLimitsRegistry (then
	// the limits entity branch is inert).
	gatewayLimits *gatewaylimits.Registry

	// modelAccess is the receiver of ctx_model_access_write (W01-8): the
	// model-key door's in-flight registry, installed after Run
	// (SetModelAccessSink) and read per notification; nil = inert.
	modelAccess atomic.Pointer[ModelAccessSink]

	// dispatcher is the process-wide admission layer (Vorhaben E) and, since
	// A5-W0 (MW15), the SOLE source of the interactive-demand signal the
	// signal-driven arms defer on: the WithScheduler mounts inject the
	// dispatcher directly (its demand herald), and the arms read
	// interactiveDemand() (→ dispatcher.InteractiveDemand()). The old
	// query-demand mirror + QueryStart/QueryEnd shim are gone (design/05
	// §4.1). nil = signal inert (tests, pre-wire boot): demand reads 0, no arm
	// defers — identical to the removed zero-value counter.
	dispatcher *dispatch.Dispatcher

	// backgroundTenantsFn yields the per-tenant resolution context the background
	// iterates (06-C6 / 04-W6 T38): per tenant the config-resolution scope (the
	// SnapshotForTenant key + the Chain egress tenant) AND the tenant's owned
	// scope set (the entitlement ceiling the read window is clamped to). The
	// scope strings are sourced EXCLUSIVELY from the authoritative tenant
	// register (never request input). Production value is backgroundTenants; the
	// capture regression swaps it to drive the loop over a controlled tenant set
	// without a database (the dreamCycleFunc/classify seam pattern).
	backgroundTenantsFn func(ctx context.Context) []backgroundTenant

	// tenantFloorFn is the floor the background applies for an iterated
	// tenant (tenantRouter, issue #750). Production value is tenantFloor, which
	// reads the tenant's rows; the dream-loop tests without a database swap it
	// for the configuration's floor alone. Same seam shape as
	// backgroundTenantsFn.
	tenantFloorFn func(ctx context.Context, cfg *config.Config, bt backgroundTenant) (config.ScopeFloor, error)

	// distillSource builds the distiller arm's reader for one tick (A02-5,
	// design/02 §4.8). nil is production: newDistillSource then constructs a
	// ctxcheckpoint reader over this pool from the hot config. The gate suite
	// substitutes a source it can steer — one that fails, that reports no new
	// material, or whose head fell below the stored watermark — because those
	// three answers would otherwise need a database that misbehaves on command.
	// Same seam shape as dreamCycleFunc and backgroundTenantsFn.
	distillSource distillSourceBuilder

	// distillWake carries the "a block was INSERTed" signal from the pgxlisten
	// goroutine to the distiller arm (C6-B). Buffered(1) + non-blocking send, the
	// overviewKick shape: a signal while one is pending coalesces, and the
	// listener thread — which also feeds guard and digest — is never blocked by
	// an arm that happens to be inside a minutes-long tick.
	//
	// The channel is the SIGNAL; distillWakeIDs below is the payload it refers
	// to. They are separate because the trigger's payload carries only
	// {id, op} (113_baseline.sql:684-690) — no type, no category — so "does this
	// concern the distiller?" is a question only a query can answer, and that
	// query belongs on the arm's own goroutine rather than on the listener's.
	distillWake chan struct{}

	// distillWakeMu guards the wake window's id set. Its OWN mutex, not s.mu:
	// that one is held by guard/digest bookkeeping on the same listener thread,
	// and widening its scope to a per-write append would couple two arms that
	// have nothing to say to each other.
	distillWakeMu sync.Mutex
	// distillWakeIDs are the block ids inserted since the arm last drained the
	// window, capped at distillWakeIDCap.
	distillWakeIDs []string
	// distillWakeOverflow means "wake without asking": the id set overflowed its
	// cap, or a listener reconnect replayed a backlog whose ids are gone. Both
	// are fail-OPEN by design — the expensive answer is one extra tick, the cheap
	// one would be a silently missed compaction.
	distillWakeOverflow bool
	// distillDemandDeferred is set by gate 2 when a tick was turned away for
	// interactive demand. runDistiller reads-and-clears it to retry the tick
	// after distillDemandRetry instead of waiting for the idle fallback: by the
	// time gate 2 answers, the wake window that summoned the tick is already
	// drained, so without the retry the very case this arm exists for — a
	// compaction followed at once by the user's next query — would fall back
	// to distill.interval (review C6-B, m4).
	distillDemandDeferred atomic.Bool
	// distillWakeFilter answers "was one of these ids checkpoint material?".
	// nil is production (distillWakeQuery over this pool); the C6-B gate
	// substitutes it to pin the three answers a database cannot be told to give
	// on command — no, yes, and a failing query (the SettingsWriteHandler.flush
	// seam pattern).
	distillWakeFilter func(ctx context.Context, ids []string) (bool, error)

	// distillBreak is the distiller's in-process circuit breaker (A02-8,
	// design/02 §4.6.3), keyed on the backend name from OnServed. It lives on
	// the scheduler and not in a tick because that is what "in-process" means:
	// three failures inside one tick and three spread over three ticks are the
	// same statement about the backend. Not durable on purpose — a restart may
	// well have fixed what it locked out; the DURABLE brake is the spend guard.
	distillBreak *distillBreaker

	// Dream mode control (atomic for lock-free reads in hot loop).
	dreamMode             atomic.Int32 // DreamModeOn | DreamModeThrottled | DreamModeOff
	dreamThrottleInterval atomic.Int64 // nanoseconds; 0 = dreamThrottleDefault

	// Last-run timestamps of the signal-driven, lease-free arms (unix nanos;
	// 0 = never ran this process). Stamped when the arm actually executes its
	// work body — PAST the demand-defer check — so staleness IS the observable
	// anti-starvation gap the status surface reports (design/05 §4.5, P6 metric:
	// the lease-free arms have no waitQ, so their only starvation signal is
	// "how long since they last ran while demand stayed high"). Lock-free
	// atomics: written by the scheduler goroutines, read by the status collector.
	lastGuardNs    atomic.Int64
	lastDigestNs   atomic.Int64
	lastOverviewNs atomic.Int64
	// lastRecallNs is the ADDITIVE Achse-01 W01-3 stamp (design/01 §4.3). It is
	// exposed through the SEPARATE LastRecallRun() method, never folded into
	// LastArmRuns() — a signature change there would silently break the OPTIONAL
	// armRunSource assertion in status.go (:31-33) and drop the guard/digest/
	// overview stamps from /api/status without a compile error (the armRunSource
	// trap). W01-4 asserts its own narrow recallRunSource interface.
	lastRecallNs atomic.Int64
	// lastDistillNs is the ADDITIVE A02-5 stamp, in the lastRecallNs cut and for
	// the same reason: its own narrow LastDistillRun() method, never folded into
	// LastArmRuns() (the armRunSource trap above).
	//
	// The distiller needs it more than the arms above do, and that is why it is
	// here rather than deferred: this arm has one state that writes NO journal
	// row on purpose — enabled, scope resolved, candidate list empty (a wrong
	// distill.checkpoint_category, or a scope holding no checkpoints). Writing a
	// row there would key it on a session that does not exist. So the stamp is
	// the only thing separating "reaching the source, finding nothing" from "not
	// running at all", and without it that pair is indistinguishable from
	// outside the process.
	lastDistillNs atomic.Int64

	// Cluster-map freshness (Cluster-Topic-Map C4, design/03 §4.7): the
	// process-local per-scope graph_overview_meta.computed_at, so the retrieval
	// stage can gate on freshness WITHOUT a query per request.
	//
	// It is NOT derived from lastOverviewNs. That stamp is set BEFORE the rebuild
	// runs and survives every skip (node-cap, advisory-lock, timeout), so it says
	// "the arm ran", never "the map is fresh" — the primary-source finding that
	// made this its own state.
	//
	// consecutiveOverviewFails counts rebuild attempts that ended in a failure or
	// a skip since the last success. It answers the question the staleness trip
	// cannot: cluster_stale says "signal off", this says "the map is not being
	// built" — without it a reproducibly timing-out rebuild is indistinguishable
	// from a correctly fail-safed feature (§4.6).
	clusterFreshMu           sync.RWMutex
	clusterFreshAt           map[string]time.Time
	clusterFreshReadAt       time.Time
	consecutiveOverviewFails atomic.Int64

	// labelState holds the last topic-label tick (Cluster-Topic-Map W6): a
	// labelSnapshot, read by /api/status through the narrow LabelingState()
	// method. An atomic.Value rather than a mutex-guarded field for the same
	// reason the arm stamps above are atomics — written by one background
	// goroutine, read by the status collector, never both.
	//
	// It carries STATE, not just a timestamp, because the label arm's most
	// important operational statement is one no timestamp can make: "I am not
	// labelling, and here is why" (below the complexity threshold, no chat
	// backend, switched off).
	labelState atomic.Value

	// embedVerifyActive is the single-flight guard of the W04-5 re-embed
	// verify runner: the migration cycle keeps ticking (drain semantics,
	// design/04 §4.1) while ONE verify goroutine works through the gate —
	// CAS-set on start, cleared on exit, so repeated verifying-without-
	// report ticks never stack a second runner. embedVerifySync (tests
	// only, set before any cycle runs) makes the trigger run the verify
	// inline for deterministic assertions.
	embedVerifyActive atomic.Bool
	embedVerifySync   bool

	// runtimeIndexDefOK maps a runtime index name of the re-embed migration
	// to the live pg_get_indexdef this process has found equal to the
	// definition its DDL builds (issue #312, runtimeIndexDefinitionSame), so
	// the pending index ensured on every migration cycle is compared once,
	// not on every tick. Written by the cycle and the verify goroutine.
	runtimeIndexDefOK sync.Map

	// Internal state.
	mu            sync.Mutex
	lastWriteAt   time.Time
	guardPending  bool
	digestPending bool
	// guardDemandTurns counts the turns interactive demand turned a pending
	// guard batch away since it last ran, from guardDemandSince (issue #673):
	// the stretch is logged once, when the batch runs (runGuard).
	guardDemandTurns int64
	guardDemandSince time.Time
	// guardHeldSince is when the first of the guard's turns in a row was held
	// back (guard.ErrHeldBack), zero after a batch that ran. Only the loop
	// that runs the guard reads and writes it.
	guardHeldSince time.Time
	// verdictInterval overrides guardVerdictInterval for the gate suite
	// (verdictEvery); 0 in production.
	verdictInterval time.Duration
	// writeGen counts the block writes the digest reads (NotifyBlockWrite,
	// NotifyWrite): the corpus state a held digest failed in (digestHold,
	// issue #518). A write of the digest's own topic map does not count.
	writeGen uint64

	// digestMaps holds the topic maps the background digest of this process
	// wrote, by id (issue #525). A map is the digest's output, and its write
	// notifies like any other: counted as a write, the notification of the map
	// one run wrote made the digest pending again — whenever it arrived after
	// the run's end — and the digest ran again after every debounce. A
	// notification naming one of these ids is no write for the digest as long
	// as the block is still the map (settleDigestMaps). A
	// rewrite of a map changes no line of a map: where the map's own type is
	// digested (system-meta is, by default), its line shows its id, title and
	// scope, and the rewrite keeps all three. Only the first write of a map
	// adds it to its own source, and the map lists itself from the next write
	// of another block on. Another instance's run writes the same rows (a
	// map's row is its category, title and scope), so its maps are known here
	// once this process has written them itself. One entry per map row: bounded
	// by the topic maps the process ever wrote.
	digestMaps map[string]digestMap
	// digestRun is the open notes of the background digest run under way, nil
	// between runs (beginDigestRun, endDigestRun).
	digestRun *digestRunNotes
	// runDigestFn is digest.RunDigest behind a seam: tests act between a run's
	// map write and the run's end through it, where the notification of that
	// write and of a block written meanwhile can arrive. nil is production.
	runDigestFn func(ctx context.Context, pool *pgxpool.Pool, blocktypes *blocktype.Registry,
		mode, language, tenantScope, homeScope string, readScopes []string) (digest.Result, error)

	// digestHold is what the digest remembers of each tenant's last run: who
	// is done with at which write generation, and who failed for good until a
	// block is written or a setting of it changes (issue #518).
	digestHold digestHold

	// Graceful shutdown: tracks running dream cycles and scheduler lifecycle.
	dreamWg sync.WaitGroup
	// migrationWg tracks the re-embed migration arm's goroutine: Run returns
	// only after its cycle has ended and flushed its counters (review of
	// #657, round 2, finding 6 — until part B the cycle ran inside Run's
	// select, which Wait covered).
	migrationWg sync.WaitGroup
	// arms are the other goroutines Run starts: they end with its context, and
	// Wait joins them once Run has returned.
	arms    armGroup
	runDone chan struct{}

	// dreamCycleCancel cancels the currently-running dream cycle (nil when idle).
	// Guarded by dreamCycleMu. SetDreamMode(Off) calls it to abort in-flight work
	// instead of waiting for the natural CycleTimeout.
	dreamCycleMu     sync.Mutex
	dreamCycleCancel context.CancelFunc

	// emptyWindowNoted remembers, per tenant scope, the (read_scopes, owned)
	// value the empty-dream-window notice was last logged for, so the notice
	// fires once per tenant and value change instead of once per cycle and
	// worker. Guarded by emptyWindowMu; nil until the first notice.
	emptyWindowMu    sync.Mutex
	emptyWindowNoted map[string]string

	// dreamBackend tells the operator once per change of state, for all dream
	// workers at once, that no backend serves the dream role and when one
	// serves again (issue #495; dream.BackendNotice).
	dreamBackend dream.BackendNotice

	// Sensitivity audit (G41): run state + the LLM seam (dreamCycleFunc
	// pattern — the decision-table test swaps classify without a backend).
	audit    auditState
	classify classifyFunc

	// Credentials pattern classify (G40): run state for the deterministic
	// re-audit. No LLM seam — sensitivity.Scan is pure.
	credClassify classifyState

	// blockDates is the state of the date pass (#451): in-memory like
	// credClassify, a restart ends the run and a new one starts over.
	blockDates datesState

	// runCtx is Run's lifecycle context, published for background jobs
	// triggered via API after boot (audit). Before Run: context.Background().
	runCtxMu sync.Mutex
	runCtx   context.Context

	// overviewWorkerArgv is the E-A worker child argv the overview rebuild
	// spawns (SetOverviewWorkerArgv; production {os.Executable(),
	// overview.WorkerCommand}, wired at boot in cmd/ctxd). nil = every
	// rebuild stays in-process (pre-E-A behaviour + fallback target).
	// Boot happens-before contract, never mutated after Run.
	overviewWorkerArgv []string

	// overviewKick wakes runOverviewRebuild before its interval elapses — the
	// manual trigger behind the manage action overview-rebuild-start (A2-Gate:
	// an engine cut must not wait six hours for its tombstone evidence).
	// Buffered(1): a kick while one is already pending coalesces; a kick
	// DURING a running rebuild arms the next loop iteration, it never
	// parallelizes rebuilds (the select is only reached between runs).
	overviewKick chan struct{}

	// graphCache is the Achse-05 W05.2 CSR-cache manager (double-buffer store +
	// Dirty-Age clock + state automaton, design/05 §4.6). graphcache owns the
	// state, this scheduler owns the cadence (runGraphCacheRebuild). Created in
	// NewScheduler so it is never nil on the production path; the ctx_link_write
	// listener marks it dirty and /api/status reads its Status. Inert while
	// graph_cache.enabled is false (the rebuild loop sleeps + re-checks).
	graphCache *graphcache.Manager
}

// SetDreamMode sets the dream operating mode and optional silent interval.
// When switching to DreamModeOff, the in-flight cycle (if any) is cancelled
// rather than allowed to run to its natural CycleTimeout — callers expect a
// prompt release of GPU/LLM resources when disabling Dream.
func (s *Scheduler) SetDreamMode(mode int32, throttleInterval time.Duration) {
	s.dreamMode.Store(mode)
	if throttleInterval > 0 {
		s.dreamThrottleInterval.Store(int64(throttleInterval))
	}
	modeStr := "on"
	switch mode {
	case DreamModeThrottled:
		modeStr = "throttled"
	case DreamModeOff:
		modeStr = "off"
	}
	if mode == DreamModeOff {
		s.dreamCycleMu.Lock()
		if s.dreamCycleCancel != nil {
			s.dreamCycleCancel()
			slog.Info("scheduler: dream disable cancelled in-flight cycle")
		}
		s.dreamCycleMu.Unlock()
	}
	slog.Info("scheduler: dream mode changed", "mode", modeStr, "silent_interval", s.getDreamThrottleInterval())
}

// GetDreamMode returns the current dream mode and silent interval.
func (s *Scheduler) GetDreamMode() (mode int32, throttleInterval time.Duration) {
	return s.dreamMode.Load(), s.getDreamThrottleInterval()
}

// LastArmRuns returns the last-run wall-clock time of the three signal-driven,
// lease-free arms (guard, digest, overview) — the P6 anti-starvation
// observation metric (design/05 §4.5, MW12). A zero time.Time means the arm
// has not run this process. The status collector maps each to a *time.Time
// (nil when zero) for the server-admin dispatch section.
func (s *Scheduler) LastArmRuns() (guard, digest, overview time.Time) {
	return nsToTime(s.lastGuardNs.Load()), nsToTime(s.lastDigestNs.Load()), nsToTime(s.lastOverviewNs.Load())
}

// LastRecallRun returns the last-run wall-clock time of the Achse-01 recall_check
// arm (design/01 §4.3). Zero time.Time = the arm has not run this process. It is
// a SEPARATE method by design (not an extra return of LastArmRuns): the status
// collector reads it through its own narrow recallRunSource assertion (W01-4),
// so the byte-identical LastArmRuns signature — and the armRunSource assertion
// that feeds guard/digest/overview into /api/status — stays untouched.
func (s *Scheduler) LastRecallRun() time.Time {
	return nsToTime(s.lastRecallNs.Load())
}

// LastDistillRun returns the last-run wall-clock time of the A02-5 distiller arm.
// Zero time.Time = no tick reached the source this process — either the arm is
// disabled or a gate stopped every tick, and the two are told apart by the
// journal, not by this stamp.
//
// Stamped PAST the gates (distill.go), the guard/digest/recall discipline: a
// deferred tick does not advance it, so the age of the stamp is the real gap.
// A SEPARATE method for the documented armRunSource reason — folding it into
// LastArmRuns would silently drop the guard/digest/overview stamps from
// /api/status without a compile error.
//
// No /api/status projection yet: that surface is a wire shape with its own
// admin gating (handler/status.go:55-65 shows the recall precedent), and it
// belongs to the wave that gives this arm an operator surface. The method is the
// half A02-5 owes.
func (s *Scheduler) LastDistillRun() time.Time {
	return nsToTime(s.lastDistillNs.Load())
}

// nsToTime converts a stored unix-nano stamp to wall-clock time; 0 → zero time.
func nsToTime(ns int64) time.Time {
	if ns == 0 {
		return time.Time{}
	}
	return time.Unix(0, ns)
}

func (s *Scheduler) getDreamThrottleInterval() time.Duration {
	ns := s.dreamThrottleInterval.Load()
	if ns <= 0 {
		return dreamThrottleDefault
	}
	return time.Duration(ns)
}

// NewScheduler creates a new Scheduler. store is the runtime-config snapshot
// source for everything hot; startup carries the restart-only parameters.
func NewScheduler(pool *pgxpool.Pool, store *config.Store, backendPool *backends.Pool, startup StartupConfig) *Scheduler {
	s := &Scheduler{
		pool:        pool,
		cfg:         store,
		backendPool: backendPool,
		startup:     startup,
		runCycle:     dream.RunDreamCycle,
		classify:     llm.ClassifyBlockBool,
		runDone:      make(chan struct{}),
		graphCache:   graphcache.NewManager(),
		overviewKick: make(chan struct{}, 1),
		distillWake:  make(chan struct{}, 1),
		distillBreak: &distillBreaker{},
	}
	s.backgroundTenantsFn = s.backgroundTenants
	s.tenantFloorFn = s.tenantFloor
	return s
}

// SetBlocktypeRegistry installs the block-type registry the NOTIFY listener
// hot-reloads (WF T3, design 01 §4.3). MUST be called at boot, before Run —
// the field is written without synchronization, relying on the boot
// happens-before (the config.Store.SetOverlay pattern). While nil the
// listener's block_type entity branch is inert.
func (s *Scheduler) SetBlocktypeRegistry(reg *blocktype.Registry) {
	s.blocktypes = reg
}

// SetModelAliasRegistry installs the model-alias registry the NOTIFY listener
// reloads (W02-03, design/02 §4.4). Same boot contract as
// SetBlocktypeRegistry: MUST be called before Run — the field is read when Run
// builds the listener, relying on the boot happens-before.
func (s *Scheduler) SetModelAliasRegistry(reg *modelalias.Registry) {
	s.modelAliases = reg
}

// ModelAliasRegistry returns the registry installed by SetModelAliasRegistry
// (nil before) — the one instance the router hands to the model-alias-*
// manage actions, so a write and the listener reload the same snapshot.
func (s *Scheduler) ModelAliasRegistry() *modelalias.Registry {
	return s.modelAliases
}

// SetGatewayLimitsRegistry installs the limits registry of the model API's
// meter (W06-15, migration 168) the NOTIFY listener reloads. Same boot
// contract as SetModelAliasRegistry: MUST be called before Run.
func (s *Scheduler) SetGatewayLimitsRegistry(reg *gatewaylimits.Registry) {
	s.gatewayLimits = reg
}

// GatewayLimitsRegistry returns the registry installed by
// SetGatewayLimitsRegistry (nil before) — the one instance the meter adapter
// and the gateway-limits-* manage actions share with the listener.
func (s *Scheduler) GatewayLimitsRegistry() *gatewaylimits.Registry {
	return s.gatewayLimits
}

// SetProjectHub installs the W9 SSE domain-event hub the NOTIFY listener forwards
// ctx_project_write payloads to. Same boot contract as SetBlocktypeRegistry: MUST
// be called before Run (the field is read when Run builds the listener, relying on
// the boot happens-before). While nil the ctx_project_write channel is not
// registered — no listener, so the 081 notifies are Postgres no-ops.
func (s *Scheduler) SetProjectHub(hub *ProjectHub) {
	s.projectHub = hub
}

// backgroundTenant is one iterated background tenant resolved from the
// authoritative register (06-C6 / 04-W6 T38). It carries TWO derived facts so a
// SINGLE TenantScopes lookup per tenant feeds both:
//
//   - scope: the config-resolution scope (the SnapshotForTenant key) AND the
//     Chain egress tenant. The default tenant -> _global (its config IS base;
//     SnapshotForTenant short-circuits, and Chain('_global') is the shared-only
//     view). A non-default tenant -> its first owned scope (the identity stand-
//     in, deterministic ORDER BY scope).
//   - owned: TenantScopes(tenant) — the entitlement ceiling the per-tenant read
//     window is clamped to (read_scopes ∩ owned, T38 §4.4-(a)). nil means
//     "unbounded": the pre-MT / register-error fallback runs the raw read_scopes
//     verbatim (the byte-identical legacy single pass). A non-nil owned (incl.
//     the default tenant's {private,shared,work} from migration 059) clamps; a
//     read_scopes value the tenant does NOT own intersects away — the
//     cross-tenant-background-read gate (T28-Lehre, design §4.4 + §5.7).
type backgroundTenant struct {
	scope string
	owned []string
	// id is the tenant (issue #555): a run's writes for it hold its gate
	// (store.WithRunTenant, runCtx), so a run that read the tenant before
	// its delete writes nothing after the delete's first step. "" in the
	// tenant-less fallback, which holds nothing.
	id string
	// gap marks every entry of a list that may miss an active tenant, or names
	// the default one without its scopes, because the register or a tenant's
	// scopes could not be read (listGap).
	gap bool
}

// listGap reports whether tenants is a list a failed read left incomplete
// (backgroundTenants). Who is absent from such a list has not left the register.
func listGap(tenants []backgroundTenant) bool {
	return slices.ContainsFunc(tenants, func(bt backgroundTenant) bool { return bt.gap })
}

// runCtx is ctx carrying bt's tenant for the run's writes (store.WithRunTenant).
func (bt backgroundTenant) runCtx(ctx context.Context) context.Context {
	return store.WithRunTenant(ctx, bt.id)
}

// backgroundTenants returns the per-tenant resolution context the background
// pipeline (dream/digest/synthesis/audit/classify) iterates over (06-C6 / T38).
// The source is the AUTHORITATIVE tenant register (context_tenants, Achse 01 /
// T05a) — NOT "SELECT DISTINCT home_scope FROM context_api_keys" (the design's
// other §4.5 example): the live corpus carries >1 active home_scope but exactly
// ONE tenant, so only the register collapses to the 1-element loop the
// pausability claim rests on (design §3.3). A home_scope iteration would
// double-run digest/daily synthesis.
//
// Suspended / offboarding tenants are dropped (test-tenant-bg-exclude, addendum
// §3.2). ONE TenantScopes lookup per tenant fills owned; the dream loop picks
// one tenant per cycle, digest/synthesis/audit/classify iterate the whole list.
//
// Fail-safe: ListTenants error (a pre-MT-schema deploy where context_tenants
// does not exist, or a transient DB error) OR no active tenant -> exactly one
// entry {scope:_global, owned:nil} — the tenant-less single pass with an
// UNBOUNDED read window (raw read_scopes). The background never aborts and never
// returns an empty list. A list a failed read left incomplete, this fallback on
// an error or one in which a tenant's scopes could not be read, says so on its
// entries (backgroundTenant.gap).
//
// SCOPE WINDOW (T38 §4.4 + AMENDMENT #3, design Z.342-348): the read window is
// read_scopes ∩ owned, NOT the DISTINCT home_scope set. owned (the Tenant->scopes
// map) is the ceiling; the register is only the tenant SELECTION. For the default
// tenant owned = {private,shared,work} (059 backfill), so read_scopes ∩ owned =
// read_scopes byte-for-byte — no cadence change at one tenant. See store.IntersectWindow.
func (s *Scheduler) backgroundTenants(ctx context.Context) []backgroundTenant {
	tenants, err := store.ListTenants(ctx, s.pool)
	if err != nil {
		return []backgroundTenant{{scope: store.GlobalScope, owned: nil, gap: true}}
	}
	gap := false
	out := make([]backgroundTenant, 0, len(tenants))
	for _, t := range tenants {
		if t.Status != "active" {
			continue // test-tenant-bg-exclude: suspended / offboarding
		}
		bt, ok := s.backgroundTenantFor(ctx, t)
		gap = gap || bt.gap
		if !ok {
			continue // non-default tenant owning no scope has no background work
		}
		out = append(out, bt)
	}
	if len(out) == 0 {
		out = append(out, backgroundTenant{scope: store.GlobalScope, owned: nil})
	}
	for i := range out {
		out[i].gap = gap
	}
	return out
}

// backgroundTenantFor maps one tenant to its background resolution context
// (06-C6 / T38) with a SINGLE TenantScopes lookup.
//
// TENANT-DECISION(bg-window): the window ceiling is owned = TenantScopes(tenant),
// NOT the DISTINCT home_scope of its keys (AMENDMENT #3). The default tenant ->
// _global config scope, owned = its real entitlements ({private,shared,work}) so
// the window clamps to exactly the legacy global read_scopes set. A non-default
// tenant -> its first owned scope (identity stand-in) + its owned set. A
// TenantScopes error keeps the DEFAULT tenant as the unbounded legacy pass
// (owned=nil, byte-identical pre-MT) but drops a non-default tenant fail-closed
// (no entitlements resolved -> no background read), with gap set. Umentscheidbar once Achse 01
// pins a tenant home_scope column.
func (s *Scheduler) backgroundTenantFor(ctx context.Context, t store.Tenant) (backgroundTenant, bool) {
	owned, err := store.TenantScopes(ctx, s.pool, t.ID)
	if t.ID == store.DefaultTenantID {
		if err != nil {
			// Default tenant, entitlement lookup failed (pre-MT schema): fall back
			// to the unbounded legacy pass so the read window is raw read_scopes.
			return backgroundTenant{scope: store.GlobalScope, owned: nil, gap: true}, true
		}
		// owned may be nil (no rows yet) -> unbounded fallback; or
		// {private,shared,work} -> clamps to the byte-identical legacy set.
		return backgroundTenant{scope: store.GlobalScope, owned: owned, id: t.ID}, true
	}
	if err != nil || len(owned) == 0 {
		return backgroundTenant{gap: err != nil}, false
	}
	return backgroundTenant{scope: owned[0], owned: owned, id: t.ID}, true
}

// backgroundTenantScopes projects backgroundTenants to the config-resolution
// scope list — the T13 tenant-SELECTION contract (which tenants, in which order),
// independent of the T38 read-window ceiling. Retained for the iteration
// regression tests; the live pipeline reads backgroundTenantsFn directly.
func (s *Scheduler) backgroundTenantScopes(ctx context.Context) []string {
	tenants := s.backgroundTenants(ctx)
	scopes := make([]string, len(tenants))
	for i, t := range tenants {
		scopes[i] = t.scope
	}
	return scopes
}

// effectiveHomeScope clamps the configured background home_scope to the tenant's
// entitlements (T38 §4.4, authoritative home-scope mapping): the config value
// when the tenant owns it, else the tenant's identity scope (owned[0]). owned ==
// nil (pre-MT / fallback) returns the config value verbatim (byte-identical
// legacy). This keeps the default tenant on "private" (it owns it) while a
// non-default tenant whose config home_scope (default "private") it does NOT own
// falls back to its own identity scope — so the digest index / daily report /
// audit pick is never written under a FOREIGN scope (which would leak the
// tenant's titles to the owner of that scope despite the clamped read window).
func effectiveHomeScope(configHome string, owned []string) string {
	if owned == nil {
		return configHome
	}
	for _, sc := range owned {
		if sc == configHome {
			return configHome
		}
	}
	return owned[0] // configHome not owned -> identity stand-in
}

// lifecycleCtx returns Run's context so API-triggered background jobs die
// with the scheduler; before Run it falls back to context.Background().
func (s *Scheduler) lifecycleCtx() context.Context {
	s.runCtxMu.Lock()
	defer s.runCtxMu.Unlock()
	if s.runCtx == nil {
		return context.Background()
	}
	return s.runCtx
}

// Wait blocks until Run has returned, the running dream cycle and the
// migration arm with it, however long they take (dream.cycle_timeout bounds
// the cycle), and then until every other arm Run started has ended or ctx is
// done; an arm still running then is named in the log. The arms' context ended
// with Run's, so an arm usually needs no longer than its statement or call
// takes to notice.
func (s *Scheduler) Wait(ctx context.Context) {
	<-s.runDone
	if left := s.arms.wait(ctx); len(left) > 0 {
		slog.Warn("scheduler: arms still running at the end of the shutdown's time, no longer waited for", "arms", left)
	}
}

// SetDispatcher wires the process-wide dispatch admission layer (MW2). Boot
// happens-before (SetOverlay pattern): installed before Run starts the
// listener goroutine and before the HTTP server serves, so the
// unsynchronized field write is safe.
func (s *Scheduler) SetDispatcher(d *dispatch.Dispatcher) {
	s.dispatcher = d
}

// backgroundAdmission is the dispatch binding of every scheduler arm (MW3,
// design/01 §4.6 N1): class background. The principal is ctx-derived inside
// Acquire (MW4, design/03 §4.1.1) — scheduler arms run on detached contexts
// without an AuthResult and are structurally background (I-D1/B8). The nil
// guard keeps a typed-nil dispatcher out of the interface
// (schedulers built without SetDispatcher fail the acquire loudly in llm,
// never with a nil-receiver panic).
func (s *Scheduler) backgroundAdmission() llm.Admission {
	adm := llm.Admission{Class: dispatch.ClassBackground}
	if s.dispatcher != nil {
		adm.Admitter = s.dispatcher
	}
	return adm
}

// interactiveDemand is the nil-safe read of the process-wide interactive-demand
// signal (dispatcher herald) the signal-driven arms defer on (design/05 §4.1,
// A5-W0 — successor of the removed query-demand mirror). Interactive demand
// counts from HTTP ingress (WithScheduler mounts inject the dispatcher, MW2
// §4.5), not from the first wire call. An unwired scheduler (tests, boot before
// SetDispatcher) reports 0: no demand, no defer, identical to the old
// zero-value counter.
func (s *Scheduler) interactiveDemand() int {
	if s.dispatcher == nil {
		return 0
	}
	return s.dispatcher.InteractiveDemand()
}

// enforcing is the nil-safe read of dispatch.Enforcing (design/05 §4.2, the
// fail-open hinge of the feature gating): true only when the dispatcher fully
// admits — enabled AND non-empty policy AND coverage of every
// background-reachable local target. The GPU arms whose vor-start yield was
// removed (audit A5-W2/MW16, dream A5-W3/MW17) gate that yield on !enforcing():
// under Enforcing the wire call waits AT THE TARGET in its background lease (the
// Herald blocks background admission while interactive demand stands), so there
// is no vor-start polling. An unwired scheduler (tests, boot before
// SetDispatcher) is never enforcing — the legacy yield fallback stays active,
// byte-identical to the pre-removal behavior (P-Fallback).
func (s *Scheduler) enforcing() bool {
	return s.dispatcher != nil && s.dispatcher.Enforcing()
}

// newRouter builds the per-cycle/per-run dream router: the live backend pool
// plus the snapshot's scope floor and pool-health reporting. Chain-time
// exclusion is the eject disable-profile (092), applied inside Pool.Chain from
// the live pool snapshot — no per-cycle config input carries it since U01-W5.
// cfg is the caller's cycle snapshot, so the scope floor travels with the same
// generation as scopes/back-off.
//
// tenant is the iterated tenant's egress scope (T38 §4.4-(b)): every chain the
// router resolves is filtered to '_global' ∪ this tenant via Pool.Chain(role, …,
// tenant). The default tenant's '_global' is the shared-only view — byte-
// identical to the pre-T38 hardcoded "". The scope floor is cfg's
// (Pool.ScopeSensitivityFloor from SnapshotForTenant, §4.4-(c)), the floor of
// the configuration alone: the routers of the embed arm, the dream loop, the
// guard verdicts, the daily report and the embed migration are built by
// tenantRouter, which raises it by the floor of every row the iterated tenant
// keeps (issue #750; the migration's over every tenant's rows). The callers
// that only resolve a chain and send no block (the recall check's model, the
// arm's worker count) build theirs here.
func (s *Scheduler) newRouter(cfg *config.Config, tenant string) *dream.Router {
	return &dream.Router{
		Pool:       s.backendPool,
		Tenant:     tenant,
		Floor:      cfg.Pool.ScopeSensitivityFloor.Apply,
		WindowFallback: cfg.Pool.ExternalNumCtxFallback,
		Report:     llm.PoolReporter(s.backendPool),
		Admit:      s.backgroundAdmission(), // MW3: dream + 03:00 daily are background (N1/N8a)
		Blocktypes:      s.blocktypes,
		EfSearch:        cfg.Query.EfSearch,
		Language:        cfg.Dream.Language,
		JSONMode:        cfg.Dream.JSONMode,
		LinkFloor:       &cfg.Dream.LinkFloorConfidence,
		Gates:           cfg.DreamWriteGates(),
		DecideMode:      cfg.Dream.DecideMode,
		DecideTieOdds:   cfg.Dream.DecideTieOdds,
		CapRetryFactor:  cfg.Dream.EvalCapRetryFactor,
		TemporalTimeout: cfg.Dream.TemporalTimeout,
		CycleTimeout:    cfg.Dream.CycleTimeout,
		// C6-C: cfg is the ITERATED tenant's generation (SnapshotForTenant at
		// the two dream call sites), so this is that tenant's own devmode and
		// the llmlog rows this router writes are unsealed only for the tenant
		// that asked for it. The two _global-scoped callers (embed migration,
		// recall check) resolve to the base generation and therefore to the
		// operator's server-wide value — correct by construction: a _global
		// arm has no other tenant to be.
		Devmode: cfg.Tenant.Devmode,
	}
}

// NotifyWrite signals that a write occurred whose block is not known — the
// reconnect backlog, a notification without a readable id. Schedules guard
// and digest.
func (s *Scheduler) NotifyWrite() {
	s.NotifyBlockWrite("")
}

// NotifyBlockTouched signals an update of the block id that changes no line of
// a topic map (blockNotifyPayload.Map): a stamp of the dream, an embedding, a
// verdict of the guard, a new content. It schedules the guard and leaves the
// digest's debounce alone (issue #525): counted as a write, a dream or an
// embedding backfill that never pauses for a debounce kept the digest from
// running, and its first pause started a run although no line had changed. A
// topic map of the background digest is noted as NotifyBlockWrite does.
func (s *Scheduler) NotifyBlockTouched(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.guardPending = true
	s.noteOwnMap(id)
}

// noteOwnMap notes a notification of a topic map the background digest wrote and
// reports whether id is one. The caller holds s.mu.
func (s *Scheduler) noteOwnMap(id string) bool {
	m, own := s.digestMaps[id]
	if own {
		m.notified = time.Now()
		s.digestMaps[id] = m
	}
	return own
}

// NotifyBlockWrite signals that the block id was written (ctx_block_write).
// It schedules the guard, and the digest unless id names a topic map the
// background digest wrote (digestMaps, issue #525). Such a notification is the
// digest's own write or a rewrite of the map, or somebody moved the map; the
// digest's next tick looks at the block and tells (settleDigestMaps).
//
// While a background digest run is under way, the notification can be one
// of the run's own maps whose id the run has not reported yet — the first
// write of a map inserts a row whose id only the write returns, and the
// notification races the return. Such an id is noted and decided when the
// run ends (endDigestRun): a map of that run is dropped, any other id is a
// write. The notes hold no more ids than the run has tenants, one map each at
// most; one id past that came from elsewhere, so it and every later one
// count at once. A write is therefore never lost to the run's end, whatever
// the order of the notifications and the run.
func (s *Scheduler) NotifyBlockWrite(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.guardPending = true
	if s.noteOwnMap(id) {
		return
	}
	s.lastWriteAt = time.Now()
	if r := s.digestRun; r != nil && id != "" && !r.foreign {
		if _, noted := r.ids[id]; noted || len(r.ids) < r.limit {
			r.ids[id] = struct{}{}
			return
		}
		r.foreign = true
	}
	s.digestPending = true
	s.writeGen++
}

// digestRunNotes are the notifications a background digest run cannot decide
// yet (NotifyBlockWrite): ids that are no known map, at most limit of them.
type digestRunNotes struct {
	limit   int                 // the maps the run can write: one per tenant
	ids     map[string]struct{} // noted ids, decided at the run's end
	foreign bool                // more ids came than the run writes maps
	// reported are the maps other digests wrote meanwhile that are no known
	// map (DigestMapWritten): one per digest request served during the run.
	reported []reportedMap
	closed  bool                // decided (endDigestRun)
}

// beginDigestRun opens the notes of a background digest run over tenants
// tenants.
func (s *Scheduler) beginDigestRun(tenants int) *digestRunNotes {
	r := &digestRunNotes{limit: tenants, ids: make(map[string]struct{}, tenants)}
	s.mu.Lock()
	s.digestRun = r
	s.mu.Unlock()
	return r
}

// digestMap is a topic map the background digest wrote.
type digestMap struct {
	window   []string  // the read window of the run that wrote it last
	notified time.Time // when a notification last named it, zero once settled
}

// settleDigestMaps decides the notifications that named a topic map the digest
// wrote: one for a block that is still that map was no write the digest reads.
// A block that is not — moved to another scope by hand, renamed, archived — is
// an ordinary one from now on, and its notification was a write like any
// other: the scope it left has no map, and a digest that reads the block lists
// it. Before, its id stayed known for the life of the process, and neither the
// move nor any later edit of the block started the digest (issue #525).
//
// One read by primary key per map write; when it fails, the next tick asks
// again.
func (s *Scheduler) settleDigestMaps(ctx context.Context) {
	s.mu.Lock()
	var ids []string
	asked := map[string]time.Time{}
	for id, m := range s.digestMaps {
		if !m.notified.IsZero() {
			ids = append(ids, id)
			asked[id] = m.notified
		}
	}
	s.mu.Unlock()
	if len(ids) == 0 {
		return
	}
	still, err := digest.MapsAmong(ctx, s.pool, ids)
	if err != nil {
		slog.Warn("scheduler: cannot tell a write of the digest's own from another, asked again on the next tick", "error", err)
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for id, at := range asked {
		m := s.digestMaps[id]
		switch {
		case !still[id]:
			delete(s.digestMaps, id)
			s.digestPending = true
			s.writeGen++
			if m.notified.After(s.lastWriteAt) {
				s.lastWriteAt = m.notified // the debounce runs from the write
			}
		case m.notified.Equal(at):
			m.notified = time.Time{}
			s.digestMaps[id] = m
		}
	}
}

// DigestMapWritten tells the scheduler that a digest outside the background
// one (POST /api/digest) wrote the topic map id over the read window window.
// The row is the background digest's as well, so a map written over another
// window — a key whose read scopes are fewer than the tenant's — would stand
// until the next block is written: it counts as a write, and the background
// digest writes its own map again after the debounce. One over the same window
// is the same map. So does a map this process's background digest never wrote:
// what window it is of is not known here, and its notification says nothing of
// it when the row stood before (blockNotifyPayload.Map).
//
// While a background run is under way, the map can be one that run wrote and
// has not reported yet, whose notification the run's end takes for its own: the
// report is kept with the run's notes and decided there (endDigestRun).
func (s *Scheduler) DigestMapWritten(id string, window []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	m, own := s.digestMaps[id]
	switch {
	case !own && s.digestRun != nil:
		s.digestRun.reported = append(s.digestRun.reported, reportedMap{id: id, window: window})
	case !own || !sameScopes(m.window, window):
		s.lastWriteAt = time.Now()
		s.digestPending = true
		s.writeGen++
	}
}

// reportedMap is a DigestMapWritten that arrived during a background run.
type reportedMap struct {
	id     string
	window []string
}

// sameScopes reports whether a and b name the same scopes, in any order.
func sameScopes(a, b []string) bool {
	sorted := func(s []string) []string { return slices.Compact(slices.Sorted(slices.Values(s))) }
	return slices.Equal(sorted(a), sorted(b))
}

// endDigestRun closes the notes r: the maps the run wrote, by id with the
// window each was read over, become known, and a noted id that is none of them
// counts as a write now. It is a no-op once r is closed, so a deferred call
// after the regular one, or after a panic of the run (maps nil: every noted id
// counts), is safe.
func (s *Scheduler) endDigestRun(r *digestRunNotes, maps map[string][]string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if r.closed {
		return
	}
	r.closed = true
	if s.digestRun == r {
		s.digestRun = nil
	}
	for id, window := range maps {
		if s.digestMaps == nil {
			s.digestMaps = make(map[string]digestMap)
		}
		m := s.digestMaps[id]
		m.window = window
		s.digestMaps[id] = m
	}
	for id := range r.ids {
		if _, own := s.digestMaps[id]; !own {
			s.digestPending = true
			s.writeGen++
			return
		}
	}
	// Another digest wrote a map this run wrote as well, over other scopes, and
	// which of the two stands is not known here: written again, it is this one's.
	// One of no known map is a write, as it is outside a run.
	for _, w := range r.reported {
		if m, own := s.digestMaps[w.id]; !own || !sameScopes(m.window, w.window) {
			s.digestPending = true
			s.writeGen++
			return
		}
	}
}

// Run starts the scheduler. Blocks until ctx is cancelled.
// Launches pgxlisten in a goroutine for LISTEN/NOTIFY and runs
// guard/digest on timer-based fallback ticks.
func (s *Scheduler) Run(ctx context.Context) {
	defer close(s.runDone)
	s.runCtxMu.Lock()
	s.runCtx = ctx
	s.runCtxMu.Unlock()
	slog.Info("scheduler: starting background scheduler",
		"guard_interval", guardInterval,
		"digest_debounce", digestDebounce,
	)

	// C4 refresh trigger TWO of three (§4.7): the boot read, so a process that
	// never gets to rebuild (another instance holds the advisory lock) still
	// starts with a truthful map instead of "nothing is built".
	s.refreshClusterFreshness(ctx)

	// Start pgxlisten in a separate goroutine (auto-reconnect, backlog handler).
	listener := NewPgxlistenListener(s.startup.DSN, s.startup.ReconnectDelay, s, s.pool, s.cfg, s.backendPool, s.blocktypes, s.projectHub)
	s.arms.start("listener", func() {
		if err := listener.Listen(ctx); err != nil && ctx.Err() == nil {
			slog.Error("scheduler: pgxlisten fatal error", "error", err)
		}
	})

	guardTicker := time.NewTicker(guardInterval)
	defer guardTicker.Stop()

	digestTicker := time.NewTicker(5 * time.Second) // Check digest debounce every 5s.
	defer digestTicker.Stop()

	// W13: the webhook inbox arm drains pending deliveries and fires one debounced
	// forge sync per project. Own ticker (the inter-tick window is the debounce
	// window, §4.4); inert until SetWebhookSyncTrigger wires a consumer.
	webhookInboxTicker := time.NewTicker(webhookInboxInterval)
	defer webhookInboxTicker.Stop()

	// D-W3: staging-store eviction on its own minute cadence (see the
	// pendingWriteEvictInterval constant for why it is not the 6h janitor).
	pendingWriteTicker := time.NewTicker(pendingWriteEvictInterval)
	defer pendingWriteTicker.Stop()

	// Achse 04 W04-4: the re-embed migration arm (design/04 §4.3 Takt,
	// BACKGROUND class, batch per cycle from hot config). Its own goroutine
	// since embed-parallel part B: its rounds run in parallel and a full
	// cycle is followed by the next at once, which a case of this select
	// would hold guard and digest for. Inert per cheap catalog probe while no
	// migration is active.
	s.migrationWg.Go(func() { s.runEmbedMigrationLoop(ctx) })

	// The dedicated embed-backfill arm (tracking issue: force-push.me/damienmoon/ctx/issues/1): pending
	// embeddings used to be backfilled only at the top of the dream loop, so
	// with dream.enabled=false (the default) or Dream switched off at runtime
	// nothing embedded them in the background. The arm runs regardless of
	// Dream; the dream loop keeps its inline call, the tx-wrapped
	// FOR NO KEY UPDATE SKIP LOCKED pick makes two pickers safe (Welle-49).
	s.arms.start("embed backfill", func() { s.runEmbedBackfillLoop(ctx) })

	// The guard verdict (guard.verdict=llm): its own loop, because a pass
	// walks model calls of minutes and the guard ticker above runs inline.
	// Inert while the key is off.
	s.arms.start("guard verdict", func() { s.runGuardVerdictLoop(ctx) })

	// Dream runs in its own goroutine(s) as continuous loop(s).
	// DreamParallelism workers all share the same DB; PickBlock's FOR UPDATE
	// SKIP LOCKED ensures distinct blocks per worker. Pending embeddings have
	// more than one picker now: the dedicated arm above, plus each dream
	// worker's inline backfillOneEmbedding before its own dream cycle. The
	// tx-wrapped FOR NO KEY UPDATE SKIP LOCKED pick keeps them on distinct
	// blocks.
	if s.startup.DreamEnabled {
		workers := s.startup.DreamParallelism
		if workers < 1 {
			workers = 1
		}
		if workers > 16 {
			workers = 16
		}
		slog.Info("scheduler: dream mode enabled (continuous)", "workers", workers)
		for i := 0; i < workers; i++ {
			s.arms.start("dream", func() { s.runDreamLoop(ctx) })
		}
	}

	// Welle 42: daily synthesis at 03:00 local (single goroutine, idempotent
	// timer-loop). Decoupled from runDreamLoop so a busy dream-cycle never
	// blocks the daily-summary cadence.
	s.arms.start("daily synthesis", func() { s.runDailySynthesis(ctx) })
	s.arms.start("overview rebuild", func() { s.runOverviewRebuild(ctx) })
	// W6: its own goroutine next to the rebuild, not a ticker arm — a label
	// batch is minutes of sequential inference and would block guard/digest.
	s.arms.start("topic labeling", func() { s.runTopicLabeling(ctx) })

	// Achse 05 W05.2: the graph-cache rebuild job (design/05 §4.3). Own goroutine
	// (like overview): boot-build on enable, hard interval + Dirty-Age-debounced
	// signal rebuilds, double-buffer swap. Inert while graph_cache.enabled is
	// false; the dirty signal (ctx_link_write) is only wired to the DB by Mig 116
	// (W05.3), so today the hard interval + reconnect backlog drive it.
	s.arms.start("graph cache", func() { s.runGraphCacheRebuild(ctx) })

	// Achse 01 W01-3: the recall_check arm (design/01 §4.3). Own goroutine (no
	// new ticker case): two cadence anchors — cheap strata on the hot interval,
	// expensive strata on the off-peak hour — with per-run config snapshot,
	// mid-run demand park and touch/time budget rotation.
	s.arms.start("recall check", func() { s.runRecallCheck(ctx) })

	// Achse A02 wave A02-5: the distiller arm (design/02 §4.8). Own goroutine
	// for the runTopicLabeling reason — a distill run is minutes of sequential
	// inference once A02-8 lands, and a ticker case would hold this select and
	// with it guard and digest (BA10). Inert while distill.enabled or
	// distill.ctx_enabled is false, which is the default for both; the startup
	// sweep runs first regardless, because an orphaned running row hides its own
	// watermark from the derivation.
	s.arms.start("distiller", func() { s.runDistiller(ctx) })

	// Issue #266: the block-counter reconcile. Own goroutine for the
	// runTopicLabeling reason — one pass recounts every scope, which at the
	// target scale is a read of the whole table, and a ticker case would hold
	// this select (guard, digest) for its length.
	s.arms.start("block count reconcile", func() { s.runBlockCountReconcile(ctx) })
	// Its fold: the delta rows the block-count triggers append are folded
	// into the counter rows every few seconds (a ticker of its own, not a
	// case of this select, so a slow fold never holds guard or digest).
	s.arms.start("block count fold", func() { s.runBlockCountFold(ctx) })
	// Issue #291: the embed_excluded markers follow a registry change of a
	// type's retrieval policy (migration 175), arm on or off.
	s.arms.start("embed excluded reconcile", func() { s.runEmbedExcludedReconcile(ctx) })
	// The six-hour housekeeping: own goroutine, since the first sweep after a
	// retention was switched on or lowered works off a whole history (issue
	// #536: 5 000 000 rows of the write log took 20.9 s), and a case of this
	// select would hold guard, digest and webhooks for it.
	s.arms.start("six-hour janitor", func() { s.runSixHourJanitorLoop(ctx) })

	for {
		select {
		case <-ctx.Done():
			slog.Info("scheduler: shutting down, waiting for active dream cycle...")
			s.dreamWg.Wait()
			s.migrationWg.Wait()
			slog.Info("scheduler: shutdown complete")
			return

		case <-guardTicker.C:
			guardTicker.Reset(s.guardTick(ctx))

		case <-digestTicker.C:
			s.digestTick(ctx)

		case <-webhookInboxTicker.C:
			s.runWebhookInbox(ctx)

		case <-pendingWriteTicker.C:
			s.runPendingWriteEviction(ctx)

		}
	}
}

// dailySynthesisHour is the local-time hour at which the daily synthesis
// fires (24h cadence). 03:00 keeps the LLM call off-peak — most users are not
// querying, so the dream backend has GPU headroom for the 200-400-word output.
const dailySynthesisHour = 3

// runDailySynthesis fires dream.GenerateDailyReport once per day at
// dailySynthesisHour local. The first tick lines up with the next 03:00
// boundary, then sleeps a fixed 24h. On error: log + retry next day (no
// in-day retry to avoid double-summary on transient Ollama hiccups).
func (s *Scheduler) runDailySynthesis(ctx context.Context) {
	defer guardPanic("daily synthesis")

	for {
		wait := timeUntilNextDailySynthesis(time.Now())
		slog.Info("scheduler: daily synthesis scheduled", "wait", wait)
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}

		// One snapshot per day-iteration (§2.3): taken after the wakeup, so
		// the 03:00 run uses the config generation current at run time, not a
		// boot copy. The LLM call chains over the pool's digest role (G28) —
		// num_ctx comes from the serving backend's row, so every chat-model
		// call site that resolves onto the same row shares the single runner
		// (distinct num_ctx → extra 27B runner → VRAM OOM). Sampling options
		// live in the pipeline (dream.dailySynthesisOptions).

		// Welle 45: hygiene pass before synthesis — remove dream_links pointing
		// to or from archived blocks. Scope-blind + cheap DELETE, runs once per
		// day (NOT per tenant). Decoupled errors: log but do not abort synthesis.
		if n, cleanupErr := dream.CleanupDanglingLinks(ctx, s.pool); cleanupErr != nil {
			slog.Error("scheduler: dangling-link cleanup failed", "error", cleanupErr)
		} else if n > 0 {
			slog.Info("scheduler: dangling-link cleanup", "removed", n)
		}

		s.dailyReports(ctx)
	}
}

// dailyReports writes the day's report of every tenant (06-C6 / T38): each
// runs under its own config generation, a tenant-visible Chain (the router's
// tenant), and its entitlement-clamped home scope. Single-tenant: a 1-element
// loop over _global == the pre-T13 single pass.
//
// The report's prompt shows titles and categories of the scope's new blocks,
// so its chain takes the tenant's floor, its rows at every one of its scopes
// folded in (tenantRouter, issue #750). A floor that cannot be read skips
// that tenant's report for the day; the other tenants' reports are written.
func (s *Scheduler) dailyReports(ctx context.Context) {
	for _, bt := range s.backgroundTenantsFn(ctx) {
		cfg := s.cfg.SnapshotForTenant(ctx, bt.scope)
		scope := effectiveHomeScope(cfg.Scheduler.HomeScope, bt.owned)
		if scope == "" {
			scope = "private"
		}
		router, err := s.tenantRouter(ctx, cfg, bt)
		if err != nil {
			slog.Error("scheduler: daily synthesis of a tenant skipped, its sensitivity floor could not be read", "scope", scope, "error", err)
			continue
		}

		slog.Info("scheduler: daily synthesis started", "scope", scope)

		blockID, err := dream.GenerateDailyReport(bt.runCtx(ctx), s.pool, router, scope)
		if errors.Is(err, store.ErrRunTenantGone) {
			slog.Info("scheduler: daily synthesis skipped — its tenant is not active", "scope", scope)
			continue
		}
		if err != nil {
			slog.Error("scheduler: daily synthesis failed", "error", err, "scope", scope)
			continue
		}
		if blockID == "" {
			slog.Info("scheduler: daily synthesis skipped (no activity)", "scope", scope)
			continue
		}
		slog.Info("scheduler: daily synthesis completed", "block_id", blockID, "scope", scope)
	}
}

// timeUntilNextDailySynthesis returns the duration from now until the next
// dailySynthesisHour boundary in the local timezone. If now is exactly at or
// before the trigger hour today, the duration is to today's trigger; otherwise
// to tomorrow's.
func timeUntilNextDailySynthesis(now time.Time) time.Duration {
	loc := now.Location()
	target := time.Date(now.Year(), now.Month(), now.Day(), dailySynthesisHour, 0, 0, 0, loc)
	if !target.After(now) {
		target = target.Add(24 * time.Hour)
	}
	return target.Sub(now)
}

// runOverviewRebuild recomputes the F5-W6 cluster supergraph (gonum Louvain,
// design 07-graph-overview.md). Own goroutine — never in a ticker arm (Louvain
// takes seconds-minutes and would block guard/digest). Liveness (B-W1): each
// run is bounded by graph_overview.rebuild_timeout + the max_nodes cap, and
// defers to active queries (demand interruption, guard/dream pattern). One
// tenant per interval, the one whose last attempt is longest ago
// (overviewTenantInLine). LLM-free, so no VRAM/OOM concern. Interval is
// hot-reloadable, and it counts from the last run, whichever process ran it
// (armTurns, issue #838): a restart neither starts it over nor runs one early.
// An initial build of every tenant runs only when the tables were never
// populated (fresh deploy).
func (s *Scheduler) runOverviewRebuild(ctx context.Context) {
	defer guardPanic("overview rebuild")

	turns := armTurns{
		s: s, arm: "overview rebuild", began: time.Now(),
		interval: func() time.Duration {
			interval := s.cfg.Snapshot().GraphOverview.RebuildInterval //nolint:forbidigo // MT 06 background: overview-rebuild cadence is a server-global policy knob; the per-tenant loop (B-W6) rotates WHICH tenant rebuilds per tick, the cadence itself stays Snapshot() (§4.4).
			if interval <= 0 {
				interval = 6 * time.Hour
			}
			return interval
		},
		// The journal has the runs of every release, so the first start with
		// the arm's row waits as every later one.
		journal: func(ctx context.Context) (time.Duration, bool, error) { return overview.LastRun(ctx, s.pool) },
		// Before the turn is taken, not after: a process that ends while it
		// waits for the queries has not had its turn.
		yield: s.yieldOverview,
		kick:  s.overviewKick,
	}

	// S2-Startup-Sweep (design/04 §4.10 Punkt 3). Genau HIER und nicht in Run():
	// dies ist der Arm, der das Journal fuehrt, und ein Sweep ausserhalb davon
	// liefe auch dann, wenn der Overview-Arm gar nicht aktiv ist.
	//
	// Eine 'running'-Zeile, die einen Daemon-Neustart ueberlebt hat, kann keinen
	// lebenden Lauf mehr beschreiben — der Prozess, der sie geoeffnet hat, ist
	// tot. Sie wird als 'failed'/'killed' geschlossen. Genau diese Zeilen sind
	// der OOM-/SIGKILL-Beleg, um dessentwillen das Journal zweiphasig ist; sie
	// duerfen nicht geloescht, sondern muessen geschlossen werden.
	s.sweepStaleOverviewRuns(ctx)

	if s.overviewNeverBuilt(ctx) {
		// Boot (never built): build EVERY tenant partition once, sequentially —
		// deliberately NOT one global run (B-W6 choice): a global boot run would
		// co-cluster all tenants' blocks in one Louvain pass (a cross-tenant
		// window the partition runs would only heal over the next N intervals),
		// and it would take the base lock while later partition runs take
		// partition locks (the B-W4 non-exclusion note). Per-tenant boot keeps
		// per-scope meta (088) consistent from the first build. Single-tenant:
		// the list has one entry — exactly one run, today's behaviour. Together
		// they are one turn of the arm.
		s.yieldOverview(ctx)
		turns.begin(ctx)
		for _, bt := range s.overviewTenants(ctx) {
			s.yieldThenRebuildOverview(ctx, bt)
			if ctx.Err() != nil {
				return
			}
		}
		turns.done(ctx)
	}

	for turns.next(ctx) {
		// A manual trigger (overview-rebuild-start) comes out of next as well:
		// the SAME code path as the interval — tenant order, yield-on-demand
		// and the run journal see no difference; only the wait is skipped. The
		// interval counts from its run, so a kick resets the cadence instead of
		// stacking an extra run. next has waited for the queries; a second wait
		// here would be one with the turn already taken.
		s.rebuildOverviewOnce(ctx, s.overviewTenantInLine(ctx, turns.round))
		turns.done(ctx)
	}
}

// KickOverviewRebuild requests an overview rebuild ahead of the interval.
// Non-blocking: returns true when the kick was armed, false when one is
// already pending (coalesced — the pending kick covers this request too).
// Safe from any goroutine; the rebuild itself still runs on the scheduler's
// own loop with its usual yield/journal/timeout semantics.
func (s *Scheduler) KickOverviewRebuild() bool {
	select {
	case s.overviewKick <- struct{}{}:
		return true
	default:
		return false
	}
}

// overviewTenants returns the tenant list the overview loop iterates —
// backgroundTenantsFn with the never-empty guarantee re-asserted locally.
//
// OWNED-DISJOINTNESS (B-W2 invariant, load-bearing): the overview input must
// be strictly owned-disjoint across tenants — graph_cluster_member keeps
// block_id as its SOLE PK (087 header). That holds because owned comes from
// TenantScopes (context_tenant_scopes = scope OWNERSHIP, one owner per scope);
// grants (context_tenant_grants) are read-widenings that feed key read_scopes
// and never appear in owned, so no block enters two tenants' Louvain inputs.
func (s *Scheduler) overviewTenants(ctx context.Context) []backgroundTenant {
	tenants := s.backgroundTenantsFn(ctx)
	if len(tenants) == 0 {
		tenants = []backgroundTenant{{scope: store.GlobalScope}}
	}
	return tenants
}

// overviewTenantInLine is the tenant whose partition waits longest for a rebuild
// attempt, one that never had one first. It is read, not counted in the process:
// a round that began at the first tenant after every start never came to the
// others where the starts are closer together than the round is long (issue
// #838).
//
// round is the position in the list to take when that cannot be told: the read
// failed, or the default tenant owns no scope and its pass is the unbounded one.
// Such a pass has no attempt of its own on record once the journal is purged, and
// a tenant without one would come first every time.
func (s *Scheduler) overviewTenantInLine(ctx context.Context, round uint64) backgroundTenant {
	tenants := s.overviewTenants(ctx)
	if len(tenants) == 1 {
		return tenants[0]
	}
	partitions := make([][]string, len(tenants))
	for i := range tenants {
		if tenants[i].owned == nil {
			return tenants[round%uint64(len(tenants))]
		}
		partitions[i] = tenants[i].owned
	}
	i, err := overview.LongestWaiting(ctx, s.pool, partitions)
	if err != nil {
		slog.Warn("scheduler: the last overview rebuild per tenant cannot be read, the next in the list is taken", "error", err)
		return tenants[round%uint64(len(tenants))]
	}
	return tenants[i]
}

// nextOverviewTenant advances the round-robin cursor over the authoritative
// tenant list (runDreamLoop pattern). Single-tenant: the list is [{_global,
// owned}], so the pick is constant and the run matches the pre-B single pass.
func (s *Scheduler) nextOverviewTenant(ctx context.Context, cursor *uint64) backgroundTenant {
	tenants := s.overviewTenants(ctx)
	bt := tenants[*cursor%uint64(len(tenants))]
	*cursor++
	return bt
}

// nextDreamTenant is the dream loop's turn of the round robin over the
// authoritative tenant list (the default tenant when the list is empty): the
// tenant of this iteration, advancing *cursor. At the start of each round it
// hands the list to the backend notice, which forgets the tenants no longer
// in it (issue #495) — a deleted tenant must not stay in its state.
func (s *Scheduler) nextDreamTenant(ctx context.Context, cursor *uint64) backgroundTenant {
	tenants := s.backgroundTenantsFn(ctx)
	if len(tenants) == 0 {
		tenants = []backgroundTenant{{scope: store.GlobalScope}}
	}
	i := *cursor % uint64(len(tenants))
	*cursor++
	if i == 0 {
		scopes := make([]string, len(tenants))
		for j := range tenants {
			scopes[j] = tenants[j].scope
		}
		s.dreamBackend.Retain(scopes)
	}
	return tenants[i]
}

// yieldThenRebuildOverview defers the rebuild while queries are active (demand
// interruption, B2-M1 — the dream pattern: wait and re-check rather than skip
// a whole interval), then runs one rebuild. Sustained query load defers
// indefinitely — interactive work outranks background compute by design.
func (s *Scheduler) yieldThenRebuildOverview(ctx context.Context, bt backgroundTenant) {
	s.yieldOverview(ctx)
	if ctx.Err() != nil {
		return
	}
	s.rebuildOverviewOnce(ctx, bt)
}

// yieldOverview waits until no query is active, or ctx has ended.
func (s *Scheduler) yieldOverview(ctx context.Context) {
	for s.interactiveDemand() > 0 {
		slog.Debug("scheduler: overview rebuild deferred, interactive demand", "count", s.interactiveDemand())
		if !sleepUnlessDone(ctx, overviewYieldWait) {
			return
		}
	}
}

// overviewNeverBuilt reports whether the overview has never been computed —
// the one case where a synchronous boot-time build is warranted. Deliberately
// unscoped, not a per-scope read (B-W5): this is the server-global boot probe
// with no caller scopes.
//
// W-A: the predicate is `computed_at IS NOT NULL`, no longer bare count(*).
// Since migration 123 a meta row can also be a pure ATTEMPT stamp (skipped,
// timed out, disabled — computed_at NULL). The old count(*) would read the
// first such stamp as "SOME rebuild ran" and suppress the boot build FOREVER;
// the first partition would then only appear after a full rebuild_interval
// plus demand yield. Without this the wave would be a live regression.
// ClusterMapComputedAt implements rrf.ClusterFreshness (design/03 §4.7): the
// MINIMUM computed_at over the caller's read scopes, or !ok when even one of
// them has no successful rebuild on record.
//
// Minimum, not maximum: max would hide a frozen partition behind a fresh one,
// and a ranking signal has no viewer to notice (the landkarte's display path
// takes max for exactly the opposite reason — someone is looking at it).
//
// Refresh trigger THREE of three (§4.7): lazily, at most once per
// max_staleness/4. Triggers one and two are the post-rebuild refresh and the
// boot read. The lazy one closes a real hole in multi-instance operation, the
// documented target state: an instance whose rebuilds always come back
// Skipped:"advisory-lock" — because ANOTHER instance is doing the work and doing
// it well — would otherwise never update its map after boot, switch itself off
// after max_staleness, and report cluster_stale about a perfectly fresh map.
func (s *Scheduler) ClusterMapComputedAt(readScopes []string) (time.Time, bool) {
	if len(readScopes) == 0 {
		return time.Time{}, false
	}
	s.maybeRefreshClusterFreshness()

	s.clusterFreshMu.RLock()
	defer s.clusterFreshMu.RUnlock()
	if s.clusterFreshAt == nil {
		return time.Time{}, false
	}
	var oldest time.Time
	for _, scope := range readScopes {
		at, ok := s.clusterFreshAt[scope]
		if !ok || at.IsZero() {
			return time.Time{}, false // one unbuilt partition disqualifies the set
		}
		if oldest.IsZero() || at.Before(oldest) {
			oldest = at
		}
	}
	return oldest, !oldest.IsZero()
}

// maybeRefreshClusterFreshness runs the lazy TTL refresh. The stamp is written
// BEFORE the query so a burst of concurrent requests produces one refresh, not
// one per request; a failed read leaves the previous map in place (degrading to
// a stale-looking map is fail-safe, degrading to an empty one would be too).
func (s *Scheduler) maybeRefreshClusterFreshness() {
	ttl := s.cfg.Snapshot().ClusterOps.MaxStaleness / 4 //nolint:forbidigo // MT 06 background: cluster-map freshness protects ONE shared artefact; the key is global-only by design (§4.9).
	if ttl <= 0 {
		ttl = time.Hour
	}
	s.clusterFreshMu.Lock()
	if time.Since(s.clusterFreshReadAt) < ttl {
		s.clusterFreshMu.Unlock()
		return
	}
	s.clusterFreshReadAt = time.Now()
	s.clusterFreshMu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	s.refreshClusterFreshness(ctx)
}

// refreshClusterFreshness re-reads graph_overview_meta into the process-local
// map. Unscoped by design: the scheduler is a process-global background arm, and
// the per-caller scope filter happens in ClusterMapComputedAt — the same split
// overviewNeverBuilt already uses.
func (s *Scheduler) refreshClusterFreshness(ctx context.Context) {
	rows, err := s.pool.Query(ctx,
		`SELECT scope, computed_at FROM graph_overview_meta WHERE computed_at IS NOT NULL`)
	if err != nil {
		slog.Warn("scheduler: cluster freshness refresh failed", "error", err)
		return
	}
	defer rows.Close()

	next := map[string]time.Time{}
	for rows.Next() {
		var scope string
		var at time.Time
		if err := rows.Scan(&scope, &at); err != nil {
			slog.Warn("scheduler: cluster freshness scan failed", "error", err)
			return
		}
		next[scope] = at
	}
	if err := rows.Err(); err != nil {
		slog.Warn("scheduler: cluster freshness rows failed", "error", err)
		return
	}
	s.clusterFreshMu.Lock()
	s.clusterFreshAt = next
	s.clusterFreshReadAt = time.Now()
	s.clusterFreshMu.Unlock()
}

// ConsecutiveOverviewFails reports how many rebuild attempts in a row ended in a
// failure or a skip. It is the /api/status counterpart to the cluster_stale trip:
// the trip says the SIGNAL is off, this says whether the MAP is still being
// built (§4.6).
func (s *Scheduler) ConsecutiveOverviewFails() int {
	return int(s.consecutiveOverviewFails.Load())
}

func (s *Scheduler) overviewNeverBuilt(ctx context.Context) bool {
	var n int
	if err := s.pool.QueryRow(ctx,
		`SELECT count(*) FROM graph_overview_meta WHERE computed_at IS NOT NULL`).Scan(&n); err != nil {
		slog.Error("scheduler: overview meta check failed", "error", err)
		return false
	}
	return n == 0
}

// stampOverviewAttempt records one non-successful rebuild attempt (W-A): the
// four exits of rebuildOverviewOnce that used to leave nothing but a log line
// now leave a database row, so a consumer of the aggregates can tell "fresh"
// from "frozen for weeks" — computed_at advances in none of them.
//
// ctx is deliberately the OUTER scheduler context, never the rebuild's rctx:
// on the timeout path rctx is expired exactly when the stamp is due.
func (s *Scheduler) stampOverviewAttempt(ctx context.Context, bt backgroundTenant, reason string, candidates map[string]int, attemptStart time.Time) {
	// C4: every non-successful exit raises the consecutive-failure counter that
	// /api/status renders. advisory-lock is counted too and deliberately so — it
	// is NOT evidence of a broken map (another instance is building it), which is
	// why the status section carries the reason alongside the number instead of
	// the number alone.
	s.consecutiveOverviewFails.Add(1)
	err := overview.StampAttempt(ctx, s.pool, bt.id, bt.owned, reason, candidates, attemptStart)
	if errors.Is(err, store.ErrRunTenantGone) {
		// The tenant's delete began since the cycle read it (issue #555): no
		// row of its scopes is written after that. This is also where a
		// refusal of the worker process ends, which arrives as text and takes
		// the error exit of the rebuild.
		slog.Info("scheduler: overview attempt not stamped — its tenant is not active", "reason", reason, "tenant_scope", bt.scope)
		return
	}
	if err != nil {
		slog.Error("scheduler: overview attempt stamp failed", "error", err,
			"reason", reason, "tenant_scope", bt.scope, "scope_filter", bt.owned)
	}
}

// renderRootMap writes this tenant's root map after a rebuild ATTEMPT (W-D,
// design/02 §4.2). It runs on ALL five exits — success, node-cap/advisory-lock/
// empty-node-cut skip, timeout, error, and the two early returns — because the
// exits that produce NO partition are exactly the ones the map has to report:
// a map that only appears after a successful rebuild can never say "frozen".
//
// The tenant snapshot is taken HERE and not inherited from rebuildOverviewOnce:
// that function reads the server-global Snapshot() (its //nolint documents why)
// and therefore has neither HomeScope nor ReadScopes. rootmap.Run needs the full
// BP-4 split — tenant key for the policy overlay, entitlement-clamped write
// scope, clamped read window — and the live artefact `topic-map-hth` (title says
// hth, scope says work) is what skipping that split leaves behind.
//
// Failures are WARN, never fatal: the map is an artefact of the rebuild, not a
// precondition for it, and a scheduler arm that dies over a rendering problem
// would take the partition with it.
func (s *Scheduler) renderRootMap(ctx context.Context, bt backgroundTenant) {
	cfgT := s.cfg.SnapshotForTenant(ctx, bt.scope)
	if !cfgT.RootMap.Enabled {
		return // flag off ⇒ no query, no block: W-D is a no-op deploy
	}
	if s.blocktypes == nil {
		// The registry-unwired exit reaches this too. Deliberately no map: an
		// index block that cannot be classified into system-meta is a retrieval
		// candidate, so writing one here would trade a missing map for corpus
		// pollution. The rebuild's own slog.Error already names the wiring gap.
		slog.Warn("scheduler: root map skipped — block-type registry not wired", "tenant_scope", bt.scope)
		return
	}

	res, err := rootmap.Run(ctx, s.pool, s.blocktypes.SnapshotForTenant(ctx, bt.scope),
		rootmap.Config{
			Enabled:            true,
			BudgetBytes:        cfgT.RootMap.BudgetBytes,
			FooterReserveBytes: cfgT.RootMap.FooterReserveBytes,
			SmallClusterMax:    cfgT.RootMap.SmallClusterMax,
			CountTimeout:       cfgT.RootMap.CountTimeout,
			RebuildInterval:    cfgT.GraphOverview.RebuildInterval,
			SuperEnabled:       cfgT.RootMap.SuperEnabled,
			// E3-01: the map's scaffolding follows the same corpus language knob
			// as the cluster labels it prints.
			Language: cfgT.Dream.Language,
		},
		effectiveHomeScope(cfgT.Scheduler.HomeScope, bt.owned),
		store.IntersectWindow(cfgT.Scheduler.ReadScopes, bt.owned))
	switch {
	case errors.Is(err, store.ErrRunTenantGone):
		slog.Info("scheduler: root map skipped — its tenant is not active", "tenant_scope", bt.scope)
	case err != nil:
		slog.Warn("scheduler: root map failed", "error", err, "tenant_scope", bt.scope)
	case res.Written:
		slog.Info("scheduler: root map updated", "title", res.Title,
			"content_length", res.Length, "tenant_scope", bt.scope)
	default:
		slog.Debug("scheduler: root map unchanged", "title", res.Title,
			"reason", res.Reason, "tenant_scope", bt.scope)
	}
}

// rebuildOverviewOnce runs a single rebuild if enabled. The Enabled gate lives
// here (not the loop) so a hot toggle takes effect on the next tick. bt is the
// round-robin tenant pick (B-W1 foundation): today it only labels the run —
// B-W6 threads its owned set as the rebuild scope filter. Each run is bounded
// by rebuild_timeout (B2-C1); on expiry the worker child is SIGKILLed (E-B —
// the regular path, argv boot-wired in cmd/ctxd) while the loop stays live;
// only the in-process FALLBACK still abandons a Modularize goroutine until
// convergence (documented leak, overview.clusterWithCtx).
func (s *Scheduler) rebuildOverviewOnce(ctx context.Context, bt backgroundTenant) {
	// A bound tenant owning nothing has no partition. The overview package
	// reads an EMPTY scope filter as the global run (global load, TRUNCATE
	// teardown, global attempt stamp), so it must never get one: no rebuild,
	// no stamp, no root map, no purge for this tick. backgroundTenantFor never
	// yields such an owned set today; the gate keeps it that way here.
	if boundEmpty(bt.owned) {
		slog.Debug("scheduler: overview rebuild skipped — tenant owns no scope", "tenant_scope", bt.scope)
		return
	}
	// W-A: the attempt clock starts BEFORE the first gate — every one of the
	// five exits stamps against it, and the stamp's ON CONFLICT condition
	// (computed_at < attemptStart) uses it to discard a stamp that a
	// concurrent successful run has already overtaken.
	attemptStart := time.Now()
	// W-D: the root map is written after the rebuild ATTEMPT — every one of the
	// five exits, which is the only way the map can report its own cap. A defer
	// rather than five call sites: the deferred call cannot be forgotten by a
	// sixth exit added later, and it runs AFTER the stamp of each exit, so the
	// map reads the liveness row this very attempt just wrote. It takes the
	// OUTER ctx on purpose — on the timeout path rctx is expired exactly when
	// the map is due.
	defer s.renderRootMap(bt.runCtx(ctx), bt)
	cfg := s.cfg.Snapshot() //nolint:forbidigo // MT 06 background: overview rebuild gate/resolution/cap/timeout are server-global policy knobs, not tenant-scoped — the B-W6 per-tenant loop varies the SCOPE FILTER per tick, not these.
	if !cfg.GraphOverview.Enabled {
		s.stampOverviewAttempt(ctx, bt, "disabled", nil, attemptStart)
		return
	}
	// W8: the retention purge runs AFTER the rebuild tick, in the parent, in
	// its own short transactions — never inside the persist transaction and
	// never under its advisory lock (design/01 §4.8). A deferred call rather
	// than five call sites: every exit past this gate is a completed tick, and
	// an expired grave is expired whether the rebuild succeeded, was skipped by
	// the node cap or timed out. ctx is the OUTER scheduler context on purpose
	// — on the timeout path the rebuild's own context is already dead.
	defer s.purgeTopicTombstones(ctx, bt, cfg.GraphOverview.TombstoneRetention)
	// S2: die Journal-Retention laeuft im selben Arm wie die Grabstein-Retention
	// — im ELTERNprozess, nach dem Tick, in eigenen kurzen Transaktionen und
	// niemals innerhalb der persist-Tx oder unter ihrem Advisory-Lock (Gate
	// S2-G3). Ein Purge im Lock waere genau die Sorte Arbeit, die lock_held_ms
	// aufblaeht, ohne dass jemand sie dort vermutet.
	defer s.purgeOverviewRuns(ctx, cfg.GraphOverview.RunRetention)
	// WF T6: the rebuild consumes the BASE registry snapshot (the rebuild is
	// ONE global run today; the per-tenant rebuild — B-W6 — keeps consuming
	// the BASE snapshot and varies only the scope filter; design/01 §9.6
	// caveat, T12 boundary). nil registry = wiring gap: skip loudly rather
	// than cluster with a stale type set.
	if s.blocktypes == nil {
		slog.Error("scheduler: overview rebuild skipped — block-type registry not wired")
		s.stampOverviewAttempt(ctx, bt, "registry-unwired", nil, attemptStart)
		return
	}
	typeSet := s.blocktypes.Snapshot()

	timeout := cfg.GraphOverview.RebuildTimeout
	if timeout <= 0 {
		timeout = 15 * time.Minute
	}
	rctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	// B-W6: the tenant's owned set IS the partition (scope filter for load,
	// teardown, aggregation, meta and the advisory lock — lockKeyForScopes).
	// owned may be nil on two legitimate paths (masterplan anchor: the
	// {private,shared,work} default is a migration seed, not a code guarantee;
	// and the register-error fallback) — a nil filter runs the byte-identical
	// global pass under the base lock key. E1 (B-W0 measurement): at the
	// current corpus every block lies inside owned, so the default tenant's
	// scoped run equals the global run; future drift shows up in the
	// NodeCount log below and fails the B1-M2 integration assert.
	// E-A/E-B (design/05 §4.7): the rebuild runs in a worker child process
	// when one is wired (SetOverviewWorkerArgv) — result-identical by the
	// fixed-seed determinism contract, self-deprioritized to nice 19 + idle
	// I/O — and falls back in-process when the child cannot be started. rctx
	// bounds BOTH paths: the child is SIGKILLed on timeout (CommandContext,
	// E-B kill probes); only the in-process fallback keeps the documented
	// Modularize goroutine leak (overview.clusterWithCtx).
	// Stamp the actual-run marker (MW12/§4.5): reached only past the enabled +
	// registry gates and the yield loop, so it reflects a real rebuild pass.
	start := time.Now()
	s.lastOverviewNs.Store(start.UnixNano())
	// S2 (Achse 04, Mig 130): die Journal-Zeile entsteht VOR dem Spawn.
	//
	// Das ist die ganze Pointe der Welle: der Rebuild laeuft im Kindprozess,
	// der rebuild_timeout ist ein SIGKILL ohne Grace (overview_worker.go:89-97),
	// und ein per Timeout oder cgroup-OOM getoetetes Kind liefert keine Stats.
	// Eine Zeile, die erst nach dem Lauf entstuende, fehlte genau fuer den Lauf,
	// der am Budget stirbt. Eine 'running'-Zeile ohne Abschluss IST der Beleg.
	//
	// Ein Journal-Fehler ist NICHT fatal: der Rebuild ist die Arbeit, das
	// Journal die Buchfuehrung darueber. Ein nicht schreibbares Protokoll darf
	// keinen Lauf verhindern — es wird laut geloggt, und FinishRun laeuft mit
	// leerer runID ins no-op.
	runID, jerr := overview.StartRun(ctx, s.pool, overview.RunStart{
		Tenant:     bt.id,
		ScopeSet:   bt.owned,
		Engine:     cfg.GraphOverview.Engine,
		Resolution: cfg.GraphOverview.Resolution,
		// candidate_n ist hier noch unbekannt (es entsteht erst in loadNodes,
		// also im Kind) — es wird beim Abschluss nachgetragen. max_nodes_eff
		// dagegen ist eine ELTERN-Entscheidung und gehoert deshalb in die
		// Start-Zeile: sie gilt auch dann, wenn das Kind nie antwortet.
		// UD-07-04: welcher der beiden Cap-Keys gilt, entscheidet die ENGINE.
		// Der Elternprozess muss den effektiven Wert kennen, BEVOR das Kind
		// startet — die Start-Zeile gilt auch dann, wenn das Kind nie antwortet.
		MaxNodesEff: overview.EffectiveMaxNodes(cfg.GraphOverview.Engine,
			cfg.GraphOverview.MaxNodes, cfg.GraphOverview.MaxNodesCtx),
		ParentRSSKb: overview.ReadVmHWMkB(),
	})
	if errors.Is(jerr, store.ErrRunTenantGone) {
		// The tenant's delete has begun (issue #555): no journal row, no
		// rebuild; the next cycle leaves the tenant out.
		slog.Info("scheduler: overview rebuild skipped — its tenant is not active", "tenant_scope", bt.scope)
		return
	}
	if jerr != nil {
		slog.Error("scheduler: overview run journal not opened", "error", jerr,
			"tenant_scope", bt.scope, "scope_filter", bt.owned)
	}
	stats, err := s.executeOverviewRebuild(rctx, overview.Options{
		Resolution:    cfg.GraphOverview.Resolution,
		VisibleTypes:  typeSet.VisibleTypes(),
		OverviewTypes: typeSet.OverviewTypes(),
		MaxNodes:      cfg.GraphOverview.MaxNodes,
		ScopeFilter:   bt.owned,
		RunTenant:     bt.id,
		// S3: der CSR-Loader steuert den Rechenpfad IM KIND, also muss der
		// Schalter ueber die Prozessgrenze. Default aus.
		CSRLoader: cfg.GraphOverview.CSRLoader,
		// S6+S7: Engine, Zeitbudget, ctx-Cap und Refinement — EIN IPC-Fenster.
		Engine:      cfg.GraphOverview.Engine,
		TimeBudget:  cfg.GraphOverview.TimeBudget,
		MaxNodesCtx: cfg.GraphOverview.MaxNodesCtx,
		Refine:      cfg.GraphOverview.Refine,
		// S7b: das Budget reist mit, weil die Vorab-Abschaetzung im Rebuild
		// laeuft — auch auf dem In-Process-Fallback-Pfad, wo es keine
		// Kind-Umgebung gibt.
		ComponentSplit: cfg.GraphOverview.ComponentSplit,
		DeltaPersist:   cfg.GraphOverview.DeltaPersist,
		WorkerMemLimit: int64(cfg.GraphOverview.WorkerMemLimit),
		// W3: the tombstone re-attach probe runs inside the persist tx, i.e.
		// in the worker CHILD — the window has to cross the boundary. The
		// purge that consumes the same key stays in the parent (W8).
		TombstoneRetention: cfg.GraphOverview.TombstoneRetention,
		// W-F: the meta level is computed in the same compute window as the
		// main Louvain, i.e. in the child. The row target is the MAP's capacity
		// — the level exists to fit the map, so the map's own budget formula is
		// the only honest source for it (rootmap.NodeLimitFor, one function, no
		// second rounding rule).
		SuperEnabled: cfg.RootMap.SuperEnabled,
		SuperTargetRows: rootmap.NodeLimitFor(cfg.RootMap.BudgetBytes,
			cfg.RootMap.FooterReserveBytes),
		SuperMinResolution: cfg.RootMap.SuperMinResolution,
		SuperMaxNodes:      cfg.RootMap.SuperMaxNodes,
	})
	if errors.Is(err, store.ErrRunTenantGone) {
		// The tenant's delete began while the rebuild ran (issue #555): its
		// persist wrote nothing, and the next cycle leaves the tenant out.
		// (Through the worker process the error arrives as text and is
		// logged below.)
		slog.Info("scheduler: overview rebuild skipped — its tenant is not active", "tenant_scope", bt.scope)
		s.closeOverviewRun(ctx, runID, overview.RunResult{Outcome: "failed", SkipReason: "tenant-deleted", Stats: stats})
		return
	}
	if err != nil {
		// W-A: distinguish the two failure shapes the map has to tell apart.
		// A rebuild_timeout SIGKILLs the worker child (overview_worker.go:
		// 89-97) and surfaces here as a plain exec failure — the DEADLINE on
		// rctx is the discriminator, and 'timeout' is the outcome that
		// DOMINATES at 1M+ (cluster.go:69-73), not an exotic branch.
		reason := "error"
		if errors.Is(rctx.Err(), context.DeadlineExceeded) {
			reason = "timeout"
		}
		slog.Error("scheduler: overview rebuild failed", "error", err, "skip_reason", reason,
			"tenant_scope", bt.scope, "scope_filter", bt.owned, "timeout", timeout, "elapsed", time.Since(start))
		s.stampOverviewAttempt(ctx, bt, reason, stats.CandidateCount, attemptStart)
		// Kind-seitige Felder bleiben hier NULL: bei einem getoeteten Kind sind
		// sie schlicht unbekannt, und NULL ist die ehrliche Antwort. Was der
		// Elternprozess weiss — Ausgang, Grund, Abschlusszeit — steht in der Zeile.
		s.closeOverviewRun(ctx, runID, overview.RunResult{
			Outcome: "failed", SkipReason: reason, Stats: stats,
		})
		return
	}
	if stats.Skipped {
		slog.Info("scheduler: overview rebuild skipped", "reason", stats.SkipReason,
			"tenant_scope", bt.scope, "scope_filter", bt.owned)
		s.stampOverviewAttempt(ctx, bt, stats.SkipReason, stats.CandidateCount, attemptStart)
		s.closeOverviewRun(ctx, runID, overview.RunResult{
			Outcome: "skipped", SkipReason: stats.SkipReason, Stats: stats,
		})
		return
	}
	// Fifth exit — success. It stamps too, but inside the persist tx: the
	// metaWrite SQL sets last_attempt_at = computed_at and skip_reason = NULL
	// in the same statement, which is how a good run CLEARS a recorded cap.
	//
	// C4 refresh trigger ONE of three (§4.7): after every NON-skipped rebuild.
	// The counter resets here and only here — a success is the only thing that
	// clears "the map is not being built".
	s.consecutiveOverviewFails.Store(0)
	s.refreshClusterFreshness(ctx)
	slog.Info("scheduler: overview rebuild complete",
		"clusters", stats.ClusterCount, "nodes", stats.NodeCount,
		"edge_rows", stats.EdgeRows, "modularity", stats.Modularity,
		"tenant_scope", bt.scope, "scope_filter", bt.owned, "elapsed", time.Since(start))

	// C8: the centroid build. Placed HERE and nowhere else, on three counts:
	//
	//   - AFTER the persist commit, in its own transaction and under its own
	//     budget (masterplan K5). Inside the persist tx it would put the whole
	//     rebuild under one all-or-nothing timeout, and at the target scale the
	//     sum would overrun reproducibly — freezing the map behind a correct
	//     fail-safe that hides the freeze;
	//   - in the PARENT process, like the W8 purge, so the arm needs nothing from
	//     the worker IPC protocol (the axis keeps exactly ONE protocol change);
	//   - only on the SUCCESS path. A skipped or failed rebuild changed no
	//     membership, so the diff would find nothing and the run would be pure
	//     cost against a frozen map.
	s.closeOverviewRun(ctx, runID, overview.RunResult{Outcome: "ok", Stats: stats})
	s.buildClusterCentroids(ctx, bt, cfg)
}

// closeOverviewRun schliesst die Journal-Zeile dieses Laufs ab (S2).
//
// ctx ist der AEUSSERE Scheduler-Kontext, nie rctx: auf dem Timeout-Pfad ist
// rctx genau dann abgelaufen, wenn der Abschluss faellig ist — dieselbe Regel,
// die stampOverviewAttempt und renderRootMap schon tragen.
//
// Fehler werden geloggt und fallen gelassen. Das Journal ist Beobachtung, kein
// Steuerpfad: ein Schreibfehler darf den Rebuild-Tick nicht abbrechen und schon
// gar nicht einen erfolgreichen Lauf nachtraeglich zum Fehler machen.
func (s *Scheduler) closeOverviewRun(ctx context.Context, runID string, r overview.RunResult) {
	if err := overview.FinishRun(ctx, s.pool, runID, r); err != nil {
		slog.Error("scheduler: overview run journal not closed", "error", err,
			"run_id", runID, "outcome", r.Outcome)
	}
}

// buildClusterCentroids runs the C8 arm for the partitions this tick rebuilt.
//
// Gated by cluster.centroid_build (default false), so the shipped state is dark:
// the table stays empty and the rebuild's wall clock is the pre-C8 one. A
// failure is logged and dropped — the same posture as the tombstone purge. The
// centroid is an OPTIONAL query-independent prior, and the read path treats a
// missing row as "no signal" (never "distance infinite"), so a failed build
// degrades the retrieval to the pure C3 seed derivation instead of degrading the
// rebuild to "failed".
//
// The timeout hangs off the OUTER scheduler context, never off the rebuild's
// rctx: rctx is what the arm is being decoupled FROM, and on the timeout path it
// is already dead.
func (s *Scheduler) buildClusterCentroids(ctx context.Context, bt backgroundTenant, cfg *config.Config) {
	if !cfg.ClusterOps.CentroidBuild { //nolint:forbidigo // MT 06 background: the centroid build steers ONE process-wide background pass over a SHARED artefact — global-only by design (§4.9).
		return
	}
	if s.blocktypes == nil {
		return // same wiring gate the rebuild itself passed through
	}
	cctx, cancel := context.WithTimeout(ctx, overview.CentroidTimeout(cfg.ClusterOps.CentroidTimeout))
	defer cancel()

	start := time.Now()
	st, err := overview.BuildCentroids(cctx, s.pool, bt.owned, overview.CentroidOptions{
		Batch:        cfg.ClusterOps.CentroidBatch,
		WorkMem:      cfg.ClusterOps.CentroidWorkMem,
		ANNThreshold: cfg.ClusterOps.CentroidANNThreshold,
		VisibleTypes: s.blocktypes.Snapshot().VisibleTypes(),
	})
	if err != nil {
		slog.Warn("scheduler: cluster centroid build failed", "error", err,
			"tenant_scope", bt.scope, "scope_filter", bt.owned,
			"dirty", st.Dirty, "recomputed", st.Recomputed, "batches", st.Batches,
			"elapsed", time.Since(start))
		return
	}
	// Logged even at zero: "the arm ran and found nothing to do" is the steady
	// state of the incremental path and the number that proves the diff works.
	// recomputed vs renamed is the K13 split — how much of the churn was real
	// membership movement and how much was a minUUID rename that cost one column.
	slog.Info("scheduler: cluster centroids built",
		"dirty", st.Dirty, "recomputed", st.Recomputed, "renamed", st.Renamed,
		"swept", st.Swept, "batches", st.Batches, "ann_index", st.IndexState,
		"tenant_scope", bt.scope, "scope_filter", bt.owned, "elapsed", time.Since(start))
}

// purgeTopicTombstones removes the topics whose retention window has expired
// (Cluster-Topic-Map W8).
//
// It reads the window straight from the config snapshot and never crosses the
// worker boundary — that is what keeps the axis at exactly ONE IPC protocol
// change (W3's). A failure is logged and dropped: retention is housekeeping, and
// a background arm that propagated it would turn "the table did not shrink" into
// "the rebuild failed".
func (s *Scheduler) purgeTopicTombstones(ctx context.Context, bt backgroundTenant, retention time.Duration) {
	if retention <= 0 {
		return // documented operating state: never delete
	}
	start := time.Now()
	purged, err := overview.PurgeTombstones(ctx, s.pool, bt.owned, retention)
	if err != nil {
		slog.Warn("scheduler: topic tombstone purge failed", "error", err,
			"tenant_scope", bt.scope, "scope_filter", bt.owned, "purged", purged)
		return
	}
	if purged > 0 {
		slog.Info("scheduler: topic tombstones purged", "purged", purged,
			"tenant_scope", bt.scope, "scope_filter", bt.owned,
			"retention", retention, "elapsed", time.Since(start))
	}
}

// sweepStaleOverviewRuns closes run-journal rows orphaned by a daemon crash (S2).
func (s *Scheduler) sweepStaleOverviewRuns(ctx context.Context) {
	timeout := s.cfg.Snapshot().GraphOverview.RebuildTimeout //nolint:forbidigo // MT 06 background: the rebuild budget is a server-global policy knob; the sweep is a process-wide boot pass over ONE shared journal.
	n, err := overview.SweepStaleRuns(ctx, s.pool, timeout)
	if err != nil {
		slog.Warn("scheduler: overview run journal sweep failed", "error", err)
		return
	}
	if n > 0 {
		// INFO, nicht DEBUG: jede dieser Zeilen ist ein Lauf, der ohne Abschluss
		// gestorben ist — bei 512 MiB cgroup und einem Ist-Pfad, der am 200k-Cap
		// 423 MB belegt (S1), ist das der erwartete Ort fuer einen OOM-Befund.
		slog.Info("scheduler: overview run journal — orphaned running rows closed as killed", "rows", n)
	}
}

// purgeOverviewRuns trims the run journal to graph_overview.run_retention (S2).
func (s *Scheduler) purgeOverviewRuns(ctx context.Context, retention time.Duration) {
	if retention <= 0 {
		return // documented operating state: keep the full forensic window
	}
	purged, err := overview.PurgeRuns(ctx, s.pool, retention)
	if err != nil {
		slog.Warn("scheduler: overview run journal purge failed", "error", err, "purged", purged)
		return
	}
	if purged > 0 {
		slog.Debug("scheduler: overview run journal purged", "purged", purged, "retention", retention)
	}
}

// runEmbedCacheEviction prunes the embed cache on a fixed interval. Combines TTL
// (entries not accessed within embedCacheTTLDays) with a size cap (oldest rows
// above embedCacheMaxRows). Runs every embedCacheEvictInterval; failures log but
// never propagate — cache is an optimisation, not load-bearing.
func (s *Scheduler) runEmbedCacheEviction(ctx context.Context) {
	defer guardPanic("embed cache eviction")
	janitorArm(ctx, "embed cache eviction", "scheduler: embed cache evicted", "rows",
		func(ctx context.Context) (int64, error) {
			return embedcache.Evict(ctx, s.pool, embedCacheTTLDays, embedCacheMaxRows)
		})
}

// runSixHourJanitorLoop runs the housekeeping bundle when its last run, by
// whichever process, is embedCacheEvictInterval ago (armTurns, issue #838), until
// ctx ends. One goroutine, so one bundle at a time per process.
func (s *Scheduler) runSixHourJanitorLoop(ctx context.Context) {
	turns := armTurns{
		s: s, arm: "six-hour janitor", began: time.Now(),
		interval: func() time.Duration { return embedCacheEvictInterval },
	}
	for turns.next(ctx) {
		s.runSixHourJanitor(ctx)
		turns.done(ctx)
	}
}

// runSixHourJanitor is the housekeeping bundle that shares the embed-cache
// tick (runSixHourJanitorLoop).
//
// It became a named method with the ninth line (wave C5-B, finding N-13): a
// retention consumer that is built but never fired is the failure mode this
// arm has already had, and the bundle can only be probed as the thing the
// TICKER runs if it has a name. Every member logs its own failure and returns;
// none may abort the bundle, so the order carries no meaning beyond
// readability.
func (s *Scheduler) runSixHourJanitor(ctx context.Context) {
	s.runEmbedCacheEviction(ctx)
	s.runLLMLogRetention(ctx)
	s.runWebChatRetention(ctx)
	s.runWebhookRetention(ctx)
	s.runOAuthCodeGC(ctx)
	s.runOAuthTokenGC(ctx)
	s.runSSOStateGC(ctx)
	s.runRecallRetention(ctx)
	s.runDistillRetention(ctx)
	s.runWriteLogRetention(ctx)
}

// runWriteLogRetention deletes context_write_log rows older than
// scheduler.writelog_retention_days (issue #277), in batches. Shares the
// embed-cache janitor tick. retention=0 makes EvictWriteLog a no-op (every
// row kept, the shipped default).
func (s *Scheduler) runWriteLogRetention(ctx context.Context) {
	defer guardPanic("write log retention")
	days := s.cfg.Snapshot().Scheduler.WriteLogRetentionDays //nolint:forbidigo // MT 06 background: write-log retention is a server-global janitor policy over a process-wide audit table, not tenant-scoped.
	janitorArm(ctx, "write log retention", "scheduler: write log rows evicted", "rows",
		func(ctx context.Context) (int64, error) {
			return store.EvictWriteLog(ctx, s.pool, days)
		}, "retention_days", days)
}

// runLLMLogRetention NULLs context_llm_log prompt/response bodies older than
// the configured retention (masterplan E4 Body-NULLing — the telemetry row
// survives). Shares the embed-cache janitor tick. retention=0 makes
// EvictBodies a no-op (bodies kept forever).
func (s *Scheduler) runLLMLogRetention(ctx context.Context) {
	defer guardPanic("llmlog retention")
	days := s.cfg.Snapshot().Scheduler.LLMLogRetentionDays //nolint:forbidigo // MT 06 background: llmlog retention is a server-global janitor policy over a process-wide table, not tenant-scoped.
	janitorArm(ctx, "llmlog retention", "scheduler: llmlog bodies evicted", "rows",
		func(ctx context.Context) (int64, error) {
			return llmlog.EvictBodies(ctx, s.pool, days)
		}, "retention_days", days)
}

// runWebChatRetention deletes web-chat sessions whose updated_at is older than
// webchat.session_retention (messages cascade). Shares the embed-cache janitor
// tick. retention=0 makes DeleteExpiredSessions a no-op (sessions kept forever
// — the shipped default; the operator opts in to retention, 06 §3.1).
func (s *Scheduler) runWebChatRetention(ctx context.Context) {
	defer guardPanic("webchat retention")
	hours := float64(s.cfg.Snapshot().WebChat.SessionRetention) //nolint:forbidigo // MT 06 background: webchat session retention is a server-global janitor policy over a process-wide table, not tenant-scoped.
	ttl := time.Duration(hours * float64(time.Hour))
	janitorArm(ctx, "webchat retention", "scheduler: webchat sessions deleted", "rows",
		func(ctx context.Context) (int64, error) {
			return store.DeleteExpiredSessions(ctx, s.pool, ttl)
		}, "retention_hours", hours)
}

// runOAuthCodeGC sweeps expired OAuth authorization codes (098, design 03 §4;
// shares the embed-cache janitor tick). Correctness never depends on this
// sweep — TakeOAuthCode rejects stale codes regardless; the GC only keeps the
// table from accumulating dead 5-minute rows.
func (s *Scheduler) runOAuthCodeGC(ctx context.Context) {
	defer guardPanic("oauth code gc")
	janitorArm(ctx, "oauth code gc", "scheduler: oauth codes evicted", "rows",
		func(ctx context.Context) (int64, error) {
			return store.EvictExpiredOAuthCodes(ctx, s.pool)
		})
}

// runOAuthTokenGC sweeps opaque-token rows 7 days past expiry (099, design 03
// §4; shares the embed-cache janitor tick). Correctness never depends on this
// sweep — LookupAccessToken rejects stale tokens regardless; the long grace
// deliberately preserves expired refresh rows as S4 reuse-detection evidence.
func (s *Scheduler) runOAuthTokenGC(ctx context.Context) {
	defer guardPanic("oauth token gc")
	janitorArm(ctx, "oauth token gc", "scheduler: oauth tokens evicted", "rows",
		func(ctx context.Context) (int64, error) {
			return store.EvictExpiredOAuthTokens(ctx, s.pool)
		})
}

// runSSOStateGC sweeps expired SSO login states (101, design 04 §3.3; shares
// the embed-cache janitor tick). Correctness never depends on this sweep —
// ConsumeSSOState checks expires_at itself; the GC only keeps abandoned
// logins from accumulating dead rows.
func (s *Scheduler) runSSOStateGC(ctx context.Context) {
	defer guardPanic("sso state gc")
	janitorArm(ctx, "sso state gc", "scheduler: sso states evicted", "rows",
		func(ctx context.Context) (int64, error) {
			return store.EvictExpiredSSOStates(ctx, s.pool)
		})
}

// runPendingWriteEviction drops aged context_pending_writes chunks
// (writes.confirm_retention, D-W3). Own minute ticker, no yield: the tick is
// one cheap catalog call (drop_chunks), never a scan — nothing to defer for.
// retention=0 makes EvictPendingWrites a no-op (stages kept forever, D-E3:
// eviction stays decoupled from the confirm_ttl expiry clock).
func (s *Scheduler) runPendingWriteEviction(ctx context.Context) {
	defer guardPanic("pending-write eviction")
	hours := float64(s.cfg.Snapshot().Writes.ConfirmRetention) //nolint:forbidigo // MT 06 background: staging-store retention is a server-global janitor policy over a process-wide table, not tenant-scoped.
	retention := time.Duration(hours * float64(time.Hour))
	janitorArm(ctx, "pending-write eviction", "scheduler: pending-write chunks dropped", "chunks",
		func(ctx context.Context) (int64, error) {
			return store.EvictPendingWrites(ctx, s.pool, retention)
		}, "retention_hours", hours)
}

// guardTick is one turn of the guard arm on the scheduler's loop (Run): a
// batch when a write left the guard pending. It returns the wait until the
// next turn — guardInterval, or guardYieldWait while interactive demand (issue
// #673) or a swap or naming (issue #706) turns a pending batch away: with one
// look per minute, an instance whose queries came back to back met one at
// every tick, and new blocks went unchecked for as long as the queries lasted.
// The look stays a read of the
// demand, never a wait, so the loop's other arms (digest, inbox, janitors)
// keep their ticks; a batch that ran, or deferred its blocks for a lock
// (#555), comes back a whole guardInterval later as before.
func (s *Scheduler) guardTick(ctx context.Context) time.Duration {
	s.mu.Lock()
	pending := s.guardPending
	s.mu.Unlock()
	if pending && !s.runGuard(ctx) {
		return guardYieldWait
	}
	return guardInterval
}

// runGuard executes a guard batch unless interactive demand stands or a swap,
// a naming of the serving model or an index build on context_blocks holds the
// batches back (guard.ErrHeldBack); it reports false when it was turned away
// (guardTick looks again soon). A stretch of turns away by demand is logged
// once, at info, when the batch runs; one of turns held back at its start and
// at its end.
func (s *Scheduler) runGuard(ctx context.Context) (ran bool) {
	defer guardPanic("guard")

	// Demand interruption: the batch is database work of the whole store's
	// new blocks, and queries come first.
	if s.interactiveDemand() > 0 {
		s.mu.Lock()
		if s.guardDemandTurns == 0 {
			s.guardDemandSince = time.Now()
		}
		s.guardDemandTurns++
		s.mu.Unlock()
		return false
	}
	ran = true // a panic below ends the turn like a run: no quick look again
	s.mu.Lock()
	turns, since := s.guardDemandTurns, s.guardDemandSince
	s.guardDemandTurns = 0
	s.mu.Unlock()
	if turns > 0 {
		slog.Info("scheduler: guard batch runs after interactive demand turned it away", "turns", turns, "since", since)
	}

	// Stamp the actual-run marker PAST the demand defer (MW12/§4.5): a deferred
	// tick does NOT advance it, so the status surface shows the real gap.
	before := s.lastGuardNs.Swap(time.Now().UnixNano())
	heldSince := s.guardHeldSince
	if heldSince.IsZero() {
		slog.Info("scheduler: running guard batch")
	}

	// WF T7: the batch consumes the BASE registry snapshot (the guard is ONE
	// global run today — the per-tenant loop with SnapshotForTenant is T12,
	// design/01 §7-T12). nil registry = wiring gap: skip loudly rather than
	// run with a stale policy.
	if s.blocktypes == nil {
		slog.Error("scheduler: guard batch skipped — block-type registry not wired")
		return ran
	}
	search := s.cfg.Snapshot().GuardSearch() //nolint:forbidigo // MT 06 background: the guard batch is ONE process-wide run over every tenant's blocks; how it searches is global-only (#381).
	processed, deferred, err := guard.RunGuardBatchDeferring(ctx, s.pool, s.blocktypes.Snapshot(), guardBatchLimit, search)
	if errors.Is(err, guard.ErrHeldBack) {
		// Issue #706: the guard stays pending and looks again as after
		// interactive demand, and like that turn it leaves the marker where
		// it was.
		s.lastGuardNs.Store(before)
		if heldSince.IsZero() {
			s.guardHeldSince = time.Now()
			slog.Info("scheduler: guard batch held back, tried again soon", "reason", err, "every", guardYieldWait)
		}
		return false
	}
	if !heldSince.IsZero() {
		s.guardHeldSince = time.Time{}
		slog.Info("scheduler: guard batch runs again after it was held back", "since", heldSince)
	}
	if err != nil {
		if ctx.Err() != nil {
			return ran
		}
		slog.Error("scheduler: guard batch error", "error", err)
		return ran
	}

	// A run that deferred a verdict (its block's neighbour held by a purge, a
	// prune, a supersedes write) leaves the guard pending (issue #555): the
	// next tick of the guard ticker — guardInterval, the pause — runs it again
	// and decides the block once the holder is gone, without waiting for the
	// next block write. Beside a holder that keeps its rows the run comes back
	// once per tick, not in a loop.
	s.mu.Lock()
	if processed == 0 && deferred == 0 {
		s.guardPending = false
	}
	s.mu.Unlock()

	slog.Info("scheduler: guard batch complete", "processed", processed, "deferred", deferred)
	return ran
}

// guardVerdictInterval is the pause between two verdict passes.
const guardVerdictInterval = 60 * time.Second

// verdictEvery is the scheduler's verdict interval: guardVerdictInterval, or
// the gate suite's verdictInterval (issue #673) — a field, not a package
// var: the verdict loop of a scheduler loop an earlier test started is not
// joined, and it reads the interval.
func (s *Scheduler) verdictEvery() time.Duration {
	if s.verdictInterval > 0 {
		return s.verdictInterval
	}
	return guardVerdictInterval
}

// runGuardVerdictLoop runs a verdict pass every verdictEvery until shutdown.
func (s *Scheduler) runGuardVerdictLoop(ctx context.Context) {
	t := time.NewTicker(s.verdictEvery())
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		s.runGuardVerdicts(ctx)
	}
}

// runGuardVerdicts is one verdict pass (dream.RunGuardVerdicts) per
// background tenant: that tenant's window of scopes, its router — the dream
// role's chain filtered to the backends the tenant may reach, its scope
// sensitivity floor — and the BASE block-type registry the guard batch
// flagged by. It does nothing while guard.verdict is off. A pass that judges
// nothing costs one pick query per tenant.
//
// Interactive demand (issue #673): the pass used to look once per tick and
// return for the whole tick when a request was in the house, so an instance
// that answered queries all the time judged nothing. Now verdictGap decides,
// before the pass and before each block: under an enforcing dispatcher the
// pass goes on and its calls wait at their target if that has slots; otherwise
// it waits for a gap within its interval, and a pass whose interval passes
// without one is skipped — counted (guard.NoteVerdictPassSkipped, guard-stats)
// and logged once per stretch, at info, when the next pass starts. A pass that
// started waits for a gap before each block without a bound and finishes its
// pick.
func (s *Scheduler) runGuardVerdicts(ctx context.Context) {
	defer guardPanic("guard verdict")
	base := s.cfg.Snapshot() //nolint:forbidigo // MT 06 background: guard.verdict* and guard.ef_search are global-only; the per-tenant parts come from SnapshotForTenant below.
	if base.Guard.Verdict != guard.VerdictLLM || s.blocktypes == nil {
		guard.NoteVerdictPassOff()
		return
	}
	if !s.verdictGap(ctx, s.verdictEvery()) {
		if ctx.Err() == nil {
			guard.NoteVerdictPassSkipped(time.Now())
		}
		return
	}
	if skipped, since := guard.NoteVerdictPass(time.Now()); skipped > 0 {
		slog.Info("scheduler: guard verdict pass runs after skipped passes, interactive demand",
			"skipped", skipped, "since", since)
	}
	s.announceVerdictPass(ctx)
	set := s.blocktypes.Snapshot()
	opts := dream.GuardVerdictOptions{Batch: base.Guard.VerdictBatch, Candidates: base.Guard.VerdictCandidates, EfSearch: base.Guard.EfSearch,
		ExactMaxCandidates: base.Guard.ExactMaxCandidates}
	// Before each block: the key switched off ends the pass (a pass can wait
	// long at its target), and in the fallback the pass waits for a gap — for
	// as long as it takes, as a call waits at its target under an enforcing
	// dispatcher. A pass that has picked finishes its pick: the pick answers
	// the deferred blocks it holds a quarter for (the guard package's share,
	// #675) after the fresh ones, so a pass cut by its wait would leave
	// exactly them out, and under interactive load that kept cutting passes a
	// due deferred block was never judged again.
	opts.Gap = func(ctx context.Context) bool {
		on := func() bool {
			return s.cfg.Snapshot().Guard.Verdict == guard.VerdictLLM //nolint:forbidigo // MT 06 background: guard.verdict is global-only.
		}
		for on() {
			if s.verdictGap(ctx, s.verdictEvery()) {
				return on() // the key read after the wait, not only before it
			}
			if ctx.Err() != nil {
				return false
			}
		}
		return false
	}
	for _, bt := range s.backgroundTenantsFn(ctx) {
		if ctx.Err() != nil {
			return
		}
		cfg := s.cfg.SnapshotForTenant(ctx, bt.scope)
		scopes := store.IntersectWindow(cfg.Scheduler.ReadScopes, bt.owned)
		// The floor of every row the tenant keeps (issue #750); a tenant
		// whose floor cannot be read is not judged in this pass.
		router, err := s.tenantRouter(ctx, cfg, bt)
		if err != nil {
			if ctx.Err() == nil {
				slog.Error("scheduler: guard verdict pass skipped a tenant", "tenant_scope", bt.scope, "error", err)
			}
			continue
		}
		st, err := dream.RunGuardVerdicts(bt.runCtx(ctx), s.pool, router, set, scopes, opts)
		if err != nil {
			if ctx.Err() == nil {
				slog.Error("scheduler: guard verdict pass failed", "tenant_scope", bt.scope, "error", err)
			}
			continue
		}
		if st.Picked > 0 {
			slog.Info("scheduler: guard verdict pass", "tenant_scope", bt.scope, "picked", st.Picked,
				"archived", st.Archived, "kept", st.Kept, "deferred", st.Deferred, "stale", st.Stale, "preempted", st.Preempted)
		}
	}
}

// verdictGap reports whether the verdict pass may go on now (issue #673).
//
// Under an enforcing dispatcher at once: each call of the pass waits at its
// target in a background lease, which the dispatcher admits the moment no
// interactive request is in the house (the herald term, woken when demand
// drops to zero — no gap is missed between two looks) and, on a target with
// preempt_background, preempts for interactive work that has to wait for the
// target; without it such work waits for the one call. A look of its own would
// protect nothing the lease does not, and its sampling missed the gaps: the
// pick is a read without a claim (unlike dream's PickBlock), so a pass whose
// call waits at the target changes nothing meanwhile.
//
// That holds for a target with slots in the policy only (issue #691).
// Enforcing answers for the instance, and its coverage term exempts origins
// that need no slots (dispatch.deriveCoverage): an external row, and a ctx row
// whose limits do not count for its origin (coverageRows). A verdict call the
// dream chain routes to such a target without slots passes through Acquire at
// once, beside interactive requests too, as dream's own calls to it do. And
// the answer is the one of this look, one per block: when it changes while the
// block is judged (the switch, a policy reload), the block's remaining calls
// meet the new state, and the next block is looked at again.
//
// Otherwise — the dispatcher switched off, its policy empty or not covering
// every background target the term counts, so Acquire passes through and
// nothing holds the call back — the pass waits here until no interactive
// request is in the house, looking every guardYieldWait (the fallback loop of
// audit and dream), for at most wait. false: wait passed without a gap, or ctx ended. Before
// the pass a false skips it; before each block (opts.Gap) the pass waits on,
// so a pass that found a gap does not run on through the requests that come
// after it, and still finishes its pick.
func (s *Scheduler) verdictGap(ctx context.Context, wait time.Duration) bool {
	deadline := time.Now().Add(wait)
	for !s.enforcing() && s.interactiveDemand() > 0 {
		left := time.Until(deadline)
		if left <= 0 {
			return false
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(min(guardYieldWait, left)):
		}
	}
	return ctx.Err() == nil
}

// runDreamLoop runs dream cycles continuously in its own goroutine.
// When blocks are available, processes them back-to-back. When idle, waits dreamIdleWait.
// Yields to active queries and respects graceful shutdown.
func (s *Scheduler) runDreamLoop(ctx context.Context) {
	var tenantCursor uint64 // round-robin position over the tenant list (06-C6)
	for {
		// Shutdown check.
		if ctx.Err() != nil {
			return
		}

		// Dream mode control.
		mode := s.dreamMode.Load()
		if mode == DreamModeOff {
			select {
			case <-ctx.Done():
				return
			case <-time.After(5 * time.Second): // Poll for mode change.
			}
			continue
		}

		// Demand handling (design/05 §4.2/§4.3, A5-W3/MW17 — Kunde 2 of the yield
		// removal, the complex GPU customer: chat on GPU + embeds on the CPU host,
		// backfill priority). Two regimes selected by enforcing():
		//
		// (1) P-Fallback — under !enforcing() (kill switch, empty or partial policy)
		//     the byte-identical legacy 2 s wait-loop is the fail-open fallback:
		//     block here until demand clears, same dreamYieldWait, same shutdown
		//     abort. This is the MW16 fallback block (audit.go), applied to dream.
		for !s.enforcing() && s.interactiveDemand() > 0 {
			slog.Debug("scheduler: dream yielding to interactive demand", "count", s.interactiveDemand())
			select {
			case <-ctx.Done():
				return
			case <-time.After(dreamYieldWait):
			}
		}

		// (2) P-GPU / B-R7a — under Enforcing() the cycle's wire calls wait AT THEIR
		//     TARGETS in their background leases (the Herald blocks background
		//     admission while interactive demand stands), so there is no vor-start
		//     poll for demand that arises WHILE a cycle runs — the leases carry it.
		//     But the cycle LAUNCH mutates state before any wire call: PickBlock is
		//     an UPDATE with a transient claim (SET dream_cooldown_until,
		//     dream/dream.go:429-443) and the cycle error path stamps dream_checked_at
		//     (SetDreamCooldownMinutes, dream.go:647-656). Under sustained demand an
		//     unguarded launch would rotate those stamps with no work done (claim →
		//     wire waits to CycleTimeout → error path stamps → 10 s pause → next
		//     block), systematically corrupting the pick order (dream_checked_at ASC
		//     NULLS FIRST) and firing a steady error-log cadence. So a NON-BLOCKING
		//     vor-pick demand check skips THIS iteration's launch and returns to the
		//     loop head — loop cadence, NOT a cycle-blocking wait (only the mutating
		//     launch is avoided, not non-wire work of an already-running cycle) and
		//     NOT a Herald softening.
		if s.enforcing() && s.interactiveDemand() > 0 {
			slog.Debug("scheduler: dream cycle launch skipped, interactive demand", "count", s.interactiveDemand())
			select {
			case <-ctx.Done():
				return
			case <-time.After(dreamYieldWait):
			}
			continue
		}

		// One snapshot per cycle (§2.3): taken at loop-body start, before
		// backfill and PickBlock. A store Replace (or per-tenant invalidation)
		// between cycles is fully visible to the next cycle — the capture
		// regression test pins this against the old boot-copy behavior. The
		// router carries this generation's scope floor; the backend chains
		// resolve per call against the pool's live snapshot (G28).
		//
		// 06-C6 / T38: the snapshot is taken per ITERATED TENANT, round-robin over
		// the authoritative tenant list (Achse 01), so each cycle dreams under one
		// tenant's config generation + a tenant-visible Chain (newRouter tenant) +
		// an entitlement-clamped read window (store.IntersectWindow). The scope comes
		// EXCLUSIVELY from that list, never request input (why SnapshotForTenant
		// takes it explicitly). Single-tenant: the list is [{_global, nil}], so the
		// cursor stays on the base generation, the Chain stays shared-only and the
		// window is the raw read_scopes — byte-identical to the pre-T13 single pass.
		//
		// The router carries the floor of every row the tenant keeps
		// (dreamRouter, issue #750), for the inline backfill and the cycle
		// alike. When it cannot be read the tenant takes the idle wait: no
		// backfill, no pick, no call on a lower floor.
		bt := s.nextDreamTenant(ctx, &tenantCursor)
		cfg := s.cfg.SnapshotForTenant(ctx, bt.scope)
		router, ok := s.dreamRouter(ctx, cfg, bt)
		if !ok {
			continue
		}
		readWindow := store.IntersectWindow(cfg.Scheduler.ReadScopes, bt.owned)

		// Top priority: backfill blocks with missing embeddings.
		if backfilled, err := s.backfillOneEmbedding(ctx, router, cfg, bt.owned); err != nil {
			slog.Error("scheduler: embed backfill error", "error", err)
		} else if backfilled {
			continue // Loop immediately to backfill more before dream runs.
		}

		// Empty clamp, fail-closed: a bound tenant (owned != nil) whose
		// read_scopes share no scope with what it owns gets NO dream work this
		// cycle — no pick, no claim, no LLM call. Without this gate the empty
		// window reached PickBlock, whose scope conjunct is optional, and the
		// cycle dreamed a block of ANY tenant under this tenant's router and
		// policy. The tenant takes the idle wait like a tenant with nothing
		// pickable, so the round-robin keeps its cadence. (The backfill above
		// stays: it is bounded by owned, not by the read window.)
		//
		// The same idle wait, before the cycle and without its per-cycle lines,
		// when no backend serves the dream role for this tenant (a new
		// installation before `ctx backends seed`, a disable profile, disabled
		// rows) — the notice logs the change of state (issue #495).
		if s.dreamGated(ctx, bt, cfg.Scheduler.ReadScopes, readWindow, router) {
			waitDreamIdle(ctx, cfg) // a cancel ends the wait; the loop head returns
			continue
		}

		linksCreated, err := s.runDreamCycle(cfg, router, readWindow)
		if err != nil {
			slog.Error("scheduler: dream cycle error", "error", err)
			// Brief pause on error to avoid tight error loops.
			select {
			case <-ctx.Done():
				return
			case <-time.After(10 * time.Second):
			}
			continue
		}

		if linksCreated == 0 {
			// No block available or no links created — idle wait.
			idle := cfg.Dream.IdleWait
			if idle <= 0 {
				idle = dreamIdleWaitDefault
			}
			slog.Info("scheduler: dream idle, waiting", "duration", idle)
			select {
			case <-ctx.Done():
				return
			case <-time.After(idle):
			}
			continue
		}

		// Links created.
		slog.Info("scheduler: dream cycle complete", "links_created", linksCreated)
	}
}

// boundEmpty reports a bound but empty scope set: non-nil and zero-length.
// For a tenant's owned set or its clamped read window that means "this tenant
// may read nothing", the opposite of nil (the unbounded legacy pass). Every
// background consumer whose scope conjunct is optional (added only for a
// non-empty list) must treat it as "do nothing", never as "no filter".
func boundEmpty(scopes []string) bool {
	return scopes != nil && len(scopes) == 0
}

// dreamWindowClosed decides the dream loop's empty-clamp gate for the iterated
// tenant: true when the tenant is bound (owned != nil) and its clamped read
// window (read_scopes ∩ owned) is empty. The notice is logged at most once per
// tenant and (read_scopes, owned) value — every worker and every cycle share
// emptyWindowNoted — and re-armed when the window becomes non-empty again, so
// a later regression is logged anew. An unbound tenant (owned == nil, the
// legacy pass) is never gated: its window is the raw read_scopes, which config
// loading keeps non-empty.
func (s *Scheduler) dreamWindowClosed(bt backgroundTenant, readScopes, window []string) bool {
	closed := bt.owned != nil && len(window) == 0
	s.emptyWindowMu.Lock()
	defer s.emptyWindowMu.Unlock()
	if !closed {
		delete(s.emptyWindowNoted, bt.scope)
		return false
	}
	value := strings.Join(readScopes, ",") + "|" + strings.Join(bt.owned, ",")
	if prev, seen := s.emptyWindowNoted[bt.scope]; seen && prev == value {
		return true
	}
	if s.emptyWindowNoted == nil {
		s.emptyWindowNoted = make(map[string]string)
	}
	s.emptyWindowNoted[bt.scope] = value
	slog.Warn("scheduler: dream skipped for tenant — read window is empty (scheduler.read_scopes ∩ owned scopes); add the tenant's scopes to scheduler.read_scopes or set a tenant override",
		"tenant_scope", bt.scope, "read_scopes", readScopes, "owned", bt.owned)
	return true
}

// dreamGated reports whether the dream loop skips the iterated tenant's cycle
// before it starts: its clamped read window is empty (dreamWindowClosed), no
// backend serves the dream role for it (dream.BackendNotice, issue #495), or
// the stop came since the loop's head — a cycle runs on a context of its own,
// and Wait would wait for it. The window gate is asked first — a tenant that
// may read nothing is not reported as missing a backend.
func (s *Scheduler) dreamGated(ctx context.Context, bt backgroundTenant, readScopes, window []string, router *dream.Router) bool {
	return s.dreamWindowClosed(bt, readScopes, window) || s.dreamBackend.Skip(router) || ctx.Err() != nil
}

// waitDreamIdle sleeps the iteration's dream idle wait (dream.idle_wait, else
// the package default) or until ctx is cancelled — the pause a tenant gated by
// dreamWindowClosed takes, the same one a tenant with nothing pickable takes.
func waitDreamIdle(ctx context.Context, cfg *config.Config) {
	idle := cfg.Dream.IdleWait
	if idle <= 0 {
		idle = dreamIdleWaitDefault
	}
	select {
	case <-ctx.Done():
	case <-time.After(idle):
	}
}

// runDreamCycle executes one dream cycle with graceful shutdown support.
// cfg is the cycle's snapshot from runDreamLoop (back-off policy); router is the
// same iteration's chain source — the dream pipeline resolves its backends per
// call through it (G28), num_ctx included (one num_ctx per pool row, so chat-
// model call sites resolving onto the same row share the single runner — the V1
// invariant, now structural). readScopes is the iteration's ENTITLEMENT-CLAMPED
// read window (store.IntersectWindow, T38 §4.4-(a)) — NOT the raw cfg.Scheduler.
// ReadScopes, which is tenant-overridable and unintersected would be a
// cross-tenant background-read leak (config.go:280).
func (s *Scheduler) runDreamCycle(cfg *config.Config, router *dream.Router, readScopes []string) (int, error) {
	s.dreamWg.Add(1)
	defer s.dreamWg.Done()

	defer guardPanic("dream")

	// Dream gets its own context with the cycle timeout, independent of parent ctx.
	// Register the cancel fn so SetDreamMode(Off) can abort in-flight work.
	// The router is the iteration's own (newRouter, never nil) and already
	// carries cfg.Dream.CycleTimeout — reading it here keeps the outer
	// context and RunDreamCycle's inner one on ONE source of truth instead
	// of two reads of the same config that a later tenant-scoped or
	// handler-built router could let diverge.
	dreamCtx, cancel := context.WithTimeout(context.Background(), dream.CycleTimeoutFor(router))
	s.dreamCycleMu.Lock()
	s.dreamCycleCancel = cancel
	s.dreamCycleMu.Unlock()
	defer func() {
		s.dreamCycleMu.Lock()
		s.dreamCycleCancel = nil
		s.dreamCycleMu.Unlock()
		cancel()
	}()

	// Output cap for the cycle's chat calls. cfg is the ITERATION's snapshot
	// (runDreamLoop, SnapshotForTenant per cycle), so dream.num_predict is
	// read fresh every cycle — that is what makes the key hot. 0 = the
	// package default (DreamOptionsFor). These options are consumed by BOTH
	// the link evaluation and the recurrence confirm, which is the key's
	// documented scope; the serving row's model_map num_predict / max_tokens
	// still wins over it at dispatch.
	dreamOpts := dream.DreamOptionsFor(cfg.Dream.NumPredict)

	// Build throttle function based on current dream mode.
	throttle := dream.NoThrottle
	if s.dreamMode.Load() == DreamModeThrottled {
		interval := s.getDreamThrottleInterval()
		throttle = func(ctx context.Context) error {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(interval):
				return nil
			}
		}
	}

	return s.runCycle(
		dreamCtx, s.pool,
		router,
		dreamOpts,
		cfg.DreamBackoff(),
		readScopes, // entitlement-clamped window (T38), NOT raw cfg.Scheduler.ReadScopes
		throttle,
	)
}

// digestTick is the digest ticker's step: run the digest when it is pending
// and the debounce after the last write has passed. A held tenant whose
// configuration generation moved makes it pending (digestHold.release): a
// setting of it changed since its run failed, and it gets one more run.
func (s *Scheduler) digestTick(ctx context.Context) {
	s.settleDigestMaps(ctx)
	released := s.digestHold.release(ctx, s.cfg, time.Now())

	s.mu.Lock()
	if released {
		// Pending for real, not only for this tick: a failure of the other
		// kind in that run keeps it pending and is retried.
		s.digestPending = true
	}
	pending := s.digestPending
	lastWrite := s.lastWriteAt
	s.mu.Unlock()

	if pending && !lastWrite.IsZero() && time.Since(lastWrite) >= digestDebounce {
		s.runDigest(ctx)
	}
}

// runDigest executes the digest, yielding if queries are active.
func (s *Scheduler) runDigest(ctx context.Context) {
	defer guardPanic("digest")

	// Demand interruption: wait if interactive demand is present.
	if demand := s.interactiveDemand(); demand > 0 {
		slog.Debug("scheduler: digest deferred, interactive demand", "count", demand)
		return
	}

	// One snapshot per tenant per run (§2.3 / 06-C6 / T38): digest reads its
	// corpus over the ENTITLEMENT-CLAMPED window (read_scopes ∩ owned) and writes
	// the topic-map index under the entitlement-clamped home scope — never a raw
	// tenant-overridable scope (config.go:280), or a non-default tenant's titles
	// would land under a foreign scope. Single-tenant: a 1-element loop over
	// _global, window = raw read_scopes, home = "private" == the pre-T13 pass.
	//
	// A tenant whose last run is done with and read what is written is not run
	// again (digestHold): the digest is pending for another one then, whose run
	// failed or whose setting changed. One whose run failed on a value the
	// database cannot store counts as done with until a block is written or
	// its configuration changes (issue #518).
	s.mu.Lock()
	gen := s.writeGen
	s.mu.Unlock()
	run := s.runDigestFn
	if run == nil {
		run = digest.RunDigest
	}
	ok := true
	tenants := s.backgroundTenantsFn(ctx)
	gap := listGap(tenants)
	// Stamp the actual-run marker PAST the demand defer (MW12/§4.5). A tick
	// that has nobody to run while the register cannot be read is no run.
	if !gap || slices.ContainsFunc(tenants, func(bt backgroundTenant) bool { return !s.digestHold.settledAt(bt, gen) }) {
		s.lastDigestNs.Store(time.Now().UnixNano())
	}
	// The run's own map writes notify as well; the notes tell them from the
	// writes of others (NotifyBlockWrite, issue #525). The deferred close
	// settles them when a tenant's run panics.
	notes := s.beginDigestRun(len(tenants))
	defer s.endDigestRun(notes, nil)
	maps := map[string][]string{}
	for _, bt := range tenants {
		if s.digestHold.settledAt(bt, gen) {
			slog.Debug("scheduler: digest settled — no block was written since the tenant's last run, and no setting "+
				"changed if that failed", "tenant", bt.scope)
			continue
		}
		cfg := s.cfg.SnapshotForTenant(ctx, bt.scope)
		homeScope := effectiveHomeScope(cfg.Scheduler.HomeScope, bt.owned)
		window := store.IntersectWindow(cfg.Scheduler.ReadScopes, bt.owned)
		slog.Info("scheduler: running digest", "scope", homeScope)
		res, err := run(bt.runCtx(ctx), s.pool, s.blocktypes, cfg.Digest.Mode, cfg.Dream.Language, bt.scope, homeScope, window)
		if errors.Is(err, store.ErrRunTenantGone) {
			slog.Info("scheduler: digest skipped — its tenant is not active", "scope", homeScope)
			continue
		}
		if res.MapID != "" {
			maps[res.MapID] = window
		}
		if !s.digestHold.settle(bt, homeScope, gen, cfg, err) {
			ok = false // one tenant's failure must not skip the others
		}
	}
	s.digestHold.retain(tenants)
	s.endDigestRun(notes, maps)

	// A tenant the list misses did not run, and the tenant-less fallback read
	// the raw read_scopes: the digest stays pending for them, and those that
	// ran as themselves are settled (issue #525). Before, a write whose digest
	// met a failed read of the register reached the maps of the missing tenants
	// with the next write, and the fallback's map stood as long.
	s.digestHold.missed(gap)
	ok = ok && !gap

	// A write since gen — a block written while the run was under way, after
	// its scan read the corpus — keeps the digest pending: the map this run
	// wrote may not hold it. The run's own map writes do not move writeGen.
	// A failure the next tick retries leaves it pending as well.
	s.mu.Lock()
	if ok && s.writeGen == gen {
		s.digestPending = false
	}
	s.mu.Unlock()
	if !ok {
		return // leave digestPending set → retry next debounce (pre-T13 semantics)
	}

	slog.Info("scheduler: digest complete")
}

// errPickReleased ends a pick transaction WITHOUT a commit: the picked block
// goes back to the queue untouched and the arm answers "nothing done" — an
// empty pick, a block another worker took, a chain that no longer resolves, a
// follow-up embed target that is busy under the held tx (Q-I3). Before the
// bracket moved into pgxdb.Write these paths simply returned and let the
// deferred rollback fire; a closure needs a value for the same thing. It
// never leaves backfillOneEmbedding or its migration sibling
// migrateOneEmbedding (embed_migrate.go).
var errPickReleased = errors.New("pick released")

// txTail carries the two things a pick path decides INSIDE the transaction
// but can only act on outside it, now that pgxdb.Write owns begin, rollback
// and commit:
//
//   - commitAs is the wording of the commit that path ends on. The memo paths
//     keep their own texts — one per exit, none of them the wording of the
//     final write — and a Stages value is fixed before the closure runs, so
//     the label has to travel back out. It is set on the paths that return
//     nil and only on those, which makes it the discriminator afterwards: an
//     error out of pgxdb.Write with an EMPTY commitAs came from the closure
//     and already carries its own label; with a non-empty one it came from
//     the commit.
//   - postCommit is the log line that must not be written before the memo is
//     durable. It runs after Write returned nil — exactly where the line sat
//     when the commit was still in the function body.
type txTail struct {
	commitAs   string
	postCommit func()
}

// end records how a path leaves the transaction — the commit wording it wants
// and, optionally, the line to log once that commit is durable — and returns
// the nil that makes pgxdb.Write commit.
func (t *txTail) end(commitAs string, postCommit func()) error {
	t.commitAs = commitAs
	t.postCommit = postCommit
	return nil
}

// wrap labels an error that came out of pgxdb.Write with the commit wording
// of the path that ended the transaction; a closure error stays untouched.
func (t *txTail) wrap(err error) error {
	if err == nil || t.commitAs == "" {
		return err
	}
	return fmt.Errorf("%s: %w", t.commitAs, err)
}

// done writes the log line the path deferred until after its commit.
func (t *txTail) done() {
	if t.postCommit != nil {
		t.postCommit()
	}
}

// backfillSensLevels lists the four sensitivity levels in ascending rank
// (backends.Sensitivity.Rank: public 0 … credentials 3), the order the
// trust head-of-line probe walks.
var backfillSensLevels = [...]backends.Sensitivity{
	backends.SensPublic, backends.SensInternal, backends.SensPersonal, backends.SensCredentials,
}

// backfillClasses are the classes of block the router's embed chain can
// serve (review finding M2 of PR #46), as the branches of the backfill pick
// (store.PendingClasses, issue #239). ceiling is the highest rank the chain
// resolves for (Router.EmbedCeiling): chain eligibility is downward-closed
// in rank — the only sensitivity-dependent gate in Pool.Chain is
// Trust.Allows, a rank threshold — and a block is servable iff
// max(sensitivity, floor(scope)) is at most the ceiling, i.e. iff its own
// sensitivity is and its scope's floor is. A scope therefore takes every
// level up to the ceiling or, when its floor alone lifts above it, none.
//
// owned binds the pick to the tenant's scopes: one pair per owned scope and
// level it takes, so no block of another scope is read. Without owned (the
// legacy unbounded pass) the levels up to the ceiling are Shared branches,
// and the scopes whose floor lifts above the ceiling are Dead. The floors are
// read through router.FloorSens (tenantRouter: cfg's floor raised by the
// floor of every row of the tenant, issue #750). The Dead list of the
// unbounded pass names the scopes of cfg's floor and the scopes of the
// router's folded floor (Router.FloorScopes): a scope only a row beside a
// configuration lifts is Dead there too, so its oldest block does not hold
// the head of the pass (issue #750, the check of #755). A ceiling below 0
// (the embed role is out for this tenant: eject profile, disabled rows)
// gives no branch.
func backfillClasses(router *dream.Router, cfg *config.Config, owned []string, ceiling int) store.PendingClasses {
	cl := store.NewPendingClasses()
	lifted := func(scope string) bool {
		return router.FloorSens(backends.SensPublic, scope).Rank() > ceiling
	}
	var levels []string
	for _, l := range backfillSensLevels {
		if l.Rank() <= ceiling {
			levels = append(levels, string(l))
		}
	}
	if len(owned) > 0 {
		scopes := slices.Clone(owned)
		slices.Sort(scopes)
		for _, scope := range slices.Compact(scopes) {
			if lifted(scope) {
				continue
			}
			for _, l := range levels {
				cl.PairScopes = append(cl.PairScopes, scope)
				cl.PairLevels = append(cl.PairLevels, l)
			}
		}
		return cl
	}
	cl.Shared = append(cl.Shared, levels...)
	floored := slices.Concat(slices.Collect(maps.Keys(cfg.Pool.ScopeSensitivityFloor)), router.FloorScopes)
	slices.Sort(floored)
	for _, scope := range slices.Compact(floored) {
		if lifted(scope) {
			cl.Dead = append(cl.Dead, scope)
		}
	}
	return cl
}

// backfillPickSQL is the background arm's pick (store.PendingPickSQL), oldest
// first under the plain failure-memo predicate: the peek before the lease and
// the candidate under the transaction. backfillLockSQL takes the candidate's
// row lock, under the same predicates and on the scope and sensitivity the
// candidate was picked by, so a block that moved, changed class or was
// embedded since is not taken (EvalPlanQual re-reads it under the lock). The
// title and content it returns are those of the locked row version, and the
// lock holds to the vector write: a title or content change waits for the
// commit and then marks the written vector stale (store.StoreEmbedding,
// issue #198 part B).
//
// The lock is FOR NO KEY UPDATE, the lock the vector write itself takes (it
// changes no key column), as the guard batch's pick (issue #359): it keeps
// every other pick, every write of the row and every delete out until the
// commit, and lets a key-share lock through — the call archive's writer
// holds the blocks a row names so (callarchive/record), as does the foreign
// key of an insert that names the block. Under FOR UPDATE the archive rows
// of the pick's own calls waited in the writer for the pick's commit, which
// a refused list gone block by block or a failover put seconds away (#751
// point 1).
var backfillPickSQL = store.PendingPickSQL("id, sensitivity, scope", false, store.EmbedFailureExcludedPredicate)

const backfillLockSQL = `SELECT id, title, content, sensitivity, scope FROM context_blocks
			WHERE id = $1 AND scope = $2 AND sensitivity = $3
			  AND ` + store.EmbedPendingPredicate +
	store.EmbedFailureExcludedPredicate + store.RetrievalExcludedTypePredicate + `
			FOR NO KEY UPDATE SKIP LOCKED`

// lockBackfillPick picks under the backfill tx and locks the block it
// returns: the oldest servable block of the classes cl that no other
// transaction holds. A candidate whose lock is held elsewhere, or that no
// longer matches, is skipped and the pick runs again without it; each round
// costs one pick, and there are as many rounds as candidates other workers
// hold. pgx.ErrNoRows: nothing is left.
//
// held are blocks the pick leaves out from the start: blocks this pick or
// another of this process already holds (backfill_batch.go).
func lockBackfillPick(ctx context.Context, tx pgx.Tx, cl store.PendingClasses, held []string) (id, title, content, sens, scope string, err error) {
	skip := append([]string{}, held...)
	for {
		var candID, candSens, candScope string
		err = tx.QueryRow(ctx, backfillPickSQL, append(cl.Args(), skip)...).Scan(&candID, &candSens, &candScope)
		if errors.Is(err, pgx.ErrNoRows) {
			return "", "", "", "", "", err
		}
		if err != nil {
			return "", "", "", "", "", fmt.Errorf("backfill: pick: %w", err)
		}
		err = tx.QueryRow(ctx, backfillLockSQL, candID, candScope, candSens).Scan(&id, &title, &content, &sens, &scope)
		if errors.Is(err, pgx.ErrNoRows) {
			skip = append(skip, candID)
			continue
		}
		if err != nil {
			return "", "", "", "", "", fmt.Errorf("backfill: lock pick: %w", err)
		}
		return id, title, content, sens, scope, nil
	}
}

// backfillArmPoll is how often the dedicated embed-backfill arm re-reads its
// config while embed_backfill.interval is 0 (arm off), so a hot re-enable
// takes effect without a restart (contract.recheck_interval convention), and
// the longest sleep between two of its turns, so a hot change of the interval
// itself takes effect within one slice. It also bounds how old the arm's
// tenant list may be at a pick (backfillArmPace). A var, not a const, for the
// dreamYieldWait reason: the arm tests shorten it.
var backfillArmPoll = 15 * time.Second

// backfillArmErrorWait is the arm's wait after a pick that ended in an error
// rather than a memo (a database or admission error): not a tenant's state,
// so the whole arm waits, as it always has.
const backfillArmErrorWait = 10 * time.Second

// backfillArmPace is the state of the embed-backfill arm between its turns:
// the per-tenant pacing of issue #228 and the tenant list it works from.
//
// A tenant whose pick came back empty (backfillIdle) or with a wire-class
// memo (backfillFailed) is held back for embed_backfill.interval; every other
// tenant stays due, and the arm sleeps only when no tenant is. Before, the
// arm slept the interval after such a pick whatever the other tenants had
// pending: with N tenants of which one had a backlog, that tenant got one
// block per round and a round cost (N-1) intervals.
//
// Empty picks are held in rounds: a round starts with the first turn that
// begins at least one interval after the current round began, and an empty
// pick holds its tenant until the next round. The idle tenants so fall due
// together, and a tenant whose backlog ran dry is looked at again at most one
// interval later. A wire-class memo holds its tenant for one interval from
// the end of that pick, so that tenant's backend is probed once per interval
// and never sooner. When the failed chain reached a shared backend row
// (backfillFailedShared), the fault is the backend's, or lies in what this
// tenant sent it: a second tenant tells (issue #536). The failure holds its own
// tenant for the interval like any wire memo, and only when the shared
// backend fails another tenant next, none embedded between them, does the
// whole arm wait one interval. So a shared backend that is down is asked twice
// per interval, not once per tenant, and one that answers 500 to the blocks of
// one tenant serves the others meanwhile: held at the first failure, they got
// a fifth of their throughput while that tenant had a block to fail.
//
// The tenant list (backgroundTenants: one query plus one per tenant) is read
// again before a pick when it is older than min(interval, backfillArmPoll),
// not before every pick: while one tenant's backlog drains, a read per block
// would cost 1+N queries per embed. A pick so works on a list at most that
// old (plus the yield to interactive demand before it, as before); a tenant
// that joins, is suspended or gains a scope is seen within that bound.
type backfillArmPace struct {
	// mu guards the pace for the arm's parallel workers (embed-parallel part
	// B): a turn chooses its tenant and records its outcome under it, the
	// pick itself runs outside.
	mu sync.Mutex
	// tenants is the list the turns work from; nil before the first turn.
	tenants  []backgroundTenant
	listedAt time.Time
	// cursor is where the next turn looks for a due tenant, so the due
	// tenants are served round-robin.
	cursor int
	// round is when the current round began; zero before the first turn.
	round time.Time
	// held maps a tenant (backgroundTenant.scope) to its hold; a tenant
	// without an entry is due.
	held map[string]backfillArmHold
	// sharedSince is the end of the pick at which a shared backend row had
	// failed two tenants; no tenant is due for one interval from it.
	sharedSince time.Time
	// sharedFailed is the tenant a shared backend row failed last, while no
	// tenant has embedded a block since; "" for none.
	sharedFailed string
}

// backfillArmHold is one tenant's hold: since is the round of an empty pick,
// or the end of a pick that left a wire-class memo (failed).
type backfillArmHold struct {
	since  time.Time
	failed bool
}

func newBackfillArmPace() *backfillArmPace {
	return &backfillArmPace{held: map[string]backfillArmHold{}}
}

// begin opens a turn at now: a new round when the current one began at least
// one interval ago.
func (p *backfillArmPace) begin(now time.Time, iv time.Duration) {
	if p.round.IsZero() || !now.Before(p.round.Add(iv)) {
		p.round = now
	}
}

// setTenants takes a freshly read tenant list (the tenant-less single pass
// when it is empty) and drops the holds of tenants no longer on it
// (suspended, deleted, or keyed by another first scope), so the hold map
// stays about as large as the list.
func (p *backfillArmPace) setTenants(tenants []backgroundTenant, now time.Time) {
	if len(tenants) == 0 {
		tenants = []backgroundTenant{{scope: store.GlobalScope}}
	}
	p.tenants, p.listedAt = tenants, now
	if len(p.held) <= len(tenants) {
		return
	}
	listed := make(map[string]struct{}, len(tenants))
	for _, bt := range tenants {
		listed[bt.scope] = struct{}{}
	}
	for scope := range p.held {
		if _, ok := listed[scope]; !ok {
			delete(p.held, scope)
		}
	}
}

// due reports whether the tenant may be picked at now under the interval iv:
// no shared-backend hold runs, and the tenant has no hold or one that is an
// interval old.
func (p *backfillArmPace) due(scope string, now time.Time, iv time.Duration) bool {
	if now.Before(p.sharedSince.Add(iv)) {
		return false
	}
	h, ok := p.held[scope]
	return !ok || !now.Before(h.since.Add(iv))
}

// nextDue is the index of the first due tenant of the list from the cursor
// on; false when none is due.
func (p *backfillArmPace) nextDue(now time.Time, iv time.Duration) (int, bool) {
	n := len(p.tenants)
	for k := range n {
		i := (p.cursor + k) % n
		if p.due(p.tenants[i].scope, now, iv) {
			return i, true
		}
	}
	return 0, false
}

// record applies the outcome of one pick of the tenant, at now (the end of
// the pick).
func (p *backfillArmPace) record(scope string, outcome backfillOutcome, now time.Time) {
	switch outcome {
	case backfillEmbedded, backfillParked:
		// The tenant stays due: more may be pending. A parked block is
		// progress too — it is out of the pick and says nothing about the
		// backend (review finding m3: waiting the interval after each
		// oversize memo cost 1000 such blocks ≈ 4 h at the 15 s default).
		delete(p.held, scope)
		if outcome == backfillEmbedded {
			p.sharedFailed = ""
		}
	case backfillFailedShared:
		if p.sharedFailed != "" && p.sharedFailed != scope {
			p.sharedSince = now
		}
		p.sharedFailed = scope
		p.held[scope] = backfillArmHold{since: now, failed: true}
	case backfillFailed:
		p.held[scope] = backfillArmHold{since: now, failed: true}
	default: // backfillIdle
		p.held[scope] = backfillArmHold{since: p.round}
	}
}

// untilDue is how long the arm sleeps when no tenant is due: until the end of
// a shared-backend hold, else until the next round (for an empty pick's hold)
// or the end of the first wire-class hold, at most backfillArmPoll (so a hot
// interval change is seen within one slice), and 0 when a listed tenant has
// no hold.
func (p *backfillArmPace) untilDue(now time.Time, iv time.Duration) time.Duration {
	if left := p.sharedSince.Add(iv).Sub(now); left > 0 {
		return min(left, backfillArmPoll)
	}
	wait := backfillArmPoll
	for _, bt := range p.tenants {
		h, ok := p.held[bt.scope]
		switch {
		case !ok:
			return 0
		case h.failed:
			wait = min(wait, h.since.Add(iv).Sub(now))
		default:
			wait = min(wait, p.round.Add(iv).Sub(now))
		}
	}
	return max(wait, 0)
}

// runEmbedBackfillLoop is the dedicated background arm for pending
// embeddings (tracking issue: force-push.me/damienmoon/ctx/issues/1). It is the same work as the call at the
// top of runDreamLoop — backfillOneEmbedding under the iterated tenant's
// snapshot and router — on its own cadence, paced per tenant
// (backfillArmPace, backfillArmTurn): a pick that embedded a block or parked
// one (oversize memo) leaves its tenant due, an empty pick or a wire-class
// memo holds its tenant for embed_backfill.interval while the other tenants
// are served, and the arm sleeps only when no tenant is due; an error waits
// backfillArmErrorWait. Under !enforcing() it yields to interactive demand
// exactly like the dream loop (P-Fallback); under Enforcing the wire call
// waits at its target in its background lease. Interval <= 0 turns the arm
// off; it then polls the config every backfillArmPoll so a hot enable needs
// no restart. Each turn re-reads the interval, and no sleep is longer than
// backfillArmPoll, so a hot change of the interval (an hour-long interval
// lowered to 15 s used to keep the arm asleep for the rest of the hour)
// applies within one slice.
func (s *Scheduler) runEmbedBackfillLoop(ctx context.Context) {
	slog.Info("scheduler: embed backfill arm started", "poll", backfillArmPoll)
	pace := newBackfillArmPace()
	// Parallel workers (embed-parallel part B): as many as the embed chain's
	// head group keeps busy (backfillArmWorkers); worker 0 always runs, the
	// others take turns only while the arm's parallelism reaches them, and
	// look again every backfillWorkerIdle otherwise.
	// The workers the arm runs now — and the note when the pool holds it
	// below what its rows would keep busy (armCapNote), at the arm's start.
	s.backfillArmWorkers(ctx)
	var wg sync.WaitGroup
	for w := range s.armWorkerCap() {
		wg.Go(func() { s.backfillArmWorker(ctx, pace, w) })
	}
	wg.Wait()
}

// backfillArmWorker is one worker of the arm: turns on the shared pace while
// the arm's parallelism reaches its number.
func (s *Scheduler) backfillArmWorker(ctx context.Context, pace *backfillArmPace, w int) {
	for ctx.Err() == nil {
		// The key is global-only, so the base snapshot carries the value
		// every tenant's snapshot carries.
		iv := s.cfg.SnapshotForTenant(ctx, store.GlobalScope).EmbedBackfill.Interval
		sleep := backfillArmPoll
		switch {
		case iv <= 0:
		case w > 0 && w >= s.backfillArmWorkers(ctx):
			sleep = min(backfillWorkerIdle, backfillArmPoll)
		default:
			sleep = s.backfillArmTurn(ctx, pace, iv)
		}
		if sleep > 0 && !sleepUnlessDone(ctx, sleep) {
			return
		}
	}
}

// backfillArmTurn is one turn of the arm: the first due tenant from the
// cursor on gets one pick, its outcome is recorded (backfillArmPace), and the
// cursor moves past it. The tenant list is read again first when it is older
// than min(iv, backfillArmPoll) and a tenant is due, and on the first turn.
// Returns how long the arm sleeps before the next turn: 0 after a pick, the
// time until a tenant is due when none is, backfillArmErrorWait after an
// error. The arm's workers share the pace: the choice and the record are
// made under its lock, the pick outside it.
func (s *Scheduler) backfillArmTurn(ctx context.Context, pace *backfillArmPace, iv time.Duration) time.Duration {
	now := time.Now()
	pace.mu.Lock()
	pace.begin(now, iv)
	i, ok := pace.nextDue(now, iv)
	if pace.tenants == nil || (ok && now.Sub(pace.listedAt) >= min(iv, backfillArmPoll)) {
		pace.setTenants(s.backgroundTenantsFn(ctx), now)
		i, ok = pace.nextDue(now, iv)
	}
	if !ok {
		wait := pace.untilDue(now, iv)
		pace.mu.Unlock()
		return wait
	}
	bt := pace.tenants[i]
	pace.cursor = i + 1
	pace.mu.Unlock()
	for !s.enforcing() && s.interactiveDemand() > 0 {
		if !sleepUnlessDone(ctx, dreamYieldWait) {
			return 0
		}
	}
	outcome, err := s.backfillArmOnce(ctx, s.cfg.SnapshotForTenant(ctx, bt.scope), bt)
	if err != nil {
		slog.Error("scheduler: embed backfill arm error", "error", err)
		if errors.Is(err, errTenantFloor) {
			// The tenant's floor could not be read: it sent nothing, and it
			// is held for one interval, as a tenant whose backend failed,
			// while the arm serves the other tenants (issue #750).
			pace.mu.Lock()
			pace.record(bt.scope, backfillFailed, time.Now())
			pace.mu.Unlock()
			return 0
		}
		return backfillArmErrorWait
	}
	pace.mu.Lock()
	pace.record(bt.scope, outcome, time.Now())
	pace.mu.Unlock()
	return 0
}

// sleepUnlessDone waits d and reports false when ctx ended first.
func sleepUnlessDone(ctx context.Context, d time.Duration) bool {
	select {
	case <-ctx.Done():
		return false
	case <-time.After(d):
		return true
	}
}

// backfillArmOnce is one pick of the dedicated arm with its own panic guard,
// so a panic in one cycle is logged and the arm goes on (the dream loop's
// runDreamCycle has the same shape). The pick stays inside bt.owned, the
// iterated tenant's scope window — the router resolves its chain with that
// tenant's backend visibility, so a block outside the window must not be
// picked on this turn (cross-tenant egress, same conjunct as the dream loop).
func (s *Scheduler) backfillArmOnce(ctx context.Context, cfg *config.Config, bt backgroundTenant) (backfillOutcome, error) {
	defer guardPanic("embed backfill arm")
	if boundEmpty(bt.owned) {
		return backfillIdle, nil // see backfillOneEmbedding
	}
	// The floor of every row the tenant keeps (issue #750); one that cannot
	// be read sends nothing for the tenant on this turn.
	router, err := s.tenantRouter(ctx, cfg, bt)
	if err != nil {
		return backfillIdle, err
	}
	return s.backfillStep(ctx, router, cfg, bt.owned)
}

// backfillOutcome is what one backfill pick did — the pacing signal of the
// dedicated arm (review finding m3). The zero value is backfillIdle, which
// is also what a recovered panic in backfillArmOnce returns.
type backfillOutcome int

const (
	// backfillIdle: nothing picked, the pick released (another worker took
	// the block, Q-I3 defer, chain mismatch) or no eligible chain — wait
	// before the next pick.
	backfillIdle backfillOutcome = iota
	// backfillEmbedded: one block embedded and committed.
	backfillEmbedded
	// backfillParked: a block-specific memo committed (oversize, by the
	// pre-wire estimate or an HTTP 400 exceed_context_size). Nothing was
	// embedded, but the block is out of the pick and the memo says nothing
	// about the backend — the next pick can go at once.
	backfillParked
	// backfillFailed: a wire-class memo committed — the backend itself is
	// suspect (down, timeout, 5xx) — and the failed chain reached no shared
	// backend row: the arm holds this tenant for an interval, so its failing
	// backend is probed once per interval instead of the whole backlog being
	// walked into memos against it (the rule Pfad A follows with its break
	// after a wire failure).
	backfillFailed
	// backfillFailedShared: as backfillFailed, but the failed chain reached a
	// shared backend row (wireFailedOnShared), which every tenant may route
	// to: once it fails a second tenant the whole arm waits an interval, so a
	// backend that is down is not probed once per tenant (backfillArmPace).
	backfillFailedShared
)

// wireFailedOnShared reports whether a failed embed chain reached a shared
// backend row on the wire — a row every tenant may route to, as opposed to a
// tenant-private one (backends.Backend.EgressGuarded). A "no_model" attempt
// (embedcache.EmbedChain) never reached the wire.
func wireFailedOnShared(chain []backends.Backend, attempts []embedcache.WireAttempt) bool {
	for _, a := range attempts {
		if a.Class == "no_model" {
			continue
		}
		for i := range chain {
			if chain[i].Name == a.Backend && !chain[i].EgressGuarded() {
				return true
			}
		}
	}
	return false
}

// deferredEmbed names why a failed embed walk under the held pick tx is
// deferred to a later cycle instead of memoized as a failure of the block,
// "" when it is not: the mechanical Q-I3 defer (design/03 §4.4) — a
// follow-up target under the held tx is busy, never wait here —, or every
// ctx peer the walk may ask answered busy (F-W10, design/04 §4.4): a
// capacity answer, no failure of the block, no memo, no back-off. The
// backfill and the re-embed migration share it.
func deferredEmbed(err error) string {
	switch {
	case errors.Is(err, dispatch.ErrWouldBlock):
		return "follow-up embed target busy under held tx (Q-I3)"
	case errors.Is(err, dispatch.ErrPeerBusy):
		return "every embed peer the walk may ask is busy"
	}
	return ""
}

// backfillOneEmbedding is backfillStep for callers that only need to know
// whether a block was embedded — the dream loop, which keeps its pre-m3
// pacing (a memo falls through to the dream cycle), and the pick tests.
func (s *Scheduler) backfillOneEmbedding(ctx context.Context, router *dream.Router, cfg *config.Config, owned []string) (bool, error) {
	// A bound tenant owning nothing has nothing to embed. backfillStep adds
	// its scope conjunct only for a non-empty owned set, so without this exit
	// the pick would range over every tenant's blocks on this tenant's chain.
	// backgroundTenantFor never yields such an owned set today; both callers
	// of backfillStep (this one and backfillArmOnce) keep it that way.
	if boundEmpty(owned) {
		return false, nil
	}
	outcome, err := s.backfillStep(ctx, router, cfg, owned)
	return outcome == backfillEmbedded, err
}

// backfillStep finds one block with missing embedding, generates it, and stores it.
// Returns what the pick did (backfillOutcome); backfillIdle if none needed.
// The embed chains over the pool (G28): role dream-embed when configured,
// embed otherwise — backfill has no latency SLA and should not compete with
// Dream's chat model for shared GPU VRAM. The chain resolves with THE block's
// floor-adjusted sensitivity (design 03 gate table, embed-backfill row); a
// trust/gaming-empty chain leaves the block unembedded (FTS-only visibility)
// — never escalate across the trust border. One slim llmlog row per wire
// call, block id attached.
//
// Tx-wrap (Welle-49, parallelism-bug): SELECT FOR UPDATE SKIP LOCKED on a
// pool-bound QueryRow releases the row lock as soon as the statement returns
// — useless for the multi-second embed call that follows. With DreamParallelism>1
// every worker picked the SAME oldest pending block, redundantly re-embedded
// it, and only the last UPDATE won. Wrapping the whole pick→embed→store in a
// single tx holds the row lock for the duration so other workers SKIP LOCKED
// onto distinct blocks. Since issue #239 the pick under the tx is two
// statements: the candidate (the pick, no lock), then its row lock
// (backfillLockSQL, SKIP LOCKED). A candidate another worker holds, or one
// that changed since, is skipped and the pick runs again without it, so the
// tx takes the oldest servable block nobody holds, as the single locking
// statement did, and holds exactly one row lock: a lock in each branch of the
// pick would hold one row per class for the whole embed call.
//
// Lease-then-tx order (MW9, Q-I3 design/03 §4.4 / D3-W5): the blocking
// background admission happens BEFORE the tx opens — a lock-free peek of the
// oldest pending block resolves the expected first wire target, whose lease
// is acquired up front. The admission wait — potentially the whole
// interactive queue time under the herald term — therefore holds neither the
// row lock nor an open tx (S7: a minutes-open tx pins the xmin horizon,
// stalling VACUUM on context_blocks and the TimescaleDB chunk management of
// context_llm_log at 1M+ scale). Under the held tx every FURTHER acquire —
// failover links, or a pick that landed on a block whose chain starts
// elsewhere — goes through non-blocking TryAcquire (mechanical rule); a busy
// follow-up target DEFERS the block to a later cycle instead of waiting.
//
// Tenant window (owned): the router resolves its chain with the ITERATED
// tenant's backend visibility (newRouter(cfg, bt.scope) → Pool.Chain →
// VisibleTo), so the pick must stay inside that tenant's owned scopes —
// otherwise a block of tenant U is embedded on a tenant-private backend of
// tenant T whenever T's turn comes up (cross-tenant egress, PR #46 review
// 2026-10-22, reproduced by probe). The pick's classes are pairs of owned
// scopes only (backfillClasses), and the lock re-reads the scope.
// owned == nil is the legacy unbounded pass (default tenant before the
// entitlement rows exist) and keeps the pre-MT selection; at one
// tenant owned = {private,shared,work} covers every live block.
//
// Trust head-of-line (review finding M2, PR #46): a block that has no embed
// chain (its floor-adjusted sensitivity is above every backend this router
// may use) must not hold the pick; before M2 every younger block — including
// a caller_timeout block, which only the background arm still takes —
// waited behind it for good. The pick reads only the classes the chain CAN
// serve (backfillClasses, from Router.EmbedCeiling), one index range each
// (issue #239: before, the oldest block was peeked unrestricted and, when it
// had no chain, the pick was narrowed and walked past every such block, row
// by row). The skip stays memo-free on purpose
// (store.EmbedFailureSensitivityIneligible: a pool outage must not park
// blocks): eligibility is recomputed from the live pool on every pick, so a
// trust change or a lowered sensitivity makes the block embeddable on the
// next one. Shared by the dream loop and the dedicated arm.
func (s *Scheduler) backfillStep(ctx context.Context, router *dream.Router, cfg *config.Config, owned []string) (backfillOutcome, error) {
	peek := func(cl store.PendingClasses) (id, sens, scope string, err error) {
		// The blocks other picks of this process hold are left out: their
		// row locks are invisible to this lock-free read (backfillHeld).
		err = s.pool.QueryRow(ctx, backfillPickSQL, append(cl.Args(), s.bfHeld.list())...).Scan(&id, &sens, &scope)
		return id, sens, scope, err
	}
	ceiling := router.EmbedCeiling()
	if ceiling < 0 {
		// The embed role is out for this tenant altogether (eject profile,
		// disabled rows): nothing is servable and nothing is memoized. A
		// pending block of any class is named in the warning, as before.
		id, _, _, err := peek(backfillClasses(router, cfg, owned, backends.SensCredentials.Rank()))
		if errors.Is(err, pgx.ErrNoRows) {
			return backfillIdle, nil
		}
		if err != nil {
			return backfillIdle, fmt.Errorf("backfill: peek: %w", err)
		}
		_, _, cerr := router.EmbedChain(backends.SensPublic) // the reasons, as Pool.Chain logs them
		slog.Warn("scheduler: backfill has no eligible embed backend — block stays unembedded",
			"block_id", id, "error", cerr)
		return backfillIdle, nil
	}
	classes := backfillClasses(router, cfg, owned, ceiling)
	peekID, peekSens, peekScope, err := peek(classes)
	if errors.Is(err, pgx.ErrNoRows) {
		return backfillIdle, nil // nothing servable is pending
	}
	if err != nil {
		return backfillIdle, fmt.Errorf("backfill: peek: %w", err)
	}
	peekChain, peekRole, err := router.EmbedChain(router.FloorSens(backends.Sensitivity(peekSens), peekScope))
	if err != nil {
		// A pool reload between the ceiling and this chain.
		slog.Warn("scheduler: backfill has no eligible embed backend — block stays unembedded",
			"block_id", peekID, "error", err)
		return backfillIdle, nil
	}
	// The units of the pick (embed-parallel part B, backfill_batch.go): one
	// by the blocking door, more by the non-blocking door on the same target
	// when it counts slots — a list of as many blocks as are pending, one
	// text per unit.
	want := s.backfillUnitsWanted(peekChain, peekRole, router.EmbedAdmit().Admitter)
	guarded, units, releaseUnits, err := acquireBackfillUnits(ctx, router.EmbedAdmit(), peekChain, peekRole, want, &s.bgUnits)
	if err != nil {
		return backfillIdle, fmt.Errorf("backfill: admission: %w", err)
	}
	// Idempotent (B1): settles the units on every path where a wire attempt
	// never claims them (empty pick, chain mismatch, pre-wire error).
	defer releaseUnits()
	// The instance's slot for the pick's transaction (armTxSlots), after the
	// units: the backfill's picks count with the migration's rounds.
	releaseTx, err := s.takeArmTx(ctx)
	if err != nil {
		return backfillIdle, fmt.Errorf("backfill: transaction slot: %w", err)
	}
	defer releaseTx()

	return s.backfillRoundTx(ctx, router, cfg, classes, max(1, units.count()), guarded, units)
}

// spaceRefusal carries a vector write of the backfill that the serving space
// check refused (store.ErrServingSpaceMoved) out of the pick's transaction,
// whose end it has to wait for: the pool reload runs after the rollback.
type spaceRefusal struct {
	block string
	err   error
}

// write stores the backfilled vector in the pick's transaction. A refusal of
// the serving space releases the pick (errPickReleased: rolled back, no memo
// — the block is not at fault) and is kept for reload.
func (r *spaceRefusal) write(ctx context.Context, tx pgx.Tx, blockID string, src store.EmbeddingSource, vec []float32) error {
	err := store.StoreEmbeddingFrom(ctx, tx, blockID, src, vec)
	switch {
	case errors.Is(err, store.ErrServingSpaceMoved):
		r.block, r.err = blockID, err
		return errPickReleased
	case err != nil:
		return fmt.Errorf("backfill: store: %w", err)
	}
	return nil
}

// reload reloads bpool after a refused write (ReloadAfterSpaceMoved); nothing
// without one.
func (r *spaceRefusal) reload(ctx context.Context, bpool *backends.Pool) {
	if r.err != nil {
		ReloadAfterSpaceMoved(ctx, bpool, "scheduler: backfill", r.block, r.err)
	}
}

// ReloadAfterSpaceMoved handles a vector write refused with
// store.ErrServingSpaceMoved (harrier W1d): the swap of a confirm or a
// rollback committed after the caller chose its backend from bpool's
// snapshot, so the snapshot is older than the swap. Its reload — normally the
// NOTIFY's — starts here at once, in the background: an instance whose
// notification is late or lost would otherwise embed and be refused until it
// arrives. The refused writer does not wait for it (a request holds nothing
// for it), and the reload does not end with the writer's context (a client
// that went away must not take the instance's reload with it).
//
// Refusals of one pool share one drain (spaceReload): Pool.Reload queues
// reloads one behind the other rather than merging them, so a burst of
// refusals in the window would each queue a reload. A refusal while the drain
// runs marks one more reload instead — never none: a reload that read before
// a second swap (a rollback right after a confirm) is followed by one that
// reads after it.
func ReloadAfterSpaceMoved(ctx context.Context, bpool *backends.Pool, who, blockID string, refused error) {
	if bpool == nil {
		slog.Warn(who+": the serving vector column holds another model than this instance's pool snapshot chose — vector discarded, block stays pending",
			"block_id", blockID, "error", refused)
		return
	}
	v, _ := spaceReloads.LoadOrStore(bpool, new(spaceReload))
	r := v.(*spaceReload)
	r.pending.Store(true)
	if !r.running.CompareAndSwap(false, true) {
		slog.Info(who+": the serving vector column holds another model than this instance's pool snapshot chose — vector discarded, block stays pending, the pool reload in flight runs once more",
			"block_id", blockID, "error", refused)
		return
	}
	slog.Warn(who+": the serving vector column holds another model than this instance's pool snapshot chose — vector discarded, pool reloads, block stays pending",
		"block_id", blockID, "error", refused)
	go r.drain(context.WithoutCancel(ctx), bpool, who)
}

// spaceReload is the reload drain of one backend pool: running while a drain
// goroutine owns it, pending while a refusal waits for a reload that starts
// after it.
type spaceReload struct {
	running atomic.Bool
	pending atomic.Bool
}

// drain reloads bpool as long as refusals are pending. A refusal that comes
// between the drain's last look and its end left its mark while the drain
// still ran: the drain takes it up again, unless that refusal's own call
// already started the next drain.
//
// Each attempt runs under spaceReloadTimeout (issue #653, point 1): without
// it a database read that blocks held Pool.Reload's slot for as long as it
// blocked, every later reload waited behind it, and the instance kept its old
// snapshot and refused every write meanwhile. An attempt that ran out of its
// time — a stalled read, or a secret lookup the deadline cut (Pool.Reload then
// publishes nothing and returns the deadline; review bot on #657) — gives the
// slot back and leaves the refusal pending: the drain tries again after
// spaceReloadRetry. Any other failure (the database refuses, a secret does not
// resolve) ends the drain as before — the next refusal or the NOTIFY reload
// retries.
func (r *spaceReload) drain(ctx context.Context, bpool *backends.Pool, who string) {
	for {
		for r.pending.Swap(false) {
			attempt, cancel := context.WithTimeout(ctx, spaceReloadTimeout)
			err := bpool.Reload(attempt)
			stalled := errors.Is(attempt.Err(), context.DeadlineExceeded)
			cancel()
			switch {
			case err == nil:
			case stalled:
				slog.Warn(who+": pool reload after a refused vector ran out of its time — the drain tries again", "error", err,
					"timeout", spaceReloadTimeout, "retry_in", spaceReloadRetry)
				r.pending.Store(true)
				if !sleepUnlessDone(ctx, spaceReloadRetry) {
					r.running.Store(false)
					return
				}
			default:
				slog.Warn(who+": pool reload after a refused vector failed — the next refusal or the NOTIFY reload retries", "error", err)
			}
		}
		r.running.Store(false)
		if !r.pending.Load() || !r.running.CompareAndSwap(false, true) {
			return
		}
	}
}

// spaceReloadTimeout bounds one reload attempt of the drain. A reload reads
// the backend rows, the disable profiles and the embedding model register in
// one read-only transaction and resolves the rows' secrets — milliseconds on
// a healthy database; 30 s is far above that and short enough that a stalled
// read does not hold the instance on its old snapshot for long.
// spaceReloadRetry is the pause before the next attempt after one failed. Vars,
// not consts: the tests shorten them.
var (
	spaceReloadTimeout = 30 * time.Second
	spaceReloadRetry   = time.Second
)

// spaceReloads holds the reload drain of each backend pool
// (*backends.Pool → *spaceReload).
var spaceReloads sync.Map
