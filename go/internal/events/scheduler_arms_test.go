package events

import (
	"context"
	"go/ast"
	"go/parser"
	"go/token"
	"slices"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/config"
	"github.com/GottZ/ctx/internal/dream"
	"github.com/GottZ/ctx/internal/llm"
	"github.com/GottZ/ctx/internal/store"
)

// TestArmGroupWait: wait joins the group, and at the end of its context names
// each arm still running once, however many goroutines it has.
func TestArmGroupWait(t *testing.T) {
	var g armGroup
	if left := g.wait(context.Background()); left != nil {
		t.Errorf("an empty group left %v", left)
	}
	release := make(chan struct{})
	for _, name := range []string{"dream", "dream", "a quick one", "backfill"} {
		g.start(name, func() {
			if name != "a quick one" {
				<-release
			}
		})
	}
	for { // the quick one returns by itself
		g.mu.Lock()
		n := len(g.running)
		g.mu.Unlock()
		if n == 2 {
			break
		}
	}
	over, cancel := context.WithCancel(context.Background())
	cancel()
	if left := g.wait(over); !slices.Equal(left, []string{"backfill", "dream"}) {
		t.Errorf("left at the end of the context: %v, want backfill and dream", left)
	}
	close(release)
	if left := g.wait(context.Background()); left != nil {
		t.Errorf("left after every arm returned: %v", left)
	}
}

// TestRunStartsItsArmsInAGroup: a goroutine Run starts with a bare go statement
// is one nobody waits for at the shutdown (issue #369, point 12).
func TestRunStartsItsArmsInAGroup(t *testing.T) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "scheduler.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, d := range file.Decls {
		fn, ok := d.(*ast.FuncDecl)
		if !ok || fn.Recv == nil || fn.Name.Name != "Run" {
			continue
		}
		found = true
		ast.Inspect(fn, func(n ast.Node) bool {
			if g, ok := n.(*ast.GoStmt); ok {
				t.Errorf("%s: Run starts a goroutine with go; start it with s.arms.start, so that Wait joins it", fset.Position(g.Pos()))
			}
			return true
		})
	}
	if !found {
		t.Fatal("scheduler.go declares no Run, nothing is checked")
	}
}

// TestDreamLoopStartsNoCycleAfterTheStop: the loop asked for the stop at its
// head alone, and a stop that came later in the turn, in the inline backfill,
// was followed by a cycle on a context of its own — one Run no longer waits
// for, and Wait would, to the end of its time.
func TestDreamLoopStartsNoCycleAfterTheStop(t *testing.T) {
	cfg := captureTestConfig(t, 12)
	bpool := backends.NewPool(nil, nil)
	bpool.SeedSnapshotForTest([]backends.Backend{dreamPoolRow("http://127.0.0.1:1", "dream-model")})
	s := NewScheduler(deadPool(t), config.NewStore(cfg), bpool, StartupConfig{})
	s.backgroundTenantsFn = func(context.Context) []backgroundTenant { return []backgroundTenant{{scope: store.GlobalScope}} }

	turn := func(stopInTheTurn bool) (cycles int) {
		ctx, stop := context.WithCancel(context.Background())
		defer stop()
		s.tenantFloorFn = func(ctx context.Context, cfg *config.Config, bt backgroundTenant) (config.ScopeFloor, error) {
			if stopInTheTurn {
				stop()
			}
			return configFloorOnly(ctx, cfg, bt)
		}
		s.runCycle = func(context.Context, *pgxpool.Pool, *dream.Router, llm.Options, dream.BackoffConfig, []string, dream.Throttle) (int, error) {
			cycles++
			stop()
			return 1, nil
		}
		s.runDreamLoop(ctx)
		return cycles
	}
	if n := turn(false); n != 1 {
		t.Fatalf("%d cycles in a turn without a stop, want 1: nothing is measured", n)
	}
	if n := turn(true); n != 0 {
		t.Errorf("%d cycles after the stop, want none", n)
	}
}
