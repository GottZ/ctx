//go:build integration

// Issue #593: a tenant whose delete has begun takes nothing new over the
// manage surfaces. A re-run of project-provision (`ctx project init`)
// answered 200 with the project the delete prunes, api-key-create and
// model-consumer-create minted a key and a consumer the delete then stopped
// on (RESTRICT, 23001); now each answers 409 with the offboarding text, as
// scope-create and a project create do.
package handler

import (
	"context"
	"net/http"
	"testing"

	"github.com/GottZ/ctx/internal/testdb"
)

func TestOffboardingTenantTakesNothingNewOverManage(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	admin, _ := kaServerAdmin(ctx, t, pool)
	h := mcHandler(t, pool, false, false)

	const identity = "manual:offmanage"
	status, resp := kaManage(t, h, admin, "593-provision", map[string]any{
		"action": "project-provision", "data": map[string]any{"identity": identity},
	})
	tenant, _ := resp["tenant"].(map[string]any)
	tid, _ := tenant["id"].(string)
	scope, _ := resp["scope"].(string)
	if status != http.StatusOK || tid == "" || scope == "" {
		t.Fatalf("project-provision: status %d resp %v", status, resp)
	}

	// A delete that stops at its key step leaves the tenant offboarding with
	// its scopes and keys (the fault of TestTenantDeleteFailureNamesTheStateAndTheWay).
	for _, q := range []string{
		`CREATE FUNCTION i593_refuse_key_delete() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'i593 probe fault'; END $$`,
		`CREATE TRIGGER i593_refuse_key_delete BEFORE DELETE ON context_api_keys FOR EACH ROW EXECUTE FUNCTION i593_refuse_key_delete()`,
	} {
		if _, err := pool.Exec(ctx, q); err != nil {
			t.Fatalf("fault fixture: %v", err)
		}
	}
	if status, resp := kaManage(t, h, admin, "593-delete", map[string]any{"action": "tenant-delete", "id": tid}); status != http.StatusInternalServerError {
		t.Fatalf("tenant-delete with the fault: status %d resp %v, want 500", status, resp)
	}
	var state string
	if err := pool.QueryRow(ctx, `SELECT status FROM context_tenants WHERE id = $1::uuid`, tid).Scan(&state); err != nil || state != "offboarding" {
		t.Fatalf("tenant after the stopped delete: %q %v, want offboarding", state, err)
	}

	check := func(name string, status int, resp map[string]any) {
		t.Helper()
		if msg, _ := resp["error"].(string); status != http.StatusConflict || msg != tenantOffboardingMsg {
			t.Errorf("%s for a tenant being deleted: %d %v, want 409 %q", name, status, resp, tenantOffboardingMsg)
		}
	}
	status, resp = kaManage(t, h, admin, "593-reprovision", map[string]any{
		"action": "project-provision", "data": map[string]any{"identity": identity},
	})
	check("project-provision re-run", status, resp)
	status, resp = kaManage(t, h, admin, "593-key", map[string]any{
		"action": "api-key-create", "data": map[string]any{"label": "593 late key", "home_scope": scope, "tenant_id": tid},
	})
	check("api-key-create", status, resp)
	status, _, resp = mcCall(t, h, admin, "model-consumer-create", map[string]any{"label": "593 late consumer", "tenant_id": tid})
	check("model-consumer-create", status, resp)
}
