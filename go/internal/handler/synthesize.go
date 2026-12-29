package handler

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/blocktype"
	"github.com/GottZ/ctx/internal/dispatch"
	"github.com/GottZ/ctx/internal/dream"
	"github.com/GottZ/ctx/internal/llm"
	"github.com/GottZ/ctx/internal/settings"
	"github.com/GottZ/ctx/internal/store"
	"github.com/jackc/pgx/v5/pgxpool"
)

// SynthesizeHandler exposes manual-trigger endpoints for the dream synthesis
// pipeline (Welle 38c / Welle 42). Tested via POST /api/synthesize/daily —
// the same code path that the daily scheduler goroutine calls at 03:00 local.
type SynthesizeHandler struct {
	pool        *pgxpool.Pool
	backendPool *backends.Pool
	blocktypes  *blocktype.Registry
	// cfg is the snapshot source for request-scoped configuration — the
	// handler holds NO config VALUES (F1-W4 pattern, same as QueryHandler):
	// a captured boot value would make every mut:"hot" dream key a lie on
	// this path, and reading config.Store.Snapshot() here instead of
	// SnapshotForRequest(ctx) would serve the _global generation to a tenant
	// request (MT 06-C5, the forbidigo gate). May be nil in unit tests that
	// wire no config at all — see reportLanguage.
	cfg ConfigStore
	// admitter is the dispatch admission layer (MW3, I-D1): the API path
	// classifies interactive — valid ONLY together with the dailyInflight
	// brake below (E-U2 coupling, design/01 §4.6 N8a).
	admitter dispatch.Admitter

	// dailyInflight is the per-principal concurrency cap = 1 on the daily
	// endpoint (E-U2 coupling, pattern: webchat semaphore chat.go): one
	// running daily synthesis per ApiKeyID, a second concurrent call 429s
	// fail-fast BEFORE any DB or LLM work. Without this brake any valid
	// tenant key could fire heavy GPU synthesis arbitrarily often as the
	// never-preempted, never-rejected top class — the coupling condition
	// under which the path would have stayed background. The map holds only
	// keys with a call in flight.
	mu            sync.Mutex
	dailyInflight map[string]struct{}
}

// NewSynthesizeHandler wires the daily-synthesis trigger handler. The LLM
// call chains over the pool's digest role at internal (G28/E6) raised to the
// scope's floor (issue #750) — the same gate as the scheduler's 03:00
// iteration. Without this explicit
// pool wiring the handler would re-attach to an env tuple on the next
// signature break and become a permanent Chain() bypass (gaming toggle and
// trust gate dead on this path — design 03 P4 step). admitter is the ONE
// process-wide dispatch admission layer (MW3). cfg is the config STORE, not a
// snapshot: the daily report's language is a hot key and must be read per
// request (see the cfg field).
func NewSynthesizeHandler(pool *pgxpool.Pool, backendPool *backends.Pool, blocktypes *blocktype.Registry, admitter dispatch.Admitter, cfg ConfigStore) *SynthesizeHandler {
	return &SynthesizeHandler{
		pool:          pool,
		backendPool:   backendPool,
		blocktypes:    blocktypes,
		cfg:           cfg,
		admitter:      admitter,
		dailyInflight: map[string]struct{}{},
	}
}

// reportLanguage takes THE one config snapshot of a daily-synthesis request
// and returns dream.language from it (F1-W4: one snapshot per request; the
// value is consumed once, when the router is built). An unwired handler (nil
// store — unit tests that assert admission/brake semantics only) reports the
// empty legacy language, which is also the registry default: the fallback
// cannot silently switch a report's identity.
func (h *SynthesizeHandler) reportLanguage(ctx context.Context) string {
	if h.cfg == nil {
		return ""
	}
	return h.cfg.SnapshotForRequest(ctx).Dream.Language
}

// acquireDaily reserves the single daily-synthesis slot of one ApiKeyID;
// false means a call of the same key is in flight (→ 429 fail-fast).
func (h *SynthesizeHandler) acquireDaily(apiKeyID string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if _, busy := h.dailyInflight[apiKeyID]; busy {
		return false
	}
	h.dailyInflight[apiKeyID] = struct{}{}
	return true
}

