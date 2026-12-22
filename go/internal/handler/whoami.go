// GET /api/whoami — key identity for the SPA UI gate (F4-W3).
//
// Reads the AuthResult the Auth middleware put into the request context and
// resolves the key's label plus its owning tenant's slug + display name with a
// single context_api_keys ⋈ context_tenants lookup. The wire shape is pinned by
// TestWhoamiGoldenShape and mirrored by the hand-maintained TS type
// WhoamiResponse (go/web/src/lib/api/types.ts) per design 04-§2.5.

package handler

import (
	"context"
	"net/http"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/auth"
)

// whoamiResponse is the GET /api/whoami wire envelope (design 04-§3.2).
type whoamiResponse struct {
	Success    bool     `json:"success"`
	Label      string   `json:"label"`
	HomeScope  string   `json:"home_scope"`
	ReadScopes []string `json:"read_scopes"`
	Admin      bool     `json:"admin"`
	// TenantID and Role carry the Modell-C tenant identity (060): the owning
	// tenant UUID and the key's per-tenant role (owner|admin|member, 059). They
	// are ORTHOGONAL to the server-global Admin flag (052) — the SPA gate needs
	// both to stop conflating "server admin" with "tenant admin". Appended after
	// the original five fields so existing consumers stay byte-compatible. Both
	// are populated for every request that reaches here; the sentinel paths that
	// leave them empty are stopped by the IsValid check below.
	TenantID string `json:"tenant_id"`
	Role     string `json:"role"`
	// ApiKeyID is the UUID of the calling key itself (the already-authenticated
	// identity from ar.ApiKeyID — NOT a secret, neither the hash nor the
	// plaintext). The SPA uses it for the Self-Revoke-Schutz (design/05 §7.5 /
	// TK5): the row of the current key is marked so its revoke control can be
	// disabled, preventing a self-lockout. Additive read, no migration.
	ApiKeyID string `json:"api_key_id"`
	// PrincipalID is the UUID of the person the calling key belongs to (OAuth
	// F2, ar.PrincipalID / migration 095). Additive read, no migration of its
	// own. NOT a secret and NOT an authorisation input (INV-B) — the SPA uses
	// it only to group a person's keys in the identity UI. Empty until F2 is
	// deployed (an old ctx_auth without the column leaves ar.PrincipalID "").
	PrincipalID string `json:"principal_id"`
	// TenantSlug and TenantDisplayName carry the owning tenant's human-readable
	// identity (059 context_tenants), resolved by a single LEFT JOIN on the
	// key's tenant_id (design/06 N9 / D1). They let the SPA header show a name
	// instead of the bare UUID. Additive read, no migration. They degrade to ""
	// when the key has no tenant row (NULL tenant_id or an unmapped tenant — the
	// LEFT JOIN yields NULL, scanned through nullable pointers); the default
	// tenant (059 backfill) always resolves, so this is only a defensive seam.
	TenantSlug        string `json:"tenant_slug"`
	TenantDisplayName string `json:"tenant_display_name"`
	// CSRFToken is the per-session synchronizer token (OAuth R3, design 05
	// §4.4) — delivered ONLY on cookie-session requests (omitempty keeps
	// every header-credential response byte-compatible, pinned by the golden
	// shape test). The SPA holds it in memory (never a JS-readable cookie —
	// that would undo the httpOnly hardening) and echoes it as X-CSRF-Token
	// on every mutation; the Auth middleware enforces the match.
	CSRFToken string `json:"csrf_token,omitempty"`
	// Capabilities carries feature flags that are DATA, not tier-derived (the
	// SPA derives tier caps itself from Admin/Role). workflow=true switches the
	// workflow UI (issues/board, U04 dark-launch cap viewWorkflow) visible; it
	// went GA with v4.3.0 (RC-2, user decision 2026-07-04) and is emitted
	// statically here — the field stays in the wire so a later per-tenant gate
	// (B9, tenant_limits-style) only changes THIS value, not the SPA. Additive.
	// model_api (W05-01) carries the gateway policy the same way: data the
	// SPA derives its model-API caps from, never an authorisation input.
	Capabilities whoamiCapabilities `json:"capabilities"`
	// WriteScopes is the request's effective write set (writableBlockScopes):
	// home scope first, then shared and the write_scopes the key may also
	// read; under a narrowing (Achse 02 C-1) its write scope alone, or none.
	// Additive read, appended after capabilities like the fields below.
	WriteScopes []string `json:"write_scopes"`
	// ConfirmWrites is the key's stage-then-confirm opt-in (090).
	ConfirmWrites bool `json:"confirm_writes"`
	// Narrowed is the request's narrowing (X-Context-Read-Scopes /
	// X-Context-Write-Scope): the read set in header order and the write
	// scope ("" when none), or null for an unnarrowed request. Under a
	// narrowing read_scopes is that read set too, admin is false and role is
	// member — a client binding a group reads both answers, narrowed and not.
	Narrowed *whoamiNarrowed `json:"narrowed"`
	// RateLimitWrite is the write budget per key and 60 s that applies to
	// this key: the strictest query.rate_limit_write of the key's own
	// configuration and of the key's tenant at its scopes (requestWriteLimit,
	// issue #597); 0 = unlimited. A client that paces its writes reads it here
	// instead of planning with the default, so a value that could not be read
	// is no answer: the route fails, as on a failed identity lookup.
	RateLimitWrite int `json:"rate_limit_write"`
	// ScopeNarrowing is the key's scope_narrowing (Achse 02 C-2, migration
	// 198): "optional" or "required". A required key answers nothing
	// unnarrowed but this route, so a client learns the requirement here.
	ScopeNarrowing string `json:"scope_narrowing"`
}

