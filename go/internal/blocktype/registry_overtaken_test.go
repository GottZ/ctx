package blocktype

import (
	"context"
	"fmt"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// Issue #754: the tenant cache of the registry is the cache config.Store had
// before #752. A build reads the tenant's rows and stores what it built. A
// tenant-scope type write commits and its NOTIFY invalidates the tenant
// (InvalidateTenant) at any point in between, or a Reload publishes a new
// base. The tests here build without a database (buildTenant): a build reads
// a row, can be held, and answers with what it read.

// cacheRegistry is a registry whose tenant builds call build and touch no
// database. The pool is any non-nil pool: it only opens the tenant path.
func cacheRegistry(t *testing.T, build func(scope string) (*Set, error)) *Registry {
	t.Helper()
	r := NewRegistry()
	r.pool.Store(new(pgxpool.Pool))
	prev := buildTenant
	buildTenant = func(_ *Registry, _ context.Context, _ *Set, _ *pgxpool.Pool, scope string) (*Set, error) {
		return build(scope)
	}
	t.Cleanup(func() { buildTenant = prev; publishHook = nil })
	return r
}

// heldBuild reads row at the start of a build. Its first call then signals
// enter and waits for release before it answers: the build that read the row
// before the write. Every later call answers at once.
func heldBuild(row *atomic.Pointer[Set], enter, release chan struct{}, calls *atomic.Int32) func(string) (*Set, error) {
	return func(string) (*Set, error) {
		read := row.Load()
		if calls.Add(1) == 1 {
			close(enter)
			<-release
		}
		return read, nil
	}
}

// TestRegistryOvertakenTenantBuildIsNotServed: a build that read the old row
// and stores after the write's InvalidateTenant must not be the set the next
// read answers with. Red on the base: the entry carried only the baseGen,
// which the invalidation leaves alone, so the old set answered every later
// read until the next invalidation of the tenant or the next Reload.
func TestRegistryOvertakenTenantBuildIsNotServed(t *testing.T) {
	ctx := context.Background()
	const scope = "acme"
	v1, v2 := builtinSet(), builtinSet()
	var row atomic.Pointer[Set]
	row.Store(v1)
	enter, release := make(chan struct{}), make(chan struct{})
	var calls atomic.Int32
	r := cacheRegistry(t, heldBuild(&row, enter, release, &calls))

	first := make(chan *Set, 1)
	go func() { first <- r.SnapshotForTenant(ctx, scope) }()
	<-enter
	row.Store(v2)             // the type write commits
	r.InvalidateTenant(scope) // and its NOTIFY arrives
	close(release)
	if got := <-first; got != v1 {
		t.Fatal("premise: the overtaken build answers the read that started it with what it read")
	}
	for i := range 3 {
		if got := r.SnapshotForTenant(ctx, scope); got != v2 {
			t.Fatalf("read %d after the invalidation answered the set the overtaken build read", i+1)
		}
	}
	if n := calls.Load(); n != 2 {
		t.Errorf("builds = %d, want 2 (the overtaken build and one rebuild, then the cache)", n)
	}
}

// TestRegistryReadAfterAWriteDoesNotJoinTheOvertakenBuild: a read that
// starts after the invalidation, or after a Reload, must build with what the
// write left instead of waiting for the build that read the rows before it.
// Red on the base: single-flight was keyed by the scope, so the read waited
// for the held build and answered the old set.
func TestRegistryReadAfterAWriteDoesNotJoinTheOvertakenBuild(t *testing.T) {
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
			enter, release := make(chan struct{}), make(chan struct{})
			var calls atomic.Int32
			r := cacheRegistry(t, heldBuild(&row, enter, release, &calls))

			first := make(chan *Set, 1)
			go func() { first <- r.SnapshotForTenant(ctx, scope) }()
			<-enter
			row.Store(v2)
			tc.write(r)

			later := make(chan *Set, 1)
			go func() { later <- r.SnapshotForTenant(ctx, scope) }()
			select {
			case got := <-later:
				if got != v2 {
					t.Error("read after the write answered the set the held build read")
				}
				close(release)
			case <-time.After(5 * time.Second):
				close(release)
				got := <-later
				t.Errorf("read after the write waited for the held build (old set answered: %v)", got == v1)
			}
			<-first
			if got := r.SnapshotForTenant(ctx, scope); got != v2 {
				t.Error("read after the held build finished answered the set it read")
			}
		})
	}
}

// TestRegistryNoReaderSeesAWriteOlderThanItsStart: many readers and writers
// on a few tenants. A writer commits a new version of a tenant's row and then
// invalidates the tenant; a reader notes the highest version whose
// invalidation had finished before it started and checks the set it gets is
// at least that version. After the last write every tenant answers its last
// version. The build reads the row first and yields before it answers, so
// builds overlap writes. Red on the base.
func TestRegistryNoReaderSeesAWriteOlderThanItsStart(t *testing.T) {
	ctx := context.Background()
	scopes := []string{"t0", "t1", "t2", "t3"}
	writes := 400
	if testing.Short() {
		writes = 150
	}
	const writers, readers = 6, 12

	type scopeState struct {
		row  atomic.Int64
		done atomic.Int64
		mu   sync.Mutex
	}
	state := map[string]*scopeState{}
	for _, sc := range scopes {
		state[sc] = &scopeState{}
	}
	var sets sync.Map // *Set -> int64
	r := cacheRegistry(t, func(sc string) (*Set, error) {
		v := state[sc].row.Load()
		for range 4 {
			runtime.Gosched()
		}
		s := builtinSet()
		sets.Store(s, v)
		return s, nil
	})
	versionOf := func(s *Set) int64 {
		v, ok := sets.Load(s)
		if !ok {
			return 0
		}
		return v.(int64)
	}

	var stop atomic.Bool
	var stale atomic.Int64
	var firstStale atomic.Value
	var rwg sync.WaitGroup
	for rd := range readers {
		rwg.Add(1)
		go func() {
			defer rwg.Done()
			for i := 0; !stop.Load(); i++ {
				sc := scopes[(rd+i)%len(scopes)]
				lo := state[sc].done.Load()
				if got := versionOf(r.SnapshotForTenant(ctx, sc)); got < lo {
					if stale.Add(1) == 1 {
						firstStale.Store(fmt.Sprintf("tenant %s: read version %d after the invalidation of version %d had finished", sc, got, lo))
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
				v := st.row.Add(1)
				st.mu.Unlock()
				r.InvalidateTenant(sc)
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
		t.Errorf("%d reads answered a version older than one whose invalidation had finished before the read started; first: %s", n, firstStale.Load())
	}
	for _, sc := range scopes {
		want := state[sc].row.Load()
		if got := versionOf(r.SnapshotForTenant(ctx, sc)); got != want {
			t.Errorf("after the last write tenant %s answers version %d, want %d", sc, got, want)
		}
	}
}
