package handler

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/GottZ/ctx/internal/auth"
)

// whoamiReqAs runs GET /api/whoami directly against the handler with the given
// AuthResult injected (nil = request that somehow bypassed the Auth group) and
// a stubbed identity lookup — no database in -short runs. The stub returns the
// given label plus fixed default-tenant slug/display-name so the tenant-
// enrichment fields (N9) are exercised without a DB.
func whoamiReqAs(t *testing.T, ar *auth.AuthResult, label string, lookupErr error) *httptest.ResponseRecorder {
	t.Helper()
	h := NewWhoamiHandler(nil, nil)
	h.identityByKeyID = func(context.Context, string) (whoamiIdentity, error) {
		return whoamiIdentity{label: label, tenantSlug: "default", tenantDisplayName: "Default Tenant"}, lookupErr
	}

	req := httptest.NewRequest(http.MethodGet, "/api/whoami", nil)
	if ar != nil {
		req = req.WithContext(context.WithValue(req.Context(), authResultKey, ar))
	}
	rec := httptest.NewRecorder()
	h.HandleWhoami(rec, req)
	return rec
}

func TestWhoami_ValidKey(t *testing.T) {
	rec := whoamiReqAs(t, adminAR(), "example-admin", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body: %s)", rec.Code, rec.Body.String())
	}

	var got whoamiResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if !got.Success || got.Label != "example-admin" || got.HomeScope != "private" || !got.Admin {
		t.Fatalf("unexpected response: %+v", got)
	}
	if len(got.ReadScopes) != 2 || got.ReadScopes[0] != "private" || got.ReadScopes[1] != "shared" {
		t.Fatalf("read_scopes = %v, want [private shared]", got.ReadScopes)
	}
}

// TestWhoami_TenantIdentity pins T21 (05-A4): the resolved Modell-C tenant
// identity — tenant_id and the per-tenant role (060) — travels in the whoami
// envelope alongside the server-global admin flag, so the SPA gate can tell a
// server-admin from a tenant-admin. The probe asserts on the raw JSON keys so a
// dropped struct field fails at runtime, not just at the golden-shape literal.
func TestWhoami_TenantIdentity(t *testing.T) {
	ar := nonAdminAR() // member role, non-admin — the two flags must stay distinct
	ar.TenantID = "00000000-0000-0000-0000-0000000d3fa0"
	ar.TenantRole = auth.RoleMember

	rec := whoamiReqAs(t, ar, "example-reader", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body: %s)", rec.Code, rec.Body.String())
	}

	var got map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if got["tenant_id"] != "00000000-0000-0000-0000-0000000d3fa0" {
		t.Fatalf("tenant_id = %v, want the resolved tenant UUID", got["tenant_id"])
	}
	if got["role"] != "member" {
		t.Fatalf("role = %v, want member", got["role"])
	}
	// Back-compat: the server-global admin flag is independent of the tenant
	// role — a member key is not a server-admin.
	if got["admin"] != false {
		t.Fatalf("admin = %v, want false (server-global flag, not the tenant role)", got["admin"])
	}
	// BE3/TK5: the caller's own key id travels for the Self-Revoke-Schutz —
	// nonAdminAR()'s ApiKeyID, surfaced verbatim from ar.ApiKeyID.
	if got["api_key_id"] != "non-admin-key-id" {
		t.Fatalf("api_key_id = %v, want the caller's own key id", got["api_key_id"])
	}
	// BE4/N9: the owning tenant's human-readable slug + display name travel so
	// the header shows a name, not the bare UUID (stubbed here, JOIN-resolved live).
	if got["tenant_slug"] != "default" {
		t.Fatalf("tenant_slug = %v, want the resolved tenant slug", got["tenant_slug"])
	}
	if got["tenant_display_name"] != "Default Tenant" {
		t.Fatalf("tenant_display_name = %v, want the resolved tenant display name", got["tenant_display_name"])
	}
}

func TestWhoami_NonAdminKey(t *testing.T) {
	rec := whoamiReqAs(t, nonAdminAR(), "example-reader", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	var got whoamiResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if got.Admin {
		t.Fatal("admin = true for a non-admin key")
	}
}

func TestWhoami_NoAuthContext401(t *testing.T) {
	rec := whoamiReqAs(t, nil, "unused", nil)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", rec.Code)
	}
}

