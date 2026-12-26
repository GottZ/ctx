// /api/settings — the F2-W5 runtime-settings API (design 02-§3.4).
//
// GET    /api/settings        effective configuration, UI-ready (registry
//                             metadata + value + source per key)
// GET    /api/settings/{key}  single key + recent audit rows
// PUT    /api/settings/{key}  set a DB override (validated BEFORE persist)
// DELETE /api/settings/{key}  remove the override (revert to env/default)
//
// The three single-key routes take ?scope= on the settings of which the
// strictest row of a tenant holds for the whole tenant (settings_scope.go), and
// DELETE the confirm of a PUT as ?confirm_sensitivity_downgrade=true.
//
// All routes are admin-gated (Auth → RequireAdmin, mounted in server.go; the
// negative probe in settings_test.go was red against the ungated chain).
//
// Masking rule (§3.4, generic over ALL response surfaces): every spot that
// carries the effective value of a sensitive key renders "(set via env)" when
// the source is env — GET value, PUT previous.value and DELETE value (the
// post-revert effective value). A DB-sourced sensitive value renders as the
// secret_ref NAME from the override row, never from the snapshot (the
// snapshot holds the RESOLVED plaintext). Pinned by the leak-scan tests.

package handler

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/GottZ/ctx/internal/auth"
	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/config"
	"github.com/GottZ/ctx/internal/fedhop"
	"github.com/GottZ/ctx/internal/settings"
	"github.com/GottZ/ctx/internal/store"
	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// maskedEnvValue is the §3.4 placeholder for env-sourced sensitive values.
// The .env plaintext (e.g. CTX_CHAT_API_KEY) must never travel through a
// settings response — the standard migration flow (PUT secret_ref over an
// env-set key) would otherwise leak it via previous.value.
const maskedEnvValue = "(set via env)"

// auditLimit caps the history rows on GET /api/settings/{key}.
const auditLimit = 10

// SettingsHandler implements the /api/settings routes.
type SettingsHandler struct {
	pool *pgxpool.Pool
	cfg  *config.Store
	// reload is settings.Reload bound to (pool, cfg) — a function field so
	// unit tests can observe/stub the post-commit reload without a DB.
	reload func(r *http.Request) error
	// ingress is the federation-ingress registration of the router this
	// handler serves (F-W8, design/04 §4.6): a write that would turn a
	// guard:"federation-ingress" key on is a 409 while it is not registered.
	// nil reads as never registered (fail-closed).
	ingress *fedhop.Ingress
}

// NewSettingsHandler creates a new SettingsHandler.
func NewSettingsHandler(pool *pgxpool.Pool, cfg *config.Store) *SettingsHandler {
	h := &SettingsHandler{pool: pool, cfg: cfg}
	h.reload = func(r *http.Request) error {
		// The write is committed: the reload runs on a follow-up context
		// (issue #453), not cut by a client that leaves, bounded for the
		// shutdown's drain.
		ctx, cancel := followUpContext(r.Context())
		defer cancel()
		return settings.Reload(ctx, pool, cfg)
	}
	return h
}

// WithIngress binds h to the federation-ingress registration of the router
// it is mounted on (server.go passes the router's own). Without it, turning
// gateway.enabled on is refused.
func (h *SettingsHandler) WithIngress(in *fedhop.Ingress) *SettingsHandler {
	h.ingress = in
	return h
}

// ingressMissingText is the 409 of a write that would turn the model API on
// before its federation ingress is mounted (design/04 §7.2 no. 1).
const ingressMissingText = "the model API cannot be enabled before its federation ingress is mounted"

// MountSettings mounts the /api/settings routes behind RequireAdminOrTenantAdmin
// (03-W5): a tenant-admin manages its OWN tenant scope, an operator manages
// _global; a member or unauthenticated caller still gets 403. The gate only
// ADMITS — the handler scopes every read/write to mutationScope/readScopes (or
// to the scope of its own tenant an owner names, SettingsHandler.level), so the
// looser gate never leaks a foreign tenant's config (the §4.1a fail-closed
// order). ONE function used by server.go and the gate tests, so the 403 probe
// exercises exactly the chain production mounts.
func MountSettings(r chi.Router, h *SettingsHandler) {
	r.Group(func(r chi.Router) {
		r.Use(RequireAdminOrTenantAdmin)
		r.With(EndsWithAnswer).Get("/api/settings", h.HandleList)
		r.With(EndsWithAnswer).Get("/api/settings/{key}", h.HandleGet)
		r.Put("/api/settings/{key}", h.HandlePut)
		r.Delete("/api/settings/{key}", h.HandleDelete)
	})
}

// settingView is one key in the GET /api/settings rendering.
type settingView struct {
	Key        string `json:"key"`
	EnvVar     string `json:"env_var,omitempty"`
	Type       string `json:"type"`
	Mutability string `json:"mutability"`
	Value      any    `json:"value"`
	Source     string `json:"source"`
	Default    any    `json:"default"`
	Sensitive  bool   `json:"sensitive,omitempty"`
	Desc       string `json:"description,omitempty"`
	// Instructions is set on mcp.instructions alone (#315): what the MCP
	// server sends, the wording ctx ships, and — for a custom text — the
	// shipped wording it was based on, so an operator sees after an update
	// that ctx changed its own text.
	Instructions *mcpInstructionsView `json:"instructions,omitempty"`
	// Refused is set on a key on which a settings row did not take effect in
	// the caller's generation (config.Config.RowRefused, issue #750): value
	// and source are then not what the settings hold. On the scope floor and
	// the audit floor nothing is sent on it, and a default sensitivity holds
	// credentials and goes on sending at that level, until it is fixed.
	Refused *refusedView `json:"refused,omitempty"`
	// TenantRows is set on the settings.TenantWide keys alone, while the
	// tenant holds rows on the key: the row at each of its scopes, of which
	// the strictest holds for the whole tenant (issue #597), so its owner sees
	// which one that is (tenantRows). Value and Source are then those in
	// effect.
	TenantRows []tenantRowView `json:"tenant_rows,omitempty"`
}

// refusedView says which rows of the caller's view did not take effect, by
// scope and never by value (a row that does not take effect when built by
// itself, and on a floor one of the tenant's other rows,
// settings.TenantView.Unread), and whether the generation is that of a start
// that did not read the settings (settings.SettingsUnread; then Scopes can be
// empty: the rows are readable, the generation did not read them, and a
// reload lifts it).
type refusedView struct {
	Scopes         []string `json:"scopes"`
	SettingsUnread bool     `json:"settings_unread"`
}

// mcpInstructionsKey is the settings key of the MCP instructions text.
const mcpInstructionsKey = "mcp.instructions"

// mcpInstructionsBaseField is the context_settings metadata field that records
// which shipped wording was current when a custom text was written.
const mcpInstructionsBaseField = "shipped_base"

// mcpInstructionsView is the comparison of the configured MCP instructions
// with the wording ctx ships (#315).
type mcpInstructionsView struct {
	// State is what the next initialize answer carries: off (nothing),
	// shipped (the newest shipped wording) or custom (the operator's text).
	State string `json:"state"`
	// Custom is true when the configured text equals no shipped wording —
	// sent unless off; a text equal to any shipped wording follows the newest.
	Custom bool `json:"custom"`
	// Matches is the shipped wording the configured text equals (0 = none).
	Matches int `json:"matches,omitempty"`
	// Current is the wording this ctx release ships.
	Current config.ShippedInstructions `json:"current"`
	// Base is the shipped wording that was current when the custom text was
	// written; absent when the text is not custom or was not written through
	// the settings API.
	Base *config.ShippedInstructions `json:"base,omitempty"`
	// ChangedSinceBase: ctx has shipped a newer wording since the custom text
	// was written — compare base with current and decide.
	ChangedSinceBase bool `json:"changed_since_base"`
	// History is every wording ctx has shipped, oldest first.
	History []config.ShippedInstructions `json:"history"`
}

