package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/GottZ/ctx/internal/auth"
	"github.com/GottZ/ctx/internal/backends"
)

// manageReqWithPool mirrors manageReqAs but wires a (DB-less) backend pool —
// the confirm/validation paths run BEFORE any transaction, so a nil pgx pool
// only panics when a probe wrongly reaches the store layer (red proof, same
// doctrine as admin_gate_test.go).
func manageReqWithPool(t *testing.T, ar *auth.AuthResult, bp *backends.Pool, body any) *httptest.ResponseRecorder {
	t.Helper()
	jsonBody, err := json.Marshal(body)
	if err != nil {
		t.Fatalf("marshal body: %v", err)
	}
	h := NewManageHandler(nil, nil, nil, bp, nil, nil, nil, nil)
	h.ownsHome = homedInItsTenant
	req := httptest.NewRequest(http.MethodPost, "/api/manage", bytes.NewReader(jsonBody))
	req.Header.Set("Content-Type", "application/json")
	req = req.WithContext(context.WithValue(req.Context(), authResultKey, ar))
	rec := httptest.NewRecorder()
	defer func() {
		if r := recover(); r != nil {
			t.Fatalf("handler panicked (reached the store layer — a gate is missing before it): %v", r)
		}
	}()
	h.HandleManage(rec, req)
	return rec
}

// homedInItsTenant stands for administersHome where there is no database to
// ask for the owner of the home scope: the key administers it.
func homedInItsTenant(http.ResponseWriter, *http.Request) bool { return true }

// TestBackendActionsRequireAdmin: every backend-* action (reads INCLUDED —
// the list discloses egress topology) answers 403 to a valid non-admin key.
// Probed against a nil store pool: reaching the store would panic, which is
// exactly the missing-gate proof.
func TestBackendActionsRequireAdmin(t *testing.T) {
	for _, action := range []string{
		"backend-create", "backend-update", "backend-reorder", "backend-delete", "backend-list", "backend-test",
	} {
		rec := manageReqWithPool(t, nonAdminAR(), nil, map[string]any{
			"action": action, "id": "0190", "data": map[string]any{"name": "x"},
		})
		if rec.Code != http.StatusForbidden {
			t.Errorf("%s with non-admin key: status %d, want 403", action, rec.Code)
		}
	}
}

// TestBackendCreateConfirmRequired: creating above the public DDL default
// without confirm_trust_elevation is a 400 — without the create-side gate,
// the update confirm would be trivially bypassed via direct create or
// delete+create (design §3.4 point 6).
func TestBackendCreateConfirmRequired(t *testing.T) {
	spec := map[string]any{
		"name": "sneaky", "base_url": "https://api.example.com/v1",
		"trust": "full-trust",
		"roles": []string{"synthesis"}, "model_map": map[string]any{"default": "m"},
	}
	rec := manageReqWithPool(t, adminAR(), backends.NewPool(nil, nil), map[string]any{
		"action": "backend-create", "data": spec,
	})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("create without confirm: status %d, want 400 (body %s)", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "confirm_trust_elevation") {
		t.Fatalf("error does not name the confirm flag: %s", rec.Body.String())
	}

	// public trust (the default) needs no confirm — but then trips the
	// VALIDATION (not the store: nil pgx pool would panic) only if invalid.
	// A fully valid public create WOULD reach the store, so this probe stops
	// at a validation error by omitting model coverage.
	spec["trust"] = "public"
	spec["model_map"] = map[string]any{}
	rec = manageReqWithPool(t, adminAR(), backends.NewPool(nil, nil), map[string]any{
		"action": "backend-create", "data": spec,
	})
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("public create with bad model_map: status %d, want 422", rec.Code)
	}
}

