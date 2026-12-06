// Package auth handles API key authentication against the context_api_keys table.
// Keys are verified via SHA-256 hash comparison using pgcrypto.
package auth

import (
	"context"
	"fmt"
	"regexp"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/modelkey"
)

// hexOnly strips everything except hex characters [a-fA-F0-9].
var hexOnly = regexp.MustCompile(`[^a-fA-F0-9]`)

// AuthResult holds the outcome of an API key authentication check.
type AuthResult struct {
	ApiKeyID      string   // UUID of the authenticated key (empty if invalid)
	HomeScope     string   // e.g. "private", "work"
	AllowedScopes []string // e.g. ["shared", "work"]
	ReadScopes    []string // [HomeScope] + AllowedScopes (+ cross-tenant grants)
	IsValid       bool
	IsAdmin       bool   // admin tier (052): settings/secrets/key management
	TenantID      string // UUID of the owning tenant (Modell C, 060); empty in the sentinel paths
	TenantRole    Role   // owner|admin|member tenant-role (059); typed in T20. Empty ("") in the sentinel paths.
	// WriteScopes is the RAW per-key write-scope set (078, E4b): scopes the key
	// may WRITE blocks to beyond its home_scope. It is the DB column value, NOT
	// yet intersected with (allowed_scopes ∪ home_scope) — that fail-closed
	// intersection is applied at the single eval point (handler.writableBlockScopes),
	// so a stale entry from a later allowed_scopes shrink never widens the write set.
	// Empty for every key until one is minted with explicit write_scopes.
	WriteScopes []string
	// ConfirmWrites is the per-key stage-then-confirm opt-in (090, F6-C6 D-W4).
	// NOT a security boundary — gating LLM writes is the harness's job
	// (DECISIONS §Klarstellung D-E1/E2); this is a per-principal distrust tool
	// for harnesses without a (trusted) gating layer of their own. false for
	// every existing key (fail-open, D-E2). Consumed at the store handlers
	// only (D-W5); internal writers (digest, dream) never see it.
	ConfirmWrites bool
	// PrincipalID is the UUID of the person this key belongs to (OAuth F2,
	// migration 095). Every valid key resolves to exactly one principal
	// (api_keys.principal_id NOT NULL, 094); it is the LAST ctx_auth column.
	// Empty in the sentinel paths. This is Person-Attribution, NEVER an
	// authorisation input (INV-B): tenant isolation + scope filter stay the
	// sole authorisation decision. Achse 03 (token) and 05 (session) resolve
	// their AuthResult through the SAME ctx_auth_by_id(uuid) SQL sibling.
	PrincipalID string
	// Narrowed is the request's per-request narrowing (Achse 02 C-1): nil for an
	// unnarrowed request. Only the Auth middleware sets it, and only on the
	// AuthResult it hands to the handlers; the request key that store writes
	// recheck (store.WithRequestKey) stays the unnarrowed key's.
	Narrowed *Narrowing
	// ScopeNarrowing is the key's scope_narrowing column (Achse 02 C-2):
	// ScopeNarrowingOptional or ScopeNarrowingRequired. "" reads as optional.
	ScopeNarrowing string
}

// Narrowing is a request's narrowing (Achse 02 C-1). Read is the read set of
// this request, in header order; Write is its write scope ("" = the request
// writes nothing); Writable is the write set handed to the block write gate
// ([Write] when the request has a write scope, else empty). A write scope the
// UNNARROWED key cannot write, or one outside Read, never gets here: the
// narrowing is refused (403 scope_denied) before an AuthResult carries it.
type Narrowing struct {
	Read     []string
	Write    string
	Writable []string
}

// The values of a key's scope_narrowing (Achse 02 C-2): an optional key may
// narrow a request, a required key answers nothing but GET /api/whoami
// without a narrowing.
const (
	ScopeNarrowingOptional = "optional"
	ScopeNarrowingRequired = "required"
)

// SanitizeKey strips all non-hex characters from an API key.
func SanitizeKey(raw string) string {
	return hexOnly.ReplaceAllString(raw, "")
}

// AuthenticateRaw is the entry point for a knowledge credential exactly as a
// client sent it: the raw-key branch of the header gate, the login form, the
// /authorize form. A value that claims to be a model key (modelkey.HasPrefix —
// ctxm_, the credential class of the /v1 model API) is invalid here without a
// database round-trip: model keys never authenticate a knowledge request
// (masterplan I-K0), and SanitizeKey would hand a hex remnant of the key to
// ctx_auth as a query parameter (design/01 §4.3). Everything else is
// sanitized and checked by Authenticate, unchanged. Request paths call this,
// never Authenticate — TestAuthenticateCallSitesGuarded counts them.
func AuthenticateRaw(ctx context.Context, pool *pgxpool.Pool, raw string) (*AuthResult, error) {
	if modelkey.HasPrefix(raw) {
		return &AuthResult{IsValid: false}, nil
	}
	return Authenticate(ctx, pool, SanitizeKey(raw))
}

