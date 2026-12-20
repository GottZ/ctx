package blocktype

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"time"
)

// The slot design the tenant cache took over from config.Store (#752, #754):
// what a build overtaken between its stamp check and its store leaves, and
// the slots the cache keeps for tenants without a set.

// holdPublish makes the first publish of scope signal enter and wait for
// release; every other publish passes.
func holdPublish(scope string, enter, release chan struct{}) {
	var n atomic.Int32
	publishHook = func(sc string) {
		if sc == scope && n.Add(1) == 1 {
			close(enter)
			<-release
		}
	}
}

// readWithin reads scope in a goroutine and answers what it got, or nil and
// false when the read did not return within 5 s (it waits for a held build).
func readWithin(ctx context.Context, r *Registry, scope string) (*Set, bool) {
	got := make(chan *Set, 1)
	go func() { got <- r.SnapshotForTenant(ctx, scope) }()
	select {
	case s := <-got:
		return s, true
	case <-time.After(5 * time.Second):
		return nil, false
	}
}

func slotCount(r *Registry) int {
	n := 0
	r.tenants.Load().Range(func(any, any) bool { n++; return true })
	return n
}

// TestRegistryBuildPublishesTheStampsItStartedFrom: an invalidation or a
// Reload between a build's stamp check and its store leaves an entry no read
// serves, also for a read that found the slot before. The entry carries the
// stamps the build read before it read the rows; one that read them again at
// the store would stamp the overtaken set as current. The next read answers
// what the write left.
func TestRegistryBuildPublishesTheStampsItStartedFrom(t *testing.T) {
	ctx := context.Background()
	const scope = "acme"
	for _, tc := range []struct {
		name  string
		write func(r *Registry)
	}{
		{"invalidation", func(r *Registry) { r.InvalidateTenant(scope) }},
		{"reload", func(r *Registry) { r.publishBase(builtinSet()) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v1, v2 := builtinSet(), builtinSet()
			var row atomic.Pointer[Set]
			row.Store(v1)
			r := cacheRegistry(t, func(string) (*Set, error) { return row.Load(), nil })
			enter, release := make(chan struct{}), make(chan struct{})
			holdPublish(scope, enter, release)

			first := make(chan *Set, 1)
			go func() { first <- r.SnapshotForTenant(ctx, scope) }()
			<-enter
			v, ok := r.tenants.Load().Load(scope)
			if !ok {
				t.Fatal("premise: the held build has a slot")
			}
			held := v.(*tenantSlot)
			row.Store(v2)
			tc.write(r)
			close(release)
			if got := <-first; got != v1 {
				t.Fatal("premise: the held build answers its caller with what it read")
			}
			if held.current(r.baseGen.Load()) != nil {
				// Only a read that overlapped the invalidation can still find
				// this slot; the entry must still not be current (tenantEntry).
				t.Errorf("the overtaken build's entry is current in its slot: it carries stamps read after the %s instead of the ones it started from", tc.name)
			}
			if got := r.SnapshotForTenant(ctx, scope); got != v2 {
				t.Errorf("read after the %s answered the set the held build read", tc.name)
			}
		})
	}
}

// TestRegistryOvertakenPublishDoesNotDisplaceAFresherEntry: a build passes
// its stamp check and pauses; the invalidation lands, a later read builds and
// caches the new set, then the old build stores. The read after that is still
// served from the cache.
func TestRegistryOvertakenPublishDoesNotDisplaceAFresherEntry(t *testing.T) {
	ctx := context.Background()
	const scope = "acme"
	v1, v2 := builtinSet(), builtinSet()
	var row atomic.Pointer[Set]
	row.Store(v1)
	var calls atomic.Int32
	r := cacheRegistry(t, func(string) (*Set, error) { calls.Add(1); return row.Load(), nil })
	enter, release := make(chan struct{}), make(chan struct{})
	holdPublish(scope, enter, release)

	first := make(chan *Set, 1)
	go func() { first <- r.SnapshotForTenant(ctx, scope) }()
	<-enter
	row.Store(v2)
	r.InvalidateTenant(scope)
	if got, ok := readWithin(ctx, r, scope); !ok || got != v2 {
		close(release)
		t.Fatalf("premise: the read after the invalidation builds the written set (returned within 5 s: %v)", ok)
	}
	close(release)
	<-first
	if got := r.SnapshotForTenant(ctx, scope); got != v2 {
		t.Error("read after the old build stored answered the old set")
	}
	if n := calls.Load(); n != 2 {
		t.Errorf("builds = %d, want 2: the overtaken build displaced the fresh entry", n)
	}
}

