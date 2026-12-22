package handler

import (
	"context"
	"fmt"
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
// strictest holds for every key of the tenant (settings.ReadWriteBudget, issue
// #597). A tenant admin writes at its key's home scope, so an admin homed at
// another scope can lower the budget of the whole tenant, its owner's keys
// included, and the owner's own row lifts nothing. So GET shows the tenant's
// rows on the key (settingView.TenantRows) and a PUT names the stricter ones
// in its warning, and ?scope= addresses the row at another scope of the
// tenant, for the tenant's owner and a server-admin. A key of another tenant
// homed in one of the scopes does not write the row there: it would set the
// limit of a tenant that is not its own. The two sensitivity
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
	// owner is the tenant that has to own write still when the row is written
	// (hold): the named scope's, and on settings.WriteBudgetKey the home
	// scope's, whose row holds for the whole tenant. "" holds nothing.
	owner string
}

// scopeRefusedText is the 403 of a named scope the caller does not administer
// as an owner: one text whether the scope is another tenant's, no tenant's or
// one of the caller's own tenant (an admin), so it tells nothing about it.
const scopeRefusedText = "scope: only the owner of the tenant the scope belongs to, or a server admin, addresses the row at another scope"

// foreignHomeText is the 403 of a write of the budget at a home scope another
// tenant owns.
const foreignHomeText = settings.WriteBudgetKey + ": the key's home scope belongs to another tenant, and the row there holds for every key of that tenant: only its owner, its admins or a server admin write it"

// level resolves what the request addresses. Without ?scope= that is
// mutationScope and readScopes, as for every key; naming the scope the
// request writes at anyway is the same. Any other scope is taken on
// settings.WriteBudgetKey alone, and only from a caller that administers the
// tenant that owns it: its owner — not an admin, whose reach stays its home
// scope — or a server-admin. A write of that key at the request's own level is
// refused when another tenant owns the home scope (ownBudgetRow). A narrowed
// request is a member and does not get here. ok=false means the refusal has
// been written.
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
		return h.ownBudgetRow(w, r, key, lv)
	}
	if len(named) != 1 || named[0] == "" || !utf8.ValidString(named[0]) {
		return refuse(http.StatusBadRequest, "scope must name one scope")
	}
	scope := named[0]
	switch {
	case scope == lv.write:
		return h.ownBudgetRow(w, r, key, lv)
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
	return settingsLevel{write: scope, read: []string{store.GlobalScope, scope}, tenant: tenant, owner: tenant}, true
}

// hold is the first step of a write at lv in its transaction: the scope is
// held with the tenant level found it in (store.HoldScopeTenant), so a scope
// that is given to another tenant meanwhile takes no row the caller may not
// write there.
func (lv settingsLevel) hold(ctx context.Context, tx pgx.Tx) error {
	if lv.owner == "" {
		return nil
	}
	return store.HoldScopeTenant(ctx, tx, lv.owner, lv.write)
}

// stillNamed reports whether the tenant level found the named scope in owns it
// after the scope's row and history were read: what was read is then that
// tenant's. false means the refusal has been written.
func (h *SettingsHandler) stillNamed(w http.ResponseWriter, r *http.Request, lv settingsLevel) bool {
	if lv.tenant == "" {
		return true
	}
	owner, _, _, err := store.TenantOfScope(r.Context(), h.pool, lv.write)
	if err != nil {
		internalError(w, r.Context(), "settings: tenant of the named scope failed", err)
		return false
	}
	if owner != lv.tenant {
		writeJSON(w, http.StatusForbidden, map[string]any{"success": false, "error": scopeRefusedText})
		return false
	}
	return true
}

// ownBudgetRow is the request's own level lv, unless it may not go on there:
// it may for any read, for any other key, and for a write of the budget at
// _global or at a scope that no other tenant owns. A key homed in a scope of
// another tenant (only a server-admin mints one) would set or lift the limit
// of every key of that tenant (settings.ReadWriteBudget). ok=false means the
// refusal has been written.
func (h *SettingsHandler) ownBudgetRow(w http.ResponseWriter, r *http.Request, key string, lv settingsLevel) (_ settingsLevel, ok bool) {
	if key != settings.WriteBudgetKey || r.Method == http.MethodGet || lv.write == store.GlobalScope {
		return lv, true
	}
	owner, _, owned, err := store.TenantOfScope(r.Context(), h.pool, lv.write)
	if err != nil {
		internalError(w, r.Context(), "settings: tenant of the home scope failed", err)
		return settingsLevel{}, false
	}
	if owned && !AuthResultFromContext(r.Context()).IsTenantAdminOf(owner) {
		writeJSON(w, http.StatusForbidden, map[string]any{"success": false, "error": foreignHomeText})
		return settingsLevel{}, false
	}
	lv.owner = owner
	return lv, true
}

