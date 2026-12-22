package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/auth"
	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/config"
	"github.com/GottZ/ctx/internal/dispatch"
	"github.com/GottZ/ctx/internal/failover"
	"github.com/GottZ/ctx/internal/federation"
	"github.com/GottZ/ctx/internal/fedhop"
	"github.com/GottZ/ctx/internal/gatewaylimits"
	"github.com/GottZ/ctx/internal/handler"
	"github.com/GottZ/ctx/internal/keyquota"
	"github.com/GottZ/ctx/internal/llmlog"
	"github.com/GottZ/ctx/internal/llmusage"
	"github.com/GottZ/ctx/internal/modelalias"
	"github.com/GottZ/ctx/internal/oai"
	"github.com/GottZ/ctx/internal/settings"
	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/usageevents"
)

// gatewaySettingsGetter is the settings source of the OpenAI-compatible
// gateway (design/02 §3.3): internal/oai may not import config, so cmd/ctxd
// hands it this getter. Every call takes one snapshot of the live store, so
// the gateway reads each hot gateway.* key per request and a settings write
// applies from the next request on. The keys are global-only — one gateway
// per process — which is why the tenant-less Snapshot is the right read.
// Its consumers are the model groups' gate, door, access log, body cap and
// budget (newModelGateway).
func gatewaySettingsGetter(cfgStore *config.Store) func() oai.Settings {
	return func() oai.Settings {
		return cfgStore.Snapshot().GatewaySettings() //nolint:forbidigo // MT 06 BLIND: gateway.* is global-only (one gateway, one budget per process); the gate runs before any credential, so no tenant exists to resolve.
	}
}

// whoamiModelAPIGetter is the source of the whoami capability model_api
// (design/05 §4.6, W05-01): gateway.enabled, gateway.tenant_self_service and
// the app-key lifetime, rotation grace and expiry warning in whole seconds —
// the data the SPA derives viewModelApi/mintModelKeys from. One snapshot per
// call, so a settings write shows on the next whoami. The peer lifetime is not
// carried (the peer page, W05-14, owns it).
func whoamiModelAPIGetter(cfgStore *config.Store) func() handler.WhoamiModelAPI {
	return func() handler.WhoamiModelAPI {
		c := cfgStore.Snapshot() //nolint:forbidigo // MT 06 BLIND: gateway.enabled and the gateway.* consumer policy are global-only switches over a host-global good (design/01 §4.6) — the same _global read the manage handlers enforce with.
		g := c.Gateway.Consumers
		return handler.WhoamiModelAPI{
			Enabled:               c.Gateway.Enabled,
			SelfService:           g.TenantSelfService,
			KeyMaxLifetimeSeconds: int64(g.KeyMaxLifetimeApp / time.Second),
			RotationGraceSeconds:  int64(g.KeyRotationGrace / time.Second),
			ExpiryWarnSeconds:     int64(g.KeyExpiryWarn / time.Second),
		}
	}
}

// federationMaxDepthGetter is the federation.max_depth source of the
// LoopGuards (F-W8, design/04 §4.6 step 3): one snapshot per call, so the
// hot key applies from the next request on. Global-only like gateway.*: the
// guard runs before any tenant is resolved on /v1, and the depth of a chain
// is a property of the federation topology, not of a tenant.
func federationMaxDepthGetter(cfgStore *config.Store) func() int {
	return func() int {
		return cfgStore.Snapshot().Federation.MaxDepth //nolint:forbidigo // MT 06 BLIND: federation.max_depth is global-only (one federation topology per process); the guard runs before any tenant is resolved.
	}
}

// federationRequirePeerHopGetter is the federation.require_peer_hop source
// of the PeerIngress (F-W12, design/04 §4.6 step 6): one snapshot per call,
// so the hot key applies from the next request on. Global-only like
// federation.max_depth: the stage runs before any tenant is resolved.
func federationRequirePeerHopGetter(cfgStore *config.Store) func() bool {
	return func() bool {
		return cfgStore.Snapshot().Federation.RequirePeerHop //nolint:forbidigo // MT 06 BLIND: federation.require_peer_hop is global-only (one federation topology per process); the PeerIngress runs before any tenant is resolved.
	}
}

// busyFailoverPolicy is the federation.busy_failover source of every chain
// walk's busy rule (F-W10, design/04 §4.4, E-04-12; failover.SetPolicySource
// at boot): one snapshot per busy answer, so the hot key applies from the
// next one on. An unreadable value — V77 keeps it out of a snapshot — reads
// as ctx, the narrowest. Global-only: the policy is the federation topology
// of the process, and a background walk carries no tenant.
func busyFailoverPolicy(cfgStore *config.Store) func() failover.Policy {
	return func() failover.Policy {
		p, _ := failover.ParsePolicy(cfgStore.Snapshot().Federation.BusyFailover) //nolint:forbidigo // MT 06 BLIND: federation.busy_failover is global-only (one federation topology per process); a background walk has no tenant.
		return p
	}
}

// gatewayIngressAssert is the boot half of "no /v1 without its ingress
// protection" (F-W8, design/04 §4.6, §7.2 no. 1): gateway.enabled
// effectively true — from CTX_GATEWAY_ENABLED or a settings override, the
// snapshot does not care which — while the router's federation ingress is
// not registered refuses the boot; since F-W9 registered means the LoopGuard
// and the PeerIngress (fedhop.Ingress). The settings write of the key is the
// other half (handler/settings.go, 409); a psql write is caught here at the
// next start.
//
// The remedy names the layer that set the value: the settings API is not
// reachable while the boot refuses, and an env value does not beat a
// settings row (Fremd-Review FR-2).
func gatewayIngressAssert(c *config.Config, in *fedhop.Ingress) error {
	if !c.Gateway.Enabled || in.Registered() {
		return nil
	}
	src := c.Source("gateway.enabled")
	remedy := "unset CTX_GATEWAY_ENABLED or set it to false"
	if src == "settings" {
		remedy = "remove the settings row (psql: DELETE FROM context_settings WHERE key = 'gateway.enabled'), or — with CTX_GATEWAY_ENABLED unset or false — start once with " +
			settings.EnvDisable + "=1 and DELETE /api/settings/gateway.enabled"
	}
	return fmt.Errorf("gateway.enabled is true (source: %s) but no model group with its federation ingress (LoopGuard and PeerIngress) is mounted — the model API cannot be enabled before its federation ingress is mounted; %s, or run a build that mounts /v1",
		src, remedy)
}

