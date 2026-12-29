package dream

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/GottZ/ctx/internal/dispatch"
	"github.com/GottZ/ctx/internal/guard"
	"github.com/GottZ/ctx/internal/llm"
	"github.com/GottZ/ctx/internal/promptguard"
	"github.com/GottZ/ctx/internal/redact"
)

// The budget passes of the dream role from the inside (#733): what each pass
// measures is what its prompt carries, and what it leaves out is gone from
// everything that reads the answer, and counted.

// TestDreamEvalBudgetMeasuresTheRenderedPrompt: the pass's count of the
// prompt (Report.Runes) is the prompt's length, for every kind of text; a
// measure of anything but the rendering (the raw content, a header left out)
// drifts from it.
func TestDreamEvalBudgetMeasuresTheRenderedPrompt(t *testing.T) {
	for kind, unit := range budgetKinds {
		for _, titleRunes := range budgetTitleRunes {
			system, user, shown, rep := evalPrompt(budgetNonce, budgetBlock(0, unit, titleRunes), budgetCandidates(unit, titleRunes), promptguard.BudgetDreamEval)
			if rep.Err != nil || shown == 0 {
				t.Fatalf("%s, titles of %d: no candidate shown (%+v)", kind, titleRunes, rep)
			}
			if got := budgetRunes(system, user); got != rep.Runes {
				t.Errorf("%s, titles of %d: the pass counted %d runes, the prompt carries %d", kind, titleRunes, rep.Runes, got)
			}
			if sys, usr := buildEvalPromptWith(budgetNonce, budgetBlock(0, unit, titleRunes), budgetCandidates(unit, titleRunes), promptguard.BudgetDreamEval); sys != system || usr != user {
				t.Errorf("%s, titles of %d: buildEvalPromptWith renders another prompt than its pass", kind, titleRunes)
			}
		}
	}
}

// budgetProseUnits are prose: with spaces, which the content caps cut back to
// a word; without (a long compound, a script without spaces), which they cut
// at the cap itself; and at the escape density of the live corpus's 90th
// percentile (one of &<>"' in 67 characters, promptguard/budget.go).
var budgetProseUnits = []string{budgetKinds["prose"], "abcdefghij", strings.Repeat("a", 66) + `"`}

// TestDreamEvalBudgetSizesProse: the budget holds the prose worst case of all
// its caps without cutting anything: the source and MaxCandidatesPerKeyword x
// MaxKeywords candidates, every title at the write path's 500 bytes
// (promptTitleRunes), every category at the column's 100 characters, the
// contents at MaxContentLen and its half. 33 206 runes for prose without
// spaces (truncate cuts prose with spaces back to a word), 34 926 at the
// corpus's escape density. Sized with
// one-rune titles before (17 628 runes; review of #743): from titles of
// about 40 runes on, the pass left the last candidates of a full cycle out.
func TestDreamEvalBudgetSizesProse(t *testing.T) {
	for _, unit := range budgetProseUnits {
		cands := budgetCandidates(unit, budgetTitleCap)
		system, user, shown, rep := evalPrompt(budgetNonce, budgetBlock(0, unit, budgetTitleCap), cands, promptguard.BudgetDreamEval)
		if rep.Err != nil || rep.Cut() || shown != len(cands) {
			t.Errorf("prose %q at the caps: %d of %d candidates shown, report %+v; want all, nothing cut within %d",
				unit[:4], shown, len(cands), rep, promptguard.BudgetDreamEval)
		}
		t.Logf("prose %q at the caps renders %d of %d runes", unit[:4], budgetRunes(system, user), promptguard.BudgetDreamEval)
	}
}

// TestTemporalReviewCutsNoBlockOfTheStore: the temporal review holds the
// dream-eval ceiling, and every block the store can hold renders under it
// whole at the content cap, for every kind of text with the title at the
// write path's cap (quotes: 22 106 runes). A review records the version it
// read (store.PopulateTemporalReview); a cut would record a version whose
// tail it never read. Base (ceiling 20 000): quotes from titles of about 150
// runes on were cut.
func TestTemporalReviewCutsNoBlockOfTheStore(t *testing.T) {
	for kind, unit := range budgetKinds {
		for _, titleRunes := range []int{1, budgetTitleCap} {
			b := budgetBlock(0, unit, titleRunes)
			user, rep := temporalReviewPrompt(&b, promptguard.BudgetDreamEval)
			if user == "" || rep.Cut() {
				t.Errorf("%s, title of %d runes: report %+v (%d runes); want the content whole at its cap",
					kind, titleRunes, rep, budgetRunes(temporalValidationPrompt, user))
			}
		}
	}
}

