package dream

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/GottZ/ctx/internal/guard"
	"github.com/GottZ/ctx/internal/llm"
	"github.com/GottZ/ctx/internal/promptguard"
	"github.com/GottZ/ctx/internal/redact"
)

// Issue #733: the prompts of the dream role measured raw text where they
// carry neutralised and escaped text. dream-eval and the temporal review hold
// promptguard.BudgetDreamEval at run time, the guard verdict its own
// promptguard.BudgetGuardVerdict; every other prompt of the role stays under
// BudgetDreamEval at its input caps (a title cut to promptTitleRunes, the
// category column's 100 characters, the content caps of the builders). The
// tests here render the worst cases through the builders the calls send.

// budgetKinds are texts whose rendering grows by what the guard adds: none,
// markup and entities, a CGJ in every ChatML opener plus its "&lt;", six
// runes for every quote.
var budgetKinds = map[string]string{
	"prose":   "the quick brown fox jumps over the lazy dog ",
	"code":    `<div class="x">&nbsp;</div> `,
	"openers": "<|",
	"quote":   `"`,
}

// Write-path caps of a block's title and category: the 500 bytes the
// handlers accept (handler/ingest.go maxTitleLen, context_store.go, blob) and
// context_blocks.category VARCHAR(100). In runes the caps are an upper bound:
// a byte cap holds no more runes than bytes.
const (
	budgetTitleCap    = 500
	budgetCategoryCap = 100
	budgetNonce       = "0123456789abcdef"
)

// budgetTitleRunes are the title lengths the tests render: one rune, the
// write path's cap, and four times that (a title written past the API, which
// the builders cut to promptTitleRunes).
var budgetTitleRunes = []int{1, budgetTitleCap, 4 * budgetTitleCap}

func budgetText(unit string, runes int) string {
	r := []rune(strings.Repeat(unit, runes/utf8.RuneCountInString(unit)+1))
	return string(r[:runes])
}

func budgetRunes(s ...string) int {
	n := 0
	for _, x := range s {
		n += utf8.RuneCountInString(x)
	}
	return n
}

func budgetID(i int) string { return fmt.Sprintf("019d7330-0000-7000-9000-%012d", i) }

// budgetBlock is a block at the caps: title and category of titleRunes (the
// category at most its own cap), content far over every content cap.
func budgetBlock(i int, unit string, titleRunes int) BlockInfo {
	day := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	return BlockInfo{ID: budgetID(i), Title: budgetText(unit, titleRunes), Category: budgetText(unit, min(titleRunes, budgetCategoryCap)),
		Content: budgetText(unit, 9000), Scope: "private", UpdatedAt: day.AddDate(0, 0, i), CreatedAt: day.AddDate(0, 0, i)}
}

// budgetCandidates are MaxCandidatesPerKeyword x MaxKeywords candidates at
// the caps.
func budgetCandidates(unit string, titleRunes int) []BlockInfo {
	c := make([]BlockInfo, MaxCandidatesPerKeyword*MaxKeywords)
	for i := range c {
		c[i] = budgetBlock(i+1, unit, titleRunes)
	}
	return c
}

// TestDreamEvalPromptStaysInItsBudget: the generating link evaluation over
// the source block and MaxCandidatesPerKeyword x MaxKeywords candidates at
// the caps renders within BudgetDreamEval for every kind of text, with short
// titles and titles at the write path's caps. Base (origin/root d5503f55):
// 17 628 runes of prose with one-rune titles, 27 127 of code, 39 258 of
// ChatML openers, 71 658 of quotes; up to 165 206 with long titles.
//
// Falsifying implementation: the base's builder without a budget pass.
func TestDreamEvalPromptStaysInItsBudget(t *testing.T) {
	for kind, unit := range budgetKinds {
		for _, titleRunes := range budgetTitleRunes {
			system, user := buildEvalPromptWith(budgetNonce, budgetBlock(0, unit, titleRunes), budgetCandidates(unit, titleRunes), promptguard.BudgetDreamEval)
			if n := budgetRunes(system, user); n > promptguard.BudgetDreamEval {
				t.Errorf("%s, titles of %d runes: the eval prompt renders %d runes against a budget of %d",
					kind, titleRunes, n, promptguard.BudgetDreamEval)
			}
			if !strings.Contains(user, `<block id="`+budgetID(1)+`"`) {
				t.Errorf("%s, titles of %d runes: the eval prompt shows no candidate", kind, titleRunes)
			}
		}
	}
}

