package handler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/GottZ/ctx/internal/auth"
	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/blocktype"
	"github.com/GottZ/ctx/internal/dispatch"
	"github.com/GottZ/ctx/internal/dream"
	"github.com/GottZ/ctx/internal/gatewaylimits"
	"github.com/GottZ/ctx/internal/guard"
	"github.com/GottZ/ctx/internal/keyquota"
	"github.com/GottZ/ctx/internal/modelalias"
	"github.com/GottZ/ctx/internal/sealbox"
	"github.com/GottZ/ctx/internal/store"
	"github.com/jackc/pgx/v5/pgxpool"
)

// DreamController is the interface for controlling dream mode from the manage handler.
type DreamController interface {
	SetDreamMode(mode int32, throttleInterval time.Duration)
	GetDreamMode() (mode int32, throttleInterval time.Duration)
}

// OverviewController is the scheduler surface behind overview-rebuild-start:
// kick the cluster-overview rebuild ahead of its interval. The production
// scheduler implements it; wired via SetOverviewController (server.go, the
// SetForgeController pattern — no constructor churn), nil ⇒ 503.
type OverviewController interface {
	KickOverviewRebuild() bool
}

// ManageHandler handles POST /api/manage.
type ManageHandler struct {
	pool *pgxpool.Pool
	// ownsHome is administersHome over pool, for the actions that write at the
	// caller's home scope (manageAction.configuresHome). A test without a
	// database replaces it.
	ownsHome        func(http.ResponseWriter, *http.Request) bool
	cfg             ConfigStore
	dreamController DreamController
	backendPool     *backends.Pool
	auditController AuditController
	// settingsReload re-builds the config snapshot from context_settings after
	// a gaming-mode write (the cfg interface can't bind settings.Reload itself
	// — config must not import store). Bound to settings.Reload(pool, cfg) in
	// server.go; nil in tests that don't exercise gaming-mode mutations.
	settingsReload func(context.Context) error
	// quota feeds the tenant-quota-* actions (T36b): a set refreshes it
	// synchronously so the new policy is live at once. nil in tests that don't
	// exercise quota mutations (the get path then reads the table directly).
	quota *backends.QuotaAccountant
	// blocktypes feeds the T4 re-classify hook on the update path (design/01
	// §4.5, seam 5): a title/metadata update re-runs the auto-classifier for
	// type_source='auto' blocks. nil in tests without classify wiring — the
	// hook is then skipped (pre-T4 behaviour: update never classified).
	blocktypes *blocktype.Registry
	// forge feeds the forge-* sync family (I-F). Wired via SetForgeController
	// (server.go) rather than the constructor to avoid churning its 28 call
	// sites; nil ⇒ the forge-* actions answer 503.
	forge ForgeController
	// forgeResolver feeds forge-conflict-list, forge-conflict-resolve and
	// forge-stamp-reset (issue #509). Wired via SetForgeResolver (server.go),
	// same rationale as SetForgeController; nil ⇒ the three actions answer 503.
	forgeResolver ForgeResolver
	// admitter is the dispatch admission layer for the backend-test chat
	// probe (MW3, design/01 §4.6 N8b: I-D1 knows no exception — every
	// exception is a future unadmitted call site). Wired via SetAdmitter
	// (server.go, same rationale as SetForgeController); nil ⇒ the probe
	// reports an admission error instead of making an unadmitted wire call.
	admitter dispatch.Admitter
	// recBrake holds model-recording-translate to one call per person at a
	// time (issue #575, model_recordings.go); its zero value is ready.
	recBrake recordingBrake
	// openBox builds the sealbox for oauth-provider-create's client_secret
	// sealing (OAuth L3, 04-W4). A field so tests can inject keys without
	// mutating process env (SecretsHandler pattern); nil falls back to
	// sealbox.FromEnv lazily (sealboxOrNil) — no constructor churn.
	openBox func() (*sealbox.Box, error)
	// dreamQueue serves the dream_queue section of `manage stats` per
	// read-scope set (issue #271, stats_dream_queue.go). nil (a handler
	// literal in tests) counts on every call, as before.
	dreamQueue *dreamQueueCache
	// overview feeds overview-rebuild-start (A2-Gate der Scharfschaltung).
	// Wired via SetOverviewController (server.go); nil ⇒ the action answers 503.
	overview OverviewController
	// archivePacker feeds call-archive-offload and -apply (#698). Wired via
	// SetCallArchivePacker when archive.cold_dir is set; nil ⇒ 503.
	archivePacker CallArchivePacker
	// modelAliases / aliasCeilings feed the model-alias-* actions (W02-04):
	// the registry gets a Trigger after every committed write, the getter
	// yields the setting-bound policy ceilings. Wired via SetModelAliases
	// (server.go); a nil getter ⇒ the writing actions answer 503.
	modelAliases  *modelalias.Registry
	aliasCeilings func() modelalias.Ceilings
	// gatewayLimits / gatewayLimitDefaults feed the gateway-limits-*
	// actions (W06-15): the registry reloads after every committed write,
	// the getter yields the settings floor per op. Wired via
	// SetGatewayLimits (server.go); nil ⇒ the actions answer 503.
	gatewayLimits        *gatewaylimits.Registry
	gatewayLimitDefaults func(op keyquota.Op) gatewaylimits.Defaults
	// inflight is the model-key door's in-flight registry (W01-8):
	// model-key-revoke and model-consumer-delete end the running requests
	// of what they revoked through it, right after the commit, and answer
	// how many (cancelled_inflight). Wired via SetInflight (server.go); nil
	// ⇒ cancelled_inflight is null (unknown, never a 0 — V-01-e).
	inflight *InflightRegistry
	// chainPreview / rolePrimary feed model-alias-preview (W05-04): the
	// /v1 chain dry run and the pool's primary model of a role. Wired via
	// SetChainPreview (cmd/ctxd); nil ⇒ the action answers 503.
	chainPreview ChainPreviewer
	rolePrimary  RolePrimaryModel
}

// SetInflight wires the model-key door's in-flight registry (W01-8).
func (h *ManageHandler) SetInflight(r *InflightRegistry) { h.inflight = r }

// SetOverviewController wires the scheduler's overview-kick surface.
// Boot happens-before: called in server.go before the server serves.
func (h *ManageHandler) SetOverviewController(oc OverviewController) { h.overview = oc }

// SetAdmitter wires the ONE process-wide dispatch admission layer (MW3).
// Boot happens-before: called in NewRouter before the server serves.
func (h *ManageHandler) SetAdmitter(a dispatch.Admitter) {
	h.admitter = a
}

// dreamLinkableTypes resolves the request's dream-linkable type allowlist
// (WF T8) for the dream Stats/QueueDepth/Backoff reads. nil registry (test
// wiring — production always passes it, cmd/ctxd/server.go) degrades
// fail-closed to an empty allowlist with a WARN: the counters then read 0
// instead of silently falling back to a compiled-in policy.
// typeSnapshot is the per-request registry view the `get` action's untrusted
// framing reads (V-11). nil registry ⇒ nil set ⇒ no untrusted key on the block.
func (h *ManageHandler) typeSnapshot(ctx context.Context) *blocktype.Set {
	if h.blocktypes == nil {
		return nil
	}
	return h.blocktypes.SnapshotForRequest(ctx)
}

func (h *ManageHandler) dreamLinkableTypes(ctx context.Context) []string {
	if h.blocktypes == nil {
		slog.Warn("manage: block-type registry not wired — dream counters run fail-closed empty")
		return nil
	}
	return h.blocktypes.SnapshotForRequest(ctx).DreamLinkableTypes()
}

// guardCheckTypes is the guard pick's type allowlist for guard-stats' pending
// count (issue #341): the BASE registry snapshot, the one the scheduler hands
// to guard.RunGuardBatch — not the request's tenant view, so the count is
// exactly what the pick takes. nil registry (test wiring) ⇒ empty allowlist,
// the count reads 0 (dreamLinkableTypes pattern).
func (h *ManageHandler) guardCheckTypes() []string {
	if h.blocktypes == nil {
		slog.Warn("manage: block-type registry not wired — guard pending count runs fail-closed empty")
		return nil
	}
	return h.blocktypes.Snapshot().GuardCheckTypes()
}

// NewManageHandler creates a new ManageHandler. cfg is the runtime-config
// snapshot source (F1-W6): dream-stats renders the back-off policy from a
// per-request snapshot, so /api/manage shows the generation the scheduler
// actually runs — not a boot copy that would lie after a settings flip.
// backendPool feeds the backend-* actions (F3-P1) including the synchronous
// post-mutation reload. auditController feeds blocks-audit-* (G41); the
// production scheduler implements both controller interfaces. settingsReload
// is the synchronous post-write config reload for gaming-mode (F3-P6).
func NewManageHandler(pool *pgxpool.Pool, cfg ConfigStore, dreamController DreamController, backendPool *backends.Pool, auditController AuditController, settingsReload func(context.Context) error, quota *backends.QuotaAccountant, blocktypes *blocktype.Registry) *ManageHandler {
	return &ManageHandler{pool: pool, cfg: cfg, dreamController: dreamController, backendPool: backendPool, auditController: auditController, settingsReload: settingsReload, quota: quota, blocktypes: blocktypes,
		dreamQueue: newDreamQueueCache(dream.QueueDepth),
		ownsHome: func(w http.ResponseWriter, r *http.Request) bool {
			_, ok := administersHome(w, r, pool)
			return ok
		}}
}

type manageRequest struct {
	Action   string          `json:"action"`
	ID       string          `json:"id"`
	Data     json.RawMessage `json:"data"`
	Category string          `json:"category"`
	Status   string          `json:"status"`
	Limit    int             `json:"limit"`
	// Types/TypesExclude (WF T10): opt-in server-side type filters for
	// list-meta (bind parameters, design/01 §7-T10 R1 — never a client
	// filter over paginated lists at the 1M+/10k-issues target scale).
	// BlockRolesExclude is the documented legacy alias for TypesExclude
	// (seam 17 — the pre-071 wire name); both present ⇒ the UNION applies
	// (monotone-restrictive: more excluded = narrower, no silent precedence).
	Types             []string `json:"types"`
	TypesExclude      []string `json:"types_exclude"`
	BlockRolesExclude []string `json:"block_roles_exclude"`
	// IncludeArchived (#201): the opt-in of `get` to read an archived block by
	// full id within the key's own scopes — the read the CLI's
	// `ctx get --include-archived` posts. Shared with the MCP get tool
	// (get_archived.go). Absent ⇒ get answers exactly as before.
	IncludeArchived bool `json:"include_archived"`
	// After (#212) is list-meta's position: the next_after of a cut answer.
	// Absent ⇒ the first page, as before the field existed. Raw here and
	// decoded by list-meta alone, so a body of another action decodes exactly
	// as it did before the field existed, whatever it carries under this key.
	After json.RawMessage `json:"after"`
	// Fields, ContentOffset and ContentLimit (#407) are get's selection of
	// keys and its content window, decoded by get alone (decodeGetOptions) —
	// raw for the reason After is.
	Fields        json.RawMessage `json:"fields"`
	ContentOffset json.RawMessage `json:"content_offset"`
	ContentLimit  json.RawMessage `json:"content_limit"`
	// IDs (Achse 02 C-4) is get's list of block ids, decoded by get alone
	// (decodeGetIDs) — raw for the reason After is.
	IDs json.RawMessage `json:"ids"`
}

