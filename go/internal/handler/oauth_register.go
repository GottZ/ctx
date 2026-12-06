// Dynamic Client Registration (RFC 7591) — POST /register (design 02 §4b,
// wave 02-W4a). The route is always mounted; CTX_OAUTH_DCR_MODE decides per
// request: off → 404 (fail-closed default, the metadata document advertises
// no registration_endpoint either), admin → server-admin bearer key required,
// open → unauthenticated. Open registration grants ZERO data access (INV-B:
// client.scopes is a requestable ceiling, never authoritative — the api key
// entered at /authorize stays the hard authority cap). Since K7 the
// /authorize consent screen names the client and its redirect origin and
// warns about self-registered clients (oauth_consent.go) — the UI barrier
// against an open registration phishing a key into a code (advisory §6).
package handler

import (
	"encoding/json"
	"net/http"
	"strings"
	"unicode"

	"github.com/GottZ/ctx/internal/store"
)

// dcrRequest is the consumed subset of RFC 7591 §2 client metadata.
// jwks/jwks_uri are deliberately NOT consumed — there is no private_key_jwt
// path in the MVP (design 02 §3); unknown fields are ignored per RFC 7591 §2.
type dcrRequest struct {
	RedirectURIs            []string `json:"redirect_uris"`
	TokenEndpointAuthMethod string   `json:"token_endpoint_auth_method"`
	GrantTypes              []string `json:"grant_types"`
	ResponseTypes           []string `json:"response_types"`
	ClientName              string   `json:"client_name"`
	Scope                   string   `json:"scope"`
	ClientURI               string   `json:"client_uri"`
	LogoURI                 string   `json:"logo_uri"`
	Contacts                []string `json:"contacts"`
	TosURI                  string   `json:"tos_uri"`
	PolicyURI               string   `json:"policy_uri"`
	SoftwareID              string   `json:"software_id"`
}

// dcrAuthMethods is the advertised token_endpoint_auth_method set (§4c —
// mirrors token_endpoint_auth_methods_supported in the metadata document).
// Anything else, notably private_key_jwt, is invalid_client_metadata.
var dcrAuthMethods = map[string]bool{
	"none":                true,
	"client_secret_basic": true,
	"client_secret_post":  true,
}

// dcrGrantTypes is the allowed grant_types superset. The registered set is
// enforced at /token (clientAllowsGrant): a refresh token is issued and
// rotated only for a client that registered refresh_token.
var dcrGrantTypes = map[string]bool{
	"authorization_code": true,
	"refresh_token":      true,
}

// oauthClientLabelMax mirrors context_oauth_clients.label VARCHAR(200) —
// client_name is truncated to it (design 02 §4b: cap, never 500/22001).
const oauthClientLabelMax = 200

// sanitizeClientName drops Unicode format characters (category Cf: bidi
// overrides, isolates and marks, zero-width space and joiners, BOM, tag
// characters) and control characters (Cc) from a client name (§F-§6).
// Under open registration the name is attacker-chosen free text, and
// html/template escapes markup but passes these runes through: invisible
// in the consent screen, they could reorder or hide what the user reads.
// Applied twice: in spec() before the length cap (the stored label is
// clean) and when the consent page renders (covers admin- and CLI-made
// rows and rows stored before this filter). Cost: an emoji ZWJ sequence
// falls apart into its parts — acceptable for a client label.
func sanitizeClientName(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.Is(unicode.Cf, r) || unicode.IsControl(r) {
			return -1
		}
		return r
	}, s)
}