// releaseDaily frees the key's slot (deferred by HandleDaily).
func (h *SynthesizeHandler) releaseDaily(apiKeyID string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.dailyInflight, apiKeyID)
}

// dailyAdmission is the API path's dispatch binding (E-U2, design/01 §4.6
// N8a): interactive — a human waits synchronously on the response. The
// caller's principal is NOT bound here (MW4, design/03 §4.1.1): the
// dispatcher derives it from the request ctx via the boot-installed
// RequestPrincipal hook. Only valid together with the acquireDaily brake;
// the 03:00 scheduler path binds background through the same
// GenerateDailyReport (its detached ctx resolves to the zero principal —
// structurally background).
func (h *SynthesizeHandler) dailyAdmission() llm.Admission {
	return llm.Admission{
		Admitter: h.admitter,
		Class:    dispatch.ClassInteractive,
	}
}

// dailyRouter builds the per-request dream router. Block contents never enter
// the prompt (E6), titles and categories do: the role gates at internal
// raised to the scope's floor, which HandleDaily sets on the router
// (dailyFloor, issue #750). The API path classifies interactive (a human waits
// synchronously — E-U2); the 03:00 scheduler path binds background through
// the same GenerateDailyReport. The report language is read HERE, per
// request, not captured at wiring time: dream.language is mut:"hot", and the
// scheduler's newRouter reads it per iteration — the two trigger paths of one
// pipeline must not disagree about how hot a hot key is.
//
// dream.json_mode is deliberately ABSENT here, and its absence is not the
// asymmetry the paragraph above warns about: the synthesis stage sends plain
// chat unconditionally (dream/synthesize_report.go, Router.chatPlain) because
// its answer is prose stored verbatim. There is no per-request value to read —
// the key governs the four parsing stages, which this handler never triggers.
func (h *SynthesizeHandler) dailyRouter(ctx context.Context) *dream.Router {
	return &dream.Router{
		Pool:       h.backendPool,
		Report:     llm.PoolReporter(h.backendPool),
		Admit:      h.dailyAdmission(),
		Blocktypes: h.blocktypes,
		Language:   h.reportLanguage(ctx),
		// C6-C: read per request from the caller's tenant generation, exactly
		// like Language above and for the same reason — tenant.devmode is
		// mut:"hot" and the scheduler's newRouter reads it per iteration, so
		// the two trigger paths of one pipeline must not disagree about how hot
		// a hot key is. Router.Tenant stays unset on this path (the daily
		// report is scoped by its explicit scope argument), which is precisely
		// why the flag must arrive resolved rather than be looked up from it.
		Devmode: h.devmode(ctx),
		// The operator's window for a row that declares none, from the same
		// generation: it bounds the report's prompt (dream.Router.promptBudget).
		WindowFallback: h.windowFallback(ctx),
	}
}

// pastWriteLogHorizon refuses a backfill whose window starts before the
// write-log horizon (scheduler.writelog_retention_days, issue #277): the
// retention will delete decisions of that window with its next run, and the
// upsert would replace the day's report with one whose decision part is
// short or empty. It answers the refusal text, or "" when the window lies
// inside the horizon or no horizon is set (0, the default). A handler without
// config wiring sets no horizon. The horizon is taken on the application's
// clock, the janitor's on the database's: a backfill whose window starts
// within their difference of the horizon passes here while the janitor may
// have reached its first minutes. What the retention HAS deleted, under this
// setting or an earlier one, pastWriteLogBoundary refuses.
func (h *SynthesizeHandler) pastWriteLogHorizon(ctx context.Context, windowStart time.Time) string {
	if h.cfg == nil {
		return ""
	}
	days := h.cfg.SnapshotForRequest(ctx).Scheduler.WriteLogRetentionDays
	if days <= 0 {
		return ""
	}
	horizon := time.Now().UTC().AddDate(0, 0, -days)
	if !windowStart.Before(horizon) {
		return ""
	}
	return fmt.Sprintf("date window starts before the write-log horizon (scheduler.writelog_retention_days = %d): its guard and dream decisions are deleted, a backfill would replace the report with one without them", days)
}

