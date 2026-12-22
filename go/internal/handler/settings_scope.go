package handler

import (
	"context"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"

	"github.com/GottZ/ctx/internal/auth"
	"github.com/GottZ/ctx/internal/config"
	"github.com/GottZ/ctx/internal/settings"
	"github.com/GottZ/ctx/internal/store"
)

// The tenant's rows on the write budget in the settings API (finding M1 of the
// check of PR #794).
//
// Of the rows a tenant keeps on query.rate_limit_write at its scopes the
// strictest holds for every key of the tenant (settings.WriteBudgetKey, issue
// #597). A tenant admin writes at its key's home scope, so an admin homed at
// another scope can lower the budget of the whole tenant, its owner's keys
// included, and the owner's own row lifts nothing. So GET shows the tenant's
// rows on the key (settingView.TenantRows) and a PUT names the stricter ones
// in its warning, and ?scope= addresses the row at another scope of the
// tenant, for the tenant's owner and a server-admin. The two sensitivity
// floors follow the same rule (settings.OwnerFloor, settings.OwnerAuditMin)
// and are not covered here: neither shows its rows at other scopes.

// settingsLevel is what a request on /api/settings/{key} addresses.
type settingsLevel struct {
	// write is the scope whose row it writes or removes and whose history it
	// reads: mutationScope, or the scope ?scope= names.
	write string
	// read are the scopes of its effective view: readScopes, or _global and
	// the named scope.
	read []string
	// tenant is the tenant that owns the named scope; "" without ?scope=.
	tenant string
}

// scopeRefusedText is the 403 of a named scope the caller does not administer
// as an owner: one text whether the scope is another tenant's, no tenant's or
// one of the caller's own tenant (an admin), so it tells nothing about it.
const scopeRefusedText = "scope: only the owner of the tenant the scope belongs to, or a server admin, addresses the row at another scope"

// level resolves what the request addresses. Without ?scope= that is
// mutationScope and readScopes, as for every key; naming the scope the
// request writes at anyway is the same. Any other scope is taken on
// settings.WriteBudgetKey alone, and only from a caller that administers the
// tenant that owns it: its owner — not an admin, whose reach stays its home
// scope — or a server-admin. A narrowed request is a member and does not get
// here. ok=false means the refusal has been written.
func (h *SettingsHandler) level(w http.ResponseWriter, r *http.Request, key string) (lv settingsLevel, ok bool) {
	ar := AuthResultFromContext(r.Context())
	lv = settingsLevel{write: mutationScope(ar), read: readScopes(ar)}
	refuse := func(code int, text string) (settingsLevel, bool) {
		writeJSON(w, code, map[string]any{"success": false, "error": text})
		return settingsLevel{}, false
	}
	// A scope that did not arrive as one name must not address the caller's
	// own row: an unset variable in a client's URL, a pair the parser drops,
	// a parameter these routes do not know (?Scope=, ?scope[]=).
	query, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		return refuse(http.StatusBadRequest, "malformed query")
	}
	for _, name := range slices.Sorted(maps.Keys(query)) {
		if name != "scope" {
			return refuse(http.StatusBadRequest, fmt.Sprintf("unknown query parameter %q: this route takes scope only", name))
		}
	}
	named, given := query["scope"]
	if !given {
		return lv, true
	}
	if len(named) != 1 || named[0] == "" || !utf8.ValidString(named[0]) {
		return refuse(http.StatusBadRequest, "scope must name one scope")
	}
	scope := named[0]
	switch {
	case scope == lv.write:
		return lv, true
	case key != settings.WriteBudgetKey:
		return refuse(http.StatusUnprocessableEntity, fmt.Sprintf(
			"validation: %s: scope is taken on %s only", key, settings.WriteBudgetKey))
	case ar == nil || (!ar.IsServerAdmin() && !ar.TenantRole.Delegates()):
		return refuse(http.StatusForbidden, scopeRefusedText)
	}
	tenant, _, _, err := store.TenantOfScope(r.Context(), h.pool, scope)
	if err != nil {
		internalError(w, r.Context(), "settings: tenant of the named scope failed", err)
		return settingsLevel{}, false
	}
	if !ar.IsTenantAdminOf(tenant) {
		return refuse(http.StatusForbidden, scopeRefusedText)
	}
	return settingsLevel{write: scope, read: []string{store.GlobalScope, scope}, tenant: tenant}, true
}

// hold is the first step of a write at lv in its transaction: a named scope is
// held with the tenant level found it in (store.HoldScopeTenant).
func (lv settingsLevel) hold(ctx context.Context, tx pgx.Tx) error {
	if lv.tenant == "" {
		return nil
	}
	return store.HoldScopeTenant(ctx, tx, lv.tenant, lv.write)
}