// whoamiNarrowed is the narrowed field of whoami (Achse 02 C-1).
type whoamiNarrowed struct {
	Read  []string `json:"read"`
	Write string   `json:"write"`
}

// whoamiCapabilities is the whoami feature-flag bag (design 04-§3.2 B9).
type whoamiCapabilities struct {
	Workflow bool           `json:"workflow"`
	ModelAPI WhoamiModelAPI `json:"model_api"`
}

// WhoamiModelAPI is the model_api capability (design/05 §4.6, wave W05-01):
// the _global gateway policy as data, durations in whole seconds. The SPA
// derives viewModelApi (server-admin, or tenant-admin with Enabled) and
// mintModelKeys (server-admin, or tenant-admin with Enabled AND SelfService)
// from it. The bag is UX, not a gate: the server enforces minting on its own
// (tierSelfService, V-01-c, plus the kind and field tiers of the consumer
// handlers); the read actions carry no gateway switch, so hiding the area
// below server-admin while the gateway is off is the SPA's dark launch.
// Every authenticated caller receives it — server policy, no secret. The zero
// value is the fail-closed answer (gateway off, self-service off) for a
// handler without a getter.
type WhoamiModelAPI struct {
	// Enabled is gateway.enabled.
	Enabled bool `json:"enabled"`
	// SelfService is gateway.tenant_self_service — it opens minting to
	// tenant-admins only together with Enabled.
	SelfService bool `json:"self_service"`
	// KeyMaxLifetimeSeconds is gateway.key_max_lifetime_app: default and
	// ceiling of a new app key's expiry, 0 = no ceiling. The peer lifetime
	// (gateway.key_max_lifetime_peer) is not part of the bag (W05-14).
	KeyMaxLifetimeSeconds int64 `json:"key_max_lifetime_s"`
	// RotationGraceSeconds is gateway.key_rotation_grace.
	RotationGraceSeconds int64 `json:"rotation_grace_s"`
	// ExpiryWarnSeconds is gateway.key_expiry_warn — display only, the key
	// status itself is computed by the server.
	ExpiryWarnSeconds int64 `json:"expiry_warn_s"`
}

// whoamiIdentity is the per-key identity resolved from the DB in one round-trip:
// the key's label plus the owning tenant's human-readable slug + display name.
// The tenant fields are the additive N9/D1 read-enrichment (a single LEFT JOIN
// on context_tenants, no migration); they are empty when the key resolves to no
// tenant row.
type whoamiIdentity struct {
	label             string
	tenantSlug        string
	tenantDisplayName string
}

// WhoamiHandler handles GET /api/whoami.
type WhoamiHandler struct {
	pool *pgxpool.Pool
	// identityByKeyID resolves the key's label and its tenant's slug/display
	// name; a function field so unit tests can run the handler without a
	// database (-short).
	identityByKeyID func(ctx context.Context, apiKeyID string) (whoamiIdentity, error)
	// modelAPI reads the gateway policy for capabilities.model_api, once per
	// request (the gateway.* keys are hot). cmd/ctxd builds it from the
	// _global snapshot; nil leaves the bag at its zero value.
	modelAPI func() WhoamiModelAPI
	// cfg is the configuration rate_limit_write is read over
	// (requestWriteLimit). cmd/ctxd wires it (WithConfig); nil answers 0 — test
	// wiring only.
	cfg ConfigStore
}

// NewWhoamiHandler creates a new WhoamiHandler. modelAPI is the source of
// capabilities.model_api; nil answers the zero value (enabled:false).
func NewWhoamiHandler(pool *pgxpool.Pool, modelAPI func() WhoamiModelAPI) *WhoamiHandler {
	h := &WhoamiHandler{pool: pool, modelAPI: modelAPI}
	h.identityByKeyID = h.identityFromDB
	return h
}

// WithConfig attaches the runtime config store rate_limit_write is read
// over and returns the handler for chaining.
func (h *WhoamiHandler) WithConfig(cfg ConfigStore) *WhoamiHandler {
	h.cfg = cfg
	return h
}

