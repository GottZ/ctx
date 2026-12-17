//go:build integration

// `manage call-archive-clear` (#677) through the dispatch table: the purge's
// reader rule (a tenant-admin reaches its own tenant and the scopes it owns;
// another tenant's tenant or scope answers like an unknown one), the rows it
// deletes, and what stays. The rows are inserted with the writer's shape —
// the recorder's own tests write them through the tap.
//
//	go test -tags=integration ./internal/handler/ -run TestCallArchiveClear -count=1 -v
package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/GottZ/ctx/internal/auth"
	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

func TestCallArchiveClear(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	h := NewManageHandler(pool, nil, nil, nil, nil, nil, nil, nil)
	tenant := func(slug string, scopes ...string) string {
		tn, err := store.CreateTenant(ctx, pool, slug, slug)
		if err != nil {
			t.Fatal(err)
		}
		for _, sc := range scopes {
			if _, err := store.AssignTenantScope(ctx, pool, tn.ID, sc, nil); err != nil {
				t.Fatal(err)
			}
		}
		return tn.ID
	}
	tA := tenant("cac-a", "cac-a1", "cac-a2")
	tB := tenant("cac-b", "cac-b1")
	row := func(scopes ...string) {
		t.Helper()
		if _, err := pool.Exec(ctx, `INSERT INTO context_call_archive (call_id, pipeline, scopes, stored_bytes) VALUES (uuidv7(), 'guard-verdict', $1::text[], 0)`, scopes); err != nil {
			t.Fatal(err)
		}
	}
	count := func(where string) int {
		t.Helper()
		var n int
		if err := pool.QueryRow(ctx, `SELECT count(*)::int FROM context_call_archive WHERE `+where).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	adminA := &auth.AuthResult{IsValid: true, ApiKeyID: "00000000-0000-0000-0000-00000000c0a1", HomeScope: "cac-a1", TenantID: tA, TenantRole: auth.RoleAdmin}
	memberA := &auth.AuthResult{IsValid: true, ApiKeyID: "00000000-0000-0000-0000-00000000c0a1", HomeScope: "cac-a1", TenantID: tA, TenantRole: auth.RoleMember}
	server := &auth.AuthResult{IsValid: true, IsAdmin: true, HomeScope: "_global"}
	call := func(ar *auth.AuthResult, data any) (int, string, map[string]any) {
		t.Helper()
		raw, _ := json.Marshal(map[string]any{"action": "call-archive-clear", "data": data})
		r := httptest.NewRequest(http.MethodPost, "/api/manage", bytes.NewReader(raw))
		r = r.WithContext(context.WithValue(r.Context(), authResultKey, ar))
		rec := httptest.NewRecorder()
		h.HandleManage(rec, r)
		var body map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &body)
		return rec.Code, rec.Body.String(), body
	}

	row("cac-a1")
	row("cac-a2")
	row("cac-b1")
	row("cac-a1", "cac-b1") // a call that showed blocks of both tenants

	if code, raw, _ := call(memberA, map[string]any{"tenant_id": tA}); code != http.StatusForbidden {
		t.Errorf("member: %d %s, want 403", code, raw)
	}
	for _, data := range []map[string]any{{}, {"tenant_id": tA, "scope": "cac-a1"}, {"scope": "cac-a1", "tag": "x"}} {
		if code, raw, _ := call(adminA, data); code != http.StatusBadRequest {
			t.Errorf("%v: %d %s, want 400", data, code, raw)
		}
	}
	c1, b1, _ := call(adminA, map[string]any{"scope": "cac-b1"})
	c2, b2, _ := call(adminA, map[string]any{"scope": "cac-never"})
	if c1 != http.StatusNotFound || c1 != c2 || b1 != b2 {
		t.Errorf("foreign scope %d %s, unknown scope %d %s — want one identical 404", c1, b1, c2, b2)
	}
	c3, b3, _ := call(adminA, map[string]any{"tenant_id": tB})
	c4, b4, _ := call(adminA, map[string]any{"tenant_id": "019f0000-0000-7000-8000-00000000dead"})
	if c3 != http.StatusNotFound || c3 != c4 || b3 != b4 {
		t.Errorf("foreign tenant %d %s, unknown tenant %d %s — want one identical 404", c3, b3, c4, b4)
	}
	if n := count(`true`); n != 4 {
		t.Fatalf("a refused call deleted rows: %d left of 4", n)
	}

	// The tenant-admin empties its tenant: its rows and the mixed row go,
	// B's own row stays.
	code, raw, body := call(adminA, map[string]any{"tenant_id": tA})
	if code != http.StatusOK || body["deleted"] != float64(3) {
		t.Fatalf("own tenant: %d %s, want 200 with deleted 3", code, raw)
	}
	if count(`scopes && ARRAY['cac-a1','cac-a2']`) != 0 || count(`scopes = ARRAY['cac-b1']`) != 1 {
		t.Errorf("after the tenant's clear: %d rows of A, %d of B alone", count(`scopes && ARRAY['cac-a1','cac-a2']`), count(`scopes = ARRAY['cac-b1']`))
	}
	// The server-admin reaches any scope.
	if code, raw, body := call(server, map[string]any{"scope": "cac-b1"}); code != http.StatusOK || body["deleted"] != float64(1) {
		t.Fatalf("server-admin scope: %d %s, want 200 with deleted 1", code, raw)
	}
	if n := count(`true`); n != 0 {
		t.Errorf("%d rows left", n)
	}
}
