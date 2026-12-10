//go:build integration

// Issue #593 (review of #611): api-key-create and model-consumer-create locked
// the tenant row without reading its status. A key or a consumer created for a
// tenant whose delete had passed its key step stayed, and the delete stopped
// at the tenant row — "violates RESTRICT setting of foreign key constraint
// context_api_keys_tenant_id_fkey (SQLSTATE 23001)" — leaving the tenant
// offboarding until a second delete. Both are refused now, and so is the
// reactivation of a consumer, like keyset-provision refuses already.
//
//	go test -tags=integration ./internal/store/ -run 'Test(KeyMintAndConsumerCreate|ConsumerReactivation)Refuse' -count=1 -v
package store_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/GottZ/ctx/internal/auth"
	"github.com/GottZ/ctx/internal/store"
)

func offboardingCount(t *testing.T, f *p547Fixture, sql string, args ...any) int {
	t.Helper()
	var n int
	if err := f.pool.QueryRow(context.Background(), sql, args...).Scan(&n); err != nil {
		t.Fatalf("count %q: %v", sql, err)
	}
	return n
}

// The delete stands after its key step, its passes and sweeps, right before
// its project drain.
func TestKeyMintAndConsumerCreateRefuseATenantWhoseDeleteHasBegun(t *testing.T) {
	f := newP547Fixture(t)
	ctx := context.Background()
	tenantID, scopes, _ := pruneWritersTenant(t, f, "offkeys", 1)

	h := newPruneHold(func(sql string) bool {
		return strings.Contains(sql, "DELETE FROM context_projects WHERE tenant_id")
	})
	done := make(chan error, 1)
	go func() { done <- store.PruneTenant(ctx, pruneHoldPool(t, f.dsn, h), tenantID, store.AuditStamp{}) }()
	waitPruneHeld(t, h, done)

	_, _, kerr := store.MintKeyWithQuota(ctx, f.pool, "offkeys late", scopes[0], nil, nil, tenantID, "member",
		auth.ScopeNarrowingOptional, nil, store.AuditStamp{})
	_, _, _, cerr := store.CreateConsumerWithKey(ctx, f.pool, store.ModelConsumerSpec{TenantID: tenantID, Label: "offkeys late"},
		nil, store.AuditStamp{})
	close(h.release)
	if !errors.Is(kerr, store.ErrTenantOffboarding) {
		t.Errorf("key mint during the delete: %v, want ErrTenantOffboarding", kerr)
	}
	if !errors.Is(cerr, store.ErrTenantOffboarding) {
		t.Errorf("consumer create during the delete: %v, want ErrTenantOffboarding", cerr)
	}
	if perr := waitPruneEnd(t, done); perr != nil {
		t.Errorf("delete: %v, want it to end", perr)
	}
	tenants := offboardingCount(t, f, `SELECT count(*)::int FROM context_tenants WHERE id = $1::uuid`, tenantID)
	keys := offboardingCount(t, f, `SELECT count(*)::int FROM context_api_keys WHERE tenant_id = $1::uuid`, tenantID)
	consumers := offboardingCount(t, f, `SELECT count(*)::int FROM context_model_consumers WHERE tenant_id = $1::uuid`, tenantID)
	if tenants+keys+consumers != 0 {
		t.Errorf("after the delete: tenant rows %d, keys %d, consumers %d, want none", tenants, keys, consumers)
	}
}

// The delete stands at its key step, its mark committed: a deactivated
// consumer of the tenant is not reactivated.
func TestConsumerReactivationRefusesATenantWhoseDeleteHasBegun(t *testing.T) {
	f := newP547Fixture(t)
	ctx := context.Background()
	tenantID, _, _ := pruneWritersTenant(t, f, "offreact", 1)
	c, _, _, err := store.CreateConsumerWithKey(ctx, f.pool, store.ModelConsumerSpec{TenantID: tenantID, Label: "offreact idle"},
		nil, store.AuditStamp{})
	if err != nil {
		t.Fatalf("consumer: %v", err)
	}
	off, on := false, true
	admin := store.ModelAccess{ServerAdmin: true}
	if _, err := store.UpdateConsumer(ctx, f.pool, c.ID, admin, store.ModelConsumerPatch{Active: &off}, store.AuditStamp{}); err != nil {
		t.Fatalf("deactivate: %v", err)
	}

	h := keyStepHold()
	done := make(chan error, 1)
	go func() { done <- store.PruneTenant(ctx, pruneHoldPool(t, f.dsn, h), tenantID, store.AuditStamp{}) }()
	waitPruneHeld(t, h, done)

	_, rerr := store.UpdateConsumer(ctx, f.pool, c.ID, admin, store.ModelConsumerPatch{Active: &on}, store.AuditStamp{})
	close(h.release)
	if !errors.Is(rerr, store.ErrTenantOffboarding) {
		t.Errorf("reactivation during the delete: %v, want ErrTenantOffboarding", rerr)
	}
	if perr := waitPruneEnd(t, done); perr != nil {
		t.Errorf("delete: %v, want it to end", perr)
	}
}