// TestBackendUpdateConfirmRequired: raising trust toward full-trust without
// the confirm flag is 400; lowering is free. Seeded snapshot, no DB.
func TestBackendUpdateConfirmRequired(t *testing.T) {
	bp := backends.NewPool(nil, nil)
	bp.SeedSnapshotForTest([]backends.Backend{{
		ID: "0190-test", Name: "cloud", Host: "https://api.example.com/v1",
		Protocol: backends.ProtocolOpenAI, ProviderClass: backends.ProviderGeneric,
		Trust: backends.TrustNoCredentials, Locality: backends.LocalityExternal,
		Roles:    []string{backends.RoleSynthesis},
		ModelMap: map[string]backends.ModelSpec{"default": {Model: "m"}},
		Enabled:  true,
	}})

	rec := manageReqWithPool(t, adminAR(), bp, map[string]any{
		"action": "backend-update", "id": "0190-test",
		"data": map[string]any{"trust": "full-trust"},
	})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("elevation without confirm: status %d, want 400 (body %s)", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "confirm_trust_elevation") {
		t.Fatalf("error does not name the confirm flag: %s", rec.Body.String())
	}

	// Unknown id: 404 before any trust logic.
	rec = manageReqWithPool(t, adminAR(), bp, map[string]any{
		"action": "backend-update", "id": "missing",
		"data": map[string]any{"enabled": false},
	})
	if rec.Code != http.StatusNotFound {
		t.Fatalf("unknown id: status %d, want 404", rec.Code)
	}
}

// seedRerankBackend returns a pool with one rerank-capable backend without
// an explicit score_domain (⇒ effective auto).
func seedRerankBackend() *backends.Pool {
	bp := backends.NewPool(nil, nil)
	bp.SeedSnapshotForTest([]backends.Backend{{
		ID: "0190-rr", Name: "reranker", Host: "https://rerank.example.com",
		Protocol: "rerank", ProviderClass: backends.ProviderGeneric,
		Trust: backends.TrustNoCredentials, Locality: backends.LocalityExternal,
		Roles:    []string{backends.RoleRerank},
		ModelMap: map[string]backends.ModelSpec{"rerank": {Model: "rerank-2.5"}},
		Enabled:  true,
	}})
	return bp
}

// TestBackendScoreDomainConfirmRequired: flipping the EFFECTIVE score domain
// of a rerank-capable backend without confirm_score_domain_change is a 400
// carrying the chain of change; the create side is gated too (delete+create
// bypass, same doctrine as the trust confirm).
func TestBackendScoreDomainConfirmRequired(t *testing.T) {
	rec := manageReqWithPool(t, adminAR(), seedRerankBackend(), map[string]any{
		"action": "backend-update", "id": "0190-rr",
		"data": map[string]any{"metadata": map[string]any{"score_domain": "probability"}},
	})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("domain change without confirm: status %d, want 400 (body %s)", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "confirm_score_domain_change") {
		t.Fatalf("error does not name the confirm flag: %s", rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "chain of change") {
		t.Fatalf("error does not carry the chain of change: %s", rec.Body.String())
	}

	rec = manageReqWithPool(t, adminAR(), backends.NewPool(nil, nil), map[string]any{
		"action": "backend-create",
		"data": map[string]any{
			"name": "voyage", "base_url": "https://api.voyageai.com",
			"protocol": "rerank", "roles": []string{"rerank"},
			"model_map": map[string]any{"rerank": "rerank-2.5"},
			"metadata":  map[string]any{"score_domain": "probability"},
		},
	})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("create with explicit domain, no confirm: status %d, want 400 (body %s)", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "confirm_score_domain_change") {
		t.Fatalf("create error does not name the confirm flag: %s", rec.Body.String())
	}
}

// TestBackendScoreDomainFrictionFree: edits that do NOT flip the effective
// domain need no confirm — absent → explicit "auto" resolves identically,
// and non-rerank backends are out of scope entirely. Both probes stop at a
// deliberate validation 422 (empty model_map), proving the 400 guard did
// not fire and the store was never reached.
func TestBackendScoreDomainFrictionFree(t *testing.T) {
	rec := manageReqWithPool(t, adminAR(), seedRerankBackend(), map[string]any{
		"action": "backend-update", "id": "0190-rr",
		"data": map[string]any{
			"metadata":  map[string]any{"score_domain": "auto"},
			"model_map": map[string]any{},
		},
	})
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("absent→auto: status %d, want 422 validation stop (body %s)", rec.Code, rec.Body.String())
	}

	bp := backends.NewPool(nil, nil)
	bp.SeedSnapshotForTest([]backends.Backend{{
		ID: "0190-syn", Name: "synth", Host: "https://api.example.com/v1",
		Protocol: backends.ProtocolOpenAI, ProviderClass: backends.ProviderGeneric,
		Trust: backends.TrustNoCredentials, Locality: backends.LocalityExternal,
		Roles:    []string{backends.RoleSynthesis},
		ModelMap: map[string]backends.ModelSpec{"default": {Model: "m"}},
		Enabled:  true,
	}})
	rec = manageReqWithPool(t, adminAR(), bp, map[string]any{
		"action": "backend-update", "id": "0190-syn",
		"data": map[string]any{
			"metadata":  map[string]any{"score_domain": "logit"},
			"model_map": map[string]any{},
		},
	})
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("non-rerank backend: status %d, want 422 validation stop (body %s)", rec.Code, rec.Body.String())
	}
}

