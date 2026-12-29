package events

import (
	"fmt"
	"math"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/GottZ/ctx/internal/config"
	"github.com/GottZ/ctx/internal/derived"
	"github.com/GottZ/ctx/internal/distillsource"
	"github.com/GottZ/ctx/internal/promptguard"
)

// Issue #733, the static budget check of distill (V24 in config). It charged
// rows_per_call x max_row_runes plus a rule reserve of 400 runes, while the
// budget pass of distillBuildPromptWith charges the whole system prompt (body
// and rule, 2 062 runes; 2 272 for the variant source-language), each chunk's
// markup and Assemble's separator. So V24 accepted max_row_runes up to 4 720 at
// rows_per_call 5, and a batch of prose was cut from 4 263 (4 221 for the
// variant) on: the silently cut prompt V24 exists to refuse.

// v24Bodies are the system prompt bodies one call renders: the body and every
// variant, in a fixed order.
func v24Bodies() []struct{ name, body string } {
	out := []struct{ name, body string }{{"body", distillSystemPrompt}}
	names := make([]string, 0, len(distillVariants))
	for name := range distillVariants {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		out = append(out, struct{ name, body string }{name, distillVariants[name]})
	}
	return out
}

// v24Prose is n runes of prose: no marker token, nothing Neutralize changes, so
// it renders at its own length.
func v24Prose(n int) string {
	var b strings.Builder
	for b.Len() < n {
		b.WriteString("The deploy ran the migration and the result was green again. ")
	}
	return b.String()[:n]
}

// v24Items are rows chunks of prose of n runes each, one per block, so the
// part numbers run 1..rows. chunk is the reader's chunk index of every item.
func v24Items(rows, n, chunk int) []distillsource.Item {
	items := make([]distillsource.Item, rows)
	for i := range items {
		items[i] = distillsource.Item{
			Text:   v24Prose(n),
			Origin: distillsource.Origin{BlockID: fmt.Sprintf("019f5b5f-e51c-7a94-a374-%012d", i), ChunkIndex: chunk},
		}
	}
	return items
}

// v24Accepts reports whether the validator leaves the pair without an error
// on distill.rows_per_call, the field V24 reports on.
func v24Accepts(rows, maxRowRunes int) bool {
	c := config.Defaults()
	c.Distill.RowsPerCall = rows
	c.Distill.MaxRowRunes = maxRowRunes
	for _, is := range config.Validate(c) {
		if is.Field == "distill.rows_per_call" && is.Severity == config.SeverityError {
			return false
		}
	}
	return true
}

// v24Largest returns the largest n in [1, BudgetDistill] for which accepts
// holds, or 0 when it holds for none. accepts must be monotone: true up to the
// edge, false from there on.
func v24Largest(accepts func(int) bool) int {
	if !accepts(1) {
		return 0
	}
	lo, hi := 1, promptguard.BudgetDistill+1
	for hi-lo > 1 {
		mid := lo + (hi-lo)/2
		if accepts(mid) {
			lo = mid
		} else {
			hi = mid
		}
	}
	return lo
}

