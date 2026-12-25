// listener.go — PG LISTEN/NOTIFY for event-driven guard and digest.
// Uses pgxlisten for auto-reconnect and backlog handling.
package events

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"maps"
	"strings"
	"sync"
	"time"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/blocktype"
	"github.com/GottZ/ctx/internal/config"
	"github.com/GottZ/ctx/internal/dispatch"
	"github.com/GottZ/ctx/internal/embedcache"
	"github.com/GottZ/ctx/internal/gatewaylimits"
	"github.com/GottZ/ctx/internal/modelalias"
	"github.com/GottZ/ctx/internal/settings"
	"github.com/GottZ/ctx/internal/util"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgxlisten"
)

const (
	// channelBlockWrite is the PG NOTIFY channel fired by the trg_block_write trigger.
	channelBlockWrite = "ctx_block_write"

	// channelLinkWrite is the graph-cache dirty signal (design/05 §4.3). Fed since
	// Migration 116 (W05.3) by the row-level triggers on both link tables, their
	// statement-level TRUNCATE triggers, and the column-filtered
	// is_archived/scope flip trigger on context_blocks — every cache-relevant
	// mutation, and nothing else (a dream_checked_at stamp stays off the wire).
	channelLinkWrite = "ctx_link_write"

	// channelSettingsWrite is fired by the 051 notify triggers on
	// context_settings AND context_secrets (payload: entity/key/op — never
	// values). It is what makes psql direct edits and break-glass resets hot:
	// API writes reload twice (handler + NOTIFY), which is idempotent and
	// cheap by design (§2.1).
	channelSettingsWrite = "ctx_settings_write"

	// defaultReconnectDelay is the delay before reconnecting after a connection loss.
	defaultReconnectDelay = 5 * time.Second
)

// WriteHandler processes ctx_block_write notifications and signals the scheduler.
type WriteHandler struct {
	scheduler *Scheduler
}

// blockNotifyPayload mirrors notify_block_write() (migration 210).
// The trigger publishes no type, no category and no scope, which
// is why the distiller's wake filter is a query on the arm's goroutine rather
// than a branch here (C6-B; the id is enough).
type blockNotifyPayload struct {
	ID string `json:"id"`
	Op string `json:"op"`
	// Map: the write can change a line of a topic map: an insert, an update
	// that gave the title, the category, the scope, the type or the archived
	// flag another value, or a delete, which comes once per statement and
	// without an id. nil from a database before migration 210, whose
	// every write may.
	Map *bool `json:"map"`
}

// HandleNotification is called by pgxlisten for each NOTIFY on ctx_block_write.
func (h *WriteHandler) HandleNotification(ctx context.Context, notification *pgconn.Notification, conn *pgx.Conn) error {
	// Rune-aware payload truncation for the debug log (Issue #4 defensive —
	// invalid UTF-8 in slog output isn't a crash today but is a latent issue
	// if the log sink ever parses strict UTF-8).
	payload := util.TruncateRunesWithSuffix(notification.Payload, "...", 200)
	slog.Debug("listener: received notification",
		"channel", notification.Channel,
		"payload", payload,
	)
	// C6-B: the same notification arms the distiller, but only for an INSERT —
	// the source's watermark is created_at, so an UPDATE adds no material a tick
	// could find. An unparsable payload is NOT an error the connection should
	// see (pgxlisten treats a returned error as connection-level): guard and
	// digest are signalled as for a block nobody knows, and the arm keeps its
	// idle fallback. The id tells the digest its own map's write from the
	// writes it reads (Scheduler.NotifyBlockWrite, issue #525).
	var p blockNotifyPayload
	if err := json.Unmarshal([]byte(notification.Payload), &p); err != nil {
		h.scheduler.NotifyWrite()
		slog.Warn("listener: unparsable ctx_block_write payload — distiller not armed", "error", err)
		return nil
	}
	if p.Map != nil && !*p.Map {
		h.scheduler.NotifyBlockTouched(p.ID)
	} else {
		h.scheduler.NotifyBlockWrite(p.ID)
	}
	if p.Op == "INSERT" {
		h.scheduler.NotifyBlockInsert(p.ID)
	}
	return nil
}

// HandleBacklog processes any writes that occurred while the listener was disconnected.
// On reconnect, we unconditionally signal guard+digest to pick up missed events.
func (h *WriteHandler) HandleBacklog(ctx context.Context, channel string, conn *pgx.Conn) error {
	slog.Info("listener: processing backlog, signaling guard+digest+distill")
	h.scheduler.NotifyWrite()
	// The distiller needs the same unconditional signal, and it needs its OWN
	// entry point: the ids of the disconnect window are gone with the dropped
	// notifications, so the wake filter has nothing to ask about and the arm must
	// wake without asking (C6-B, fail-open). Without this a compaction written
	// during a reconnect gap waits for the idle fallback.
	h.scheduler.NotifyDistillBacklog()
	return nil
}

