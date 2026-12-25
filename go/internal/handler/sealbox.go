// /api/secrets — the F2-W6 write-only secrets API (design 02-§3.4).
//
// GET    /api/secrets         metadata only — names, key_version, timestamps,
//                             referenced_by. NEVER values, NEVER fingerprints
//                             (§7.5: a hash prefix is an offline oracle).
// PUT    /api/secrets/{name}  create or rotate; the value travels in the body
//                             and NEVER appears in any response or log
// DELETE /api/secrets/{name}  409 while a secret_ref setting OR — for a
//                             _global (server-admin) delete — a backend pool
//                             row (api_key_ref, 04-W5) references it;
//                             otherwise delete + reload (revocation must
//                             empty the snapshot immediately)
//
// PUT and DELETE refuse a server-managed name (store.ServerManagedSecretName:
// a project's forge token and webhook key, an OAuth client secret) with 422:
// each has its own path that pins name and scope. A key whose home scope is a
// project's scope reached those names here before. One write stays: the
// server-admin's PUT that replaces the client secret of a registered OAuth
// provider (oauthClientSecretRotation). GET lists them like every other
// secret of the scope — metadata only, the name says what it is.
//
// All routes are admin-gated (MountSecrets, same negative-probe pattern as
// the settings routes). Rotation propagation: PUT/DELETE call settings.Reload
// after commit — a rotated provider key must reach the live snapshot WITHOUT
// a settings write (rotation IS the incident-response path; the W6 gate pins
// this red/green). The 051 secrets triggers additionally NOTIFY, covering
// psql edits through the same listener as settings rows.

package handler

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	"github.com/GottZ/ctx/internal/config"
	"github.com/GottZ/ctx/internal/sealbox"
	"github.com/GottZ/ctx/internal/settings"
	"github.com/GottZ/ctx/internal/store"
	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// SecretsHandler implements the /api/secrets routes.
type SecretsHandler struct {
	pool *pgxpool.Pool
	cfg  *config.Store
	// reload is settings.Reload bound to (pool, cfg); a function field so the
	// rotation-propagation negative probe can sever exactly this link.
	reload func(r *http.Request) error
	// openBox builds the sealbox from env; a field so tests can inject keys
	// without mutating process env.
	openBox func() (*sealbox.Box, error)
}

