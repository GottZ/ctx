package handler

import (
	"context"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"

	"github.com/GottZ/ctx/internal/auth"
	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/config"
	"github.com/GottZ/ctx/internal/settings"
	"github.com/GottZ/ctx/internal/store"
)

// The tenant's rows in the settings API, on the settings of which the
// strictest row a tenant keeps at one of its scopes holds for the whole tenant
// (settings.TenantWide: the write budget, issue #597, the two sensitivity
// floors, issue #750, and archive.opt_out, issue #677).
//
// A tenant admin writes at its key's home scope, so an admin homed at another
// scope sets what holds for the whole tenant, its owner included, and the
// owner's own row lifts nothing. So GET shows the value in effect and the
// tenant's rows on the key (settingView.TenantRows), a PUT names the stricter
// ones in its warning, and ?scope= addresses the row at another scope of the
// tenant, for the tenant's owner and a server-admin. A key of another tenant
// homed in one of the scopes neither writes nor removes the row there: it
// would set, or lift, what holds for a tenant that is not its own. The same on
// the settings of which a row there reaches that tenant's background runs, its
// projects' webhooks or its model keys (settings.BeyondHome).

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
	// (hold): the named scope's, and on a settings.BeyondHome key the home
	// scope's, whose row counts for more than its keys' requests. "" holds
	// nothing.
	owner string
	// confirmed: a DELETE with ?confirm_sensitivity_downgrade=true
	// (removalGuard).
	confirmed bool
	// guarded: whether the write needs the confirm was decided on seen, the
	// rows at read (downgradeGuard, removalGuard), so they have to be the same
	// still when the row is written (hold).
	guarded bool
	seen    []store.SettingOverride
}

// scopeRefusedText is the 403 of a named scope the caller does not administer
// as an owner: one text whether the scope is another tenant's, no tenant's or
// one of the caller's own tenant (an admin), so it tells nothing about it.
const scopeRefusedText = "scope: only the owner of the tenant the scope belongs to, or a server admin, addresses the row at another scope"

// foreignHomeText is the 403 of a write of a settings.BeyondHome key at a home
// scope another tenant owns, behind the key's name.
const foreignHomeText = ": the key's home scope belongs to another tenant, and the row there counts for more than the requests of keys homed there: an admin of that tenant writes it"

// confirmParam is the query parameter of a DELETE that stands for the
// confirm_sensitivity_downgrade of a PUT's body.
const confirmParam = "confirm_sensitivity_downgrade"

// level resolves what the request addresses. Without ?scope= that is
// mutationScope and readScopes, as for every key; naming the scope the
// request writes at anyway is the same. Any other scope is taken on the
// settings.TenantWide keys alone, and only from a caller that administers the
// tenant that owns it: its owner — not an admin, whose reach stays its home
// scope — or a server-admin. A write of a settings.BeyondHome key at the
// request's own level is refused when another tenant owns the home scope
// (ownTenantRow). A narrowed request is a member and does not get here.
// ok=false means the refusal has been written.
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
	takes := []string{"scope"}
	if r.Method == http.MethodDelete {
		takes = append(takes, confirmParam)
	}
	for _, name := range slices.Sorted(maps.Keys(query)) {
		if !slices.Contains(takes, name) {
			return refuse(http.StatusBadRequest, fmt.Sprintf("unknown query parameter %q: this route takes %s only", name, strings.Join(takes, " and ")))
		}
	}
	if confirm, given := query[confirmParam]; given {
		if len(confirm) != 1 || confirm[0] != "true" && confirm[0] != "false" {
			return refuse(http.StatusBadRequest, confirmParam+" must be true or false")
		}
		lv.confirmed = confirm[0] == "true"
	}
	named, given := query["scope"]
	if !given {
		return h.ownTenantRow(w, r, key, lv)
	}
	if len(named) != 1 || named[0] == "" || !utf8.ValidString(named[0]) {
		return refuse(http.StatusBadRequest, "scope must name one scope")
	}
	scope := named[0]
	switch {
	case scope == lv.write:
		return h.ownTenantRow(w, r, key, lv)
	case !settings.TenantWide(key):
		return refuse(http.StatusUnprocessableEntity, fmt.Sprintf(
			"validation: %s: scope is taken only on the settings of which a row at one scope holds for the whole tenant: %s",
			key, strings.Join(settings.TenantWideKeys(), ", ")))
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
	return settingsLevel{write: scope, read: []string{store.GlobalScope, scope}, tenant: tenant, owner: tenant, confirmed: lv.confirmed}, true
}