// modelGateway is the process-wide part of the model groups (design/02 §4.2,
// masterplan K23): ONE access log, ONE model-key door, ONE in-flight budget,
// ONE usage batcher, ONE per-consumer meter (W06-10, design/06 §4.2
// "Single-Process-Annahme") and ONE refusal ledger with its flusher
// (W06-12), shared by /v1 and (W02-10) /v2 — so two groups never hold twice
// the door's database share, twice the budget, two rejection windows, two
// ledgers or two buckets per consumer. newRouter builds it and mounts the
// groups from it; main drives its background loops (run,
// startModelGateway) and the ledger's shutdown flush (flushRejections).
type modelGateway struct {
	settings func() oai.Settings
	access   *handler.GatewayAccessLog
	door     *handler.ModelDoor
	usage    *store.ModelKeyUsage
	budget   oai.Budget
	meter    *keyquota.Meter
	// meterClock is the clock meter runs on: time.Now, unless a test handed
	// newModelGateway one.
	meterClock func() time.Time
	// seedRead is the meter's boot seed read (llmusage.SeedConsumers over
	// the pool): run retries it while the meter is not seeded.
	seedRead meterSeedRead
	ledger   *keyquota.Ledger
	flusher  *rejectionFlusher
	// binder and requirePeerHop are the PeerIngress's peer stage (F-W12):
	// the TOFU binding over the pool and the federation.require_peer_hop
	// getter, shared by /v1 and /v2.
	binder         federation.PeerBinder
	requirePeerHop func() bool
	// events records the consumers' usage events (W06-18: first_use from
	// the access log, soft_limit/hard_limit from the meter adapter); ring
	// counts top_consumers_1h for the status (W06-16).
	events *usageevents.Recorder
	ring   *handler.ConsumerRing
	// recorder is the recording stage of /v1 and /v2 (issue #571): one per
	// process, over the process pool (llmlog.Recordings).
	recorder *oai.RecordingStage
}

// usageEventsFlushTimeout bounds the final flush of the usage events at
// shutdown; it runs inside the gateway's stop step (gatewayStopTimeout) and
// is shorter, so the step's own bound holds. Hardcoded like
// meterSeedTimeout: it bounds the process's own write, not a policy.
const usageEventsFlushTimeout = 4 * time.Second

// meterSeedRead reads what the consumers used in the UTC day and month of
// now (llmusage.SeedConsumers).
type meterSeedRead func(ctx context.Context, now time.Time) ([]llmusage.ConsumerUsage, error)

// meterSeedTimeout bounds one boot seed read. Hardcoded on purpose, like the
// quota accountant's refresh timeout: it bounds one statement of the process
// about itself, not anybody's policy.
const meterSeedTimeout = 10 * time.Second

// seedMeterOnce runs one seed read and, when it succeeds, opens meter with
// it. It reports whether the meter is seeded afterwards.
func seedMeterOnce(ctx context.Context, meter *keyquota.Meter, read meterSeedRead) bool {
	if meter.Seeded() {
		return true
	}
	rctx, cancel := context.WithTimeout(ctx, meterSeedTimeout)
	defer cancel()
	now := time.Now()
	rows, err := read(rctx, now)
	if err != nil {
		slog.Warn("gateway: meter boot seed failed, /v1 answers 429 warming until a retry succeeds",
			"error", err, "retry", keyquota.WarmingRetryAfter)
		return false
	}
	seed := meterSeedRows(rows)
	if err := meter.Seed(now, seed); err != nil && !errors.Is(err, keyquota.ErrSeeded) {
		slog.Error("gateway: meter boot seed refused", "error", err)
		return false
	}
	slog.Info("gateway: meter seeded from the usage rollup", "consumer_rows", len(seed))
	return true
}