// pastWriteLogBoundary refuses a backfill whose window starts before the
// write log's eviction boundary (store.WriteLogEvictedBefore, issue #277):
// the retention has deleted decisions of that window, under whatever setting
// it ran with — raising scheduler.writelog_retention_days or setting it to 0
// brings none back — and the upsert would replace the day's report with one
// without them. It answers the refusal text, or "" when no boundary is
// recorded or the window starts at or after it. A boundary it cannot read is
// an error, and the caller refuses the backfill (fail-closed). The 03:00
// report and a report without ?date= never come here.
func (h *SynthesizeHandler) pastWriteLogBoundary(ctx context.Context, windowStart time.Time) (string, error) {
	boundary, err := store.WriteLogEvictedBefore(ctx, h.pool)
	if err != nil {
		return "", err
	}
	if boundary == nil || !windowStart.Before(*boundary) {
		return "", nil
	}
	return writeLogBoundaryRefusal(*boundary), nil
}

// writeLogBoundaryRefusal is the text of a backfill refused at the write
// log's eviction boundary: by pastWriteLogBoundary before the synthesis, or
// by the synthesis itself, whose decision count reads the boundary in its own
// snapshot (dream.WriteLogEvictedError, issue #536) — a retention run between
// the two moves it past a window that passed the first check.
func writeLogBoundaryRefusal(boundary time.Time) string {
	return fmt.Sprintf("date window starts before the write-log eviction boundary (%s): the write-log retention deleted its guard and dream decisions, a backfill would replace the report with one without them",
		boundary.UTC().Format(time.RFC3339))
}

// dailyFloor is the floor the report's chain takes for scope, the caller's
// home scope (issue #750): the floor of the caller's configuration raised by
// the floor the tenant that owns scope sets, its rows at every one of its
// scopes folded in (settings.OwnerFloor, the rule of the query path; the
// 03:00 run takes the same fold through the scheduler's tenantRouter). The
// caller's configuration is read by callerFloor: a floor row of it that did
// not take effect (issue #758), or the base in its place for a home whose
// generation did not build, is an error. The owners' fold does not read the
// caller's row when no tenant owns its home. An error leaves the request no
// floor to apply, and HandleDaily sends nothing. A handler without config
// wiring applies none (unit tests).
func (h *SynthesizeHandler) dailyFloor(ctx context.Context, scope string) (func(backends.Sensitivity, string) backends.Sensitivity, error) {
	if h.cfg == nil {
		return nil, nil
	}
	cfg := h.cfg.SnapshotForRequest(ctx)
	from, err := callerFloor(ctx, h.cfg, h.pool, cfg, cfg.Pool.ScopeSensitivityFloor)
	if err != nil {
		return nil, err
	}
	f, err := settings.OwnerFloor(ctx, h.pool, h.cfg, from, []string{scope})
	if err != nil {
		return nil, err
	}
	return f.Apply, nil
}

// devmode is the caller tenant's resolved tenant.devmode (C6-C). Nil-safe like
// reportLanguage: a handler without config wiring seals.
func (h *SynthesizeHandler) devmode(ctx context.Context) bool {
	if h.cfg == nil {
		return false
	}
	return h.cfg.SnapshotForRequest(ctx).Tenant.Devmode
}

// windowFallback resolves pool.external_num_ctx_fallback for this request; 0
// (a row without a window says nothing) without a config store.
func (h *SynthesizeHandler) windowFallback(ctx context.Context) int {
	if h.cfg == nil {
		return 0
	}
	return h.cfg.SnapshotForRequest(ctx).Pool.ExternalNumCtxFallback
}

