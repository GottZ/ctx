package config

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/backends"
)

// A tenant generation build reads the scope's settings rows first and
// publishes what it built afterwards. A settings write commits and its NOTIFY
// invalidates the scope (InvalidateTenant) at any point in between. The tests
// here hold a build at that seam, run the write and its invalidation, release
// the build and read again: the build was overtaken, so what it read must not
// answer a read that starts after the invalidation, and no reader that starts
// after the invalidation may wait for it either.

// floored is a tenant generation: a copy of base with the sensitivity floor
// of one scope set to level.
func floored(base *Config, scope string, level backends.Sensitivity) *Config {
	c := *base
	c.Pool.ScopeSensitivityFloor = ScopeFloor{scope: level}
	return &c
}

// floorOf names the floor a generation sets for scope ("" for none).
func floorOf(c *Config, scope string) backends.Sensitivity {
	if c == nil {
		return "<nil>"
	}
	return c.Pool.ScopeSensitivityFloor[scope]
}

// heldOverlay builds from what row holds at the start of the build (the
// read of the settings rows). Its first call then signals enter and waits for
// release before it returns: the build that read the row before the write.
// Every later call returns at once.
func heldOverlay(row *atomic.Pointer[Config], enter, release chan struct{}, calls *int32) TenantOverlay {
	return func(context.Context, *Config, string) (*Config, error) {
		read := row.Load()
		if atomic.AddInt32(calls, 1) == 1 {
			close(enter)
			<-release
		}
		return read, nil
	}
}