// seedMeter retries the boot seed every retry until it succeeded or ctx
// ended (design/06 §4.2: fail-closed, Retry mit Backoff 5 s —
// keyquota.WarmingRetryAfter in production).
func seedMeter(ctx context.Context, meter *keyquota.Meter, read meterSeedRead, retry time.Duration) {
	t := time.NewTicker(retry)
	defer t.Stop()
	for !seedMeterOnce(ctx, meter, read) {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// meterSeedRows maps the rollup's rows onto the meter's: the pipeline names
// the op (llmlog.GatewayOp); a row of any other pipeline is dropped.
func meterSeedRows(rows []llmusage.ConsumerUsage) []keyquota.SeedRow {
	out := make([]keyquota.SeedRow, 0, len(rows))
	for _, r := range rows {
		op, ok := keyquota.ParseOp(llmlog.GatewayOp(r.Pipeline))
		if !ok {
			continue
		}
		out = append(out, keyquota.SeedRow{ConsumerID: r.ConsumerID, TenantID: r.TenantID, Op: op,
			DayTokens: r.DayTokens, DayRequests: r.DayCalls, MonthTokens: r.MonthTokens, MonthCostUSD: r.MonthExternalCost})
	}
	return out
}

// newModelGateway wires the gateway over pool and the live config store.
// The door's trusted proxy is CTX_TRUSTED_PROXY as read at boot. The meter
// runs on time.Now; meterClock replaces that clock for a test (#369: a clock
// that stands still makes the meter's time-derived answers exact). Only Go
// code reaches it — no setting or environment variable — and the production
// path (newRouter) passes none.
func newModelGateway(pool *pgxpool.Pool, cfgStore *config.Store, meterClock ...func() time.Time) *modelGateway {
	get := gatewaySettingsGetter(cfgStore)
	usage := store.NewModelKeyUsage(pool)
	now := time.Now
	if len(meterClock) > 0 && meterClock[0] != nil {
		now = meterClock[0]
	}
	// The meter opens with the boot seed of its day and month budgets from
	// the rollup (W06-13): one read right here, before the server serves,
	// so a healthy boot never answers warming; a failed read is retried by
	// run (seedMeter) and /v1 answers 429 warming until it succeeds.
	meter := keyquota.New(now)
	read := func(ctx context.Context, now time.Time) ([]llmusage.ConsumerUsage, error) {
		return llmusage.SeedConsumers(ctx, pool, now)
	}
	seedMeterOnce(context.Background(), meter, read)
	ledger := keyquota.NewLedger(time.Now)
	events := usageevents.NewRecorder(pool, nil)
	ring := handler.NewConsumerRing(nil)
	access := handler.NewGatewayAccessLog(handler.GatewayAccessLogConfig{Settings: get, Ledger: ledger, Events: events, Ring: ring})
	g := &modelGateway{
		events:     events,
		ring:       ring,
		meter:      meter,
		meterClock: now,
		seedRead:   read,
		ledger:     ledger,
		flusher: newRejectionFlusher(ledger, access, func(ctx context.Context, rows []llmusage.RejectionRow) error {
			return llmusage.FlushRejections(ctx, pool, rows)
		}),
		settings: get,
		access:   access,
		door: handler.ModelAuth(handler.ModelAuthConfig{
			Pool: pool, Settings: get, Usage: usage, Reject: renderModelAuthRejection,
			TrustedProxy: strings.TrimSpace(os.Getenv(handler.EnvTrustedProxy)),
		}),
		usage:          usage,
		binder:         auth.PeerBindings{Pool: pool},
		requirePeerHop: federationRequirePeerHopGetter(cfgStore),
		recorder: oai.NewRecordingStage(llmlog.Recordings{Pool: pool}, handler.ConsumerAuthFromContext, get, func() time.Duration {
			return cfgStore.Snapshot().Dispatch.ExternalMaxWait //nolint:forbidigo // MT 06 BLIND: dispatch.external_max_wait is global-only (one dispatcher per process); the recording's wait for room is the wait budget of every consumer alike.
		}),
	}
	g.recorder.SpillsInto(&g.budget)
	return g
}

// group is the modelGroupDeps of one prefix over the shared parts: the gate
// before the door (K4), and as inner stages the strict body cap after the
// door (no cap oracle for an anonymous caller, design/02 §4.2 stage 3) and
// the in-flight budget (stage 5). routes are the group's endpoints.
func (g *modelGateway) group(ingress *fedhop.Ingress, maxDepth func() int, routes []modelRoute) modelGroupDeps {
	return modelGroupDeps{
		access: g.access, gate: oai.EnabledGate(g.settings), door: g.door, recorder: g.recorder, ingress: ingress, maxDepth: maxDepth,
		binder: g.binder, requirePeerHop: g.requirePeerHop, events: g.peerNoter(),
		inner: []func(http.Handler) http.Handler{
			handler.MaxBodySizeStrictWith(func() int64 { return g.settings().MaxRequestBytes }, oai.RefuseRequestTooLarge),
			oai.InflightBudget(&g.budget, g.settings),
		},
		routes: routes,
	}
}

// run drives the gateway's three background loops until ctx ends — the
// rejection flusher (W06-12: the refusal ledger every 10 s, and the access
// log's rejection window with it), the batched last_used_at flush and the
// in-flight registry's worker (W01-8: the liveness checks a NOTIFY or a
// listener reconnect asks for, and the periodic sweep) — and returns once
// the first two have made their final flush (the usage flush is bounded by
// store.ModelKeyUsageFinalFlushTimeout, the ledger's by
// rejectionFlushTimeout) and the worker has stopped.
func (g *modelGateway) run(ctx context.Context) {
	var wg sync.WaitGroup
	wg.Go(func() { g.flusher.run(ctx) })
	wg.Go(func() { g.usage.Run(ctx) })
	wg.Go(func() { g.door.Inflight().Run(ctx) })
	if g.seedRead != nil {
		wg.Go(func() { seedMeter(ctx, g.meter, g.seedRead, keyquota.WarmingRetryAfter) })
	}
	if g.events != nil {
		// The usage events queued by the drained requests land with the
		// other final flushes (W06-18).
		wg.Go(func() {
			<-ctx.Done()
			fctx, cancel := context.WithTimeout(context.Background(), usageEventsFlushTimeout)
			defer cancel()
			if err := g.events.Flush(fctx); err != nil {
				slog.Warn("gateway: usage events not flushed at shutdown", "error", err, "stats", g.events.Stats())
			}
		})
	}
	wg.Wait()
}

// withUsageEvents hands the meter adapter of d the usage-event sink
// (W06-18). A separate step instead of a gatewayDeps parameter: the
// signature stays as it is for the other clusters of RC-D.
func withUsageEvents(d oai.Deps, sink usageevents.Sink) oai.Deps {
	if l, ok := d.Limiter.(meterLimiter); ok {
		l.events = sink
		d.Limiter = l
	}
	return d
}

// peerBoundNoter is the federation.EventNoter of the PeerIngress over the
// usage-event recorder (RC-D S3 adapter C3→C2, RC-D-INDEX §4): a fresh peer
// binding is one peer_bound event of the consumer (W06-18). The recorder
// counts and logs it without dedup; it never blocks the request.
type peerBoundNoter struct{ sink usageevents.Sink }

func (n peerBoundNoter) Note(_ context.Context, kind, consumerID string) {
	n.sink.Note(usageevents.Event{Kind: usageevents.Kind(kind), ConsumerID: consumerID})
}

// peerNoter is the group's EventNoter: nil without a recorder (a gateway
// without usage events notes nothing — a nil interface, not a nil sink).
func (g *modelGateway) peerNoter() federation.EventNoter {
	if g.events == nil {
		return nil
	}
	return peerBoundNoter{sink: g.events}
}

// limitsTiers is handler.UsageLimitTiers over the limits registry (RC-D S3
// adapter C1→C2): the stored server and tenant rows of each consumer × op
// from the registry's current snapshot (gatewaylimits.Snapshot.ConsumerTiers);
// a nil registry answers no rows. Field for field — the names are the columns.
type limitsTiers struct{ reg *gatewaylimits.Registry }

func (l limitsTiers) ConsumerTiers(_ context.Context, ids []string) (map[string]map[keyquota.Op]handler.UsageTierPair, error) {
	src := l.reg.Snapshot().ConsumerTiers(ids)
	out := make(map[string]map[keyquota.Op]handler.UsageTierPair, len(src))
	for c, ops := range src {
		m := make(map[keyquota.Op]handler.UsageTierPair, len(ops))
		for op, p := range ops {
			m[op] = handler.UsageTierPair{Server: usageTier(p.Server), Tenant: usageTier(p.Tenant)}
		}
		out[c] = m
	}
	return out, nil
}

// usageTier is one tier's values in the usage handler's shape (nil = no row).
func usageTier(v *gatewaylimits.Values) *handler.UsageLimitTier {
	if v == nil {
		return nil
	}
	return &handler.UsageLimitTier{RPM: v.RPM, TPM: v.TPM, DailyTokens: v.DailyTokens, MonthlyTokens: v.MonthlyTokens,
		DailyRequests: v.DailyRequests, MaxConcurrency: v.MaxConcurrency, MonthlyCostUSD: v.MonthlyCostUSD, AllowExternal: v.AllowExternal}
}

// usageMeterView is the meter's view for GET /api/usage/consumers
// (handler.UsageMeter): the limits the meter would apply to the consumer's
// op now (meterLimits over the limits rows of W06-15, RC-D S3) and its
// snapshot under them. A nil limits registry resolves to the settings floor.
type usageMeterView struct {
	meter    *keyquota.Meter
	settings func() oai.Settings
	limits   *gatewaylimits.Registry
}

func (v usageMeterView) View(consumerID, tenantID string, op keyquota.Op) (keyquota.Snapshot, keyquota.Limits, bool) {
	sub, lim, _ := meterLimits(v.settings().Meter, v.limits.Snapshot(), &auth.ConsumerAuth{ConsumerID: consumerID, TenantID: tenantID}, string(op))
	snap, ok := v.meter.Snapshot(sub, lim)
	return snap, lim, ok
}

// statusFeed is the status collector's gateway feed (W06-16): the enabled
// flag, the door's counters, the ring, the event counters, the federation
// counters and usage_split_24h over pool.
func (g *modelGateway) statusFeed(pool *pgxpool.Pool) *handler.GatewayFeed {
	return &handler.GatewayFeed{
		Enabled:    func() bool { return g.settings().Enabled },
		DoorStats:  g.door.Stats,
		Ring:       g.ring,
		Events:     g.events.Stats,
		FedHop:     fedhop.CounterSnapshot,
		Federation: federation.CounterSnapshot,
		Split: func(now time.Time) ([]llmusage.SplitRow, error) {
			ctx, cancel := context.WithTimeout(context.Background(), meterSeedTimeout)
			defer cancel()
			return llmusage.ReadSplit24h(ctx, pool, now)
		},
	}
}

// startModelGateway runs g's loops on a context of their own and returns the
// shutdown step that ends them: not the root context, which ends at SIGTERM
// while the HTTP server still drains — the stamps and refusals of the
// drained requests would miss the final flush (W01-3 F-7). The step cancels,
// waits for the final flushes and gives up after gatewayStopTimeout (a WARN;
// the loops then finish on their own, the budget stays bounded). When the
// loops end within the bound, stamps the final usage flush could not write
// in its window — their key rows stayed locked, or the database failed —
// are counted at WARN (#124).
func startModelGateway(g *modelGateway) func() {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		g.run(ctx)
		close(done)
	}()
	return func() {
		cancel()
		begin := time.Now()
		t := time.NewTimer(gatewayStopTimeout)
		defer t.Stop()
		select {
		case <-done:
			if n := g.usage.Pending(); n > 0 {
				slog.Warn("gateway: last_used_at stamps of model keys left unwritten at shutdown",
					"stamps", n, "window", store.ModelKeyUsageFinalFlushTimeout, "elapsed", time.Since(begin).Round(time.Millisecond))
				return
			}
			slog.Info("gateway: usage stamps and rejection counts flushed at shutdown", "elapsed", time.Since(begin).Round(time.Millisecond))
		case <-t.C:
			slog.Warn("gateway: final flush incomplete at shutdown, pending last_used_at stamps may be lost", "timeout", gatewayStopTimeout)
		}
	}
}

// gatewayDeps are the request-time dependencies of the gateway handlers
// (oai.Deps): the door's consumer from the context, the knowledge-credential
// probe, the process's alias registry, and the two grant reads over pool —
// the store primitives of W01-9, adapted here because internal/oai may not
// import internal/store (depguard oai-isolation). The inference routes
// (W02-07) add the gateway settings, the backend pool, the tenant quota
// gate (K17), the federation half of the chain build (F-W9: internal/oai
// cannot import internal/federation, which imports it), the tenant overlay
// of RequiredSensitivity (K30), the llmlog writer, the dispatcher's wait
// budget and Retry-After steps, the planner (A03-W8), the lifecycle context
// (D7) and the limiter over the process's meter (W06-10, meterLimiter). A
// key that stops authenticating ends its running requests through the
// door's in-flight registry (W01-8, K22), not through a route dependency. A nil
// meter leaves the limiter nil, and the chat route then answers 503
// service_unavailable (L11: never served without it).
func gatewayDeps(lifecycle context.Context, pool *pgxpool.Pool, cfgStore *config.Store, aliases *modelalias.Registry,
	backendPool *backends.Pool, quota *backends.QuotaAccountant, dispatcher *dispatch.Dispatcher, meter *keyquota.Meter,
	limits *gatewaylimits.Registry) oai.Deps {
	settings := gatewaySettingsGetter(cfgStore)
	d := oai.Deps{
		Consumer:      handler.ConsumerAuthFromContext,
		KnowledgeAuth: func(ctx context.Context) bool { return handler.AuthResultFromContext(ctx) != nil },
		Aliases:       aliases,
		GrantIDs: func(ctx context.Context, consumerID string) ([]string, error) {
			return store.ConsumerGrantIDs(ctx, pool, consumerID)
		},
		HasGrant: func(ctx context.Context, consumerID, aliasID string) (bool, error) {
			return store.ConsumerGrantsAlias(ctx, pool, consumerID, aliasID)
		},
		Settings:   settings,
		Pool:       backendPool,
		Federation: chainFederation(backendPool),
		TenantSensitivity: func(ctx context.Context) backends.Sensitivity {
			return cfgStore.SnapshotForRequest(ctx).Pool.DefaultQuerySensitivity
		},
		Record: func(row llmlog.GatewayRow) { llmlog.RecordGateway(pool, row) },
		MaxWait: func() time.Duration {
			return cfgStore.Snapshot().Dispatch.ExternalMaxWait //nolint:forbidigo // MT 06 BLIND: dispatch.external_max_wait is global-only (one dispatcher per process); the write deadline at entry covers the wait budget of every consumer alike.
		},
		Lifecycle: lifecycle,
	}
	if quota != nil {
		d.Quota = quota
	}
	if dispatcher != nil {
		d.RetryAfterSteps = dispatcher.ExternalRetryAfterSteps
		d.Planner = handler.NewV1Admission(handler.V1AdmissionConfig{Dispatch: dispatcher, Settings: settings})
	}
	if meter != nil {
		d.Limiter = meterLimiter{meter: meter, settings: settings, limits: limits}
		d.Egress = meterLimiter{meter: meter, settings: settings, limits: limits}
	}
	return d
}

// rejectionFlushInterval is the cadence of the rejection flusher (design/06
// §4.2 "alle 10 s, hardcoded-legitim: Telemetrie, nicht Enforcement"): it
// decides how fresh the refusal ledger's table and the throttled refusal
// line are, never whether a request is refused — a constant, not a setting.
const rejectionFlushInterval = 10 * time.Second

// rejectionFlusher is the one writer of context_llm_rejections_hourly
// (design/06 §4.2 "Rejection-Flusher", W06-12): it drains the process's
// refusal ledger every rejectionFlushInterval and once at shutdown, writes
// the counts in one statement (llmusage.FlushRejections), and feeds the same
// counts into the access log's rejection window, whose lines it writes when
// a window is due — one goroutine for the table and the log line (no second
// window). A failed write keeps the counts in retry for the next flush
// (capped, keyquota.Ledger.Restore); the window has counted them already, so
// a retry never counts a refusal twice in the log.
type rejectionFlusher struct {
	ledger *keyquota.Ledger
	access *handler.GatewayAccessLog
	write  func(context.Context, []llmusage.RejectionRow) error

	mu      sync.Mutex // one flush at a time: the ticks and the shutdown step
	retry   *keyquota.Ledger
	dropped uint64 // ledger.Dropped() at the last report

	tickMu     sync.Mutex
	tickCancel context.CancelFunc // the running tick's write, cancelled by final
}

func newRejectionFlusher(ledger *keyquota.Ledger, access *handler.GatewayAccessLog, write func(context.Context, []llmusage.RejectionRow) error) *rejectionFlusher {
	return &rejectionFlusher{ledger: ledger, access: access, write: write, retry: keyquota.NewLedger(time.Now)}
}

// run flushes every rejectionFlushInterval until ctx ends, then makes the
// final flush.
func (f *rejectionFlusher) run(ctx context.Context) {
	t := time.NewTicker(rejectionFlushInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			f.final()
			return
		case <-t.C:
			f.tick(ctx)
		}
	}
}