// shown is the scope whose configuration an answer at lv shows: the named one,
// else the caller's home scope, a server-admin's too.
func (lv settingsLevel) shown(ar *auth.AuthResult) string {
	if lv.tenant != "" {
		return lv.write
	}
	return ar.HomeScope
}

// generation is the configuration lv shows: the caller's own (03-W5 §4.5), or
// the one of the named scope.
func (h *SettingsHandler) generation(r *http.Request, lv settingsLevel) *config.Config {
	if lv.tenant != "" {
		return h.cfg.SnapshotForTenant(r.Context(), lv.write)
	}
	return h.cfg.SnapshotForRequest(r.Context())
}

// maskServerAdmins puts auditRedactedActorLabel in place of the label of a
// server-admin's key in a setting's history, for a reader below server-admin,
// as GET /api/audit does (redactActor): with ?scope= a server-admin writes at
// a tenant's scope, whose history the tenant reads.
func maskServerAdmins(ar *auth.AuthResult, audit []store.SettingAudit) []store.SettingAudit {
	if ar.IsServerAdmin() {
		return audit
	}
	masked := auditRedactedActorLabel
	for i := range audit {
		if audit[i].ByServerAdmin {
			audit[i].ActorLabel = &masked
		}
	}
	return audit
}

// tenantRowView is one row a tenant keeps on settings.WriteBudgetKey.
type tenantRowView struct {
	Scope string `json:"scope"`
	Value int    `json:"value"`
	// InEffect: Value is the value in effect at the scope the answer shows,
	// and a row of the tenant set it.
	InEffect bool `json:"in_effect"`
}

// tenantRows is settingView.TenantRows for key in c, the generation lv shows:
// the rows on settings.WriteBudgetKey of the tenant that owns the shown scope
// (the named one, else the caller's home scope, whose generation c is), nil
// on every other key. Every row for a caller that administers that tenant. To
// one that does not — a key homed in a scope of another tenant — only the
// rows at scopes it reads, so no scope name it could not see otherwise.
func (h *SettingsHandler) tenantRows(r *http.Request, c *config.Config, key string, lv settingsLevel) ([]tenantRowView, error) {
	ar := AuthResultFromContext(r.Context())
	if key != settings.WriteBudgetKey || ar == nil {
		return nil, nil
	}
	shown := lv.shown(ar)
	rows, err := settings.TenantWriteBudgetRows(r.Context(), h.pool, shown)
	if err != nil || len(rows) == 0 {
		return nil, err
	}
	tenant, _, _, err := store.TenantOfScope(r.Context(), h.pool, shown)
	if err != nil {
		return nil, err
	}
	every := ar.IsTenantAdminOf(tenant)
	var out []tenantRowView
	for _, row := range rows {
		if every || slices.Contains(ar.ReadScopes, row.Scope) {
			out = append(out, tenantRowView{Scope: row.Scope, Value: row.Limit,
				InEffect: c.Source(key) == config.SourceTenant && row.Limit == c.Query.RateLimitWrite})
		}
	}
	return out, nil
}

// heldByTenantWriteBudget names the write budget in effect when the written
// value is not it: the tenant holds a stricter one at another of its scopes,
// and the strictest counts for every key (settings.WriteBudgetKey, issue
// #597). In effect is the value at the scope the answer shows, which the text
// names. The stricter rows the caller may see (tenantRows) are named with
// their value, and how to remove one. A write at _global is a default the
// tenants' rows go before: it is warned about only with a stricter row to
// name. A failed read of the rows leaves the names out, the write succeeded.
func (h *SettingsHandler) heldByTenantWriteBudget(r *http.Request, key, raw string, lv settingsLevel, now *config.Config) []string {
	ar := AuthResultFromContext(r.Context())
	written, err := strconv.Atoi(raw)
	if key != settings.WriteBudgetKey || ar == nil || err != nil || written == now.Query.RateLimitWrite {
		return nil
	}
	rows, err := h.tenantRows(r, now, key, lv)
	if err != nil {
		slog.Warn("settings: the tenant's rows after a write could not be read", "key", key, "error", err,
			"request_id", RequestIDFromContext(r.Context()))
	}
	var stricter []string
	for _, row := range rows {
		if row.Value != written && config.StricterWriteLimit(written, row.Value) == row.Value {
			stricter = append(stricter, fmt.Sprintf("%s = %d", row.Scope, row.Value))
		}
	}
	if len(stricter) == 0 && lv.write == store.GlobalScope {
		return nil
	}
	text := fmt.Sprintf(
		"%s: %d is stored, %d is in effect at %s: the strictest value its tenant sets at one of its scopes holds for every key of the tenant",
		key, written, now.Query.RateLimitWrite, lv.shown(ar))
	if len(stricter) > 0 {
		text += fmt.Sprintf("; stricter: %s (the tenant's owner or a server admin removes such a row with DELETE /api/settings/%s?scope=<its scope>)",
			strings.Join(stricter, ", "), key)
	}
	return []string{text}
}