// TestStoreOvertakenBuildIsNotServed: a build that read the old row and
// publishes after the write's InvalidateTenant must not be the generation the
// next read answers with. Red on the base before the fix: the entry carries
// the baseGen it read, InvalidateTenant leaves baseGen alone, so the old
// floor answered every later read until the next invalidation of the scope
// or the next Replace (no TTL).
func TestStoreOvertakenBuildIsNotServed(t *testing.T) {
	ctx := context.Background()
	base := generation(t, "base")

	t.Run("tenant_scope", func(t *testing.T) {
		const scope = "acme"
		low, high := floored(base, scope, backends.SensPublic), floored(base, scope, backends.SensPersonal)
		s := NewStore(base)
		var row atomic.Pointer[Config]
		row.Store(low)
		enter, release := make(chan struct{}), make(chan struct{})
		var calls int32
		s.overlay = heldOverlay(&row, enter, release, &calls)

		first := make(chan *Config, 1)
		go func() { first <- s.SnapshotForTenant(ctx, scope) }()
		<-enter
		row.Store(high)           // the write commits
		s.InvalidateTenant(scope) // and its NOTIFY arrives
		close(release)
		if got := <-first; got != low {
			t.Fatalf("premise: the overtaken build answers the read that started it with what it read; got floor %q", floorOf(got, scope))
		}
		for i := range 3 {
			if got := s.SnapshotForTenant(ctx, scope); got != high {
				t.Fatalf("read %d after the invalidation: floor %q, want %q (the overtaken build was served)", i+1, floorOf(got, scope), backends.SensPersonal)
			}
		}
		if n := atomic.LoadInt32(&calls); n != 2 {
			t.Errorf("overlay calls = %d, want 2 (the overtaken build and one rebuild, then the cache)", n)
		}
	})

	// A configuration's own scope (the scope a tenant's rows sit on, which
	// the query path's owner floor resolves): the same cache, read through
	// SnapshotForTenantResolved, which reports the stale generation as
	// resolved.
	t.Run("row_scope_resolved", func(t *testing.T) {
		const scope = "acme-notes"
		low, high := floored(base, scope, backends.SensPublic), floored(base, scope, backends.SensPersonal)
		s := NewStore(base)
		var row atomic.Pointer[Config]
		row.Store(low)
		enter, release := make(chan struct{}), make(chan struct{})
		var calls int32
		s.overlay = heldOverlay(&row, enter, release, &calls)

		first := make(chan *Config, 1)
		go func() { cfg, _ := s.SnapshotForTenantResolved(ctx, scope); first <- cfg }()
		<-enter
		row.Store(high)
		s.InvalidateTenant(scope)
		close(release)
		<-first
		got, resolved := s.SnapshotForTenantResolved(ctx, scope)
		if !resolved || got != high {
			t.Errorf("after the invalidation: floor %q resolved=%v, want %q resolved=true", floorOf(got, scope), resolved, backends.SensPersonal)
		}
	})

	// SnapshotForTenantResolved builds on a context of its own and caches the
	// build after its caller stopped waiting: the build outlives the caller's
	// budget and so the window the write has to fall into.
	t.Run("detached_build_after_the_caller_left", func(t *testing.T) {
		const scope = "acme-notes"
		low, high := floored(base, scope, backends.SensPublic), floored(base, scope, backends.SensPersonal)
		s := NewStore(base)
		var row atomic.Pointer[Config]
		row.Store(low)
		enter, release, returned := make(chan struct{}), make(chan struct{}), make(chan struct{})
		var calls int32
		s.overlay = func(context.Context, *Config, string) (*Config, error) {
			read := row.Load()
			if atomic.AddInt32(&calls, 1) == 1 {
				defer close(returned)
				close(enter)
				<-release
			}
			return read, nil
		}

		callerCtx, cancel := context.WithCancel(ctx)
		left := make(chan bool, 1)
		go func() { _, resolved := s.SnapshotForTenantResolved(callerCtx, scope); left <- resolved }()
		<-enter
		cancel()
		if <-left {
			t.Fatal("premise: a caller whose context ended answers with the base, unresolved")
		}
		row.Store(high)
		s.InvalidateTenant(scope)
		close(release)
		<-returned
		// The held build has returned what it read; its publish follows on
		// its own goroutine. Every read below must answer the raised floor,
		// whichever side of that publish it falls on. (That a read does not
		// join the held build is TestStoreReaderAfterAnInvalidation….)
		for i := range 3 {
			runtime.Gosched()
			got, resolved := s.SnapshotForTenantResolved(ctx, scope)
			if !resolved || got != high {
				t.Errorf("read %d after the detached build: floor %q resolved=%v, want %q resolved=true", i+1, floorOf(got, scope), resolved, backends.SensPersonal)
			}
		}
	})

	t.Run("two_invalidations_during_the_build", func(t *testing.T) {
		const scope = "acme"
		v1, v2, v3 := floored(base, scope, backends.SensPublic), floored(base, scope, backends.SensInternal), floored(base, scope, backends.SensPersonal)
		s := NewStore(base)
		var row atomic.Pointer[Config]
		row.Store(v1)
		enter, release := make(chan struct{}), make(chan struct{})
		var calls int32
		s.overlay = heldOverlay(&row, enter, release, &calls)

		first := make(chan *Config, 1)
		go func() { first <- s.SnapshotForTenant(ctx, scope) }()
		<-enter
		row.Store(v2)
		s.InvalidateTenant(scope)
		// A read between the two writes builds v2 and caches it. It needs no
		// release; one that waits for it joined the held build.
		mid := make(chan *Config, 1)
		go func() { mid <- s.SnapshotForTenant(ctx, scope) }()
		select {
		case got := <-mid:
			if got != v2 {
				t.Fatalf("read between the writes: floor %q, want %q", floorOf(got, scope), backends.SensInternal)
			}
		case <-time.After(5 * time.Second):
			close(release)
			<-first
			t.Fatalf("the read between the writes waited for the build that started before the first write and answered floor %q", floorOf(<-mid, scope))
		}
		row.Store(v3)
		s.InvalidateTenant(scope)
		close(release)
		<-first
		if got := s.SnapshotForTenant(ctx, scope); got != v3 {
			t.Errorf("after both invalidations: floor %q, want %q", floorOf(got, scope), backends.SensPersonal)
		}
	})

	t.Run("overtaken_build_fails", func(t *testing.T) {
		const scope = "acme"
		high := floored(base, scope, backends.SensPersonal)
		s := NewStore(base)
		enter, release := make(chan struct{}), make(chan struct{})
		var calls int32
		s.overlay = func(context.Context, *Config, string) (*Config, error) {
			if atomic.AddInt32(&calls, 1) == 1 {
				close(enter)
				<-release
				return nil, errors.New("probe: build failed")
			}
			return high, nil
		}
		first := make(chan bool, 1)
		go func() { _, resolved := s.SnapshotForTenantResolved(ctx, scope); first <- resolved }()
		<-enter
		s.InvalidateTenant(scope)
		close(release)
		if <-first {
			t.Fatal("premise: a failed build answers unresolved")
		}
		if got, resolved := s.SnapshotForTenantResolved(ctx, scope); !resolved || got != high {
			t.Errorf("after the failed build: floor %q resolved=%v, want %q resolved=true", floorOf(got, scope), resolved, backends.SensPersonal)
		}
	})
}

