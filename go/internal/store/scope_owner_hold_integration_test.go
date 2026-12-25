//go:build integration

package store_test

import (
	"context"
	"errors"
	"testing"

	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

// TestHoldScopeTenantSaysWhy: a write into a scope of a tenant goes on while
// the tenant owns the scope and stays; else the error says which of the two
// ended (#597): the tenant is being deleted or is gone, or the scope left it.
func TestHoldScopeTenantSaysWhy(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	exec := func(stmt string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, stmt, args...); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
	var ids []string
	for _, slug := range []string{"hst-a", "hst-b"} {
		made, err := store.CreateTenant(ctx, pool, slug, slug)
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, made.ID)
	}
	const scope = "hst-a:one"
	exec(`INSERT INTO context_tenant_scopes (scope, tenant_id) VALUES ($1, $2::uuid)`, scope, ids[0])
	hold := func(when, tenant string, want error) {
		t.Helper()
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback(ctx) }()
		if err := store.HoldScopeTenant(ctx, tx, tenant, scope); !errors.Is(err, want) || (want == nil) != (err == nil) {
			t.Errorf("%s: %v, want %v", when, err, want)
		}
	}
	hold("the tenant owns the scope", ids[0], nil)
	hold("another tenant owns it", ids[1], store.ErrScopeLeftTenant)
	exec(`UPDATE context_tenants SET status = 'suspended' WHERE id = $1::uuid`, ids[1])
	hold("another tenant owns it, this one is suspended", ids[1], store.ErrScopeLeftTenant)
	exec(`UPDATE context_tenants SET status = 'offboarding' WHERE id = ANY($1::uuid[])`, ids)
	hold("the tenant is being deleted", ids[0], store.ErrTenantOffboarding)
	hold("the tenant is being deleted and its scope is gone", ids[1], store.ErrTenantOffboarding)
	hold("the tenant is gone", "00000000-0000-4000-8000-00000000dead", store.ErrTenantOffboarding)
}