// LinkWriteHandler marks the graph cache dirty on ctx_link_write notifications
// (design/05 §4.3). Payload is irrelevant — the consumer is a debounce that only
// needs "dirty", not row identity (a constant per-table payload, §3.1 Nr. 1).
type LinkWriteHandler struct {
	scheduler *Scheduler
}

// HandleNotification marks dirty on every ctx_link_write NOTIFY.
func (h *LinkWriteHandler) HandleNotification(ctx context.Context, notification *pgconn.Notification, conn *pgx.Conn) error {
	h.scheduler.NotifyLinkWrite()
	return nil
}

// HandleBacklog marks dirty once after a reconnect: a link write during the
// disconnect window would otherwise stay invisible until the hard interval
// (HandleBacklog pattern, design/05 §4.3 backlog semantics).
func (h *LinkWriteHandler) HandleBacklog(ctx context.Context, channel string, conn *pgx.Conn) error {
	h.scheduler.NotifyLinkWrite()
	return nil
}

// SettingsWriteHandler reloads the config snapshot on ctx_settings_write
// notifications (G16 hot-reload path for psql/break-glass edits; redundant
// but idempotent for API writes, whose handlers reload after commit). Since
// F3-P1 the 053 trigger fires the SAME channel for context_backends rows —
// the payload's entity field dispatches to the backend-pool reload instead;
// since migration 162 likewise context_model_aliases to the model-alias
// registry.
type SettingsWriteHandler struct {
	pool        *pgxpool.Pool
	cfg         *config.Store
	backendPool *backends.Pool
	blocktypes  *blocktype.Registry
	// dispatcher receives the re-mapped dispatch.Settings after a settings
	// reload and the re-derived admission Policy after a backend-pool reload
	// (MW2 carrying the W1 construction leftover, design/01 §3.1 + N9). nil
	// (tests, pre-wire) leaves both refreshes inert.
	dispatcher *dispatch.Dispatcher
	// typesChanged, when set, runs after a write of a block type: the digest
	// reads from the type whether a map lists its blocks, and no block is
	// written for it (issue #525).
	typesChanged func()
	// coupledPrev is the embed-cache-coupled set of the pool as of the last
	// SUCCESSFUL flush — or, until the first one, of the snapshot this handler
	// was constructed on (A04-W3, design/04 §4.2). It is only ever read and
	// written from the single pgxlisten handler goroutine.
	coupledPrev coupledSet
	// flush is embedcache.Flush behind a seam: the failure posture of §4.2(b)
	// (log-and-continue, but coupledPrev stays behind so the NEXT notification
	// retries) is only pinnable with an injectable error. nil = the real flush.
	flush func(ctx context.Context, pool *pgxpool.Pool) (int64, error)
	// modelAliases is the /v1 model namespace (W02-03, migration 162), reloaded
	// on context_model_aliases NOTIFYs and on every backlog. nil (tests,
	// pre-wire) leaves the alias entity branch inert.
	modelAliases *modelalias.Registry
	// gatewayLimits is the limits registry of the model API's meter (W06-15,
	// migration 168), reloaded on context_gateway_limits NOTIFYs and on every
	// backlog. nil (tests, pre-wire) leaves the limits entity branch inert.
	gatewayLimits *gatewaylimits.Registry
	// settingsRetry retries a failed settings reload (retrySettingsReload),
	// blocktypesRetry a failed block-type registry reload
	// (retryBlocktypesReload).
	settingsRetry, blocktypesRetry settingsRetry
	// dispatchMu holds refreshDispatchSettings from its read of the snapshot
	// to its store into the dispatcher: the NOTIFY handler and the retry loop
	// both call it, and the store is unconditional (issue #660, point 1).
	dispatchMu sync.Mutex
}

// NewSettingsWriteHandler creates the hot-reload notification handler.
// blocktypes may be nil (tests, pre-T3 wiring): the block-type entity branch
// is then inert and block_type writes fall through to the settings reload —
// harmless, just registry-invisible.
//
// The coupled baseline is taken here, from the pool as it stands at
// construction. Boot publishes the first pool snapshot BEFORE the listener is
// built (cmd/ctxd/main.go), so the baseline is the live serving topology and a
// boot without an intervening edit diffs empty — W3 never flushes at boot. The
// remaining boot case (an edit made while ctxd was down) is covered since W4 by
// the persisted fingerprint (ReconcileCoupledFingerprint, coupled_fingerprint.go),
// which main.go runs against the same loaded pool before this handler exists.
func NewSettingsWriteHandler(pool *pgxpool.Pool, cfg *config.Store, backendPool *backends.Pool, blocktypes *blocktype.Registry) *SettingsWriteHandler {
	return &SettingsWriteHandler{
		pool: pool, cfg: cfg, backendPool: backendPool, blocktypes: blocktypes,
		coupledPrev: coupledSetOf(backendPool),
	}
}