// Authenticate verifies an API key against the database using the ctx_auth PG function.
// Returns an AuthResult with IsValid=false if the key is invalid or empty. The key is
// taken as given — user input reaches it only through AuthenticateRaw.
func Authenticate(ctx context.Context, pool *pgxpool.Pool, apiKey string) (*AuthResult, error) {
	if apiKey == "" {
		return &AuthResult{IsValid: false}, nil
	}

	var (
		apiKeyID      *string // nullable UUID
		homeScope     string
		allowedScopes []string
		readScopes    []string
		isValid       bool
		isAdmin       bool
		tenantID      *string  // nullable UUID (NULL in the miss/suspended sentinel paths)
		tenantRole    string   // never NULL ('' in the sentinel paths)
		writeScopes   []string // 078 (E4b): RAW write-scope set; '{}' in the sentinel paths
		confirmWrites bool     // 090 (D-W4): per-key confirm opt-in; false in the sentinel paths
		principalID   *string  // 095 (F2): nullable UUID (NULL in the sentinel paths)
		narrowing     string   // 198 (Achse 02 C-2): optional|required; 'required' in the sentinel paths
	)

	// scope_narrowing is the LAST ctx_auth column (198, appended after
	// principal_id so this named SELECT stays valid across the DROP+CREATE).
	err := pool.QueryRow(ctx,
		`SELECT api_key_id, home_scope, allowed_scopes, read_scopes, is_valid, is_admin, tenant_id, tenant_role, write_scopes, confirm_writes, principal_id, scope_narrowing FROM ctx_auth($1)`,
		apiKey,
	).Scan(&apiKeyID, &homeScope, &allowedScopes, &readScopes, &isValid, &isAdmin, &tenantID, &tenantRole, &writeScopes, &confirmWrites, &principalID, &narrowing)
	if err != nil {
		return nil, fmt.Errorf("auth: query ctx_auth: %w", err)
	}

	result := &AuthResult{
		HomeScope:      homeScope,
		AllowedScopes:  allowedScopes,
		ReadScopes:     readScopes,
		IsValid:        isValid,
		IsAdmin:        isAdmin,
		TenantRole:     Role(tenantRole), // text column → named Role type (domain pinned to 059 CHECK, K4)
		WriteScopes:    writeScopes,
		ConfirmWrites:  confirmWrites,
		ScopeNarrowing: narrowing,
	}

	if apiKeyID != nil {
		result.ApiKeyID = *apiKeyID
	}
	if tenantID != nil {
		result.TenantID = *tenantID
	}
	if principalID != nil {
		result.PrincipalID = *principalID
	}

	return result, nil
}

// AuthenticateByID materialises the AuthResult for one already-resolved
// api_key_id via ctx_auth_by_id — the SAME inner scope-build ctx_auth
// delegates to (095, K3): all three fail-closed gates (key active, tenant
// status, principal is_active) + the last_used_at write live in ONE SQL
// function, so a token or session resolving here can never drift from the
// raw-key path (design 03 §4, RVW-Sec-M2). Callers: the opaque-token path
// (S3) and Achse 05's browser session. INV-A: the input is always exactly
// ONE key id, never a set.
func AuthenticateByID(ctx context.Context, pool *pgxpool.Pool, apiKeyID string) (*AuthResult, error) {
	if apiKeyID == "" {
		return &AuthResult{IsValid: false}, nil
	}

	var (
		keyID         *string
		homeScope     string
		allowedScopes []string
		readScopes    []string
		isValid       bool
		isAdmin       bool
		tenantID      *string
		tenantRole    string
		writeScopes   []string
		confirmWrites bool
		principalID   *string
		narrowing     string
	)

	err := pool.QueryRow(ctx,
		`SELECT api_key_id, home_scope, allowed_scopes, read_scopes, is_valid, is_admin, tenant_id, tenant_role, write_scopes, confirm_writes, principal_id, scope_narrowing FROM ctx_auth_by_id($1::uuid)`,
		apiKeyID,
	).Scan(&keyID, &homeScope, &allowedScopes, &readScopes, &isValid, &isAdmin, &tenantID, &tenantRole, &writeScopes, &confirmWrites, &principalID, &narrowing)
	if err != nil {
		return nil, fmt.Errorf("auth: query ctx_auth_by_id: %w", err)
	}

	result := &AuthResult{
		HomeScope:      homeScope,
		AllowedScopes:  allowedScopes,
		ReadScopes:     readScopes,
		IsValid:        isValid,
		IsAdmin:        isAdmin,
		TenantRole:     Role(tenantRole),
		WriteScopes:    writeScopes,
		ConfirmWrites:  confirmWrites,
		ScopeNarrowing: narrowing,
	}

	if keyID != nil {
		result.ApiKeyID = *keyID
	}
	if tenantID != nil {
		result.TenantID = *tenantID
	}
	if principalID != nil {
		result.PrincipalID = *principalID
	}

	return result, nil
}