// TestDreamEvalRequestLeavesOutWhatTheBudgetDrops: a candidate the budget
// leaves out is neither in the answer filter nor on the llmlog row, and is
// counted; the call archive keeps every candidate (the builder's inputs) and
// names all of them, since its inputs hold their text.
func TestDreamEvalRequestLeavesOutWhatTheBudgetDrops(t *testing.T) {
	src, cands := budgetBlock(0, budgetKinds["quote"], 1), budgetCandidates(budgetKinds["quote"], 1)
	req, err := buildEvalRequest(src, cands, 0, promptguard.BudgetDreamEval)
	if err != nil {
		t.Fatal(err)
	}
	shown := len(req.prompted)
	if shown == 0 || shown == len(cands) {
		t.Fatalf("the prompt shows %d of %d candidates; want the budget to leave some out", shown, len(cands))
	}
	var want, omitted []string
	for i, c := range cands {
		if i < shown {
			want = append(want, c.ID)
			if !strings.Contains(req.user, `<block id="`+c.ID+`"`) {
				t.Errorf("prompted candidate %s is not in the prompt", c.ID)
			}
			continue
		}
		omitted = append(omitted, c.ID)
		if strings.Contains(req.user, c.ID) {
			t.Errorf("omitted candidate %s is in the prompt", c.ID)
		}
	}
	if got := slices.Sorted(func(yield func(string) bool) {
		for id := range blockIDSet(req.prompted) {
			if !yield(id) {
				return
			}
		}
	}); !slices.Equal(got, want) {
		t.Errorf("answer filter %v, want the prompted candidates %v", got, want)
	}
	if !slices.Equal(req.blockIDs, append([]string{src.ID}, want...)) {
		t.Errorf("llmlog block ids %v, want the source and the prompted candidates", req.blockIDs)
	}
	all := []string{src.ID}
	for _, c := range cands {
		all = append(all, c.ID)
	}
	if !slices.Equal(req.archiveIDs, all) || len(req.candidates) != len(cands) {
		t.Errorf("archive ids %v and %d inputs, want every candidate", req.archiveIDs, len(req.candidates))
	}
	if req.budget.Dropped != len(omitted) || !slices.Equal(req.budget.DroppedRefs, omitted) {
		t.Errorf("report dropped %d %v, want %d %v", req.budget.Dropped, req.budget.DroppedRefs, len(omitted), omitted)
	}
	if req.budget.Dropped+req.budget.Truncated == 0 {
		t.Error("nothing counted for the llmlog row (metadata.promptguard_dropped)")
	}
}

// TestDreamEvalNoRoomIsErrEvalNoRoom: a source block the budget cannot hold
// (promptguard.ErrRuleOverBudget) and one that leaves no candidate room for a
// cut that keeps the floor are both ErrEvalNoRoom. Neither can come out of the
// store: a title is cut to promptTitleRunes, a category is at most 100
// characters, the content is cut to MaxContentLen, and the source part of
// the prompt then stays near 10 000 runes. The test builds them with a
// category no column holds.
func TestDreamEvalNoRoomIsErrEvalNoRoom(t *testing.T) {
	cands := budgetCandidates(budgetKinds["prose"], 1)
	over := budgetBlock(0, budgetKinds["quote"], 1)
	over.Category = budgetText(budgetKinds["quote"], promptguard.BudgetDreamEval/6+1)
	if _, err := buildEvalRequest(over, cands, 0, promptguard.BudgetDreamEval); !errors.Is(err, ErrEvalNoRoom) || !errors.Is(err, promptguard.ErrRuleOverBudget) {
		t.Errorf("source over the budget: %v, want ErrEvalNoRoom over promptguard.ErrRuleOverBudget", err)
	}
	// A category that leaves less room than one candidate at its floor needs.
	tight := budgetBlock(0, budgetKinds["quote"], 1)
	for n := 1; ; n++ {
		tight.Category = budgetText(budgetKinds["quote"], n)
		system, user, _, _ := evalPrompt(budgetNonce, tight, nil, promptguard.BudgetDreamEval)
		if budgetRunes(system, user) > promptguard.BudgetDreamEval-100 {
			break
		}
	}
	_, _, shown, rep := evalPrompt(budgetNonce, tight, cands, promptguard.BudgetDreamEval)
	if rep.Err != nil || shown != 0 {
		t.Fatalf("premise: the source fits and leaves no candidate (err %v, shown %d)", rep.Err, shown)
	}
	if _, err := buildEvalRequest(tight, cands, 0, promptguard.BudgetDreamEval); !errors.Is(err, ErrEvalNoRoom) {
		t.Errorf("no candidate fits: %v, want ErrEvalNoRoom", err)
	}
}