// TestDistillBudgetReservesCoverTheRendering holds V24's two reserves to what
// distillBuildPromptWith renders. It goes red the day the body, a variant (a
// new one included) or the markup of a chunk grows past its reserve.
//
// The system part is read off the rendering of the body and of every variant.
// The markup is read off a rendered chunk at its widest: the largest part
// number V24 accepts in any batch (rows_per_call at max_row_runes 1) and a
// chunk index of the widest decimal an int renders to. The part numbers before
// it go to chunks shorter than one quote, which take a number and stay out of
// the prompt, so the one chunk rendered is the last part.
func TestDistillBudgetReservesCoverTheRendering(t *testing.T) {
	quote := v24Prose(derived.MinQuoteRunes)
	for _, b := range v24Bodies() {
		system, _, _, rep, err := distillBuildPromptWith(v24Items(1, derived.MinQuoteRunes, 1), b.body, dvNonce, promptguard.BudgetDistill)
		if err != nil {
			t.Fatalf("%s: %v", b.name, err)
		}
		// What the budget pass charged for the rule part, read off its report.
		charged := -1
		for _, p := range rep.Parts {
			if p.Priority == promptguard.PriorityRule {
				charged = utf8.RuneCountInString(p.Payload)
			}
		}
		n := utf8.RuneCountInString(system)
		if charged != n {
			t.Errorf("%s: the budget pass charges %d runes for a system prompt of %d", b.name, charged, n)
		}
		if n > config.DistillSystemReserve {
			t.Errorf("%s: the system prompt renders %d runes, config.DistillSystemReserve is %d — V24 under-charges every batch",
				b.name, n, config.DistillSystemReserve)
		}
		t.Logf("system prompt %s: %d runes, reserve %d", b.name, n, config.DistillSystemReserve)
	}

	maxRows := v24Largest(func(r int) bool { return v24Accepts(r, 1) })
	if maxRows < 1 {
		t.Fatal("V24 accepts no batch at max_row_runes 1")
	}
	for _, chunk := range []int{1, math.MaxInt, math.MinInt} {
		items := v24Items(maxRows, 1, 1)
		items[maxRows-1].Text, items[maxRows-1].Origin.ChunkIndex = quote, chunk
		_, user, shown, _, err := distillBuildPromptWith(items, distillSystemPrompt, dvNonce, promptguard.BudgetDistill)
		if err != nil {
			t.Fatalf("chunk %d: %v", chunk, err)
		}
		attrs := fmt.Sprintf(`block="%d" chunk="%d"`, maxRows, chunk)
		if len(shown.text) != 1 || shown.belowFloor != maxRows-1 || !strings.Contains(user, attrs) {
			t.Fatalf("chunk %d: the probe did not render part %d alone (%d shown, %d below the floor, %q in the prompt: %v)",
				chunk, maxRows, len(shown.text), shown.belowFloor, attrs, strings.Contains(user, attrs))
		}
		markup := utf8.RuneCountInString(strings.TrimSuffix(user, "\n\n")) - utf8.RuneCountInString(quote)
		if markup > config.DistillChunkMarkupReserve {
			t.Errorf("part %d, chunk %d: the markup of a chunk renders %d runes, config.DistillChunkMarkupReserve is %d — V24 under-charges every row",
				maxRows, chunk, markup, config.DistillChunkMarkupReserve)
		}
		t.Logf("markup of part %d, chunk %d: %d runes, reserve %d", maxRows, chunk, markup, config.DistillChunkMarkupReserve)
	}
}

// TestDistillBudgetCheckAcceptsNoCutProse holds V24 to the rendering from both
// sides: at the largest max_row_runes V24 accepts, a batch of prose is not cut
// by distillBuildPromptWith, for the body and for every variant; one rune more
// and V24 refuses the write. The rows are rows_per_call chunks of different
// blocks (part numbers 1..rows) whose chunk index is the widest an int renders
// to, so every attribute of the markup is as wide as it can be.
//
// rows covers one chunk, the default batch, a two-digit part number and the
// largest batch V24 accepts with rows that can still hold a quote (a
// three-digit part number).
func TestDistillBudgetCheckAcceptsNoCutProse(t *testing.T) {
	maxRows := v24Largest(func(r int) bool { return v24Accepts(r, derived.MinQuoteRunes) })
	if maxRows < 100 {
		t.Fatalf("V24 accepts at most %d rows of %d runes; the case of a three-digit part number is gone, re-pick the rows",
			maxRows, derived.MinQuoteRunes)
	}
	for _, rows := range []int{1, config.Defaults().Distill.RowsPerCall, 10, maxRows} {
		maxRunes := v24Largest(func(n int) bool { return v24Accepts(rows, n) })
		if maxRunes < derived.MinQuoteRunes {
			t.Fatalf("rows %d: V24 accepts max_row_runes up to %d, below one quote (%d); the probe would render no chunk",
				rows, maxRunes, derived.MinQuoteRunes)
		}
		if v24Accepts(rows, maxRunes+1) {
			t.Errorf("rows %d: V24 accepts max_row_runes %d, one above the edge %d it found", rows, maxRunes+1, maxRunes)
		}
		items := v24Items(rows, maxRunes, math.MinInt)
		for _, b := range v24Bodies() {
			_, _, shown, rep, err := distillBuildPromptWith(items, b.body, dvNonce, promptguard.BudgetDistill)
			switch {
			case err != nil:
				t.Errorf("rows %d x %d runes, %s: %v", rows, maxRunes, b.name, err)
			case rep.Cut() || shown.belowFloor != 0 || len(shown.text) != rows:
				t.Errorf("rows %d x %d runes (V24 accepts it), %s: the prompt was cut: dropped %d, truncated %d, %d of %d chunks shown",
					rows, maxRunes, b.name, rep.Dropped, rep.Truncated, len(shown.text), rows)
			}
		}
	}
}