// TestWhoami_NoKeyThroughAuthMiddleware exercises the real group semantics:
// a request without any credentials is rejected by the Auth middleware before
// the handler runs (empty key short-circuits, the nil pool is never touched).
func TestWhoami_NoKeyThroughAuthMiddleware(t *testing.T) {
	h := NewWhoamiHandler(nil, nil)
	h.identityByKeyID = func(context.Context, string) (whoamiIdentity, error) {
		t.Fatal("handler reached without auth — middleware did not gate")
		return whoamiIdentity{}, nil
	}
	chain := Auth(nil)(http.HandlerFunc(h.HandleWhoami))

	req := httptest.NewRequest(http.MethodGet, "/api/whoami", nil)
	rec := httptest.NewRecorder()
	chain.ServeHTTP(rec, req)

	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401 from Auth middleware", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "unauthorized") {
		t.Fatalf("body = %q, want unauthorized envelope", rec.Body.String())
	}
}

func TestWhoami_LabelLookupError500(t *testing.T) {
	rec := whoamiReqAs(t, adminAR(), "", errors.New("connection refused"))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), `"success":false`) {
		t.Fatalf("body = %q, want success:false envelope", rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "connection refused") {
		t.Fatal("internal error detail leaked into the response body")
	}
}

// TestWhoamiGoldenShape pins the wire shape (design 04-§3.2, §5.3): the
// hand-maintained TS WhoamiResponse type mirrors this — changing it means a
// deliberate golden update on both sides.
func TestWhoamiGoldenShape(t *testing.T) {
	got, err := json.Marshal(whoamiResponse{
		Success:           true,
		Label:             "example-key",
		HomeScope:         "private",
		ReadScopes:        []string{"private", "shared"},
		Admin:             true,
		TenantID:          "00000000-0000-0000-0000-0000000d3fa0",
		Role:              "member",
		ApiKeyID:          "11111111-1111-1111-1111-111111111111",
		PrincipalID:       "22222222-2222-2222-2222-222222222222",
		TenantSlug:        "default",
		TenantDisplayName: "Default Tenant",
		Capabilities: whoamiCapabilities{Workflow: true, ModelAPI: WhoamiModelAPI{
			Enabled:               true,
			SelfService:           false,
			KeyMaxLifetimeSeconds: 31536000,
			RotationGraceSeconds:  86400,
			ExpiryWarnSeconds:     1209600,
		}},
		WriteScopes:    []string{"private", "shared"},
		ConfirmWrites:  false,
		RateLimitWrite: 100,
		ScopeNarrowing: "optional",
	})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	want := `{"success":true,"label":"example-key","home_scope":"private","read_scopes":["private","shared"],"admin":true,"tenant_id":"00000000-0000-0000-0000-0000000d3fa0","role":"member","api_key_id":"11111111-1111-1111-1111-111111111111","principal_id":"22222222-2222-2222-2222-222222222222","tenant_slug":"default","tenant_display_name":"Default Tenant","capabilities":{"workflow":true,"model_api":{"enabled":true,"self_service":false,"key_max_lifetime_s":31536000,"rotation_grace_s":86400,"expiry_warn_s":1209600}},"write_scopes":["private","shared"],"confirm_writes":false,"narrowed":null,"rate_limit_write":100,"scope_narrowing":"optional"}`
	if string(got) != want {
		t.Fatalf("golden shape drift:\n got: %s\nwant: %s", got, want)
	}
	// The narrowed field of a narrowed request (Achse 02 C-1).
	got, err = json.Marshal(whoamiNarrowed{Read: []string{"shared", "private"}, Write: ""})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if want := `{"read":["shared","private"],"write":""}`; string(got) != want {
		t.Fatalf("golden shape drift of narrowed:\n got: %s\nwant: %s", got, want)
	}
}

// whoamiModelAPIHandler builds a handler whose model_api source is get (nil =
// no getter wired) with a stubbed identity lookup — no database in -short runs.
func whoamiModelAPIHandler(get func() WhoamiModelAPI) *WhoamiHandler {
	h := NewWhoamiHandler(nil, get)
	h.identityByKeyID = func(context.Context, string) (whoamiIdentity, error) {
		return whoamiIdentity{label: "a key"}, nil
	}
	return h
}