// tick is one periodic flush, bounded by rejectionFlushTimeout and
// cancellable by final: a tick stuck on a slow database must not hold the
// shutdown step for a second timeout (Fremd-Review F-3) — its batch goes to
// retry, and final writes it.
func (f *rejectionFlusher) tick(ctx context.Context) {
	tctx, cancel := context.WithTimeout(ctx, rejectionFlushTimeout)
	defer cancel()
	f.tickMu.Lock()
	f.tickCancel = cancel
	f.tickMu.Unlock()
	f.flush(tctx)
	f.tickMu.Lock()
	f.tickCancel = nil
	f.tickMu.Unlock()
	f.access.FlushDue()
}

// final is the shutdown flush: it cancels a running tick, then flushes the
// ledger (bounded by rejectionFlushTimeout, on a context of its own — the
// cancelled one cannot carry it) and writes the window's last lines.
func (f *rejectionFlusher) final() {
	f.tickMu.Lock()
	if f.tickCancel != nil {
		f.tickCancel()
	}
	f.tickMu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), rejectionFlushTimeout)
	defer cancel()
	f.flush(ctx)
	f.access.Flush()
}

// flush drains the ledger into the window and, with whatever a failed flush
// left in retry, into the table.
func (f *rejectionFlusher) flush(ctx context.Context) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fresh := f.ledger.Drain()
	f.access.CountRejections(fresh)
	batch := append(f.retry.Drain(), fresh...)
	if len(batch) > 0 {
		switch err := f.write(ctx, rejectionRows(batch)); {
		case err == nil:
		case permanentFlushError(err):
			// The database refused the batch itself (a value, a constraint):
			// a retry would fail the same way and take every fresh count
			// with it (Fremd-Review F-4) — the batch is dropped.
			slog.Error("gateway: the database refused the refusal ledger batch, its counts are dropped",
				"error", err, "cells", len(batch))
		default:
			lost := f.retry.Restore(batch)
			slog.Warn("gateway: refusal ledger flush failed, the counts wait for the next flush",
				"error", err, "cells", len(batch), "lost_refusals", lost)
		}
	}
	if d := f.ledger.Dropped(); d != f.dropped {
		f.dropped = d
		slog.Error("gateway: refusals with a reason outside the ledger vocabulary or a consumer that is no UUID were not counted (a hook defect)",
			"dropped_total", d)
	}
}

