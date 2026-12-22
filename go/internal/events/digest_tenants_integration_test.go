//go:build integration

// Issue #525, the background digest over several tenants: a failed read of the
// tenant register forgets nobody and loses no write, a run is made for the
// tenant that needs it and for no other, and a held tenant whose generation
// cannot be built is not built on every tick.
//
//	go test -tags=integration ./internal/events/ -run 'TestDigestTenants' -count=1 -v
package events

import (
	"context"
	"errors"
	"maps"
	"slices"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/blocktype"
	"github.com/GottZ/ctx/internal/config"
	"github.com/GottZ/ctx/internal/digest"
	"github.com/GottZ/ctx/internal/store"
)

// digestRuns replaces the digest by a count per tenant: the runs of scope fail
// with the SQLSTATE fail names for it, the others succeed. windows, when not
// nil, takes the read window of each tenant's last run.
func digestRuns(s *Scheduler, fail map[string]string, windows map[string][]string) map[string]int {
	runs := map[string]int{}
	s.runDigestFn = func(_ context.Context, _ *pgxpool.Pool, _ *blocktype.Registry, _, _, scope, _ string, window []string) (digest.Result, error) {
		runs[scope]++
		if windows != nil {
			windows[scope] = window
		}
		if code := fail[scope]; code != "" {
			return digest.Result{}, &pgconn.PgError{Code: code}
		}
		return digest.Result{}, nil
	}
	return runs
}

// tickAfterDebounce is the digest ticker's step once the debounce after the
// last write has passed.
func tickAfterDebounce(ctx context.Context, s *Scheduler) {
	s.mu.Lock()
	s.lastWriteAt = time.Now().Add(-2 * digestDebounce)
	s.mu.Unlock()
	s.digestTick(ctx)
}

func wantRuns(t *testing.T, when string, got, want map[string]int) {
	t.Helper()
	if !maps.Equal(got, want) {
		t.Errorf("%s: runs per tenant %v, want %v", when, got, want)
	}
}

// TestDigestTenantsAFailedRegisterReadForgetsNobody: two tenants beside the
// default one, one of them held. A block is written, and the digest that reads
// it cannot read the register (or the scopes of the tenants) once. Then the
// next tick runs the tenants the list missed, and the held one's failure,
// reported before, is not reported again. RED before: the run over the default
// tenant alone cleared the digest, so the others' maps missed the block until
// the next write, and the held tenant was forgotten, so its ERROR came again.
// The default tenant runs without its scopes meanwhile, over the raw
// read_scopes, which can name another tenant's: that run is not the tenant's,
// and the first list that has them runs it again over its own window. (Before,
// that map stood until the next write as well.)
func TestDigestTenantsAFailedRegisterReadForgetsNobody(t *testing.T) {
	const held, sound = "dtheld:main", "dtsound:main"
	for _, table := range []string{"context_tenants", "context_tenant_scopes"} {
		t.Run(table, func(t *testing.T) {
			s, pool, _, logs := holdFixture(t, "22021")
			ctx := context.Background()
			for slug, scope := range map[string]string{"dtheld": held, "dtsound": sound} {
				tn, err := store.CreateTenant(ctx, pool, slug, slug)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := store.AssignTenantScope(ctx, pool, tn.ID, scope, nil); err != nil {
					t.Fatal(err)
				}
			}
			s.backgroundTenantsFn = s.backgroundTenants // the register itself
			next := *s.cfg.Snapshot()
			next.Scheduler.ReadScopes = []string{"private", sound}
			if err := s.cfg.Replace(&next); err != nil {
				t.Fatal(err)
			}
			windows := map[string][]string{}
			runs := digestRuns(s, map[string]string{held: "22021"}, windows)

			s.NotifyWrite()
			tickAfterDebounce(ctx, s)
			wantRuns(t, "the first write", runs, map[string]int{store.GlobalScope: 1, held: 1, sound: 1})

			rename := func(from, to string) {
				t.Helper()
				if _, err := pool.Exec(ctx, `ALTER TABLE `+from+` RENAME TO `+to); err != nil {
					t.Fatal(err)
				}
			}
			rename(table, table+"_away")
			s.NotifyWrite()
			tickAfterDebounce(ctx, s)
			_, stamped, _ := s.LastArmRuns()
			tickAfterDebounce(ctx, s)
			if _, again, _ := s.LastArmRuns(); !again.Equal(stamped) {
				t.Error("a tick that ran nobody counts as a digest run")
			}
			wantRuns(t, "a write while "+table+" cannot be read", runs, map[string]int{store.GlobalScope: 2, held: 1, sound: 1})
			if !digestPending(s) {
				t.Error("the digest is no longer pending, and two tenants have not read the write")
			}
			if n := logs.count("level=WARN", "digest ran without every tenant's scopes"); n != 1 {
				t.Errorf("two ticks over a register that cannot be read logged it %d times, want 1", n)
			}
			rename(table+"_away", table)
			tickAfterDebounce(ctx, s)
			wantRuns(t, "the tick after it can be read again", runs, map[string]int{store.GlobalScope: 3, held: 2, sound: 2})
			if w := windows[store.GlobalScope]; !slices.Equal(w, []string{"private"}) {
				t.Errorf("the default tenant's map is over %q in the end, want its own scope of the read scopes", w)
			}
			if digestPending(s) {
				t.Error("still pending after every tenant ran")
			}
			if n := logs.count("level=ERROR", "cannot store"); n != 1 {
				t.Errorf("the held tenant's failure was reported %d times without a success between, want 1", n)
			}
		})
	}
}

