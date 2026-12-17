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
	"net/http"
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
}
