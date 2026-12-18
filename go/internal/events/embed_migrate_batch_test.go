package events

// Unit gates of the parallel migration arm (embed-parallel, part B) without a
// database: the cursor that follows from a cycle's picks, the arm's
// parallelism from the head group's slots, and a round's plan.

import (
	"context"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/config"
	"github.com/GottZ/ctx/internal/dispatch"
	"github.com/GottZ/ctx/internal/dream"
	"github.com/GottZ/ctx/internal/embedcache"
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

// slotsFlip is a dispatcher whose slot report for a target changes after
// the first two reads (a policy reload in the middle of an admission).
type slotsFlip struct {
	*dispatch.Dispatcher
	reads atomic.Int32
}

func (f *slotsFlip) SlotsOf(string) int {
	if f.reads.Add(1) <= 2 {
		return 2
	}
	return 0
}

func budgetChain(t *testing.T, host string) []backends.Backend {
	t.Helper()
	p := backends.NewPool(nil, nil)
	p.SeedSnapshotForTest([]backends.Backend{{
		ID: "gpu", Name: "gpu", Host: host, Protocol: backends.ProtocolOllama,
		Trust: backends.TrustFull, Locality: "lan", Roles: []string{backends.RoleEmbed},
		ModelMap: map[string]backends.ModelSpec{"default": {Model: "m"}}, Priority: 5, Enabled: true,
	}})
	chain, err := p.Chain(backends.RoleEmbed, backends.SensPublic, "")
	if err != nil {
		t.Fatal(err)
	}
	return chain
}

// TestUnitBudgetWaitMissesNoGive (review of part B, finding 1): a round that
// found every share full and waits must be woken by a give that comes after
// its look and before its wait — before, the wake channel was taken only
// after the look, and such a give woke nobody: the round slept until the
// next give of any arm, for good when it was the last.
func TestUnitBudgetWaitMissesNoGive(t *testing.T) {
	const host = "http://gpu:1"
	d := dispatch.New(nil, dispatch.DefaultSettings())
	t.Cleanup(d.Close)
	o, _ := dispatch.NormalizeOrigin(host)
	d.UpdatePolicy(dispatch.Policy{Targets: map[string]dispatch.TargetPolicy{o: {Slots: 2}}})
	var b unitBudget
	if !b.take(o, 2) { // the share of a two-slot target (one unit) is held
		t.Fatal("seed take refused")
	}
	var once sync.Once
	unitBudgetWaitHook = func() { once.Do(func() { b.give(o, 1) }) } // the other round lets go right now
	t.Cleanup(func() { unitBudgetWaitHook = nil })
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_, units, release, err := acquireBackfillUnits(ctx, embedcache.Admission{Admitter: d, Class: dispatch.ClassBackground},
		budgetChain(t, host), "embed", 1, &b)
	if err != nil {
		t.Fatalf("the round slept through the give between its look and its wait: %v", err)
	}
	release()
	if units.count() != 1 || !b.room(o, 2) {
		t.Fatalf("units %d, room after release %v — want 1 and the share free again", units.count(), b.room(o, 2))
	}
}

// TestUnitBudgetCountsWhatItTook (review of part B, finding 7): the share a
// round took is given back in full, also when the target's slots change
// between two reads of the admission (a policy reload, the dispatcher's
// emergency stop) — before, the take counted under the first read and the
// round's account under the second, and the unit stayed counted for good.
func TestUnitBudgetCountsWhatItTook(t *testing.T) {
	const host = "http://gpu:2"
	f := &slotsFlip{Dispatcher: dispatch.New(nil, dispatch.DefaultSettings())}
	t.Cleanup(f.Close)
	var b unitBudget
	o, _ := dispatch.NormalizeOrigin(host)
	_, _, release, err := acquireBackfillUnits(context.Background(), embedcache.Admission{Admitter: f, Class: dispatch.ClassBackground},
		budgetChain(t, host), "embed", 1, &b)
	if err != nil {
		t.Fatal(err)
	}
	release()
	if !b.room(o, 2) {
		t.Fatalf("after the release the share still holds %d unit(s) — a unit leaked", b.held[o])
	}
}

// TestExtraUnitsLeaveOneUnitFree (review of #657, round 2, finding 3): a
// round takes more units of a target only while one stays free in the
// dispatcher's count, whoever holds the others — another background embed,
// a /v1 lease, an external weight. Before, the round counted only its own
// process's share (all slots but one): with one unit of four held by someone
// else it took the other three, and an interactive try found the target
// full ("target busy, would block").
func TestExtraUnitsLeaveOneUnitFree(t *testing.T) {
	const host = "http://gpu:4"
	d := dispatch.New(nil, dispatch.DefaultSettings())
	t.Cleanup(d.Close)
	o, _ := dispatch.NormalizeOrigin(host)
	d.UpdatePolicy(dispatch.Policy{Targets: map[string]dispatch.TargetPolicy{o: {Slots: 4}}})
	ctx := context.Background()
	heldOn := func() int {
		for _, ts := range d.Snapshot().Targets {
			if ts.Origin == o {
				return ts.Held
			}
		}
		return 0
	}
	// One unit held by someone outside the round's share.
	foreign, _, err := d.TryAcquire(ctx, dispatch.Request{Target: dispatch.Target{Origin: host}, Class: dispatch.ClassBackground, Role: "embed"})
	if err != nil {
		t.Fatalf("foreign lease: %v", err)
	}
	defer foreign.Release()

	var b unitBudget
	_, units, release, err := acquireBackfillUnits(ctx, embedcache.Admission{Admitter: d, Class: dispatch.ClassBackground},
		budgetChain(t, host), "embed", 3, &b)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if got, held := units.count(), heldOn(); got != 2 || held != 3 {
		t.Fatalf("the round holds %d unit(s), the target %d of 4 — want 2 and 3: one unit stays free", got, held)
	}
	// The free unit is there for the next request.
	l, _, err := d.TryAcquire(ctx, dispatch.Request{Target: dispatch.Target{Origin: host}, Class: dispatch.ClassBackground, Role: "embed"})
	if err != nil {
		t.Fatalf("the target's last unit is not free: %v", err)
	}
	l.Release()

	// Without anyone else on the target the round takes its share (three of
	// four) as before.
	release()
	foreign.Release()
	_, units2, release2, err := acquireBackfillUnits(ctx, embedcache.Admission{Admitter: d, Class: dispatch.ClassBackground},
		budgetChain(t, host), "embed", 3, &b)
	if err != nil {
		t.Fatal(err)
	}
	defer release2()
	if got := units2.count(); got != 3 {
		t.Fatalf("the round holds %d unit(s) on a target nobody else holds, want its share of 3", got)
	}
}

// TestBackfillArmWorkersWritesNoEmptyChainWarn (review of #657, round 2,
// finding 7): the backfill arm's workers past the first read the arm's
// parallelism every few seconds; with no embed backend that read went
// through Pool.Chain, which writes a WARN for every empty chain — four lines
// every five seconds on ctxd's pool, with nothing pending. The read asks the
// trust ceilings first, which log nothing.
func TestBackfillArmWorkersWritesNoEmptyChainWarn(t *testing.T) {
	logs := &lockedBuf{}
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	defer slog.SetDefault(prev)

	bp := backends.NewPool(nil, nil)
	bp.SeedSnapshotForTest(nil) // no embed backend at all
	s := NewScheduler(nil, config.NewStore(&config.Config{}), bp, StartupConfig{})
	for range 5 {
		if got := s.backfillArmWorkers(context.Background()); got != 1 {
			t.Fatalf("workers %d without an embed backend, want 1", got)
		}
	}
	if n := strings.Count(logs.String(), "backends: empty chain"); n != 0 {
		t.Fatalf("%d empty-chain WARN line(s) from five reads of the arm's parallelism, want none", n)
	}
}