// TestDreamEvalAnswersOnlyForTheCandidatesItShows: on the wire the eval
// prompt over quote-dense candidates stays within its budget, and a link the
// model names to a candidate the budget left out of the prompt is no answer:
// it is filtered like a hallucinated id. Base: 71 658 runes on the wire.
func TestDreamEvalAnswersOnlyForTheCandidatesItShows(t *testing.T) {
	cands := budgetCandidates(budgetKinds["quote"], 1)
	var sent string
	mockChatJSON(t, func(_ context.Context, _, _, _ string, _ *bool, system, user string, _ llm.Options, _ time.Duration) (*llm.ChatResponse, error) {
		sent = system + user
		var links []string
		for _, c := range cands {
			links = append(links, fmt.Sprintf(`{"target_id":%q,"type":"topical","confidence":0.95}`, c.ID))
		}
		return &llm.ChatResponse{Message: llm.Message{Role: "assistant", Content: "[" + strings.Join(links, ",") + "]"}}, nil
	})
	links, err := EvaluateRelationships(context.Background(), nil, newTestRouter(), DreamOptions(), budgetBlock(0, budgetKinds["quote"], 1), cands)
	if err != nil {
		t.Fatalf("EvaluateRelationships: %v", err)
	}
	if n := utf8.RuneCountInString(sent); n > promptguard.BudgetDreamEval {
		t.Errorf("the eval prompt on the wire carries %d runes against a budget of %d", n, promptguard.BudgetDreamEval)
	}
	shown := map[string]bool{}
	for _, c := range cands {
		if strings.Contains(sent, `<block id="`+c.ID+`"`) {
			shown[c.ID] = true
		}
	}
	if len(shown) == 0 || len(shown) == len(cands) {
		t.Fatalf("the prompt shows %d of %d candidates; want the budget to leave some out", len(shown), len(cands))
	}
	if len(links) == 0 {
		t.Fatal("no link survived; want the links to the candidates the prompt shows")
	}
	for _, l := range links {
		if !shown[l.TargetID] {
			t.Errorf("link to %s, a candidate the prompt does not show", l.TargetID)
		}
	}
}

// TestDreamEvalNamesTheCandidatesItLeftOut: the evaluation hands the cycle
// the candidates its prompt did not show, in candidate order, so the write
// keeps their links (WriteLinks); with every candidate shown it names none.
func TestDreamEvalNamesTheCandidatesItLeftOut(t *testing.T) {
	cands := budgetCandidates(budgetKinds["quote"], 1)
	var sent string
	mockChatJSON(t, func(_ context.Context, _, _, _ string, _ *bool, system, user string, _ llm.Options, _ time.Duration) (*llm.ChatResponse, error) {
		sent = system + user
		return &llm.ChatResponse{Message: llm.Message{Role: "assistant", Content: "[]"}}, nil
	})
	_, unevaluated, err := evaluateRelationships(context.Background(), nil, newTestRouter(), DreamOptions(), budgetBlock(0, budgetKinds["quote"], 1), cands, 0)
	if err != nil {
		t.Fatalf("evaluateRelationships: %v", err)
	}
	var want []string
	for _, c := range cands {
		if !strings.Contains(sent, `<block id="`+c.ID+`"`) {
			want = append(want, c.ID)
		}
	}
	if len(want) == 0 || !slices.Equal(unevaluated, want) {
		t.Errorf("unevaluated %v, want the candidates the prompt does not show %v", unevaluated, want)
	}
	prose := budgetCandidates(budgetKinds["prose"], 1)[:3]
	if _, unevaluated, err = evaluateRelationships(context.Background(), nil, newTestRouter(), DreamOptions(), budgetBlock(0, budgetKinds["prose"], 1), prose, 0); err != nil || unevaluated != nil {
		t.Errorf("every candidate shown: unevaluated %v, err %v; want none", unevaluated, err)
	}
}