// coupledPair is one connection identity of an embed-writing backend. Model is
// deliberately NOT part of it: context_embed_cache keys on (text_hash, model),
// so a model change addresses different rows anyway — the same reasoning the
// settings-side half carried from G16 until β7 cut the embed tuple that fed
// it. Host/protocol is what silently changes the vector SPACE under an
// unchanged model name, and since β7 this is the ONLY guard on that cache: a
// settings row can no longer reach the embed topology at all.
type coupledPair struct {
	host     string
	protocol string
}

// coupledSet is the embed-cache-coupled fingerprint of a pool snapshot: the set
// of (host, protocol) pairs over all serving-eligible backends carrying an
// embed role (design/04 §3.2a).
type coupledSet map[coupledPair]struct{}

// coupledSetOf derives the coupled set from the pool's current snapshot.
//
// Serving-eligible means enabled AND not disabled by an ACTIVE profile — the
// same qualification the chain applies (backends.Pool.Chain), because that is
// what decides who WRITES the cache. Defining the set over the enabled column
// alone would miss the profile path entirely: profiles never touch that column
// (membership lives in disabledBy), yet disabling one backend hands serving to
// a failover that may answer from a different host under the same model name —
// exactly the cross-space case this diff exists for.
//
// Snapshot and DisabledBy are two atomic loads, so a pool reload racing between
// them can yield a mixed set. That is benign and self-correcting: every pool
// row and profile write rides the notify funnel, so the racing reload brings
// its own notification and this diff runs again on a settled snapshot. A phantom
// set can therefore only cause one extra flush (fail-closed direction), never a
// missed one.
func coupledSetOf(p *backends.Pool) coupledSet {
	if p == nil {
		return coupledSet{}
	}
	rows := p.Snapshot()
	disabledBy := p.DisabledBy()
	out := make(coupledSet, len(rows))
	for i := range rows {
		b := &rows[i]
		// Only the operator's _global rows feed the shared embed cache
		// (embedcache.cacheable), so only they can move the vector space the
		// cache holds — a tenant-admin creating, toggling or re-hosting its
		// own embed row must not flush every tenant's cache (GHSA 2026-10-31
		// §8, the denial-of-service half). The one definition of a feeding
		// row is backends.FeedsEmbedCache: the embed cache checks the row of
		// an answer against it too (issue #754).
		if !backends.FeedsEmbedCache(b, disabledBy) {
			continue
		}
		out[coupledPair{host: b.Host, protocol: string(b.Protocol)}] = struct{}{}
	}
	return out
}

// flushIfCoupledChanged flushes context_embed_cache when the coupled set of the
// now-active pool snapshot differs from the last flushed one (A04-W3,
// design/04 §4.2). Called after every pool reload in this handler — the funnel
// that carries API writes AND psql edits (053/092 triggers, same channel).
//
// A FAILED pool reload keeps the previous snapshot active, so the set is
// identical and nothing is flushed — no flush on a read that did not happen.
//
// The failure posture differs from settings.Reload on purpose: that path
// returns the error, here it is logged and the handler continues (a returned
// error is connection-level for pgxlisten). What makes the retry real instead
// of a phrase is that coupledPrev is advanced ONLY after a successful flush:
// the next notification re-diffs against the un-flushed stand and tries again.
func (h *SettingsWriteHandler) flushIfCoupledChanged(ctx context.Context) {
	if h.backendPool == nil || h.pool == nil {
		return
	}
	cur := coupledSetOf(h.backendPool)
	if maps.Equal(h.coupledPrev, cur) {
		return
	}
	flush := h.flush
	if flush == nil {
		flush = embedcache.Flush
	}
	n, err := flush(ctx, h.pool)
	if err != nil {
		slog.Error("listener: embed-cache flush after coupled pool change failed — stale vectors may serve", "error", err)
		return
	}
	h.coupledPrev = cur
	// A04-W4: the in-memory stand alone dies with the process. Stamping the
	// same set on record is what keeps the NEXT boot from re-diffing against a
	// pre-flush fingerprint and flushing a cache this one already emptied — and
	// it is what makes the boot check see only the edits it is there for.
	// A failed stamp is logged, not returned: the flush already happened, so the
	// worst case is one redundant flush at the next boot (fail-closed).
	if err := storeCoupledFingerprint(ctx, h.pool, cur); err != nil {
		slog.Error("listener: persisting embed-cache coupled fingerprint failed — the next boot re-diffs against the stale stamp and may flush again", "error", err)
	}
	slog.Info("listener: embed-cache-coupled pool topology changed — flushed context_embed_cache",
		"rows", n, "pairs", len(cur))
}