// TestBackendReorderBadRequest400: the payload shape classes (absent data,
// empty order, duplicate id, missing expected entry) are 400s that fire
// BEFORE the transaction — probed against a nil store pool, where reaching
// Begin would panic (the missing-parse-gate proof, same doctrine as above).
func TestBackendReorderBadRequest400(t *testing.T) {
	cases := []struct {
		name string
		data map[string]any
		hint string
	}{
		{"empty order", map[string]any{
			"order": []string{}, "expected": map[string]int{},
		}, "order required"},
		{"duplicate id", map[string]any{
			"order": []string{"a", "a"}, "expected": map[string]int{"a": 10},
		}, "duplicate"},
		{"missing expected", map[string]any{
			"order": []string{"a", "b"}, "expected": map[string]int{"a": 20},
		}, "expected priority missing"},
	}
	for _, c := range cases {
		body := map[string]any{"action": "backend-reorder"}
		if c.data != nil {
			body["data"] = c.data
		}
		rec := manageReqWithPool(t, adminAR(), backends.NewPool(nil, nil), body)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("%s: status %d, want 400 (body %s)", c.name, rec.Code, rec.Body.String())
			continue
		}
		if !strings.Contains(rec.Body.String(), c.hint) {
			t.Errorf("%s: error lacks hint %q: %s", c.name, c.hint, rec.Body.String())
		}
	}

	// Absent data entirely is equally a 400 before any transaction.
	rec := manageReqWithPool(t, adminAR(), backends.NewPool(nil, nil),
		map[string]any{"action": "backend-reorder"})
	if rec.Code != http.StatusBadRequest {
		t.Errorf("absent data: status %d, want 400 (body %s)", rec.Code, rec.Body.String())
	}
}

// TestBackendCreateValidation422: the 3.4 validation classes surface as 422
// with field errors — denylist header, bad locality, embed+external.
func TestBackendCreateValidation422(t *testing.T) {
	cases := []struct {
		name string
		data map[string]any
		hint string
	}{
		{"credential header", map[string]any{
			"name": "x", "base_url": "https://api.example.com/v1",
			"roles": []string{"synthesis"}, "model_map": map[string]any{"default": "m"},
			"extra_headers": map[string]string{"Authorization": "Bearer sk-…"},
		}, "api_key_ref"},
		{"public host declared lan", map[string]any{
			"name": "x", "base_url": "https://api.example.com/v1", "locality": "lan",
			"roles": []string{"synthesis"}, "model_map": map[string]any{"default": "m"},
		}, "external"},
		{"external embed without proof", map[string]any{
			"name": "x", "base_url": "https://api.example.com/v1",
			"roles": []string{"embed"}, "model_map": map[string]any{"default": "m"},
		}, "embed_equivalence_verified"},
	}
	for _, c := range cases {
		rec := manageReqWithPool(t, adminAR(), backends.NewPool(nil, nil), map[string]any{
			"action": "backend-create", "data": c.data,
		})
		if rec.Code != http.StatusUnprocessableEntity {
			t.Errorf("%s: status %d, want 422 (body %s)", c.name, rec.Code, rec.Body.String())
			continue
		}
		if !strings.Contains(rec.Body.String(), c.hint) {
			t.Errorf("%s: error lacks hint %q: %s", c.name, c.hint, rec.Body.String())
		}
	}
}

