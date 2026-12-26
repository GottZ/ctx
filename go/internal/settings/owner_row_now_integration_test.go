//go:build integration

// Issue #750: a tenant's row counts for every key from the next read on, and
// not from the notification of its write. The owner fold read a row's value
// from the generation config.Store holds for its scope, which until the
// notification is the one from before the write: on another instance, and for
// as long as a listener has no connection, an owner's raised floor bound its
// own keys (KeyFloor read the stored row) and no other tenant's, nor the
// background. The store here has no listener, so a generation stays what the
// first read made it.
//
//	go test -tags=integration ./internal/settings/ -run TestAnOwnersRowCountsAsItIsStored -count=1 -v
package settings

import (
	"context"
	"errors"
	"testing"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/config"
	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

func TestAnOwnersRowCountsAsItIsStored(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	resetEnv(t)
	t.Setenv("CONTEXT_DB_PASSWORD", "test-password")
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	tn, err := store.CreateTenant(ctx, pool, "orn", "orn")
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{"orn:a", "orn:m", "orn:x"} {
		if _, err := store.AssignTenantScope(ctx, pool, tn.ID, s, nil); err != nil {
			t.Fatal(err)
		}
	}
	base, _ := config.Build(nil, nil)
	cs := config.NewStore(base)
	cs.SetOverlay(TenantOverlay(pool))

	check := func(t *testing.T, floor, audit backends.Sensitivity) {
		t.Helper()
		f, err := OwnerFloor(ctx, pool, cs, nil, []string{"orn:x"})
		if got := f.Apply(backends.SensPublic, "orn:x"); err != nil || got != floor {
			t.Errorf("OwnerFloor: orn:x at %s, %v; want %s", got, err, floor)
		}
		f, err = OwnerFloorEveryScope(ctx, pool, cs, nil)
		if got := f.Apply(backends.SensPublic, "orn:x"); err != nil || got != floor {
			t.Errorf("OwnerFloorEveryScope: orn:x at %s, %v; want %s", got, err, floor)
		}
		if got, err := OwnerAuditMin(ctx, pool, cs, backends.SensPublic, "orn:x"); err != nil || got != audit {
			t.Errorf("OwnerAuditMin = %s, %v; want %s", got, err, audit)
		}
	}
	// orn:a is the scope the tenant's configuration resolves under, orn:m
	// another one of its scopes.
	for _, rowScope := range []string{"orn:a", "orn:m"} {
		t.Run(rowScope, func(t *testing.T) {
			upsertScopeIT(t, pool, ScopeFloorKey, rowScope, `"{\"orn:x\":\"internal\"}"`)
			upsertScopeIT(t, pool, AuditMinKey, rowScope, `"internal"`)
			cs.InvalidateTenant(rowScope)
			check(t, backends.SensInternal, backends.SensInternal) // cached from here on

			upsertScopeIT(t, pool, ScopeFloorKey, rowScope, `"{\"orn:x\":\"credentials\"}"`)
			upsertScopeIT(t, pool, AuditMinKey, rowScope, `"personal"`)
			check(t, backends.SensCredentials, backends.SensPersonal)

			// One that cannot be read leaves no floor, before its notification
			// as after it.
			upsertScopeIT(t, pool, ScopeFloorKey, rowScope, `"{\"orn:x\":\"bogus\"}"`)
			upsertScopeIT(t, pool, AuditMinKey, rowScope, `"bogus"`)
			if _, err := OwnerFloor(ctx, pool, cs, nil, []string{"orn:x"}); !errors.Is(err, ErrOwnerConfigFallback) {
				t.Errorf("OwnerFloor over an unreadable row: %v", err)
			}
			if _, err := OwnerFloorEveryScope(ctx, pool, cs, nil); !errors.Is(err, ErrOwnerConfigFallback) {
				t.Errorf("OwnerFloorEveryScope over an unreadable row: %v", err)
			}
			if _, err := OwnerAuditMin(ctx, pool, cs, backends.SensPublic, "orn:x"); !errors.Is(err, ErrOwnerConfigFallback) {
				t.Errorf("OwnerAuditMin over an unreadable row: %v", err)
			}
			if _, err := pool.Exec(ctx, `DELETE FROM context_settings WHERE scope = $1`, rowScope); err != nil {
				t.Fatal(err)
			}
			cs.InvalidateTenant(rowScope)
		})
	}
}
