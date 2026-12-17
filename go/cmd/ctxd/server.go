package main

import (
	"context"
	"net/http"
	"time"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/blocktype"
	"github.com/GottZ/ctx/internal/camo"
	"github.com/GottZ/ctx/internal/config"
	"github.com/GottZ/ctx/internal/dispatch"
	"github.com/GottZ/ctx/internal/events"
	"github.com/GottZ/ctx/internal/fedhop"
	"github.com/GottZ/ctx/internal/forge"
	"github.com/GottZ/ctx/internal/handler"
	"github.com/GottZ/ctx/internal/ingest"
	"github.com/GottZ/ctx/internal/packfmt"
	"github.com/GottZ/ctx/internal/settings"
	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/web"
	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	// DefaultMaxBodySize is the default body size limit for all endpoints (1 MB).
	DefaultMaxBodySize = 1 << 20 // 1 MB
	// IngestMaxBodySize is the body size limit for /api/ingest (10 MB for bulk
	// chunks). It is the constant `ctx ingest` cuts its batches by.
	IngestMaxBodySize = ingest.MaxRequestBytes // 10 MB
	// BlobMaxBodySize is the body size limit for blob-store (75 MB: 50MB binary + base64 overhead).
	BlobMaxBodySize = 75 << 20 // 75 MB
	// PackImportMaxBodySize is the body size limit for /api/pack/import/*
	// (10 MB, the same shared constant as the CLI's window cap,
	// packfmt.MaxImportBodyBytes). A count window of 100 × 50 KB is not a byte
	// promise: JSON escaping can exceed this cap, so the CLI cuts windows by
	// encoded body bytes and sends the resulting window count to begin.
	PackImportMaxBodySize = packfmt.MaxImportBodyBytes
)

// NewRouter creates the chi router with all routes and middleware. cfgStore
// is the runtime-config snapshot store: every config-consuming handler reads
// one snapshot per request from it (F1-W4–W7) — no handler holds a boot copy,
// so a config replace is live from the next request on. dispatcher is the ONE
// process-wide dispatch admission layer (MW3, I-D1) feeding the query
// pipeline, the daily-synthesis trigger and the backend chat probe.
func NewRouter(ctx context.Context, pool *pgxpool.Pool, cfgStore *config.Store, scheduler *events.Scheduler, backendPool *backends.Pool, blocktypeReg *blocktype.Registry, projectHub *events.ProjectHub, dispatcher *dispatch.Dispatcher) *chi.Mux {
	r, _, _ := newRouter(ctx, pool, cfgStore, scheduler, backendPool, blocktypeReg, projectHub, dispatcher)
	return r
}

// newRouter is NewRouter plus the router's federation-ingress registration
// (F-W8, design/04 §4.6) and its model gateway (W02-05). The ingress is a
// value of THIS router — the model groups mark it when they mount
// (mountModelGroup), its settings handler and main's boot assert read it;
// per router, so two routers in one test process never see each other's
// registration. The gateway carries the background loops main runs
// (startModelGateway).
func newRouter(ctx context.Context, pool *pgxpool.Pool, cfgStore *config.Store, scheduler *events.Scheduler, backendPool *backends.Pool, blocktypeReg *blocktype.Registry, projectHub *events.ProjectHub, dispatcher *dispatch.Dispatcher) (*chi.Mux, *fedhop.Ingress, *modelGateway) {
	return buildRouter(ctx, pool, cfgStore, scheduler, backendPool, blocktypeReg, projectHub, dispatcher, nil)
}