// TestDreamEvalWithoutRoomMakesNoCall: a source block whose header alone
// outgrows the budget makes no call and returns an error. The store cannot
// hold such a block (title cut to promptTitleRunes, category column of 100
// characters); the test builds one with a category of quotes that alone
// renders past the ceiling. Base: the prompt went out at 24 000 runes and
// more.
func TestDreamEvalWithoutRoomMakesNoCall(t *testing.T) {
	calls := 0
	mockChatJSON(t, func(_ context.Context, _, _, _ string, _ *bool, _, _ string, _ llm.Options, _ time.Duration) (*llm.ChatResponse, error) {
		calls++
		return &llm.ChatResponse{Message: llm.Message{Role: "assistant", Content: "[]"}}, nil
	})
	src := budgetBlock(0, budgetKinds["quote"], 1)
	src.Category = budgetText(budgetKinds["quote"], promptguard.BudgetDreamEval/6+1)
	if _, err := EvaluateRelationships(context.Background(), nil, newTestRouter(), DreamOptions(), src, budgetCandidates("x", 1)); err == nil {
		t.Error("no error for a source block the budget cannot hold")
	}
	if calls != 0 {
		t.Errorf("%d calls for a prompt over its budget, want none", calls)
	}
}

// TestDreamRolePromptsStayUnderTheRoleCeiling: every other prompt of the
// dream role (the decide pair of the link evaluation with each of its system
// prompts, the generating and the decide recurrence confirm, the keyword
// extraction) stays within BudgetDreamEval at its input caps, without a pass
// of its own: a dream row whose window holds dream-eval holds them. Base,
// quotes with titles at the caps: decide_eval 16 506, recurrence 17 395,
// decide_recurrence 17 268, keywords 8 687 (the base's ceiling was 16 000).
// It goes red the day a content cap or a header grows past the ceiling;
// then that prompt needs its own pass.
func TestDreamRolePromptsStayUnderTheRoleCeiling(t *testing.T) {
	for kind, unit := range budgetKinds {
		for _, titleRunes := range budgetTitleRunes {
			src, cand := budgetBlock(0, unit, titleRunes), budgetBlock(1, unit, titleRunes)
			rcand := recurrenceCandidate{TargetID: cand.ID, TargetTitle: cand.Title, TargetText: cand.Content, TitleSim: 0.99}
			sizes := map[string]int{}
			system, user, variants, _ := buildDecideEvalPrompt(src, cand, budgetNonce, promptguard.BudgetDreamEval)
			sizes["decide_eval"] = budgetRunes(system, user)
			for name, sys := range variants.Systems {
				sizes["decide_eval/"+name] = budgetRunes(sys, user)
			}
			system, user, _ = buildRecurrencePromptWith(budgetNonce, src, rcand, promptguard.BudgetDreamEval)
			sizes["recurrence"] = budgetRunes(system, user)
			system, user, _ = buildDecideRecurrencePrompt(src, rcand, budgetNonce, promptguard.BudgetDreamEval)
			sizes["decide_recurrence"] = budgetRunes(system, user)
			sizes["keywords"] = budgetRunes(keywordSystemPrompt, buildKeywordPrompt(src.Title, src.Content))
			for _, name := range slices.Sorted(maps.Keys(sizes)) {
				if sizes[name] > promptguard.BudgetDreamEval {
					t.Errorf("%s, %s, titles of %d runes: %d runes, above the dream role's ceiling of %d",
						name, kind, titleRunes, sizes[name], promptguard.BudgetDreamEval)
				}
			}
			if kind == "quote" && titleRunes == budgetTitleCap {
				t.Logf("worst case (quotes, titles at the caps): %v", sizes)
			}
		}
	}
}