// permanentFlushError reports a refusal of the batch by the database that a
// retry cannot heal: SQLSTATE class 21 (cardinality), 22 (data exception),
// 23 (integrity constraint). A connection or timeout error is transient.
func permanentFlushError(err error) bool {
	var pe *pgconn.PgError
	if !errors.As(err, &pe) || len(pe.Code) < 2 {
		return false
	}
	switch pe.Code[:2] {
	case "21", "22", "23":
		return true
	}
	return false
}

// rejectionRows adapts drained ledger cells to the flush rows (internal/
// llmusage is a leaf and does not know keyquota).
func rejectionRows(deltas []keyquota.RejectionDelta) []llmusage.RejectionRow {
	out := make([]llmusage.RejectionRow, 0, len(deltas))
	for _, d := range deltas {
		out = append(out, llmusage.RejectionRow{
			Bucket: d.Bucket, ConsumerID: d.ConsumerID, Op: d.Op, Alias: d.Alias, Class: d.Class, Target: d.Target,
			Reason: d.Reason, Detail: d.Detail, N: d.N, WaitMsSum: d.WaitMsSum, WaitN: d.WaitN,
		})
	}
	return out
}

// flushRejections is the shutdown step "ledger flush" (design/06 §4.2
// Shutdown-Reihenfolge step 3): after srv.Shutdown no request can be
// refused any more, so the final flush carries every refusal of the drained
// requests. Bounded by rejectionFlushTimeout; the flusher's own final flush
// when the loops stop finds the ledger empty then.
// forceSettle is the meter's shutdown step (W06-13, design/06 §4.2 step 2):
// keyquota.Meter.ForceSettleAll bounded by forceSettleTimeout — every
// reservation still open ends once with its estimate, and its route's row
// writer queues the row the first llmlog settle lands.
func (g *modelGateway) forceSettle() {
	ctx, cancel := context.WithTimeout(context.Background(), forceSettleTimeout)
	defer cancel()
	begin := time.Now()
	n := g.meter.ForceSettleAll(ctx)
	slog.Info("gateway: open meter reservations settled with their estimate at shutdown", "reservations", n,
		"elapsed", time.Since(begin).Round(time.Millisecond))
}