// poolEntity handles the entities that live in the backend-pool snapshot
// beside the rows, and reports whether entity was one of them. Neither touches
// refreshDispatchPolicy: they change no `limits`, the admission policy
// derivation would be identical.
//
//   - Disable profiles and their memberships (Web-UX U01-W1, design/01
//     §4.1/N9, the 092 notify triggers): the pool reloads, then the coupled
//     diff of the row branch runs — a profile that ejects an embed backend
//     hands serving to a failover, and that failover may embed on a different
//     host under the same model name (design/04 §3.2a).
//   - The embedding model register (migration 200, trg_embed_models_notify):
//     Pool.Reload reads it into the same snapshot as the rows, so a registered
//     model or a changed prefix reaches this instance with the reload — a
//     register write by SQL as well as by the manage action (which reloads
//     its own instance synchronously). No coupled flush: the cache keys on the
//     prefix text (embedcache.HashKey), a changed prefix addresses other rows
//     by itself.
func (h *SettingsWriteHandler) poolEntity(ctx context.Context, entity string) bool {
	flush := false
	switch entity {
	case "context_disable_profiles", "context_disable_profile_backends":
		flush = true
	case "context_embed_models":
	default:
		return false
	}
	if h.backendPool == nil {
		return true
	}
	if err := h.backendPool.Reload(ctx); err != nil {
		slog.Warn("listener: backend pool reload failed — previous snapshot stays active", "entity", entity, "error", err)
	}
	if flush {
		h.flushIfCoupledChanged(ctx)
	}
	return true
}

// settingsNotifyPayload mirrors the notify_settings_write() trigger payload
// (identity + op + scope, never values). Scope was added in migration 065
// (MT T32, 03-W6): it lets the listener invalidate the per-tenant config cache
// SELECTIVELY instead of rebuilding every tenant generation on every write. An
// absent scope (a pre-065 payload — backward-compat) unmarshals to "" and
// routes to the full _global reload, the safe over-invalidating fallback.
type settingsNotifyPayload struct {
	Entity string `json:"entity"`
	Scope  string `json:"scope"`
}

