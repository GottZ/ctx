//go:build integration

// Issue #750, after #762: the _global value is a lower bound for
// pool.llm_audit_min_sensitivity, pool.default_query_sensitivity and
// pool.default_block_sensitivity, as for the scope floor. A tenant row on one
// of them replaced the _global value — the operator's row, or the default
// when there is none — in every generation built with it; a valid tenant row
// shadowed an unreadable _global row, which was then neither read nor
// refused (B6 of the check of #762).
//
// Fixture: lbSetup. The operator writes at _global as a server admin, the
// tenant admins at their home scopes, all through PUT /api/settings; a value
// below the current effective one with the confirm flag the guard asks for.
// A broken row is broken by SQL afterwards. The configurations are lbStore's
// (the environment plus the _global rows, settings.Reload, and the production
// tenant overlay).
//
// RED before the change (a01ba0a9): request_generation (every key, every
// home), query_text_on_the_wire (the public-only embed backend embeds the
// query text), block_default_on_the_wire (the block is stored public),
// settings_api (the answer's value and warning), unreadable_global_beside_a
// _tenant_row. The regression pin put_unreadable_beside_the_operator_row
// passes before and after.
//
//	go test -tags=integration ./internal/handler/ -run TestGlobalValueIsALowerBoundForTheSensitivityKeys -count=1 -v
package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/GottZ/ctx/internal/auth"
	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/config"
	"github.com/GottZ/ctx/internal/settings"
	"github.com/GottZ/ctx/internal/store"
)

const (
	gvAuditKey = "pool.llm_audit_min_sensitivity"
	gvQueryKey = "pool.default_query_sensitivity"
	gvBlockKey = "pool.default_block_sensitivity"
)

// gvPut writes key = value as ar through PUT /api/settings, with the confirm
// flag when confirm is set, and returns the answer.
func gvPut(t *testing.T, f *tfrFixture, ar *auth.AuthResult, key, value string, confirm bool) *httptest.ResponseRecorder {
	t.Helper()
	body := map[string]any{"value": value}
	if confirm {
		body["confirm_sensitivity_downgrade"] = true
	}
	raw, _ := json.Marshal(body)
	return f.api.as(ar).do(t, http.MethodPut, "/api/settings/"+key, string(raw))
}

// gvMustPut is gvPut that has to answer 200.
func gvMustPut(t *testing.T, f *tfrFixture, ar *auth.AuthResult, key, value string, confirm bool) {
	t.Helper()
	if rec := gvPut(t, f, ar, key, value, confirm); rec.Code != http.StatusOK {
		t.Fatalf("PUT %s = %s as %s: status %d, body %s", key, value, ar.HomeScope, rec.Code, rec.Body.String())
	}
}

// gvOperator writes the operator's values: the audit floor personal, the
// block default internal (below its default credentials); no row on the
// query default (its default, personal, is the _global value).
func gvOperator(t *testing.T, f *tfrFixture) {
	t.Helper()
	gvMustPut(t, f, operatorAR(), gvAuditKey, "personal", false)
	gvMustPut(t, f, operatorAR(), gvBlockKey, "internal", true)
}

// gvTenantLower writes, as ar, a value below the operator's on each key.
func gvTenantLower(t *testing.T, f *tfrFixture, ar *auth.AuthResult) {
	t.Helper()
	gvMustPut(t, f, ar, gvAuditKey, "internal", true)
	gvMustPut(t, f, ar, gvQueryKey, "public", true)
	gvMustPut(t, f, ar, gvBlockKey, "public", true)
}

