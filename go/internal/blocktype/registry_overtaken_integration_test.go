//go:build integration

package blocktype_test

import (
	"context"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/blocktype"
	"github.com/GottZ/ctx/internal/testdb"
)

// TestRegistryOvertakenTenantBuildOverRealRows_Integration: issue #754 on a
// real build. The tenant's set is built from its context_block_types rows;
// the build is held after it read them, a write raises the tenant's
// "reference" type to excluded, and its NOTIFY's dispatch twin invalidates
// the tenant. A read after the write must neither wait for the held build nor
// answer with what it read, and neither may any read after the build stored.
// Red on the base: the read joined the held build (single-flight keyed by the
// scope), and the build's set, stamped with a baseGen the invalidation never
// moved, answered every later read.
func TestRegistryOvertakenTenantBuildOverRealRows_Integration(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	reg := blocktype.NewRegistry()
	reg.Boot(ctx, pool)
	if reg.Health() != blocktype.HealthOK {
		t.Fatalf("registry boot degraded: %s", reg.Health())
	}
	const scope = "x754-tenant"
	setType := func(policy string) {
		t.Helper()
		if _, err := pool.Exec(ctx,
			`INSERT INTO context_block_types (name, scope, builtin, is_default, config)
			 VALUES ('reference', $1, false, false, jsonb_build_object('v', 1, 'retrieval', jsonb_build_object('policy', $2::text)))
			 ON CONFLICT (name, scope) DO UPDATE SET config = EXCLUDED.config`,
			scope, policy); err != nil {
			t.Fatalf("write tenant type: %v", err)
		}
	}
	visible := func(s *blocktype.Set) bool {
		for _, n := range s.VisibleTypes() {
			if n == "reference" {
				return true
			}
		}
		return false
	}

	setType("full-pass")
	enter, release := make(chan struct{}), make(chan struct{})
	t.Cleanup(blocktype.HoldTenantPublishForTest(scope, enter, release))

	first := make(chan *blocktype.Set, 1)
	go func() { first <- reg.SnapshotForTenant(ctx, scope) }()
	<-enter // the build read the rows
	setType("excluded")
	reg.InvalidateTenant(scope)

	later := make(chan *blocktype.Set, 1)
	go func() { later <- reg.SnapshotForTenant(ctx, scope) }()
	select {
	case got := <-later:
		if visible(got) {
			t.Error("read after the write: reference is still visible")
		}
		close(release)
	case <-time.After(5 * time.Second):
		close(release)
		got := <-later
		t.Errorf("read after the write waited for the held build (reference visible: %v)", visible(got))
	}
	if got := <-first; !visible(got) {
		t.Fatal("premise: the held build answers its caller with the rows it read (reference visible)")
	}
	for i := range 3 {
		if got := reg.SnapshotForTenant(ctx, scope); visible(got) {
			t.Fatalf("read %d after the held build stored: reference is visible (the overtaken build was served)", i+1)
		}
	}
}
