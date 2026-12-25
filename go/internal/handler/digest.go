package handler

import (
	"context"
	"io"
	"log/slog"
	"net/http"

	"github.com/GottZ/ctx/internal/auth"
	"github.com/GottZ/ctx/internal/blocktype"
	"github.com/GottZ/ctx/internal/config"
	"github.com/GottZ/ctx/internal/digest"
	"github.com/GottZ/ctx/internal/rootmap"
	"github.com/GottZ/ctx/internal/store"
	"github.com/jackc/pgx/v5/pgxpool"
)

// DigestHandler handles POST /api/digest.
type DigestHandler struct {
	pool       *pgxpool.Pool
	blocktypes *blocktype.Registry
	cfg        ConfigStore
	// mapWritten hears of the topic map a request wrote and the read window it
	// was written over (OnMapWritten); nil tells nobody.
	mapWritten func(mapID string, window []string)
}

// OnMapWritten sets who hears of a topic map a request wrote: the scheduler,
// whose background digest writes the same row over the tenant's own window
// (events.Scheduler.DigestMapWritten). Set at boot, before the first request.
func (h *DigestHandler) OnMapWritten(f func(mapID string, window []string)) { h.mapWritten = f }

// NewDigestHandler creates a new DigestHandler. blocktypes feeds the T4
// topic-map classify hook (registry snapshot, never the compiled-in set); cfg
// feeds the root_map.* policy of the W-D map trigger and the rate-limit budget.
func NewDigestHandler(pool *pgxpool.Pool, blocktypes *blocktype.Registry, cfg ConfigStore) *DigestHandler {
	return &DigestHandler{pool: pool, blocktypes: blocktypes, cfg: cfg}
}

// HandleDigest triggers a topic map rebuild for the authenticated scope.
//
// Since W-D it ALSO renders the root map — the deliberate second trigger of
// design/02 §4.2: a human can force the map without waiting out the rebuild
// cadence, and gets fresh coverage numbers over the same cluster state. What it
// still does NOT do is start a rebuild: a route that kicks off Louvain would
// hand every valid API key a lever on a job bounded only by
// graph_overview.rebuild_timeout.
func (h *DigestHandler) HandleDigest(w http.ResponseWriter, r *http.Request) {
	// The route takes no body, but the CLI sends one ({"trigger":"manual"}):
	// discarding it lets net/http see a client that leaves — it watches the
	// connection only once the body is consumed (issue #483). The route's
	// MaxBodySize bounds the read.
	_, _ = io.Copy(io.Discard, r.Body)
	ctx := r.Context()
	reqID := RequestIDFromContext(ctx)

	// Auth from middleware context.
	authResult := AuthResultFromContext(ctx)
	if authResult == nil || !authResult.IsValid {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"success": false, "error": "unauthorized"})
		return
	}

	cfg := h.cfg.SnapshotForTenant(ctx, authResult.HomeScope)

	// Write rate limit — own action bucket "digest" (W-D). The route rebuilds a
	// corpus-wide artefact and, until this wave, was the ONE such endpoint
	// without a bucket while its read-only sibling GET /api/graph/overview has
	// carried one for waves. 0 = disabled, same convention as everywhere else.
	// The WRITE budget, deliberately — the read surfaces pass RateLimitRead.
	limit, err := requestWriteLimit(ctx, h.pool, h.cfg, authResult)
	if err != nil {
		writeJSONReject(w, writeLimitReject(ctx, err, reqID))
		return
	}
	if rateLimitBlocked(w, ctx, h.pool, authResult.ApiKeyID, "digest", "digest: rate limit check error", "digest runs", limit) {
		return
	}

	// The answer goes out through the keepalive of /api/query (issue #505),
	// as purge's does: http.Server's WriteTimeout (120 s) is a deadline fixed
	// when the request was read, and a digest's time grows with the blocks of
	// its window. Every heartbeatInterval the ticker rolls the write deadline
	// without writing a byte, so a digest that runs longer still answers with
	// its status and body — the CLI waits for it (digestCallBudget). The run
	// still ends with its client (issue #490): the ticker ends with ctx. The
	// ticks write no byte, so the handler's writes need not pass through it.
	defer armQueryKeepalive(ctx, w, false).close()

	// The read window every artefact of this request is built over: the key's
	// read_scopes clamped to its tenant's own scopes (GHSA §5), the same clamp
	// the background digest/root map apply.
	window := h.readWindow(ctx, authResult, reqID)

	// Run digest. The request path resolves the policy overlay against the
	// caller's own tenant (HomeScope) — the same scope it writes the topic-map
	// under (T12: tenant key == write scope on the request path).
	ctx = store.WithoutBlockBounds(ctx) // ctx's own documents (issue #569)
	res, err := digest.RunDigest(ctx, h.pool, h.blocktypes, cfg.Digest.Mode, cfg.Dream.Language, authResult.HomeScope, authResult.HomeScope, window)
	if err != nil {
		logRequestError(ctx, "digest: run error", "error", err, "request_id", reqID)
		writeJSON(w, http.StatusInternalServerError, map[string]any{
			"success": false, "error": "Digest generation failed",
		})
		return
	}

	if res.MapID != "" && h.mapWritten != nil {
		h.mapWritten(res.MapID, window)
	}

	// Root map (W-D). A failure here does not fail the request: the topic map
	// already succeeded, and the map is an additive artefact — degrading to
	// "no root map this round" is honest, taking the whole endpoint down is not.
	rootMapTitle, rootMapLength := h.runRootMap(ctx, authResult, window, cfg, reqID)

	blockCount, categoryCount, contentLength := h.digestEnvelopeCounts(ctx, authResult, window, cfg, reqID)

	writeJSON(w, http.StatusOK, map[string]any{
		"success":       true,
		"action":        "digest",
		"scope":         authResult.HomeScope,
		"title":         "topic-map-" + authResult.HomeScope,
		"blockCount":    blockCount,
		"categoryCount": categoryCount,
		"contentLength": contentLength,
		"rootMapTitle":  rootMapTitle,
		"rootMapLength": rootMapLength,
		// What the topic map this request wrote lists (issue #518): it is
		// capped, and a map that leaves blocks out says so here as well as in
		// its text. 0 and false when the request wrote no map (stub, off, an
		// empty window).
		"listedBlocks": res.Listed,
		"truncated":    res.Truncated,
	})
}

