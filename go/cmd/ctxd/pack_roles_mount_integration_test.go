//go:build integration

// Mount probe: the PRODUCTION router serves the
// pack routes (/api/pack/import/{begin,window,finish}, /api/pack/remove) only
// behind Auth + RequireAdminOrTenantAdmin. A member key with a write right in
// the pack scope gets the exact RequireAdmin 403 body (no tier oracle); a
// tenant admin of the owning tenant and a server admin pass the route gate;
// a tenant admin of A with a cross-tenant write grant on B's scope is denied
// by the handler with the same answer as an unknown scope.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/GottZ/ctx/internal/auth"
	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/blocktype"
	"github.com/GottZ/ctx/internal/config"
	"github.com/GottZ/ctx/internal/dispatch"
	"github.com/GottZ/ctx/internal/events"
	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

func TestPackRoutesRequireAdminOrTenantAdmin_Integration(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	pool := testdb.SetupTestDB(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	applyEnv(t, map[string]string{})
	cc, issues := loadFromEnv()
	if config.HasErrors(issues) {
		t.Fatalf("env fixture invalid: %v", issues)
	}
	cfgStore := config.NewStore(cc)
	backendPool := backends.NewPool(pool, nil)
	scheduler := events.NewScheduler(pool, cfgStore, backendPool, events.StartupConfig{})
	projectHub := events.NewProjectHub(ctx, pool, cfgStore)
	d := dispatch.New(nil, dispatch.DefaultSettings())
	t.Cleanup(d.Close)
	scheduler.SetDispatcher(d)

	const bootstrap = "aa1120261103000000000000000000000a0d17a0d17a0d17a0d17a0d17a0d17b"
	if created, _, err := store.BootstrapAdminKey(ctx, pool, bootstrap, "packroles-mount-admin"); err != nil || !created {
		t.Fatalf("bootstrap admin key: created=%v err=%v", created, err)
	}
	router := NewRouter(ctx, pool, cfgStore, scheduler, backendPool, blocktype.NewRegistry(), projectHub, d)

	do := func(method, path, key string, body any) (int, []byte, map[string]any) {
		t.Helper()
		var rd *bytes.Reader
		if body != nil {
			b, _ := json.Marshal(body)
			rd = bytes.NewReader(b)
		} else {
			rd = bytes.NewReader(nil)
		}
		req := httptest.NewRequest(method, path, rd)
		if key != "" {
			req.Header.Set("Authorization", "Bearer "+key)
		}
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		var out map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		return rec.Code, rec.Body.Bytes(), out
	}

	mint := func(label, home, tenantID, role string, allowed, write []string) string {
		t.Helper()
		_, plain, err := store.MintKeyWithQuota(ctx, pool, label, home, allowed, write,
			tenantID, role, auth.ScopeNarrowingOptional, nil, store.AuditStamp{})
		if err != nil {
			t.Fatalf("mint %s: %v", label, err)
		}
		return plain
	}

	var tenantA, tenantB string
	if err := pool.QueryRow(ctx,
		`INSERT INTO context_tenants (slug, display_name) VALUES ('prolesa', 'Pack Roles A') RETURNING id::text`).Scan(&tenantA); err != nil {
		t.Fatalf("seed tenant A: %v", err)
	}
	if err := pool.QueryRow(ctx,
		`INSERT INTO context_tenants (slug, display_name) VALUES ('prolesb', 'Pack Roles B') RETURNING id::text`).Scan(&tenantB); err != nil {
		t.Fatalf("seed tenant B: %v", err)
	}
	scopeA := "prolesa:pack-alpha"
	scopeB := "prolesb:pack-bravo"
	unknownScope := "prolesb:pack-unknown"
	for _, s := range []struct{ scope, tenant string }{{scopeA, tenantA}, {scopeB, tenantB}} {
		if _, err := pool.Exec(ctx,
			`INSERT INTO context_tenant_scopes (scope, tenant_id) VALUES ($1, $2::uuid)`, s.scope, s.tenant); err != nil {
			t.Fatalf("seed scope %s: %v", s.scope, err)
		}
	}

	memberKey := mint("packroles-member", scopeA, tenantA, "member", nil, nil)
	adminA := mint("packroles-admin-a", scopeA, tenantA, "admin", nil, nil)
	adminAOnB := mint("packroles-admin-a-on-b", scopeA, tenantA, "admin",
		[]string{scopeB, unknownScope}, []string{scopeB, unknownScope})
	serverAdmin := mint("packroles-server-admin", scopeA, tenantA, "admin", []string{scopeB}, []string{scopeB})
	if _, err := pool.Exec(ctx, `UPDATE context_api_keys SET is_admin = true WHERE label = $1`, "packroles-server-admin"); err != nil {
		t.Fatalf("promote server admin: %v", err)
	}

	// The reference body of RequireAdmin: the member's /api/events answer.
	evStatus, adminBody, evResp := do(http.MethodGet, "/api/events", memberKey, nil)
	if evStatus != http.StatusForbidden {
		t.Fatalf("GET /api/events as member: status %d resp %v, want 403", evStatus, evResp)
	}

	packRoutes := []struct {
		path string
		body map[string]any
	}{
		{"/api/pack/import/begin", map[string]any{}},
		{"/api/pack/import/window", map[string]any{}},
		{"/api/pack/import/finish", map[string]any{}},
		{"/api/pack/remove", map[string]any{"scope": scopeA, "pack_uuid": "11111111-1111-4111-8111-111111111111", "dry_run": true}},
	}
	for _, rt := range packRoutes {
		status, raw, resp := do(http.MethodPost, rt.path, memberKey, rt.body)
		if status != http.StatusForbidden {
			t.Errorf("POST %s as member: status %d, want 403 (resp %v)", rt.path, status, resp)
			continue
		}
		if string(raw) != string(adminBody) {
			t.Errorf("POST %s as member: body %s, want the RequireAdmin body %s", rt.path, raw, adminBody)
		}
	}

	const uuid = "11111111-1111-4111-8111-111111111111"
	// Own tenant admin passes the gate and the handler's tenant check.
	if status, _, resp := do(http.MethodPost, "/api/pack/remove", adminA, map[string]any{
		"scope": scopeA, "pack_uuid": uuid, "dry_run": true,
	}); status != http.StatusOK {
		t.Fatalf("tenant admin A on own scope: status %d resp %v, want 200", status, resp)
	}

	// Cross-tenant grant on B must answer exactly like an unknown scope.
	stForeign, rawForeign, respForeign := do(http.MethodPost, "/api/pack/remove", adminAOnB, map[string]any{
		"scope": scopeB, "pack_uuid": uuid, "dry_run": true,
	})
	stUnknown, rawUnknown, respUnknown := do(http.MethodPost, "/api/pack/remove", adminAOnB, map[string]any{
		"scope": unknownScope, "pack_uuid": uuid, "dry_run": true,
	})
	if stForeign != http.StatusForbidden || stUnknown != http.StatusForbidden ||
		respForeign["code"] != "scope_denied" || respUnknown["code"] != "scope_denied" {
		t.Fatalf("cross-tenant remove: foreign=%d/%v unknown=%d/%v, want identical 403 scope_denied",
			stForeign, respForeign, stUnknown, respUnknown)
	}
	if string(rawForeign) != string(rawUnknown) {
		t.Fatalf("cross-tenant remove body differs from unknown: foreign=%s unknown=%s", rawForeign, rawUnknown)
	}

	// Server admin passes the route gate and the handler's tenant check.
	if status, _, resp := do(http.MethodPost, "/api/pack/remove", serverAdmin, map[string]any{
		"scope": scopeB, "pack_uuid": uuid, "dry_run": true,
	}); status != http.StatusOK {
		t.Fatalf("server admin on B's scope: status %d resp %v, want 200", status, resp)
	}
}