// Register handles POST /register — RFC 7591 Dynamic Client Registration.
func (h *OAuthHandler) Register(w http.ResponseWriter, r *http.Request) {
	mode := dcrMode()
	if mode == "off" {
		// Same response an unmounted route would give — DCR switched off
		// advertises nothing and serves nothing (fail-closed default).
		http.NotFound(w, r)
		return
	}

	createdBy := "" // open mode: anonymous; forensics via rate-limit logs (W4b)
	if mode == "admin" {
		ar, err := resolveCredential(r.Context(), h.pool, credentialFromRequest(r))
		if err != nil {
			logRequestError(r.Context(), "oauth: dcr admin auth", "error", err)
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}
		if ar == nil || !ar.IsValid {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
			return
		}
		// /register resolves its key outside the Auth middleware, so it applies
		// the narrowing rules itself (Achse 02, narrowing.go): it is no route a
		// narrowed request may take, and a key that requires narrowing answers
		// nothing unnarrowed.
		if _, rej := narrowAuth(r, ar); rej != nil {
			writeJSONReject(w, rej)
			return
		}
		if !ar.IsAdmin {
			writeJSON(w, http.StatusForbidden, map[string]string{"error": "admin key required"})
			return
		}
		createdBy = ar.ApiKeyID
	}

	// W4b guard 1: per-IP rate limit — in every non-off mode (uniform; the
	// admin gate above is authorization, not resource protection), before
	// any body work. Guard 2 (table cap) sits after validation: it needs
	// the DB, and invalid requests should settle without a round trip.
	if !h.dcrRateLimitOK(w, r) {
		return
	}

	// Body cap analogous to /authorize and /token (8192, design 02 §4b).
	r.Body = http.MaxBytesReader(w, r.Body, AuthFlowBodyCap)
	var req dcrRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		// Covers malformed JSON and the MaxBytesReader overrun alike —
		// RFC 7591 §3.2.2 error shape, HTTP 400.
		oauthError(w, "invalid_client_metadata", "malformed or oversized JSON body")
		return
	}

	spec, errCode, errDesc := req.spec()
	if errCode != "" {
		oauthError(w, errCode, errDesc)
		return
	}
	spec.CreatedBy = createdBy

	// W4b guard 2: hard table cap (CTX_OAUTH_MAX_CLIENTS) — the DoS
	// backstop that holds even when the per-IP counting is evaded.
	if !h.dcrCapOK(w, r) {
		return
	}

	client, secret, err := store.RegisterOAuthClient(r.Context(), h.pool, spec)
	if err != nil {
		logRequestError(r.Context(), "oauth: dcr register client", "error", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}

	// RFC 7591 §3.2.1: 201 + the registered metadata. client_secret is
	// echoed EXACTLY once, here, and only for confidential clients;
	// client_secret_expires_at:0 states the honest never-expiry.
	resp := map[string]any{
		"client_id":                  client.ClientID,
		"client_id_issued_at":        client.CreatedAt.Unix(),
		"redirect_uris":              client.RedirectURIs,
		"token_endpoint_auth_method": client.TokenEndpointAuthMethod,
		"grant_types":                client.GrantTypes,
		"response_types":             client.ResponseTypes,
	}
	if client.Label != "" {
		resp["client_name"] = client.Label
	}
	if spec.TokenEndpointAuthMethod != "none" {
		resp["client_secret"] = secret
		resp["client_secret_expires_at"] = 0
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(resp)
}

// spec validates and normalizes the consumed RFC 7591 metadata into a
// registration spec (design 02 §4b, fail-closed). A non-empty errCode is
// the RFC 7591 §3.2.2 error to answer with; CreatedBy is the caller's.
func (req *dcrRequest) spec() (spec store.RegisterOAuthClientSpec, errCode, errDesc string) {
	// redirect_uris — REQUIRED, ≥1, each through the SAME registration rule
	// the CLI pre-registration path uses (validateRegisteredRedirectURI:
	// https for real hosts, plain http only on loopback — the §4b core fix;
	// this list is what 03 matches EXACTLY at /authorize).
	if len(req.RedirectURIs) == 0 {
		return spec, "invalid_redirect_uri", "redirect_uris is required (at least one)"
	}
	for _, uri := range req.RedirectURIs {
		if err := validateRegisteredRedirectURI(uri); err != nil {
			return spec, "invalid_redirect_uri", err.Error()
		}
	}

	// token_endpoint_auth_method — default `none`: a DELIBERATE deviation
	// from the RFC 7591 §2 default client_secret_basic. The MCP client
	// population this server exists for is public-client-PKCE-dominated
	// (research §4.1); defaulting to a secret nobody stores would mint
	// dead credentials. Explicit values outside the advertised set → 400.
	authMethod := req.TokenEndpointAuthMethod
	if authMethod == "" {
		authMethod = "none"
	}
	if !dcrAuthMethods[authMethod] {
		return spec, "invalid_client_metadata", "unsupported token_endpoint_auth_method"
	}

	// grant_types — default authorization_code + refresh_token: a
	// DELIBERATE deviation from the RFC 7591 §2 default (authorization_code
	// alone). /token enforces the registered set since the advisory §6 fix;
	// before it every client got a refresh token regardless of grant_types,
	// so an MCP client that omits the field relied on refresh. The RFC
	// default would now end its session after the 1 h access TTL. The
	// narrower default would buy no protection: any client can declare
	// refresh_token explicitly. Explicit values outside the set → 400.
	grantTypes := req.GrantTypes
	if len(grantTypes) == 0 {
		grantTypes = []string{"authorization_code", "refresh_token"}
	}
	for _, gt := range grantTypes {
		if !dcrGrantTypes[gt] {
			return spec, "invalid_client_metadata", "unsupported grant_type"
		}
	}

	responseTypes := req.ResponseTypes
	if len(responseTypes) == 0 {
		responseTypes = []string{"code"}
	}
	for _, rt := range responseTypes {
		if rt != "code" { // OAuth 2.1: no implicit, no hybrid
			return spec, "invalid_client_metadata", "unsupported response_type"
		}
	}

	// client_name → label: format and control runes dropped first
	// (sanitizeClientName, §F-§6 — before the cap, so invisible padding
	// cannot crowd out the visible name), then truncated to the column
	// width (rune-safe: the VARCHAR limit counts characters, and a byte cut
	// could split a rune).
	label := sanitizeClientName(req.ClientName)
	if runes := []rune(label); len(runes) > oauthClientLabelMax {
		label = string(runes[:oauthClientLabelMax])
	}

	// RFC 7591 low-priority fields ride along in the 097 jsonb column.
	metadata := map[string]any{}
	for k, v := range map[string]string{
		"client_uri":  req.ClientURI,
		"logo_uri":    req.LogoURI,
		"tos_uri":     req.TosURI,
		"policy_uri":  req.PolicyURI,
		"software_id": req.SoftwareID,
	} {
		if v != "" {
			metadata[k] = v
		}
	}
	if len(req.Contacts) > 0 {
		metadata["contacts"] = req.Contacts
	}

	return store.RegisterOAuthClientSpec{
		Label:        label,
		RedirectURIs: req.RedirectURIs,
		// scope (space-separated) → requestable ceiling. INV-B: NEVER
		// authoritative — data only, the key authority stays the hard cap.
		Scopes:                  strings.Fields(req.Scope),
		GrantTypes:              grantTypes,
		ResponseTypes:           responseTypes,
		TokenEndpointAuthMethod: authMethod,
		Source:                  "dcr",
		Metadata:                metadata,
	}, "", ""
}
