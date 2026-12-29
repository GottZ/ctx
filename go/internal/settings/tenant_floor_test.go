package settings

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/config"
	"github.com/GottZ/ctx/internal/store"
)

// TestRefusedRowNamesNoRowInAStartWithoutSettings (#750, after #766): a
// start whose settings read failed marks the four sensitivity bound keys as
// refused without any row. RefusedRow's error, which a skipped send logs and
// the audit stores as last_error, said "a settings row on <key> did not take
// effect" there too. It says now that the settings were not read; a
// generation with a row that did not take effect still names the row.
func TestRefusedRowNamesNoRowInAStartWithoutSettings(t *testing.T) {
	resetEnv(t)
	envCfg, envIssues := envBuild(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	unread, _ := Bootstrap(ctx, deadPool(t), envCfg, envIssues)
	if !SettingsUnread(unread) {
		t.Fatal("premise: Bootstrap over a dead pool returns the generation of a start that did not read the settings")
	}
	for _, key := range []string{ScopeFloorKey, AuditMinKey} {
		err := RefusedRow(unread, store.GlobalScope, key)
		if !errors.Is(err, ErrOwnerConfigFallback) {
			t.Fatalf("%s: RefusedRow = %v, want ErrOwnerConfigFallback", key, err)
		}
		if msg := err.Error(); strings.Contains(msg, "settings row") || !strings.Contains(msg, "the settings were not read at start") {
			t.Errorf("%s: %q names a row a start without settings does not have; want it to say the settings were not read", key, msg)
		}
	}

	refused, _ := config.Build([]config.Override{{Key: ScopeFloorKey, Refused: true}}, nil)
	err := RefusedRow(refused, "tfr:a", ScopeFloorKey)
	if !errors.Is(err, ErrOwnerConfigFallback) || !strings.Contains(err.Error(), "a settings row on "+ScopeFloorKey+" did not take effect") {
		t.Errorf("RefusedRow over a row that did not take effect = %v, want it to name the row", err)
	}
}

// TestTenantFloorKeysAreTheRegistryKeys pins the keys of which a row holds for
// the whole tenant (TenantWideKeys) to the registry and to their tenancy: the
// readers count the rows at the tenant's scopes, and only a tenant-overridable
// key has rows outside _global.
func TestTenantFloorKeysAreTheRegistryKeys(t *testing.T) {
	for _, c := range []struct{ key, typ string }{
		{ScopeFloorKey, "scope_floor"},
		{AuditMinKey, "sensitivity"},
		{WriteBudgetKey, "int"},
		{OptOutKey, "bool"},
	} {
		k, ok := config.KeyByName(c.key)
		if !ok {
			t.Fatalf("%s is not a registry key", c.key)
		}
		if k.Type != c.typ || k.Tenancy != "tenant-overridable" {
			t.Errorf("%s: type %q tenancy %q, want %s, tenant-overridable", c.key, k.Type, k.Tenancy, c.typ)
		}
	}
}

// ownfGeneration is a configuration config.Store.Replace accepts, with floor
// as its pool.scope_sensitivity_floor.
func ownfGeneration(floor config.ScopeFloor) *config.Config {
	c := config.Defaults()
	c.Server.DBPass = "test-password" // Replace validates the whole config, boot-required keys included
	c.Pool.ScopeSensitivityFloor = floor
	return c
}

// TestOwnerFoldSeesTheFallbackOfItsOwnCall: whether an owner's configuration
// with a floor row answered with its own generation or with config.Store's
// fallback to the base is read from the call that returned it. A base read at
// another time is not that signal: a settings reload (config.Store.Replace)
// between the two reads makes the fallback one base and the comparison
// another, and the old base's floor then counted as the owner's. (Moved here
// from the handler with the fold, issue #750.)
func TestOwnerFoldSeesTheFallbackOfItsOwnCall(t *testing.T) {
	ctx := context.Background()
	const owner, other = "acme", "beta"
	baseFloor1 := config.ScopeFloor{owner: backends.SensPublic}
	baseFloor2 := config.ScopeFloor{owner: backends.SensInternal}
	ownerFloor := config.ScopeFloor{owner: backends.SensCredentials}
	broken := errors.New("probe: the owner's rows cannot be read")
	reload := func(t *testing.T, cs *config.Store, next *config.Config) {
		t.Helper()
		if err := cs.Replace(next); err != nil {
			t.Fatalf("reload: %v", err)
		}
	}

	// The reload lands while the owner's build runs and fails: the call
	// answers with the base it started on, the store holds another by then.
	t.Run("reload_during_the_failed_build", func(t *testing.T) {
		cs := config.NewStore(ownfGeneration(baseFloor1))
		next := ownfGeneration(baseFloor2)
		cs.SetOverlay(func(context.Context, *config.Config, string) (*config.Config, error) {
			if err := cs.Replace(next); err != nil {
				t.Errorf("reload: %v", err)
			}
			return nil, broken
		})
		f, err := newOwnerFold(ctx, cs, ScopeFloorKey, nil).floorOf(owner, true)
		if !errors.Is(err, ErrOwnerConfigFallback) {
			t.Fatalf("floorOf = %v, %v; want ErrOwnerConfigFallback (the configuration did not build)", f, err)
		}
	})

	// One owner builds, a reload lands, the next owner's build fails: the
	// fallback is the new base, any base read with the first owner the old.
	t.Run("reload_between_two_owners", func(t *testing.T) {
		cs := config.NewStore(ownfGeneration(baseFloor1))
		cs.SetOverlay(func(_ context.Context, _ *config.Config, scope string) (*config.Config, error) {
			if scope == owner {
				return ownfGeneration(ownerFloor), nil
			}
			return nil, broken
		})
		r := newOwnerFold(ctx, cs, ScopeFloorKey, nil)
		if f, err := r.floorOf(owner, true); err != nil || f[owner] != backends.SensCredentials {
			t.Fatalf("premise: the first owner's floor = %v, %v; want its own", f, err)
		}
		reload(t, cs, ownfGeneration(baseFloor2))
		f, err := r.floorOf(other, true)
		if !errors.Is(err, ErrOwnerConfigFallback) {
			t.Fatalf("floorOf = %v, %v; want ErrOwnerConfigFallback (the configuration did not build)", f, err)
		}
	})

	// TenantOverlay answers a tenant without rows of its own with the base it
	// was given: that is the tenant's generation (it inherits), not a
	// fallback, although it is the base pointer.
	t.Run("overlay_answered_with_the_base", func(t *testing.T) {
		cs := config.NewStore(ownfGeneration(baseFloor1))
		cs.SetOverlay(func(_ context.Context, base *config.Config, _ string) (*config.Config, error) {
			return base, nil
		})
		f, err := newOwnerFold(ctx, cs, ScopeFloorKey, nil).floorOf(owner, true)
		if err != nil || f[owner] != backends.SensPublic {
			t.Fatalf("floorOf = %v, %v; want the inherited floor of the base", f, err)
		}
	})

	// Controls: a failed build without a reload, and a built generation.
	t.Run("control_failed_build", func(t *testing.T) {
		cs := config.NewStore(ownfGeneration(baseFloor1))
		cs.SetOverlay(func(context.Context, *config.Config, string) (*config.Config, error) {
			return nil, broken
		})
		if f, err := newOwnerFold(ctx, cs, ScopeFloorKey, nil).floorOf(owner, true); !errors.Is(err, ErrOwnerConfigFallback) {
			t.Fatalf("floorOf = %v, %v; want ErrOwnerConfigFallback", f, err)
		}
	})
	t.Run("control_built_generation", func(t *testing.T) {
		cs := config.NewStore(ownfGeneration(baseFloor1))
		cs.SetOverlay(func(context.Context, *config.Config, string) (*config.Config, error) {
			return ownfGeneration(ownerFloor), nil
		})
		if f, err := newOwnerFold(ctx, cs, ScopeFloorKey, nil).floorOf(owner, true); err != nil || f[owner] != backends.SensCredentials {
			t.Fatalf("floorOf = %v, %v; want the owner's own floor", f, err)
		}
	})
}

// TestOwnerFoldStartsFromACopy: the fold raises a copy of what the caller
// started from; the caller's map (a snapshot's floor, read-only by the
// config convention) is never written.
func TestOwnerFoldStartsFromACopy(t *testing.T) {
	from := config.ScopeFloor{"a": backends.SensPublic}
	r := newOwnerFold(context.Background(), config.NewStore(ownfGeneration(nil)), ScopeFloorKey, from)
	r.fold("a", backends.SensCredentials)
	r.fold("b", backends.SensInternal)
	if from["a"] != backends.SensPublic || len(from) != 1 {
		t.Fatalf("the caller's floor was written: %v", from)
	}
	if r.out["a"] != backends.SensCredentials || r.out["b"] != backends.SensInternal {
		t.Fatalf("fold = %v, want a credentials, b internal", r.out)
	}
	r.fold("a", backends.SensInternal)
	if r.out["a"] != backends.SensCredentials {
		t.Fatalf("a lower level lowered the fold: %v", r.out)
	}
}
