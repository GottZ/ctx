package dream

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/llm"
	"github.com/GottZ/ctx/internal/promptguard"
)

// TestGuardVerdictWholeRows: a long pair goes whole to the rows whose own
// num_ctx holds it beside the answer at one token per byte (issue #674,
// review of PR #824), whatever its length: a row that declares none never
// counts.
func TestGuardVerdictWholeRows(t *testing.T) {
	row := func(name string, window int) backends.Backend {
		return backends.Backend{Name: name, NumCtx: window, ModelMap: map[string]backends.ModelSpec{"default": {Model: "m"}}}
	}
	noModel := row("no-model", 1<<20)
	noModel.ModelMap = nil
	chain := []backends.Backend{row("none", 0), row("small", 16384), noModel, row("large", 131072), row("huge", 1<<20)}
	for _, tc := range []struct {
		name string
		size int
		rows string
	}{
		{"what the small window holds", 16384 - 6000, "small,large,huge"},
		{"one byte more", 16384 - 6000 + 1, "large,huge"},
		{"what the large one holds", 131072 - 6000, "large,huge"},
		{"one byte more than that", 131072 - 6000 + 1, "huge"},
		{"no row holds it", 1 << 20, ""},
	} {
		var names []string
		for _, b := range verdictWholeRows(chain, tc.size) {
			names = append(names, b.Name)
		}
		if got := strings.Join(names, ","); got != tc.rows {
			t.Errorf("%s (%d bytes): rows %q, want %q", tc.name, tc.size, got, tc.rows)
		}
	}
}

// TestGuardVerdictWholeUnproven: what of an answer's usage speaks against a
// prompt of the whole form having been read whole.
func TestGuardVerdictWholeUnproven(t *testing.T) {
	call := verdictCall{system: "eins zwei", user: "drei vier\nfünf", whole: true} // five words
	row := &backends.Backend{NumCtx: 20000}
	for _, tc := range []struct {
		name           string
		prompt, answer int
		want           string
	}{
		{"one token a word", 5, 300, ""},
		{"fewer", 4, 300, "too_few_tokens"},
		{"none reported", 0, 300, "no_prompt_tokens"},
		{"up to the answer's room", 20000 - guardVerdictMaxTokens, 300, ""},
		{"one more", 20000 - guardVerdictMaxTokens + 1, 300, "over_window"},
		{"an answer longer than its room", 10000, 10001, "over_window"},
	} {
		if got := wholeUnproven(call, &llm.ChatResponse{PromptTokens: tc.prompt, EvalCount: tc.answer}, row); got != tc.want {
			t.Errorf("%s: %q, want %q", tc.name, got, tc.want)
		}
	}
	call.whole = false
	if got := wholeUnproven(call, &llm.ChatResponse{}, row); got != "" {
		t.Errorf("a call of the measured form: %q, want nothing asked of its usage", got)
	}
}

// TestGuardVerdictWholeRowParked: only a row an active disable profile keeps
// out of the chain is waited for: one the tenant can reach, trusted with the
// pair, on the role, switched on and with the window.
func TestGuardVerdictWholeRowParked(t *testing.T) {
	const size = 100000 // bytes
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
		if got := (&Router{Pool: p, Tenant: "mine"}).wholeRowParked(backends.SensInternal, size); got != tc.want {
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
			system, user, nWhole, rep := guardVerdictPrompt(n, c, nFirst, budgetNonce, true, promptguard.BudgetGuardVerdict)
			if !nWhole || rep.Err != nil || rep.Cut() || rep.Runes != budgetRunes(system, user) ||
				!strings.Contains(user, "Inhalt (20000 Zeichen):") || !strings.Contains(user, "Inhalt (9000 Zeichen):") {
				t.Errorf("%s, n first %v: N whole %v, report %+v, %d runes; want both contents whole", kind, nFirst, nWhole, rep, budgetRunes(system, user))
			}
			_, user, nWhole, _ = guardVerdictPrompt(n, c, nFirst, budgetNonce, false, promptguard.BudgetGuardVerdict)
			if nWhole || !strings.Contains(user, "Inhalt (20000 Zeichen, hier gekürzt):") || !strings.Contains(user, "Inhalt (9000 Zeichen, hier gekürzt):") {
				t.Errorf("%s, n first %v: N whole %v in the measured form, want both contents cut", kind, nFirst, nWhole)
			}
		}
	}
}