// TestEvalNoRoomEndsInert: an evaluation without room for a candidate makes
// no call and cannot change in five minutes, so RunDreamCycle books it like a
// second cap hit, a completed-but-inert eval on the back-off curve, and not
// the transient cooldown (#745). The error is the one evaluateRelationships
// returns for a source over the budget; no block of the store gets there
// (TestDreamEvalNoRoomIsErrEvalNoRoom), so the cycle itself cannot be driven
// to it. Base: only ErrOutputCapHit was booked inert, a block without room
// came back every five minutes.
func TestEvalNoRoomEndsInert(t *testing.T) {
	over := budgetBlock(0, budgetKinds["quote"], 1)
	over.Category = budgetText(budgetKinds["quote"], promptguard.BudgetDreamEval/6+1)
	_, _, err := evaluateRelationships(context.Background(), nil, newTestRouter(), llm.Options{}, over,
		budgetCandidates(budgetKinds["prose"], 1), 0)
	if !errors.Is(err, ErrEvalNoRoom) {
		t.Fatalf("premise: %v, want ErrEvalNoRoom", err)
	}
	for _, tc := range []struct {
		err  error
		want bool
	}{
		{err, true},
		{fmt.Errorf("%w: %w", ErrOutputCapHit, errEmptyCutAnswer), true},
		{errors.New("dream: evaluate: timeout"), false},
		{fmt.Errorf("dream: evaluate: %w", dispatch.ErrPreempted), false},
	} {
		if got := evalEndsInert(tc.err); got != tc.want {
			t.Errorf("evalEndsInert(%v) = %v, want %v", tc.err, got, tc.want)
		}
	}
}

// TestTemporalReviewBudgetMeasuresTheRenderedPrompt: the pass's count is the
// prompt's length; the title is shown whole (review of #743), so a title that
// outgrows the budget gets no prompt rather than a cut one.
func TestTemporalReviewBudgetMeasuresTheRenderedPrompt(t *testing.T) {
	for kind, unit := range budgetKinds {
		for _, titleRunes := range budgetTitleRunes {
			b := budgetBlock(0, unit, titleRunes)
			user, rep := temporalReviewPrompt(&b, promptguard.BudgetDreamEval)
			if user == "" {
				t.Fatalf("%s, title of %d: no prompt (%+v)", kind, titleRunes, rep)
			}
			if got := budgetRunes(temporalValidationPrompt, user); got != rep.Runes {
				t.Errorf("%s, title of %d: the pass counted %d runes, the prompt carries %d", kind, titleRunes, rep.Runes, got)
			}
		}
	}
	b := budgetBlock(0, budgetKinds["quote"], 1)
	b.Title = budgetText(budgetKinds["quote"], 20000)
	user, rep := temporalReviewPrompt(&b, promptguard.BudgetDreamEval)
	if user != "" || !errors.Is(rep.Err, promptguard.ErrRuleOverBudget) {
		t.Errorf("a title of 20 000 quotes: prompt of %d runes, report %+v; want none, the title alone over the budget",
			budgetRunes(user), rep)
	}
}