func (g *modelGateway) flushRejections() {
	begin := time.Now()
	g.flusher.final()
	slog.Info("gateway: refusal ledger flushed at shutdown", "elapsed", time.Since(begin).Round(time.Millisecond))
}

// meterLimiter adapts the per-consumer meter to the Limiter hook of the
// /v1 routes (W06-10, lead decision 2: internal/keyquota stays a leaf, the
// adapter lives here like chainFederation). Per request it reads the meter
// limits from one settings snapshot (hot keys), resolves the lane with the
// planner's own rule (handler.ResolveLane over the consumer, the inbound
// federation state and service_tier — lead decision O-10-3 (a): one lane
// logic, the meter stays before Plan) and maps the meter's decision onto the
// oai refusal vocabulary.
type meterLimiter struct {
	meter    *keyquota.Meter
	settings func() oai.Settings
	// limits are the rows of context_gateway_limits (wave W06-15): read once
	// per call, so a row written or reloaded applies from the next request
	// on and a running request keeps the limits it was admitted under. nil
	// = no rows, the settings floor for every consumer.
	limits *gatewaylimits.Registry
	// events receives the usage events of the meter's answers (W06-18,
	// RC-D cluster C2): one soft_limit note per Decision.Warnings entry of
	// an admission, one hard_limit note per budget refusal
	// (Reason.Quota()); the usageevents.Recorder dedupes per consumer × op
	// × dimension × level × window. nil = no events.
	events usageevents.Sink
}

// meterLimits are the meter limits of op for ca from one settings snapshot s
// and one limits snapshot snap: the subject (lane only for an admission) and
// the minute, L1, budget and envelope limits as the limits rows resolve them
// over the settings floor (wave W06-15, gatewaylimits.Snapshot.Resolve;
// design/06 §4.3) — consumer row, tenant row, instance row, settings.
func meterLimits(s oai.MeterSettings, snap *gatewaylimits.Snapshot, ca *auth.ConsumerAuth, opName string) (keyquota.Subject, keyquota.Limits, gatewaylimits.Effective) {
	op, _ := keyquota.ParseOp(opName) // an unknown op stays "" and is refused as invalid
	var consumer, tenant string       // a nil consumer stays empty and is refused as invalid
	if ca != nil {
		consumer, tenant = ca.ConsumerID, ca.TenantID
	}
	eff := snap.Resolve(consumer, tenant, op, meterDefaults(s, op))
	return keyquota.Subject{ConsumerID: consumer, TenantID: tenant, Op: op},
		keyquota.Limits{RPM: eff.RPM, TPM: eff.TPM, CompletionReserve: s.TPMReserve, XUReserve: s.XUReserveRatio, Concurrency: eff.Concurrency,
			Consumer: eff.Consumer, Tenant: eff.Tenant, Instance: eff.Instance, SoftRatio: s.SoftRatio},
		eff
}

