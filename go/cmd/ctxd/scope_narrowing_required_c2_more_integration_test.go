//go:build integration

// Achse 02, cluster C-2: requiring narrowing takes a key's administration
// away — unnarrowed it answers nothing but whoami, and a narrowed request is
// never an administration request. On an OWNER key that is owner power:
// only an owner or a server-admin may switch it on there, and never on the
// last owner that can still administer the tenant.
//
//	go test -tags=integration -p 1 -count=1 -run '^TestC2' ./cmd/ctxd/
package main

import (
	"net/http"
	"testing"
)

// TestC2RequiredNarrowingOnAnOwnerKeyIsOwnerPower: a tenant-admin cannot
// switch the owner's key to required (403, like deactivating it); the owner
// cannot switch the tenant's last usable owner key to required (409); with a
// second owner it can, and then that second owner — the last one without the
// requirement — can neither step down nor revoke itself (409).
func TestC2RequiredNarrowingOnAnOwnerKeyIsOwnerPower(t *testing.T) {
	w := c2Setup(t)
	r := w.manage(t, c2AdminKey, map[string]any{"action": "tenant-create",
		"data": map[string]any{"slug": "c2own", "display_name": "C2 owner"}}).must(t, "tenant-create")
	owner, _ := r.body["owner_key"].(string)
	scope, _ := r.body["scope"].(string)
	if owner == "" || scope == "" {
		t.Fatalf("fixture tenant-create: %s", r.raw)
	}
	ownerID, _ := w.do(t, http.MethodGet, "/api/whoami", owner, nil, nil).must(t, "owner whoami").body["api_key_id"].(string)
	r = w.manage(t, owner, map[string]any{"action": "api-key-create", "data": map[string]any{"label": "c2own-admin", "home_scope": scope}}).must(t, "owner mints a key")
	adminKey, _ := r.body["api_key"].(string)
	adminID, _ := r.body["id"].(string)
	w.manage(t, owner, map[string]any{"action": "api-key-update", "data": map[string]any{"id": adminID, "tenant_role": "admin"}}).must(t, "owner makes it an admin")

	update := func(caller, id, narrowing string) c2Resp {
		t.Helper()
		return w.manage(t, caller, map[string]any{"action": "api-key-update", "data": map[string]any{"id": id, "scope_narrowing": narrowing}})
	}
	// Control: the owner guard refuses the admin's deactivation of the owner key.
	if r := w.manage(t, adminKey, map[string]any{"action": "api-key-update", "data": map[string]any{"id": ownerID, "active": false}}); r.status != http.StatusForbidden {
		t.Fatalf("fixture: the admin deactivates the owner key: HTTP %d %s, want 403", r.status, r.raw)
	}

	if r := update(adminKey, ownerID, "required"); r.status != http.StatusForbidden {
		t.Errorf("the admin switches the owner key to required: HTTP %d %s, want 403", r.status, r.raw)
	}
	if r := update(owner, ownerID, "required"); r.status != http.StatusConflict {
		t.Errorf("the owner switches the tenant's last owner key to required: HTTP %d %s, want 409", r.status, r.raw)
	}
	if got := w.scopeNarrowing(t, owner); got != "optional" {
		t.Fatalf("after the refusals the owner key reads %q, want optional", got)
	}

	// A second owner: now the first may require narrowing ...
	w.manage(t, owner, map[string]any{"action": "api-key-update", "data": map[string]any{"id": adminID, "tenant_role": "owner"}}).must(t, "owner makes the admin a second owner")
	update(owner, ownerID, "required").must(t, "the owner switches itself to required beside a second owner")
	// ... and the second, the last owner without the requirement, cannot step down.
	if r := w.manage(t, adminKey, map[string]any{"action": "api-key-update", "data": map[string]any{"id": adminID, "tenant_role": "member"}}); r.status != http.StatusConflict {
		t.Errorf("the last owner without the requirement steps down: HTTP %d %s, want 409", r.status, r.raw)
	}
	if r := update(adminKey, adminID, "required"); r.status != http.StatusConflict {
		t.Errorf("the last owner without the requirement switches itself to required: HTTP %d %s, want 409", r.status, r.raw)
	}
	if r := w.manage(t, adminKey, map[string]any{"action": "api-key-delete", "data": map[string]any{"id": adminID}}); r.status != http.StatusConflict {
		t.Errorf("the last owner without the requirement revokes itself: HTTP %d %s, want 409", r.status, r.raw)
	}
	// The way back stays open to it.
	update(adminKey, ownerID, "optional").must(t, "the second owner lifts the first owner's requirement")
}