// TestGuardVerdictBudgetCutsCFirst: N's content stays whole wherever the
// budget can hold it beside some of C, in both orders, and C is cut with the
// German marker and the head "hier gekürzt"; the pass's count is the
// prompt's length.
func TestGuardVerdictBudgetCutsCFirst(t *testing.T) {
	n := budgetVerdictBlock("n", budgetKinds["quote"], 1)
	n.Content = budgetText(budgetKinds["quote"], 1500) // 9 000 runes rendered
	c := budgetVerdictBlock("c", budgetKinds["quote"], 1)
	for _, nFirst := range []bool{true, false} {
		system, user, nWhole, rep := guardVerdictPrompt(n, c, nFirst, budgetNonce, false, promptguard.BudgetGuardVerdict)
		if user == "" || !nWhole {
			t.Fatalf("n first %v: prompt %d runes, N whole %v; want a prompt with N whole", nFirst, budgetRunes(user), nWhole)
		}
		if got := budgetRunes(system, user); got != rep.Runes || got > promptguard.BudgetGuardVerdict {
			t.Errorf("n first %v: the pass counted %d runes, the prompt carries %d (budget %d)", nFirst, rep.Runes, got, promptguard.BudgetGuardVerdict)
		}
		if !strings.Contains(user, "Inhalt (1500 Zeichen):") || !strings.Contains(user, "Inhalt (9000 Zeichen, hier gekürzt):") ||
			!strings.Contains(user, "[… gekürzt, Gesamtlänge 9000 Zeichen]") {
			t.Errorf("n first %v: want N whole and C cut with its head and marker", nFirst)
		}
		if rep.Truncated != 1 || !slices.Equal(rep.DroppedRefs, []string{"kandidat-tags"}) {
			t.Errorf("n first %v: report %+v, want C's tags left out and its content truncated", nFirst, rep)
		}
	}
}

// TestGuardVerdictBudgetCutsNOnlyWhenCHasNoRoom: two contents the budget
// cannot hold with N whole are both cut, the same in both orders; the answer
// on such a prompt is not eligible to archive (nWhole false).
func TestGuardVerdictBudgetCutsNOnlyWhenCHasNoRoom(t *testing.T) {
	n, c := budgetVerdictBlock("n", budgetKinds["quote"], 1), budgetVerdictBlock("c", budgetKinds["quote"], 1)
	n.Content = budgetText(budgetKinds["quote"], 5000)
	var users []string
	for _, nFirst := range []bool{true, false} {
		system, user, nWhole, rep := guardVerdictPrompt(n, c, nFirst, budgetNonce, false, promptguard.BudgetGuardVerdict)
		if user == "" || nWhole {
			t.Fatalf("n first %v: prompt %d runes, N whole %v; want a prompt with N cut", nFirst, budgetRunes(user), nWhole)
		}
		if got := budgetRunes(system, user); got != rep.Runes || got > promptguard.BudgetGuardVerdict {
			t.Errorf("n first %v: the pass counted %d runes, the prompt carries %d (budget %d)", nFirst, rep.Runes, got, promptguard.BudgetGuardVerdict)
		}
		if !strings.Contains(user, "Inhalt (5000 Zeichen, hier gekürzt):") || rep.Truncated != 2 {
			t.Errorf("n first %v: report %+v; want N and C cut, N's head saying so", nFirst, rep)
		}
		users = append(users, user)
		a := verdictAnswer{d: llm.Decision{Best: "A", Probs: map[string]float64{"A": 1}}, thought: true, logprobs: true, nWhole: nWhole}
		if eligible(a) {
			t.Errorf("n first %v: an answer on a budget-cut N is eligible to archive", nFirst)
		}
	}
	if budgetRunes(users[0]) != budgetRunes(users[1]) {
		t.Errorf("the two orders show different texts: %d and %d runes", budgetRunes(users[0]), budgetRunes(users[1]))
	}
}

// TestGuardVerdictNoRoomHasNoPrompt: reference lines over the budget (22
// titles at the cap, on a row of 8 192 tokens: 14 745 runes) leave the pair
// without a prompt.
func TestGuardVerdictNoRoomHasNoPrompt(t *testing.T) {
	n, c := budgetVerdictBlock("n", budgetKinds["openers"], budgetTitleCap), budgetVerdictBlock("c", budgetKinds["openers"], budgetTitleCap)
	if _, user, _, rep := guardVerdictPrompt(n, c, true, budgetNonce, false, promptguard.RuneBudget(8192)); user != "" || !errors.Is(rep.Err, promptguard.ErrRuleOverBudget) {
		t.Errorf("reference lines over the budget: prompt of %d runes, err %v; want none", budgetRunes(user), rep.Err)
	}
}

