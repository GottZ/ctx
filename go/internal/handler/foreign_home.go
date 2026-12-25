package handler

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/store"
)

// A key can be homed in a scope of another tenant than its own; only a
// server-admin mints one. Its scope lists let it read and write blocks there,
// and its requests run on the configuration of that scope. It changes none of
// it: the settings at a scope, its sealed secrets, its backends with their
// disable profiles and model aliases, its block types and category colours are
// those of the tenant that owns the scope, and that tenant's other keys, its
// background runs, its webhooks and its model keys read them too. The key's
// own query settings there are among them (the owner's decision on PR #812).
//
// A home scope no tenant owns is nobody's, and its keys configure it. One in
// the namespace of another tenant (<slug>:<name>, the names scope-create gives)
// is that tenant's already: it owns the scope, and every row in it, the moment
// it creates it, and a backend row planted there would be sent its blocks. A
// server-admin mints such a key by naming a scope that does not exist yet, or
// no longer. Any other unowned scope no request gives to a tenant.
//
// administersHome is the one place that decides this. What writes at the
// caller's home scope asks it before it reads or writes a row:
//
//   - PUT and DELETE /api/settings/{key} in SettingsHandler.level, which also
//     takes ?scope= and with it a scope that is not the home;
//   - the other REST routes through configuresHome, in their mount;
//   - /api/manage in its dispatcher, for every writing action of a tenant admin
//     that is not marked ownTenant (manageAction).
//
// TestForeignHomeCensus (cmd/ctxd) sends a request of such a key to every
// writing route of the router, and TestForeignHomeManageCensus one to every
// action, so a new one that does not ask turns red.

// foreignHomeText is the 403 of a write at a home scope of another tenant. It
// names no scope and no tenant, and the one kind of key that reaches every row
// there: a server-admin's writes go to _global where a request names no scope.
const foreignHomeText = "the home scope of this key belongs to another tenant: the key changes no settings, secrets, backends, aliases, types or other configuration there. An admin key of that tenant with the same home scope does"

// reservedHomeText is the 403 of a write at a home scope no tenant owns yet, in
// the namespace of another tenant than the key's.
const reservedHomeText = "the home scope of this key does not exist yet and is in the namespace of another tenant, which owns it once it creates it: the key changes no settings, secrets, backends, aliases, types or other configuration there"

// administersHome reports whether the caller may write configuration at its
// home scope: a server-admin (it writes at _global, or names a scope), an
// admin of the tenant that owns the scope, and an admin homed in a scope no
// tenant owns outside another tenant's namespace. owner is the owning tenant,
// "" for a server-admin and for a scope without one; a write that has to hold
// the decision until it commits takes it to store.HoldScopeTenant. ok=false
// means the refusal has been written.
func administersHome(w http.ResponseWriter, r *http.Request, pool *pgxpool.Pool) (owner string, ok bool) {
	ar := AuthResultFromContext(r.Context())
	if ar.IsServerAdmin() {
		return "", true
	}
	home := mutationScope(ar)
	owner, _, owned, err := store.TenantOfScope(r.Context(), pool, home)
	refused, text := owned && !ar.IsTenantAdminOf(owner), foreignHomeText
	if err == nil && !owned {
		refused, err = inAnotherNamespace(r.Context(), pool, home, ar.TenantID)
		text = reservedHomeText
	}
	if err != nil {
		internalError(w, r.Context(), "tenant of the home scope failed", err)
		return "", false
	}
	if refused {
		writeJSON(w, http.StatusForbidden, map[string]any{"success": false, "error": text})
		return "", false
	}
	return owner, true
}

// inAnotherNamespace reports whether scope has the form scope-create gives the
// scopes of a tenant other than tenantID, whether that tenant exists or not. A
// slug has no ':' and never changes.
func inAnotherNamespace(ctx context.Context, pool *pgxpool.Pool, scope, tenantID string) (bool, error) {
	slug, _, namespaced := strings.Cut(scope, ":")
	if !namespaced {
		return false, nil
	}
	own, err := store.GetTenant(ctx, pool, tenantID)
	if errors.Is(err, store.ErrTenantNotFound) {
		// Deleted while the request ran, and its keys and scopes with it.
		return false, store.ErrRequestKeyGone
	}
	if err != nil {
		return false, err
	}
	return own.Slug != slug, nil
}

// configuresHome is administersHome in front of a route that writes at the
// caller's home scope and nowhere else.
func configuresHome(pool *pgxpool.Pool) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if _, ok := administersHome(w, r, pool); ok {
				next.ServeHTTP(w, r)
			}
		})
	}
}