// HandleDaily triggers a single daily synthesis run for the caller's
// home_scope. Returns the new block_id (or empty string + ok=true when there
// was no activity in the last 24h). An empty digest chain stays a generic
// 500 — backend topology is admin-only (design 03 §2.4 digest row).
//
// Optional ?date=YYYY-MM-DD re-synthesizes the report titled that day over
// its historical window [date-1 03:00 UTC, date 03:00 UTC) — the backfill
// path (M103 wave). The upsert key replaces an existing report in place. A
// date whose window has not closed yet (03:00 UTC still in the future) is a
// 400: a partial re-synthesis would silently shadow the scheduler's run. So
// is a date whose window starts before the write-log horizon
// (scheduler.writelog_retention_days, issue #277) or before the eviction
// boundary of earlier runs: its decisions are gone.
func (h *SynthesizeHandler) HandleDaily(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	requestID := RequestIDFromContext(ctx)

	authResult := AuthResultFromContext(ctx)
	if authResult == nil || !authResult.IsValid {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"ok": false, "error": "unauthorized"})
		return
	}

	scope := authResult.HomeScope
	if scope == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "home scope unavailable"})
		return
	}

	// E-U2 coupling (MW3, design/01 §4.6 N8a — BOTH sides land in the same
	// wave): the brake first, then the interactive classification. A second
	// concurrent call of the same key never reaches the DB or a chain.
	if !h.acquireDaily(authResult.ApiKeyID) {
		writeJSON(w, http.StatusTooManyRequests, map[string]any{"ok": false, "error": "daily synthesis already running"})
		return
	}
	defer h.releaseDaily(authResult.ApiKeyID)

	var day time.Time
	if raw := r.URL.Query().Get("date"); raw != "" {
		parsed, perr := time.Parse("2006-01-02", raw)
		if perr != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "invalid date — want YYYY-MM-DD"})
			return
		}
		windowEnd := time.Date(parsed.Year(), parsed.Month(), parsed.Day(), 3, 0, 0, 0, time.UTC)
		if windowEnd.After(time.Now().UTC()) {
			writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "date window not closed yet"})
			return
		}
		windowStart := windowEnd.Add(-24 * time.Hour)
		if msg := h.pastWriteLogHorizon(ctx, windowStart); msg != "" {
			writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": msg})
			return
		}
		msg, err := h.pastWriteLogBoundary(ctx, windowStart)
		if err != nil {
			logRequestError(ctx, "synthesize: daily backfill: write-log eviction boundary unreadable", "request_id", requestID, "error", err)
			writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": "write-log eviction boundary unreadable; backfill refused"})
			return
		}
		if msg != "" {
			writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": msg})
			return
		}
		day = parsed
	}

	ctx = store.WithoutBlockBounds(ctx) // the report is ctx's own document (issue #569)
	router := h.dailyRouter(ctx)
	floor, err := h.dailyFloor(ctx, scope)
	if err != nil {
		logRequestError(ctx, "synthesize: daily: sensitivity floor unreadable", "request_id", requestID, "scope", scope, "error", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": "sensitivity floor unreadable; synthesis refused"})
		return
	}
	router.Floor = floor

	var blockID string
	if day.IsZero() {
		blockID, err = dream.GenerateDailyReport(ctx, h.pool, router, scope)
	} else {
		blockID, err = dream.GenerateDailyReportFor(ctx, h.pool, router, scope, day)
	}
	if err != nil {
		var evicted *dream.WriteLogEvictedError
		if errors.As(err, &evicted) {
			writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": writeLogBoundaryRefusal(evicted.Boundary)})
			return
		}
		if dispatch.IsRejection(err) {
			// Dispatcher capacity rejection (design/03 §4.5.2 daily row): 429
			// generic + B1 Retry-After, consistent with the E-U2 concurrency
			// 429 above (which stays as-is: it is a per-key in-flight flag, not
			// a dispatcher target, so no snapshot estimate exists for it — a
			// fabricated Retry-After there would violate the honesty rule).
			// This branch runs heartbeat-free, so the header travels.
			setRejectRetryAfter(w, h.admitter, err, dispatch.ClassInteractive)
			slog.Warn("synthesize: daily rejected by dispatcher", "scope", scope, "request_id", requestID)
			writeJSON(w, http.StatusTooManyRequests, map[string]any{"ok": false, "error": "server busy — retry shortly"})
			return
		}
		logRequestError(ctx, "synthesize: daily report failed",
			"error", err,
			"scope", scope,
			"request_id", requestID,
		)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": "synthesis failed"})
		return
	}

	resp := map[string]any{
		"ok":       true,
		"block_id": blockID,
		"scope":    scope,
	}
	if !day.IsZero() {
		resp["date"] = day.Format("2006-01-02")
	}
	if blockID == "" {
		resp["reason"] = "no_activity"
	}
	writeJSON(w, http.StatusOK, resp)
}