// TestTemporalReviewPromptStaysInItsBudget: the temporal review of a block at
// the caps renders within BudgetDreamEval with its content in the prompt, and
// a content the budget cuts ends in the truncation marker. Base: 19 107 runes
// of quotes with a one-rune title, 22 106 with a title at the cap.
func TestTemporalReviewPromptStaysInItsBudget(t *testing.T) {
	for kind, unit := range budgetKinds {
		for _, titleRunes := range budgetTitleRunes {
			b := budgetBlock(0, unit, titleRunes)
			user := buildTemporalReviewPrompt(&b)
			if n := budgetRunes(temporalValidationPrompt, user); n > promptguard.BudgetDreamEval {
				t.Errorf("%s, title of %d runes: the temporal review renders %d runes against a budget of %d",
					kind, titleRunes, n, promptguard.BudgetDreamEval)
			}
			whole := promptguard.GuardText(budgetText(unit, temporalContentLimit))
			if !strings.Contains(user, whole) && !strings.Contains(user, promptguard.GuardText(redact.Truncated)+"\n</block>") {
				t.Errorf("%s, title of %d runes: the content is neither whole at its cap nor cut with the marker", kind, titleRunes)
			}
		}
	}
}

// TestGuardVerdictPromptStaysInItsBudget: the verdict prompt over two blocks
// at the content cap, with eight links and three neighbours a side, renders
// within BudgetGuardVerdict in both orders for every kind of text and every
// title length; every such pair gets a prompt (titles are cut to
// promptTitleRunes). Base: 27 710 runes of code with short titles, 88 334 of
// quotes with titles at the caps.
func TestGuardVerdictPromptStaysInItsBudget(t *testing.T) {
	for kind, unit := range budgetKinds {
		for _, titleRunes := range budgetTitleRunes {
			n, c := budgetVerdictBlock("n", unit, titleRunes), budgetVerdictBlock("c", unit, titleRunes)
			for _, nFirst := range []bool{true, false} {
				system, user := BenchBuildGuardVerdictPrompt(n, c, nFirst, budgetNonce)
				if user == "" {
					t.Errorf("%s, titles of %d runes, n first %v: no prompt for a pair at the caps", kind, titleRunes, nFirst)
					continue
				}
				if k := budgetRunes(system, user); k > promptguard.BudgetGuardVerdict {
					t.Errorf("%s, titles of %d runes, n first %v: the verdict prompt renders %d runes against a budget of %d",
						kind, titleRunes, nFirst, k, promptguard.BudgetGuardVerdict)
				}
			}
		}
	}
}

// TestGuardVerdictBudgetSizesProse: BudgetGuardVerdict holds the prose worst
// case of the verdict whole: both contents at guardVerdictContentCap and
// every title of the reference lines at promptTitleRunes, so N stays whole
// and an answer stays eligible to archive. It goes red the day the content
// cap, the reference lines or the title cap grow without the ceiling.
func TestGuardVerdictBudgetSizesProse(t *testing.T) {
	n, c := budgetVerdictBlock("n", budgetKinds["prose"], budgetTitleCap), budgetVerdictBlock("c", budgetKinds["prose"], budgetTitleCap)
	n.Content = budgetText(budgetKinds["prose"], guardVerdictContentCap)
	c.Content = budgetText(budgetKinds["prose"], guardVerdictContentCap)
	for _, nFirst := range []bool{true, false} {
		_, user, nWhole, rep := guardVerdictPrompt(n, c, nFirst, budgetNonce, false, promptguard.BudgetGuardVerdict)
		if user == "" || !nWhole || rep.Cut() {
			t.Errorf("n first %v: N whole %v, report %+v; want both contents whole within %d runes",
				nFirst, nWhole, rep, promptguard.BudgetGuardVerdict)
		}
	}
}