// readWindow clamps the caller's read_scopes to the scopes its tenant OWNS —
// read_scopes ∩ TenantScopes(tenant), exactly the window the background digest
// and root map run over (events.runDigest / store.IntersectWindow).
//
// Why the request path needs it (GHSA §5): ctx_auth folds every scope another
// tenant granted via context_tenant_grants into read_scopes. A grant lets the
// key READ that scope; both artefacts this route writes — the topic map (titles,
// id prefixes, [scope] tags) and the root map (cluster labels, representative
// titles, scope mix) — land under the caller's HOME scope, where every reader
// of that scope sees them, granted or not. Built over the raw read_scopes they
// copied the granting tenant's titles into the grantee's scope.
//
//   - No tenant on the key (sentinel / legacy paths): read_scopes unchanged —
//     the nil-owned arm, as before this fix.
//   - Tenant-scope lookup fails: fail CLOSED to the home scope alone, never the
//     raw read_scopes. The home scope is the scope the artefacts are written to,
//     so reading it cannot move anything across a scope boundary.
//   - A resolved tenant owning no scope passes a non-nil empty owned (nil would
//     be the unbounded arm); an empty clamp also falls back to the home scope —
//     an empty window is not "all scopes", but a home-only window keeps the
//     read_scopes[0]=home shape every downstream reader expects.
func (h *DigestHandler) readWindow(ctx context.Context, ar *auth.AuthResult, reqID string) []string {
	if ar.TenantID == "" {
		return ar.ReadScopes
	}
	owned, err := store.TenantScopes(ctx, h.pool, ar.TenantID)
	if err != nil {
		slog.Warn("digest: tenant scope lookup failed, clamping the read window to the home scope",
			"error", err, "request_id", reqID)
		return []string{ar.HomeScope}
	}
	if owned == nil {
		owned = []string{}
	}
	window := store.IntersectWindow(ar.ReadScopes, owned)
	if len(window) == 0 {
		return []string{ar.HomeScope}
	}
	return window
}

// runRootMap renders the caller's root map and reports its title and size.
// Title is returned even when the map is off or unwritten — it is the ADDRESS
// of the artefact ("where do I look"), independent of whether this request
// changed it; a zero length says "not written in this round".
func (h *DigestHandler) runRootMap(ctx context.Context, auth *auth.AuthResult, window []string, cfg *config.Config, reqID string) (string, int) {
	if !cfg.RootMap.Enabled {
		return "", 0
	}
	if h.blocktypes == nil {
		slog.Warn("digest: root map skipped — block-type registry not wired", "request_id", reqID)
		return "", 0
	}
	res, err := rootmap.Run(ctx, h.pool, h.blocktypes.SnapshotForTenant(ctx, auth.HomeScope),
		rootmap.Config{
			Enabled:            true,
			BudgetBytes:        cfg.RootMap.BudgetBytes,
			FooterReserveBytes: cfg.RootMap.FooterReserveBytes,
			SmallClusterMax:    cfg.RootMap.SmallClusterMax,
			CountTimeout:       cfg.RootMap.CountTimeout,
			RebuildInterval:    cfg.GraphOverview.RebuildInterval,
			SuperEnabled:       cfg.RootMap.SuperEnabled,
			// E3-01: same corpus language knob as the labels; both digest triggers
			// must render the same bytes or content idempotency collapses.
			Language: cfg.Dream.Language,
		},
		auth.HomeScope, window)
	if err != nil {
		slog.Warn("digest: root map failed", "error", err, "request_id", reqID)
		return "", 0
	}
	return res.Title, res.Length
}

// digestEnvelopeCounts fills the three response numbers under the SAME cap the
// coverage denominator carries (root_map.count_timeout).
//
// Two of them — the corpus block count and the DISTINCT category count — are
// O(corpus) and ran uncapped in the request path until W-D; at 10M the DISTINCT
// count is the single most expensive statement of this whole axis, more so than
// the coverage count that §6.3 caps so carefully. They stay in the envelope
// (removing them would break the CLI's response shape) but can no longer run
// unbounded: on expiry the field degrades to 0, which is what "we did not
// measure it this round" looks like in a number.
func (h *DigestHandler) digestEnvelopeCounts(ctx context.Context, auth *auth.AuthResult, window []string, cfg *config.Config, reqID string) (int, int, int) {
	timeout := cfg.RootMap.CountTimeout
	blockCount, _, err := store.ActiveBlockCount(ctx, h.pool, window, timeout)
	if err != nil {
		slog.Warn("digest: block count failed", "error", err, "request_id", reqID)
	}
	categoryCount, _, err := store.ActiveCategoryCount(ctx, h.pool, window, timeout)
	if err != nil {
		slog.Warn("digest: category count failed", "error", err, "request_id", reqID)
	}
	contentLength, err := store.MapBlockLength(ctx, h.pool, "index", "topic-map-"+auth.HomeScope, auth.HomeScope)
	if err != nil {
		slog.Warn("digest: topic map length failed", "error", err, "request_id", reqID)
	}
	return blockCount, categoryCount, contentLength
}