// key is the tenant and the home scope of the key an answer at lv shows the
// configuration of: the caller's own, a server-admin's too, or, with a named
// scope, a key of the scope's tenant homed there.
func (lv settingsLevel) key(ar *auth.AuthResult) (tenant, scope string) {
	if lv.tenant != "" {
		return lv.tenant, lv.write
	}
	return ar.TenantID, ar.HomeScope
}

// generation is the configuration lv shows: the caller's own (03-W5 §4.5), or
// the one of the named scope.
func (h *SettingsHandler) generation(r *http.Request, lv settingsLevel) *config.Config {
	if lv.tenant != "" {
		return h.cfg.SnapshotForTenant(r.Context(), lv.write)
	}
	return h.cfg.SnapshotForRequest(r.Context())
}

// withBudget is c, the generation lv shows, as it answers for key: on
// settings.WriteBudgetKey with the budget in effect in place of the scope's
// own value, and the rows it was read from (settings.ReadWriteBudget); on
// every other key c itself. An error means that the budget could not be read:
// no value may be shown for it.
func (h *SettingsHandler) withBudget(r *http.Request, c *config.Config, key string, lv settingsLevel) (*config.Config, []settings.WriteBudgetRow, error) {
	ar := AuthResultFromContext(r.Context())
	if key != settings.WriteBudgetKey || ar == nil {
		return c, nil, nil
	}
	tenant, scope := lv.key(ar)
	b, err := writeBudgetOf(r.Context(), h.pool, h.cfg, tenant, scope)
	if err != nil {
		return nil, nil, err
	}
	return c.WithWriteLimit(b.Limit, b.Source), b.Rows, nil
}

// maskServerAdmins puts auditRedactedActorLabel in place of the actor's label
// in a setting's history unless the acting key is proven never to have been a
// server-admin's (store.SettingAudit.MaskActor), for a reader below
// server-admin, as GET /api/audit does (redactActor): with ?scope= a
// server-admin writes at a tenant's scope, whose history the tenant reads. An
// entry without an actor stays without one.
func maskServerAdmins(ar *auth.AuthResult, audit []store.SettingAudit) []store.SettingAudit {
	if ar.IsServerAdmin() {
		return audit
	}
	masked := auditRedactedActorLabel
	for i := range audit {
		if audit[i].MaskActor {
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
	// and one of the rows shown set it.
	InEffect bool `json:"in_effect"`
}

// tenantRows is settingView.TenantRows: rows, those the budget of c was read
// from (withBudget), nil when there are none. They are the rows of the tenant
// the caller administers and the one at the shown scope, its home scope or
// the named one, so no row names a scope the caller could not see otherwise.
func tenantRows(c *config.Config, rows []settings.WriteBudgetRow) []tenantRowView {
	var out []tenantRowView
	for _, row := range rows {
		out = append(out, tenantRowView{Scope: row.Scope, Value: row.Limit,
			InEffect: c.Source(settings.WriteBudgetKey) == config.SourceTenant && row.Limit == c.Query.RateLimitWrite})
	}
	return out
}

// heldByTenantWriteBudget names the write budget in effect when the written
// value is not it: the tenant holds a stricter one at another of its scopes,
// and the strictest counts for every key (settings.ReadWriteBudget, issue
// #597). In effect is the value of now at the scope the answer shows, which
// the text names. The stricter ones of rows, those now was read from, are
// named with their value, and how to remove one. A write at _global is a
// default the tenants' rows go before: it is warned about only with a
// stricter row to name.
func (h *SettingsHandler) heldByTenantWriteBudget(r *http.Request, key, raw string, lv settingsLevel, now *config.Config, rows []settings.WriteBudgetRow) []string {
	ar := AuthResultFromContext(r.Context())
	written, err := strconv.Atoi(raw)
	if key != settings.WriteBudgetKey || ar == nil || err != nil || written == now.Query.RateLimitWrite {
		return nil
	}
	var stricter []string
	for _, row := range rows {
		if row.Limit != written && config.StricterWriteLimit(written, row.Limit) == row.Limit {
			stricter = append(stricter, fmt.Sprintf("%s = %d", row.Scope, row.Limit))
		}
	}
	if len(stricter) == 0 && lv.write == store.GlobalScope {
		return nil
	}
	_, shown := lv.key(ar)
	text := fmt.Sprintf(
		"%s: %d is stored, %d is in effect at %s: the strictest value its tenant sets at one of its scopes holds for every key of the tenant",
		key, written, now.Query.RateLimitWrite, shown)
	if len(stricter) > 0 {
		text += fmt.Sprintf("; stricter: %s (the tenant's owner or a server admin removes such a row with DELETE /api/settings/%s?scope=<its scope>)",
			strings.Join(stricter, ", "), key)
	}
	return []string{text}
}