// whoamiNarrowing is the narrowed field for ar: nil when the request is not
// narrowed.
func whoamiNarrowing(ar *auth.AuthResult) *whoamiNarrowed {
	if ar.Narrowed == nil {
		return nil
	}
	return &whoamiNarrowed{Read: ar.Narrowed.Read, Write: ar.Narrowed.Write}
}

// whoamiScopeNarrowing is the key's scope_narrowing as whoami reports it:
// "" (an AuthResult that did not read the column) reads as optional.
func whoamiScopeNarrowing(ar *auth.AuthResult) string {
	if ar.ScopeNarrowing == "" {
		return auth.ScopeNarrowingOptional
	}
	return ar.ScopeNarrowing
}

// modelAPIPolicy is the model_api bag of this request: the getter's answer,
// or the fail-closed zero value when none is wired.
func (h *WhoamiHandler) modelAPIPolicy() WhoamiModelAPI {
	if h.modelAPI == nil {
		return WhoamiModelAPI{}
	}
	return h.modelAPI()
}

// identityFromDB resolves the calling key's label and the owning tenant's
// human-readable slug + display name in a single LEFT JOIN keyed on the key's
// own tenant_id (equal to ar.TenantID). The join is LEFT so a key with a NULL
// tenant_id or a missing tenant row still returns its label; the tenant columns
// then scan as NULL through the nullable pointers and degrade to "".
func (h *WhoamiHandler) identityFromDB(ctx context.Context, apiKeyID string) (whoamiIdentity, error) {
	var id whoamiIdentity
	var slug, displayName *string
	err := h.pool.QueryRow(ctx,
		`SELECT k.label, t.slug, t.display_name
		   FROM context_api_keys k
		   LEFT JOIN context_tenants t ON t.id = k.tenant_id
		  WHERE k.id = $1`, apiKeyID,
	).Scan(&id.label, &slug, &displayName)
	if err != nil {
		return whoamiIdentity{}, err
	}
	if slug != nil {
		id.tenantSlug = *slug
	}
	if displayName != nil {
		id.tenantDisplayName = *displayName
	}
	return id, nil
}

// HandleWhoami returns the calling key's identity: label, home scope, read
// scopes, the server-global admin flag, the Modell-C tenant identity (tenant_id
// + per-tenant role), the key's own id (Self-Revoke-Schutz) and the owning
// tenant's slug + display name — everything the SPA needs for its UI gate.
//
// The identity lookup reads the caller's own key and nothing else: its only
// predicate is k.id = ar.ApiKeyID, the id the auth layer resolved for this
// request, never request input. There is no listing and no field through which
// a foreign key id could arrive, so the response carries only what the caller
// already holds through that key.
func (h *WhoamiHandler) HandleWhoami(w http.ResponseWriter, r *http.Request) {
	ar := AuthResultFromContext(r.Context())
	if ar == nil || !ar.IsValid {
		// Defense in depth — the Auth group middleware already rejects these.
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
		return
	}

	id, err := h.identityByKeyID(r.Context(), ar.ApiKeyID)
	if err != nil {
		logRequestError(r.Context(), "whoami: identity lookup failed",
			"error", err,
			"request_id", RequestIDFromContext(r.Context()),
		)
		writeJSON(w, http.StatusInternalServerError, map[string]any{
			"success": false, "error": "internal error",
		})
		return
	}

	limit, err := requestWriteLimit(r.Context(), h.pool, h.cfg, ar)
	if err != nil {
		logRequestError(r.Context(), "whoami: write budget read failed",
			"error", err,
			"request_id", RequestIDFromContext(r.Context()),
		)
		writeJSON(w, http.StatusInternalServerError, map[string]any{
			"success": false, "error": "internal error",
		})
		return
	}

	writeJSON(w, http.StatusOK, whoamiResponse{
		Success:           true,
		Label:             id.label,
		HomeScope:         ar.HomeScope,
		ReadScopes:        ar.ReadScopes,
		Admin:             ar.IsAdmin,
		TenantID:          ar.TenantID,
		Role:              string(ar.TenantRole),
		ApiKeyID:          ar.ApiKeyID,
		PrincipalID:       ar.PrincipalID,
		TenantSlug:        id.tenantSlug,
		TenantDisplayName: id.tenantDisplayName,
		CSRFToken:         CSRFTokenFromContext(r.Context()),
		Capabilities:      whoamiCapabilities{Workflow: true, ModelAPI: h.modelAPIPolicy()},
		WriteScopes:       writableBlockScopes(ar),
		ConfirmWrites:     ar.ConfirmWrites,
		Narrowed:          whoamiNarrowing(ar),
		RateLimitWrite:    limit,
		ScopeNarrowing:    whoamiScopeNarrowing(ar),
	})
}
