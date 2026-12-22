package dream

import (
	"errors"
	"strings"
	"testing"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/promptguard"
)

// TestGuardVerdictWholeRows: a long pair goes whole to the rows whose own
// num_ctx holds it beside the answer (issue #674), whatever its length: a
// small declared window is asked too where the pair is below the verdict's
// ceiling, and a row that declares none never counts.
func TestGuardVerdictWholeRows(t *testing.T) {
	row := func(name string, window int) backends.Backend {
		return backends.Backend{Name: name, NumCtx: window, ModelMap: map[string]backends.ModelSpec{"default": {Model: "m"}}}
	}
	noModel := row("no-model", 1<<20)
	noModel.ModelMap = nil
	chain := []backends.Backend{row("none", 0), row("small", 16384), noModel, row("large", 131072), row("huge", 1<<20)}
	holds := func(window int) int { return promptguard.RuneBudget(window - guardVerdictMaxTokens) }
	if holds(16384) >= promptguard.BudgetGuardVerdict {
		t.Fatalf("premise: the small window holds %d runes, want fewer than the ceiling of %d", holds(16384), promptguard.BudgetGuardVerdict)
	}
	for _, tc := range []struct {
		name  string
		runes int
		rows  string
	}{
		{"what the small window holds", holds(16384), "small,large,huge"},
		{"one rune more", holds(16384) + 1, "large,huge"},
		{"at the ceiling", promptguard.BudgetGuardVerdict, "large,huge"},
		{"what the large one holds", holds(131072), "large,huge"},
		{"one rune more than that", holds(131072) + 1, "huge"},
		{"no row holds it", holds(1<<20) + 1, ""},
	} {
		var names []string
		for _, b := range verdictWholeRows(chain, tc.runes) {
			names = append(names, b.Name)
		}
		if got := strings.Join(names, ","); got != tc.rows {
			t.Errorf("%s (%d runes): rows %q, want %q", tc.name, tc.runes, got, tc.rows)
		}
	}
}

// TestGuardVerdictWholeRowParked: only a row an active disable profile keeps
// out of the chain is waited for: one the tenant can reach, trusted with the
// pair, on the role, switched on and with the window.
func TestGuardVerdictWholeRowParked(t *testing.T) {
	const runes = 100000
	row := func(change func(*backends.Backend)) []backends.Backend {
		b := backends.Backend{ID: "large", Name: "large", Trust: backends.TrustFull, Roles: []string{backends.RoleDream},
			NumCtx: 131072, ModelMap: map[string]backends.ModelSpec{"default": {Model: "m"}}, Enabled: true}
		if change != nil {
			change(&b)
		}
		return []backends.Backend{b}
	}
	eject := map[string]string{"large": "eject"}
	for name, tc := range map[string]struct {
		change func(*backends.Backend)
		parked map[string]string
		want   bool
	}{
		"in an active profile":     {nil, eject, true},
		"in none":                  {nil, nil, false},
		"switched off as well":     {func(b *backends.Backend) { b.Enabled = false }, eject, false},
		"of another tenant":        {func(b *backends.Backend) { b.Scope = "other" }, eject, false},
		"not trusted with it":      {func(b *backends.Backend) { b.Trust = backends.TrustPublic }, eject, false},
		"of another role":          {func(b *backends.Backend) { b.Roles = []string{backends.RoleSynthesis} }, eject, false},
		"with too small a window":  {func(b *backends.Backend) { b.NumCtx = 32768 }, eject, false},
		"without a window":         {func(b *backends.Backend) { b.NumCtx = 0 }, eject, false},
		"without a model for role": {func(b *backends.Backend) { b.ModelMap = nil }, eject, false},
	} {
		p := backends.NewPool(nil, nil)
		p.SeedSnapshotDisabledByForTest(row(tc.change), tc.parked)
		if got := (&Router{Pool: p, Tenant: "mine"}).wholeRowParked(backends.SensInternal, runes); got != tc.want {
			t.Errorf("a row %s: parked %v, want %v", name, got, tc.want)
		}
	}
}

// TestGuardVerdictPromptWhole: asked for the pair whole, the prompt shows
// both contents whatever their length, in both orders, and the pass counts
// what it carries; otherwise each content is shown up to the measured cap.
func TestGuardVerdictPromptWhole(t *testing.T) {
	for kind, unit := range budgetKinds {
		n, c := budgetVerdictBlock("n", unit, 1), budgetVerdictBlock("c", unit, 1) // 9 000 runes each
		n.Content = budgetText(unit, 20000)
		for _, nFirst := range []bool{true, false} {
			system, user, nWhole, rep := guardVerdictPrompt(n, c, nFirst, budgetNonce, true)
			if !nWhole || rep.Err != nil || rep.Cut() || rep.Runes != budgetRunes(system, user) ||
				!strings.Contains(user, "Inhalt (20000 Zeichen):") || !strings.Contains(user, "Inhalt (9000 Zeichen):") {
				t.Errorf("%s, n first %v: N whole %v, report %+v, %d runes; want both contents whole", kind, nFirst, nWhole, rep, budgetRunes(system, user))
			}
			_, user, nWhole, _ = guardVerdictPrompt(n, c, nFirst, budgetNonce, false)
			if nWhole || !strings.Contains(user, "Inhalt (20000 Zeichen, hier gekürzt):") || !strings.Contains(user, "Inhalt (9000 Zeichen, hier gekürzt):") {
				t.Errorf("%s, n first %v: N whole %v in the measured form, want both contents cut", kind, nFirst, nWhole)
			}
		}
	}
}

// TestGuardVerdictLongPairWithoutAChainWaits: with no backend for the pair a
// long N waits, also where its cut form has no room (tags over the ceiling):
// a row that is away can hold the pair whole. A short N in that state has no
// room on any row and is recorded as not asked, as before.
func TestGuardVerdictLongPairWithoutAChainWaits(t *testing.T) {
	p := backends.NewPool(nil, nil)
	p.SeedSnapshotForTest(nil)
	r := &Router{Pool: p}
	for runes, noRoom := range map[int]bool{guardVerdictContentCap: true, guardVerdictContentCap + 1: false} {
		n, c := budgetVerdictBlock("n", "x", 1), budgetVerdictBlock("c", "x", 1)
		n.Content, n.Tags = budgetText("x", runes), []string{budgetText("x", promptguard.BudgetGuardVerdict)}
		_, _, err := r.verdictCallOf(n, c, true, false, backends.SensInternal, budgetNonce)
		if err == nil || errors.Is(err, errVerdictNoRoom) != noRoom {
			t.Errorf("N of %d runes: %v, want no room %v", runes, err, noRoom)
		}
	}
}
