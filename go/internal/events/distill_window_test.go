package events

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/dispatch"
	"github.com/GottZ/ctx/internal/promptguard"
)

// Issue #745: the distill prompt is held to the window of the rows that
// serve it. A chunk its prompt leaves out is booked as processed and never
// comes back, so the group is sized to the budget before the call.

// distillWindowPool is a pool whose digest rows declare the given windows; a
// negative one is an external row's.
func distillWindowPool(windows ...int) *backends.Pool {
	rows := make([]backends.Backend, len(windows))
	for i, w := range windows {
		rows[i] = dvRow("row"+strings.Repeat("i", i), "http://unused", 100-i, nil)
		rows[i].NumCtx = max(w, -w)
		if w < 0 {
			rows[i].Locality = backends.LocalityExternal
		}
	}
	p := backends.NewPool(nil, nil)
	p.SeedSnapshotForTest(rows)
	return p
}

// TestDistillPromptBudgetReadsTheRowsOfTheCall: the largest window lowers
// the ceiling, a row without one counts with the operator's fallback,
// and an external row, which this call never walks (LocalOnly), does not count.
func TestDistillPromptBudgetReadsTheRowsOfTheCall(t *testing.T) {
	for _, tc := range []struct {
		name     string
		pool     *backends.Pool
		fallback int
		want     int
	}{
		{"large window", distillWindowPool(393216), 0, promptguard.BudgetDistill},
		{"small window behind a large one", distillWindowPool(393216, 8192), 0, promptguard.BudgetDistill},
		{"small windows", distillWindowPool(4096, 8192), 0, promptguard.RuneBudget(8192)},
		{"no window", distillWindowPool(0), 0, promptguard.BudgetDistill},
		{"no window, fallback", distillWindowPool(0), 8192, promptguard.RuneBudget(8192)},
		{"external row beside a small one", distillWindowPool(-393216, 8192), 0, promptguard.RuneBudget(8192)},
	} {
		if got := distillPromptBudget(tc.pool, tc.fallback); got != tc.want {
			t.Errorf("%s: budget %d, want %d", tc.name, got, tc.want)
		}
	}
}

// TestDistillGroupIsWhatThePromptHoldsWhole: a group is the longest prefix
// that no rendering of the call cuts, never less than one item; at the
// ceiling the default group of prose is taken whole.
func TestDistillGroupIsWhatThePromptHoldsWhole(t *testing.T) {
	items := dvItems(5, 1500)
	bodies := []string{distillSystemPrompt, distillVariants["source-language"]}
	if n := distillGroupSize(dvItems(5, 4000), bodies, promptguard.BudgetDistill); n != 5 {
		t.Errorf("the default group of prose at the ceiling: %d items, want 5", n)
	}
	for _, window := range []int{16384, 8192, 4096, 2048} {
		budget := promptguard.RuneBudget(window)
		n := distillGroupSize(items, bodies, budget)
		if n < 1 || n > len(items) {
			t.Fatalf("window %d: group of %d", window, n)
		}
		cut := func(k int) bool {
			for _, body := range bodies {
				system, user, _, rep, err := distillBuildPromptWith(items[:k], body, dvNonce, budget)
				if err != nil || rep.Cut() {
					return true
				}
				if got := utf8.RuneCountInString(system) + utf8.RuneCountInString(user); got > budget {
					t.Errorf("window %d, %d items: %d runes over the budget of %d", window, k, got, budget)
				}
			}
			return false
		}
		if n > 1 && cut(n) {
			t.Errorf("window %d: a group of %d is cut", window, n)
		}
		if n < len(items) && !cut(n+1) {
			t.Errorf("window %d: a group of %d, and %d items are held whole too", window, n, n+1)
		}
	}
}