// TestGuardVerdictLongPairWithoutAChainWaits: with no backend for the pair a
// long N waits, also where its cut form has no room (an origin line over the
// ceiling; tags are cut since #745):
// a row that is away can hold the pair whole. A short N in that state has no
// room on any row and is recorded as not asked, as before.
func TestGuardVerdictLongPairWithoutAChainWaits(t *testing.T) {
	p := backends.NewPool(nil, nil)
	p.SeedSnapshotForTest(nil)
	r := &Router{Pool: p}
	for runes, noRoom := range map[int]bool{guardVerdictContentCap: true, guardVerdictContentCap + 1: false} {
		n, c := budgetVerdictBlock("n", "x", 1), budgetVerdictBlock("c", "x", 1)
		n.Content, n.Origin.Source = budgetText("x", runes), budgetText("x", promptguard.BudgetGuardVerdict)
		_, _, err := r.verdictCallOf(n, c, true, false, backends.SensInternal, budgetNonce)
		if err == nil || errors.Is(err, errVerdictNoRoom) != noRoom {
			t.Errorf("N of %d runes: %v, want no room %v", runes, err, noRoom)
		}
	}
}

// TestGuardVerdictCallCountsTheWholePrompt: what the window has to hold is
// the system prompt and the pair, by the byte: a window that is one byte
// short of both beside the answer gets the pair cut.
func TestGuardVerdictCallCountsTheWholePrompt(t *testing.T) {
	n, c := budgetVerdictBlock("n", budgetKinds["prose"], 1), budgetVerdictBlock("c", budgetKinds["prose"], 1)
	system, user, _, _ := guardVerdictPrompt(n, c, true, budgetNonce, true, promptguard.BudgetGuardVerdict)
	window := len(system) + len(user) + guardVerdictMaxTokens
	for _, tc := range []struct {
		window int
		whole  bool
	}{{window, true}, {window - 1, false}} {
		p := backends.NewPool(nil, nil)
		p.SeedSnapshotForTest([]backends.Backend{{ID: "b", Name: "b", Trust: backends.TrustFull, Roles: []string{backends.RoleDream},
			NumCtx: tc.window, ModelMap: map[string]backends.ModelSpec{"default": {Model: "m"}}, Enabled: true}})
		call, _, err := (&Router{Pool: p}).verdictCallOf(n, c, true, false, backends.SensInternal, budgetNonce)
		if err != nil || call.whole != tc.whole {
			t.Errorf("a window of %d for a prompt of %d bytes: whole %v (%v), want %v", tc.window, len(system)+len(user), call.whole, err, tc.whole)
		}
	}
}

// TestGuardVerdictWholePairKeepsItsTags (#674, #745): the whole form cuts
// nothing, the tag lists included, which the measured form may cut and whose
// pass counts them as parts of their own: a budget without them would cut C
// in a pair the audit calls whole.
func TestGuardVerdictWholePairKeepsItsTags(t *testing.T) {
	n, c := budgetVerdictBlock("n", budgetKinds["prose"], 1), budgetVerdictBlock("c", budgetKinds["prose"], 1)
	n.Content, c.Content = budgetText(budgetKinds["prose"], 20000), budgetText(budgetKinds["code"], 21000)
	for i := range 400 {
		n.Tags, c.Tags = append(n.Tags, fmt.Sprintf("n-tag-%03d-%s", i, budgetText("x", 60))), append(c.Tags, fmt.Sprintf("c-tag-%03d-%s", i, budgetText("y", 60)))
	}
	for _, nFirst := range []bool{true, false} {
		for _, budget := range []int{promptguard.BudgetGuardVerdict, promptguard.RuneBudget(8192), 0} {
			system, user, nWhole, rep := guardVerdictPrompt(n, c, nFirst, budgetNonce, true, budget)
			if !nWhole || rep.Err != nil || rep.Cut() || rep.Runes != budgetRunes(system, user) || strings.Contains(user, "gekürzt") ||
				!strings.Contains(user, c.Tags[399]) || !strings.Contains(user, n.Tags[399]) {
				t.Errorf("n first %v, a budget of %d handed in: N whole %v, report %+v, %d runes; want both blocks whole with every tag",
					nFirst, budget, nWhole, rep, budgetRunes(system, user))
			}
		}
	}
}

// TestGuardVerdictMeasuredFormCountsTheFloor (#745): a row that declares no
// window counts in the measured form with the operator's floor for such rows,
// and is left out of a call it does not hold with it; without a floor nothing
// says it cannot hold the pair, and it is asked.
func TestGuardVerdictMeasuredFormCountsTheFloor(t *testing.T) {
	n, c := budgetVerdictBlock("n", budgetKinds["prose"], 1), budgetVerdictBlock("c", budgetKinds["prose"], 1)
	n.Content, c.Content = budgetText(budgetKinds["prose"], guardVerdictContentCap), budgetText(budgetKinds["prose"], guardVerdictContentCap-1)
	r := windowRouter(0, 393216)
	for floor, want := range map[int]int{0: 2, 4096: 1} {
		r.WindowFallback = floor
		call, _, err := r.verdictCallOf(n, c, true, false, backends.SensInternal, budgetNonce)
		if err != nil || len(call.rows) != want || call.rows[len(call.rows)-1].NumCtx != 393216 {
			t.Errorf("a floor of %d: %d rows (%v), want %d with the declared one", floor, len(call.rows), err, want)
		}
	}
}