// instructionsView builds the comparison for mcp.instructions from the
// request's snapshot and the base recorded on the _global row. Every other
// key gets nil. One resolution for the settings API and the MCP server:
// config.ResolveMCPInstructions over the same mcpInstructionsHistory.
func (h *SettingsHandler) instructionsView(r *http.Request, c *config.Config, key string) (*mcpInstructionsView, error) {
	if key != mcpInstructionsKey {
		return nil, nil
	}
	history := mcpInstructionsHistory()
	st := config.ResolveMCPInstructions(c.MCP.InstructionsEnabled, c.MCP.Instructions, history)
	v := &mcpInstructionsView{State: st.State, Custom: st.Matches == 0, Matches: st.Matches, Current: st.Current, History: history}
	if !v.Custom || c.Source(key) != config.SourceSettings {
		return v, nil
	}
	raw, err := store.SettingMetadata(r.Context(), h.pool, key, store.GlobalScope)
	if err != nil || raw == nil {
		return v, err
	}
	// A row written outside the settings API (psql) may carry no base, or
	// metadata of another shape: the base is then unknown, never an error.
	var meta struct {
		Base int `json:"shipped_base"`
	}
	_ = json.Unmarshal(raw, &meta)
	for i := range history {
		if history[i].ID == meta.Base {
			base := history[i]
			v.Base = &base
			v.ChangedSinceBase = base.ID != st.Current.ID
		}
	}
	return v, nil
}

// apiSource maps the snapshot source vocabulary to the API one: the override
// layer is called "db" on the wire (§3.4), "settings" internally.
func apiSource(s string) string {
	if s == "settings" {
		return "db"
	}
	if s == "" {
		return "default"
	}
	return s
}

// renderEffective renders one key's effective value under the §3.4 masking
// rule. overrides maps key → raw override row value (only consulted for
// DB-sourced sensitive keys, where the row carries the harmless secret_ref
// name while the snapshot carries the resolved plaintext).
func renderEffective(c *config.Config, info config.KeyInfo, overrides map[string]json.RawMessage) any {
	if !info.Sensitive {
		v, _ := config.RenderValue(c, info.Key)
		return v
	}
	switch c.Source(info.Key) {
	case "settings", config.SourceTenant:
		if raw, ok := overrides[info.Key]; ok {
			if name, err := settings.ScalarValue(raw); err == nil {
				return name
			}
		}
		return "set" // row vanished between load and render — presence floor
	case "env":
		return maskedEnvValue
	default:
		return "" // secret-class defaults are empty by registry construction
	}
}

// loadOverrideMap loads the override rows for the effective-view scopes keyed by
// settings key, keeping the HIGHEST-precedence scope's value per key (03-W5
// §4.5): for a tenant readScopes={_global, tenant} a tenant override row wins, so
// the rendered secret_ref name is the tenant's, not _global's. Precedence is
// materialized in Go (the scope's position in scopes), not trusted to the SQL
// ORDER BY. The rows themselves are returned too (refusedViewOf).
func (h *SettingsHandler) loadOverrideMap(r *http.Request, scopes []string) (map[string]json.RawMessage, []store.SettingOverride, error) {
	rows, err := store.LoadSettingOverridesMulti(r.Context(), h.pool, scopes)
	if err != nil {
		return nil, nil, err
	}
	return overrideMapByPrecedence(rows, scopes), rows, nil
}

// refusedViewOf is settingView.Refused for key in the caller's generation c:
// nil while every row on key took effect; else the scopes of rows (the
// caller's view, rs) that do not take effect when built by themselves
// through the reload's path at the caller's write scope, and
// settings.SettingsUnread. Rows are built only for a refused key.
//
// On a MergeMax key the base generation counts as well: the floor folds read
// its value as every tenant's lower bound, so a base on which the key is
// refused (a start that did not read the settings) stops the caller's sends
// on the scope floor and the audit floor while the caller's own generation,
// built from its rows, holds no refusal (and on the two default
// sensitivities the values the rows set). unread are the scopes of the
// tenant's rows that stop its sends on a floor (settings.TenantView.Unread).
func (h *SettingsHandler) refusedViewOf(r *http.Request, c *config.Config, key string, rows []store.SettingOverride, rs []string, ws string, unread []string) *refusedView {
	var base *config.Config
	if config.MergesByMax(key) {
		base = h.cfg.Snapshot() //nolint:forbidigo // MT 06 OWNER: the settings API reads the _global generation, every tenant's lower bound on a MergeMax key (issue #750), never in place of the caller's.
	}
	baseRefused := base != nil && base.RowRefused(key)
	if !c.RowRefused(key) && !baseRefused && len(unread) == 0 {
		return nil
	}
	return &refusedView{
		Scopes:         addScopes(h.refusedScopes(r, key, rows, rs, ws, ""), unread),
		SettingsUnread: settings.SettingsUnread(c) || (baseRefused && settings.SettingsUnread(base)),
	}
}

// addScopes is scopes with those of more it does not hold yet.
func addScopes(scopes, more []string) []string {
	for _, s := range more {
		if !slices.Contains(scopes, s) {
			scopes = append(scopes, s)
		}
	}
	return scopes
}

// allowsShared is the opt-in of the tenant of the write scope ws to the
// shared secrets; at _global there is none to read.
func (h *SettingsHandler) allowsShared(r *http.Request, ws string) (bool, error) {
	if ws == store.GlobalScope {
		return false, nil
	}
	return store.TenantAllowsSharedSecrets(r.Context(), h.pool, ws)
}

// refusedScopes lists the scopes of the rows on key (but skip) that do not
// take effect when built by themselves (the reload's path, settings.
// BuildFromRowsScoped, at the write scope ws): their value is one the binary
// cannot read. A tenant's opt-in to the shared secrets is read when a tenant
// row has to be built.
func (h *SettingsHandler) refusedScopes(r *http.Request, key string, rows []store.SettingOverride, rs []string, ws, skip string) []string {
	out := []string{}
	allowShared, read := false, false
	for _, row := range rows {
		if row.Key != key || row.Scope == skip {
			continue
		}
		if !read && ws != store.GlobalScope {
			// A read error counts as no opt-in, the strict isolation the
			// overlay applies.
			allowShared, _ = store.TenantAllowsSharedSecrets(r.Context(), h.pool, ws)
			read = true
		}
		alone, _ := settings.BuildFromRowsScoped(r.Context(), h.pool, []store.SettingOverride{row}, rs, ws, allowShared)
		if alone.RowRefused(key) || !appliedFromDB(alone.Source(key)) {
			out = append(out, row.Scope)
		}
	}
	return out
}