// HandleNotification is called by pgxlisten for each NOTIFY on ctx_settings_write.
// The reload only READS context_settings/context_secrets/context_backends —
// it can never write to them, so no notify loop is possible (§6.5 review
// anchor; the backend-pool reload holds the same contract).
func (h *SettingsWriteHandler) HandleNotification(ctx context.Context, notification *pgconn.Notification, conn *pgx.Conn) error {
	slog.Info("listener: settings write — reloading snapshot",
		"payload", util.TruncateRunesWithSuffix(notification.Payload, "...", 200))

	var p settingsNotifyPayload
	_ = json.Unmarshal([]byte(notification.Payload), &p)
	if p.Entity == "context_block_types" && h.typesChanged != nil {
		defer h.typesChanged()
	}
	if p.Entity == "context_backends" {
		if h.backendPool == nil {
			return nil
		}
		if err := h.backendPool.Reload(ctx); err != nil {
			slog.Warn("listener: backend pool reload failed — previous snapshot stays active", "error", err)
		}
		// Re-derive the admission policy from whatever snapshot is now
		// active (design/01 N9): after a failed reload this maps the
		// unchanged previous snapshot — idempotent, never a policy from a
		// failed read.
		h.refreshDispatchPolicy()
		// The pool is the serving truth for the embed cache too: a base_url or
		// protocol edit on an embed row moves the vector space under an
		// unchanged model name (A04-W3, design/04 §4.2).
		h.flushIfCoupledChanged(ctx)
		return nil
	}
	// Model-alias entity branch (W02-03, design/02 §4.4): the 162 notify
	// trigger rides this channel with entity=context_model_aliases. The
	// registry is the only reader of the table, so the write reaches it and
	// nothing else — not settings.Reload (the fall-through would rebuild the
	// config base and wipe every tenant generation per alias write, the
	// warning at 113_baseline.sql:9552-9556), and not the tenant invalidation
	// below (a tenant alias's scope is a pool scope, no config write).
	// Trigger, not Reload: this loop serves every channel of the listener,
	// and a full table read per alias write would hold all of them — a burst
	// of N writes is coalesced into at most two reads (Registry.Trigger). A
	// failed reload keeps the previous snapshot and is logged by the registry.
	// Gateway-limits entity branch (W06-15, migration 168): the 168 notify
	// trigger rides this channel with entity=context_gateway_limits — the
	// same rule (registryEntity).
	if h.registryEntity(ctx, p.Entity) {
		return nil
	}
	// Disable-profile and embedding model register entity branches
	// (poolEntity): both live in the backend-pool snapshot beside the rows.
	// A register write can move the serving pointer (a confirm, a rollback),
	// which the cosine-scale settings are bound to (migration 202,
	// settings.bindCosineRows): it rebuilds the config snapshot too — the
	// full _global reload of the branch below, which also drops every tenant
	// generation.
	if h.poolEntity(ctx, p.Entity) {
		if p.Entity != "context_embed_models" {
			return nil
		}
		p.Scope = ""
	}
	// Block-type registry entity branch (WF T3, design 01 §4.3): the 072
	// notify trigger rides the same channel; without this branch the write
	// would fall through to settings.Reload — wirkungslos for the registry
	// (the T3 negative probe pins exactly that). A tenant-scope row (tier 2+)
	// drops only that tenant's generation; a _global / reserved / absent
	// scope swaps the base generation (+ tenant-cache wipe, once tier 2
	// exists). A successful reload also clears a boot-degraded state — the
	// psql row-fix heal path without restart.
	if p.Entity == "context_block_types" {
		if h.blocktypes == nil {
			return nil
		}
		if scope := p.Scope; scope != "" && !strings.HasPrefix(scope, "_") {
			h.blocktypes.InvalidateTenant(scope)
			return nil
		}
		if err := blocktypesReload(ctx, h.blocktypes, h.pool); err != nil {
			slog.Warn("listener: blocktype registry reload failed — previous snapshot stays active, tried again", "error", err)
			h.retryBlocktypesReload(ctx)
		}
		return nil
	}
	// Secret write branch (A04-W6, design/04 §4.3). The 051 trg_secrets_notify
	// rides this same channel with entity=context_secrets. Backends do not
	// carry their key in context_backends — they name it via api_key_ref, and
	// the pool resolves it in-memory at reload time (pool.go, SecretResolver).
	// Without this branch a rotation only ever reloaded the config snapshot,
	// so the serving chain kept authenticating with the OLD key until the next
	// boot or the next unrelated backend-row write — the incident path (a
	// leaked provider key) was structurally dead. Reloading here covers both
	// writers, because the funnel does: the API handler AND a direct psql edit
	// fire the same trigger.
	//
	// Deliberately NOT done here: refreshDispatchPolicy (a secret carries no
	// `limits`, the derived policy would be identical — same reasoning as the
	// profile branch) and flushIfCoupledChanged (the coupled set is host/
	// protocol pairs; a rotated key is not a vector-space change).
	//
	// The reload runs for tenant-scope secret writes too, before the
	// scope-sensitive settings handling below: the pool holds rows of every
	// scope in one snapshot, and re-resolving it is O(backends) — the same
	// cost the two pool branches above already pay per notification.
	if p.Entity == "context_secrets" && h.backendPool != nil {
		if err := h.backendPool.Reload(ctx); err != nil {
			slog.Warn("listener: backend pool reload after secret write failed — previous snapshot stays active", "error", err)
		}
	}
	// Scope-carried lazy invalidation (MT T32, 03-W6). A tenant-scope settings
	// or secrets write does NOT change the _global base generation —
	// settings.Reload reads scope='_global' exclusively (reload.go) — so a full
	// Reload would needlessly rebuild the base AND Replace-wipe EVERY tenant
	// generation. Instead drop only that tenant's cached generation; it rebuilds
	// lazily on the tenant's next request (0 synchronous builds on this single-
	// conn listener thread, design 03 §6.3). A _global / reserved / absent scope
	// falls through to the full Reload, which rebuilds the base and Replace-wipes
	// all tenant generations (also O(1) — they all derive from the base). The
	// guard mirrors the Store's own fail-safe (config/store.go: a scope earns a
	// tenant generation iff non-empty and not "_"-prefixed), so a pre-065 payload
	// (no scope field → "") routes to the safe full reload. The 063 quota trigger
	// rides this same channel with a tenant scope; dropping that tenant's config
	// generation is harmless (quota is cached separately, not in the snapshot).
	if scope := p.Scope; scope != "" && !strings.HasPrefix(scope, "_") {
		h.cfg.InvalidateTenant(scope)
		// A tenant-scope SETTINGS write can flip that tenant's
		// tenant.allow_shared_secrets, and the pool holds the _global key it
		// resolved through that opt-in in its snapshot — read directly at
		// the tenant scope by the resolver (store.TenantAllowsSharedSecrets),
		// never through the config generation dropped above. Without a pool
		// reload here a revoked opt-in kept the operator key serving on the
		// tenant's rows until the next backend or secret write, a reconnect
		// or a restart (§B). Settings writes are rare and the
		// reload is O(backends) — the price the secret branch above already
		// pays. A context_secrets write reloaded above; the quota trigger's
		// tenant-scope notifications change nothing the pool resolves.
		if p.Entity == "context_settings" && h.backendPool != nil {
			if err := h.backendPool.Reload(ctx); err != nil {
				slog.Warn("listener: backend pool reload after tenant settings write failed — previous snapshot stays active", "error", err)
			}
		}
		return nil
	}
	if err := settingsReload(ctx, h.pool, h.cfg); err != nil {
		// Reload already logged the cause; the previous snapshot stays active.
		// Never propagate: pgxlisten treats handler errors as connection-level.
		// Tried again in the background (retrySettingsReload): the write that
		// asked for it — a register write that moved the serving pointer
		// among them — sends no second NOTIFY.
		slog.Warn("listener: settings reload failed — previous snapshot stays active, tried again", "error", err)
		h.retrySettingsReload(ctx)
	}
	// Re-map the dispatch.* keys from the now-active snapshot (design/01
	// §3.1). Only on this _global branch: the keys are global-only, so a
	// tenant-scope write (early return above) can never change them.
	h.refreshDispatchSettings()
	// The model-alias registry clamps tenant aliases to the global-only
	// gateway.tenant_alias_ceiling.* at reload (W02-04, design/02 §3.3): a
	// lowered ceiling must reach the snapshot now, not with the next alias
	// write. Trigger is single-flight and returns at once (one table read per
	// burst, off this loop).
	if h.modelAliases != nil {
		h.modelAliases.Trigger(ctx)
	}
	return nil
}

