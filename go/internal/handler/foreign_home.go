package handler

import (
	"net/http"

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

// administersHome reports whether the caller may write configuration at its
// home scope: a server-admin (it writes at _global, or names a scope), an
// admin of the tenant that owns the scope, and an admin homed in a scope no
// tenant owns. owner is the owning tenant, "" for a server-admin and for a
// scope without one; a write that has to hold the decision until it commits
// takes it to store.HoldScopeTenant. ok=false means the refusal has been
// written.
func administersHome(w http.ResponseWriter, r *http.Request, pool *pgxpool.Pool) (owner string, ok bool) {
	ar := AuthResultFromContext(r.Context())
	if ar.IsServerAdmin() {
		return "", true
	}
	owner, _, owned, err := store.TenantOfScope(r.Context(), pool, mutationScope(ar))
	if err != nil {
		internalError(w, r.Context(), "tenant of the home scope failed", err)
		return "", false
	}
	if owned && !ar.IsTenantAdminOf(owner) {
		writeJSON(w, http.StatusForbidden, map[string]any{"success": false, "error": foreignHomeText})
		return "", false
	}
	return owner, true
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