// overrideMapByPrecedence keeps, per key, the value of the HIGHEST-precedence
// scope present (the scope's position in scopes is its priority). Materialized in
// Go, not trusted to the SQL ORDER BY — the effective secret_ref name a tenant
// renders must be its own, never _global's.
func overrideMapByPrecedence(rows []store.SettingOverride, scopes []string) map[string]json.RawMessage {
	prio := func(scope string) int { return slices.Index(scopes, scope) }
	best := make(map[string]int, len(rows))
	m := make(map[string]json.RawMessage, len(rows))
	for _, row := range rows {
		if p, seen := best[row.Key]; seen && prio(row.Scope) <= p {
			continue
		}
		best[row.Key] = prio(row.Scope)
		m[row.Key] = row.Value
	}
	return m
}

// HandleList implements GET /api/settings.
func (h *SettingsHandler) HandleList(w http.ResponseWriter, r *http.Request) {
	ar := AuthResultFromContext(r.Context())
	rs := readScopes(ar)
	overrides, rows, err := h.loadOverrideMap(r, rs)
	if err != nil {
		internalError(w, r.Context(), "settings: list overrides failed", err)
		return
	}
	c := h.cfg.SnapshotForRequest(r.Context()) // effective tenant>global view (03-W5 §4.5)
	reader := h.reader(r, settingsLevel{})

	infos := config.Keys()
	views := make([]settingView, 0, len(infos))
	for _, info := range infos {
		instr, err := h.instructionsView(r, c, info.Key)
		if err != nil {
			internalError(w, r.Context(), "settings: read instructions base failed", err)
			return
		}
		v, value, err := h.shown(r, reader, c, info, settingsLevel{}, overrides)
		if err != nil {
			internalError(w, r.Context(), "settings: read a value for the list failed", err)
			return
		}
		shownRows, err := reader.tenantRows(info.Key, v, value)
		if err != nil {
			internalError(w, r.Context(), "settings: read the tenant of the home scope failed", err)
			return
		}
		views = append(views, settingView{
			Key:          info.Key,
			EnvVar:       info.EnvVar,
			Type:         info.Type,
			Mutability:   info.Mutability,
			Value:        value,
			Source:       apiSource(v.Config.Source(info.Key)),
			Default:      info.Default,
			Sensitive:    info.Sensitive,
			Desc:         info.Desc,
			Instructions: instr,
			Refused:      h.refusedViewOf(r, c, info.Key, rows, rs, mutationScope(ar), v.Unread),
			TenantRows:   shownRows,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"success": true, "settings": views})
}

// HandleGet implements GET /api/settings/{key}.
func (h *SettingsHandler) HandleGet(w http.ResponseWriter, r *http.Request) {
	key := chi.URLParam(r, "key")
	info, ok := config.KeyByName(key)
	if !ok {
		h.unknownKey(w, key)
		return
	}
	lv, ok := h.level(w, r, key)
	if !ok {
		return
	}
	overrides, rows, err := h.loadOverrideMap(r, lv.read)
	if err != nil {
		internalError(w, r.Context(), "settings: load overrides failed", err)
		return
	}
	// Audit reads the history of the LEVEL one writes (mutationScope): a tenant-admin
	// its own scope, an operator _global (§4.5). The trigger spiegelt the scope.
	audit, err := store.ListSettingAudit(r.Context(), h.pool, key, lv.write, auditLimit)
	if err != nil {
		internalError(w, r.Context(), "settings: load audit failed", err)
		return
	}
	c := h.generation(r, lv) // effective tenant>global view (03-W5 §4.5)
	instr, err := h.instructionsView(r, c, info.Key)
	if err != nil {
		internalError(w, r.Context(), "settings: read instructions base failed", err)
		return
	}
	reader := h.reader(r, lv)
	v, value, err := h.shown(r, reader, c, info, lv, overrides)
	if err != nil {
		internalError(w, r.Context(), "settings: read the value failed", err)
		return
	}
	shownRows, err := reader.tenantRows(key, v, value)
	if err != nil {
		internalError(w, r.Context(), "settings: read the tenant of the home scope failed", err)
		return
	}
	if audit, err = reader.history(key, audit); err != nil {
		internalError(w, r.Context(), "settings: read the tenant of the home scope failed", err)
		return
	}
	if !h.stillNamed(w, r, lv) {
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"success": true,
		"setting": settingView{
			Key:          info.Key,
			EnvVar:       info.EnvVar,
			Type:         info.Type,
			Mutability:   info.Mutability,
			Value:        value,
			Source:       apiSource(v.Config.Source(info.Key)),
			Default:      info.Default,
			Sensitive:    info.Sensitive,
			Desc:         info.Desc,
			Instructions: instr,
			Refused:      h.refusedViewOf(r, c, info.Key, rows, lv.read, lv.write, v.Unread),
			TenantRows:   shownRows,
		},
		"audit": audit,
	})
}