// settingsReload is settings.Reload behind a seam (issue #651, point 14).
var settingsReload = settings.Reload

// settingsRetryBase is the first pause before a failed settings reload is
// tried again; it doubles up to settingsRetryCap.
var settingsRetryBase = time.Second

// settingsRetryCap is the longest pause between two tries.
const settingsRetryCap = time.Minute

// settingsRetry is the state of the retry after a failed settings reload:
// one loop per handler, and a failure reported while it reloads makes it go
// on.
type settingsRetry struct {
	mu               sync.Mutex
	running, pending bool
}

// retrySettingsReload tries a failed settings reload again in the background
// until one succeeds or ctx (the listener's) ends, with a pause that doubles
// from settingsRetryBase to settingsRetryCap (issue #651, point 14). A
// register write moves the serving pointer and the settings reload it starts
// rebinds the cosine-scale values (settings.bindCosineRows); one that failed
// left the old model's semantic floor and epsilon in force until the next
// settings write or reconnect. A failure reported while a try runs (another
// NOTIFY's) makes the loop try once more after it, so the last try reads
// after the last failed one. The successful try refreshes what the listener's
// own reload refreshes.
func (h *SettingsWriteHandler) retrySettingsReload(ctx context.Context) {
	h.retryReload(ctx, &h.settingsRetry, "settings", func(ctx context.Context) error {
		return settingsReload(ctx, h.pool, h.cfg)
	}, func() {
		h.refreshDispatchSettings()
		if h.modelAliases != nil {
			h.modelAliases.Trigger(ctx)
		}
	})
}

// blocktypesReload is blocktype.Registry.Reload behind a seam (issue #651,
// review L1 of point 11).
var blocktypesReload = func(ctx context.Context, reg *blocktype.Registry, pool *pgxpool.Pool) error {
	return reg.Reload(ctx, pool)
}

// retryBlocktypesReload tries a failed block-type registry reload again
// (retryReload): since the guard batch and the verdict pass decide nothing
// on a snapshot older than the type rows' stamps (issue #651, point 11), a
// reload that failed after a restamp held both until the next type NOTIFY,
// reconnect or restart.
func (h *SettingsWriteHandler) retryBlocktypesReload(ctx context.Context) {
	h.retryReload(ctx, &h.blocktypesRetry, "block-type registry", func(ctx context.Context) error {
		return blocktypesReload(ctx, h.blocktypes, h.pool)
	}, nil)
}

// retryReload runs reload in the background until it succeeds or ctx (the
// listener's) ends, with a pause that doubles from settingsRetryBase to
// settingsRetryCap, one loop per r; a failure reported while a try runs
// makes the loop try once more after it. after runs on every successful try,
// also on one a failure reported meanwhile sends into another round: the
// snapshot it published is live, and what depends on it (the dispatch
// settings, the alias ceilings) would otherwise keep the one before until a
// later try succeeds with nothing pending — a pause of up to a minute, or
// never while the tries fail (issue #660, point 2).
func (h *SettingsWriteHandler) retryReload(ctx context.Context, r *settingsRetry, what string, reload func(context.Context) error, after func()) {
	r.mu.Lock()
	r.pending = true
	start := !r.running
	r.running = true
	r.mu.Unlock()
	if !start {
		return
	}
	go func() {
		pause := settingsRetryBase
		for {
			select {
			case <-ctx.Done():
				r.mu.Lock()
				r.running = false
				r.mu.Unlock()
				return
			case <-time.After(pause):
			}
			r.mu.Lock()
			r.pending = false
			r.mu.Unlock()
			err := reload(ctx)
			if err == nil {
				slog.Info("listener: reload succeeded on a retry", "what", what)
				if after != nil {
					after()
				}
			}
			r.mu.Lock()
			if err == nil && !r.pending {
				r.running = false
				r.mu.Unlock()
				return
			}
			r.mu.Unlock()
			if err != nil {
				slog.Warn("listener: reload retry failed — previous snapshot stays active", "what", what, "error", err, "next_in", min(2*pause, settingsRetryCap))
				pause = min(2*pause, settingsRetryCap)
			}
		}
	}()
}

