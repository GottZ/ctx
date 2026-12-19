//go:build integration

package events

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/config"
	"github.com/GottZ/ctx/internal/settings"
	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

// TestTenantFloorOfTheUnboundPass (issue #750): while the tenant register
// cannot be read (or no tenant is active, or the default tenant's scopes
// cannot be read) the background makes one pass over every scope under the
// base generation (owned nil). Its router folds the rows of every tenant for
// the scopes each owns (settings.OwnerFloorEveryScope), as the bound passes
// fold the rows of the iterated tenant. The rows are written with
// store.UpsertSetting, at the scopes where a tenant admin's PUT lands
// (TestTenantFloorHoldsInTheBackground writes them through the API).
//
// RED when the unbound pass folds nothing (settings.OwnerFloor over a nil
// scope list): both floored scopes stay public.
func TestTenantFloorOfTheUnboundPass(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	t.Setenv("CONTEXT_DB_PASSWORD", "unbound-test-unused") // the overlay's build validates the boot keys
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	tn, err := store.CreateTenant(ctx, pool, "tfu", "tfu")
	if err != nil {
		t.Fatal(err)
	}
	for _, sc := range []string{"tfu:x", "tfu:m", "tfu:a"} {
		if _, err := store.AssignTenantScope(ctx, pool, tn.ID, sc, nil); err != nil {
			t.Fatal(err)
		}
	}
	write := func(scope string, floor map[string]string) {
		t.Helper()
		inner, _ := json.Marshal(floor)
		raw, _ := json.Marshal(string(inner)) // the value form the settings API stores
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback(ctx) }()
		if err := store.UpsertSetting(ctx, tx, settings.ScopeFloorKey, scope, raw, nil); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(ctx); err != nil {
			t.Fatal(err)
		}
	}
	write("tfu:m", map[string]string{"tfu:x": "internal"})
	write("private", map[string]string{"private": "internal"})

	base := config.Defaults()
	base.Server.DBPass = "unbound-test-unused"
	cs := config.NewStore(base)
	cs.SetOverlay(settings.TenantOverlay(pool))
	s := NewScheduler(pool, cs, backends.NewPool(nil, nil), StartupConfig{})
	bt := backgroundTenant{scope: store.GlobalScope} // the unbound pass: owned nil
	r, err := s.tenantRouter(ctx, cs.SnapshotForTenant(ctx, bt.scope), bt)
	if err != nil {
		t.Fatal(err)
	}
	for scope, want := range map[string]backends.Sensitivity{
		"tfu:x": backends.SensInternal, "private": backends.SensInternal,
		"tfu:a": backends.SensPublic, "shared": backends.SensPublic,
	} {
		if got := r.FloorSens(backends.SensPublic, scope); got != want {
			t.Errorf("unbound pass: a public block of %s goes on at %s, want %s", scope, got, want)
		}
	}
}