// meterDefaults is the settings floor of op from one settings snapshot s
// (the gateway.* keys of W06-10 … W06-14 and the V48 cap). An unknown op
// has no floor: its zero limits are refused as invalid by the meter.
func meterDefaults(s oai.MeterSettings, op keyquota.Op) gatewaylimits.Defaults {
	var lim oai.OpLimits
	switch op {
	case keyquota.OpChat:
		lim = s.Chat
	case keyquota.OpEmbed:
		lim = s.Embed
	case keyquota.OpRerank:
		lim = s.Rerank
	}
	return gatewaylimits.Defaults{RPM: lim.RPM, TPM: lim.TPM, Concurrency: s.Concurrency, DailyTokens: lim.DailyTokens,
		MonthlyTokens: s.MonthlyTokens, DailyRequests: s.DailyRequests, MonthlyCostUSD: s.MonthlyCostUSD,
		AllowExternal: s.AllowExternal, TenantEnvelopeFactor: s.TenantEnvelopeFactor, InstanceEnvelopeFactor: s.InstanceEnvelopeFactor,
		ConcurrencyCap: s.ConcurrencyCap}
}

// Egress is the consumer's egress policy for op (W06-14, oai.EgressSource):
// the permissions as the limits rows resolve them over
// gateway.consumer_allow_external_default (hot; allow_external,
// allow_unmetered_external — W06-15), whether the consumer's or
// its tenant envelope's monthly cost budget is used up, and — for every op
// but chat, whose route is the only one that adds the provider-reported cost
// to the meter — that the cost is untracked, so a cost-reporting row counts
// as unmetered there (Fremd-Review 1 L-6).
func (l meterLimiter) Egress(_ context.Context, ca *auth.ConsumerAuth, op string) backends.EgressPolicy {
	s := l.settings().Meter
	sub, lim, eff := meterLimits(s, l.limits.Snapshot(), ca, op)
	return backends.EgressPolicy{AllowExternal: eff.AllowExternal, AllowUnmetered: eff.AllowUnmetered,
		CostExhausted: l.meter.CostExhausted(sub, lim), CostUntracked: sub.Op != keyquota.OpChat}
}

func (l meterLimiter) Admit(ctx context.Context, ca *auth.ConsumerAuth, _ modelalias.Alias, est oai.Estimate) (oai.LimitReservation, *oai.LimitRefusal) {
	s := l.settings().Meter
	sub, limits, lim := meterLimits(s, l.limits.Snapshot(), ca, est.Op)
	if handler.RequestLane(ctx, ca, est.ServiceTier) != handler.LaneUrgent {
		sub.Lane = keyquota.LaneBulk
	}
	res, d := l.meter.Admit(sub, limits,
		keyquota.Estimate{PromptRunes: est.PromptRunes, MaxCompletion: est.MaxTokens, ClientMax: est.ClientMaxTokens, InputRunes: est.InputRunes})
	// The meter's refusal in the refusal ledger (design/06 §4.1 steps 7–9,
	// W06-12): its reason and detail are the meter's (Decision.LedgerReason;
	// an invalid subject declares nothing), the declaration goes on the
	// request's record, which this adapter holds and the leaf does not.
	reason, detail := d.LedgerReason()
	oai.NoteRejection(ctx, reason, detail)
	l.noteUsage(sub, d)
	switch {
	case d.Allowed:
		return meterReservation{Reservation: res, rec: oai.AccessRecordFrom(ctx)}, nil
	case d.Reason.Quota():
		// A day or month budget (W06-13): 429 insufficient_quota, not
		// retryable, Retry-After until the window resets (design/06 §4.4).
		return nil, &oai.LimitRefusal{Code: oai.CodeInsufficientQuota, Message: d.Message, RetryAfter: d.RetryAfter, ShouldRetry: false}
	case d.Reason == keyquota.ReasonInvalid:
		slog.Error("gateway: the meter refused an invalid subject (wiring defect)", "op", est.Op,
			"consumer", sub.ConsumerID != "", "tenant", sub.TenantID != "", "rpm", lim.RPM, "tpm", lim.TPM, "concurrency", lim.Concurrency)
		return nil, &oai.LimitRefusal{Code: oai.CodeInternalError, Message: d.Message, ShouldRetry: false}
	case d.Reason == keyquota.ReasonConcurrency:
		// L1 (W06-11): 429 concurrency_limit_exceeded, Retry-After 1 s, the
		// honest lower bound (design/06 §4.4).
		return nil, &oai.LimitRefusal{Code: oai.CodeConcurrencyLimitExceeded, Message: d.Message, RetryAfter: d.RetryAfter, ShouldRetry: d.Retryable}
	}
	// rate_requests, rate_tokens and warming: 429 rate_limit_exceeded with
	// the exact Retry-After (design/06 §4.4).
	return nil, &oai.LimitRefusal{Code: oai.CodeRateLimitExceeded, Message: d.Message, RetryAfter: d.RetryAfter, ShouldRetry: d.Retryable}
}

// noteUsage hands the meter's answer to the usage events (W06-18): every
// warning of an admission is a soft_limit, the exceeded dimension of a
// budget refusal a hard_limit. The sink dedupes per consumer × op ×
// dimension × level × window and never blocks.
func (l meterLimiter) noteUsage(sub keyquota.Subject, d keyquota.Decision) {
	if l.events == nil {
		return
	}
	note := func(kind usageevents.Kind, w keyquota.Warning) {
		l.events.Note(usageevents.Event{Kind: kind, ConsumerID: sub.ConsumerID, TenantID: sub.TenantID, Op: string(sub.Op),
			Dimension: string(w.Dimension), Level: string(w.Level), WindowStart: w.WindowStart, Used: w.Used, Limit: w.Limit})
	}
	for _, w := range d.Warnings {
		note(usageevents.KindSoftLimit, w)
	}
	if d.Exceeded != nil && d.Reason.Quota() {
		note(usageevents.KindHardLimit, *d.Exceeded)
	}
}