// TestRegistryKeepsNoSlotForATenantWithoutASet: an invalidated tenant and a
// tenant whose build failed keep no slot until the next Reload, and a failed
// build overtaken by an invalidation leaves the slot of the read after it.
func TestRegistryKeepsNoSlotForATenantWithoutASet(t *testing.T) {
	ctx := context.Background()
	const n = 1000
	scopes := make([]string, n)
	for i := range scopes {
		scopes[i] = fmt.Sprintf("t%04d", i)
	}

	t.Run("invalidated", func(t *testing.T) {
		set := builtinSet()
		r := cacheRegistry(t, func(string) (*Set, error) { return set, nil })
		for _, sc := range scopes {
			r.SnapshotForTenant(ctx, sc)
		}
		if got := slotCount(r); got != n {
			t.Fatalf("premise: %d cached tenants keep %d slots", n, got)
		}
		for _, sc := range scopes {
			r.InvalidateTenant(sc)
		}
		if got := slotCount(r); got != 0 {
			t.Errorf("%d invalidated tenants keep %d slots, want 0", n, got)
		}
	})

	t.Run("failed", func(t *testing.T) {
		r := cacheRegistry(t, func(string) (*Set, error) { return nil, errors.New("rows unreadable") })
		for _, sc := range scopes {
			if got := r.SnapshotForTenant(ctx, sc); got != r.Snapshot() {
				t.Fatal("premise: a failed build answers the base")
			}
		}
		if got := slotCount(r); got != 0 {
			t.Errorf("%d tenants whose build failed keep %d slots, want 0", n, got)
		}
	})

	t.Run("panicked", func(t *testing.T) {
		r := cacheRegistry(t, func(string) (*Set, error) { panic("build bug") })
		for _, sc := range scopes[:10] {
			func() {
				defer func() { _ = recover() }()
				r.SnapshotForTenant(ctx, sc)
			}()
		}
		if got := slotCount(r); got != 0 {
			t.Errorf("10 tenants whose build panicked keep %d slots, want 0", got)
		}
	})

	t.Run("failed_build_overtaken", func(t *testing.T) {
		const scope = "acme"
		v2 := builtinSet()
		enter, release := make(chan struct{}), make(chan struct{})
		var calls atomic.Int32
		r := cacheRegistry(t, func(string) (*Set, error) {
			if calls.Add(1) == 1 {
				close(enter)
				<-release
				return nil, errors.New("rows unreadable")
			}
			return v2, nil
		})
		first := make(chan *Set, 1)
		go func() { first <- r.SnapshotForTenant(ctx, scope) }()
		<-enter
		r.InvalidateTenant(scope)
		if got, ok := readWithin(ctx, r, scope); !ok || got != v2 {
			close(release)
			t.Fatalf("premise: the read after the invalidation caches the new set (returned within 5 s: %v)", ok)
		}
		close(release)
		<-first
		if got := r.SnapshotForTenant(ctx, scope); got != v2 {
			t.Error("read after the failed build answered another set")
		}
		if n := calls.Load(); n != 2 {
			t.Errorf("builds = %d, want 2: the failed build took out the slot of the read after the invalidation", n)
		}
	})
}