// TestDigestTenantsTheDefaultAloneWithoutItsScopes: with the default tenant
// alone, a failed read of its scopes gives a list of one that misses nobody by
// name. Its run over the raw read_scopes is not the tenant's own here either.
func TestDigestTenantsTheDefaultAloneWithoutItsScopes(t *testing.T) {
	s, pool, _, _ := holdFixture(t, "22021")
	ctx := context.Background()
	s.backgroundTenantsFn = s.backgroundTenants
	next := *s.cfg.Snapshot()
	next.Scheduler.ReadScopes = []string{"private", "dtsound:main"}
	if err := s.cfg.Replace(&next); err != nil {
		t.Fatal(err)
	}
	windows := map[string][]string{}
	runs := digestRuns(s, nil, windows)
	if _, err := pool.Exec(ctx, `ALTER TABLE context_tenant_scopes RENAME TO context_tenant_scopes_away`); err != nil {
		t.Fatal(err)
	}
	s.NotifyWrite()
	tickAfterDebounce(ctx, s)
	if !digestPending(s) || runs[store.GlobalScope] != 1 {
		t.Errorf("after a run without the tenant's scopes: pending %v, %d runs; want true, 1", digestPending(s), runs[store.GlobalScope])
	}
	if _, err := pool.Exec(ctx, `ALTER TABLE context_tenant_scopes_away RENAME TO context_tenant_scopes`); err != nil {
		t.Fatal(err)
	}
	tickAfterDebounce(ctx, s)
	tickAfterDebounce(ctx, s)
	if w := windows[store.GlobalScope]; !slices.Equal(w, []string{"private"}) || runs[store.GlobalScope] != 2 || digestPending(s) {
		t.Errorf("with its scopes again: window %q, %d runs, pending %v; want its own, 2, false", w, runs[store.GlobalScope], digestPending(s))
	}
}

// TestDigestTenantsRunsOnlyWhoNeedsIt: a setting of a held tenant gives that
// tenant one more run and no other, a setting of a tenant that is not held
// starts nothing, and a failure that is retried is no run of the tenants that
// succeeded. RED before: each of them ran the digest of every tenant.
func TestDigestTenantsRunsOnlyWhoNeedsIt(t *testing.T) {
	s, _, _, _ := holdFixture(t, "22021")
	ctx := context.Background()
	const held, sound = "dtheld:main", "dtsound:main"
	s.backgroundTenantsFn = func(context.Context) []backgroundTenant {
		return []backgroundTenant{{scope: store.GlobalScope}, {scope: held, owned: []string{held}}, {scope: sound, owned: []string{sound}}}
	}
	s.cfg.SetOverlay(func(_ context.Context, base *config.Config, _ string) (*config.Config, error) {
		own := *base
		return &own, nil
	})
	fail := map[string]string{held: "22021"}
	runs := digestRuns(s, fail, nil)

	s.NotifyWrite()
	tickAfterDebounce(ctx, s)
	tickAfterDebounce(ctx, s)
	wantRuns(t, "a write", runs, map[string]int{store.GlobalScope: 1, held: 1, sound: 1})

	s.cfg.InvalidateTenant(sound) // a setting of the tenant that is not held
	tickAfterDebounce(ctx, s)
	wantRuns(t, "a setting of a tenant that is not held", runs, map[string]int{store.GlobalScope: 1, held: 1, sound: 1})

	fail[held] = "40P01" // the run the setting gives meets a deadlock, and is retried
	s.cfg.InvalidateTenant(held)
	tickAfterDebounce(ctx, s)
	tickAfterDebounce(ctx, s)
	wantRuns(t, "a setting of the held tenant, and a retry", runs, map[string]int{store.GlobalScope: 1, held: 3, sound: 1})

	delete(fail, held)
	tickAfterDebounce(ctx, s)
	tickAfterDebounce(ctx, s)
	wantRuns(t, "its success", runs, map[string]int{store.GlobalScope: 1, held: 4, sound: 1})

	s.NotifyWrite()
	tickAfterDebounce(ctx, s)
	wantRuns(t, "the next write", runs, map[string]int{store.GlobalScope: 2, held: 5, sound: 2})
}

// TestDigestTenantsAFailingBuildIsNotRepeatedOnEveryTick: the generation of a
// held tenant cannot be built. A minute of ticks builds it once, starts no
// digest, and once it can be built the tenant gets the run its setting owes it.
// RED before: one build per tick, twelve a minute.
func TestDigestTenantsAFailingBuildIsNotRepeatedOnEveryTick(t *testing.T) {
	s, _, _, _ := holdFixture(t, "22021")
	ctx := context.Background()
	const held = "dtheld:main"
	s.backgroundTenantsFn = func(context.Context) []backgroundTenant {
		return []backgroundTenant{{scope: held, owned: []string{held}}}
	}
	builds, broken := 0, false
	s.cfg.SetOverlay(func(_ context.Context, base *config.Config, _ string) (*config.Config, error) {
		builds++
		if broken {
			return nil, errors.New("the tenant's settings cannot be read")
		}
		own := *base
		return &own, nil
	})
	runs := digestRuns(s, map[string]string{held: "22021"}, nil)
	s.NotifyWrite()
	tickAfterDebounce(ctx, s)

	broken, builds = true, 0
	s.cfg.InvalidateTenant(held) // a setting was written, and cannot be read back
	const ticks = int(digestDebounce / (5 * time.Second))
	for range ticks {
		tickAfterDebounce(ctx, s)
	}
	if builds != 1 {
		t.Errorf("%d ticks built the held tenant's generation %d times, want 1", ticks, builds)
	}
	wantRuns(t, "a generation that cannot be built", runs, map[string]int{held: 1})

	broken = false
	s.cfg.SnapshotForTenant(ctx, held) // any other reader of the tenant's settings builds it
	tickAfterDebounce(ctx, s)
	wantRuns(t, "the generation is there again", runs, map[string]int{held: 2})
}