// budgetVerdictBlock is a verdict block at the caps: title, category, two
// tags, eight links and three neighbours whose titles are at titleRunes, and
// a content over guardVerdictContentCap.
func budgetVerdictBlock(id, unit string, titleRunes int) *guard.VerdictBlock {
	day := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	b := &guard.VerdictBlock{ID: id, Scope: "private", TypeName: "note", Title: budgetText(unit, titleRunes),
		Category: budgetText(unit, min(titleRunes, budgetCategoryCap)), Content: budgetText(unit, 9000), CreatedAt: day,
		Tags: []string{budgetText(unit, 60), budgetText(unit, 60)}}
	for i := 0; i < 8; i++ {
		b.Links = append(b.Links, guard.VerdictLink{Relationship: "topical", OtherID: fmt.Sprintf("%s-l%d", id, i),
			OtherTitle: budgetText(unit, titleRunes), OtherCreated: day})
	}
	for i := 0; i < guardVerdictNeighbours; i++ {
		b.Neighbours = append(b.Neighbours, guard.VerdictNeighbour{ID: fmt.Sprintf("%s-n%d", id, i),
			Title: budgetText(unit, titleRunes), CreatedAt: day})
	}
	return b
}

// TestGuardVerdictWithoutRoomMakesNoCall: a pair whose prompt the budget
// cannot hold (22 titles at the cap in its reference lines, on a dream row of
// 8 192 tokens) is not asked, and it is the pair that is given up, not the
// block: judgePair records it as not asked (unsure, no action) and the block
// goes on with its other candidates; no model was asked, so no attempt is
// counted. Base: the call went out.
func TestGuardVerdictWithoutRoomMakesNoCall(t *testing.T) {
	calls := 0
	mockChatJSON(t, func(_ context.Context, _, _, _ string, _ *bool, _, _ string, _ llm.Options, _ time.Duration) (*llm.ChatResponse, error) {
		calls++
		return &llm.ChatResponse{Message: llm.Message{Role: "assistant", Content: "F"}}, nil
	})
	n, c := budgetVerdictBlock("n", budgetKinds["openers"], budgetTitleCap), budgetVerdictBlock("c", budgetKinds["openers"], budgetTitleCap)
	c.Content = budgetText(budgetKinds["prose"], 9000) // not N's: no shortcut
	r := windowRouter(8192)
	var asked verdictAsked
	if _, err := askVerdict(context.Background(), nil, r, n, c, true, false, &asked); !errors.Is(err, errVerdictNoRoom) {
		t.Errorf("err %v, want errVerdictNoRoom", err)
	}
	p, err := judgePair(context.Background(), nil, r, n, c, false, true, &asked)
	if err != nil {
		t.Fatalf("judgePair: %v; want the pair recorded, the block going on", err)
	}
	if p.Verdict != guard.VerdictUnsure || p.Action != guard.VerdictActionNone || p.Detail["not_asked"] == nil {
		t.Errorf("pair %+v; want unsure, no action, not_asked in its detail", p)
	}
	if calls != 0 {
		t.Errorf("%d calls, want none", calls)
	}
	if asked {
		t.Error("an attempt is counted although no model was asked")
	}
}