// handleOverviewRebuildStart kicks the cluster-overview rebuild ahead of its
// interval (A2-Gate: der Engine-Cut soll seine Grabstein-Evidenz nicht sechs
// Stunden vertagen). Asynchronous by design — the rebuild runs on the
// scheduler loop with its usual yield/journal/timeout semantics; progress is
// read from graph_overview_run, not from this response.
func (h *ManageHandler) handleOverviewRebuildStart(w http.ResponseWriter) {
	if h.overview == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{
			"success": false, "error": "overview controller not wired"})
		return
	}
	armed := h.overview.KickOverviewRebuild()
	note := "rebuild kicked — follow graph_overview_run for the journal row"
	if !armed {
		note = "kick already pending — coalesced, no second run queued"
	}
	writeJSON(w, http.StatusOK, map[string]any{"success": true, "armed": armed, "note": note})
}

// adminTier classifies how a manage or blob-manage action is gated (MT T25,
// 05-A8). It replaces the binary actionRequiresAdmin (052/G03) with the
// two-tier cut of design 05 §4.4: server-global actions stay server-admin, the
// per-tenant key actions become tenant-admin-capable.
type adminTier int

const (
	// tierUnset is the ZERO VALUE and must never appear in a dispatch table
	// or on the wire. It exists because the zero value used to be tierOpen:
	// a table row written without a tier: field then compiled and admitted
	// every valid key silently — the worst possible direction for a
	// forgotten field. With tierUnset first, both enforcers can SEE the
	// omission and refuse it (500 + slog.Error, never a 403: a 403 would
	// tell the caller a tier exists). Defence in depth, not a policy: every
	// shipped row carries a tier, pinned by the table gates.
	tierUnset       adminTier = iota
	tierOpen                  // no admin gate (auth + scope only)
	tierTenantAdmin           // server-admin OR tenant-admin of own tenant
	tierServerAdmin           // server-admin only (server-global semantics)
	// tierSelfService: server-admin; a tenant-admin of its own tenant only
	// while gateway.enabled AND gateway.tenant_self_service are on (design/01
	// §4.6, decision E3, V-01-c dark launch). The switch is a setting, so the
	// stage cannot be a tierFn (no config access, and the shape gate demands
	// a payload dependence); as a stage of its own the gate sits in the
	// pinned table, not only in a handler.
	tierSelfService
)

// requireAdminAction gates a server-global manage action on the server-admin
// tier (M052 is_admin — BREAKING for non-admin keys). After MT T25 this is the
// tierServerAdmin path: operator-level actions (mcp/backend/audit/classify,
// tenant lifecycle + grants, dream/gaming mutations) that act across the whole
// process, not within one tenant. The per-tenant key actions use
// requireTenantAdmin instead — the finer cut the old is_admin-only TODO called
// for. Before any admin gate existed, EVERY valid key could mint keys for
// arbitrary scopes, revoke keys, and manage MCP clients (negatively probed red
// 2026-06-10, admin_gate_test.go).
func requireAdminAction(w http.ResponseWriter, ar *auth.AuthResult) bool {
	if ar == nil || !ar.IsValid || !ar.IsAdmin {
		writeJSON(w, http.StatusForbidden, map[string]any{
			"success": false, "error": "admin key required",
		})
		return false
	}
	return true
}

// requireTenantAdmin gates a per-tenant manage action (MT T25, 05-A8): a
// server-admin (authority over every tenant) OR a tenant-admin of targetTenant
// passes; everyone else gets 403. At the dispatch gate targetTenant is the
// caller's own tenant (ar.TenantID) — the tier hurdle "may you administer your
// own tenant". The fine-grained per-resource target-tenant check (is THIS
// key/scope actually in your tenant) lives in the handler (design 05 §4.2: the
// check is no longer only at dispatch but also against the payload — T22
// firstScopeOutsideTenant, T23 list filter, T24 404-no-oracle delete).
//
// server-admin is short-circuited (§4.3 #2: "server-admin OR tenant-admin of the
// target tenant") so a degenerate empty ar.TenantID never locks the operator
// out; the empty-target fail-closed guard stays sharp inside IsTenantAdminOf for
// the in-handler payload checks, where targetTenant comes from caller-supplied
// data. The 403 body is identical to requireAdminAction — no tier oracle.
func requireTenantAdmin(w http.ResponseWriter, ar *auth.AuthResult, targetTenant string) bool {
	if ar.IsServerAdmin() || ar.IsTenantAdminOf(targetTenant) {
		return true
	}
	writeJSON(w, http.StatusForbidden, map[string]any{
		"success": false, "error": "admin key required",
	})
	return false
}

// isDreamModeMutation reports whether a dream-mode request changes state
// (non-empty data payload) as opposed to reading the current mode.
func isDreamModeMutation(req manageRequest) bool {
	return len(req.Data) > 0 && string(req.Data) != "null"
}

// isGamingModeMutation reports whether a gaming-mode request carries a mode
// flip (non-empty data) as opposed to a status read ({} or absent data). Same
// read/write split convention as dream-mode (design 03 §2.6).
func isGamingModeMutation(req manageRequest) bool {
	if len(req.Data) == 0 || string(req.Data) == "null" || string(req.Data) == "{}" {
		return false
	}
	var d struct {
		Mode string `json:"mode"`
	}
	if err := json.Unmarshal(req.Data, &d); err != nil {
		// Malformed data on a gaming-mode call: treat as a mutation so it hits
		// the admin gate (and then the handler's 422), never a silent read.
		return true
	}
	return d.Mode != ""
}

func (h *ManageHandler) handleStats(w http.ResponseWriter, r *http.Request, ar *auth.AuthResult, req manageRequest) {
	ctx := r.Context()
	reqID := RequestIDFromContext(ctx)

	stats, err := store.GetStats(ctx, h.pool, ar.ReadScopes)
	if err != nil {
		logRequestError(ctx, "manage: stats error", "error", err, "request_id", reqID)
		writeJSON(w, http.StatusInternalServerError, map[string]any{
			"success": false, "error": "Internal server error",
		})
		return
	}

	resp := map[string]any{
		"action":  "stats",
		"success": true,
		"stats":   stats,
	}
	if drift, ok := h.driftCensus(w, r, ar, req); ok && drift != nil {
		resp["drift"] = drift
	} else if !ok {
		return // driftCensus already wrote the error response
	}

	// Dream backlog + incoming forecast at a glance — surfaces whether the GPU
	// is busy now and how much load is queued to drop out of cooldown soon.
	// Served from the per-scope-set cache (stats_dream_queue.go, issue #271).
	// Non-fatal: stats stand on their own if the dream queue probe fails.
	if queue, derr := h.statsDreamQueue(ctx, ar.ReadScopes); derr == nil {
		resp["dream_queue"] = queue
	} else {
		slog.Warn("manage: dream queue probe failed", "error", derr, "request_id", reqID)
	}

	writeJSON(w, http.StatusOK, resp)
}

// driftCensusRequest is the OPT-IN payload of the stats action's drift section
// (design 04 §4.7, wave B-W5). Absent or false ⇒ the stats response is
// byte-identical to what it always was.
type driftCensusRequest struct {
	// Drift asks for the per-type census alone. Supplying GoldIDs implies it,
	// so the sweep driver sends one field, not two.
	Drift   bool     `json:"drift"`
	GoldIDs []string `json:"gold_ids"`
}

// driftCensus renders the ADDITIVE drift section of the stats response.
//
// Three properties, in the order they matter:
//
//  1. It is opt-in. A stats request that does not ask gets the response it
//     always got — no new key, no extra query, no cost. The census is four
//     aggregates over context_blocks grouped by type; at the 1M+ target that is
//     a scan, and it must never ride along on the ordinary stats poll (the
//     statusline calls that endpoint).
//  2. It is server-admin only. The section discloses the type composition of
//     the whole visible corpus and the lifecycle stamps of addressed blocks —
//     server-global observability, the same class /api/status' db section is
//     gated at. The stats ACTION itself stays tierOpen: a non-admin asking for
//     the section gets 403 and an unchanged response otherwise, so the gate
//     adds a capability rather than removing one.
//  3. It is scope-filtered anyway. store.GetDriftCensus takes ar.ReadScopes
//     like every other read — the admin gate is on top of the scope predicate,
//     never instead of it.
//
// Returns (section, true) on success, (nil, true) when nothing was asked for,
// and (nil, false) after having written an error response itself.
func (h *ManageHandler) driftCensus(w http.ResponseWriter, r *http.Request, ar *auth.AuthResult, req manageRequest) (*store.DriftCensus, bool) {
	if len(req.Data) == 0 || string(req.Data) == "null" {
		return nil, true
	}
	var d driftCensusRequest
	if err := json.Unmarshal(req.Data, &d); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{
			"success": false, "error": "Invalid data payload for stats",
		})
		return nil, false
	}
	if !d.Drift && len(d.GoldIDs) == 0 {
		return nil, true
	}
	if !requireAdminAction(w, ar) {
		return nil, false
	}

	ctx := r.Context()
	census, err := store.GetDriftCensus(ctx, h.pool, ar.ReadScopes, h.retrievableTypes(ctx), d.GoldIDs)
	if err != nil {
		logRequestError(ctx, "manage: drift census error", "error", err, "request_id", RequestIDFromContext(ctx))
		writeJSON(w, http.StatusInternalServerError, map[string]any{
			"success": false, "error": "Internal server error",
		})
		return nil, false
	}
	return census, true
}

// retrievableTypes is the retrieval allowlist from the per-request registry
// snapshot — the same source the query path reads it from. An unwired registry
// yields an empty list, which makes the census report zero retrievable blocks
// rather than silently counting excluded types as retrievable.
func (h *ManageHandler) retrievableTypes(ctx context.Context) []string {
	if h.blocktypes == nil {
		slog.Warn("manage: block-type registry not wired — drift census reports no retrievable types")
		return nil
	}
	return h.blocktypes.SnapshotForRequest(ctx).VisibleTypes()
}