// TestGuardVerdictAsksAPairWithTagsOverTheCeiling (#745): a block whose tags
// alone outgrow the ceiling (20 000 ChatML openers; the write path allows
// writes.block_tags_max_bytes in all, 32 768 bytes by default) is judged. The
// tags are cut before a content is: C's before anything of N, and N's where C
// has no room beside N whole; an answer on an N without all its tags cannot
// archive it. Base: such a pair had no prompt, on every pass, and its block
// stayed for a person.
func TestGuardVerdictAsksAPairWithTagsOverTheCeiling(t *testing.T) {
	giant := []string{budgetText(budgetKinds["openers"], 20000)}
	for _, tc := range []struct {
		name         string
		nTags, cTags []string
		nWhole       bool
	}{
		{"C's tags", []string{"infra"}, giant, true},
		{"N's tags", giant, []string{"infra"}, false},
		{"both", giant, giant, false},
	} {
		n, c := budgetVerdictBlock("n", budgetKinds["prose"], 1), budgetVerdictBlock("c", budgetKinds["prose"], 1)
		n.Content, c.Content = budgetText(budgetKinds["prose"], 1200), budgetText(budgetKinds["prose"], 1300)
		n.Tags, c.Tags = tc.nTags, tc.cTags
		for _, nFirst := range []bool{true, false} {
			system, user, nWhole, rep := guardVerdictPrompt(n, c, nFirst, budgetNonce, false, promptguard.BudgetGuardVerdict)
			if user == "" || nWhole != tc.nWhole {
				t.Fatalf("%s, n first %v: prompt of %d runes, N whole %v, report %+v; want a prompt, N whole %v", tc.name, nFirst, budgetRunes(user), nWhole, rep, tc.nWhole)
			}
			if got := budgetRunes(system, user); got != rep.Runes || got > promptguard.BudgetGuardVerdict {
				t.Errorf("%s, n first %v: the pass counted %d runes, the prompt carries %d (budget %d)", tc.name, nFirst, rep.Runes, got, promptguard.BudgetGuardVerdict)
			}
			if !strings.Contains(user, "Inhalt (1200 Zeichen):") || !strings.Contains(user, "Inhalt (1300 Zeichen):") {
				t.Errorf("%s, n first %v: a content is cut although only tags are too long", tc.name, nFirst)
			}
			if !strings.Contains(user, "[… gekürzt]") {
				t.Errorf("%s, n first %v: the cut tags carry no marker", tc.name, nFirst)
			}
		}
	}
}

// TestGuardVerdictCapCutKeepsOneMarker: a content a little over the cap
// renders shorter whole than at the cap with its marker; a budget that holds
// the whole content but not the cap's cut shows it whole, and a cut the budget
// makes is a prefix of the whole content with one marker, never a cut of the
// cap's cut behind a second marker (#723).
func TestGuardVerdictCapCutKeepsOneMarker(t *testing.T) {
	c := budgetVerdictBlock("c", budgetKinds["prose"], 1)
	c.Content = budgetText(budgetKinds["prose"], guardVerdictContentCap+10)
	it := verdictItem("kandidat", c, budgetNonce)
	whole, capped := budgetRunes(it.Render(c.Content)), budgetRunes(it.Render(it.Shown))
	if whole >= capped {
		t.Fatalf("premise: the whole content renders %d runes, the cap's cut %d", whole, capped)
	}
	if text, _, ok := promptguard.CutToFit(it, whole); !ok || text != c.Content {
		t.Errorf("a room for the whole content: cut to %d runes, want the content whole", budgetRunes(text))
	}
	text, _, ok := promptguard.CutToFit(it, whole-1)
	if !ok || strings.Count(text, "[… gekürzt") != 1 || !strings.HasPrefix(c.Content, strings.TrimSuffix(text, it.Marker)) {
		t.Errorf("a room one rune short: %d markers, want one behind a prefix of the content", strings.Count(text, "[… gekürzt"))
	}
	if strings.Contains(text, redact.Truncated) {
		t.Error("the verdict's cut carries the English marker")
	}
}

