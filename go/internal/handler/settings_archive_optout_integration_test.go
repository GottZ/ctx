//go:build integration

// The call archive's switches (#677): a tenant-admin can switch its
// tenant's recording off (archive.opt_out = true) and back on only while
// the server-admin's _global value is off as well; it can never switch on
// what the server-admin did not — archive.record and archive.tenants are
// global-only.
//
//	go test -tags=integration ./internal/handler/ -run TestSettingsArchiveOptOut -count=1 -v
package handler

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/GottZ/ctx/internal/auth"
	"github.com/GottZ/ctx/internal/config"
	"github.com/GottZ/ctx/internal/sealbox"
	"github.com/GottZ/ctx/internal/settings"
	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

func TestSettingsArchiveOptOut_Integration(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	pool := testdb.SetupTestDB(t)
	for _, v := range config.EnvVars() {
		t.Setenv(v, "")
	}
	t.Setenv(settings.EnvDisable, "")
	t.Setenv("CONTEXT_DB_PASSWORD", "test-password")
	t.Setenv(sealbox.EnvKey, freshMasterKey(t))
	t.Setenv(sealbox.EnvKeyPrev, "")
	api := newTenantAPI(t, pool)
	// as() rebinds the one API value: each call names its caller.
	ta, op := tenantAdmin("tenanta"), operatorAR()
	put := func(who *auth.AuthResult, key, body string, want int) {
		t.Helper()
		if rec := api.as(who).do(t, http.MethodPut, "/api/settings/"+key, body); rec.Code != want {
			t.Errorf("PUT %s %s = %d body=%s, want %d", key, body, rec.Code, rec.Body.String(), want)
		}
	}

	// Switching on is the server-admin's: both keys are global-only.
	put(ta, "archive.record", `{"value":true}`, http.StatusUnprocessableEntity)
	put(ta, "archive.tenants", `{"value":"`+store.DefaultTenantID+`"}`, http.StatusUnprocessableEntity)
	put(op, "archive.tenants", `{"value":"default"}`, http.StatusUnprocessableEntity) // V78: ids only

	// Off and back on, while the server-admin's value is off.
	put(ta, "archive.opt_out", `{"value":true}`, http.StatusOK)
	if v, ok := scopeRowValue(t, pool, "archive.opt_out", "tenanta"); !ok || v != "true" {
		t.Fatalf("tenant row %q ok=%v, want true", v, ok)
	}
	put(ta, "archive.opt_out", `{"value":false}`, http.StatusOK)

	// The server-admin switches every tenant off: the tenant cannot undo it.
	put(op, "archive.opt_out", `{"value":true}`, http.StatusOK)
	put(ta, "archive.opt_out", `{"value":false}`, http.StatusForbidden)
	if v, _ := scopeRowValue(t, pool, "archive.opt_out", "tenanta"); v != "false" {
		t.Errorf("the refused write changed the tenant row to %q", v)
	}
	put(ta, "archive.opt_out", `{"value":true}`, http.StatusOK)
	// The server-admin itself may.
	put(op, "archive.opt_out", `{"value":false}`, http.StatusOK)
	put(ta, "archive.opt_out", `{"value":false}`, http.StatusOK)

	// archive.tenants names every recording tenant (#698 point 18): a
	// tenant-admin reads its own id there, or nothing, on both read routes;
	// the server-admin reads the list.
	const listed, other, unlisted = "019f0000-0000-7000-8000-0000000000a1", "019f0000-0000-7000-8000-0000000000b2", "019f0000-0000-7000-8000-0000000000c3"
	put(op, "archive.tenants", `{"value":"`+other+`, `+listed+`"}`, http.StatusOK)
	in, out := tenantAdmin("tenanta"), tenantAdmin("tenanta")
	in.TenantID, out.TenantID = listed, unlisted
	for _, c := range []struct {
		name string
		who  *auth.AuthResult
		want string
	}{{"the server-admin", op, other + ", " + listed}, {"a listed tenant's admin", in, listed}, {"another tenant's admin", out, ""}} {
		var one struct {
			Setting struct{ Value any } `json:"setting"`
		}
		var all struct {
			Settings []struct {
				Key   string
				Value any
			} `json:"settings"`
		}
		for path, into := range map[string]any{"/api/settings/archive.tenants": &one, "/api/settings": &all} {
			rec := api.as(c.who).do(t, http.MethodGet, path, "")
			if rec.Code != http.StatusOK {
				t.Fatalf("GET %s as %s: %d %s", path, c.name, rec.Code, rec.Body.String())
			}
			if c.who != op && strings.Contains(rec.Body.String(), other) {
				t.Errorf("GET %s as %s names another tenant", path, c.name)
			}
			if err := json.Unmarshal(rec.Body.Bytes(), into); err != nil {
				t.Fatal(err)
			}
		}
		if one.Setting.Value != c.want {
			t.Errorf("%s reads %v, want %q", c.name, one.Setting.Value, c.want)
		}
		for _, s := range all.Settings {
			if s.Key == "archive.tenants" && s.Value != c.want {
				t.Errorf("%s reads %v in the list, want %q", c.name, s.Value, c.want)
			}
		}
	}
}