// NewSecretsHandler creates a new SecretsHandler.
func NewSecretsHandler(pool *pgxpool.Pool, cfg *config.Store) *SecretsHandler {
	h := &SecretsHandler{pool: pool, cfg: cfg, openBox: sealbox.FromEnv}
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

// MountSecrets mounts the /api/secrets routes behind RequireAdminOrTenantAdmin
// (03-W5): a tenant-admin manages its OWN tenant secrets, an operator manages
// _global. The handler scopes every read/write to mutationScope (never enumerating
// foreign scopes, S5) — the looser gate only ADMITS. One function for server.go
// and the gate tests (same rationale as MountSettings: the 403 probe must
// exercise the production chain).
func MountSecrets(r chi.Router, h *SecretsHandler) {
	r.Group(func(r chi.Router) {
		r.Use(RequireAdminOrTenantAdmin)
		r.With(EndsWithAnswer).Get("/api/secrets", h.HandleList)
		r.With(configuresHome(h.pool)).Put("/api/secrets/{name}", h.HandlePut)
		r.With(configuresHome(h.pool)).Delete("/api/secrets/{name}", h.HandleDelete)
	})
}

// secretView is one row of GET /api/secrets: SecretMeta plus the settings
// keys whose secret_ref currently points at it.
type secretView struct {
	store.SecretMeta
	ReferencedBy []string `json:"referenced_by"`
}

// HandleList implements GET /api/secrets — metadata only. Scoped to mutationScope
// (S5): a tenant-admin lists ONLY its own secrets, an operator _global — never
// enumerating a foreign tenant's provider topology.
func (h *SecretsHandler) HandleList(w http.ResponseWriter, r *http.Request) {
	metas, err := store.ListSecretMeta(r.Context(), h.pool, mutationScope(AuthResultFromContext(r.Context())))
	if err != nil {
		h.fail(w, r, "secrets: list failed", err)
		return
	}
	refs, err := h.referencedBy(r)
	if err != nil {
		h.fail(w, r, "secrets: reference scan failed", err)
		return
	}
	views := make([]secretView, 0, len(metas))
	for _, m := range metas {
		views = append(views, secretView{SecretMeta: m, ReferencedBy: refs[m.Name].list()})
	}
	writeJSON(w, http.StatusOK, map[string]any{"success": true, "secrets": views})
}

// HandlePut implements PUT /api/secrets/{name} — create or rotate. The
// response carries action and name, NEVER the value (response-scan-pinned).
func (h *SecretsHandler) HandlePut(w http.ResponseWriter, r *http.Request) {
	name := chi.URLParam(r, "name")
	if !store.ValidSecretName(name) {
		writeJSON(w, http.StatusUnprocessableEntity, map[string]any{
			"success": false, "error": "invalid secret name (lowercase [a-z0-9._-], max 128 chars)"})
		return
	}
	if store.ServerManagedSecretName(name) {
		ok, err := h.oauthClientSecretRotation(r, name)
		if err != nil {
			h.fail(w, r, "secrets: oauth provider lookup failed", err)
			return
		}
		if !ok {
			writeServerManagedSecret(w, name)
			return
		}
	}
	var body struct {
		Value string `json:"value"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"success": false, "error": "invalid JSON body"})
		return
	}
	if body.Value == "" {
		writeJSON(w, http.StatusUnprocessableEntity, map[string]any{
			"success": false, "error": "value is required (write-only: set it here, read it never)"})
		return
	}

	box, err := h.openBox()
	if err != nil {
		// Configuration, not a caller mistake: secrets are optional until
		// CTX_SECRETS_KEY exists (§3.6). The error names the env var only.
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{
			"success": false, "error": fmt.Sprintf("secrets unavailable: %v", err)})
		return
	}
	// Seal under mutationScope: the AAD binds name+scope, so the ciphertext is
	// cryptographically valid ONLY on the tenant's own row (§5.3). NEVER _global
	// for a tenant — that would cement the secret in the operator namespace.
	scope := mutationScope(AuthResultFromContext(r.Context()))
	nonce, ct, err := box.Seal(name, scope, []byte(body.Value))
	if err != nil {
		h.fail(w, r, "secrets: seal failed", err)
		return
	}

	created, err := h.putSealed(r, name, nonce, ct, scope)
	if rej := requestKeyGoneReject(err); rej != nil {
		writeJSONReject(w, rej) // the key was deleted while the request ran (issue #555)
		return
	}
	if err != nil {
		h.fail(w, r, "secrets: persist failed", err)
		return
	}
	// Rotation propagation (§3.4): without this reload, the OLD plaintext of
	// a just-rotated provider key lives on in the snapshot until some
	// unrelated settings write — the incident-response path would be silently
	// inert. Negatively probed in the integration test.
	if err := h.reload(r); err != nil {
		h.fail(w, r, "secrets: persisted but reload failed", err)
		return
	}

	action := "rotate"
	if created {
		action = "create"
	}
	writeJSON(w, http.StatusOK, map[string]any{"success": true, "name": name, "action": action})
}

// HandleDelete implements DELETE /api/secrets/{name}. A referenced secret is
// a 409 listing its references — deleting it would silently flip those
// settings to fail-open, or strip a live backend of its provider key at the
// next resolver pass (04-W5 §5.7). The remediation text follows the reference
// TYPE. An unreferenced delete reloads: revocation must remove the plaintext
// from the snapshot immediately.
func (h *SecretsHandler) HandleDelete(w http.ResponseWriter, r *http.Request) {
	name := chi.URLParam(r, "name")
	if store.ServerManagedSecretName(name) {
		writeServerManagedSecret(w, name)
		return
	}
	refs, err := h.referencedBy(r)
	if err != nil {
		h.fail(w, r, "secrets: reference scan failed", err)
		return
	}
	if rs := refs[name]; !rs.empty() {
		writeJSON(w, http.StatusConflict, map[string]any{
			"success":       false,
			"error":         rs.remediation(name),
			"referenced_by": rs.list(),
		})
		return
	}

	found, err := h.deleteSealed(r, name, mutationScope(AuthResultFromContext(r.Context())))
	if err != nil {
		h.fail(w, r, "secrets: delete failed", err)
		return
	}
	if !found {
		writeJSON(w, http.StatusNotFound, map[string]any{
			"success": false, "error": fmt.Sprintf("no secret named %q", name)})
		return
	}
	if err := h.reload(r); err != nil {
		h.fail(w, r, "secrets: deleted but reload failed", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"success": true, "name": name, "deleted": true})
}

// writeServerManagedSecret answers PUT|DELETE /api/secrets/{name} on a
// server-managed name with 422 and the path that name has.
func writeServerManagedSecret(w http.ResponseWriter, name string) {
	writeJSON(w, http.StatusUnprocessableEntity, map[string]any{"success": false, "error": fmt.Sprintf(
		"secret %q is server-managed (%s) and is set through its own path: a forge token with forge-token-set "+
			"(it goes with its project, or with a change of the project's forge target), a webhook key with "+
			"POST|DELETE /api/project/{id}/webhook-secret, an OAuth client secret with oauth-provider-create|delete "+
			"(the server-admin rotates a registered provider's existing client secret with PUT here)",
		name, serverManagedSpaces)})
}

// oauthClientSecretSuffix ends the name of an OAuth provider's client secret
// (store.OAuthProviderSecretName).
const oauthClientSecretSuffix = ".client_secret"

// oauthClientSecretRotation reports whether a PUT on a server-managed name is
// the one write /api/secrets keeps in those name spaces: the server-admin
// replacing the client secret of a registered OAuth provider. There is no
// other way to rotate it — oauth-provider-create seals it once, and there is
// no update action. The provider must be a confidential client (a public one,
// token_auth none, has no secret the login reads) and its sealed secret must
// exist in _global: a new name, any other name, DELETE and every reference
// stay refused. Only the server-admin writes _global (mutationScope), and it
// registers the providers itself. The SSO callback opens the secret per
// login, so the next login sends the new value.
func (h *SecretsHandler) oauthClientSecretRotation(r *http.Request, name string) (bool, error) {
	ar := AuthResultFromContext(r.Context())
	if !ar.IsServerAdmin() || !strings.HasPrefix(name, store.OAuthProviderSecretPrefix) {
		return false, nil
	}
	slug, ok := strings.CutSuffix(strings.TrimPrefix(name, store.OAuthProviderSecretPrefix), oauthClientSecretSuffix)
	if !ok {
		return false, nil
	}
	p, found, err := store.GetOAuthProviderBySlug(r.Context(), h.pool, slug)
	if err != nil || !found || p.TokenAuth == "none" {
		return false, err
	}
	return store.SecretExists(r.Context(), h.pool, name, store.GlobalScope)
}

// backendRefPrefix marks a referenced_by entry as a backend pool row rather
// than a settings key. One flat list keeps the wire shape of referenced_by
// unchanged (a string array); the prefix is what tells a consumer — FE, CLI,
// operator — which remediation applies.
const backendRefPrefix = "backend:"

// secretRefs is one secret's reference set, split by reference TYPE. The type
// decides the 409 remediation (04-W5 §3.3): a settings reference is unset with
// DELETE /api/settings/{key}, a pool reference by clearing the row's
// api_key_ref — the settings hint is simply wrong for a pool row, and it names
// an endpoint that retires with the registry cut.
type secretRefs struct {
	settings []string // config keys whose secret_ref override row names the secret
	backends []string // context_backends row names whose api_key_ref names it
}

// list renders the wire shape of referenced_by: settings keys verbatim,
// backend rows under backendRefPrefix. Never nil — an unreferenced secret
// serializes as an empty array, as it always did.
func (s secretRefs) list() []string {
	out := make([]string, 0, len(s.settings)+len(s.backends))
	out = append(out, s.settings...)
	for _, name := range s.backends {
		out = append(out, backendRefPrefix+name)
	}
	return out
}

// empty reports that nothing references the secret — the only state in which
// HandleDelete may proceed.
func (s secretRefs) empty() bool { return len(s.settings)+len(s.backends) == 0 }

// remediation is the 409 body text: it names the way OUT per reference type.
// Scope-safe by construction — it echoes only names the caller's own scan
// produced, so it can never disclose a foreign tenant's pool topology (§5.5).
func (s secretRefs) remediation(name string) string {
	switch {
	case len(s.settings) > 0 && len(s.backends) > 0:
		return fmt.Sprintf("secret %q is referenced by settings and by backend pool rows — "+
			"unset the settings (DELETE /api/settings/{key}) and clear the rows' api_key_ref first", name)
	case len(s.backends) > 0:
		return fmt.Sprintf("secret %q is referenced by backend pool rows — clear their api_key_ref first "+
			`(ctx backends update <id> '{"api_key_ref":""}')`, name)
	default:
		return fmt.Sprintf("secret %q is referenced by settings — unset them first (DELETE /api/settings/{key})", name)
	}
}

// referencedBy maps secret name → its reference set: settings keys whose
// override row is a secret_ref to it, UNION the backend pool rows whose
// api_key_ref names it (04-W5 §3.3). Source of truth are the ROWS on both
// sides (the snapshots carry resolved plaintext, useless for reference
// counting). Without the pool half the guard is fail-open on every
// installation whose provider keys live in the pool — which is where F3 put
// them (§5.7).
//
// SETTINGS scope (§5.7, the reference-integrity barrier — NOT a crypto check,
// so the AAD is irrelevant here): a tenant-admin's DELETE scans its OWN scope.
// An operator's _global DELETE scans _global AND every opt-in tenant scope — a
// _global secret can be referenced VIA the gated fallback by an opted-in
// tenant's setting, and missing that reference would let the tenant setting
// silently fail-open to env/default. Without any opt-in tenant the set
// degenerates to the _global-only scan.
//
// POOL scope follows the pool resolver (store.BackendSecretScopes, inverted):
// since 2026-10-31 a row resolves its api_key_ref in its OWN scope, with the
// _global fallback only behind the tenant's opt-in (GHSA §1 — before, every
// row read _global, so a tenant row could bind an operator secret by name).
// Hence the SAME scope set as the settings half:
//
//   - server-admin (mutationScope == _global): _global rows plus the rows of
//     opt-in tenants bind a _global secret. A non-opt-in tenant row naming a
//     _global secret resolves nothing (keyless) and is not counted — a 409 on
//     it would block the operator over a dead reference.
//   - tenant-admin: its OWN scope's rows. A tenant row binds the tenant's own
//     secret of that name now, so deleting it would leave that backend keyless
//     at the next resolver pass — the fail-open class the guard exists for
//     (§5.7). Foreign rows never enter the scan, so referenced_by stays free
//     of other tenants' topology (§5.5).
func (h *SecretsHandler) referencedBy(r *http.Request) (map[string]secretRefs, error) {
	ws := mutationScope(AuthResultFromContext(r.Context()))
	scopes := []string{ws}
	isGlobal := ws == store.GlobalScope
	if isGlobal {
		optIn, err := store.OptInTenantScopes(r.Context(), h.pool)
		if err != nil {
			return nil, err
		}
		scopes = append(scopes, optIn...)
	}

	rows, err := store.LoadSettingOverridesMulti(r.Context(), h.pool, scopes)
	if err != nil {
		return nil, err
	}
	sensitive := map[string]bool{}
	for _, info := range config.Keys() {
		if info.Sensitive {
			sensitive[info.Key] = true
		}
	}
	refs := map[string]secretRefs{}
	seen := map[string]map[string]bool{} // name → set of keys (dedup across scopes)
	for _, row := range rows {
		if !sensitive[row.Key] {
			continue
		}
		name, err := settings.ScalarValue(row.Value)
		if err != nil {
			continue
		}
		if seen[name] == nil {
			seen[name] = map[string]bool{}
		}
		if seen[name][row.Key] {
			continue
		}
		seen[name][row.Key] = true
		rs := refs[name]
		rs.settings = append(rs.settings, row.Key)
		refs[name] = rs
	}

	// Pool half of the union (§3.3), over the SAME scope set — see the scope
	// note above. Row names are unique only PER SCOPE since migration 062
	// (uq_backends_scope_name), so the operator's multi-scope scan can see the
	// same name twice; dedup by name keeps referenced_by a set. Two same-named
	// rows collapse into one entry — a remediation hint, not an identifier:
	// clearing api_key_ref on both rows of that name is exactly what the 409
	// asks for. The query orders by name, keeping referenced_by stable.
	poolRefs, err := store.BackendSecretRefsInScopes(r.Context(), h.pool, scopes)
	if err != nil {
		return nil, err
	}
	seenRow := map[string]map[string]bool{} // secret name → set of row names
	for _, ref := range poolRefs {
		if seenRow[ref.APIKeyRef] == nil {
			seenRow[ref.APIKeyRef] = map[string]bool{}
		}
		if seenRow[ref.APIKeyRef][ref.Name] {
			continue
		}
		seenRow[ref.APIKeyRef][ref.Name] = true
		rs := refs[ref.APIKeyRef]
		rs.backends = append(rs.backends, ref.Name)
		refs[ref.APIKeyRef] = rs
	}
	return refs, nil
}

// putSealed persists one sealed secret in an attributed transaction. scope is
// mutationScope(ar) — the tenant's own scope or operator _global.
func (h *SecretsHandler) putSealed(r *http.Request, name string, nonce, ct []byte, scope string) (bool, error) {
	return attributedTx(r.Context(), h.pool, func(tx pgx.Tx) (bool, error) {
		return store.PutSecret(r.Context(), tx, name, scope, nonce, ct, 1, actorID(r))
	})
}

// deleteSealed removes one sealed secret in an attributed transaction. scope is
// mutationScope(ar) — a tenant-admin deletes only its own row.
func (h *SecretsHandler) deleteSealed(r *http.Request, name, scope string) (bool, error) {
	return attributedTx(r.Context(), h.pool, func(tx pgx.Tx) (bool, error) {
		return store.DeleteSecret(r.Context(), tx, name, scope, actorID(r))
	})
}

// fail logs the cause and answers a value-free 500 — secrets error paths
// never echo request material.
func (h *SecretsHandler) fail(w http.ResponseWriter, r *http.Request, msg string, err error) {
	logRequestError(r.Context(), msg, "error", err, "request_id", RequestIDFromContext(r.Context()))
	writeJSON(w, http.StatusInternalServerError, map[string]any{"success": false, "error": "internal error"})
}