func TestGlobalValueIsALowerBoundForTheSensitivityKeys(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}

	// Every reader of a generation reads the bound: the request generation of
	// a key whose home holds a row below the operator's value (the
	// configuration scope, another scope of the tenant, a scope of the
	// default tenant).
	t.Run("request_generation", func(t *testing.T) {
		f := lbSetup(t)
		gvOperator(t, f)
		firstAdmin := f.key(t, "tfr-admin-a", tfrFirst, nil, f.tenant, auth.RoleAdmin)
		for _, ar := range []*auth.AuthResult{firstAdmin, f.admin, f.defAdm} {
			gvTenantLower(t, f, ar)
		}
		cs := lbStore(t, f, true)
		for _, r := range []struct {
			name string
			ar   *auth.AuthResult
		}{
			{"home_at_the_configuration_scope", firstAdmin},
			{"home_at_another_scope", f.admin},
			{"default_tenant_home", f.defAdm},
		} {
			p := cs.SnapshotForRequest(context.WithValue(context.Background(), authResultKey, r.ar)).Pool
			if p.LLMAuditMinSensitivity != backends.SensPersonal || p.DefaultQuerySensitivity != backends.SensPersonal ||
				p.DefaultBlockSensitivity != backends.SensInternal {
				t.Errorf("%s: audit %s, query %s, block %s; want personal, personal, internal (the _global values)",
					r.name, p.LLMAuditMinSensitivity, p.DefaultQuerySensitivity, p.DefaultBlockSensitivity)
			}
		}
	})

	// The query text on the wire: a key without an explicit sensitivity on a
	// query, two embed backends, a public-only one of the higher priority and
	// one that takes personal. The tenant's public is below the default personal.
	t.Run("query_text_on_the_wire", func(t *testing.T) {
		f, pub, nc := lbSetup(t), ownfNewRecorder(t), ownfNewRecorder(t)
		firstAdmin := f.key(t, "tfr-admin-a", tfrFirst, nil, f.tenant, auth.RoleAdmin)
		gvMustPut(t, f, firstAdmin, gvQueryKey, "public", true)
		rows := []backends.Backend{
			{ID: "e1", Name: "gv-embed-public", Host: pub.srv.URL, Protocol: backends.ProtocolOllama,
				Model: "test-embed", Trust: backends.TrustPublic, Enabled: true, Priority: 2,
				Roles: []string{backends.RoleEmbed}},
			{ID: "e2", Name: "gv-embed-nocred", Host: nc.srv.URL, Protocol: backends.ProtocolOllama,
				Model: "test-embed", Trust: backends.TrustNoCredentials, Enabled: true, Priority: 1,
				Roles: []string{backends.RoleEmbed}},
			{ID: "t", Name: "gv-translate", Host: nc.srv.URL, Protocol: backends.ProtocolOllama,
				Model: "test-chat", Trust: backends.TrustFull, Enabled: true, Priority: 1,
				Roles: []string{backends.RoleTranslate}},
		}
		bpool := backends.NewPool(nil, nil)
		bpool.SeedSnapshotForTest(rows)
		h := NewQueryHandler(f.pool, lbStore(t, f, true), bpool, nil, f.reg, snapshotTestAdmitter(t))
		raw, _ := json.Marshal(map[string]any{"query": bw2GoldenQuery, "synthesize": false})
		keyCtx := context.WithValue(context.Background(), authResultKey, firstAdmin)
		req := httptest.NewRequest(http.MethodPost, "/api/query", strings.NewReader(string(raw))).WithContext(keyCtx)
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		h.HandleQuery(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("query: status %d, body %s", w.Code, w.Body.String())
		}
		if pub.received(bw2GoldenQuery) {
			t.Errorf("the public-only embed backend embedded the query text: the tenant's public is below the default personal")
		} else if !nc.received(bw2GoldenQuery) {
			t.Fatal("premise: the backend that takes personal did not embed the query text")
		}
	})

	// A block written without a sensitivity takes the block default: the
	// operator's internal holds against the tenant's public.
	t.Run("block_default_on_the_wire", func(t *testing.T) {
		f := lbSetup(t)
		gvOperator(t, f)
		firstAdmin := f.key(t, "tfr-admin-a", tfrFirst, nil, f.tenant, auth.RoleAdmin)
		gvTenantLower(t, f, firstAdmin)
		raw, _ := json.Marshal(map[string]any{"category": "test", "title": "gv block default", "content": "body of the gv block default", "scope": tfrFirst})
		keyCtx := context.WithValue(context.Background(), authResultKey, firstAdmin)
		req := httptest.NewRequest(http.MethodPost, "/api/store", strings.NewReader(string(raw))).WithContext(keyCtx)
		rec := httptest.NewRecorder()
		NewStoreHandler(f.pool, lbStore(t, f, true), f.reg).HandleStore(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("store: status %d, body %s", rec.Code, rec.Body.String())
		}
		var sens string
		if err := f.pool.QueryRow(context.Background(),
			`SELECT sensitivity FROM context_blocks WHERE title = 'gv block default'`).Scan(&sens); err != nil {
			t.Fatal(err)
		}
		if sens != string(backends.SensInternal) {
			t.Errorf("the block was stored %s, want internal (the operator's block default; the tenant's public is below it)", sens)
		}
	})

	// What the tenant admin sees, and the downgrade guard: a value below the
	// current effective one still needs the confirm flag; with it the row is
	// stored as written, the answer's value is the effective one and a
	// warning names the level that holds. No "lowered" warning: nothing was
	// lowered.
	t.Run("settings_api", func(t *testing.T) {
		f := lbSetup(t)
		gvOperator(t, f)
		if rec := gvPut(t, f, f.admin, gvAuditKey, "internal", false); rec.Code != http.StatusUnprocessableEntity ||
			!strings.Contains(rec.Body.String(), "confirm_sensitivity_downgrade") {
			t.Errorf("PUT below the effective value without confirm: status %d, body %s; want 422 asking for the confirm", rec.Code, rec.Body.String())
		}
		rec := gvPut(t, f, f.admin, gvAuditKey, "internal", true)
		var put struct {
			Value    string   `json:"value"`
			Source   string   `json:"source"`
			Warnings []string `json:"warnings"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &put); err != nil || rec.Code != http.StatusOK {
			t.Fatalf("PUT with confirm: status %d, body %s (%v)", rec.Code, rec.Body.String(), err)
		}
		if raw, _ := scopeRowValue(t, f.pool, gvAuditKey, tfrHome); raw != `"internal"` {
			t.Errorf("the row at %s holds %s, want the value as written", tfrHome, raw)
		}
		if put.Value != "personal" || put.Source != "tenant" {
			t.Errorf("PUT answers %q from %q, want the effective personal from tenant", put.Value, put.Source)
		}
		if !slicesContainsSubstring(put.Warnings, "stays personal") {
			t.Errorf("PUT warnings %q do not name the level that holds", put.Warnings)
		}
		if slicesContainsSubstring(put.Warnings, "lowered") {
			t.Errorf("PUT warnings %q say the default was lowered; the effective level stayed", put.Warnings)
		}
		// Control: at or above the operator's value, no warning.
		rec = gvPut(t, f, f.admin, gvAuditKey, "credentials", false)
		if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), "stays") {
			t.Errorf("PUT credentials: status %d, body %s; want 200 without the lower-bound warning", rec.Code, rec.Body.String())
		}
	})

	// Regression pin: beside the operator's readable row, a tenant value the
	// binary cannot read stays a 422 (every row of the key counts now, so the
	// candidate's source alone would read as "applied").
	t.Run("put_unreadable_beside_the_operator_row", func(t *testing.T) {
		f := lbSetup(t)
		gvOperator(t, f)
		for _, key := range []string{gvAuditKey, gvBlockKey} {
			if rec := gvPut(t, f, f.admin, key, "bogus", true); rec.Code != http.StatusUnprocessableEntity {
				t.Errorf("PUT %s = bogus as a tenant admin: status %d, body %s; want 422", key, rec.Code, rec.Body.String())
			}
		}
	})

	// B6: the operator's row cannot be read, the tenant's own row is valid.
	// The generation does not take the tenant's row alone: it records the
	// refusal, and the scalar keys hold credentials.
	t.Run("unreadable_global_beside_a_tenant_row", func(t *testing.T) {
		f := lbSetup(t)
		gvOperator(t, f)
		gvMustPut(t, f, operatorAR(), gvQueryKey, "personal", false)
		gvMustPut(t, f, f.admin, gvQueryKey, "internal", true)
		gvMustPut(t, f, f.admin, gvBlockKey, "internal", false)
		lbBreakRow(t, f, gvQueryKey, store.GlobalScope, `"bogus"`)
		lbBreakRow(t, f, gvBlockKey, store.GlobalScope, `{"x":1}`)
		cs := lbStore(t, f, true)
		snap := cs.SnapshotForRequest(context.WithValue(context.Background(), authResultKey, f.admin))
		for _, key := range []string{gvQueryKey, gvBlockKey} {
			got, _ := config.RenderValue(snap, key)
			if got != string(backends.SensCredentials) || !snap.RowRefused(key) {
				t.Errorf("%s = %v, refused %v; want credentials, true (the operator's row cannot be read)", key, got, snap.RowRefused(key))
			}
			if err := settings.RefusedRow(snap, tfrHome, key); err == nil {
				t.Errorf("%s: RefusedRow = nil, want the refusal", key)
			}
		}
	})
}
