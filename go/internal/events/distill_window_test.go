package events

import (
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/GottZ/ctx/internal/backends"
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
	if n := distillGroupSize(dvItems(5, 4000), promptguard.BudgetDistill); n != 5 {
		t.Errorf("the default group of prose at the ceiling: %d items, want 5", n)
	}
	for _, window := range []int{16384, 8192, 4096, 2048} {
		budget := promptguard.RuneBudget(window)
		n := distillGroupSize(items, budget)
		if n < 1 || n > len(items) {
			t.Fatalf("window %d: group of %d", window, n)
		}
		cut := func(k int) bool {
			for _, body := range distillBodies() {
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
