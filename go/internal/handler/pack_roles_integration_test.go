//go:build integration

// The pack routes are operator routes: a tenant
// admin of tenant A must never import, remove or purge a scope owned by tenant
// B, even when the key holds a cross-tenant write grant. The route middleware
// (RequireAdminOrTenantAdmin) admits the caller; the handler itself owns the
// tenant-scope rule (OwnerTenant == ar.TenantID, server admin excepted) and
// answers a foreign scope exactly like an unknown one — no oracle.
//
// The integration test drives the handlers directly (like the other pack
// suites); the route middleware and its exact 403 body are covered by
// TestPackRoutesRequireAdminOrTenantAdmin_Integration in cmd/ctxd.
package handler

import (
	"context"
	"reflect"
	"testing"

	"github.com/GottZ/ctx/internal/auth"
	"github.com/GottZ/ctx/internal/store"
)

func packRolesMintKey(t *testing.T, h *packHarness, label, home, tenantID, role string,
	allowed, write []string,
) (context.Context, string) {
	t.Helper()
	_, plain, err := store.MintKeyWithQuota(h.ctx, h.pool, label, home, allowed, write,
		tenantID, role, auth.ScopeNarrowingOptional, nil, store.AuditStamp{})
	if err != nil {
		t.Fatalf("mint key %s: %v", label, err)
	}
	ar, err := auth.Authenticate(h.ctx, h.pool, plain)
	if err != nil || !ar.IsValid {
		t.Fatalf("authenticate %s: %v", label, err)
	}
	return context.WithValue(h.ctx, authResultKey, ar), plain
}

