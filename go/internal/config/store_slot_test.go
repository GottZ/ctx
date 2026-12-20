package config

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/backends"
)

// Issue #754: a build checks its stamps and then stores its entry. The tests
// here hold a build between the two steps (publishHook), let an invalidation
// or a Replace land, and release it. They also count the slots the cache
// keeps for scopes that have no generation.

// holdPublish makes the first publish of scope signal enter and wait for
// release; every other publish passes.
func holdPublish(t *testing.T, scope string, enter, release chan struct{}) {
	t.Helper()
	var n atomic.Int32
	publishHook = func(sc string) {
		if sc == scope && n.Add(1) == 1 {
			close(enter)
			<-release
		}
	}
	t.Cleanup(func() { publishHook = nil })
}

// readWithin reads scope in a goroutine and answers what it got, or nil and
// false when the read did not return within 5 s (it waits for a held build).
func readWithin(ctx context.Context, s *Store, scope string) (*Config, bool) {
	got := make(chan *Config, 1)
	go func() { got <- s.SnapshotForTenant(ctx, scope) }()
	select {
	case c := <-got:
		return c, true
	case <-time.After(5 * time.Second):
		return nil, false
	}
}

// slotCount counts the slots in the store's current map.
func slotCount(s *Store) int {
	n := 0
	s.tenants.Load().Range(func(any, any) bool { n++; return true })
	return n
}

// TestStoreOvertakenPublishDoesNotDisplaceAFresherEntry: a build passes its
// stamp check and pauses before the store. The invalidation lands, a later
// read builds and caches the new generation, then the old build stores. The
// next read must still be served from the cache. Red on the base: the old
// build overwrote the fresh entry, and the next read built again.
func TestStoreOvertakenPublishDoesNotDisplaceAFresherEntry(t *testing.T) {
	ctx := context.Background()
	const scope = "acme"
	base := generation(t, "base")
	low, high := floored(base, scope, backends.SensPublic), floored(base, scope, backends.SensPersonal)
	s := NewStore(base)
	var row atomic.Pointer[Config]
	row.Store(low)
	var calls atomic.Int32
	s.overlay = func(context.Context, *Config, string) (*Config, error) {
		calls.Add(1)
		return row.Load(), nil
	}
	enter, release := make(chan struct{}), make(chan struct{})
	holdPublish(t, scope, enter, release)

	first := make(chan *Config, 1)
	go func() { first <- s.SnapshotForTenant(ctx, scope) }()
	<-enter // the build passed its check
	row.Store(high)
	s.InvalidateTenant(scope)
	got, ok := readWithin(ctx, s, scope)
	if !ok {
		close(release)
		t.Fatal("the read after the invalidation waited for the held build")
	}
	if got != high {
		close(release)
		t.Fatalf("premise: the read after the invalidation builds the written floor; got %q", floorOf(got, scope))
	}
	close(release)
	<-first

	if got := s.SnapshotForTenant(ctx, scope); got != high {
		t.Errorf("read after the old build stored: floor %q, want %q", floorOf(got, scope), backends.SensPersonal)
	}
	if n := calls.Load(); n != 2 {
		t.Errorf("overlay calls = %d, want 2 (the overtaken build and the fresh one, then the cache): the overtaken build displaced the fresh entry", n)
	}
}

