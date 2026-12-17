package events

// Unit gates of the parallel migration arm (embed-parallel, part B) without a
// database: the cursor that follows from a cycle's picks, the arm's
// parallelism from the head group's slots, and a round's plan.

import (
	"context"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/dispatch"
	"github.com/GottZ/ctx/internal/dream"
)

func TestPickLedgerCursor(t *testing.T) {
	t0 := time.Date(2026, 12, 17, 0, 0, 0, 0, time.UTC)
	at := func(m int) time.Time { return t0.Add(time.Duration(m) * time.Minute) }
	ptr := func(tm time.Time) *time.Time { return &tm }
	eq := func(a, b *time.Time) bool { return sameCursor(a, b) }

	t.Run("done_in_order_moves_to_the_newest", func(t *testing.T) {
		l := newPickLedger(nil)
		for i, id := range []string{"a", "b", "c"} {
			l.picked(id, at(i+1))
			l.settle(id, at(i+1), true)
		}
		if c := l.cursor(); !eq(c, ptr(at(3))) || !l.drained() {
			t.Fatalf("cursor %v, drained %v; want %v, true", c, l.drained(), at(3))
		}
	})

	t.Run("an_older_open_pick_holds_the_cursor_below_it", func(t *testing.T) {
		start := at(0)
		l := newPickLedger(&start)
		l.picked("a", at(1)) // worker 1, still in its transaction
		l.picked("b", at(2)) // worker 2
		l.picked("c", at(3))
		l.settle("b", at(2), true)
		l.settle("c", at(3), true)
		if c := l.cursor(); !eq(c, &start) {
			t.Fatalf("cursor %v, want the start %v while a (older) is open", c, start)
		}
		if h := l.held(); len(h) != 1 || h[0] != "a" {
			t.Fatalf("held %v, want [a]", h)
		}
		l.settle("a", at(1), true)
		if c := l.cursor(); !eq(c, ptr(at(3))) {
			t.Fatalf("cursor %v after a is done, want %v", c, at(3))
		}
	})

	t.Run("a_block_back_in_the_queue_holds_the_cursor", func(t *testing.T) {
		l := newPickLedger(nil)
		l.picked("a", at(1))
		l.picked("b", at(2))
		l.picked("c", at(3))
		l.settle("a", at(1), true)
		l.settle("b", at(2), false) // returned or deferred: not done
		l.settle("c", at(3), true)
		if c := l.cursor(); !eq(c, ptr(at(1))) || l.drained() {
			t.Fatalf("cursor %v, drained %v; want %v (below b), false", c, l.drained(), at(1))
		}
		if h := l.held(); len(h) != 0 {
			t.Fatalf("held %v: a block back in the queue is no longer held (the next peek may take it)", h)
		}
		// A later round does b: the cursor goes on.
		l.picked("b", at(2))
		l.settle("b", at(2), true)
		if c := l.cursor(); !eq(c, ptr(at(3))) {
			t.Fatalf("cursor %v, want %v", c, at(3))
		}
	})

	t.Run("a_tie_with_an_open_block_is_not_passed", func(t *testing.T) {
		l := newPickLedger(nil)
		l.picked("a", at(1))
		l.picked("b", at(1)) // same created_at
		l.settle("a", at(1), true)
		if c := l.cursor(); c != nil {
			t.Fatalf("cursor %v: the pick reads created_at > cursor, so a cursor at the tie skips b", c)
		}
	})

	t.Run("rolled_back_round_keeps_its_blocks_open", func(t *testing.T) {
		l := newPickLedger(nil)
		l.picked("a", at(1))
		l.release([]string{"a"})
		if c := l.cursor(); c != nil || l.drained() || len(l.held()) != 0 {
			t.Fatalf("after a rollback: cursor %v, drained %v, held %v — want nil, false, none", c, l.drained(), l.held())
		}
	})
}

type fakeSlots map[string]int

func (f fakeSlots) Acquire(context.Context, dispatch.Request) (*dispatch.Lease, context.Context, error) {
	return nil, nil, nil
}

func (f fakeSlots) SlotsOf(origin string) int { return f[origin] }

