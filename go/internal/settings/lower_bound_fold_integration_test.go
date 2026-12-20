//go:build integration

// The owner fold states the lower bound of issue #750 itself, from the base
// generation it reads: a generation built under an older base (a build a
// settings reload overtook answers the callers that waited for it), or by an
// overlay that does not merge, can hold a tenant's floor below the base's.
// The fold's answer for a scope is never below the base's level, on the
// query path's fold over scopes and on the fold over every scope.
//
//	go test -tags=integration ./internal/settings/ -run TestOwnerFoldHoldsTheBaseOverAGeneration -count=1 -v
package settings

import (
	"context"
	"testing"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/config"
	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

func TestOwnerFoldHoldsTheBaseOverAGeneration(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	resetEnv(t)
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	tn, err := store.CreateTenant(ctx, pool, "lbf", "lbf")
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{"lbf:a", "lbf:x"} {
		if _, err := store.AssignTenantScope(ctx, pool, tn.ID, s, nil); err != nil {
			t.Fatal(err)
		}
	}
	// The tenant's configuration (lbf:a) has a row of its own on the key.
	upsertScopeIT(t, pool, ScopeFloorKey, "lbf:a", `"{\"lbf:x\":\"public\"}"`)

	base := ownfGeneration(config.ScopeFloor{"lbf:x": backends.SensInternal})
	older := ownfGeneration(config.ScopeFloor{"lbf:x": backends.SensPublic})
	cs := config.NewStore(base)
	cs.SetOverlay(func(context.Context, *config.Config, string) (*config.Config, error) { return older, nil })

	f, err := OwnerFloor(ctx, pool, cs, nil, []string{"lbf:x"})
	if err != nil || f.Apply(backends.SensPublic, "lbf:x") != backends.SensInternal {
		t.Errorf("OwnerFloor = %v, %v; want lbf:x internal (the base's level)", f, err)
	}
	f, err = OwnerFloorEveryScope(ctx, pool, cs, nil)
	if err != nil || f.Apply(backends.SensPublic, "lbf:x") != backends.SensInternal {
		t.Errorf("OwnerFloorEveryScope = %v, %v; want lbf:x internal (the base's level)", f, err)
	}
}