func (h *ManageHandler) handleGet(w http.ResponseWriter, r *http.Request, ar *auth.AuthResult, req manageRequest) {
	ctx := r.Context()
	reqID := RequestIDFromContext(ctx)

	// Achse 02 C-4: a body that carries ids reads several blocks (get_ids.go);
	// without the key, or with it null, get reads one id exactly as before.
	if ids, given, err := decodeGetIDs(req.IDs); given {
		h.handleGetIDs(w, r, ar, req, ids, err)
		return
	}
	if req.ID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{
			"success": false, "error": "Missing required field: id",
		})
		return
	}
	if archivedReadRefused(req.ID, req.IncludeArchived) {
		writeJSON(w, http.StatusBadRequest, map[string]any{
			"success": false, "error": archivedReadNeedsFullIDMsg,
		})
		return
	}
	// #407: fields and the content window, checked before any lookup.
	opts, err := decodeGetOptions(req)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{
			"success": false, "error": err.Error(),
		})
		return
	}

	// Resolve the block-grant set for the caller's tenant (T40a, design/07 §4):
	// a granted block becomes visible via the additive OR-arm. Fail-closed for
	// grant visibility (resolveGrants logs + returns '{}') — never crash the read.
	// Exception (T04-20): an over-bound grant set is refused, not cut down.
	grants, err := resolveGrants(ctx, h.pool, ar)
	if errors.Is(err, store.ErrTooManyBlockGrants) { // T04-20: refuse, never read scope-only
		writeJSON(w, http.StatusInternalServerError, map[string]any{
			"success": false, "error": tooManyGrantsMsg,
		})
		return
	}
	resolvedID, matches, err := store.ResolveBlockID(ctx, h.pool, req.ID, ar.ReadScopes, grants)
	if err != nil {
		if errors.Is(err, store.ErrAmbiguousID) {
			writeJSON(w, http.StatusOK, map[string]any{
				"action":  "get",
				"success": false,
				"error":   "Ambiguous id prefix",
				"matches": matches,
			})
			return
		}
		// Prefix-too-short and other validation errors → 400.
		if strings.Contains(err.Error(), "prefix must be at least") {
			writeJSON(w, http.StatusBadRequest, map[string]any{
				"success": false, "error": err.Error(),
			})
			return
		}
		logRequestError(ctx, "manage: resolve id error", "error", err, "request_id", reqID)
		writeJSON(w, http.StatusInternalServerError, map[string]any{
			"success": false, "error": "Internal server error",
		})
		return
	}
	if resolvedID == "" {
		writeJSON(w, http.StatusOK, map[string]any{
			"success": false, "error": "Block not found",
		})
		return
	}

	// One registry snapshot per request: GetBlock (untrusted framing) and
	// graph_visible must answer from the same generation.
	types := h.typeSnapshot(ctx)
	block, err := readBlockForGet(ctx, h.pool, types, ar, resolvedID, grants, req.IncludeArchived, opts.omit())
	if err != nil {
		logRequestError(ctx, "manage: get error", "error", err, "request_id", reqID)
		writeJSON(w, http.StatusInternalServerError, map[string]any{
			"success": false, "error": "Internal server error",
		})
		return
	}
	if block == nil {
		writeJSON(w, http.StatusOK, map[string]any{
			"success": false, "error": "Block not found",
		})
		return
	}
	answer, err := opts.answer(block)
	if err != nil {
		slog.Error("manage: get answer error", "error", err, "request_id", reqID)
		writeJSON(w, http.StatusInternalServerError, map[string]any{
			"success": false, "error": "Internal server error",
		})
		return
	}

	// G9 oracle fix (design/07 §5.5): log only a visible block — a 404 must leave
	// no access_log trace. A full-UUID bypass in ResolveBlockID returns the id
	// unconditionally; logging BEFORE GetBlock re-gates would write one access_log
	// row even for a foreign/ungranted block, an existence oracle over the log
	// channel. Logging here (block != nil) closes it. Log against the resolved ID.
	// The same read record the MCP read tools book (#345): bounded queue, the
	// block's type and created_at in the row, a lost or skipped row counted.
	store.RecordBlockReads(h.pool, ar.ApiKeyID, store.ActionManageGet, []string{resolvedID})

	writeJSON(w, http.StatusOK, map[string]any{
		"action":  "get",
		"success": true,
		"block":   answer,
		// Graph-focusable? Membership in the retrieval allowlist the ego
		// route serves (Set.GraphVisible). The UI hides "open in graph" for
		// excluded types (system-meta, checkpoint, …) — a focus on those
		// would 404 with "Block not found". Type verdict only: GetBlock above
		// honours block grants, the ego route does not yet (graph.go passes
		// nil grants), so a block visible only through a grant still reads
		// true here and 404s on ego.
		// An archived block (#201, include_archived) is never an ego focus:
		// the graph reads live blocks only.
		"graph_visible": graphVisible(types, block.TypeName) && !block.Archived,
	})
}

// graphVisible reports whether a block of the given type can be the focus of
// the graph ego route. An unwired registry (nil snapshot — test wiring only,
// cmd/ctxd always passes one) answers true: like untrustedOf's nil arm it
// keeps the pre-flag answer. Once wired, excluded types answer false.
func graphVisible(types *blocktype.Set, typeName string) bool {
	if types == nil {
		return true
	}
	return types.GraphVisible(typeName)
}

func (h *ManageHandler) handleListCategories(w http.ResponseWriter, r *http.Request, ar *auth.AuthResult) {
	ctx := r.Context()
	reqID := RequestIDFromContext(ctx)

	categories, err := store.ListCategories(ctx, h.pool, ar.ReadScopes)
	if err != nil {
		logRequestError(ctx, "manage: list-categories error", "error", err, "request_id", reqID)
		writeJSON(w, http.StatusInternalServerError, map[string]any{
			"success": false, "error": "Internal server error",
		})
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"action":     "list-categories",
		"success":    true,
		"categories": categories,
	})
}

func (h *ManageHandler) handleListMeta(w http.ResponseWriter, r *http.Request, ar *auth.AuthResult, req manageRequest) {
	ctx := r.Context()
	reqID := RequestIDFromContext(ctx)

	// #212: the position to go on from, the next_after of a cut answer. A
	// value that is not an object of those three keys (another cursor's
	// shape, a string) is a caller error, never a silent first page — a
	// client sending it page after page would loop on page 1. {} is the
	// first page, as the search cursor's {} is.
	var after *store.ListMetaCursor
	if len(req.After) > 0 && string(req.After) != "null" {
		after = &store.ListMetaCursor{}
		if err := decodeExact(req.After, after); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{
				"success": false, "error": "after must be the next_after of a previous list-meta answer",
			})
			return
		}
	}

	// WF T10: opt-in server-side type filters; block_roles_exclude is the
	// legacy alias for types_exclude — both present ⇒ union (see manageRequest).
	blocks, more, err := store.ListMeta(ctx, h.pool, ar.ReadScopes, req.Types, unionExcludes(req.TypesExclude, req.BlockRolesExclude), after)
	if err != nil {
		logRequestError(ctx, "manage: list-meta error", "error", err, "request_id", reqID)
		writeJSON(w, http.StatusInternalServerError, map[string]any{
			"success": false, "error": "Internal server error",
		})
		return
	}

	resp := map[string]any{
		"action":  "list-meta",
		"success": true,
		"blocks":  blocks,
	}
	// #212: an answer cut at store.ListMetaMaxRows says so and names the
	// position to go on from; a complete one keeps the three keys it had.
	if more && len(blocks) > 0 {
		last := blocks[len(blocks)-1]
		resp["truncated"] = true
		resp["next_after"] = store.ListMetaCursor{Category: last.Category, Title: last.Title, Scope: last.Scope}
	}
	writeJSON(w, http.StatusOK, resp)
}

// updateClaimReject is the manage-update entry into the I7 claim gates: the
// category it moves the block INTO (S2), the provenance key it would plant
// (S3) and the type it asserts (S1 + the WF T10 registry check, fail-closed on
// an unwired registry). nil = admissible.
//
// It exists because manage-update is a claim surface that D-01 §4.3.1 does not
// name — `data.Type`, `data.Category` and `data.Metadata` reach
// store.UpdateBlock from the same client JSON that /api/store takes them from,
// so leaving the gates off this path would have made the invariant a property
// of the verb a client picks.
//
// It DELEGATES rather than re-implements (W01-2a Nachbesserung, review finding
// #6): its own copy ran type-before-category and answered 422 where
// /api/store answered 403 for the identical payload. An absent pointer becomes
// the empty value, which claimReject reads as "not part of this write".
//
// The empty parent argument is the literal shape of this surface: manage-update
// has no parent field and cannot give a block one, so a required-parent type
// stays unclaimable here — the deliberate consequence T02-11 recorded, unchanged
// by the parent_id NZ-3 added to /api/store.
//
// `"type": ""` is refused before the delegation (issue #280, point 2). The
// pointer is set, so the store would write type_name = '' with
// type_source = 'manual': a block outside every type list of the registry that
// the classifier never repairs, because it re-types only auto rows. The
// empty-value convention above is claimReject's reading of an ABSENT field; a
// present empty one is a claim of no type, and there is no such type.
func (h *ManageHandler) updateClaimReject(ctx context.Context, data store.UpdateBlockData) *writeReject {
	var set *blocktype.Set
	if h.blocktypes != nil {
		set = h.blocktypes.SnapshotForRequest(ctx)
	}
	return updateClaimRejectSet(set, data)
}

// updateClaimRejectSet is updateClaimReject over a registry snapshot the
// caller already holds: the update items of a block batch (issue #211) run
// the manage-update verdict through it, against the batch's one snapshot.
func updateClaimRejectSet(set *blocktype.Set, data store.UpdateBlockData) *writeReject {
	if data.Type != nil && *data.Type == "" {
		return classUnknownType.reject(emptyTypeMsg)
	}
	return claimReject(set, strOrEmpty(data.Category), strOrEmpty(data.Type), "", updateMetadataClaim(data.Metadata, data.MetadataMerge))
}

// writeUpdateFailure renders a failed by-id block write on the manage surface
// (update, delete, guard-resolve): the I7/S3 sentinel as 403
// provenance_protected, an update onto another active block's identity and a
// re-type of a comment or an issue as 409 constraint
// (issues #227 and #280; coded envelopes, because the classes are new here),
// every other fault as the surface's historical uncoded 500 — recoding the
// manage handlers' existing envelopes is explicitly out of scope (errcode.go's
// SCOPE note). Neither refusal writes a log line of its own: each is the
// caller's input, not a server fault, and the request log already carries its
// status. attrs go into the fault's line: the update passes its write
// outcome (issue #453).
func writeUpdateFailure(w http.ResponseWriter, err error, reqID string, attrs ...any) {
	if rej := updateFailureReject(err); rej != nil {
		writeJSONReject(w, rej)
		return
	}
	logResponseError(w, "manage: block write error", append([]any{"error", err, "request_id", reqID}, attrs...)...)
	writeJSON(w, http.StatusInternalServerError, map[string]any{
		"success": false, "error": "Internal server error",
	})
}