// TestDistillWaitsForTheVariantItsRowsPick (#745): a chunk the body shows
// whole and the longer variant of the row does not lacks a window like one no
// rendering holds; where no row picks the variant it does not count, and at
// the ceiling nothing waits.
func TestDistillWaitsForTheVariantItsRowsPick(t *testing.T) {
	const window = 2700
	budget := promptguard.RuneBudget(window)
	body, variant := utf8.RuneCountInString(distillSystemPrompt), utf8.RuneCountInString(distillVariants["source-language"])
	if variant <= body {
		t.Fatalf("premise: the variant (%d runes) is longer than the body (%d)", variant, body)
	}
	// The longest chunk the body still shows whole.
	n := budget
	for distillCuts(dvItems(1, n), distillSystemPrompt, budget) {
		n--
	}
	group := dvItems(1, n)
	pool := func(picks map[string]string) *backends.Pool {
		b := dvRow("row", "http://unused", 1, picks)
		b.NumCtx = window
		p := backends.NewPool(nil, nil)
		p.SeedSnapshotForTest([]backends.Backend{b})
		return p
	}
	picked := distillBodies(pool(map[string]string{promptDistill.ID: "source-language"}), 0, budget)
	if len(picked) != 2 || !distillLacksWindow(group, picked, budget) {
		t.Errorf("%d bodies, the row that picks the variant: lacks a window %v; want it to wait", len(picked), distillLacksWindow(group, picked, budget))
	}
	plain := distillBodies(pool(nil), 0, budget)
	if len(plain) != 1 || distillLacksWindow(group, plain, budget) {
		t.Errorf("%d bodies, the row without the variant: lacks a window %v; want the call", len(plain), distillLacksWindow(group, plain, budget))
	}
	// The variant of a smaller row beside the one that sized the prompt is
	// never sent a prompt it does not show whole.
	small, large := dvRow("small", "http://unused", 2, map[string]string{promptDistill.ID: "source-language"}), dvRow("large", "http://unused", 1, nil)
	small.NumCtx, large.NumCtx = window/2, window
	both := backends.NewPool(nil, nil)
	both.SeedSnapshotForTest([]backends.Backend{small, large})
	if bodies := distillBodies(both, 0, budget); len(bodies) != 1 {
		t.Errorf("%d bodies beside a small row with a variant, want the body alone", len(bodies))
	}
	if distillLacksWindow(group, picked, promptguard.BudgetDistill) {
		t.Error("the ceiling holds the group, and it waits")
	}
}

// TestDistillBooksNothingWhereNoRowHoldsThePrompt (#745): the pool changed
// between the budget and the call, and no row holds the prompt that was built.
// No call goes out, and the tick ends without a call counted, a group booked
// or a fault of the breaker.
func TestDistillBooksNothingWhereNoRowHoldsThePrompt(t *testing.T) {
	e := newDVEngine(t, http.StatusOK, `{"insights":[]}`)
	row := dvRow("row", e.srv.URL, 1, nil)
	row.NumCtx = 2048
	bpool := backends.NewPool(nil, nil)
	bpool.SeedSnapshotForTest([]backends.Backend{row})
	d := dispatch.New(nil, dispatch.DefaultSettings())
	t.Cleanup(d.Close)
	s := &Scheduler{backendPool: bpool, distillBreak: &distillBreaker{}, dispatcher: d}
	res := &distillExtractResult{rejects: map[string]int{}, g3: map[string]int{}}
	tick := distillTick{opts: distillCallOpts{numPredict: 512, timeout: 5 * time.Second, breakerFailures: 1, breakerCooldown: time.Minute}}
	stop := s.distillOneCall(context.Background(), tick, dvItems(3, 3000), promptguard.BudgetDistill, res, &distillRuneMeter{})
	if stop != distillSkipBudget || res.calls != 0 || s.distillBreak.open(time.Now()) {
		t.Errorf("stop %q, %d calls, breaker open %v; want %q, none, closed", stop, res.calls, s.distillBreak.open(time.Now()), distillSkipBudget)
	}
}