// TestBackendListNeverLeaksResolvedKeys: the list view carries api_key_ref
// (the name) and never a resolved key value.
func TestBackendListNeverLeaksResolvedKeys(t *testing.T) {
	const resolved = "sk-resolved-0123456789abcdef"
	bp := backends.NewPool(nil, nil)
	bp.SeedSnapshotForTest([]backends.Backend{{
		ID: "0190-test", Name: "cloud", Host: "https://api.example.com/v1",
		Protocol: backends.ProtocolOpenAI, Trust: backends.TrustNoCredentials,
		Locality: backends.LocalityExternal, Roles: []string{backends.RoleSynthesis},
		APIKeyRef: "openrouter-api-key", APIKey: resolved, Enabled: true,
	}})

	rec := manageReqWithPool(t, adminAR(), bp, map[string]any{"action": "backend-list"})
	if rec.Code != http.StatusOK {
		t.Fatalf("list: status %d", rec.Code)
	}
	body := rec.Body.String()
	if strings.Contains(body, resolved) {
		t.Fatal("resolved key value leaked into backend-list")
	}
	if !strings.Contains(body, "openrouter-api-key") {
		t.Fatal("api_key_ref (name) missing from backend-list")
	}
}

// backendFieldErrors decodes the "fields" array of a writeBackendValidation
// body and reports whether the named field is among them.
func backendFieldErrors(t *testing.T, body string, field string) bool {
	t.Helper()
	var parsed struct {
		Fields []backends.FieldError `json:"fields"`
	}
	if err := json.Unmarshal([]byte(body), &parsed); err != nil {
		t.Fatalf("decode validation body: %v (%s)", err, body)
	}
	for _, f := range parsed.Fields {
		if f.Field == field {
			return true
		}
	}
	return false
}

// TestBackendWriteRejectsUserinfo is the write-path half of the V7 pendant:
// a base_url with embedded credentials is refused on create AND update, and
// the credential surfaces nowhere afterwards. The needle probe covers the two
// reachable sinks (response body, log stream); the third — the append-only
// settings audit — is covered structurally: the store pool is nil here, so
// any path reaching the audit hook would panic instead of returning 422
// (same doctrine as manageReqWithPool).
func TestBackendWriteRejectsUserinfo(t *testing.T) {
	const needle = "sk-live-needle-0123456789abcdef"
	const poisoned = "https://x:" + needle + "@api.example.com"

	var logBuf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	defer slog.SetDefault(prev)

	bp := backends.NewPool(nil, nil)
	bp.SeedSnapshotForTest([]backends.Backend{{
		ID: "0190-test", Name: "cloud", Host: "https://api.example.com",
		Protocol: backends.ProtocolOpenAI, ProviderClass: backends.ProviderGeneric,
		Trust: backends.TrustNoCredentials, Locality: backends.LocalityExternal,
		Roles:    []string{backends.RoleSynthesis},
		ModelMap: map[string]backends.ModelSpec{"default": {Model: "m"}},
		Enabled:  true,
	}})

	for _, c := range []struct {
		name string
		req  map[string]any
	}{
		{"create", map[string]any{"action": "backend-create", "data": map[string]any{
			"name": "cloud2", "base_url": poisoned, "locality": "external",
			"roles": []string{"synthesis"}, "model_map": map[string]any{"default": "m"},
		}}},
		{"update", map[string]any{"action": "backend-update", "id": "0190-test",
			"data": map[string]any{"base_url": poisoned}}},
	} {
		rec := manageReqWithPool(t, adminAR(), bp, c.req)
		body := rec.Body.String()
		if rec.Code != http.StatusUnprocessableEntity {
			t.Errorf("%s: status %d, want 422 (body %s)", c.name, rec.Code,
				strings.ReplaceAll(body, needle, "REDACTED"))
			continue
		}
		if !backendFieldErrors(t, body, "base_url") {
			t.Errorf("%s: no base_url field error: %s", c.name,
				strings.ReplaceAll(body, needle, "REDACTED"))
		}
		if !strings.Contains(body, "api_key_ref") {
			t.Errorf("%s: error does not name the escape hatch api_key_ref: %s", c.name, body)
		}
		if strings.Contains(body, needle) {
			t.Errorf("%s: credential echoed in the response body", c.name)
		}
	}

	if strings.Contains(logBuf.String(), needle) {
		t.Errorf("credential leaked into the log stream: %s",
			strings.ReplaceAll(logBuf.String(), needle, "LEAKED"))
	}

	// Negative: the same write without userinfo is NOT stopped by this guard —
	// it runs past validation into the store layer, where the nil pgx pool
	// panics; manageReqWithPool turns that panic into a Fatal, so the clean
	// URL is probed at the validation boundary instead.
	rec := manageReqWithPool(t, adminAR(), bp, map[string]any{
		"action": "backend-update", "id": "0190-test",
		"data": map[string]any{"base_url": "https://api.example.com", "model_map": map[string]any{}},
	})
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("clean-URL probe: status %d, want 422 from the model_map gate", rec.Code)
	}
	if backendFieldErrors(t, rec.Body.String(), "base_url") {
		t.Errorf("userinfo-free base_url rejected: %s", rec.Body.String())
	}
}