func (h *ManageHandler) handleUpdate(w http.ResponseWriter, r *http.Request, ar *auth.AuthResult, req manageRequest) {
	ctx := r.Context()
	reqID := RequestIDFromContext(ctx)

	if req.ID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{
			"success": false, "error": "Missing required field: id",
		})
		return
	}
	if len(req.Data) == 0 {
		writeJSON(w, http.StatusBadRequest, map[string]any{
			"success": false, "error": "Missing required field: data",
		})
		return
	}

	var data store.UpdateBlockData
	if err := json.Unmarshal(req.Data, &data); err != nil {
		slog.Warn("manage: invalid update data", "error", err, "request_id", reqID)
		writeJSON(w, http.StatusBadRequest, map[string]any{
			"success": false, "error": "Invalid data format",
		})
		return
	}

	// Issue #519: a patch that names no field ({"metadata": null} and the
	// like) is the batch's missing_fields, not the store's "no fields".
	if updatePatchEmpty(data) {
		writeJSONReject(w, classMissingFields.reject(nothingToUpdateMsg))
		return
	}
	// Issue #406: the field combinations an update cannot mean (content beside
	// edits, metadata beside metadata_merge, a malformed edit) — the 400 of a
	// payload this action does not take, before anything is resolved.
	if err := store.CheckUpdatePatch(data); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{
			"success": false, "error": err.Error(),
		})
		return
	}

	// Size limits (match context_store.go limits).
	if msg := blockSizeLimit(strOrEmpty(data.Category), strOrEmpty(data.Title), strOrEmpty(data.Content), data.Tags); msg != "" {
		writeJSON(w, http.StatusRequestEntityTooLarge, map[string]any{
			"success": false, "error": msg,
		})
		return
	}

	// What this update may CLAIM: the type (WF T10; the MCP update tool reaches
	// the same verdict through claimReject since issue #203 —
	// registry-validated, fail-closed, an unwired registry rejects instead of
	// writing an unvalidated name; the store then sets type_source='manual',
	// which permanently overrides the auto-classifier) and, since W01-2a, the
	// two I7 gates riding on the same two fields (S1 derived type, S2 derived
	// category).
	if rej := h.updateClaimReject(ctx, data); rej != nil {
		writeJSONReject(w, rej)
		return
	}

	// Scope write restriction on update — the target scope must be one the key
	// may write (writableBlockScopes, same gate as /api/store create).
	if data.Scope != nil {
		if !contains(writableBlockScopes(ar), *data.Scope) {
			writeJSON(w, http.StatusForbidden, map[string]any{
				"success": false, "error": "Cannot set scope to requested value",
			})
			return
		}
	}

	// Resolve within the write-eligible scopes (home_scope ∪ shared-if-allowed):
	// a full UUID is unambiguous and the scope set is the permission filter; a
	// partial id disambiguates over the same set (ambiguity → matches list).
	// grantedBlockIDs nil: a block grant is read-only (design/07 §2.5) and MUST
	// NOT widen a write path's candidate set.
	resolvedID, matches, err := store.ResolveBlockID(ctx, h.pool, req.ID, writableBlockScopes(ar), nil)
	if err != nil {
		if errors.Is(err, store.ErrAmbiguousID) {
			writeJSON(w, http.StatusConflict, map[string]any{
				"action":  "update",
				"success": false,
				"error":   "Ambiguous id prefix — re-specify with a longer prefix or full id",
				"matches": matches,
			})
			return
		}
		if strings.Contains(err.Error(), "prefix must be at least") {
			writeJSON(w, http.StatusBadRequest, map[string]any{
				"success": false, "error": err.Error(),
			})
			return
		}
		logRequestError(ctx, "manage: resolve id error", "error", err, "request_id", reqID)
		writeJSON(w, http.StatusInternalServerError, map[string]any{
			"success": false, "error": "Internal server error",
		})
		return
	}
	if resolvedID == "" {
		writeJSON(w, http.StatusOK, map[string]any{
			"success": false, "error": "Block not found",
		})
		return
	}

	if rej := sensitivityGuardReject(ctx, h.pool, ar, reqID, resolvedID, &data); rej != nil {
		writeJSONReject(w, rej) // with its code, as the store's refusal (issue #547)
		return
	}

	// Issue #519: the update is a write of the key's budget (update_budget.go).
	budget, err := updateWriteBudget(ctx, h.pool, h.cfg, ar)
	if err != nil {
		writeJSONReject(w, writeLimitReject(ctx, err, reqID))
		return
	}
	block, _, err := store.UpdateBlockBooked(ctx, h.pool, resolvedID, data, writableBlockScopes(ar), budget)
	if rej := updateBudgetReject(err); rej != nil {
		writeJSONReject(w, rej)
		return
	}
	if err != nil {
		writeUpdateFailure(w, err, reqID, "write_outcome", writeOutcome(err))
		return
	}
	if block == nil {
		writeJSON(w, http.StatusOK, map[string]any{
			"success": false, "error": "Block not found",
		})
		return
	}

	finishBlockUpdate(ctx, h.pool, h.blocktypes, data, block, reqID)

	writeJSON(w, http.StatusOK, map[string]any{
		"action":  "update",
		"success": true,
		"block":   block,
	})
}

// strOrEmpty dereferences an optional update field for the shared size check.
func strOrEmpty(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// sensitivityGuardReject enforces the F3 §3.5 downgrade guard on a block
// update: lowering has the same flow direction as a backend trust elevation —
// more content may reach less trusted backends — and carries the same
// friction (confirm flag + metadata audit who/when/from→to). Upgrades stay
// free. Its verdict is a rejection class: an invalid level (invalid_sensitivity), a downgrade without its
// confirm flag (missing_fields — the flag is what the remedy adds) and a read
// fault (internal), each with the status and the message manage update has
// always answered. nil = proceed; a confirm sets data.SensitivityAudit, the
// audit entry's proposal. The update items of a block batch (issue #211) run it
// as manage update does.
//
// Its read is the early answer, not the decision (issue #547): a raise
// committed between it and the write would let an update without the confirm
// lower the block. The store decides again on the row its write holds
// (store.SensitivityDowngradeError, answered by updateFailureReject with the
// same refusal) and writes the audit entry only for the downgrade it makes,
// from the level that held.
func sensitivityGuardReject(ctx context.Context, pool *pgxpool.Pool, ar *auth.AuthResult, reqID, resolvedID string, data *store.UpdateBlockData) *writeReject {
	if data.Sensitivity == nil {
		return nil
	}
	newSens := backends.Sensitivity(*data.Sensitivity)
	if !backends.ValidSensitivity(newSens) {
		return classInvalidSensitivity.reject("Invalid sensitivity: must be credentials|personal|internal|public")
	}
	curSens, found, err := store.GetBlockSensitivity(ctx, pool, resolvedID, writableBlockScopes(ar))
	if err != nil {
		logRequestError(ctx, "manage: sensitivity read error", "error", err, "request_id", reqID)
		return classInternal.reject("Internal server error")
	}
	if data.ConfirmSensitivityDowngrade {
		data.SensitivityDowngraded = sensitivityDowngradeLine(ar, reqID, resolvedID)
		// The audit entry's proposal: the store writes it only for a
		// downgrade of the level it holds the row at, with that level as
		// "from" (issue #547) — this read is not under the write's lock.
		data.SensitivityAudit = map[string]any{
			"by":   ar.ApiKeyID,
			"at":   time.Now().UTC().Format(time.RFC3339),
			"from": string(curSens),
			"to":   string(newSens),
		}
	}
	if !found || newSens.Rank() >= curSens.Rank() {
		return nil
	}
	if !data.ConfirmSensitivityDowngrade {
		return sensitivityDowngradeReject(curSens, newSens)
	}
	return nil
}

// sensitivityDowngradeLine is the WARN line of a confirmed downgrade, written
// by the store's report (UpdateBlockData.SensitivityDowngraded) once the
// downgrade committed, with the level the store held the row at (issue #547:
// the line came from the handler's read before the write — it named that
// level, 1 191 lines "from=internal" for blocks the audit entry said were
// "credentials", and a downgrade decided only under the lock got no line).
func sensitivityDowngradeLine(ar *auth.AuthResult, reqID, resolvedID string) func(from, to backends.Sensitivity) {
	return func(from, to backends.Sensitivity) {
		slog.Warn("manage: confirmed sensitivity downgrade",
			"block_id", resolvedID, "from", string(from), "to", string(to),
			"api_key_id", ar.ApiKeyID, "request_id", reqID)
	}
}

func (h *ManageHandler) handleDelete(w http.ResponseWriter, r *http.Request, ar *auth.AuthResult, req manageRequest) {
	ctx := r.Context()
	reqID := RequestIDFromContext(ctx)

	if req.ID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{
			"success": false, "error": "Missing required field: id",
		})
		return
	}

	// Resolve within the write-eligible scopes — see handleUpdate for rationale.
	// grantedBlockIDs nil: a read-only block grant must not widen a delete path.
	resolvedID, matches, err := store.ResolveBlockID(ctx, h.pool, req.ID, writableBlockScopes(ar), nil)
	if err != nil {
		if errors.Is(err, store.ErrAmbiguousID) {
			writeJSON(w, http.StatusConflict, map[string]any{
				"action":  "delete",
				"success": false,
				"error":   "Ambiguous id prefix — re-specify with a longer prefix or full id",
				"matches": matches,
			})
			return
		}
		if strings.Contains(err.Error(), "prefix must be at least") {
			writeJSON(w, http.StatusBadRequest, map[string]any{
				"success": false, "error": err.Error(),
			})
			return
		}
		logRequestError(ctx, "manage: resolve id error", "error", err, "request_id", reqID)
		writeJSON(w, http.StatusInternalServerError, map[string]any{
			"success": false, "error": "Internal server error",
		})
		return
	}
	if resolvedID == "" {
		writeJSON(w, http.StatusOK, map[string]any{
			"success": false, "error": "Block not found",
		})
		return
	}

	block, err := store.DeleteBlock(ctx, h.pool, resolvedID, writableBlockScopes(ar))
	if err != nil {
		// I7/S3: a derivative is not client-archivable either — 403, decided in
		// the store's WHERE. Same renderer as the update path.
		writeUpdateFailure(w, err, reqID, "write_outcome", writeOutcome(err))
		return
	}
	if block == nil {
		writeJSON(w, http.StatusOK, map[string]any{
			"success": false, "error": "Block not found",
		})
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"action":  "delete",
		"success": true,
		"deleted": block,
	})
}

func (h *ManageHandler) handleGuardList(w http.ResponseWriter, r *http.Request, ar *auth.AuthResult, req manageRequest) {
	ctx := r.Context()
	reqID := RequestIDFromContext(ctx)

	limit := req.Limit
	if limit <= 0 {
		limit = 50
	}

	items, err := store.GuardList(ctx, h.pool, ar.ReadScopes, req.Category, req.Status, req.Types, limit)
	if err != nil {
		logRequestError(ctx, "manage: guard-list error", "error", err, "request_id", reqID)
		writeJSON(w, http.StatusInternalServerError, map[string]any{
			"success": false, "error": "Internal server error",
		})
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"action":  "guard-list",
		"success": true,
		"count":   len(items),
		"blocks":  items,
	})
}

