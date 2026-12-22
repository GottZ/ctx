package dream

import (
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/GottZ/ctx/internal/llm"
	"github.com/GottZ/ctx/internal/promptguard"
)

// The second review of #743 (head 5bf0744b): what a budget pass left out is
// counted in full, and nothing that read a cut title counts as having read
// the whole of it.

// TestGuardVerdictSplitCountsCWhenItLeavesBothOut: a room below N's shortest
// cut leaves both contents out, and the report counts both, so the no-call
// warning names two omitted contents. Base (5bf0744b): the early return
// flagged C as dropped but counted N alone.
func TestGuardVerdictSplitCountsCWhenItLeavesBothOut(t *testing.T) {
	n, c := budgetVerdictBlock("n", budgetKinds["prose"], 1), budgetVerdictBlock("c", budgetKinds["prose"], 1)
	in, ic := verdictItem("neu", n, budgetNonce), verdictItem("kandidat", c, budgetNonce)
	fixed := promptguard.BudgetGuardVerdict - shortestVerdictRendering(in) + 1
	fn, fc, rep := splitVerdictRoom(fixed, in, ic, promptguard.BudgetGuardVerdict)
	if !fn.Dropped || !fc.Dropped {
		t.Fatalf("premise: N dropped %v, C dropped %v; want both left out", fn.Dropped, fc.Dropped)
	}
	if rep.Dropped != 2 || !slices.Equal(rep.DroppedRefs, []string{"neu", "kandidat"}) {
		t.Errorf("report dropped %d %v; want 2 [neu kandidat]", rep.Dropped, rep.DroppedRefs)
	}
}

// TestGuardVerdictNWithACutTitleIsNotWhole: a title past promptTitleRunes is
// cut in the reference lines, so the prompt did not show N whole and an
// answer on it may not archive N (eligible), as for a cut content. A title
// at the cap is shown whole and changes nothing. Base: N counted as whole
// whenever its content was.
func TestGuardVerdictNWithACutTitleIsNotWhole(t *testing.T) {
	archive := llm.Decision{Best: "A", Probs: map[string]float64{"A": 0.99, "F": 0.01}}
	for _, tc := range []struct {
		titleRunes int
		whole      bool
	}{{budgetTitleCap, true}, {promptTitleRunes + 1, false}} {
		n, c := budgetVerdictBlock("n", budgetKinds["prose"], tc.titleRunes), budgetVerdictBlock("c", budgetKinds["prose"], 1)
		n.Content = budgetText(budgetKinds["prose"], 200)
		c.Content = budgetText(budgetKinds["code"], 200)
		for _, nFirst := range []bool{true, false} {
			_, user, nWhole, rep := guardVerdictPrompt(n, c, nFirst, budgetNonce, false, promptguard.BudgetGuardVerdict)
			if user == "" || rep.Cut() {
				t.Fatalf("title of %d runes, n first %v: premise: a prompt with both contents whole, report %+v", tc.titleRunes, nFirst, rep)
			}
			if nWhole != tc.whole {
				t.Errorf("title of %d runes, n first %v: N whole %v, want %v", tc.titleRunes, nFirst, nWhole, tc.whole)
			}
			a := verdictAnswer{d: archive, thought: true, logprobs: true, nWhole: nWhole}
			if eligible(a) != tc.whole {
				t.Errorf("title of %d runes, n first %v: an archive answer is eligible %v, want %v", tc.titleRunes, nFirst, eligible(a), tc.whole)
			}
		}
	}
}

// TestTemporalReviewShowsTheWholeTitle: a review records its version over
// the title and content it read (store.PopulateTemporalReview), so the
// prompt shows the whole title, also one past the write path's 500 bytes (an
// issue's title is not held to them): a date behind rune 500 is read.
// Base: the title was cut at promptTitleRunes and the date was gone while the
// version counted as reviewed.
func TestTemporalReviewShowsTheWholeTitle(t *testing.T) {
	b := budgetBlock(0, budgetKinds["prose"], 1)
	b.Title = budgetText(budgetKinds["prose"], promptTitleRunes+20) + " am 2026-03-15"
	user, rep := temporalReviewPrompt(&b, promptguard.BudgetDreamEval)
	if user == "" || rep.Cut() {
		t.Fatalf("no whole prompt for a title of %d runes: report %+v", utf8.RuneCountInString(b.Title), rep)
	}
	if !strings.Contains(user, "Title: "+promptguard.GuardText(b.Title)+"\n") {
		t.Errorf("the prompt does not show the whole title (date 2026-03-15 shown: %v)", strings.Contains(user, "2026-03-15"))
	}
}

// TestTemporalReviewAsksNothingItWouldCut: a title that leaves the content
// all but a few runes of its rendering at temporalContentLimit gets no
// prompt: a review of a content the budget cut would be recorded as the
// review of the whole version. No call, the block stays due
// (ValidateTemporal). Base: the title was cut to promptTitleRunes and the
// review went out; a title the cut did not reach would have had the content
// cut and recorded.
func TestTemporalReviewAsksNothingItWouldCut(t *testing.T) {
	b := budgetBlock(0, budgetKinds["quote"], 1)
	content := budgetRunes(promptguard.GuardText(budgetText(budgetKinds["quote"], temporalContentLimit)))
	b.Title = budgetText(budgetKinds["prose"], promptguard.BudgetDreamEval-budgetRunes(temporalValidationPrompt)-content)
	user, rep := temporalReviewPrompt(&b, promptguard.BudgetDreamEval)
	if user != "" {
		t.Errorf("a prompt of %d runes (report %+v); want none: the content would be cut", budgetRunes(temporalValidationPrompt, user), rep)
	}
	if rep.Truncated != 1 || rep.Dropped != 0 {
		t.Errorf("premise: report %+v; want the content cut, not dropped", rep)
	}
}