// TestGuardVerdictSplitKeepsBothShortestCuts (review of #743): where the
// room the fixed part leaves holds the shortest cut of both contents, the
// pair is asked, whichever content is the dense one. The split gave C up to
// half the room before it knew what N's shortest cut needs: N of quotes
// (a cut at its floor renders about 320 runes) beside C of plain text (about
// 195) at a room of 515 got 258 runes, was left out, and the pair was
// recorded as not asked. Rooms below that need are left out as before.
//
// The room is set through the budget; what the fixed part takes is read off a
// prompt of two one-rune contents, not from the builder's own arithmetic.
func TestGuardVerdictSplitKeepsBothShortestCuts(t *testing.T) {
	dense, plain := budgetText(budgetKinds["quote"], 5000), budgetText("c", 5000)
	pair := func(nText, cText string) (*guard.VerdictBlock, *guard.VerdictBlock) {
		n, c := budgetVerdictBlock("n", "x", 1), budgetVerdictBlock("c", "x", 1)
		n.Content, c.Content = nText, cText
		n.Tags, c.Tags = nil, nil // tags are cut before a content is
		return n, c
	}
	fixed := func() int {
		n, c := pair("a", "b")
		system, user, _, _ := guardVerdictPrompt(n, c, true, budgetNonce, false, promptguard.BudgetGuardVerdict)
		return budgetRunes(system, user) - budgetRunes(verdictItem("neu", n, budgetNonce).Render("a")) -
			budgetRunes(verdictItem("kandidat", c, budgetNonce).Render("b"))
	}()
	shortest := func(it promptguard.Item) int {
		return budgetRunes(it.Render(string([]rune(it.Source)[:it.Floor]) + it.Marker))
	}
	for _, tc := range []struct{ name, n, c string }{{"N dense", dense, plain}, {"C dense", plain, dense}} {
		n, c := pair(tc.n, tc.c)
		need := shortest(verdictItem("neu", n, budgetNonce)) + shortest(verdictItem("kandidat", c, budgetNonce))
		checked, failed, halves := 0, 0, 0
		// Every room around the need, then a coarser step up to where the half
		// split holds both shortest cuts by itself.
		for room := need - 5; room <= need+700; room += max(1, (room-need)/16) {
			budget := fixed + room
			system, user, _, rep := guardVerdictPrompt(n, c, true, budgetNonce, false, budget)
			if room < need {
				if user != "" {
					t.Errorf("%s, room %d below the shortest cuts' %d: a prompt of %d runes", tc.name, room, need, budgetRunes(system, user))
				}
				continue
			}
			checked++
			if user == "" || budgetRunes(system, user) > budget {
				failed++
				if failed <= 3 {
					t.Errorf("%s, room %d (the shortest cuts need %d): prompt of %d runes, report %+v; want both contents cut within the budget",
						tc.name, room, need, budgetRunes(system, user), rep)
				}
				continue
			}
			// Where the half share holds N's shortest cut and leaves C its own,
			// the split is the half split: N is cut to the half share.
			in, ic := verdictItem("neu", n, budgetNonce), verdictItem("kandidat", c, budgetNonce)
			half := room - min(budgetRunes(ic.Render(ic.Shown)), room/2)
			nText, ok := in.Shown, true
			if budgetRunes(in.Render(in.Shown)) > half {
				nText, _, ok = promptguard.CutToFit(in, half)
			}
			if ok && half >= shortest(in) && half <= room-shortest(ic) {
				halves++
				if !strings.Contains(user, in.Render(nText)) {
					t.Errorf("%s, room %d: both shortest cuts fit the half split, and N is not cut to the half share", tc.name, room)
				}
			}
		}
		if halves == 0 {
			t.Errorf("%s: no room of the sweep is one the half split holds by itself", tc.name)
		}
		if failed > 0 {
			t.Errorf("%s: %d of %d rooms that hold both shortest cuts left the pair without a prompt", tc.name, failed, checked)
		}
	}
}