func (h *ManageHandler) handleGuardStats(w http.ResponseWriter, r *http.Request, ar *auth.AuthResult) {
	ctx := r.Context()
	reqID := RequestIDFromContext(ctx)

	// pending_count and dirty_since: the blocks the guard still has to check
	// within the caller's read scopes, counted now (issue #341, migration
	// 181) — the read scopes of the block numbers of this answer.
	// last_guard_at and write_log_entries stay server-wide, as before.
	// write_log_entries counts the rows of context_write_log that stand: with
	// scheduler.writelog_retention_days set (issue #277), the rows inside the
	// horizon (and those the janitor has not reached yet), not every decision
	// ever logged.
	stats, err := store.GetGuardStats(ctx, h.pool, ar.ReadScopes)
	var (
		pending, otherModel int
		dirtySince          *time.Time
	)
	if err == nil {
		pending, dirtySince, err = guard.PendingStats(ctx, h.pool, ar.ReadScopes, h.guardCheckTypes())
	}
	// pending_other_model: of those, the blocks that wait because their
	// vector is of another model than the one the serving pointer names
	// (issue #651, point 1) — the guard neither checks them nor takes them
	// as candidates until a vector of the serving model replaces theirs or
	// a rollback makes their model the serving one again. 0 without a
	// pointer.
	if err == nil {
		otherModel, _, err = guard.PendingOtherModel(ctx, h.pool, ar.ReadScopes, h.guardCheckTypes())
	}
	if err != nil {
		logRequestError(ctx, "manage: guard-stats error", "error", err, "request_id", reqID)
		writeJSON(w, http.StatusInternalServerError, map[string]any{
			"success": false, "error": "Internal server error",
		})
		return
	}

	// deferred_verdicts: the verdicts this process's guard runs left pending
	// without an error because writing them meant waiting for another
	// transaction (issue #547, guard.DeferredVerdicts) — since its start and
	// in its last committed run; per process, like the log lines they replace
	// as the only trace.
	deferredSinceStart, deferredLastRun := guard.DeferredVerdicts()
	resp := map[string]any{
		"action":              "guard-stats",
		"success":             true,
		"total_blocks":        stats.TotalBlocks,
		"active":              stats.Active,
		"clean":               stats.Clean,
		"needs_review":        stats.NeedsReview,
		"near_duplicate":      stats.NearDuplicate,
		"unchecked":           stats.Unchecked,
		"archived_dups":       stats.ArchivedDups,
		"verdict_archived":    stats.VerdictArchived,
		"verdict_exhausted":   stats.VerdictExhausted,
		"verdict_waiting":     stats.VerdictWaiting,
		"write_log_entries":   stats.WriteLogEntries,
		"dirty_since":         dirtySince,
		"last_guard_at":       stats.LastGuardAt,
		"pending_count":       pending,
		"pending_other_model": otherModel,
		"deferred_verdicts": map[string]any{
			"since_start": deferredSinceStart,
			"last_run":    deferredLastRun,
		},
	}
	// verdict_last_pass_at, verdict_skipped_passes: when a verdict pass last
	// started on this store, in this process or announced by another ctxd
	// (null before the first since this one started), and how many passes in
	// a row this process has skipped since its own last one for interactive
	// demand (issues #673 and #691, guard.VerdictPasses). Only a
	// server-admin's answer carries them (issue #691): they speak of the
	// instances, not of the caller's read scopes, and a growing count of
	// skipped passes tells whoever reads it that somebody's requests keep
	// the instance busy.
	if ar.IsAdmin {
		verdictLast, verdictSkipped := guard.VerdictPasses()
		var verdictLastAt *time.Time
		if !verdictLast.IsZero() {
			at := verdictLast.UTC()
			verdictLastAt = &at
		}
		resp["verdict_last_pass_at"] = verdictLastAt
		resp["verdict_skipped_passes"] = verdictSkipped
	}
	writeJSON(w, http.StatusOK, resp)
}

func (h *ManageHandler) handleGuardResolve(w http.ResponseWriter, r *http.Request, ar *auth.AuthResult, req manageRequest) {
	ctx := r.Context()
	reqID := RequestIDFromContext(ctx)

	// Parse resolution (and the optional batch id list) from data.
	var resolveData struct {
		Resolution string   `json:"resolution"`
		IDs        []string `json:"ids"`
	}
	if len(req.Data) > 0 {
		if err := json.Unmarshal(req.Data, &resolveData); err != nil {
			slog.Warn("manage: invalid resolve data", "error", err, "request_id", reqID)
			writeJSON(w, http.StatusBadRequest, map[string]any{
				"success": false, "error": "Invalid data format",
			})
			return
		}
	}

	if req.ID == "" && len(resolveData.IDs) == 0 {
		writeJSON(w, http.StatusBadRequest, map[string]any{
			"success": false, "error": "Missing required field: id (or data.ids)",
		})
		return
	}
	if req.ID != "" && len(resolveData.IDs) > 0 {
		writeJSON(w, http.StatusBadRequest, map[string]any{
			"success": false, "error": "Provide either id or data.ids, not both",
		})
		return
	}

	if resolveData.Resolution != "archive" && resolveData.Resolution != "keep" && resolveData.Resolution != store.GuardResolutionRetry {
		writeJSON(w, http.StatusBadRequest, map[string]any{
			"success": false, "error": "Resolution must be 'archive', 'keep' or 'retry'",
		})
		return
	}

	// Batch path: every id is accounted for (resolved or skipped+reason);
	// the single-id wire shape below stays byte-identical.
	if len(resolveData.IDs) > 0 {
		resolved, skipped, err := store.GuardResolveBatch(ctx, h.pool, resolveData.IDs, resolveData.Resolution, writableBlockScopes(ar))
		if rej := writeConflictReject(err); rej != nil {
			writeJSONReject(w, rej)
			return
		}
		if err != nil {
			logRequestError(ctx, "manage: guard-resolve batch error", "error", err, "write_outcome", writeOutcome(err), "request_id", reqID)
			writeJSON(w, http.StatusInternalServerError, map[string]any{
				"success": false, "error": "Internal server error",
			})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"action":         "guard-resolve",
			"success":        true,
			"resolution":     resolveData.Resolution,
			"resolved_count": len(resolved),
			"skipped_count":  len(skipped),
			"resolved":       resolved,
			"skipped":        skipped,
		})
		return
	}

	block, err := store.GuardResolve(ctx, h.pool, req.ID, resolveData.Resolution, writableBlockScopes(ar))
	if errors.Is(err, store.ErrGuardKeepTwin) {
		writeJSON(w, http.StatusConflict, map[string]any{"success": false, "error": err.Error()})
		return
	}
	if err != nil {
		// I7/S3: guard-resolve 'archive' is the second archive verb — a
		// derivative is not archivable through it either (403, not 500). One
		// statement: statementOutcome.
		writeUpdateFailure(w, err, reqID, "write_outcome", statementOutcome(err))
		return
	}
	if block == nil {
		writeJSON(w, http.StatusOK, map[string]any{
			"success": false, "error": "Block not found",
		})
		return
	}

	// Map guard_status to resolution string for response.
	resolution := "keep"
	switch {
	case resolveData.Resolution == store.GuardResolutionRetry:
		resolution = store.GuardResolutionRetry
	case block.GuardStatus == "archived_dup":
		resolution = "archive"
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"action":     "guard-resolve",
		"success":    true,
		"resolved":   block,
		"resolution": resolution,
	})
}

func (h *ManageHandler) handleDreamStats(w http.ResponseWriter, r *http.Request, ar *auth.AuthResult) {
	ctx := r.Context()
	// ONE policy snapshot per request (WF T8): all three counters read the
	// same dream-linkable allowlist generation.
	linkable := h.dreamLinkableTypes(ctx)
	total, checked, linked, pendingRecheck, err := dream.Stats(ctx, h.pool, ar.ReadScopes, linkable)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{
			"success": false, "error": "dream stats failed",
		})
		return
	}
	queue, err := dream.QueueDepth(ctx, h.pool, ar.ReadScopes, linkable)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{
			"success": false, "error": "dream queue depth failed",
		})
		return
	}
	// The request's one config snapshot (§2.3) — dream-stats is the only
	// manage action that consumes config, so the read lives here, not in the
	// dispatch. The rendered policy is the generation currently in effect.
	backoff, err := dream.ComputeBackoffStats(ctx, h.pool, ar.ReadScopes, linkable, h.cfg.Snapshot().DreamBackoff()) //nolint:forbidigo // MT 06 BLIND: dream back-off is a server-global scheduler policy (the dream loop is process-wide), not tenant-scoped.
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{
			"success": false, "error": "dream backoff stats failed",
		})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"action":          "dream-stats",
		"success":         true,
		"total_blocks":    total,
		"dream_checked":   checked,
		"dream_links":     linked,
		"coverage_pct":    float64(checked) / float64(max(total, 1)) * 100,
		"unchecked":       total - checked,
		"pending_recheck": pendingRecheck,
		// Actionable backlog (PickBlock eligibility) + incoming-load forecast.
		"queue": queue,
		// Active back-off policy + corpus maturity distribution (how far blocks have cooled off).
		"backoff": backoff,
	})
}

func (h *ManageHandler) handleDreamReview(w http.ResponseWriter, r *http.Request, ar *auth.AuthResult) {
	ctx := r.Context()

	// 1. Stats overview.
	total, checked, linked, pendingRecheck, err := dream.Stats(ctx, h.pool, ar.ReadScopes, h.dreamLinkableTypes(ctx))
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{
			"success": false, "error": "dream review failed",
		})
		return
	}

	// 2. Low-confidence links (candidates for human review).
	lowConfLinks, err := h.fetchLowConfidenceLinks(ctx, ar)
	if err != nil {
		slog.Warn("dream-review: low confidence fetch failed", "error", err)
	}

	// 3. Supersedes pairs.
	supersedesPairs, err := h.fetchSupersedesPairs(ctx, ar)
	if err != nil {
		slog.Warn("dream-review: supersedes fetch failed", "error", err)
	}

	// 4. Recently checked blocks (last 10).
	recentBlocks, err := h.fetchRecentDreamBlocks(ctx, ar)
	if err != nil {
		slog.Warn("dream-review: recent blocks fetch failed", "error", err)
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"action":           "dream-review",
		"success":          true,
		"total_blocks":     total,
		"dream_checked":    checked,
		"dream_links":      linked,
		"pending_recheck":  pendingRecheck,
		"low_confidence":   lowConfLinks,
		"supersedes_pairs": supersedesPairs,
		"recent_checked":   recentBlocks,
	})
}