// refreshDispatchSettings pushes the current snapshot's dispatch.* keys into
// the dispatcher (design/01 §3.1: the reload owner maps config.DispatchConfig
// → dispatch.Settings; dispatch never imports config). Idempotent — callers
// invoke it after every reload attempt, successful or kept-previous.
//
// The NOTIFY handler and the retry loop of a failed reload call it from two
// goroutines (issue #660, point 1). One refresh runs at a time, from its read
// of the snapshot to the store: a refresh that read the snapshot before the
// other goroutine published a newer one and pushed it would otherwise store
// the older values last, and they would stay until the next settings write.
// Each publish is followed by a refresh of its own, so the refresh that
// stores last read the newest snapshot.
func (h *SettingsWriteHandler) refreshDispatchSettings() {
	if h.dispatcher == nil {
		return
	}
	h.dispatchMu.Lock()
	defer h.dispatchMu.Unlock()
	s := DispatchSettings(h.cfg.Snapshot().Dispatch) //nolint:forbidigo // MT 06 OWNER: dispatch.* keys are global-only (design/01 §3.1) — the reload owner reads the base generation, no tenant dimension exists for them.
	if dispatchRefreshReadHook != nil {
		dispatchRefreshReadHook(h)
	}
	h.dispatcher.UpdateSettings(s)
}

// dispatchRefreshReadHook runs in refreshDispatchSettings between the read of
// the snapshot and the store into the dispatcher — a test seam for a refresh
// the other goroutine overtakes there (issue #660, point 1); nil in
// production.
var dispatchRefreshReadHook func(*SettingsWriteHandler)

// refreshDispatchPolicy re-derives the per-origin admission policy from the
// current backend-pool snapshot and hot-swaps it (design/01 N9: NOTIFY →
// DerivePolicy → UpdatePolicy; a cleared limits row drains its wait queue as
// pass-through within NOTIFY latency — the W7 return path).
func (h *SettingsWriteHandler) refreshDispatchPolicy() {
	if h.dispatcher == nil || h.backendPool == nil {
		return
	}
	h.dispatcher.UpdatePolicy(dispatch.DerivePolicy(DispatchBackendRows(h.backendPool.Snapshot()), nil))
}

// HandleBacklog reloads unconditionally after a reconnect — a settings,
// backend, block-type or model-alias write during the disconnect window would
// otherwise stay invisible until the next write or restart. Entity is unknown
// here: reload all four (listener.go:139-150 pattern, extended per design 01
// §4.3 and design/02 §4.4).
func (h *SettingsWriteHandler) HandleBacklog(ctx context.Context, channel string, conn *pgx.Conn) error {
	slog.Info("listener: processing settings backlog, reloading snapshots")
	if err := settingsReload(ctx, h.pool, h.cfg); err != nil {
		slog.Warn("listener: settings backlog reload failed — previous snapshot stays active, tried again", "error", err)
		h.retrySettingsReload(ctx)
	}
	h.refreshDispatchSettings()
	if h.backendPool != nil {
		if err := h.backendPool.Reload(ctx); err != nil {
			slog.Warn("listener: backend pool backlog reload failed — previous snapshot stays active", "error", err)
		}
		h.refreshDispatchPolicy()
		// A backend or profile write during the disconnect window carries the
		// same coupled semantics as one on the wire; its NOTIFY is gone, so the
		// diff here is the only thing that sees it. Unchanged topology diffs
		// empty, so a plain reconnect never flushes.
		h.flushIfCoupledChanged(ctx)
	}
	if h.blocktypes != nil {
		if err := blocktypesReload(ctx, h.blocktypes, h.pool); err != nil {
			slog.Warn("listener: blocktype backlog reload failed — previous snapshot stays active, tried again", "error", err)
			h.retryBlocktypesReload(ctx)
		}
	}
	// An alias write during the disconnect window lost its NOTIFY with it.
	// Asynchronous like the entity branch (Registry.Trigger).
	if h.modelAliases != nil {
		h.modelAliases.Trigger(ctx)
	}
	// W06-15: a limits write during the disconnect window likewise.
	h.reloadGatewayLimits(ctx)
	return nil
}