// hold is the first step of a write at lv in its transaction: the scope is
// held with the tenant level found it in (store.HoldScopeTenant), so a scope
// that is given to another tenant meanwhile takes no row the caller may not
// write there. A guarded write holds key's rows as well: a level somebody
// raised after the guard read them is not lowered without a confirm.
func (lv settingsLevel) hold(ctx context.Context, tx pgx.Tx, key string) error {
	if lv.owner != "" {
		if err := store.HoldScopeTenant(ctx, tx, lv.owner, lv.write); err != nil {
			return err
		}
	}
	if !lv.guarded {
		return nil
	}
	return store.HoldSettingRows(ctx, tx, key, lv.read, lv.seen)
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

// ownTenantRow is the request's own level lv, unless it may not go on there:
// it may for any read, for a setting that counts for the requests of the keys
// homed there alone, and for a write of a settings.BeyondHome key at _global or
// at a scope that no other tenant owns. A key homed in a scope of another
// tenant (only a server-admin mints one) would set or lift what holds for all
// of that tenant: its write budget, a floor below which its blocks do not
// leave, its opt-out of the call archive; or take its background runs their
// scopes, its projects their webhooks and its model keys their backends.
// ok=false means the refusal has been written.
func (h *SettingsHandler) ownTenantRow(w http.ResponseWriter, r *http.Request, key string, lv settingsLevel) (_ settingsLevel, ok bool) {
	if !settings.BeyondHome(key) || r.Method == http.MethodGet || lv.write == store.GlobalScope {
		return lv, true
	}
	owner, _, owned, err := store.TenantOfScope(r.Context(), h.pool, lv.write)
	if err != nil {
		internalError(w, r.Context(), "settings: tenant of the home scope failed", err)
		return settingsLevel{}, false
	}
	if owned && !AuthResultFromContext(r.Context()).IsTenantAdminOf(owner) {
		writeJSON(w, http.StatusForbidden, map[string]any{"success": false, "error": key + foreignHomeText})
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

// inEffect is c, the generation lv shows, as it answers for key: on a
// settings.TenantWide key with the value in effect in place of the scope's
// own, and the rows of the tenant it was read from; on every other key c
// itself. An error means that the rows could not be read: no value may be
// shown for the key then.
//
// The write budget is that of the tenant the caller's key is bound to
// (settings.ReadWriteBudget). The other three hold for the scopes of a
// tenant, so it is the tenant that owns the scope shown: the named one, or the
// caller's home scope (a server-admin's too). A key homed in a scope of a
// tenant it does not administer sees its own level alone, no row and no value
// of that tenant's other scopes.
func (h *SettingsHandler) inEffect(r *http.Request, c *config.Config, key string, lv settingsLevel) (settings.TenantView, error) {
	ar := AuthResultFromContext(r.Context())
	if !settings.TenantWide(key) || ar == nil {
		return settings.TenantView{Config: c}, nil
	}
	tenant, scope := lv.key(ar)
	if key == settings.WriteBudgetKey {
		b, err := writeBudgetOf(r.Context(), h.pool, h.cfg, tenant, scope)
		if err != nil {
			return settings.TenantView{}, err
		}
		v := settings.TenantView{Config: c.WithValue(key, b.Limit, b.Source)}
		for _, row := range b.Rows {
			v.Rows = append(v.Rows, settings.TenantRow{Scope: row.Scope, Value: row.Limit})
		}
		return v, nil
	}
	if lv.tenant == "" {
		owner, _, _, err := store.TenantOfScope(r.Context(), h.pool, scope)
		if err != nil {
			return settings.TenantView{}, err
		}
		if tenant = owner; !ar.IsTenantAdminOf(owner) {
			tenant = ""
		}
	}
	return settings.ReadTenantView(r.Context(), h.pool, h.cfg, c, key, tenant, scope)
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

// tenantRowView is one row a tenant keeps on a settings.TenantWide key.
type tenantRowView struct {
	Scope string `json:"scope"`
	Value any    `json:"value"`
	// InEffect: Value is the value the answer shows as the one in effect, on
	// the scope floor the level of at least one scope, and one of the rows
	// shown set it.
	InEffect bool `json:"in_effect"`
}

// tenantRows is settingView.TenantRows: the rows of v (inEffect), nil when
// there are none. They are the rows of the tenant the caller administers and
// the one at the shown scope, its home scope or the named one, so no row names
// a scope the caller could not see otherwise. At a home scope of another tenant
// the row's value is without the names the caller does not know, as the value
// is. InEffect compares with value, what the answer shows the caller
// (settingReader.value) and not with v's: a level of the row that is not in
// effect because the operator holds a higher one, at a scope the caller does
// not know, would tell so.
func (s *settingReader) tenantRows(key string, v settings.TenantView, value any) ([]tenantRowView, error) {
	var out []tenantRowView
	for _, row := range v.Rows {
		shown := row.Value
		if floor, ok := shown.(config.ScopeFloor); ok && !s.ar.IsServerAdmin() {
			foreign, err := s.foreign()
			if err != nil {
				return nil, err
			}
			if foreign {
				if shown, err = s.floor(floor, nil); err != nil {
					return nil, err
				}
			}
		}
		out = append(out, tenantRowView{Scope: row.Scope, Value: shown,
			InEffect: v.Config.Source(key) == config.SourceTenant && setsValue(shown, value)})
	}
	return out, nil
}

// setsValue reports whether a row's value is the one in effect, for a floor
// the level of at least one scope.
func setsValue(row, effective any) bool {
	floor, ok := row.(config.ScopeFloor)
	if !ok {
		return row == effective
	}
	for scope, level := range floor {
		if effective.(config.ScopeFloor)[scope] == level {
			return true
		}
	}
	return false
}

// heldByTenantRows names what is in effect when the written value of a
// settings.TenantWide key is not it, because the tenant holds a stricter one
// at another of its scopes. In effect is v, read after the write, at the scope
// the answer shows, which the text names. The stricter rows are named with
// their value, and how to remove one. A write at _global is a default, or a
// lower bound, the tenants' rows go before: it is warned about only with a
// stricter row to name. On every key but the write budget the _global value
// bounds the tenant's, so a row is named only where it is above that:
// removing another one changes nothing, and heldByGlobalFloor names the bound.
func (h *SettingsHandler) heldByTenantRows(r *http.Request, key, raw string, lv settingsLevel, v settings.TenantView) []string {
	ar := AuthResultFromContext(r.Context())
	if !settings.TenantWide(key) || ar == nil {
		return nil
	}
	parsed, err := config.ParseValue(key, raw)
	if err != nil {
		return nil // the candidate build accepted it, so this does not happen
	}
	lift := fmt.Sprintf("(the tenant's owner or a server admin removes such a row with DELETE /api/settings/%s?scope=<its scope>)", key)
	effective, _ := config.RenderValue(v.Config, key)
	global, _ := config.RenderValue(h.cfg.Snapshot(), key) //nolint:forbidigo // MT 06 OWNER: the settings API reads the _global value, the bound of every tenant's, never in place of the caller's.
	if floor, ok := parsed.(config.ScopeFloor); ok {
		held := heldScopes(floor, global.(config.ScopeFloor), effective.(config.ScopeFloor), v.Rows)
		if len(held) == 0 {
			return nil
		}
		return []string{fmt.Sprintf("%s: the strictest level the tenant sets for a scope at one of its scopes holds: %s %s",
			key, strings.Join(held, ", "), lift)}
	}
	written := parsed
	if level, ok := parsed.(backends.Sensitivity); ok {
		written = string(level)
	}
	if written == effective {
		return nil
	}
	var stricter []string
	for _, row := range v.Rows {
		if stricterValue(row.Value, written) && (key == settings.WriteBudgetKey || stricterValue(row.Value, global)) {
			stricter = append(stricter, fmt.Sprintf("%s = %v", row.Scope, row.Value))
		}
	}
	if len(stricter) == 0 && (lv.write == store.GlobalScope || key != settings.WriteBudgetKey) {
		return nil
	}
	_, shown := lv.key(ar)
	what := "scope"
	if key == settings.WriteBudgetKey {
		what = "key"
	}
	text := fmt.Sprintf(
		"%s: %v is stored, %v is in effect at %s: the strictest value its tenant sets at one of its scopes holds for every %s of the tenant",
		key, written, effective, shown, what)
	if len(stricter) > 0 {
		text += "; stricter: " + strings.Join(stricter, ", ") + " " + lift
	}
	return []string{text}
}

// stricterValue reports whether a, a row's value of a settings.TenantWide key
// that is no map, is stricter than b.
func stricterValue(a, b any) bool {
	switch a := a.(type) {
	case int:
		return a != b.(int) && config.StricterWriteLimit(a, b.(int)) == a
	case string:
		return backends.Sensitivity(a).Rank() > backends.Sensitivity(b.(string)).Rank()
	case bool:
		return a && a != b.(bool)
	}
	return false
}

// heldScopes lists the scopes whose level in effect is above the one written
// and above the _global one, and is the one a row of the tenant sets, with the
// scopes of these rows: not the written row, which holds the lower level. A
// scope the written floor leaves out is written as no floor.
func heldScopes(written, global, effective config.ScopeFloor, rows []settings.TenantRow) []string {
	var held []string
	for _, scope := range slices.Sorted(maps.Keys(effective)) {
		level := effective[scope]
		if level.Rank() <= global.Apply(written.Apply(backends.SensPublic, scope), scope).Rank() {
			continue
		}
		var by []string
		for _, row := range rows {
			if row.Value.(config.ScopeFloor)[scope] == level {
				by = append(by, row.Scope)
			}
		}
		if len(by) > 0 {
			held = append(held, fmt.Sprintf("%s stays %s (the row at %s)", scope, level, strings.Join(by, " and at ")))
		}
	}
	return held
}
