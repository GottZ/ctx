package events

import (
	"context"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/config"
	"github.com/GottZ/ctx/internal/dream"
	"github.com/GottZ/ctx/internal/llm"
	"github.com/jackc/pgx/v5/pgxpool"
)

// TestDreamWriteGatesTrackHotSettings pins the consumption site of the eight
// dream write gate keys that neither the config nor the dream package can see
// — the scheduler building the cycle's router — and that the read happens per
// cycle: generation A's gates reach cycle 1, a store.Replace strictly between
// the cycles puts generation B's gates on cycle 2, and the two routers do not
// share one value. What a router does with its gates down to the written row
// is TestDreamWriteGateSettingsSwitchTheWrite (integration).
//
// Mutations killed: newRouter without Gates (cycle 1 sees nil, the built-in
// gates), a router field read once at boot or hoisted out of the loop (cycle 2
// still sees A), DreamWriteGates handing out one shared pointer (the cycle-1
// router's gates change under it).
func TestDreamWriteGatesTrackHotSettings(t *testing.T) {
	gatesConfig := func(g config.DreamWriteGatesConfig) *config.Config {
		c := captureTestConfig(t, 12)
		c.Dream.WriteGates = g
		if issues := config.Validate(c); config.HasErrors(issues) {
			t.Fatalf("write-gate fixture is not Validate-clean: %+v", issues)
		}
		return c
	}
	cfgA := gatesConfig(config.DreamWriteGatesConfig{
		Topical: 0.61, Factual: 0.62, Causal: 0.63, Supersedes: 0.64, Recurrent: 0.65,
		DecideLink: 0.66, DecideSupersedes: 0.67, DecideRecurrent: 0.68,
	})
	cfgB := gatesConfig(config.Defaults().Dream.WriteGates)
	wantA := dream.WriteGates{
		Topical: 0.61, Factual: 0.62, Causal: 0.63, Supersedes: 0.64, Recurrent: 0.65,
		DecideLink: 0.66, DecideSupersedes: 0.67, DecideRecurrent: 0.68,
	}

	st := config.NewStore(cfgA)
	bpool := backends.NewPool(nil, nil)
	bpool.SeedSnapshotForTest([]backends.Backend{dreamPoolRow("http://dream.example", "dream-model-a")})
	s := NewScheduler(deadPool(t), st, bpool, StartupConfig{})
	s.tenantFloorFn = configFloorOnly // no database: the configuration's floor alone (issue #750)

	got := make(chan *dream.Router, 4)
	release := make(chan struct{})
	s.runCycle = func(_ context.Context, _ *pgxpool.Pool, r *dream.Router, _ llm.Options,
		_ dream.BackoffConfig, _ []string, _ dream.Throttle) (int, error) {
		got <- r
		<-release
		return 1, nil
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() {
		s.runDreamLoop(ctx)
		close(done)
	}()
	waitRouter := func(stage string) *dream.Router {
		t.Helper()
		select {
		case r := <-got:
			return r
		case <-time.After(15 * time.Second):
			t.Fatalf("%s: no dream cycle within 15s", stage)
			return nil
		}
	}

	r1 := waitRouter("cycle 1")
	if r1.Gates == nil || *r1.Gates != wantA {
		t.Fatalf("cycle 1: router gates %+v, want generation A %+v — the scheduler is not wiring the gate keys", r1.Gates, wantA)
	}
	if err := st.Replace(cfgB); err != nil {
		t.Fatalf("store.Replace(cfgB): %v", err)
	}
	release <- struct{}{}

	r2 := waitRouter("cycle 2")
	if r2.Gates == nil || *r2.Gates != dream.DefaultWriteGates() {
		t.Fatalf("cycle 2: router gates %+v, want generation B (the defaults) %+v", r2.Gates, dream.DefaultWriteGates())
	}
	if *r1.Gates != wantA || r1.Gates == r2.Gates {
		t.Fatalf("cycle 1's router gates moved with cycle 2's (%+v) — the two routers share one value", *r1.Gates)
	}

	cancel()
	release <- struct{}{}
	select {
	case <-done:
	case <-time.After(15 * time.Second):
		t.Fatal("dream loop did not exit after cancel")
	}
}