// fieldErrorsOf decodes the 422 body of writeBackendValidation into
// field → message.
func fieldErrorsOf(t *testing.T, rec *httptest.ResponseRecorder) map[string]string {
	t.Helper()
	var resp struct {
		Fields []backends.FieldError `json:"fields"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode 422 body: %v (%s)", err, rec.Body.String())
	}
	out := make(map[string]string, len(resp.Fields))
	for _, f := range resp.Fields {
		out[f.Field] = f.Message
	}
	return out
}

// TestBackendEmbedEquivalenceClaim pins GHSA 2026-10-31 §8: the vector-space
// equivalence flag (metadata.embed_equivalence_verified, which lifts the
// external-embed 422) is a SERVER-ADMIN statement minted by the cosine probe.
// A tenant-admin may not introduce it on create or update (422 on
// `metadata`, before the store); a server-admin passes the claim check, and so
// does a tenant update that only keeps a flag the row already carried. The
// probes past the claim check stop at the value-shaped api_key_ref (422 on
// `api_key_ref`, still DB-free, the nil store is never reached). RED without
// checkEmbedEquivalenceClaim (measured): both tenant-introduce cases answer
// the api_key_ref error instead of the metadata one.
func TestBackendEmbedEquivalenceClaim(t *testing.T) {
	spec := func() map[string]any {
		return map[string]any{
			"name": "ext-embed", "base_url": "https://embed.example.com",
			"roles": []string{"embed"}, "model_map": map[string]any{"default": "m"},
			"metadata":    map[string]any{"embed_equivalence_verified": true},
			"api_key_ref": "NOT A SECRET NAME",
		}
	}

	t.Run("Create_TenantAdmin_422", func(t *testing.T) {
		rec := manageReqWithPool(t, tenantAdminScopedAR("tenant-a"), backends.NewPool(nil, nil), map[string]any{
			"action": "backend-create", "data": spec(),
		})
		if rec.Code != http.StatusUnprocessableEntity {
			t.Fatalf("status %d, want 422 (body %s)", rec.Code, rec.Body.String())
		}
		if msg := fieldErrorsOf(t, rec)["metadata"]; !strings.Contains(msg, "embed_equivalence_verified") {
			t.Fatalf("tenant-admin claimed the equivalence proof by hand: fields %s", rec.Body.String())
		}
	})

	t.Run("Create_ServerAdmin_PassesClaim", func(t *testing.T) {
		rec := manageReqWithPool(t, adminAR(), backends.NewPool(nil, nil), map[string]any{
			"action": "backend-create", "data": spec(),
		})
		fields := fieldErrorsOf(t, rec)
		if rec.Code != http.StatusUnprocessableEntity || fields["api_key_ref"] == "" || fields["metadata"] != "" {
			t.Fatalf("server-admin did not pass the claim check to the api_key_ref gate: status %d body %s", rec.Code, rec.Body.String())
		}
	})

	tenantRow := func(id string, flagged bool) backends.Backend {
		b := backends.Backend{
			// Public host: since §3 a tenant row on a private address fails
			// the validator before the claim check is reached.
			ID: id, Name: id, Host: "https://embed.example.com", Scope: "tenant-a",
			Protocol: backends.ProtocolOllama, ProviderClass: backends.ProviderGeneric,
			Trust: backends.TrustPublic, Locality: backends.LocalityExternal,
			Roles:    []string{backends.RoleEmbed},
			ModelMap: map[string]backends.ModelSpec{"default": {Model: "m"}},
			Enabled:  true,
		}
		if flagged {
			b.Metadata = map[string]any{"embed_equivalence_verified": true}
		}
		return b
	}
	bp := backends.NewPool(nil, nil)
	bp.SeedSnapshotForTest([]backends.Backend{tenantRow("0190-plain", false), tenantRow("0190-proven", true)})
	update := func(id string) map[string]any {
		return map[string]any{
			"action": "backend-update", "id": id,
			"data": map[string]any{
				"metadata":    map[string]any{"embed_equivalence_verified": true},
				"api_key_ref": "NOT A SECRET NAME",
			},
		}
	}

	t.Run("Update_TenantAdmin_Introduce_422", func(t *testing.T) {
		rec := manageReqWithPool(t, tenantAdminScopedAR("tenant-a"), bp, update("0190-plain"))
		if msg := fieldErrorsOf(t, rec)["metadata"]; rec.Code != http.StatusUnprocessableEntity || !strings.Contains(msg, "embed_equivalence_verified") {
			t.Fatalf("tenant-admin introduced the equivalence flag on update: status %d body %s", rec.Code, rec.Body.String())
		}
	})

	t.Run("Update_TenantAdmin_KeepExisting_PassesClaim", func(t *testing.T) {
		rec := manageReqWithPool(t, tenantAdminScopedAR("tenant-a"), bp, update("0190-proven"))
		fields := fieldErrorsOf(t, rec)
		if rec.Code != http.StatusUnprocessableEntity || fields["api_key_ref"] == "" || fields["metadata"] != "" {
			t.Fatalf("keeping an existing flag was rejected: status %d body %s", rec.Code, rec.Body.String())
		}
	})

	// Keeping the flag while moving the proven identity (host, protocol,
	// embed model) carries a stale proof: 422 on metadata for a tenant-admin.
	// RED without the identity comparison: all three reach the api_key_ref
	// gate instead.
	for name, change := range map[string]map[string]any{
		"BaseURL":  {"base_url": "https://other-embed.example.com"},
		"Protocol": {"protocol": "openai"},
		"Model":    {"model_map": map[string]any{"default": "other-model"}},
	} {
		t.Run("Update_TenantAdmin_KeepFlag_Change"+name+"_422", func(t *testing.T) {
			req := update("0190-proven")
			data := req["data"].(map[string]any)
			for k, v := range change {
				data[k] = v
			}
			rec := manageReqWithPool(t, tenantAdminScopedAR("tenant-a"), bp, req)
			if msg := fieldErrorsOf(t, rec)["metadata"]; rec.Code != http.StatusUnprocessableEntity || !strings.Contains(msg, "previous base_url") {
				t.Fatalf("stale equivalence proof kept across a %s change: status %d body %s", name, rec.Code, rec.Body.String())
			}
		})
	}

	// §F-§8: the embed roles and the model each of them resolves to belong to
	// the proven identity as well. RED with the host/protocol/embed-model
	// comparison alone: all four reach the api_key_ref gate instead.
	bpBoth := backends.NewPool(nil, nil)
	both := tenantRow("0190-proven-both", true)
	both.Roles = []string{backends.RoleEmbed, backends.RoleDreamEmbed}
	bpBoth.SeedSnapshotForTest([]backends.Backend{tenantRow("0190-proven", true), both})
	for name, c := range map[string]struct {
		id     string
		change map[string]any
	}{
		"AddDreamEmbedRole": {"0190-proven", map[string]any{"roles": []string{"embed", "dream-embed"}}},
		"AddDreamEmbedRoleAndModel": {"0190-proven", map[string]any{
			"roles": []string{"embed", "dream-embed"}, "model_map": map[string]any{"default": "m", "dream-embed": "other-model"},
		}},
		"DreamEmbedModel": {"0190-proven-both", map[string]any{"model_map": map[string]any{"default": "m", "dream-embed": "other-model"}}},
		"DropEmbedRole":   {"0190-proven-both", map[string]any{"roles": []string{"dream-embed"}}},
	} {
		t.Run("Update_TenantAdmin_KeepFlag_"+name+"_422", func(t *testing.T) {
			req := update(c.id)
			data := req["data"].(map[string]any)
			for k, v := range c.change {
				data[k] = v
			}
			rec := manageReqWithPool(t, tenantAdminScopedAR("tenant-a"), bpBoth, req)
			if msg := fieldErrorsOf(t, rec)["metadata"]; rec.Code != http.StatusUnprocessableEntity || !strings.Contains(msg, "embed roles") {
				t.Fatalf("stale equivalence proof kept across a %s change: status %d body %s", name, rec.Code, rec.Body.String())
			}
		})
	}
	// Everything outside the embed identity stays the tenant-admin's to change:
	// a chat role or a model for a role the row does not embed under.
	for name, change := range map[string]map[string]any{
		"AddChatRole":             {"roles": []string{"embed", "chat"}},
		"ModelForAbsentEmbedRole": {"model_map": map[string]any{"default": "m", "dream-embed": "other-model"}},
	} {
		t.Run("Update_TenantAdmin_KeepFlag_"+name+"_PassesClaim", func(t *testing.T) {
			req := update("0190-proven")
			data := req["data"].(map[string]any)
			for k, v := range change {
				data[k] = v
			}
			rec := manageReqWithPool(t, tenantAdminScopedAR("tenant-a"), bpBoth, req)
			fields := fieldErrorsOf(t, rec)
			if rec.Code != http.StatusUnprocessableEntity || fields["api_key_ref"] == "" || fields["metadata"] != "" {
				t.Fatalf("a change outside the embed identity was rejected: status %d body %s", rec.Code, rec.Body.String())
			}
		})
	}

	t.Run("Update_ServerAdmin_KeepFlag_ChangeBaseURL_PassesClaim", func(t *testing.T) {
		req := update("0190-proven")
		req["data"].(map[string]any)["base_url"] = "https://other-embed.example.com"
		rec := manageReqWithPool(t, adminAR(), bp, req)
		fields := fieldErrorsOf(t, rec)
		if rec.Code != http.StatusUnprocessableEntity || fields["api_key_ref"] == "" || fields["metadata"] != "" {
			t.Fatalf("server-admin update did not pass the claim check: status %d body %s", rec.Code, rec.Body.String())
		}
	})
}

// TestBackendForeignLoadProbeServerAdminOnly (W06-8): the marker that turns
// the /metrics foreign-load probe on is a server-admin observation of a
// '_global' row. On the one write path both tiers share (POST /api/manage
// backend-create) a tenant-admin's row — pinned to its home scope — and a
// server-admin's tenant-scoped row both answer 422 on
// metadata.foreign_load_probe; an unknown probe kind does too.
func TestBackendForeignLoadProbeServerAdminOnly(t *testing.T) {
	data := func(probe any) map[string]any {
		return map[string]any{
			"name": "gpu", "base_url": "https://gpu.example.com",
			"roles": []string{"synthesis"}, "model_map": map[string]any{"default": "m"},
			"metadata": map[string]any{"foreign_load_probe": probe},
		}
	}
	tenantScoped := data("sglang")
	tenantScoped["scope"] = "acme"
	cases := []struct {
		name string
		ar   *auth.AuthResult
		data map[string]any
	}{
		{"tenant-admin row", tenantAdminScopedAR("tenant-a"), data("sglang")},
		{"server-admin tenant-scoped row", adminAR(), tenantScoped},
		{"server-admin unknown probe kind", adminAR(), data("vllm")},
	}
	for _, c := range cases {
		rec := manageReqWithPool(t, c.ar, backends.NewPool(nil, nil), map[string]any{
			"action": "backend-create", "data": c.data,
		})
		if rec.Code != http.StatusUnprocessableEntity || !backendFieldErrors(t, rec.Body.String(), "metadata.foreign_load_probe") {
			t.Errorf("%s: status %d, want 422 on metadata.foreign_load_probe (body %s)", c.name, rec.Code, rec.Body.String())
		}
	}
}