func (h *ManageHandler) fetchLowConfidenceLinks(ctx context.Context, ar *auth.AuthResult) ([]map[string]any, error) {
	// NOT pinned (M119): a pinned link IS the completed human review — it has
	// no business re-appearing in the candidate queue, however low the LLM's
	// self-assessment was.
	rows, err := h.pool.Query(ctx,
		`SELECT dl.source_block_id::text, dl.target_block_id::text, dl.relationship,
			dl.raw_confidence, dl.confidence, dl.scope, dl.rationale,
			s.title AS source_title, t.title AS target_title
		FROM context_dream_links dl
		JOIN context_blocks s ON s.id = dl.source_block_id
		JOIN context_blocks t ON t.id = dl.target_block_id
		WHERE dl.raw_confidence < 0.7
		  AND NOT dl.pinned
		  AND dl.scope = ANY($1::text[])
		ORDER BY dl.raw_confidence ASC
		LIMIT 20`,
		ar.ReadScopes,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var results []map[string]any
	for rows.Next() {
		var sourceID, targetID, rel, scope, sourceTitle, targetTitle string
		var rationale *string
		var rawConfidence, confidence float64
		if err := rows.Scan(&sourceID, &targetID, &rel, &rawConfidence, &confidence, &scope, &rationale, &sourceTitle, &targetTitle); err != nil {
			return nil, err
		}
		results = append(results, map[string]any{
			"source_id":      sourceID,
			"target_id":      targetID,
			"relationship":   rel,
			"raw_confidence": rawConfidence,
			"confidence":     confidence,
			"rationale":      rationale,
			"source_title":   sourceTitle,
			"target_title":   targetTitle,
		})
	}
	return results, rows.Err()
}

func (h *ManageHandler) fetchSupersedesPairs(ctx context.Context, ar *auth.AuthResult) ([]map[string]any, error) {
	rows, err := h.pool.Query(ctx,
		`SELECT dl.source_block_id::text, dl.target_block_id::text,
			dl.confidence, dl.pinned, dl.rationale,
			s.title AS source_title, s.quality_score AS source_quality,
			t.title AS target_title, t.quality_score AS target_quality
		FROM context_dream_links dl
		JOIN context_blocks s ON s.id = dl.source_block_id
		JOIN context_blocks t ON t.id = dl.target_block_id
		WHERE dl.relationship = 'supersedes'
		  AND dl.scope = ANY($1::text[])
		ORDER BY dl.confidence DESC
		LIMIT 20`,
		ar.ReadScopes,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var results []map[string]any
	for rows.Next() {
		var sourceID, targetID, sourceTitle, targetTitle string
		var rationale *string
		var pinned bool
		var confidence, sourceQuality, targetQuality float64
		if err := rows.Scan(&sourceID, &targetID, &confidence, &pinned, &rationale, &sourceTitle, &sourceQuality, &targetTitle, &targetQuality); err != nil {
			return nil, err
		}
		// Welle 46 Convention-Switch (2026-05-22): "A supersedes B" → A=source=newer,
		// B=target=outdated. Source is the new replacement, target is the retired block.
		// source_id/target_id/relationship are the resolve identifiers for
		// dream-link-resolve (additive — the new_/old_ shape stays untouched).
		results = append(results, map[string]any{
			"new_block_id": sourceID,
			"new_title":    sourceTitle,
			"new_quality":  sourceQuality,
			"old_block_id": targetID,
			"old_title":    targetTitle,
			"old_quality":  targetQuality,
			"confidence":   confidence,
			"source_id":    sourceID,
			"target_id":    targetID,
			"relationship": "supersedes",
			"pinned":       pinned,
			"rationale":    rationale,
		})
	}
	return results, rows.Err()
}

func (h *ManageHandler) fetchRecentDreamBlocks(ctx context.Context, ar *auth.AuthResult) ([]map[string]any, error) {
	rows, err := h.pool.Query(ctx,
		`SELECT cb.id::text, cb.title, cb.category, cb.quality_score, cb.dream_checked_at,
			COALESCE(lc.cnt, 0)::int AS link_count
		FROM context_blocks cb
		LEFT JOIN (
			SELECT block_id, count(*) AS cnt FROM (
				SELECT source_block_id AS block_id FROM context_dream_links
				UNION ALL
				SELECT target_block_id AS block_id FROM context_dream_links
			) sub GROUP BY block_id
		) lc ON lc.block_id = cb.id
		WHERE cb.dream_checked_at IS NOT NULL
		  AND NOT cb.is_archived
		  AND cb.scope = ANY($1::text[])
		ORDER BY cb.dream_checked_at DESC
		LIMIT 10`,
		ar.ReadScopes,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var results []map[string]any
	for rows.Next() {
		var id, title, category string
		var quality float64
		var checkedAt time.Time
		var linkCount int
		if err := rows.Scan(&id, &title, &category, &quality, &checkedAt, &linkCount); err != nil {
			return nil, err
		}
		results = append(results, map[string]any{
			"id":            id,
			"title":         title,
			"category":      category,
			"quality_score": quality,
			"dream_checked": checkedAt.Format(time.RFC3339),
			"link_count":    linkCount,
		})
	}
	return results, rows.Err()
}

func (h *ManageHandler) handleDreamMode(w http.ResponseWriter, _ *http.Request, req manageRequest) {
	if h.dreamController == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{
			"success": false, "error": "Dream not enabled",
		})
		return
	}

	// No data = return current mode.
	if len(req.Data) == 0 || string(req.Data) == "null" {
		mode, interval := h.dreamController.GetDreamMode()
		writeJSON(w, http.StatusOK, map[string]any{
			"success":  true,
			"mode":     dreamModeStr(mode),
			"interval": interval.Seconds(),
		})
		return
	}

	var data struct {
		Mode     string `json:"mode"`
		Interval int    `json:"interval"` // seconds, 0 = default
	}
	if err := json.Unmarshal(req.Data, &data); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{
			"success": false, "error": "Invalid data: expected {mode, interval}",
		})
		return
	}

	var mode int32
	switch data.Mode {
	case "on":
		mode = 0 // DreamModeOn
	case "throttled":
		mode = 1 // DreamModeThrottled
	case "off":
		mode = 2 // DreamModeOff
	default:
		writeJSON(w, http.StatusBadRequest, map[string]any{
			"success": false, "error": "Invalid mode: use on, throttled, or off",
		})
		return
	}

	var interval time.Duration
	if data.Interval > 0 {
		interval = time.Duration(data.Interval) * time.Second
	}

	h.dreamController.SetDreamMode(mode, interval)
	_, currentInterval := h.dreamController.GetDreamMode()

	// as_of is the merge floor (U01-W7, §4.5-4): the DreamTile splices this
	// mutation answer into the held status instead of a stale reload, and the
	// client's asOfFloor needs a timestamp to order it against late SSE frames.
	// Server time here (the mode flip is in-memory + immediate, no reload).
	writeJSON(w, http.StatusOK, map[string]any{
		"success":  true,
		"mode":     data.Mode,
		"interval": currentInterval.Seconds(),
		"as_of":    serverNow(),
	})
}

func dreamModeStr(mode int32) string {
	switch mode {
	case 1:
		return "throttled"
	case 2:
		return "off"
	default:
		return "on"
	}
}

func (h *ManageHandler) handleMCPClientCreate(w http.ResponseWriter, r *http.Request, ar *auth.AuthResult, req manageRequest) {
	var data struct {
		Label string `json:"label"`
		// redirect_uris (02-W2, §4a′): the pre-registration allowlist 03 will
		// match exactly. Optional today — clients registered without it keep
		// '{}' and the static S2 allowlist until 03 enforcement (then a
		// redirect-less client matches nothing, by design).
		RedirectURIs []string `json:"redirect_uris"`
	}
	if len(req.Data) > 0 {
		_ = json.Unmarshal(req.Data, &data)
	}
	if data.Label == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"success": false, "error": "label is required"})
		return
	}
	for _, uri := range data.RedirectURIs {
		if err := validateRegisteredRedirectURI(uri); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"success": false, "error": err.Error()})
			return
		}
	}

	client, secret, err := store.RegisterOAuthClient(r.Context(), h.pool, store.RegisterOAuthClientSpec{
		Label:        data.Label,
		RedirectURIs: data.RedirectURIs,
		// Both served grants, stated explicitly: the 097 default
		// '{authorization_code}' predates refresh issuance. /token serves
		// admin clients both grants either way (clientAllowsGrant); the row
		// should say what the client actually gets.
		GrantTypes: []string{"authorization_code", "refresh_token"},
		Source:     "admin",
		CreatedBy:  ar.ApiKeyID,
	})
	if err != nil {
		logRequestError(r.Context(), "manage: create oauth client failed", "error", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"success": false, "error": "internal error"})
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"success":       true,
		"client_id":     client.ClientID,
		"client_secret": secret, // Shown once.
		"label":         client.Label,
		"redirect_uris": client.RedirectURIs,
	})
}

func (h *ManageHandler) handleMCPClientList(w http.ResponseWriter, r *http.Request) {
	clients, err := store.ListOAuthClients(r.Context(), h.pool)
	if err != nil {
		logRequestError(r.Context(), "manage: list oauth clients failed", "error", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"success": false, "error": "internal error"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"success": true, "clients": clients})
}

func (h *ManageHandler) handleMCPClientDelete(w http.ResponseWriter, r *http.Request, req manageRequest) {
	var data struct {
		ClientID string `json:"client_id"`
	}
	if len(req.Data) > 0 {
		_ = json.Unmarshal(req.Data, &data)
	}
	if data.ClientID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"success": false, "error": "client_id is required"})
		return
	}

	deleted, err := store.DeleteOAuthClient(r.Context(), h.pool, data.ClientID)
	if err != nil {
		logRequestError(r.Context(), "manage: delete oauth client failed", "error", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"success": false, "error": "internal error"})
		return
	}
	if !deleted {
		writeJSON(w, http.StatusOK, map[string]any{"success": false, "error": "client not found or already inactive"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"success": true, "deleted": data.ClientID})
}

// firstReservedScope returns the first '_'-prefixed scope among homeScope
// and allowedScopes, or "" if none. The underscore namespace is reserved for
// system sentinels ('_global', migration 051).
func firstReservedScope(homeScope string, allowedScopes []string) string {
	if strings.HasPrefix(homeScope, "_") {
		return homeScope
	}
	for _, s := range allowedScopes {
		if strings.HasPrefix(s, "_") {
			return s
		}
	}
	return ""
}

// firstScopeOutsideTenant returns the first requested scope — homeScope first,
// then allowedScopes in order — that is NOT in ownedScopes, or "" when every
// requested scope is owned. ownedScopes is a tenant's context_tenant_scopes set
// (store.TenantScopes). It is the pure decision behind the T22/05-A5 mint gate
// (Leak-Pfad L3): a non-server-admin may mint keys only for scopes its own tenant
// owns. An empty ownedScopes makes every requested scope "outside" — the
// fail-closed default for a caller whose tenant owns nothing.
func firstScopeOutsideTenant(homeScope string, allowedScopes, ownedScopes []string) string {
	owned := make(map[string]struct{}, len(ownedScopes))
	for _, s := range ownedScopes {
		owned[s] = struct{}{}
	}
	if _, ok := owned[homeScope]; !ok {
		return homeScope
	}
	for _, s := range allowedScopes {
		if _, ok := owned[s]; !ok {
			return s
		}
	}
	return ""
}

// apiKeyCreateRequest is the JSON shape under req.Data for api-key-create.
// home_scope is REQUIRED as of v2.0.0 — empty values yield 400.
//
// TenantID is SERVER-ADMIN ONLY (S2/AM2, design/04 §D-B): only a server-admin
// may target a foreign tenant; a non-server-admin that sets it is rejected 403
// before it can ever bind a key outside its own tenant. There is deliberately NO
// role field — a freshly minted key is ALWAYS 'member' (AM3): owner/admin roles
// arise only via the tenant-create owner bootstrap and the owner-gated
// api-key-update path, never via self-service create.
type apiKeyCreateRequest struct {
	Label         string   `json:"label"`
	HomeScope     string   `json:"home_scope"`
	AllowedScopes []string `json:"allowed_scopes,omitempty"`
	// WriteScopes (078, E4b): explicit scopes the key may WRITE to beyond home_scope.
	// Must be ⊆ allowed_scopes ∪ {home_scope} — validated below (path (a)); the empty
	// default reproduces v4.2.x (home_scope ∪ shared-when-allowed) exactly.
	WriteScopes []string `json:"write_scopes,omitempty"`
	TenantID    string   `json:"tenant_id,omitempty"` // SERVER-ADMIN ONLY
	// ScopeNarrowing (198, Achse 02 C-2): "required" makes the key answer
	// nothing without a per-request narrowing but GET /api/whoami; "" or
	// "optional" mints it as every key before 198.
	ScopeNarrowing string `json:"scope_narrowing,omitempty"`
}