// meterReservation is a meter reservation as the route holds it: the usage
// of the wire arrives as dispatch.Usage. Keep, Abort and Headers are the
// meter's; Reject also hands the vain queue wait to the request's record —
// the admission writer declared the L2 refusal there (W06-12).
type meterReservation struct {
	*keyquota.Reservation
	rec *oai.AccessRecord
}

// Reject ends the reservation of a request the dispatcher refused (the
// meter's Reject: the charge goes back, the slot is free) and sets the
// refusal's queue wait for the ledger (wait_ms_sum, wait_n; B-06-25).
func (r meterReservation) Reject(reason string, waited time.Duration) {
	r.Reservation.Reject(reason, waited)
	r.rec.NoteRejectionWait(waited)
}

func (r meterReservation) Settle(u dispatch.Usage) {
	r.Reservation.Settle(keyquota.Usage{PromptTokens: u.PromptTokens, CompletionTokens: u.CompletionTokens})
}

// OnForcedSettle registers the route's row writer for the shutdown's forced
// settle (W06-13): the meter's estimate arrives as dispatch.Usage.
// AddStreamed and Forced are the meter's.
func (r meterReservation) OnForcedSettle(fn func(dispatch.Usage)) {
	r.Reservation.OnForcedSettle(func(u keyquota.Usage) {
		fn(dispatch.Usage{PromptTokens: u.PromptTokens, CompletionTokens: u.CompletionTokens})
	})
}

// The production reservation carries the forced-settle and the cost half (a
// route skips them for a reservation without them).
var (
	_ oai.ForcedSettler = meterReservation{}
	_ oai.CostAdder     = meterReservation{}
)

// chainFederation binds the federation half of the chain build (F-W9
// handover, lead decision W02-07 no. 1): the floor is the PeerIngress's
// policy, the scan runs over the body, and the filter gets the request's
// inbound hop state, the policy with the EFFECTIVE requirement (F2-7 — the
// empty-chain error then names what the chain was built for) and one
// learned-instance snapshot per request.
func chainFederation(backendPool *backends.Pool) oai.Federation {
	return oai.Federation{
		Floor: func(ctx context.Context) backends.Sensitivity { return federation.PolicyFrom(ctx).Required },
		Scan:  federation.ScanRaise,
		Filter: func(ctx context.Context, chain []backends.Backend, required backends.Sensitivity) ([]backends.Backend, error) {
			pol := federation.PolicyFrom(ctx)
			pol.Required = required
			return federation.FilterChain(chain, fedhop.InboundFrom(ctx), pol, backendPool.LearnedInstances())
		},
	}
}

// v1Routes are the endpoints of the /v1 group (design/02 §4.2 route
// table); the inference waves (W02-07ff.) add theirs here. The model route
// is a wildcard: alias names may contain "/" (§3.1). No route is a
// WithScheduler mount: a /v1 request never raises the herald (design/02
// §4.11.4, B11).
func v1Routes(d oai.Deps) []modelRoute {
	return []modelRoute{
		{http.MethodGet, "/models", oai.ListModels(d)},
		{http.MethodGet, "/models/*", oai.GetModel(d)},
		{http.MethodPost, "/chat/completions", oai.ChatCompletions(d)},
		{http.MethodPost, "/embeddings", oai.Embeddings(d)},
		{http.MethodPost, "/rerank", oai.Rerank(d, oai.RerankJina)},
	}
}

// v2Routes are the endpoints of the /v2 group (W02-10, design/02 §4.2 route
// table): the Cohere-v2 form of rerank only — the same handler as /v1/rerank
// in the other dialect (return_documents defaults to false). Everything else
// under /v2 is the group's catch-all, behind the same gate and door as /v1.
func v2Routes(d oai.Deps) []modelRoute {
	return []modelRoute{
		{http.MethodPost, "/rerank", oai.Rerank(d, oai.RerankCohere)},
	}
}

// doorMessages are the texts of the door's refusals other than the 401 —
// fixed per code, nothing of the request in them.
var doorMessages = map[string]string{
	oai.CodeRateLimitExceeded:  "Too many failed authentication attempts; retry later.",
	oai.CodeProxyMisconfigured: "The server cannot determine the client address; the operator must configure the trusted proxy.",
	oai.CodeAuthOverloaded:     "Authentication is temporarily overloaded; retry shortly.",
	oai.CodeAuthUnavailable:    "Authentication is temporarily unavailable; retry shortly.",
	oai.CodeInternalError:      "The server could not complete the request.",
}

// renderModelAuthRejection is the door's renderer (ModelAuthConfig.Reject,
// the W01-6 contract): the 401 through oai.WriteInvalidAPIKey — its
// WWW-Authenticate: Bearer realm="ctx" replaces the door's bare Bearer (lead
// decision W02-05; design/02 §4.10.2) — every other refusal through
// oai.WriteCode with the door's x-should-retry. The Retry-After the door set
// stays.
func renderModelAuthRejection(w http.ResponseWriter, _ *http.Request, rej handler.ModelAuthRejection) {
	if rej.Status == http.StatusUnauthorized {
		oai.WriteInvalidAPIKey(w)
		return
	}
	msg, ok := doorMessages[rej.Code]
	if !ok {
		msg = doorMessages[oai.CodeInternalError]
	}
	oai.WriteCode(w, rej.Code, msg, rej.ShouldRetry)
}