// TestDailyReportPromptStaysInItsBudget measures the daily report's prompt
// (#733): the system prompt of every language and variant, and the
// user prompt with as many new blocks as fetchDailyNewBlocks reads (its SQL
// LIMIT, read from the source, so a raised LIMIT reaches this test), their
// titles and categories at the write path's caps of every kind, and the
// three sections without a LIMIT at their vocabularies: the decision labels
// of context_write_log (VARCHAR(20), at that length), the dream link classes
// (validRelationships) and the structural link classes of the shipped types
// by origin. The prompt runs no budget pass; clampField escapes nothing, so
// it grows by the CGJ of the ChatML openers only.
//
// What it proves holds for the shipped block types only (review of #743).
// The structural link section reads one row per class and origin without a
// LIMIT (fetchDailyStructuralLinks), and a tenant's own block types add
// classes of their own: up to 64 a type, of up to 50 runes, with no cap on
// the number of types. With such types the section, and with it the prompt,
// has no bound this test could render; bounding it would be a change of the
// report (a LIMIT on the section), which this test does not make.
func TestDailyReportPromptStaysInItsBudget(t *testing.T) {
	limit := dailyNewBlocksLimit(t)
	// The decision labels written today: the guard's three, dream's two,
	// and "verdict_" + the seven verdict codes; at the column's 20 runes.
	decisions := make([]dailyDecisionStat, 12)
	for i := range decisions {
		decisions[i] = dailyDecisionStat{Decision: budgetText("d", 20), Count: 1<<31 - 1}
	}
	var dreamLinks []dailyDreamLinkStat
	for _, rel := range slices.Sorted(maps.Keys(validRelationships)) {
		dreamLinks = append(dreamLinks, dailyDreamLinkStat{Relationship: rel, Count: 1<<31 - 1})
	}
	var structLinks []dailyStructuralLinkStat
	for _, class := range []string{"references", "duplicate-of"} {
		for _, origin := range []string{"forge-sync", "manual", "system"} {
			structLinks = append(structLinks, dailyStructuralLinkStat{LinkClass: class, Origin: origin, Count: 1<<31 - 1})
		}
	}
	guardQueue := &dailyGuardStat{NeedsReview: 1<<31 - 1, NearDuplicate: 1<<31 - 1, PossibleDuplicate: 1<<31 - 1, OldestDays: 1<<31 - 1}

	system := 0
	for _, lang := range []string{"", "de", "en", "pt-BR", "zz-unknown-language-tag"} {
		s, id := dailySynthesisPromptFor(lang)
		system = max(system, utf8.RuneCountInString(s))
		if v := dailySynthesisVariants(id); v != nil {
			for _, vs := range v.Systems {
				system = max(system, utf8.RuneCountInString(vs))
			}
		}
	}
	worst, worstKind := 0, ""
	for kind, unit := range budgetKinds {
		blocks := make([]dailyNewBlock, limit)
		for i := range blocks {
			blocks[i] = dailyNewBlock{ID: budgetID(i), Title: budgetText(unit, 4*budgetTitleCap), Category: budgetText(unit, budgetCategoryCap)}
		}
		n := system + utf8.RuneCountInString(dailyPromptAtCeiling("2026-12-19", decisions, dreamLinks, structLinks, blocks, guardQueue))
		if n > worst {
			worst, worstKind = n, kind
		}
		if n > promptguard.BudgetDailyReport {
			t.Errorf("%s: the daily report renders %d runes against a budget of %d (%d new blocks)",
				kind, n, promptguard.BudgetDailyReport, limit)
		}
	}
	t.Logf("daily report worst case: %d runes (%s, %d new blocks), budget %d", worst, worstKind, limit, promptguard.BudgetDailyReport)
}

// dailyNewBlocksLimit reads the SQL LIMIT of fetchDailyNewBlocks from
// synthesize_report.go, as promptguard's TestDailyReportUnlimitedSectionCount
// reads the fetchers.
func dailyNewBlocksLimit(t *testing.T) int {
	t.Helper()
	src, err := os.ReadFile("synthesize_report.go")
	if err != nil {
		t.Fatal(err)
	}
	s := string(src)
	start := strings.Index(s, "\nfunc fetchDailyNewBlocks(")
	if start < 0 {
		t.Fatal("fetchDailyNewBlocks not found in synthesize_report.go")
	}
	body := s[start:]
	if end := strings.Index(body[1:], "\n}"); end >= 0 {
		body = body[:end+1]
	}
	m := regexp.MustCompile(`LIMIT (\d+)`).FindStringSubmatch(body)
	if m == nil {
		t.Fatal("fetchDailyNewBlocks has no SQL LIMIT: the daily prompt's new blocks are unbounded")
	}
	n, err := strconv.Atoi(m[1])
	if err != nil || n <= 0 {
		t.Fatalf("LIMIT %q", m[1])
	}
	return n
}