// scopeNarrowingValue validates the scope_narrowing of an api-key-create or
// api-key-update: "" leaves the default (create) or the key's value (update),
// anything but optional and required is refused with 400 before any lookup.
// ok=false means the 400 has been written.
func scopeNarrowingValue(w http.ResponseWriter, v string) (string, bool) {
	switch v {
	case "", auth.ScopeNarrowingOptional, auth.ScopeNarrowingRequired:
		return v, true
	}
	writeJSON(w, http.StatusBadRequest, map[string]any{
		"success": false, "error": "scope_narrowing must be optional or required",
	})
	return "", false
}

func (h *ManageHandler) handleApiKeyCreate(w http.ResponseWriter, r *http.Request, req manageRequest) {
	var data apiKeyCreateRequest
	if len(req.Data) > 0 {
		if err := json.Unmarshal(req.Data, &data); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{
				"success": false, "error": "Invalid data: expected {label, home_scope, allowed_scopes?}",
			})
			return
		}
	}

	if data.Label == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"success": false, "error": "label is required"})
		return
	}
	// v2.0.0 breaking change: home_scope must be explicit. No default to
	// 'private' — callers must declare the tenant boundary at creation time.
	if data.HomeScope == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{
			"success": false,
			"error":   "home_scope is required",
		})
		return
	}
	// Scope-format gate (G03): the '_' prefix is SYSTEM-RESERVED ('_global'
	// is the settings identity sentinel, 051). A key carrying '_global'
	// would collide with the global settings row identity once per-tenant
	// resolution lands. Go-side validation, no DB CHECK (v2.0.0 line).
	// Negatively probed red before the gate (admin_gate_test.go).
	if reserved := firstReservedScope(data.HomeScope, data.AllowedScopes); reserved != "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{
			"success": false,
			"error":   "scope names starting with '_' are reserved: " + reserved,
		})
		return
	}
	narrowing, ok := scopeNarrowingValue(w, data.ScopeNarrowing)
	if !ok {
		return
	}
	if narrowing == "" {
		narrowing = auth.ScopeNarrowingOptional
	}

	ar := AuthResultFromContext(r.Context())
	if ar == nil {
		// Defense in depth — the admin gate already rejected anon callers.
		writeJSON(w, http.StatusUnauthorized, map[string]any{"success": false, "error": "unauthorized"})
		return
	}

	// S2 (design/04 §D-B): resolve and authorize the tenant the key binds to. The
	// helper carries the AM2/T22 gates and writes its own 4xx/5xx response; a true
	// `handled` means it already answered and we must stop. Extracted to keep this
	// handler under the cyclop ceiling (the foreign-target vs self-mint branching
	// would otherwise push it over).
	bindingTenant, handled := h.resolveKeyMintTenant(w, r, data.TenantID,
		append([]string{data.HomeScope}, data.AllowedScopes...), ar)
	if handled {
		return
	}

	// Limits are ALWAYS fetched for the BINDING (target) tenant, NEVER ar.TenantID —
	// otherwise a server-admin targeting tenant B would enforce A's cap. The read is
	// FAIL-CLOSED (S3): a transient error is a 500, never a silent default to
	// unlimited (a pool-exhaustion fault would otherwise void max_keys). An
	// absent/unknown bindingTenant surfaces ErrTenantNotFound here AND again under
	// MintKeyWithQuota's FOR UPDATE — either way a 404, no oracle.
	_, maxKeys, err := store.TenantLimits(r.Context(), h.pool, bindingTenant)
	if errors.Is(err, store.ErrTenantNotFound) {
		writeJSON(w, http.StatusNotFound, map[string]any{"success": false, "error": "tenant not found"})
		return
	}
	if err != nil {
		logRequestError(r.Context(), "manage: tenant limits lookup failed", "error", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"success": false, "error": "internal error"})
		return
	}

	// MT T06: the key is bound to bindingTenant (creator's tenant for a self-mint,
	// the targeted tenant for a server-admin mint). role is FIXED "member" (AM3) —
	// the only create-path role. MintKeyWithQuota enforces the max_keys cap under a
	// context_tenants-row lock (race-tight, active-only), the structural limit a
	// self-service tenant cannot exceed.
	key, plaintext, err := store.MintKeyWithQuota(r.Context(), h.pool,
		data.Label, data.HomeScope, data.AllowedScopes, data.WriteScopes, bindingTenant, "member", narrowing, maxKeys,
		auditStamp(r, ar))
	if err != nil {
		switch {
		case errors.Is(err, store.ErrKeyQuotaExceeded):
			writeJSON(w, http.StatusTooManyRequests, map[string]any{"success": false, "error": "tenant key quota exceeded"})
		case errors.Is(err, store.ErrTenantNotFound):
			writeJSON(w, http.StatusNotFound, map[string]any{"success": false, "error": "tenant not found"})
		case errors.Is(err, store.ErrTenantOffboarding):
			// The binding tenant's delete has begun (issue #593).
			writeJSON(w, http.StatusConflict, map[string]any{"success": false, "error": tenantOffboardingMsg})
		case errors.Is(err, store.ErrWriteScopeNotAllowed):
			// 078 (E4b) path (a): a write_scope ⊄ allowed_scopes ∪ {home_scope} — a
			// blind-writer. Client error, not a 500 (mirrors the reserved-scope 400).
			writeJSON(w, http.StatusBadRequest, map[string]any{"success": false, "error": err.Error()})
		default:
			logRequestError(r.Context(), "manage: create api key failed", "error", err)
			writeJSON(w, http.StatusInternalServerError, map[string]any{"success": false, "error": "internal error"})
		}
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"success":         true,
		"id":              key.ID,
		"label":           key.Label,
		"home_scope":      key.HomeScope,
		"allowed_scopes":  key.AllowedScopes,
		"write_scopes":    key.WriteScopes,    // 078: echoed so the caller sees the effective set.
		"scope_narrowing": key.ScopeNarrowing, // 198: echoed like write_scopes.
		"tenant_role":     key.TenantRole,     // Always 'member' on create (AM3).
		"api_key":         plaintext,          // Shown once.
	})
}

// resolveKeyMintTenant decides, and authorizes, the tenant a freshly minted
// credential binds to (S2, design/04 §D-B) — an api key (api-key-create) or a
// model consumer (model-consumer-create, design/01 §4.6 N12). tenantID is the
// request's tenant_id field, scopes the scopes the credential asks for (an api
// key: home_scope first, then allowed_scopes; a consumer: its tenant_scope, or
// none). It returns the binding tenant and handled=false on success, or "" and
// handled=true once it has written a 4xx/5xx response (the caller must then
// stop). Three cases:
//
//   - tenantID set: SERVER-ADMIN ONLY (AM2). A non-server-admin caller can
//     NEVER target a foreign tenant — it is rejected 403 before the field is ever
//     read as a binding, so the field is dead for it (every value gets the same
//     answer: no existence oracle). The server-admin must still pick scopes the
//     TARGET tenant owns (foreign-target T22 → 403 otherwise), so it cannot mint
//     a cross-tenant credential.
//   - tenantID empty, non-server-admin: the existing self-mint T22 gate —
//     every requested scope must belong to ar.TenantID (403).
//   - tenantID empty, server-admin: self-mint, no T22 (byte-identical to the
//     pre-BE6 server-admin path; §5.4 pausability).
func (h *ManageHandler) resolveKeyMintTenant(w http.ResponseWriter, r *http.Request, tenantID string, scopes []string, ar *auth.AuthResult) (string, bool) {
	if tenantID != "" {
		if !ar.IsServerAdmin() {
			writeJSON(w, http.StatusForbidden, map[string]any{"success": false, "error": "tenant_id is server-admin only"})
			return "", true
		}
		// foreign-target T22: a server-admin minting for tenant B must use B's scopes.
		if h.rejectScopeOutsideTenant(w, r, scopes, tenantID) {
			return "", true
		}
		return tenantID, false
	}
	if !ar.IsServerAdmin() {
		// existing self-mint T22, byte-identical to the pre-BE6 gate (05-A5, L3).
		if h.rejectScopeOutsideTenant(w, r, scopes, ar.TenantID) {
			return "", true
		}
	}
	return ar.TenantID, false
}

// rejectScopeOutsideTenant runs the T22 mint gate (05-A5, Leak-Pfad L3): every
// requested scope must belong to ownerTenant in context_tenant_scopes
// (store.TenantScopes), checked in order (an api key's home_scope first). In
// Modell C the scope→tenant map is the table, NOT the naive home_scope==TenantID
// compare (tenant_id is a UUID, scope is the data discriminator → never
// string-equal). A foreign/unowned scope is privilege escalation into a foreign
// corpus (a key) or a foreign tenant's private backends (a consumer, B9) → 403.
// An empty ownerTenant yields an empty owned set → every scope is "outside" →
// 403 (fail-closed). No requested scope (a consumer without tenant_scope) asks
// for nothing and passes without a lookup. It writes the 403/500 and returns
// true when it has handled the response; false when every requested scope is
// owned and the caller may proceed.
func (h *ManageHandler) rejectScopeOutsideTenant(w http.ResponseWriter, r *http.Request, scopes []string, ownerTenant string) bool {
	if len(scopes) == 0 {
		return false
	}
	owned, err := store.TenantScopes(r.Context(), h.pool, ownerTenant)
	if err != nil {
		logRequestError(r.Context(), "manage: tenant scopes lookup failed", "error", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"success": false, "error": "internal error"})
		return true
	}
	if outside := firstScopeOutsideTenant(scopes[0], scopes[1:], owned); outside != "" {
		writeJSON(w, http.StatusForbidden, map[string]any{
			"success": false,
			"error":   "cannot create keys outside your tenant",
		})
		return true
	}
	return false
}

func (h *ManageHandler) handleApiKeyList(w http.ResponseWriter, r *http.Request, req manageRequest) {
	ar := AuthResultFromContext(r.Context())
	if ar == nil {
		// Defense in depth — the admin gate already rejected anon callers.
		writeJSON(w, http.StatusUnauthorized, map[string]any{"success": false, "error": "unauthorized"})
		return
	}
	tenantFilter, activeOnly := resolveApiKeyListParams(req.Data, ar)
	keys, err := store.ListApiKeys(r.Context(), h.pool, tenantFilter, activeOnly)
	if err != nil {
		logRequestError(r.Context(), "manage: list api keys failed", "error", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"success": false, "error": "internal error"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"success": true, "keys": keys})
}