func TestPackRoutesEnforceTenantScopeOwnership_Integration(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	h := newPackHarness(t)
	h.t = t

	var tenantA string
	if err := h.pool.QueryRow(h.ctx,
		`SELECT id::text FROM context_tenants WHERE slug = $1`, h.slug).Scan(&tenantA); err != nil {
		t.Fatalf("tenant A lookup: %v", err)
	}
	scopeA, adminA := h.scopeFor(t, "own")

	// Tenant B with its own pack scope, and a second, unregistered scope in the
	// same tenant-shaped namespace (the "unknown" probe).
	const slugB = "globex"
	var tenantB string
	if err := h.pool.QueryRow(h.ctx,
		`INSERT INTO context_tenants (slug, display_name) VALUES ($1::varchar(50), $2::varchar(100)) RETURNING id::text`,
		slugB, "Globex").Scan(&tenantB); err != nil {
		t.Fatalf("seed tenant B: %v", err)
	}
	scopeB := slugB + ":pack-bravo"
	if _, err := h.pool.Exec(h.ctx,
		`INSERT INTO context_tenant_scopes (scope, tenant_id) VALUES ($1, $2::uuid)`, scopeB, tenantB); err != nil {
		t.Fatalf("seed scope B: %v", err)
	}
	unknownScope := slugB + ":pack-unknown"

	// Tenant admin of B (own scope) and tenant admin of A who holds a
	// cross-tenant write grant for both B's scope and the unknown scope.
	adminB, _ := packRolesMintKey(t, h, "packroles-admin-b", scopeB, tenantB, "admin", nil, nil)
	adminAOnB, _ := packRolesMintKey(t, h, "packroles-admin-a-on-b", h.slug+":work", tenantA, "admin",
		[]string{scopeB, unknownScope}, []string{scopeB, unknownScope})
	_, serverAdminPlain := packRolesMintKey(t, h, "packroles-server-admin", h.slug+":work", tenantA, "admin",
		[]string{scopeB}, []string{scopeB})
	if _, err := h.pool.Exec(h.ctx, `UPDATE context_api_keys SET is_admin = true WHERE label = $1`, "packroles-server-admin"); err != nil {
		t.Fatalf("promote server admin: %v", err)
	}
	serverAdminAR, err := auth.Authenticate(h.ctx, h.pool, serverAdminPlain)
	if err != nil || !serverAdminAR.IsValid {
		t.Fatalf("authenticate server admin: %v", err)
	}
	serverAdmin := context.WithValue(h.ctx, authResultKey, serverAdminAR)

	p := makePack("bravo", 1, []pblock{{id: "b1", category: "reference", title: "Bravo One", body: "bravo body"}})
	entries := packEntries(p)

	// Server admin may begin a dry-run on B's scope.
	if code, resp := h.begin(serverAdmin, p.man, scopeB, "internal", true, nil); code != 200 {
		t.Fatalf("server-admin begin dry-run: code=%d resp=%v, want 200", code, resp)
	}

	// Cross-tenant begin (dry_run, so a bug leaves no row behind) must look
	// exactly like begin on an unknown scope: same status and same body.
	fCode, fResp := h.begin(adminAOnB, p.man, scopeB, "internal", true, nil)
	uCode, uResp := h.begin(adminAOnB, p.man, unknownScope, "internal", true, nil)
	if fCode != 422 || uCode != 422 || fResp["code"] != "mixed_scope" || uResp["code"] != "mixed_scope" {
		t.Fatalf("cross-tenant begin oracle: foreign=%d/%v unknown=%d/%v, want identical 422 mixed_scope", fCode, fResp, uCode, uResp)
	}
	if !reflect.DeepEqual(fResp, uResp) {
		t.Fatalf("cross-tenant begin body differs from unknown: foreign=%v unknown=%v", fResp, uResp)
	}

	// B's admin opens a real import; the foreign tenant admin must be denied
	// on window and finish with the same body as an unknown pack_uuid.
	code, begin := h.begin(adminB, p.man, scopeB, "internal", false, nil)
	if code != 200 {
		t.Fatalf("admin B begin: code=%d resp=%v", code, begin)
	}
	uuid, _ := begin["pack_uuid"].(string)
	if uuid == "" {
		t.Fatalf("begin answered no pack_uuid: %v", begin)
	}
	const unknownUUID = "00000000-0000-4000-8000-000000000000"

	wCode, wResp := h.window(adminAOnB, uuid, p.files, entries)
	wuCode, wuResp := h.window(adminAOnB, unknownUUID, p.files, entries)
	if wCode != 403 || wuCode != 403 || wResp["code"] != "scope_denied" || wuResp["code"] != "scope_denied" {
		t.Fatalf("cross-tenant window: foreign=%d/%v unknown=%d/%v, want identical 403 scope_denied", wCode, wResp, wuCode, wuResp)
	}
	if wResp["error"] != wuResp["error"] {
		t.Fatalf("cross-tenant window error oracle: %q vs %q", wResp["error"], wuResp["error"])
	}

	fnCode, fnResp := h.post(adminAOnB, "pack/import/finish", map[string]any{"pack_uuid": uuid})
	fnuCode, fnuResp := h.post(adminAOnB, "pack/import/finish", map[string]any{"pack_uuid": unknownUUID})
	if fnCode != 403 || fnuCode != 403 || fnResp["code"] != "scope_denied" || fnuResp["code"] != "scope_denied" {
		t.Fatalf("cross-tenant finish: foreign=%d/%v unknown=%d/%v, want identical 403 scope_denied", fnCode, fnResp, fnuCode, fnuResp)
	}
	if fnResp["error"] != fnuResp["error"] {
		t.Fatalf("cross-tenant finish error oracle: %q vs %q", fnResp["error"], fnuResp["error"])
	}

	// Remove: foreign scope and unknown scope must also answer identically.
	rCode, rResp := h.post(adminAOnB, "pack/remove", map[string]any{
		"scope": scopeB, "pack_uuid": uuid, "dry_run": true,
	})
	ruCode, ruResp := h.post(adminAOnB, "pack/remove", map[string]any{
		"scope": unknownScope, "pack_uuid": uuid, "dry_run": true,
	})
	if rCode != 403 || ruCode != 403 || rResp["code"] != "scope_denied" || ruResp["code"] != "scope_denied" {
		t.Fatalf("cross-tenant remove: foreign=%d/%v unknown=%d/%v, want identical 403 scope_denied", rCode, rResp, ruCode, ruResp)
	}
	if rResp["error"] != ruResp["error"] {
		t.Fatalf("cross-tenant remove error oracle: %q vs %q", rResp["error"], ruResp["error"])
	}

	// Own tenant admin and server admin are allowed on the route's operations.
	sCode, sWin := h.window(serverAdmin, uuid, p.files, entries)
	if sCode != 200 {
		t.Fatalf("server-admin window: code=%d resp=%v, want 200", sCode, sWin)
	}
	fCodeB, fFinB := h.post(adminB, "pack/import/finish", map[string]any{"pack_uuid": uuid})
	if fCodeB != 200 || fFinB["state"] != "complete" {
		t.Fatalf("admin B finish: code=%d resp=%v, want 200 complete", fCodeB, fFinB)
	}
	aCode, aRem := h.post(adminA, "pack/remove", map[string]any{
		"scope": scopeA, "pack_uuid": unknownUUID, "dry_run": true,
	})
	if aCode != 200 {
		t.Fatalf("admin A own-tenant remove dry-run: code=%d resp=%v, want 200", aCode, aRem)
	}
	srCode, srResp := h.post(serverAdmin, "pack/remove", map[string]any{
		"scope": scopeB, "pack_uuid": uuid, "dry_run": true,
	})
	if srCode != 200 {
		t.Fatalf("server-admin remove dry-run: code=%d resp=%v, want 200", srCode, srResp)
	}
}