// TestStoreBuildPublishesTheStampsItStartedFrom: an invalidation or a Replace
// that lands between a build's stamp check and its store must leave an entry
// that no read serves. The entry has to carry the stamps the build read
// before it read the rows. A build that read the stamps again at the store
// (the mutant of the independent check of #752) stamps the overtaken
// generation as current. Since an invalidation takes the slot out of the map,
// only a read that overlapped it can still find the slot; the white-box look
// at the slot is what catches the mutant, and the read after the overtaking
// step checks the rest.
func TestStoreBuildPublishesTheStampsItStartedFrom(t *testing.T) {
	ctx := context.Background()
	const scope = "acme"
	base := generation(t, "base")
	low, high := floored(base, scope, backends.SensPublic), floored(base, scope, backends.SensPersonal)

	for _, tc := range []struct {
		name   string
		overtk func(t *testing.T, s *Store, row *atomic.Pointer[Config])
	}{
		{"invalidation", func(_ *testing.T, s *Store, row *atomic.Pointer[Config]) {
			row.Store(high)
			s.InvalidateTenant(scope)
		}},
		{"replace", func(t *testing.T, s *Store, row *atomic.Pointer[Config]) {
			row.Store(high)
			if err := s.Replace(generation(t, "base2")); err != nil {
				t.Fatalf("Replace: %v", err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := NewStore(base)
			var row atomic.Pointer[Config]
			row.Store(low)
			s.overlay = func(context.Context, *Config, string) (*Config, error) { return row.Load(), nil }
			enter, release := make(chan struct{}), make(chan struct{})
			holdPublish(t, scope, enter, release)

			first := make(chan *Config, 1)
			go func() { first <- s.SnapshotForTenant(ctx, scope) }()
			<-enter
			v, ok := s.tenants.Load().Load(scope)
			if !ok {
				t.Fatal("premise: the held build has a slot")
			}
			held := v.(*tenantSlot)
			tc.overtk(t, s, &row)
			close(release)
			if got := <-first; got != low {
				t.Fatalf("premise: the held build answers its caller with what it read; got %q", floorOf(got, scope))
			}

			if cfg := held.current(s.baseGen.Load()); cfg != nil {
				// Only a read that overlapped the invalidation can still find
				// this slot, so no read that starts after it is affected; the
				// entry must still not be current (tenantEntry: an overtaken
				// build is never served), and it must not become so if the
				// slot stayed in the map again.
				t.Errorf("the overtaken build's entry is current in its slot (floor %q): it carries stamps read after the %s instead of the ones it started from", floorOf(cfg, scope), tc.name)
			}
			if got := s.SnapshotForTenant(ctx, scope); got != high {
				t.Errorf("read after the %s: floor %q, want %q", tc.name, floorOf(got, scope), backends.SensPersonal)
			}
		})
	}
}

// TestStoreKeepsNoSlotForAScopeWithoutAGeneration: a slot is the cache's
// place for one scope. A scope whose generation an invalidation dropped, or
// whose build failed or was declined, keeps no slot until the next Replace.
// Red on the base: InvalidateTenant cleared the entry and kept the slot, and
// a build that cached nothing left its slot too, one per scope.
func TestStoreKeepsNoSlotForAScopeWithoutAGeneration(t *testing.T) {
	ctx := context.Background()
	base := generation(t, "base")
	const n = 1000
	scopes := make([]string, n)
	for i := range scopes {
		scopes[i] = fmt.Sprintf("t%04d", i)
	}

	t.Run("invalidated", func(t *testing.T) {
		s := NewStore(base)
		s.overlay = func(_ context.Context, b *Config, sc string) (*Config, error) {
			return floored(b, sc, backends.SensInternal), nil
		}
		for _, sc := range scopes {
			s.SnapshotForTenant(ctx, sc)
		}
		if got := slotCount(s); got != n {
			t.Fatalf("premise: %d cached scopes keep %d slots, want %d", n, got, n)
		}
		for _, sc := range scopes {
			s.InvalidateTenant(sc)
		}
		if got := slotCount(s); got != 0 {
			t.Errorf("%d invalidated scopes keep %d slots, want 0", n, got)
		}
		if got := s.SnapshotForTenant(ctx, scopes[0]); floorOf(got, scopes[0]) != backends.SensInternal {
			t.Errorf("read after the invalidation: floor %q, want %q", floorOf(got, scopes[0]), backends.SensInternal)
		}
	})

	t.Run("panicked", func(t *testing.T) {
		s := NewStore(base)
		s.overlay = func(context.Context, *Config, string) (*Config, error) { panic("overlay bug") }
		for _, sc := range scopes[:10] {
			func() {
				defer func() { _ = recover() }()
				s.SnapshotForTenant(ctx, sc)
			}()
		}
		if got := slotCount(s); got != 0 {
			t.Errorf("10 scopes whose build panicked keep %d slots, want 0", got)
		}
	})

	for _, tc := range []struct {
		name    string
		overlay TenantOverlay
	}{
		{"failed", func(context.Context, *Config, string) (*Config, error) { return nil, errors.New("rows unreadable") }},
		{"declined", func(context.Context, *Config, string) (*Config, error) { return nil, nil }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := NewStore(base)
			s.overlay = tc.overlay
			for _, sc := range scopes {
				if cfg, resolved := s.SnapshotForTenantResolved(ctx, sc); cfg != base || resolved {
					t.Fatalf("premise: a %s build answers the base, unresolved; got resolved=%v", tc.name, resolved)
				}
			}
			if got := slotCount(s); got != 0 {
				t.Errorf("%d scopes whose build was %s keep %d slots, want 0", n, tc.name, got)
			}
		})
	}
}

// TestStoreFailedBuildTakesOutOnlyItsOwnSlot: a build fails after an
// invalidation took its slot out of the map and a later read cached a fresh
// generation in a new slot. The failed build must leave that slot alone: the
// read after it is served from the cache.
func TestStoreFailedBuildTakesOutOnlyItsOwnSlot(t *testing.T) {
	ctx := context.Background()
	const scope = "acme"
	base := generation(t, "base")
	high := floored(base, scope, backends.SensPersonal)
	s := NewStore(base)
	enter, release := make(chan struct{}), make(chan struct{})
	var calls atomic.Int32
	s.overlay = func(context.Context, *Config, string) (*Config, error) {
		if calls.Add(1) == 1 {
			close(enter)
			<-release
			return nil, errors.New("rows unreadable")
		}
		return high, nil
	}
	first := make(chan *Config, 1)
	go func() { first <- s.SnapshotForTenant(ctx, scope) }()
	<-enter
	s.InvalidateTenant(scope)
	got, ok := readWithin(ctx, s, scope)
	if !ok {
		close(release)
		t.Fatal("the read after the invalidation waited for the held build")
	}
	if got != high {
		close(release)
		t.Fatalf("premise: the read after the invalidation caches floor %q; got %q", backends.SensPersonal, floorOf(got, scope))
	}
	close(release)
	if got := <-first; got != base {
		t.Fatalf("premise: the failed build answers the base")
	}
	if got := s.SnapshotForTenant(ctx, scope); got != high {
		t.Errorf("read after the failed build: floor %q, want %q", floorOf(got, scope), backends.SensPersonal)
	}
	if n := calls.Load(); n != 2 {
		t.Errorf("overlay calls = %d, want 2: the failed build took out the slot of the read after the invalidation", n)
	}
}

// TestStoreSlotRemovalUnderConcurrentReads: invalidations, failing builds and
// reads of the same scopes at once. Every read answers the base or a
// generation built for its scope, and once the invalidations stop and the
// builds succeed, every scope is cached in exactly one slot.
func TestStoreSlotRemovalUnderConcurrentReads(t *testing.T) {
	ctx := context.Background()
	base := generation(t, "base")
	scopes := []string{"t0", "t1", "t2", "t3"}
	s := NewStore(base)
	var failing atomic.Bool
	failing.Store(true)
	var flip atomic.Int64
	s.overlay = func(_ context.Context, b *Config, sc string) (*Config, error) {
		if failing.Load() && flip.Add(1)%3 == 0 {
			return nil, errors.New("rows unreadable")
		}
		return floored(b, sc, backends.SensInternal), nil
	}
	rounds := 3000
	if testing.Short() {
		rounds = 800
	}
	var wrong atomic.Int64
	var wg sync.WaitGroup
	for r := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range rounds {
				sc := scopes[(r+i)%len(scopes)]
				if r%2 == 0 {
					s.InvalidateTenant(sc)
					continue
				}
				got := s.SnapshotForTenant(ctx, sc)
				if got != base && floorOf(got, sc) != backends.SensInternal {
					wrong.Add(1)
				}
			}
		}()
	}
	wg.Wait()
	if n := wrong.Load(); n > 0 {
		t.Errorf("%d reads answered a generation built for another scope", n)
	}
	failing.Store(false)
	for _, sc := range scopes {
		if got := s.SnapshotForTenant(ctx, sc); floorOf(got, sc) != backends.SensInternal {
			t.Errorf("scope %s after the churn: floor %q, want %q", sc, floorOf(got, sc), backends.SensInternal)
		}
	}
	if got := slotCount(s); got != len(scopes) {
		t.Errorf("after the churn the cache keeps %d slots, want %d", got, len(scopes))
	}
}
