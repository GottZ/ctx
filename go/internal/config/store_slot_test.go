package config

import (
	"context"
	"sync/atomic"
	"testing"

	"github.com/GottZ/ctx/internal/backends"
)

// Issue #754: a build checks its stamps and then stores its entry. The tests
// here hold a build between the two steps (publishHook), let an invalidation
// or a Replace land, and release it.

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

// TestStoreBuildPublishesTheStampsItStartedFrom: an invalidation or a Replace
// that lands between a build's stamp check and its store must leave an entry
// that no read serves, also for a read that found the slot before the
// invalidation removed it. The entry has to carry the stamps the build read
// before it read the rows. A build that read the stamps again at the store
// (the mutant of the independent check of #752) stamps the overtaken
// generation as current.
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
				t.Errorf("the overtaken build's entry is current in its slot (floor %q): a read that found the slot before the %s is served what the build read before it", floorOf(cfg, scope), tc.name)
			}
			if got := s.SnapshotForTenant(ctx, scope); got != high {
				t.Errorf("read after the %s: floor %q, want %q", tc.name, floorOf(got, scope), backends.SensPersonal)
			}
		})
	}
}