// whoamiModelAPIReq runs GET /api/whoami as ar against h and returns the
// response's capabilities bag decoded as raw JSON keys, so a renamed or
// dropped tag fails here and not only at the golden literal.
func whoamiModelAPIReq(t *testing.T, h *WhoamiHandler, ar *auth.AuthResult) map[string]any {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/api/whoami", nil)
	req = req.WithContext(context.WithValue(req.Context(), authResultKey, ar))
	rec := httptest.NewRecorder()
	h.HandleWhoami(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body: %s)", rec.Code, rec.Body.String())
	}
	var got struct {
		Capabilities map[string]any `json:"capabilities"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if got.Capabilities["workflow"] != true {
		t.Fatalf("capabilities.workflow = %v, want true (the model_api field is additive)", got.Capabilities["workflow"])
	}
	return got.Capabilities
}

// modelAPIWire is the expected capabilities.model_api object as JSON decodes
// it (numbers are float64) — the exact key set, so an extra or a missing
// field fails as well as a wrong value.
func modelAPIWire(enabled, selfService bool, lifetime, grace, warn float64) map[string]any {
	return map[string]any{
		"enabled":            enabled,
		"self_service":       selfService,
		"key_max_lifetime_s": lifetime,
		"rotation_grace_s":   grace,
		"expiry_warn_s":      warn,
	}
}

// TestWhoami_ModelAPICapability pins the model_api capability (design/05
// §4.6, wave W05-01): the server-side gateway policy travels as DATA — the
// gateway switch, the self-service switch and the key-lifetime, rotation-grace
// and expiry-warning windows in whole seconds, straight from the injected
// getter. The SPA derives viewModelApi/mintModelKeys from it; the server keeps
// enforcing V-01-c on its own. Without a getter every value is the zero value
// (enabled:false), never a panic.
func TestWhoami_ModelAPICapability(t *testing.T) {
	fixed := func(m WhoamiModelAPI) func() WhoamiModelAPI { return func() WhoamiModelAPI { return m } }
	cases := []struct {
		name string
		ar   *auth.AuthResult
		get  func() WhoamiModelAPI
		want map[string]any
	}{
		{"no getter wired: fail-closed zero values", adminAR(), nil, modelAPIWire(false, false, 0, 0, 0)},
		{"gateway off: enabled false, the other values as set", adminAR(),
			fixed(WhoamiModelAPI{SelfService: true, KeyMaxLifetimeSeconds: 31536000, RotationGraceSeconds: 86400, ExpiryWarnSeconds: 1209600}),
			modelAPIWire(false, true, 31536000, 86400, 1209600)},
		{"gateway on, self-service off", adminAR(),
			fixed(WhoamiModelAPI{Enabled: true, KeyMaxLifetimeSeconds: 31536000, RotationGraceSeconds: 86400, ExpiryWarnSeconds: 1209600}),
			modelAPIWire(true, false, 31536000, 86400, 1209600)},
		{"gateway on, self-service on, non-default windows", adminAR(),
			fixed(WhoamiModelAPI{Enabled: true, SelfService: true, KeyMaxLifetimeSeconds: 2592000, RotationGraceSeconds: 7200, ExpiryWarnSeconds: 172800}),
			modelAPIWire(true, true, 2592000, 7200, 172800)},
		{"a member receives the same server policy (no tier filter on the server)", nonAdminAR(),
			fixed(WhoamiModelAPI{Enabled: true, SelfService: true, KeyMaxLifetimeSeconds: 2592000, RotationGraceSeconds: 7200, ExpiryWarnSeconds: 172800}),
			modelAPIWire(true, true, 2592000, 7200, 172800)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			caps := whoamiModelAPIReq(t, whoamiModelAPIHandler(tc.get), tc.ar)
			if !reflect.DeepEqual(caps["model_api"], tc.want) {
				t.Fatalf("capabilities.model_api = %#v, want %#v", caps["model_api"], tc.want)
			}
		})
	}
}

// TestWhoami_ModelAPIGetterPerRequest: one handler asks the getter on every
// request (the gateway.* keys are hot), so a settings write shows on the next
// whoami without a restart — the value is never cached at construction.
func TestWhoami_ModelAPIGetterPerRequest(t *testing.T) {
	calls := 0
	h := whoamiModelAPIHandler(func() WhoamiModelAPI {
		calls++
		return WhoamiModelAPI{Enabled: calls > 1}
	})
	first := whoamiModelAPIReq(t, h, adminAR())
	second := whoamiModelAPIReq(t, h, adminAR())
	if calls != 2 {
		t.Fatalf("getter calls = %d, want one per request (2)", calls)
	}
	if !reflect.DeepEqual(first["model_api"], modelAPIWire(false, false, 0, 0, 0)) ||
		!reflect.DeepEqual(second["model_api"], modelAPIWire(true, false, 0, 0, 0)) {
		t.Fatalf("model_api first/second = %v/%v, want enabled false then true (switch read per request)",
			first["model_api"], second["model_api"])
	}
}