// buildRouter is newRouter with the model groups' route seam (K-02-2):
// wrapRoutes, when non-nil, replaces each group's route table (/v1's, then
// /v2's; the patterns are relative to the prefix) before the mount — the
// door census (v1door) puts its probe behind every real route this way.
// meterClock goes to newModelGateway (a test's clock for the meter).
// Production passes nil and no clock.
func buildRouter(ctx context.Context, pool *pgxpool.Pool, cfgStore *config.Store, scheduler *events.Scheduler, backendPool *backends.Pool, blocktypeReg *blocktype.Registry, projectHub *events.ProjectHub, dispatcher *dispatch.Dispatcher, wrapRoutes func([]modelRoute) []modelRoute, meterClock ...func() time.Time) (*chi.Mux, *fedhop.Ingress, *modelGateway) {
	r := chi.NewRouter()
	ingress := &fedhop.Ingress{}
	// F-W8 (design/04 §4.6, masterplan K14): the federation loop and depth
	// guard of the knowledge groups — directly after Auth (an anonymous probe
	// gets 401, never an instance oracle), before the body cap and every
	// handler, in the house envelope. The model groups carry their own in
	// the OpenAI envelope (mountModelGroup).
	loopGuard := handler.LoopGuard(handler.LoopGuardConfig{MaxDepth: federationMaxDepthGetter(cfgStore)})

	// MT 06-C5: wire the request→tenant-scope hook so SnapshotForRequest can
	// derive the caller's tenant from the auth result. This is the cycle-free
	// seam — config cannot import handler, so the handler wrapper is injected
	// here, where main already holds both packages. Set before any route is
	// mounted (and well before the server serves a request), so the
	// unsynchronized write in config rides the boot happens-before, exactly as
	// SetOverlay (main.go) does. Inert until a tenant has settings rows.
	config.SetRequestScopeHook(handler.RequestTenantScope)

	// WF T12: the block-type registry resolves per-tenant overlays off the SAME
	// request-scope seam — SnapshotForRequest derives the caller's tenant from
	// the auth result (never a caller argument, §5.4). blocktype cannot import
	// handler (cycle), so main injects the identical cycle-free wrapper here.
	// Inert until a tenant has its own context_block_types rows (buildTenantSet
	// then inherits the base pointer byte-for-byte — default-tenant equivalence).
	blocktype.SetRequestScopeHook(handler.RequestTenantScope)

	// Global middleware. F-W2 (design/04 §4.2): the instance identity first —
	// it only puts the identity into the request context (ctx's own: the boot
	// default unless the caller's ctx carries another, as two routers in one
	// test process do), so every handler and every outgoing call below reads
	// the identity of the router that serves it.
	r.Use(fedhop.IdentityMiddleware(fedhop.IdentityFrom(ctx)))
	r.Use(handler.SecurityHeaders)
	r.Use(handler.RequestID)
	r.Use(handler.Logger)
	r.Use(handler.Recovery)

	// Health check (no auth, no body). blocktypeReg feeds the
	// blocktype_registry degradation field (WF T3, design 01 §4.3).
	h := handler.NewHealthHandler(pool, cfgStore, backendPool, blocktypeReg)
	r.Get("/health", h.Health)

	// OAuth 2.1 endpoints for MCP remote auth (no auth middleware — these ARE the auth flow).
	oauthH := handler.NewOAuthHandler(pool)
	r.Get("/.well-known/oauth-authorization-server", oauthH.Metadata)
	r.Get("/.well-known/oauth-protected-resource", oauthH.ProtectedResource)
	// RFC 9728 §3.1 path-insertion form for the /mcp resource (S5/W03-5) —
	// clients derive this spelling from the resource URL <issuer>/mcp.
	r.Get("/.well-known/oauth-protected-resource/mcp", oauthH.ProtectedResource)
	// Issue #519: the NUL guard fronts every route that reads a value it
	// passes to the database (handler.RefuseNUL, nul_guard.go) — here in the
	// OAuth error envelope, reading no further than the flow's body cap.
	r.With(handler.RefuseNULOAuth(handler.NULBodyForm, handler.AuthFlowBodyCap, "invalid_request")).
		HandleFunc("/authorize", oauthH.Authorize) // GET = form, POST = submit
	r.With(handler.RefuseNULOAuth(handler.NULBodyForm, handler.AuthFlowBodyCap, "invalid_request")).
		Post("/token", oauthH.Token)
	// RFC 7591 DCR (02-W4a). Always mounted; the handler gates per request
	// on CTX_OAUTH_DCR_MODE (off → 404, admin → server-admin key, open →
	// unauthenticated) — auth lives IN the handler, not in middleware,
	// because the mode decides whether auth applies at all.
	r.With(handler.RefuseNULOAuth(handler.NULBodyJSON, handler.AuthFlowBodyCap, "invalid_client_metadata")).
		Post("/register", oauthH.Register)
	// The mode is read per request; this is the one boot line that says
	// open registration is on (§F-§6).
	handler.WarnIfOpenDCR()

	// External-login consumer routes (OAuth L5, design 04 §4.2/§4.3) — public
	// like the OAuth server endpoints above (these ARE the auth flow). The
	// fail-closed provider allowlist, per-IP rate limit (F7) and the
	// ssrfguard-hardened upstream client live inside the handler. The SPA
	// reserves the /auth prefix (index.ts RESERVED_SERVER_PREFIXES).
	ssoH := handler.NewSSOHandler(pool)
	r.With(handler.RefuseNUL(handler.NULBodyNone, 0)).Get("/auth/login/{provider}", ssoH.HandleLogin)
	r.With(handler.RefuseNUL(handler.NULBodyNone, 0)).Get("/auth/callback/{provider}", ssoH.HandleCallback)

	// Web-session lifecycle (OAuth R3, design 05 §4.3) — public like the SSO
	// routes above (they ARE the auth flow; login presents a credential, the
	// other two act only on httpOnly cookies). POST /auth/login coexists with
	// the GET /auth/login/{provider} SSO entry (different method + path shape).
	sessH := handler.NewSessionHandler(pool)
	r.With(handler.RefuseNUL(handler.NULBodyJSON, handler.AuthFlowBodyCap)).Post("/auth/login", sessH.HandleLogin)
	r.With(handler.RefuseNUL(handler.NULBodyNone, 0)).Post("/auth/refresh", sessH.HandleRefresh)
	r.With(handler.RefuseNUL(handler.NULBodyNone, 0)).Post("/auth/logout", sessH.HandleLogout)

	// Per-tenant quota accountant (T36, 04-W4): one process-wide instance, a
	// lock-free TTL-cached per-tenant cost/call rollup feeding the synthesis,
	// web-chat and query embed/rerank gates. 30s TTL (§6.2) — the cost SUM over
	// the 1M+ llm_log hypertable is never run per request.
	quota := backends.NewQuotaAccountant(pool, 30*time.Second)

	// All authenticated routes in a single group with Auth middleware as first defense line.
	queryHandler := handler.NewQueryHandler(pool, cfgStore, backendPool, quota, blocktypeReg, dispatcher)
	storeH := handler.NewStoreHandler(pool, cfgStore, blocktypeReg)
	searchH := handler.NewSearchHandler(pool, cfgStore, blocktypeReg)
	recentH := handler.NewRecentHandler(pool, cfgStore, blocktypeReg)
	graphH := handler.NewGraphHandler(pool, cfgStore, blocktypeReg)
	// W05.5: the ego cache arm reads the snapshot through the scheduler's state
	// gate (Fresh only, design/05 §4.6). Wiring it does NOT switch anything on —
	// graph_cache.serve_ego defaults to false, so the handler keeps offering the
	// SQL path until the flag is flipped.
	graphH.SetGraphCache(scheduler)
	// W05.7: same state gate for the GraphExpand arm of the query path, behind
	// its own flag graph_cache.serve_expand (also default false).
	queryHandler.SetGraphCache(scheduler)
	// C4 (Cluster-Topic-Map, design/03 §4.7): the cluster stage's freshness seam.
	// Wiring it switches nothing on — cluster.enabled defaults to false. Leaving
	// it unwired would not switch anything on either: an unwired seam makes the
	// stage a no-op, never "infinitely fresh".
	queryHandler.SetClusterFreshness(scheduler)
	overviewH := handler.NewGraphOverviewHandler(pool, cfgStore)
	// C7: the cluster-ego drill-down. Double-gated (graph_overview.enabled AND
	// cluster.route_enabled, both default off), so registering it changes
	// nothing until an operator flips the second flag.
	clusterH := handler.NewGraphClusterHandler(pool, cfgStore, blocktypeReg)
	// gamingReload re-builds the config snapshot from context_settings after a
	// gaming-mode write (F3-P6), so the toggle hits the next chain without a
	// restart (same path PUT /api/settings uses).
	gamingReload := func(ctx context.Context) error {
		return settings.Reload(ctx, pool, cfgStore)
	}
	manageH := handler.NewManageHandler(pool, cfgStore, scheduler, backendPool, scheduler, gamingReload, quota, blocktypeReg)
	// MW3: the backend-test chat probe acquires through the dispatcher (N8b).
	manageH.SetAdmitter(dispatcher)
	// overview-rebuild-start (A2): manual kick of the cluster-overview rebuild.
	manageH.SetOverviewController(scheduler)
	// model-alias-* (W02-04): the registry the scheduler's listener keeps hot
	// (Trigger after each committed write) and the same ceiling getter the
	// registry clamps with.
	manageH.SetModelAliases(scheduler.ModelAliasRegistry(), modelAliasCeilings(cfgStore))
	// gateway-limits-* (W06-15): the registry the meter adapter reads and the
	// listener keeps hot, and the settings floor per op.
	manageH.SetGatewayLimits(scheduler.GatewayLimitsRegistry(), gatewayLimitDefaults(cfgStore))
	// Forge PULL sync engine (Achse-02 I-F). Fail-closed gates: the tenant gate
	// is store.TenantStatusForScope (found=false ⇒ skip + disable, S13); the
	// issue-policy gate refuses a run unless the registry resolves an `issue`
	// type with digest.include=false (§6.4 — else a 10k-issue import floods the
	// topic map). NOTE: builtin.go compiles issue/comment into the base set, so
	// this gate passes in production; it fires on a tenant override that sets
	// digest.include=true or a Set genuinely lacking issue (see I-F return).
	issuePolicyOK := func(ctx context.Context, scope string) (bool, string) {
		set := blocktypeReg.SnapshotForTenant(ctx, scope)
		pol, ok := set.Resolve("issue")
		if !ok {
			return false, "issue type not registered — deploy Achse-01 T3 + Welle I-C first"
		}
		if pol.Digest.Include {
			return false, "issue policy has digest.include=true — would flood the topic map at 10k+ issues/repo"
		}
		return true, ""
	}
	tenantStatus := func(ctx context.Context, scope string) (string, bool, error) {
		return store.TenantStatusForScope(ctx, pool, scope)
	}
	forgeSync := forge.NewSyncManager(pool, tenantStatus, issuePolicyOK)
	// W11: size the process-global sync concurrency semaphore from config
	// (project.sync.max_concurrent, §4.4). Boot-only (restart-only key), before the
	// router serves — the SetApplyIssues happens-before pattern, no resize race.
	forgeSync.SetMaxConcurrent(cfgStore.Snapshot().Project.Sync.MaxConcurrent) //nolint:forbidigo // MT 06 BLIND: boot-time read of the restart-only, global-only project.sync.max_concurrent — no tenant exists at router construction, and a process-global semaphore cannot carry a per-tenant override.
	// The deadline of one sync run (project.sync.run_timeout, issue #474).
	forgeSync.SetRunTimeout(cfgStore.Snapshot().Project.Sync.RunTimeout) //nolint:forbidigo // MT 06 BLIND: boot-time read of the restart-only, global-only project.sync.run_timeout — it bounds a process-global sync slot, no tenant exists at router construction.
	// I-G Pull-APPLY: the 3-way direction logic + block/comment create-update +
	// mapping + references edges (design/02 §4.5.2/§4.5.7). The applier resolves
	// the issue type config per scope for the workflow_status mapping (the
	// metadata-only fallback when the registry is not resolvable, §4.5.4).
	forgeApplier := forge.NewApplier(pool, blocktypeReg.SnapshotForTenant)
	forgeSync.SetApplyIssues(forgeApplier.ApplyIssues)
	forgeSync.SetApplyComments(forgeApplier.ApplyComments)
	// I-H push: drains ctx-ahead entities back onto the forge (create/update as a
	// field-diff, comment-create, "#L<seq>"→"#<nr>" rename cascade) under a
	// token-scoped content-POST throttle. push_enabled defaults false (§5.6), so
	// the pass is a no-op until a tenant-admin opens the write channel.
	forgePusher := forge.NewPusher(pool, blocktypeReg.SnapshotForTenant)
	forgeSync.SetPush(forgePusher.PushProject)
	manageH.SetForgeController(forgeSync)
	// #509: the way out of a conflict flag and of a forge stamp that went
	// back (forge-conflict-list/-resolve, forge-stamp-reset), with the same
	// per-scope registry snapshot the pull and the push project blocks with.
	manageH.SetForgeResolver(forge.NewResolver(pool, blocktypeReg.SnapshotForTenant))
	// W13: the webhook inbox arm fires a debounced forge sync per project the same
	// SyncManager drives (one run engine — REST trigger, manage trigger, webhook
	// trigger). Wired here (post-Run, main.go) via the mu-guarded setter; the
	// status is discarded (a benign ErrSyncRunning/ErrSyncSaturated is logged by
	// the arm, not fatal — the delivery is a non-authoritative trigger, §5.3).
	scheduler.SetWebhookSyncTrigger(func(ctx context.Context, project store.ProjectRow) error {
		_, err := forgeSync.StartSync(ctx, project, false)
		return err
	})
	// W05-01: capabilities.model_api reads the _global gateway policy per request.
	// Achse 02 C-1: rate_limit_write reads the request's tenant-resolved snapshot.
	whoamiH := handler.NewWhoamiHandler(pool, whoamiModelAPIGetter(cfgStore)).WithConfig(cfgStore)
	// Camo image proxy service (design 07-camo). Fail-closed: disabled unless
	// CTX_CAMO_ENABLED is set AND the sealbox master key is present; a misconfig
	// logs and disables rather than crashing boot. Shared by both /api/img routes.
	camoH := handler.NewCamoHandler(camo.NewFromEnv())
	blobH := handler.NewBlobHandler(pool, cfgStore)
	digestH := handler.NewDigestHandler(pool, blocktypeReg, cfgStore)
	// Welle 42: daily synthesis manual trigger. Chains over the pool's digest
	// role at constant internal (G28/E6) — the same gate as the scheduler's
	// 03:00 iteration. MW3/E-U2: interactive classification + per-principal
	// concurrency brake live in the handler.
	synthH := handler.NewSynthesizeHandler(pool, backendPool, blocktypeReg, dispatcher, cfgStore)

	// Status dashboard (F4-W6/G33): ONE process-wide collector feeds GET
	// /api/status (and, in W7/G34, SSE) from a cache — N pollers cost one
	// refresh, not N. scheduler supplies the dream mode (GetDreamMode).
	statusCollector := handler.NewStatusCollector(pool, backendPool, scheduler, cfgStore, blocktypeReg, dispatcher)
	statusH := handler.NewStatusHandler(statusCollector)
	// W06-8b: the foreign-load detector probes on its own cadence
	// (status.foreign_load_interval), not when a status reader refreshes the
	// collector — A-E5's standard observation runs headless. Bound to the
	// server lifecycle like the SSE hub below: it ends with ctx at shutdown,
	// and a round in flight then is cancelled, not recorded.
	go statusCollector.RunForeignLoad(ctx)
	llmlogH := handler.NewLLMLogHandler(pool, cfgStore)
	// Audit read surface (W06-7, design/06 §4.10): context_settings_audit for
	// the served entity types, tenant-filtered in SQL, foreign actors redacted.
	auditH := handler.NewAuditHandler(pool, cfgStore)
	// W06-16: GET /api/usage + /api/usage/consumers; the limits tiers are the
	// rows of W06-15 over the limits registry (RC-D S3 adapter C1→C2).
	usageH := handler.NewUsageHandler(pool, nil, limitsTiers{reg: scheduler.GatewayLimitsRegistry()})
	// SSE live updates (F4-W7/G34): GET /api/events broadcasts from the SAME
	// collector — one diff per tick fans out to all connections. ctx is the
	// server lifecycle (cancelled on shutdown) so streams end before
	// srv.Shutdown waits on them.
	eventsH := handler.NewEventsHandler(ctx, pool, statusCollector, cfgStore)

	// ── MCP endpoint (Streamable HTTP, authenticated) ──────────────
	queryHTTPHandler := handler.WithScheduler(dispatcher, queryHandler.HandleQuery)
	mcpH := handler.NewMCPHandler(handler.MCPConfig{
		Pool:         pool,
		QueryHandler: http.HandlerFunc(queryHTTPHandler),
		Cfg:          cfgStore,
		Blocktypes:   blocktypeReg,
	})
	// MCP endpoint — auth middleware injects AuthResult into context. The body
	// cap is the same DefaultMaxBodySize the REST write surface carries, in its
	// STRICT form (Gap-C6-b): the MCP SDK reads the body itself and answers a
	// MaxBytesError with plain-text 400, so the cap has to be enforced before
	// the SDK handler runs to keep the house envelope. Mounted AFTER Auth on
	// purpose — a cap that answers first would tell an anonymous caller that
	// /mcp exists and where its limit sits.
	r.Group(func(r chi.Router) {
		r.Use(handler.Auth(pool))
		r.Use(loopGuard)
		r.Use(handler.MaxBodySizeStrict(DefaultMaxBodySize))
		// The tools refuse a NUL in their arguments themselves (JSON-RPC
		// answers); the guard checks the request line and headers.
		r.Use(handler.RefuseNUL(handler.NULBodyNone, 0))
		r.Handle("/mcp", mcpH)
	})

	// ── API routes (canonical) ──────────────────────────────────────
	r.Group(func(r chi.Router) {
		r.Use(handler.Auth(pool))
		r.Use(loopGuard)
		r.Use(handler.MaxBodySize(DefaultMaxBodySize))
		r.Use(handler.RefuseNUL(handler.NULBodyJSON, DefaultMaxBodySize))

		// Query — RRF + LLM synthesis
		r.Post("/api/query", queryHTTPHandler)
		// Store — Upsert + Auto-Embedding
		r.Post("/api/store", storeH.HandleStore)
		// Store batch — several /api/store writes, all or none (issue #211);
		// the core the MCP store_batch tool runs, under the same 1 MB cap.
		r.Post("/api/store/batch", storeH.HandleStoreBatch)
		// Search — Lightweight FTS (no LLM)
		r.Post("/api/search", searchH.HandleSearch)
		// Recent — newest visible blocks (no LLM, no FTS). Same store read as
		// the MCP recent tool (T03-8b): one statement, two surfaces.
		r.Post("/api/recent", recentH.HandleRecent)
		// Graph — scope-filtered k-hop ego subgraph (read-only, no LLM)
		r.Get("/api/graph/ego", graphH.HandleEgo)
		// Graph load-all — flat visible-corpus seed (SPA "load all" button)
		r.Get("/api/graph/all", graphH.HandleAll)
		// Graph overview — scope-pure Louvain cluster supergraph (F5-W6, gated)
		r.Get("/api/graph/overview", overviewH.HandleOverview)
		// Graph cluster ego — the members + neighbour topics of ONE handle
		// (Cluster-Topic-Map C7). Double-gated; a closed gate answers the same
		// 404 as an absent route.
		r.Get("/api/graph/cluster", clusterH.HandleCluster)
		// Graph category-hue overrides (AM-2, U02-W5): GET is member-tier (the
		// resolved {_global, tenant} map), PUT/DELETE are tenant-admin inside the
		// mount (design/02a §A4-W5). FE renders the map atop the hash seed (W6).
		handler.MountGraphCategoryHues(r, handler.NewGraphCategoryHuesHandler(pool))
		// Whoami — key identity for the SPA login gate (F4-W3)
		r.Get("/api/whoami", whoamiH.HandleWhoami)
		// Key-/Tenant-Selektor (OAuth R6, design 05 §4.6): Keys des
		// Session-Principals listen + mint-fresh auf einen anderen eigenen
		// Key wechseln. select-key ist Cookie-only (400 am Header-Pfad);
		// das CSRF-Gate der Auth-Middleware greift beim POST automatisch.
		r.Get("/api/session/keys", sessH.HandleSessionKeys)
		r.Post("/api/session/select-key", sessH.HandleSelectKey)
		// Manage — CRUD + Guard API
		r.Post("/api/manage", manageH.HandleManage)
		// Camo image proxy — MINT half (auth-gated, rate-limited). The FE has no
		// secret, so it asks the server to sign the foreign image URLs it renders
		// (design 07-camo §4.2, D2b). The matching auth-LESS fetch route is
		// mounted below, outside the Auth group.
		r.Post("/api/img/sign", camoH.HandleSign)
		// Block-type registry surface (workflow W1 reads + W2 writes); both
		// gates live inside the mount (RequireMember for GET,
		// RequireAdminOrTenantAdmin for PUT/DELETE, design/03 §5.1). The 1 MB
		// body cap is the enclosing group's DefaultMaxBodySize (above).
		handler.MountTypes(r, handler.NewTypesHandler(pool, blocktypeReg))
		// Project register — reads member-gated (scope-read), writes tenant-admin
		// (workflow W4); both gate groups live inside the mount (design/03 §5.1).
		handler.MountProject(r, handler.NewProjectHandler(pool).WithHub(projectHub).WithQuota(quota))
		// Project issue READ surface (workflow W6): list / detail+thread / comments
		// / board under /api/project/{id}/issues*, member-gated (scope-read) inside
		// the mount (design/03 §4.2/§6.1). Needs the type registry to resolve the
		// board/list status set from policy data.
		handler.MountProjectIssues(r, handler.NewProjectIssuesHandler(pool, blocktypeReg).WithConfig(cfgStore))
		// Project forge-sync TRIGGER + status poll (workflow W11): POST/GET
		// /api/project/{id}/sync. POST is write-scope-gated (E6=a) + per-project rate
		// limited (project.sync.rate_limit) under the global concurrency semaphore; GET
		// is member scope-read. It shells the SAME forge.SyncManager the manage forge-
		// sync-start action drives (one run engine, two transports).
		handler.MountProjectSync(r, handler.NewProjectSyncHandler(pool, forgeSync, cfgStore))
		// Project webhook-secret lifecycle (workflow W13): POST/DELETE
		// /api/project/{id}/webhook-secret, tenant-admin inside the mount (§5.1). The
		// secret is server-generated (crypto/rand, reveal-once) and sealed in the
		// PROJECT scope under the server-fixed name — NOT via /api/secrets, which
		// refuses that server-managed name (store.ServerManagedSecretName, §5.6).
		handler.MountProjectWebhookSecret(r, handler.NewWebhookSecretHandler(pool))
		// Project SSE domain-event stream (workflow W9): GET /api/project/events,
		// member-gated inside the mount, scope-filtered at the projectHub fan-out
		// (design/03 §4.5). Separate from the server-admin telemetry /api/events.
		handler.MountProjectEvents(r, handler.NewProjectEventsHandler(projectHub, pool, cfgStore))
		// Digest — Topic map generation
		r.Post("/api/digest", digestH.HandleDigest)
		// Synthesize — manual daily synthesis trigger (Welle 42). Wrapped in
		// WithScheduler as the THIRD herald entry (MW2, design/01 §4.5 + §4.6
		// N8a signal side): the synchronously waiting daily-API user counts as
		// interactive demand from HTTP ingress on — visible to the LLM-free
		// arms via InteractiveDemand() (A5-W0/MW15 swapped them off the old
		// query-demand mirror onto this dispatcher herald). The 03:00 scheduler
		// path stays herald-free (background); the interactive CLASSIFICATION +
		// per-principal concurrency brake are the coupled MW3 wave (E-U2, §4.6
		// N8a).
		r.Post("/api/synthesize/daily", handler.WithScheduler(dispatcher, synthH.HandleDaily))
		// Settings — runtime overrides (F2-W5); admin-gated inside the mount.
		// F-W8: gateway.enabled → true is a 409 while this router's
		// federation ingress is not registered (no model group mounted).
		handler.MountSettings(r, handler.NewSettingsHandler(pool, cfgStore).WithIngress(ingress))
		// Secrets — write-only sealed credentials (F2-W6); admin-gated inside.
		handler.MountSecrets(r, handler.NewSecretsHandler(pool, cfgStore))
		// Schema contract — full drift report, admin-gated inside the mount
		// (Evokoa-Clean-Room design/03 §4.6, W03-4). The public projection is
		// /health's name-free schema_contract field; this is the admin-only
		// object-level detail (mode/mode_source/excluded_snapshot_tables/drifts).
		handler.MountContract(r, handler.NewContractHandler(pool))
		// SSE live stream (F4-W7/G34) — SERVER-admin only: the broadcast fans
		// ONE global diff (status + backends + EVERY tenant's llmcalls) to all
		// subscribers; a per-tenant SSE broadcast is an architecture change
		// (T37d), so the push path stays closed to tenant-admins — no push leak
		// (K-T1: the pull is per-tenant, the push is not opened). Tenant-admins
		// get their live-ish telemetry by POLLING /api/status + /api/llmlog
		// (the deliberate T37d interim); when SSE lands this gate becomes
		// RequireAdminOrTenantAdmin (anchor 1, events.go T37d migration map).
		r.Group(func(r chi.Router) {
			r.Use(handler.RequireAdmin)
			r.Get("/api/events", eventsH.HandleEvents)
		})
		// Pull telemetry — admin OR tenant-admin (T37b/T37c, 04-W5): the gate
		// admits a tenant-admin, the HANDLER scopes the payload to the caller's
		// tenant (HandleLLMLog filters rows by api_key_id; HandleStatus serves
		// the reduced per-tenant view — own backends + own 24h rollup, no
		// server-global telemetry). A server-admin sees everything. Gate + filter
		// ship together (K-T1).
		r.Group(func(r chi.Router) {
			r.Use(handler.RequireAdminOrTenantAdmin)
			r.Get("/api/status", statusH.HandleStatus)
			r.Get("/api/llmlog", llmlogH.HandleLLMLog)
			// Gated per-id body fetch behind a history-row click (D1b): the list
			// stays body-free, the prompt/reply bodies live ONLY here, per-id and
			// under the SAME tenant gate (server-admin = any row; tenant-admin =
			// only its own keys' rows, uniform 404 otherwise).
			r.Get("/api/llmlog/{id}", llmlogH.HandleLLMLogDetail)
			// Audit history (W06-7): a tenant-admin reads only rows whose
			// metadata.tenant_id is its own tenant, with server-admin and
			// foreign actors masked; a server-admin reads everything.
			r.Get("/api/audit", auditH.HandleAudit)
			// Usage of the model API (W06-16, K18): a tenant-admin reads
			// its own consumers only (membership per request, a foreign id
			// answers like a consumer without traffic); the meter's live
			// part is wired below, once the gateway exists.
			r.Get("/api/usage", usageH.HandleUsage)
			r.Get("/api/usage/consumers", usageH.HandleUsageConsumers)
		})
		// Web-chat (F6-C4/G37): POST /api/chat/stream runs one turn and streams
		// SSE — wrapped in WithScheduler so the turn raises the interactive-demand
		// herald (like /api/query). The background arms no longer cooperatively
		// yield the slot up front: under Enforcing() the herald blocks background
		// admission so dream's wire calls wait AT THE TARGET in their leases (the
		// vor-start yields were removed, design/05 §4.3 — audit A5-W2/MW16, dream
		// A5-W3/MW17); under !Enforcing() the legacy yield fallback still defers
		// them. The ctx_query tool delegates to the SAME dispatcher-wrapped query
		// handler. Session routes are the read-lastig GET/DELETE companions (no
		// LLM, no demand signal).
		chatH := handler.NewChatHandler(pool, cfgStore, backendPool, quota, http.HandlerFunc(queryHTTPHandler), blocktypeReg, dispatcher)
		r.Post("/api/chat/stream", handler.WithScheduler(dispatcher, chatH.HandleStream))
		r.Get("/api/chat/sessions", chatH.HandleListSessions)
		r.Get("/api/chat/sessions/{id}", chatH.HandleGetSession)
		r.Delete("/api/chat/sessions/{id}", chatH.HandleDeleteSession)
		// Write-confirmation (F6-C6 D-W6b): the SPA ConfirmCard executes a
		// staged chat write here. Header-auth ONLY (this Auth group; no cookie
		// path exists server-wide, D1-m4) — never mount outside the group.
		confirmH := handler.NewConfirmHandler(pool, blocktypeReg)
		r.Post("/api/confirm", confirmH.HandleConfirm)
		// Blob — fetch, search, manage
		r.Post("/api/blob/fetch", blobH.HandleBlobFetch)
		r.Post("/api/blob/search", blobH.HandleBlobSearch)
		r.Post("/api/blob/manage", blobH.HandleBlobManage)
	})

	// Ingest — larger body limit (10 MB for bulk chunk import)
	ingestH := handler.NewIngestHandler(pool, cfgStore, blocktypeReg)
	r.Group(func(r chi.Router) {
		r.Use(handler.Auth(pool))
		r.Use(loopGuard)
		r.Use(handler.MaxBodySize(IngestMaxBodySize))
		r.Use(handler.RefuseNUL(handler.NULBodyJSON, IngestMaxBodySize))
		r.Post("/api/ingest", ingestH.HandleIngest)
	})

	// Blob Store — larger body limit (75 MB for base64-encoded files)
	r.Group(func(r chi.Router) {
		r.Use(handler.Auth(pool))
		r.Use(loopGuard)
		r.Use(handler.MaxBodySize(BlobMaxBodySize))
		r.Use(handler.RefuseNUL(handler.NULBodyJSON, BlobMaxBodySize))
		r.Post("/api/blob/store", blobH.HandleBlobStore)
	})

	// Pack import — the windowed import of a ctx-pack/1 directory:
	// begin / window / finish. Own 10 MB cap, the same
	// number as /api/ingest. JSON escaping can grow a block well past its
	// 50 KB on the wire, so the cap is not implied by the format: the CLI
	// encodes without HTML escaping and cuts its windows by encoded bytes
	// below this cap (cli/pack_import.go); another client that sends a larger
	// window gets the route's 413. NUL is refused
	// like everywhere a JSON body enters (a NUL in block text would reach the
	// store, and a pack is foreign text above all).
	//
	// A pack import/removal is an operator act,
	// so the whole group is behind RequireAdminOrTenantAdmin (server admin or
	// the owner/admin of a tenant). The middleware only ADMITS the caller;
	// the handlers additionally scope the pack to the caller's own tenant
	// (packScopeTenantAllowed: scope owner tenant == ar.TenantID, server
	// admin excepted) — a tenant admin of A can never touch a scope of B,
	// even with a cross-tenant write grant.
	packImportH := handler.NewPackImportHandler(pool, cfgStore)
	packRemoveH := handler.NewPackRemoveHandler(pool)
	r.Group(func(r chi.Router) {
		r.Use(handler.Auth(pool))
		r.Use(handler.RequireAdminOrTenantAdmin)
		r.Use(loopGuard)
		r.Use(handler.MaxBodySize(PackImportMaxBodySize))
		r.Use(handler.RefuseNUL(handler.NULBodyJSON, PackImportMaxBodySize))
		r.Post("/api/pack/import/begin", packImportH.HandleBegin)
		r.Post("/api/pack/import/window", packImportH.HandleWindow)
		r.Post("/api/pack/import/finish", packImportH.HandleFinish)
		r.Post("/api/pack/remove", packRemoveH.HandleRemove)
	})

	// Webhook inbound (workflow W13) — the FIRST unauthenticated write surface,
	// deliberately OUTSIDE the /api Auth group: GitHub POSTs here with no api key,
	// so HMAC-SHA256 over the raw body against the per-project sealed secret
	// replaces Auth(pool) (naht N2). Only the 1 MB body cap fronts it (§5.3 order:
	// Body-Cap → Lookup → HMAC → Rate-Limit → INSERT, all inside the handler). The
	// SPA reserves the /webhooks prefix (index.ts RESERVED_SERVER_PREFIXES, U04).
	webhookH := handler.NewWebhookGitHubHandler(pool, cfgStore)
	r.Group(func(r chi.Router) {
		r.Use(handler.MaxBodySize(DefaultMaxBodySize))
		r.Use(handler.RefuseNUL(handler.NULBodyJSON, DefaultMaxBodySize))
		r.Post("/webhooks/github/{project_id}", webhookH.HandleWebhook)
	})

	// Camo image proxy — FETCH half (auth-LESS, like the webhook: a browser <img>
	// carries no API key, so the HMAC signature IS the capability, verified before
	// any upstream request). Mounted OUTSIDE the Auth group; the /api prefix is
	// reserved server-side (index.ts RESERVED_SERVER_PREFIXES), so no SPA route
	// collides. GET only — no body cap needed (design 07-camo §4.1/§4.2, D2b).
	r.Group(func(r chi.Router) {
		r.Use(handler.RefuseNUL(handler.NULBodyNone, 0))
		r.Get("/api/img/{sig}", camoH.HandleFetch)
	})

	// The OpenAI-compatible model API (W02-05, design/02 §4.2): /v1 and
	// (W02-10) /v2 behind access log → recovery → EnabledGate → ModelAuth →
	// LoopGuard → PeerIngress → body cap → in-flight budget (mountModelGroup,
	// masterplan K14). gateway.enabled off (the default) ⇒ each group answers
	// every request with the same JSON 404 before any credential is read.
	// Both groups come from the ONE gateway (K23): one door — one failure
	// lock, one probe bucket, one DB semaphore —, one in-flight budget, one
	// access log and one meter, and one set of handler dependencies. Mounted
	// before the SPA fallback; each group's own catch-alls keep its prefix out
	// of it. The route seam replaces each group's table alike.
	gateway := newModelGateway(pool, cfgStore, meterClock...)
	// W01-8: the door's in-flight registry — the revoke actions end a dead
	// key's running requests through it and report how many
	// (cancelled_inflight), the NOTIFY listener (migration 165) feeds it.
	manageH.SetInflight(gateway.door.Inflight())
	scheduler.SetModelAccessSink(gateway.door.Inflight())
	deps := gatewayDeps(ctx, pool, cfgStore, scheduler.ModelAliasRegistry(), backendPool, quota, dispatcher, gateway.meter,
		scheduler.GatewayLimitsRegistry())
	// W06-18: the meter adapter notes soft_limit/hard_limit; W06-16: the
	// consumers list reads the meter's view, the status the gateway feed.
	deps = withUsageEvents(deps, gateway.events)
	usageH.SetMeter(usageMeterView{meter: gateway.meter, settings: gateway.settings, limits: scheduler.GatewayLimitsRegistry()})
	statusCollector.SetGatewayFeed(gateway.statusFeed(pool))
	// W05-04: model-alias-preview runs the dry run over the SAME
	// dependencies the /v1 routes are built from, and suggests from the
	// same pool.
	manageH.SetChainPreview(deps.PreviewChain, backendPool.PrimaryModel)
	v1, v2 := v1Routes(deps), v2Routes(deps)
	if wrapRoutes != nil {
		v1, v2 = wrapRoutes(v1), wrapRoutes(v2)
	}
	maxDepth := federationMaxDepthGetter(cfgStore)
	mountModelGroup(r, "/v1", gateway.group(ingress, maxDepth, v1))
	mountModelGroup(r, "/v2", gateway.group(ingress, maxDepth, v2))

	// Embedded SPA — mounted last: chi matches registered routes first, only
	// unknown paths fall through (history-API fallback for HTML navigations
	// only; mistyped API URLs stay 404, known path + wrong method stays 405).
	r.NotFound(web.Handler().ServeHTTP)

	return r, ingress, gateway
}