// resolveApiKeyListParams derives the tenant filter and active-only flag for an
// api-key-list call (design 05 §6.2). A server-admin lists every tenant (empty
// filter); a non-server-admin is scoped to its own tenant (L1 — never enumerate
// foreign keys). active_only defaults to true (the named behavior change): an
// absent field returns only ACTIVE keys, and the full set incl. soft-deleted
// needs an explicit active_only=false (a *bool tells absent from explicit false).
//
// TENANT-DECISION(apikey-list-default): activeOnly=true default chosen
// (partial-index coverage + L1 isolation) — re-decidable to a false default if
// back-compat full-visibility outweighs index coverage.
func resolveApiKeyListParams(rawData json.RawMessage, ar *auth.AuthResult) (tenantFilter string, activeOnly bool) {
	activeOnly = true
	var body struct {
		ActiveOnly *bool `json:"active_only"`
	}
	if len(rawData) > 0 {
		_ = json.Unmarshal(rawData, &body)
	}
	if body.ActiveOnly != nil {
		activeOnly = *body.ActiveOnly
	}
	if !ar.IsServerAdmin() {
		tenantFilter = ar.TenantID
	}
	return tenantFilter, activeOnly
}

func (h *ManageHandler) handleApiKeyDelete(w http.ResponseWriter, r *http.Request, req manageRequest) {
	var data struct {
		ID string `json:"id"`
	}
	if len(req.Data) > 0 {
		_ = json.Unmarshal(req.Data, &data)
	}
	if data.ID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"success": false, "error": "id is required"})
		return
	}
	ar := AuthResultFromContext(r.Context())
	if ar == nil {
		// Defense in depth — the admin gate already rejected anon callers.
		writeJSON(w, http.StatusUnauthorized, map[string]any{"success": false, "error": "unauthorized"})
		return
	}
	// D-D: api-key-delete is the REAL revoke path and is tierTenantAdmin (owner AND
	// admin pass), so the Last-Owner + Owner-Protection riegel must gate it here too.
	// An admin (callerMayManageOwner=false) may not revoke an owner key, and no
	// caller may revoke the last active owner (design/04 §D-D, AM6).
	callerMayManageOwner := ar.IsServerAdmin() || ar.TenantRole.Delegates()
	deleted, err := store.DeleteApiKey(r.Context(), h.pool, data.ID, ar.TenantID, ar.IsServerAdmin(), callerMayManageOwner,
		auditStamp(r, ar))
	if err != nil {
		switch {
		case errors.Is(err, store.ErrOwnerProtected):
			writeJSON(w, http.StatusForbidden, map[string]any{"success": false, "error": "owner key may only be managed by an owner or server-admin"})
		case errors.Is(err, store.ErrServerAdminProtected):
			writeJSON(w, http.StatusForbidden, map[string]any{"success": false, "error": "server-admin key may only be managed by a server-admin"})
		case errors.Is(err, store.ErrLastOwner):
			writeJSON(w, http.StatusConflict, map[string]any{"success": false, "error": "cannot revoke the last active owner of the tenant"})
		default:
			logRequestError(r.Context(), "manage: delete api key failed", "error", err)
			writeJSON(w, http.StatusInternalServerError, map[string]any{"success": false, "error": "internal error"})
		}
		return
	}
	if !deleted {
		// 404-equivalent, uniform for absent / already-inactive / foreign-tenant
		// / malformed — never an existence oracle for another tenant's key (L2).
		writeJSON(w, http.StatusOK, map[string]any{"success": false, "error": "key not found"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"success": true, "deleted": data.ID})
}

// apiKeyUpdateRequest is the JSON shape under req.Data for api-key-update
// (design/04 §D-C). ONLY tenant_role + active are mutable — label / home_scope /
// allowed_scopes are DELIBERATELY excluded (an allowed_scopes change would need
// the T22 analog against the target tenant, and a home_scope change moves the
// key's tenant membership; both out of scope, design/04 §D-C). TenantRole is a
// plain string ("" = leave unchanged); Active is a *bool so an absent field
// ("leave unchanged") is distinct from an explicit false (the present-flag).
type apiKeyUpdateRequest struct {
	ID         string `json:"id"`
	TenantRole string `json:"tenant_role,omitempty"`
	Active     *bool  `json:"active,omitempty"`
	// WriteScopes (078, E4b): a *[]string so absent ("leave unchanged") is distinct
	// from an explicit [] ("clear the set"). Validated ⊆ existing allowed_scopes ∪
	// {home_scope} in the store (path (a) on update; home/allowed are not mutable
	// here, so the persisted row is the authority).
	WriteScopes *[]string `json:"write_scopes,omitempty"`
	// ScopeNarrowing (198, Achse 02 C-2): "required" or "optional"; absent
	// ("") leaves the key's value.
	ScopeNarrowing string `json:"scope_narrowing,omitempty"`
}

// handleApiKeyUpdate mutates the tenant_role and/or active flag of one api key
// (BE6-6, design/04 §D-C). The escalation guards (AM4) live in
// apiKeyUpdateAuthorize; the owner-protection (R-OWNERKEY, AM6(b)) and last-owner
// (AM6(a)) guards live transactionally in store.UpdateApiKey. A non-server-admin
// reaches only keys in its own tenant; a foreign / absent / malformed id resolves
// to changed=false → 200 {success:false,"key not found"} — no existence oracle
// (L2, identical to api-key-delete). On success the patched row is re-read and
// returned as {success:true, key} (frozen FE contract ApiKeyUpdateResult).
func (h *ManageHandler) handleApiKeyUpdate(w http.ResponseWriter, r *http.Request, req manageRequest) {
	var data apiKeyUpdateRequest
	if len(req.Data) > 0 {
		if err := json.Unmarshal(req.Data, &data); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{
				"success": false, "error": "Invalid data: expected {id, tenant_role?, active?}",
			})
			return
		}
	}
	if data.ID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"success": false, "error": "id is required"})
		return
	}
	if data.TenantRole == "" && data.Active == nil && data.WriteScopes == nil && data.ScopeNarrowing == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{
			"success": false, "error": "nothing to update (provide tenant_role, active, write_scopes and/or scope_narrowing)",
		})
		return
	}
	if _, ok := scopeNarrowingValue(w, data.ScopeNarrowing); !ok {
		return
	}

	ar := AuthResultFromContext(r.Context())
	if ar == nil {
		// Defense in depth — the admin gate already rejected anon callers.
		writeJSON(w, http.StatusUnauthorized, map[string]any{"success": false, "error": "unauthorized"})
		return
	}

	// AM4 escalation guard (design/04 §D-C): a tenant_role change is OWNER-only.
	// callerMayManageOwner (server-admin OR owner) is also the authority the store
	// requires to touch an OWNER key (R-OWNERKEY); a true `handled` means it has
	// already written the 400/403. Extracted to keep this handler under the cyclop
	// ceiling (mirrors resolveKeyMintTenant).
	callerMayManageOwner, handled := apiKeyUpdateAuthorize(w, ar, data.TenantRole)
	if handled {
		return
	}

	// "" tenant_role → nil pointer (leave the role unchanged); the present-flag
	// Active is passed through untouched (nil = unchanged, COALESCE in the store).
	var rolePtr *string
	if data.TenantRole != "" {
		rolePtr = &data.TenantRole
	}
	var narrowingPtr *string
	if data.ScopeNarrowing != "" {
		narrowingPtr = &data.ScopeNarrowing
	}

	updatedKey, changed, err := store.UpdateApiKey(r.Context(), h.pool, data.ID, ar.TenantID,
		ar.IsServerAdmin(), callerMayManageOwner, rolePtr, data.Active, data.WriteScopes, narrowingPtr, auditStamp(r, ar))
	if err != nil {
		switch {
		case errors.Is(err, store.ErrOwnerProtected):
			writeJSON(w, http.StatusForbidden, map[string]any{"success": false, "error": "owner key may only be managed by an owner or server-admin"})
		case errors.Is(err, store.ErrServerAdminProtected):
			writeJSON(w, http.StatusForbidden, map[string]any{"success": false, "error": "server-admin key may only be managed by a server-admin"})
		case errors.Is(err, store.ErrLastOwner):
			writeJSON(w, http.StatusConflict, map[string]any{"success": false, "error": "cannot remove the last active owner of the tenant"})
		case errors.Is(err, store.ErrWriteScopeNotAllowed):
			writeJSON(w, http.StatusBadRequest, map[string]any{"success": false, "error": err.Error()})
		default:
			logRequestError(r.Context(), "manage: update api key failed", "error", err)
			writeJSON(w, http.StatusInternalServerError, map[string]any{"success": false, "error": "internal error"})
		}
		return
	}
	if !changed {
		// 404-equivalent, uniform for absent / foreign-tenant / malformed — never an
		// existence oracle for another tenant's key (L2, mirrors api-key-delete).
		writeJSON(w, http.StatusOK, map[string]any{"success": false, "error": "key not found"})
		return
	}

	// store.UpdateApiKey RETURNed the patched row, so the response carries it
	// directly (frozen FE contract ApiKeyUpdateResult.key, design/03 §5) — no
	// second round-trip to re-read.
	writeJSON(w, http.StatusOK, map[string]any{"success": true, "key": updatedKey})
}

// apiKeyUpdateAuthorize applies the AM4 escalation guard for an api-key-update
// (design/04 §D-C). When a tenant_role change is requested it must name a valid
// role (else 400) AND the caller must be permitted to delegate roles — a
// server-admin or an OWNER of its tenant. A non-owner tenant-admin (it cleared the
// tierTenantAdmin gate) is rejected 403, so admin→owner self-elevation is
// structurally impossible. The returned callerMayManageOwner (server-admin OR
// owner — exactly what auth.Role.Delegates reports, identical to
// handleApiKeyDelete) is the SAME authority store.UpdateApiKey needs to mutate
// an OWNER key (R-OWNERKEY). handled=true means a 4xx was already written.
func apiKeyUpdateAuthorize(w http.ResponseWriter, ar *auth.AuthResult, tenantRole string) (callerMayManageOwner, handled bool) {
	callerMayManageOwner = ar.IsServerAdmin() || ar.TenantRole.Delegates()
	if tenantRole == "" {
		return callerMayManageOwner, false
	}
	if !auth.ValidRole(tenantRole) {
		writeJSON(w, http.StatusBadRequest, map[string]any{"success": false, "error": "tenant_role must be owner, admin, or member"})
		return callerMayManageOwner, true
	}
	// AM4: role delegation is an OWNER power — a non-owner tenant-admin must NOT set
	// tenant_role (else admin→owner self-elevation). !callerMayManageOwner is exactly
	// "neither server-admin nor owner".
	if !callerMayManageOwner {
		writeJSON(w, http.StatusForbidden, map[string]any{"success": false, "error": "role change requires owner"})
		return callerMayManageOwner, true
	}
	return callerMayManageOwner, false
}

// sensitivityDowngradeReject is the refusal of a downgrade without its
// confirm, the one wording for the handler's early answer and the store's
// decision under the row lock (updateFailureReject).
func sensitivityDowngradeReject(from, to backends.Sensitivity) *writeReject {
	return classMissingFields.reject(fmt.Sprintf(
		"sensitivity downgrade %s → %s opens this block to lower-trust backends — repeat with \"confirm_sensitivity_downgrade\": true",
		from, to))
}