// HandlePut implements PUT /api/settings/{key}. Validation runs BEFORE
// persist by building the candidate config from the would-be row set through
// the same path the reload uses (settings.BuildFromRows) — a key whose
// override would be ignored or dropped is a 422, never a silent no-op row.
func (h *SettingsHandler) HandlePut(w http.ResponseWriter, r *http.Request) {
	key := chi.URLParam(r, "key")
	info, ok := config.KeyByName(key)
	if !ok {
		h.unknownKey(w, key)
		return
	}
	if msg, blocked := mutabilityBlock(info); blocked {
		writeJSON(w, http.StatusConflict, map[string]any{"success": false, "error": msg})
		return
	}

	var body struct {
		Value json.RawMessage `json:"value"`
		// ConfirmSensitivityDowngrade unlocks LOWERING a guarded
		// pool.default_*_sensitivity key (F3 §3.5): one wrong write on
		// 'public' would mark ALL new unclassified blocks external-eligible.
		ConfirmSensitivityDowngrade bool `json:"confirm_sensitivity_downgrade"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"success": false, "error": "invalid JSON body"})
		return
	}
	raw, err := settings.ScalarValue(body.Value)
	if err != nil {
		writeJSON(w, http.StatusUnprocessableEntity, map[string]any{
			"success": false, "error": fmt.Sprintf("validation: %s: %v", key, err)})
		return
	}
	if info.Type == "bool" && raw != "true" && raw != "false" {
		// The legacy-exact bool parser would silently turn anything but
		// "true" into false — API input gets the strict check instead.
		writeJSON(w, http.StatusUnprocessableEntity, map[string]any{
			"success": false, "error": fmt.Sprintf("validation: %s must be true or false", key)})
		return
	}
	// /v1 only with its ingress protection (F-W8, design/04 §7.2 no. 1):
	// before any database work, so a refused write leaves no row. Turning it
	// off stays free.
	if info.Guard == config.GuardFederationIngress && raw == "true" && !h.ingress.Registered() {
		writeJSON(w, http.StatusConflict, map[string]any{"success": false,
			"error": fmt.Sprintf("%s: %s — the router serves no model group with the LoopGuard and the PeerIngress in front of it", key, ingressMissingText)})
		return
	}
	// Two-write-worlds scope resolution (§4.1a/§4.5): the write targets mutationScope
	// (operator → _global, tenant-admin → own scope), the candidate validates the
	// effective readScopes view, and secret_refs resolve at the write scope with
	// the tenant's gated _global fallback. allowShared is read at the tenant scope
	// (operator never needs it — _global resolution ignores it).
	ar := AuthResultFromContext(r.Context())
	lv, ok := h.level(w, r, key)
	if !ok {
		return
	}
	ws, rs := lv.write, lv.read
	if code, msg := h.tenantWriteBlock(info, ws, raw); msg != "" {
		writeJSON(w, code, map[string]any{"success": false, "error": msg})
		return
	}
	allowShared, err := h.allowsShared(r, ws)
	if err != nil {
		internalError(w, r.Context(), "settings: shared-secrets opt-in check failed", err)
		return
	}

	if info.Sensitive {
		if code, msg := h.checkSecretRef(r, key, raw, ar, allowShared); msg != "" {
			writeJSON(w, code, map[string]any{"success": false, "error": msg})
			return
		}
	}
	normalized := normalizedJSON(info, raw)

	// Candidate build: current rows with this write mixed in, through the exact
	// reload path. Applied == the override took effect from the DB layer — the
	// operator's _global ("settings") OR a tenant's own scope ("tenant"); anything
	// else means it would be ignored — reject with the build's reason. A
	// tenant-scope row on a global-only key never gets here: the global-only
	// check above refuses it first (the build alone read a _global row of the
	// same key as "applied" and let it through).
	baseRows, err := store.LoadSettingOverridesMulti(r.Context(), h.pool, rs)
	if err != nil {
		internalError(w, r.Context(), "settings: load overrides failed", err)
		return
	}
	candRows := upsertRow(baseRows, key, normalized, ws)
	candidate, candIssues := settings.BuildFromRowsScoped(r.Context(), h.pool, candRows, rs, ws, allowShared)
	if reason, refused := h.writeRefused(r, candidate, candIssues, key, normalized, rs, ws, allowShared); refused {
		writeJSON(w, http.StatusUnprocessableEntity, map[string]any{
			"success": false,
			"error":   fmt.Sprintf("validation: %s: %s", key, reason),
		})
		return
	}
	base, baseIssues := settings.BuildFromRowsScoped(r.Context(), h.pool, baseRows, rs, ws, allowShared)
	reader := h.reader(r, lv)
	warnings := append([]string{}, newWarnings(reader.issues(candIssues), baseIssues)...)
	warnings = append(warnings, shippedCopyWarning(key, raw)...)

	// Previous effective value + source, masked, BEFORE the swap. The override
	// map is precedence-aware so a tenant's own ref name shows, not _global's.
	prevOverrides := overrideMapByPrecedence(baseRows, rs)
	own := h.generation(r, lv) // pre-swap effective tenant>global view (03-W5 §4.5)
	prev, prevValue, err := h.shown(r, reader, own, info, lv, prevOverrides)
	if err != nil {
		internalError(w, r.Context(), "settings: read the previous value failed", err)
		return
	}
	previous := map[string]any{
		"value":  prevValue,
		"source": apiSource(prev.Config.Source(key)),
	}
	warnings = append(warnings, h.refusedRowWarning(r, candidate, key, baseRows, rs, ws, prev.Unread)...)

	// Guarded sensitivity defaults (F3 §3.5): LOWERING needs an explicit
	// confirm (downgradeGuard), from what the rows of the written level set, as
	// for a DELETE (removalGuard). The generation can be from before one of
	// them was written.
	was := base
	if settings.SettingsUnread(own) {
		was = own
	}
	if refusal := downgradeGuard(r, info, raw, was, body.ConfirmSensitivityDowngrade); refusal != "" {
		writeJSON(w, http.StatusUnprocessableEntity, map[string]any{"success": false, "error": refusal + confirmCommand("set "+key+" "+raw, lv)})
		return
	}

	lv.guarded, lv.seen = info.Guard == guardSensitivityDowngrade, baseRows
	displaced, err := h.writeSetting(r, key, normalized, lv)
	if err != nil {
		writeSettingError(w, r, "settings: persist failed", err)
		return
	}
	warnings = append(warnings, displacedWarning(key, displaced)...)
	if err := h.reload(r); err != nil {
		// Persisted but not live — never report that as plain success.
		internalError(w, r.Context(), "settings: persisted but reload failed", err)
		return
	}

	// reload Replaced the _global base and wiped the tenant cache, so this
	// read rebuilds the shown generation with the fresh row.
	nowOverrides := prevOverrides
	nowOverrides[key] = normalized
	v, value, err := h.shown(r, reader, h.generation(r, lv), info, lv, nowOverrides)
	if err != nil {
		// As for a failed reload: the value in effect is not known.
		internalError(w, r.Context(), "settings: persisted but the value in effect could not be read", err)
		return
	}
	now := v.Config
	effect, err := h.effectWarnings(r, reader, info, raw, lv, was, candidate, v)
	if err != nil {
		internalError(w, r.Context(), "settings: persisted but the scopes of the caller's tenant could not be read", err)
		return
	}
	warnings = append(warnings, effect...)
	resp := map[string]any{
		"success":  true,
		"key":      key,
		"value":    value,
		"source":   apiSource(now.Source(key)),
		"previous": previous,
		"warnings": warnings,
	}
	h.addInstructionsAfterWrite(r, now, key, resp)
	writeJSON(w, http.StatusOK, resp)
}

// displacedWarning: a cosine of another model's space left the row (issue
// #651, point 2): named, since the row holds one value per scope. After a
// rollback the key falls back as for any row of another model — to the next
// scope's row written under that model, else to the environment value or the
// default — not to the default alone (issue #660, point 7).
func displacedWarning(key string, displaced *store.DisplacedSetting) []string {
	if displaced == nil {
		return nil
	}
	return []string{fmt.Sprintf(
		"replaced %s = %s, written under the embedding model %s: it counted only while that model serves; after a rollback to it this scope has no value for it, and the key falls back to the next scope's value written under that model, else to the environment value or the default — write it again then",
		key, string(displaced.Value), displaced.Model)}
}

// downgradeGuard is the guard of a guard:"sensitivity-downgrade" key (F3
// §3.5): a value below the current one at the written level (own, what that
// level's rows set) needs the confirm flag; refusal is the 422 text without it. The
// value is already type-valid (the candidate build passed), so the rank
// comparison is sound; raising stays free. With the flag the write is logged,
// and downgradeWarning names what takes effect. On a settings.TenantWide key
// own is the level's value and not the one the tenant's other rows hold: the
// guard is about what this row protects. In a start that did not read the
// settings (settings.SettingsUnread) own holds credentials in place of the
// value the rows set, and the refusal and the warning say so without naming a
// row.
func downgradeGuard(r *http.Request, info config.KeyInfo, raw string, own *config.Config, confirmed bool) (refusal string) {
	key := info.Key
	curSens, newSens, lowers := lowersSensitivity(info, raw, own)
	switch {
	case !lowers:
		return ""
	case confirmed:
		slog.Warn("settings: confirmed sensitivity default downgrade",
			"key", key, "from", string(curSens), "to", string(newSens),
			"request_id", RequestIDFromContext(r.Context()))
		return ""
	case own.RowRefused(key) && settings.SettingsUnread(own):
		// A start that did not read the settings (issue #750): the
		// generation holds credentials in place of whatever the rows set,
		// which may be credentials as well (the block default's default,
		// an operator's row); it does not know which.
		return fmt.Sprintf(
			"validation: %s: the current value is %s: the settings were not read at start, and this generation holds %s in place of the value the rows set; writing %s can mark new unclassified content as eligible for lower-trust backends once a reload reads the settings — repeat with \"confirm_sensitivity_downgrade\": true",
			key, curSens, curSens, newSens)
	case own.RowRefused(key):
		// The current value is credentials because a settings row on the
		// key does not take effect (config.MergeMax, issue #750), not
		// because anyone set it.
		return fmt.Sprintf(
			"validation: %s: the current value is %s because a settings row on the key does not take effect; writing %s marks new unclassified content as eligible for lower-trust backends once that row is fixed — repeat with \"confirm_sensitivity_downgrade\": true",
			key, curSens, newSens)
	}
	return fmt.Sprintf(
		"validation: %s: lowering %s → %s marks new unclassified content as eligible for lower-trust backends — repeat with \"confirm_sensitivity_downgrade\": true",
		key, curSens, newSens)
}

// confirmCommand names the command that confirms the write a guard refused, as
// it was sent: the web settings page shows the refusal and has no way to
// confirm (web/src/lib/settings.ts), so the parameter of the API alone led
// nowhere from there.
func confirmCommand(write string, lv settingsLevel) string {
	scope := ""
	if lv.tenant != "" {
		scope = " --scope " + lv.write
	}
	return fmt.Sprintf(" (the settings page cannot confirm it, the CLI does: ctx settings %s%s --confirm-sensitivity-downgrade)", write, scope)
}

// guardSensitivityDowngrade is the registry's guard of a key whose value is not
// lowered without a confirm.
const guardSensitivityDowngrade = "sensitivity-downgrade"

// lowersSensitivity reports whether raw, written on a
// guard:"sensitivity-downgrade" key, is below the value own holds.
func lowersSensitivity(info config.KeyInfo, raw string, own *config.Config) (from, to backends.Sensitivity, lowers bool) {
	if info.Guard != guardSensitivityDowngrade {
		return "", "", false
	}
	cur, _ := config.RenderValue(own, info.Key)
	from, to = backends.Sensitivity(fmt.Sprint(cur)), backends.Sensitivity(raw)
	return from, to, to.Rank() < from.Rank()
}

// removal is what a DELETE at a level changes there: the configurations built
// from rows, the level's, with and without the one it removes, as a PUT's
// candidate is, and rest, the rows that stay. found is false without a row.
type removal struct {
	before, after *config.Config
	rows, rest    []store.SettingOverride
	found         bool
}

func (h *SettingsHandler) removalOf(r *http.Request, key string, lv settingsLevel) (removal, error) {
	rows, err := store.LoadSettingOverridesMulti(r.Context(), h.pool, lv.read)
	if err != nil {
		return removal{}, err
	}
	rm := removal{rows: rows, rest: slices.DeleteFunc(slices.Clone(rows), func(row store.SettingOverride) bool { return row.Key == key && row.Scope == lv.write })}
	rm.found = len(rm.rest) < len(rows)
	rm.before, _ = settings.BuildFromRowsScoped(r.Context(), h.pool, rows, lv.read, lv.write, false)
	rm.after, _ = settings.BuildFromRowsScoped(r.Context(), h.pool, rm.rest, lv.read, lv.write, false)
	return rm, nil
}

// removalGuard is downgradeGuard for a DELETE: where the level at the row's
// scope is below the one before once the row is gone (the scope's other rows,
// the environment or the default give it then), the removal needs the confirm
// (settingsLevel.confirmed); refusal is the 422 text without it. A row that
// does not take effect holds its scope at credentials, so removing it lowers
// that, and where another such row stays, the level without this one is not
// known.
func removalGuard(r *http.Request, info config.KeyInfo, lv settingsLevel, rm removal) (refusal string) {
	level, _ := config.RenderValue(rm.after, info.Key)
	from, to, lowers := lowersSensitivity(info, fmt.Sprint(level), rm.before)
	unknown := rm.found && rm.after.RowRefused(info.Key)
	switch {
	case !lowers && !unknown:
		return ""
	case lv.confirmed:
		slog.Warn("settings: confirmed sensitivity default downgrade",
			"key", info.Key, "from", string(from), "to", string(to), "removed_at", lv.write,
			"request_id", RequestIDFromContext(r.Context()))
		return ""
	case unknown:
		return fmt.Sprintf(
			"validation: %s: without the row at %s the level there is up to a settings row that does not take effect, and can be lower once that row is fixed — repeat with ?%s=true",
			info.Key, lv.write, confirmParam)
	}
	why := ""
	if rm.before.RowRefused(info.Key) {
		why = " (held because a settings row on the key does not take effect)"
	}
	return fmt.Sprintf(
		"validation: %s: removing the row at %s lowers the level there from %s%s to %s, which makes content eligible for lower-trust backends — repeat with ?%s=true",
		info.Key, lv.write, from, why, to, confirmParam)
}

// removalWarnings says after a DELETE what the value in effect fell to, and
// which rows that stay do not take effect. v is what holds now (inEffect).
func (h *SettingsHandler) removalWarnings(r *http.Request, info config.KeyInfo, lv settingsLevel, rm removal, v settings.TenantView) []string {
	level, _ := config.RenderValue(rm.after, info.Key)
	return append(loweredInEffect(info, fmt.Sprint(level), lv, rm.before, rm.after, v),
		h.refusedRowWarning(r, rm.after, info.Key, rm.rest, lv.read, lv.write, v.Unread)...)
}

// downgradeWarning names the value that takes effect (took) after a confirmed
// downgrade (downgradeGuard, removalGuard): a tenant's value does not go below the _global
// value (config.MergeMax, issue #750; heldByGlobalFloor names it), nor below
// the tenant's rows at its other scopes (heldByTenantRows), so nothing may
// have been lowered, and then there is no such warning.
func downgradeWarning(info config.KeyInfo, raw string, own, took *config.Config) []string {
	curSens, _, lowers := lowersSensitivity(info, raw, own)
	effVal, _ := config.RenderValue(took, info.Key)
	effSens := backends.Sensitivity(fmt.Sprint(effVal))
	if !lowers || effSens.Rank() >= curSens.Rank() {
		return nil
	}
	if own.RowRefused(info.Key) && settings.SettingsUnread(own) {
		return []string{fmt.Sprintf("sensitivity default lowered %s → %s (confirmed); %s was held in place of the value the rows set, since the settings were not read at start",
			curSens, effSens, curSens)}
	}
	return []string{fmt.Sprintf("sensitivity default lowered %s → %s (confirmed)", curSens, effSens)}
}

// effectWarnings names what a write of raw at lv changed in effect, and what
// keeps it from holding: own is the level's generation before the write, cand
// the candidate, v what holds after it (inEffect). An error means that the
// scopes the caller knows (settingReader.knows) could not be read.
func (h *SettingsHandler) effectWarnings(r *http.Request, s *settingReader, info config.KeyInfo, raw string, lv settingsLevel, own, cand *config.Config, v settings.TenantView) ([]string, error) {
	held, err := s.heldByGlobalFloor(info.Key, raw, lv.write, cand, tookEffect(info.Key, lv, cand, v))
	if err != nil {
		return nil, err
	}
	byRows, err := h.heldByTenantRows(r, s, info.Key, raw, lv, v)
	if err != nil {
		return nil, err
	}
	return slices.Concat(loweredInEffect(info, raw, lv, own, cand, v), held, byRows), nil
}

// loweredInEffect is downgradeWarning for what a write at lv changed in effect
// (tookEffect). Beside a row of the tenant on a floor that cannot be read
// nothing was lowered: nothing is sent, and v holds the scope's own value
// (settings.TenantView.Unread); refusedRowWarning says so.
func loweredInEffect(info config.KeyInfo, raw string, lv settingsLevel, own, cand *config.Config, v settings.TenantView) []string {
	if settings.TenantWide(info.Key) && lv.write != store.GlobalScope && len(v.Unread) > 0 {
		return nil
	}
	return downgradeWarning(info, raw, own, tookEffect(info.Key, lv, cand, v))
}

// tookEffect is the configuration that holds what a write at lv changed: the
// written level's, cand, and on a settings.TenantWide key at a tenant's scope
// what holds beside the tenant's other rows (inEffect).
func tookEffect(key string, lv settingsLevel, cand *config.Config, v settings.TenantView) *config.Config {
	if settings.TenantWide(key) && lv.write != store.GlobalScope {
		return v.Config
	}
	return cand
}

// shippedCopyWarning: a PUT of mcp.instructions whose text equals a shipped
// wording stores no own text (#315) — said at the write, where the operator
// would otherwise read back "their" value while the newest wording is sent.
func shippedCopyWarning(key, raw string) []string {
	if key != mcpInstructionsKey {
		return nil
	}
	st := config.ResolveMCPInstructions(true, raw, mcpInstructionsHistory())
	if st.Matches == 0 {
		return nil
	}
	return []string{fmt.Sprintf(
		"%s: the text equals shipped wording #%d, so it is not an own text — the instance sends the newest shipped wording (#%d) and follows updates; unset the key to drop the copy",
		key, st.Matches, st.Current.ID)}
}

// writeRefused reports whether the written value would not take effect, and
// the build's reason: the candidate's value of key does not come from a
// settings row. On a MergeMax key (config.MergesByMax) every row of the key
// counts, so the candidate's source can be the _global row while the written
// one is refused (issue #758: a level or a form the binary cannot read). The
// written row is then built alone through the same path, and refused unless
// it takes effect by itself. The reason is that build's: the candidate's can
// be about the operator's row, and quote a scope of another tenant from it.
func (h *SettingsHandler) writeRefused(r *http.Request, candidate *config.Config, candIssues []config.Issue,
	key string, value json.RawMessage, rs []string, ws string, allowShared bool) (string, bool) {
	applied := appliedFromDB(candidate.Source(key))
	if !config.MergesByMax(key) {
		if !applied {
			return issueFor(candIssues, key), true
		}
		return "", false
	}
	alone, aloneIssues := settings.BuildFromRowsScoped(r.Context(), h.pool, upsertRow(nil, key, value, ws), rs, ws, allowShared)
	if !applied || alone.RowRefused(key) || !appliedFromDB(alone.Source(key)) {
		return issueFor(aloneIssues, key), true
	}
	return "", false
}

// heldByGlobalFloor: a tenant admin's write (writeScope is not _global) of a
// key whose _global value is a lower bound (config.MergesByMax, the four
// sensitivity keys; issue #750) is accepted as written, and a level it sets
// below the operator's keeps the operator's: per scope for the floor, the
// value itself for a sensitivity, whose _global value is the operator's row
// or else the default. Said at the write, naming what holds, since the
// answer's value is the effective one and not the one written. Accepted
// rather than refused: the row is the tenant's own value, and it takes effect
// as written where the operator lowers its value later. The levels named are
// what GET /api/settings shows the same caller as the effective value: a level
// that is higher in took, what took effect, is one a row of the tenant at
// another scope holds, and heldByTenantRows names that; a scope the caller does
// not know (knows) is not named, as no answer says that the operator floors
// it. An error means that the caller's scopes could not be read.
func (s *settingReader) heldByGlobalFloor(key, raw, writeScope string, cand, took *config.Config) ([]string, error) {
	if !config.MergesByMax(key) || writeScope == store.GlobalScope || cand.RowRefused(key) {
		// A refused row leaves the value unknown (a scalar holds credentials
		// for it): refusedRowWarning says so, this would call it _global's.
		return nil, nil
	}
	v, _ := config.RenderValue(cand, key)
	t, _ := config.RenderValue(took, key)
	effective, isFloor := v.(config.ScopeFloor)
	if !isFloor {
		level := backends.Sensitivity(fmt.Sprint(v))
		if level.Rank() <= backends.Sensitivity(raw).Rank() || backends.Sensitivity(fmt.Sprint(t)).Rank() > level.Rank() {
			return nil, nil
		}
		return []string{fmt.Sprintf(
			"%s: the _global value (the operator's row, else the default) is a lower bound, a tenant's value only raises it: stays %s",
			key, level)}, nil
	}
	var written map[string]string
	_ = json.Unmarshal([]byte(raw), &written) // the candidate build accepted it
	var held []string
	for scope, level := range written {
		e, ok := effective[scope]
		if !ok || e.Rank() <= backends.Sensitivity(level).Rank() || t.(config.ScopeFloor)[scope] != e {
			continue
		}
		known, err := s.knows(scope)
		if err != nil {
			return nil, err
		}
		if known {
			held = append(held, fmt.Sprintf("%s stays %s", scope, e))
		}
	}
	if len(held) == 0 {
		return nil, nil
	}
	slices.Sort(held)
	return []string{fmt.Sprintf(
		"%s: the floor the operator set at _global is a lower bound, a tenant's floor only raises it: %s",
		key, strings.Join(held, ", "))}, nil
}

// refusedRowWarning: the written row takes effect (writeRefused passed),
// and another row on key in the candidate still does not — on a MergeMax key
// every row counts, so a valid tenant write beside an unreadable _global row
// (B4 of the check of #762, issue #750). Said at the write, naming the
// scopes and never the value: nothing is sent on the scope floor or the
// audit floor, and a default sensitivity holds credentials and goes on
// sending at that level, until that row is fixed. unread are the scopes of the
// tenant's rows on a floor that do not take effect
// (settings.TenantView.Unread); the one written now is not one of them any
// more.
func (h *SettingsHandler) refusedRowWarning(r *http.Request, cand *config.Config, key string, rows []store.SettingOverride, rs []string, ws string, unread []string) []string {
	var scopes []string
	if cand.RowRefused(key) {
		scopes = h.refusedScopes(r, key, rows, rs, ws, ws)
	}
	scopes = addScopes(scopes, slices.DeleteFunc(slices.Clone(unread), func(s string) bool { return s == ws }))
	if len(scopes) == 0 {
		return nil
	}
	var effect string
	switch {
	case key == settings.ScopeFloorKey || key == settings.AuditMinKey:
		effect = "; nothing is sent on it until that row is fixed"
	case config.MergesByMax(key):
		// The two default sensitivities: Build sets the value to
		// credentials, and what the key governs is still sent at it.
		effect = "; it holds credentials until that row is fixed, and what it governs still goes to backends that take credentials"
	}
	return []string{fmt.Sprintf(
		"%s: the row at %s does not take effect (a value this binary cannot read) — the value is not the one the settings hold%s",
		key, strings.Join(scopes, ", "), effect)}
}

// mcpInstructionsEnabledKey is the switch of the MCP instructions.
const mcpInstructionsEnabledKey = "mcp.instructions_enabled"

// addInstructionsAfterWrite puts the mcp.instructions comparison of the
// post-write generation into a PUT/DELETE answer of either mcp.instructions
// key (#315), so a client that renders it (the settings page) does not show
// the state from before the write. A failed metadata read leaves the field
// out — the write itself succeeded.
func (h *SettingsHandler) addInstructionsAfterWrite(r *http.Request, c *config.Config, key string, resp map[string]any) {
	if key != mcpInstructionsKey && key != mcpInstructionsEnabledKey {
		return
	}
	instr, err := h.instructionsView(r, c, mcpInstructionsKey)
	if err != nil {
		slog.Warn("settings: instructions comparison after write unavailable", "error", err,
			"request_id", RequestIDFromContext(r.Context()))
		return
	}
	resp["instructions"] = instr
}

// HandleDelete implements DELETE /api/settings/{key} — remove the override,
// revert to env/default. The response carries the post-revert effective
// value (masked for sensitive keys, §3.4). On a guard:"sensitivity-downgrade"
// key a removal that lowers the value needs the confirm (removalGuard), and
// warnings says what the value in effect fell to.
func (h *SettingsHandler) HandleDelete(w http.ResponseWriter, r *http.Request) {
	key := chi.URLParam(r, "key")
	info, ok := config.KeyByName(key)
	if !ok {
		h.unknownKey(w, key)
		return
	}

	lv, ok := h.level(w, r, key)
	if !ok {
		return
	}
	// Removing the _global override falls back to the env/default value: for
	// a guard:"federation-ingress" key that is "on" when CTX_GATEWAY_ENABLED
	// says so, which is the same as a PUT true (F-W8). A tenant scope never
	// holds a row of the global-only key, its delete changes nothing.
	if info.Guard == config.GuardFederationIngress && lv.write == store.GlobalScope && !h.ingress.Registered() {
		if base, _ := config.FromEnv(); base != nil {
			if v, ok := config.RenderValue(base, key); ok && v == true {
				writeJSON(w, http.StatusConflict, map[string]any{"success": false,
					"error": fmt.Sprintf("%s: %s — removing the override would turn it on from the environment", key, ingressMissingText)})
				return
			}
		}
	}

	// Every row of the four sensitivity keys counts, so what a removal changes
	// is read from the rows that stay; the scope floor has no confirm.
	lv.guarded = info.Guard == guardSensitivityDowngrade
	var rm removal
	if config.MergesByMax(key) {
		var err error
		if rm, err = h.removalOf(r, key, lv); err != nil {
			internalError(w, r.Context(), "settings: load overrides failed", err)
			return
		}
	}
	if lv.guarded {
		lv.seen = rm.rows
		if refusal := removalGuard(r, info, lv, rm); refusal != "" {
			writeJSON(w, http.StatusUnprocessableEntity, map[string]any{"success": false, "error": refusal + confirmCommand("unset "+key, lv)})
			return
		}
	}

	found, err := h.deleteSetting(r, key, lv)
	if err != nil {
		writeSettingError(w, r, "settings: delete failed", err)
		return
	}
	if !found {
		writeJSON(w, http.StatusNotFound, map[string]any{
			"success": false, "error": fmt.Sprintf("no override set for %s", key)})
		return
	}
	if err := h.reload(r); err != nil {
		internalError(w, r.Context(), "settings: deleted but reload failed", err)
		return
	}

	v, value, err := h.shown(r, h.reader(r, lv), h.generation(r, lv), info, lv, nil) // post-revert effective view (03-W5 §4.5): the next layer's value
	if err != nil {
		internalError(w, r.Context(), "settings: deleted but the value in effect could not be read", err)
		return
	}
	c := v.Config
	resp := map[string]any{
		"success": true,
		"key":     key,
		"value":   value,
		"source":  apiSource(c.Source(key)),
	}
	if config.MergesByMax(key) {
		if warnings := h.removalWarnings(r, info, lv, rm, v); len(warnings) > 0 {
			resp["warnings"] = warnings
		}
	}
	h.addInstructionsAfterWrite(r, c, key, resp)
	writeJSON(w, http.StatusOK, resp)
}

// checkSecretRef gates sensitive-key values (§2.3): format first, then
// existence in context_secrets — a plaintext provider key set as the value
// would otherwise land verbatim in context_settings AND the append-only
// audit. Returns (status, message); empty message = pass.
func (h *SettingsHandler) checkSecretRef(r *http.Request, key, raw string, ar *auth.AuthResult, allowShared bool) (int, string) {
	if !store.ValidSecretName(raw) {
		return http.StatusUnprocessableEntity, fmt.Sprintf(
			"validation: %s takes a secret NAME (lowercase [a-z0-9._-], max 128 chars), never the secret value — create the secret first", key)
	}
	// A server-managed name never resolves for a secret_ref
	// (store.ResolveRefSecret): refused, whether it exists or not.
	if store.ServerManagedSecretName(raw) {
		return http.StatusUnprocessableEntity, "validation: " + key + " " + serverManagedRefMessage
	}
	// The gate follows the RESOLVER (§4.5/D2): existence in the scopes
	// tenantSecretResolver will search — the tenant scope plus, with the
	// allow_shared_secrets opt-in, _global. Tenant-only would 422 exactly the
	// _global-only ref the resolver could find via the gated fallback; an
	// ungated _global would 200 a ref the resolver would NOT resolve (strict
	// isolation). Exists in ANY resolver scope ⇒ pass.
	for _, scope := range resolveScopes(ar, allowShared) {
		exists, err := store.SecretExists(r.Context(), h.pool, raw, scope)
		if err != nil {
			logRequestError(r.Context(), "settings: secret existence check failed", "error", err,
				"request_id", RequestIDFromContext(r.Context()))
			return http.StatusInternalServerError, "internal error"
		}
		if exists {
			return 0, ""
		}
	}
	return http.StatusUnprocessableEntity, fmt.Sprintf(
		"validation: %s references an unknown secret — create the secret first", key)
}

// writeSetting persists one override in an attributed transaction (the 051
// triggers emit audit + NOTIFY atomically with the row) at lv.write — operator
// _global or the tenant's own scope, or the scope of its tenant ?scope= names
// (level), NEVER the request body.
//
// A write of mcp.instructions also records, in the row's metadata, which
// shipped wording was current when the text was written (#315): the base the
// settings view compares the newest shipped wording against after an update.
func (h *SettingsHandler) writeSetting(r *http.Request, key string, value json.RawMessage, lv settingsLevel) (*store.DisplacedSetting, error) {
	scope := lv.write
	return attributedTx(r.Context(), h.pool, func(tx pgx.Tx) (*store.DisplacedSetting, error) {
		if err := lv.hold(r.Context(), tx, key); err != nil {
			return nil, err
		}
		if key == mcpInstructionsKey {
			history := mcpInstructionsHistory()
			meta, _ := json.Marshal(map[string]int{mcpInstructionsBaseField: history[len(history)-1].ID})
			return nil, store.UpsertSettingWithMetadata(r.Context(), tx, key, scope, value, meta, actorID(r))
		}
		if config.IsCosineScale(key) {
			// A cosine of the serving embedding model's space: the row is
			// stamped with that model and counts only while it serves
			// (migration 202); the value of another model it replaces is
			// returned, for the answer (issue #651, point 2).
			return store.UpsertSettingStampedDisplacing(r.Context(), tx, key, scope, value, actorID(r))
		}
		return nil, store.UpsertSetting(r.Context(), tx, key, scope, value, actorID(r))
	})
}

// deleteSetting removes one override in an attributed transaction, the one at
// lv.write — a tenant-admin deletes only its own row, its owner one at a scope
// of the tenant as well, neither _global.
func (h *SettingsHandler) deleteSetting(r *http.Request, key string, lv settingsLevel) (bool, error) {
	return attributedTx(r.Context(), h.pool, func(tx pgx.Tx) (bool, error) {
		if err := lv.hold(r.Context(), tx, key); err != nil {
			return false, err
		}
		return store.DeleteSetting(r.Context(), tx, key, lv.write, actorID(r))
	})
}

// scopeLeftTenantMsg is the 409 of a write at a scope that stopped belonging
// to its tenant while the request ran (store.ErrScopeLeftTenant).
const scopeLeftTenantMsg = "the scope was given to another tenant, or taken from its tenant, while the request ran; nothing was written"

// settingChangedMsg is the 409 of a guarded write beside another one
// (store.ErrSettingChanged).
const settingChangedMsg = "the setting changed while the request ran; nothing was written — read it and repeat the request"

// writeSettingError answers a failed writeSetting or deleteSetting: 409 for a
// row of a tenant whose delete has begun, for one at a scope that left its
// tenant meanwhile, for one whose guard read rows that changed since
// (settingsLevel.hold) and for one PostgreSQL ended as a deadlock's victim
// (writeConflictReject: the one transaction is rolled back whole, so the same
// request can be sent again), else a fault.
func writeSettingError(w http.ResponseWriter, r *http.Request, msg string, err error) {
	if rej := writeConflictReject(err); rej != nil {
		writeJSONReject(w, rej)
		return
	}
	switch {
	case errors.Is(err, store.ErrSettingChanged):
		writeJSON(w, http.StatusConflict, map[string]any{"success": false, "error": settingChangedMsg})
	case errors.Is(err, store.ErrScopeLeftTenant):
		writeJSON(w, http.StatusConflict, map[string]any{"success": false, "error": scopeLeftTenantMsg})
	case !refuseTenantOffboarding(w, err):
		internalError(w, r.Context(), msg, err)
	}
}

// actorID extracts the acting key id for audit attribution.
func actorID(r *http.Request) *string {
	if ar := AuthResultFromContext(r.Context()); ar != nil && ar.ApiKeyID != "" {
		return &ar.ApiKeyID
	}
	return nil
}

// mutabilityBlock rejects writes on keys the override layer cannot serve
// (§7.3: no pending-restart state in F2; coupled = vector space).
//
// Historie (β9, E11): a superseded arm used to run FIRST here and answer the
// backend-pool pointer for the six role tuples. Those keys left the registry
// with the cut train (β3…β8), so the arm was unreachable, and the marker that
// selected it is gone. A PUT on one of the 29 retired names now takes the
// ordinary unknownKey path — a plain 404, like any other key the registry does
// not know (E13).
func mutabilityBlock(info config.KeyInfo) (string, bool) {
	switch info.Mutability {
	case "hot", "coupled:embed-cache":
		return "", false
	case "coupled":
		return fmt.Sprintf("%s is coupled to the embedding vector space; changing it requires a re-embed migration — set %s and restart", info.Key, envHint(info)), true
	default: // restart
		return fmt.Sprintf("%s is restart-only; set %s and restart", info.Key, envHint(info)), true
	}
}

func envHint(info config.KeyInfo) string {
	if info.EnvVar == "" {
		return "it via env (no env var exists for this key)"
	}
	return info.EnvVar
}

// normalizedJSON converts the raw scalar into its canonical JSONB form so the
// DB never carries type drift ("0.7" string vs 0.7 number). Unparseable
// numerics fall back to the string form — the candidate build then rejects
// them with the real parser's message instead of a duplicated check here.
func normalizedJSON(info config.KeyInfo, raw string) json.RawMessage {
	quote := func() json.RawMessage {
		b, _ := json.Marshal(raw)
		return b
	}
	switch info.Type {
	case "int", "seconds":
		if n, err := strconv.Atoi(raw); err == nil {
			return json.RawMessage(strconv.Itoa(n))
		}
		return quote()
	case "float", "hours":
		if _, err := strconv.ParseFloat(raw, 64); err == nil {
			return json.RawMessage(raw)
		}
		return quote() // hours keeps suffix forms ("45d") as strings
	case "bool":
		return json.RawMessage(raw) // pre-validated to true|false
	default:
		return quote()
	}
}

// upsertRow returns rows with the (key, mutationScope) row's value replaced or a new
// row at mutationScope appended. It matches on BOTH key and scope: a tenant write
// must add/replace the TENANT-scope row and leave any _global row of the same key
// in place (so the candidate build sees both and the tenant precedence wins),
// never silently overwrite the _global row.
func upsertRow(rows []store.SettingOverride, key string, value json.RawMessage, scope string) []store.SettingOverride {
	out := make([]store.SettingOverride, 0, len(rows)+1)
	replaced := false
	for _, row := range rows {
		if row.Key == key && row.Scope == scope {
			row.Value = value
			replaced = true
		}
		out = append(out, row)
	}
	if !replaced {
		out = append(out, store.SettingOverride{Key: key, Scope: scope, Value: value})
	}
	return out
}

// issueFor returns the build issue attributed to key, or a generic reason.
func issueFor(issues []config.Issue, key string) string {
	for _, is := range issues {
		if is.Field == key {
			return is.Msg
		}
	}
	return "override would not take effect"
}

// newWarnings returns the warning messages present in cand but not in base —
// the §2.3 cross-field advisories (dual-runner num_ctx, blend 1.0 + graph)
// surface on exactly the write that introduces them.
func newWarnings(cand, base []config.Issue) []string {
	seen := make(map[config.Issue]bool, len(base))
	for _, is := range base {
		seen[is] = true
	}
	var out []string
	for _, is := range cand {
		if is.Severity == config.SeverityWarn && !seen[is] {
			out = append(out, fmt.Sprintf("%s: %s", is.Field, is.Msg))
		}
	}
	return out
}

// globalOnlyTenantWrite refuses a write of a global-only key at a tenant scope
// (MT3-W2), fail-closed and before the candidate build. The build alone is not
// the gate: it reads a _global row of the same key as "applied from the DB",
// so it let a tenant-scope row through with a 200 — a row the overlay ignores,
// but one that store.TenantAllowsSharedSecrets reads directly at the tenant
// scope.
// tenantWriteBlock refuses what a tenant-scope write may not do before any
// database work: a global-only key (422, globalOnlyTenantWrite), and a
// toward-off key set back to false while the server-admin's _global value
// is true (403, archive.opt_out, #677) — a tenant may switch it off, and on
// again only where the server-admin left it on for every tenant. ""
// passes.
func (h *SettingsHandler) tenantWriteBlock(info config.KeyInfo, ws, raw string) (int, string) {
	if msg, blocked := globalOnlyTenantWrite(info.Key, ws); blocked {
		return http.StatusUnprocessableEntity, msg
	}
	if info.Guard != config.GuardTowardOff || ws == store.GlobalScope || raw != "false" {
		return 0, ""
	}
	if v, ok := config.RenderValue(h.cfg.Snapshot(), info.Key); ok && v == true { //nolint:forbidigo // MT 06 OWNER: the settings API reads the _global value a tenant write would override (toward-off guard), never a tenant generation.
		return http.StatusForbidden, fmt.Sprintf("%s: the server admin set it true for every tenant — only a server admin switches it back, at _global", info.Key)
	}
	return 0, ""
}

func globalOnlyTenantWrite(key, writeScope string) (string, bool) {
	if writeScope == store.GlobalScope || !config.IsGlobalOnly(key) {
		return "", false
	}
	return fmt.Sprintf("validation: %s is global-only — only a server admin sets it, for every tenant", key), true
}

func (h *SettingsHandler) unknownKey(w http.ResponseWriter, key string) {
	writeJSON(w, http.StatusNotFound, map[string]any{
		"success": false, "error": fmt.Sprintf("unknown settings key %q — GET /api/settings lists the registry", key)})
}