// NewPgxlistenListener creates a pgxlisten.Listener configured for the context store.
// Uses a dedicated pgx.Conn (NOT from pool) as required by pgxlisten.
// pool/cfg feed the settings hot-reload handler; both come from the scheduler
// that owns this listener.
func NewPgxlistenListener(dsn string, reconnectDelay time.Duration, scheduler *Scheduler, pool *pgxpool.Pool, cfg *config.Store, backendPool *backends.Pool, blocktypes *blocktype.Registry, projectHub *ProjectHub) *pgxlisten.Listener {
	if reconnectDelay == 0 {
		reconnectDelay = defaultReconnectDelay
	}

	listener := &pgxlisten.Listener{
		Connect: func(ctx context.Context) (*pgx.Conn, error) {
			return pgx.Connect(ctx, dsn)
		},
		LogError:       logListenerError,
		ReconnectDelay: reconnectDelay,
	}

	handler := &WriteHandler{scheduler: scheduler}
	listener.Handle(channelBlockWrite, handler)
	// The graph-cache dirty signal: registered in W05.2, fed by the Migration 116
	// triggers since W05.3.
	listener.Handle(channelLinkWrite, &LinkWriteHandler{scheduler: scheduler})
	// dispatcher comes from the owning scheduler (SetDispatcher, boot
	// happens-before Run): the reload owner pushes re-mapped settings/policy
	// into it (MW2; nil = inert, exactly like blocktypes). Built through the
	// constructor since A04-W3 so the coupled baseline is taken from the
	// already-loaded boot pool — a struct literal would start at the empty set
	// and flush the embed cache on the first backend write after every boot.
	settingsHandler := NewSettingsWriteHandler(pool, cfg, backendPool, blocktypes)
	settingsHandler.dispatcher = scheduler.dispatcher
	settingsHandler.typesChanged = scheduler.NotifyWrite
	// The model-alias registry comes from the owning scheduler as well
	// (SetModelAliasRegistry, boot happens-before Run; nil = inert).
	settingsHandler.modelAliases = scheduler.modelAliases
	settingsHandler.gatewayLimits = scheduler.gatewayLimits
	listener.Handle(channelSettingsWrite, settingsHandler)
	// W01-8: revocations of model keys reach the model-key door's in-flight
	// registry, which ends the running /v1 requests of a dead key; the
	// backlog of every reconnect sweeps it. Always LISTENed: the sink is
	// installed after Run (SetModelAccessSink) and read per notification.
	listener.Handle(channelModelAccessWrite, &ModelAccessHandler{scheduler: scheduler})
	// Issue #691: the verdict passes of every ctxd of the store.
	listener.Handle(channelVerdictStart, VerdictPassHandler{})
	// W9: forward ctx_project_write (081) to the SSE domain-event hub. Registered
	// ONLY when the hub is wired — a nil hub leaves the channel un-LISTENed, so
	// the 081 notifies are Postgres no-ops (the listener-discard invariant also
	// holds intra-process, not just for an old binary).
	if projectHub != nil {
		listener.Handle(channelProjectWrite, &ProjectNotifyHandler{hub: projectHub})
	}

	return listener
}

// logListenerError is the listener's error log (pgxlisten's LogError). The
// end of the listener's own context is no fault: the scheduler cancels it at
// shutdown (SIGTERM), and pgxlisten reports the interrupted wait for a
// notification ("waiting for notification: context canceled") once more
// before Listen returns — DEBUG, so a normal stop adds no ERROR line to the
// count deploy.sh takes after a deploy (issue #495). Every other error stays
// ERROR: one while the listener runs (a broken connection, a handler that
// failed — a context.Canceled from a handler's own context included), and one
// that is not the cancellation even though the context has ended.
func logListenerError(ctx context.Context, err error) {
	if ctx.Err() != nil && errors.Is(err, ctx.Err()) {
		slog.Debug("listener: stopped with its context", "error", err)
		return
	}
	slog.Error("listener: pgxlisten error", "error", err)
}

// reloadGatewayLimits schedules a reload of the limits registry (the
// context_gateway_limits entity branch and every backlog). Asynchronous like
// the alias registry: the NOTIFY loop serves every channel and never waits
// for a table read (Registry.Trigger coalesces a burst). nil (tests,
// pre-wire) is inert.
func (h *SettingsWriteHandler) reloadGatewayLimits(ctx context.Context) {
	if h.gatewayLimits != nil {
		h.gatewayLimits.Trigger(ctx)
	}
}

// registryEntity triggers the in-memory registry an entity's table feeds —
// the model aliases (W02-03) and the gateway limits (W06-15) — and reports
// whether the entity was one of them (the notification is then handled:
// no settings reload, no tenant invalidation).
func (h *SettingsWriteHandler) registryEntity(ctx context.Context, entity string) bool {
	switch entity {
	case "context_model_aliases":
		if h.modelAliases != nil {
			h.modelAliases.Trigger(ctx)
		}
	case "context_gateway_limits":
		h.reloadGatewayLimits(ctx)
	default:
		return false
	}
	return true
}