// TestStoreReaderAfterAnInvalidationDoesNotJoinTheOvertakenBuild: a read that
// starts after the invalidation (or after a Replace) must neither wait for a
// build that started before it nor take that build's result. Red on the base
// before the fix: single-flight keyed the build by scope alone, so the later
// read joined the held build, waited for its release and answered with the
// old floor. The bound below is how long the test waits for a read that,
// correct, needs no release at all.
func TestStoreReaderAfterAnInvalidationDoesNotJoinTheOvertakenBuild(t *testing.T) {
	ctx := context.Background()
	const scope = "acme"
	base := generation(t, "base")
	low, high := floored(base, scope, backends.SensPublic), floored(base, scope, backends.SensPersonal)

	for _, tc := range []struct {
		name  string
		write func(s *Store, row *atomic.Pointer[Config])
	}{
		{"invalidate_tenant", func(s *Store, row *atomic.Pointer[Config]) {
			row.Store(high)
			s.InvalidateTenant(scope)
		}},
		{"replace", func(s *Store, row *atomic.Pointer[Config]) {
			row.Store(high)
			if err := s.Replace(generation(t, "base2")); err != nil {
				t.Error(err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := NewStore(base)
			var row atomic.Pointer[Config]
			row.Store(low)
			enter, release := make(chan struct{}), make(chan struct{})
			var calls int32
			s.overlay = heldOverlay(&row, enter, release, &calls)

			first := make(chan *Config, 1)
			go func() { first <- s.SnapshotForTenant(ctx, scope) }()
			<-enter
			tc.write(s, &row)

			later := make(chan *Config, 1)
			go func() { later <- s.SnapshotForTenant(ctx, scope) }()
			select {
			case got := <-later:
				if got != high {
					t.Errorf("read after the write: floor %q, want %q", floorOf(got, scope), backends.SensPersonal)
				}
				close(release)
			case <-time.After(5 * time.Second):
				close(release)
				got := <-later
				t.Errorf("read after the write waited for the build that started before it and answered floor %q, want %q", floorOf(got, scope), backends.SensPersonal)
			}
			<-first
			// The overtaken build has finished: it did not displace the
			// generation the later read built, so this read is a hit.
			if got := s.SnapshotForTenant(ctx, scope); got != high {
				t.Errorf("read after the overtaken build finished: floor %q, want %q", floorOf(got, scope), backends.SensPersonal)
			}
			if n := atomic.LoadInt32(&calls); n != 2 {
				t.Errorf("overlay calls = %d, want 2 (the overtaken build and the later read's; then the cache)", n)
			}
		})
	}
}

// TestStoreReadDoesNotJoinABuildOfTheMapAReplaceDropped: Replace publishes
// the base, bumps baseGen and then swaps in a new map. A build that starts
// between the bump and the swap carries the new baseGen and a slot of the
// old map, whose count a later invalidation may never see: it lands on the
// old map before the swap, or on the new map after it. A read after the
// swap and the invalidation takes a slot of the new map with the same counts,
// and must not share that build. The test runs Replace's three steps by hand
// to place the build between them. Red with a flight keyed by scope and
// stamps alone (found by review): the read waited for the held build and
// answered the old floor.
func TestStoreReadDoesNotJoinABuildOfTheMapAReplaceDropped(t *testing.T) {
	ctx := context.Background()
	const scope = "acme"
	base := generation(t, "base")
	low, high := floored(base, scope, backends.SensPublic), floored(base, scope, backends.SensPersonal)

	for _, tc := range []struct {
		name                 string
		invalidateBeforeSwap bool
	}{
		{"invalidation_after_the_swap", false},
		{"invalidation_before_the_swap", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := NewStore(base)
			var row atomic.Pointer[Config]
			row.Store(low)
			enter, release := make(chan struct{}), make(chan struct{})
			var calls int32
			s.overlay = heldOverlay(&row, enter, release, &calls)

			s.p.Store(generation(t, "base2")) // Replace, step 1
			s.baseGen.Add(1)                  // step 2
			first := make(chan *Config, 1)
			go func() { first <- s.SnapshotForTenant(ctx, scope) }()
			<-enter
			if tc.invalidateBeforeSwap {
				row.Store(high)
				s.InvalidateTenant(scope)
				s.tenants.Store(&sync.Map{}) // step 3
			} else {
				s.tenants.Store(&sync.Map{}) // step 3
				row.Store(high)
				s.InvalidateTenant(scope)
			}

			later := make(chan *Config, 1)
			go func() { later <- s.SnapshotForTenant(ctx, scope) }()
			select {
			case got := <-later:
				if got != high {
					t.Errorf("read after the write: floor %q, want %q", floorOf(got, scope), backends.SensPersonal)
				}
				close(release)
			case <-time.After(5 * time.Second):
				close(release)
				got := <-later
				t.Errorf("read after the write waited for the build of the dropped map and answered floor %q, want %q", floorOf(got, scope), backends.SensPersonal)
			}
			<-first
			if got := s.SnapshotForTenant(ctx, scope); got != high {
				t.Errorf("read after the held build finished: floor %q, want %q", floorOf(got, scope), backends.SensPersonal)
			}
		})
	}
}

// TestStoreEntryOlderThanItsSlotIsNotServed: a build publishes only while its
// stamps are current, but an invalidation can land between that check and
// the store. The entry it leaves carries the older count, and the read must
// rebuild instead of serving it. The test leaves that state by hand: a built
// entry, then the slot's count moved past it.
func TestStoreEntryOlderThanItsSlotIsNotServed(t *testing.T) {
	ctx := context.Background()
	const scope = "acme"
	base := generation(t, "base")
	low, high := floored(base, scope, backends.SensPublic), floored(base, scope, backends.SensPersonal)
	s := NewStore(base)
	var row atomic.Pointer[Config]
	row.Store(low)
	s.overlay = func(context.Context, *Config, string) (*Config, error) { return row.Load(), nil }
	if got := s.SnapshotForTenant(ctx, scope); got != low {
		t.Fatalf("premise: first build answers floor %q", floorOf(got, scope))
	}
	v, ok := s.tenants.Load().Load(scope)
	if !ok {
		t.Fatal("premise: the build left a slot")
	}
	row.Store(high)
	v.(*tenantSlot).inval.Add(1) // the invalidation, after the entry was stored
	if got := s.SnapshotForTenant(ctx, scope); got != high {
		t.Errorf("entry stamped before the slot's last invalidation was served: floor %q, want %q", floorOf(got, scope), backends.SensPersonal)
	}
}

// TestStoreNoReaderSeesAWriteOlderThanItsStart: many readers and writers on a
// few scopes. A writer commits a new version of a scope's row and then
// invalidates the scope (its NOTIFY); a reader notes the highest version
// whose invalidation had finished before it started and checks the generation
// it gets is at least that version. After the last write every scope answers
// with its last version. The overlay reads the row first and yields before it
// returns, so builds overlap writes. Red on the base before the fix.
func TestStoreNoReaderSeesAWriteOlderThanItsStart(t *testing.T) {
	ctx := context.Background()
	base := generation(t, "base")
	scopes := []string{"t0", "t1", "t2", "t3"}
	writes := 400
	if testing.Short() {
		writes = 150
	}
	const writers, readers = 6, 12

	type scopeState struct {
		row  atomic.Int64 // the committed version
		done atomic.Int64 // the highest version whose invalidation finished
		mu   sync.Mutex   // orders one scope's commits
	}
	state := map[string]*scopeState{}
	for _, sc := range scopes {
		state[sc] = &scopeState{}
	}
	// Generations by version: the overlay answers with one of these, and a
	// read is mapped back to its version by pointer.
	var gens sync.Map // *Config -> int64
	genFor := func(v int64) *Config {
		c := *base
		c.Digest.Mode = fmt.Sprintf("v%d", v)
		p := &c
		gens.Store(p, v)
		return p
	}
	s := NewStore(base)
	s.overlay = func(_ context.Context, _ *Config, sc string) (*Config, error) {
		v := state[sc].row.Load() // the read of the rows
		for range 4 {
			runtime.Gosched() // the rest of the build
		}
		return genFor(v), nil
	}
	versionOf := func(c *Config) int64 {
		v, ok := gens.Load(c)
		if !ok {
			return 0 // the base: no row written yet
		}
		return v.(int64)
	}

	var stop atomic.Bool
	var stale atomic.Int64
	var firstStale atomic.Value
	var rwg sync.WaitGroup
	for r := range readers {
		rwg.Add(1)
		go func() {
			defer rwg.Done()
			for i := 0; !stop.Load(); i++ {
				sc := scopes[(r+i)%len(scopes)]
				lo := state[sc].done.Load()
				got := versionOf(s.SnapshotForTenant(ctx, sc))
				if got < lo {
					if stale.Add(1) == 1 {
						firstStale.Store(fmt.Sprintf("scope %s: read version %d after the invalidation of version %d had finished", sc, got, lo))
					}
				}
			}
		}()
	}
	var wwg sync.WaitGroup
	for w := range writers {
		wwg.Add(1)
		go func() {
			defer wwg.Done()
			for i := range writes {
				sc := scopes[(w+i)%len(scopes)]
				st := state[sc]
				st.mu.Lock()
				v := st.row.Add(1) // commit
				st.mu.Unlock()
				s.InvalidateTenant(sc) // its NOTIFY
				for {
					d := st.done.Load()
					if d >= v || st.done.CompareAndSwap(d, v) {
						break
					}
				}
			}
		}()
	}
	wwg.Wait()
	stop.Store(true)
	rwg.Wait()

	if n := stale.Load(); n > 0 {
		t.Errorf("%d reads answered with a version older than one whose invalidation had finished before the read started; first: %s", n, firstStale.Load())
	}
	for _, sc := range scopes {
		want := state[sc].row.Load()
		if got := versionOf(s.SnapshotForTenant(ctx, sc)); got != want {
			t.Errorf("after the last write scope %s answers version %d, want %d", sc, got, want)
		}
	}
}
