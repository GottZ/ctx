//go:build integration

package handler

// Achse 02 C-3: keyset-provision creates scopes like scope-create does, so it
// closes the same window (GHSA 2026-10-31 §4): the accountant maps scope →
// tenant from its cached generation, and a scope it has not seen is ungated
// until the next TTL refresh. keyset-provision refreshes it; a key homed in a
// scope the set created is under the tenant's quota from its first call.
//
//	go test -tags=integration -p 1 -count=1 -run TestQuotaKeysetProvisionRefreshes ./internal/handler/

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/testdb"
)

func TestQuotaKeysetProvisionRefreshes(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()

	tenantID := be5SeedTenant(t, pool, "s4ks")
	be5SeedScope(t, pool, "s4ks:main", tenantID)
	if _, err := pool.Exec(ctx, `INSERT INTO context_tenant_quota (scope, daily_calls) VALUES ('s4ks:main', 0)`); err != nil {
		t.Fatalf("seed quota: %v", err)
	}
	acc := backends.NewQuotaAccountant(pool, time.Hour) // no TTL refresh inside the test
	if err := acc.RefreshNow(ctx); err != nil {
		t.Fatalf("refresh: %v", err)
	}
	h := NewManageHandler(pool, nil, nil, nil, nil, nil, acc, nil)

	rec := be5ScopeManageAs(t, h, be5TenantAdmin(tenantID), map[string]any{
		"action": "keyset-provision", "data": map[string]any{
			"scopes": []string{"members"},
			"keys": []map[string]any{{"label": "s4ks-members", "home_scope": "members", "allowed_scopes": []string{"main"},
				"write_scopes": []string{}, "scope_narrowing": "required"}},
		},
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("keyset-provision: status %d, body %s", rec.Code, rec.Body.String())
	}
	_, err := acc.Gate("s4ks:members", []backends.Backend{{ID: "x", Name: "local", Locality: "local"}})
	var qe *backends.ErrQuotaExceeded
	if err == nil || !errors.As(err, &qe) || qe.Reason != "daily_calls" {
		t.Fatalf("the set's new scope must be gated by the tenant's quota right after keyset-provision, Gate err=%v", err)
	}
}