func TestGroupWorkers(t *testing.T) {
	row := func(name, host string, prio int) backends.Backend {
		return backends.Backend{
			ID: name, Name: name, Host: host, Protocol: backends.ProtocolOllama,
			Trust: backends.TrustFull, Locality: "lan", Roles: []string{backends.RoleEmbed},
			ModelMap: map[string]backends.ModelSpec{"default": {Model: "m"}},
			Priority: prio, Enabled: true,
		}
	}
	// The chain as the pool hands it out: only pool rows share the load.
	pooled := func(rows ...backends.Backend) []backends.Backend {
		p := backends.NewPool(nil, nil)
		p.SeedSnapshotForTest(rows)
		chain, err := p.Chain(backends.RoleEmbed, backends.SensPublic, "")
		if err != nil {
			t.Fatal(err)
		}
		return chain
	}
	chain := pooled(
		row("spark2", "http://spark2:8081", 50),
		row("spark", "http://spark:8081", 50),
		row("hth", "http://hth:8081", 50),
		row("cloud", "http://cloud:443", 10), // lower priority: not in the head group
	)
	cases := []struct {
		name          string
		slots         fakeSlots
		workers, maxN int
	}{
		{"three_slot_targets", fakeSlots{"http://spark2:8081": 4, "http://spark:8081": 2, "http://hth:8081": 2}, 6, 3},
		{"one_pass_through", fakeSlots{"http://spark2:8081": 4, "http://spark:8081": 2}, 5, 3},
		{"no_slots_at_all", fakeSlots{}, 3, 1},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			w, n := groupWorkers(chain, "embed", c.slots)
			if w != c.workers || n != c.maxN {
				t.Fatalf("groupWorkers = %d workers, %d items; want %d, %d", w, n, c.workers, c.maxN)
			}
		})
	}
	// An admitter that does not tell slots counts every target as pass-through.
	if w, n := groupWorkers(chain, "embed", struct{ dispatch.Admitter }{}); w != 3 || n != 1 {
		t.Fatalf("without slot reports: %d workers, %d items; want 3, 1", w, n)
	}
	// Two rows on one target are one target.
	same := pooled(row("a", "http://gpu:1", 5), row("b", "http://gpu:1", 5))
	if w, n := groupWorkers(same, "embed", fakeSlots{"http://gpu:1": 2}); w != 2 || n != 1 {
		t.Fatalf("two rows on one target: %d workers, %d items; want 2, 1 (one of its two slots stays for interactive work)", w, n)
	}
}

func TestPlanRound(t *testing.T) {
	router := &dream.Router{}
	p := func(sens string, bytes int) migratePeeked {
		return migratePeeked{sens: sens, scope: "shared", textBytes: bytes}
	}
	cases := []struct {
		name     string
		peeked   []migratePeeked
		budget   int
		maxItems int
		want     int
	}{
		{"all_fit", []migratePeeked{p("internal", 400), p("internal", 400), p("internal", 400)}, 0, 4, 3},
		{"max_items", []migratePeeked{p("internal", 4), p("internal", 4), p("internal", 4)}, 0, 2, 2},
		{"budget_cuts", []migratePeeked{p("internal", 400), p("internal", 400), p("internal", 400)}, 250, 4, 2},
		{"first_always_even_over_budget", []migratePeeked{p("internal", 4000), p("internal", 4)}, 250, 4, 1},
		{"another_sensitivity_ends_the_list", []migratePeeked{p("internal", 4), p("personal", 4), p("internal", 4)}, 0, 4, 1},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if n, _ := planRound(router, c.peeked, c.budget, c.maxItems); n != c.want {
				t.Fatalf("planRound = %d, want %d", n, c.want)
			}
		})
	}
}

func TestUnitBudget(t *testing.T) {
	var b unitBudget
	const o = "http://gpu:1"
	// Four slots: three for the background, the fourth stays free.
	for i := range 3 {
		if !b.take(o, 4) {
			t.Fatalf("take %d of 3 refused", i+1)
		}
	}
	if b.take(o, 4) || b.room(o, 4) {
		t.Fatal("the fourth unit of a four-slot target went to the background")
	}
	wake := b.waitRoom()
	b.give(o, 1)
	select {
	case <-wake:
	default:
		t.Fatal("a give did not wake the rounds waiting for room")
	}
	if !b.room(o, 4) || !b.take(o, 4) {
		t.Fatal("no room after a give")
	}
	// One slot: the background may still take it (else nothing would run).
	if !b.take("http://one:1", 1) || b.take("http://one:1", 1) {
		t.Fatal("a one-slot target: want exactly one background unit")
	}
	// Pass-through (no slots) is not counted; a nil budget counts nothing.
	for range 10 {
		if !b.take("http://pass:1", 0) {
			t.Fatal("a pass-through target was counted")
		}
	}
	var nilBudget *unitBudget
	if !nilBudget.take(o, 4) || !nilBudget.room(o, 4) {
		t.Fatal("a nil budget refused")
	}
	nilBudget.give(o, 1)
}
