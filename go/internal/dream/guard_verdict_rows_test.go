package dream

import (
	"strings"
	"testing"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/promptguard"
)

// TestGuardVerdictRows: which rows of a chain a pair goes to and how long its
// prompt may be (issue #674): under the ceiling every row, above it the rows
// whose window holds the pair beside the answer, and where none does every
// row at the ceiling.
func TestGuardVerdictRows(t *testing.T) {
	row := func(name string, window int) backends.Backend {
		return backends.Backend{Name: name, NumCtx: window, ModelMap: map[string]backends.ModelSpec{"default": {Model: "m"}}}
	}
	noModel := row("no-model", 1<<20)
	noModel.ModelMap = nil
	chain := []backends.Backend{row("none", 0), row("small", 32768), noModel, row("large", 131072), row("huge", 1<<20)}
	ceiling := promptguard.BudgetGuardVerdict
	fits := func(window int) int { return promptguard.RuneBudget(window - guardVerdictMaxTokens) }
	all := "none,small,no-model,large,huge"
	for _, tc := range []struct {
		name            string
		whole, fallback int
		rows            string
		budget          int
	}{
		{"at the ceiling", ceiling, 0, all, ceiling},
		{"over it, all that declare enough", ceiling + 1, 0, "small,large,huge", fits(32768)},
		{"at the small window's room", fits(32768), 0, "small,large,huge", fits(32768)},
		{"one rune over it", fits(32768) + 1, 0, "large,huge", fits(131072)},
		{"only the largest", fits(131072) + 1, 0, "huge", fits(1 << 20)},
		{"no row holds it", fits(1<<20) + 1, 0, all, ceiling},
		{"the operator's window for a row without one", fits(131072), 131072, "none,large,huge", fits(131072)},
		{"a fallback that is too small", fits(32768) + 1, 32768, "large,huge", fits(131072)},
	} {
		r := &Router{WindowFallback: tc.fallback}
		rows, budget := r.verdictRows(chain, tc.whole)
		var names []string
		for _, b := range rows {
			names = append(names, b.Name)
		}
		if got := strings.Join(names, ","); got != tc.rows || budget != tc.budget {
			t.Errorf("%s (%d runes): rows %s at %d runes, want %s at %d", tc.name, tc.whole, got, budget, tc.rows, tc.budget)
		}
	}
	if rows, budget := (&Router{}).verdictRows(nil, ceiling+1); len(rows) != 0 || budget != ceiling {
		t.Errorf("an empty chain: %d rows at %d runes, want none at the ceiling", len(rows), budget)
	}
}

// TestGuardVerdictPromptShowsAPairThatFitsWhole: at the budget a pair renders
// in, both contents are whole whatever their length, in both orders, and the
// pass counts what the prompt carries; one rune less and the pair is shown as
// measured, each content up to the cap.
func TestGuardVerdictPromptShowsAPairThatFitsWhole(t *testing.T) {
	for kind, unit := range budgetKinds {
		n, c := budgetVerdictBlock("n", unit, 1), budgetVerdictBlock("c", unit, 1) // 9 000 runes each
		n.Content = budgetText(unit, 20000)
		whole := guardVerdictWholeRunes(n, c, budgetNonce)
		for _, nFirst := range []bool{true, false} {
			system, user, nWhole, rep := guardVerdictPrompt(n, c, nFirst, budgetNonce, whole)
			if !nWhole || rep.Cut() || rep.Runes != whole || budgetRunes(system, user) != whole ||
				!strings.Contains(user, "Inhalt (20000 Zeichen):") || !strings.Contains(user, "Inhalt (9000 Zeichen):") {
				t.Errorf("%s, n first %v: N whole %v, report %+v, %d runes; want both contents whole in %d", kind, nFirst, nWhole, rep, budgetRunes(system, user), whole)
			}
			_, user, nWhole, _ = guardVerdictPrompt(n, c, nFirst, budgetNonce, whole-1)
			if nWhole || !strings.Contains(user, "Inhalt (20000 Zeichen, hier gekürzt):") {
				t.Errorf("%s, n first %v: one rune short of the pair, N whole %v; want it cut", kind, nFirst, nWhole)
			}
		}
	}
}
