package dream

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/llm"
	"github.com/GottZ/ctx/internal/promptguard"
	"github.com/GottZ/ctx/internal/redact"
)

// Issue #745: the prompt of every dream call is held to the window of the
// rows that serve it, not only to the pipeline's constant ceiling. Each test
// drives the function that makes the call, with a router whose rows declare a
// window, and reads the prompt off the wire seam.

// windowRouter is newTestRouter with one row per window (num_ctx, 0: none
// declared), all of them of the dream and the digest role.
func windowRouter(windows ...int) *Router {
	rows := make([]backends.Backend, len(windows))
	for i, w := range windows {
		rows[i] = backends.Backend{
			ID: fmt.Sprintf("row-%d", i), Name: fmt.Sprintf("row-%d", i), Host: fmt.Sprint(w), APIKey: "k",
			Trust: backends.TrustFull, Locality: "lan", NumCtx: w,
			Roles:    []string{backends.RoleDream, backends.RoleDigest},
			ModelMap: map[string]backends.ModelSpec{"default": {Model: "m"}},
			Priority: 100 - i, Enabled: true,
		}
	}
	p := backends.NewPool(nil, nil)
	p.SeedSnapshotForTest(rows)
	return &Router{Pool: p, Admit: testAdmit()}
}

// sentPrompts records what the wire seam sends (system and user prompt) and
// answers with content; a decide call reads its letter off the logprobs.
func sentPrompts(t *testing.T, content string) *[][2]string {
	t.Helper()
	var sent [][2]string
	mockChatJSON(t, func(_ context.Context, _, _, _ string, _ *bool, sys, usr string, _ llm.Options, _ time.Duration) (*llm.ChatResponse, error) {
		sent = append(sent, [2]string{sys, usr})
		return &llm.ChatResponse{Message: llm.Message{Role: "assistant", Content: content}, EvalCount: 1,
			TopLogprobs: logprobsFor(map[string]float64{"A": 0.9, "C": 0.05, "E": 0.05})}, nil
	})
	return &sent
}

// windowCalls are the dream calls whose content grows with the block, each
// through the function that makes it, over a block of quotes at the caps
// (six runes each in the prompt).
func windowCalls() map[string]func(r *Router) error {
	src, cand := budgetBlock(0, budgetKinds["quote"], 1), budgetBlock(1, budgetKinds["quote"], 1)
	rcand := recurrenceCandidate{TargetID: budgetID(1), TargetTitle: `"`, TargetText: budgetText(budgetKinds["quote"], MaxContentLen), TargetSens: backends.SensInternal}
	return map[string]func(r *Router) error{
		"link evaluation": func(r *Router) error {
			_, _, err := evaluateRelationships(context.Background(), nil, r, DreamOptions(), src, budgetCandidates(budgetKinds["quote"], 1), 0)
			return err
		},
		"link decide": func(r *Router) error {
			_, _, err := decideOnePair(context.Background(), nil, r, src, cand, 0, budgetNonce)
			return err
		},
		"recurrence": func(r *Router) error {
			_, err := confirmRecurrence(context.Background(), nil, r, DreamOptions(), src, rcand)
			return err
		},
		"recurrence decide": func(r *Router) error {
			_, err := confirmRecurrenceDecide(context.Background(), nil, r, src, rcand, budgetNonce)
			return err
		},
		"keywords": func(r *Router) error {
			_, err := GenerateKeywords(context.Background(), nil, r, &src)
			return err
		},
		"guard verdict": func(r *Router) error {
			n, c := budgetVerdictBlock("n", budgetKinds["quote"], 1), budgetVerdictBlock("c", budgetKinds["quote"], 1)
			// The measured form: a longer N goes whole to a row that holds it (#674).
			n.Content = budgetText(budgetKinds["quote"], guardVerdictContentCap)
			var asked verdictAsked
			_, err := askVerdict(context.Background(), nil, r, n, c, true, false, &asked)
			return err
		},
	}
}

// windowWaits are the calls no window cuts: where every row is small they are
// not made (the guard verdict's block waits, errVerdictNoWindow).
var windowWaits = map[string]error{"guard verdict": errVerdictNoWindow}

// TestDreamPromptsFitTheLargestWindowOfTheirChain: every call builds its
// prompt for the row that can show the most and sends it to a row whose window
// holds it. A small row, before the large one or behind it, cuts nothing and
// is not asked, also when the large one fails; where every row is small, the
// prompt is cut to the largest of them, or not sent at all (windowWaits).
// Base: the prompts were built for the ceiling alone and went out over the
// window of the first row.
func TestDreamPromptsFitTheLargestWindowOfTheirChain(t *testing.T) {
	for name, call := range windowCalls() {
		type sentTo struct {
			window int
			runes  int
			cut    bool
		}
		run := func(fail bool, windows ...int) []sentTo {
			t.Helper()
			var sent []sentTo
			mockChatJSON(t, func(_ context.Context, host, _, _ string, _ *bool, sys, usr string, _ llm.Options, _ time.Duration) (*llm.ChatResponse, error) {
				w, _ := strconv.Atoi(host)
				sent = append(sent, sentTo{w, budgetRunes(sys, usr),
					strings.Contains(usr, promptguard.GuardText(redact.Truncated)) || strings.Contains(usr, "[… gekürzt")})
				if fail {
					return nil, errors.New("connection refused")
				}
				return &llm.ChatResponse{Message: llm.Message{Role: "assistant", Content: `["alpha","beta","gamma"]`}, EvalCount: 1,
					TopLogprobs: logprobsFor(map[string]float64{"A": 0.9, "C": 0.05, "E": 0.05})}, nil
			})
			if err := call(windowRouter(windows...)); len(sent) == 0 && (windowWaits[name] == nil || !errors.Is(err, windowWaits[name])) {
				t.Fatalf("%s, windows %v: no call went out (err %v)", name, windows, err)
			}
			return sent
		}
		full := run(false, 0)[0]
		small := promptguard.TokenEstimate(full.runes) * 9 / 10 // one tenth short of the whole prompt
		for _, windows := range [][]int{{small, 393216}, {393216, small}} {
			for _, fail := range []bool{false, true} {
				sent := run(fail, windows...)
				if len(sent) == 0 {
					t.Errorf("%s, windows %v: no call beside a row that holds the prompt", name, windows)
				}
				for _, s := range sent {
					if s.window != 393216 || s.runes != full.runes {
						t.Errorf("%s, windows %v (failing %v): %d runes to the row of %d; want the whole %d on the large one alone",
							name, windows, fail, s.runes, s.window, full.runes)
					}
				}
			}
		}
		for _, windows := range [][]int{{small}, {small / 2, small}} {
			sent := run(false, windows...)
			if windowWaits[name] != nil {
				if len(sent) != 0 {
					t.Errorf("%s, windows %v: %d runes to the row of %d; want no call", name, windows, sent[0].runes, sent[0].window)
				}
				continue
			}
			s := sent[0]
			if s.window != small || s.runes > promptguard.RuneBudget(small) {
				t.Errorf("%s, windows %v: %d runes to the row of %d, which holds %d", name, windows, s.runes, s.window, promptguard.RuneBudget(s.window))
			}
			// The link evaluation can also end at a candidate boundary.
			if name != "link evaluation" && !s.cut {
				t.Errorf("%s, windows %v: the prompt shows no cut", name, windows)
			}
		}
		t.Logf("%s: %d runes at the ceiling, window %d", name, full.runes, small)
	}
}

// TestDreamPromptsAreBuiltForTheRowsOfTheirCall: a large row the call may not
// go to (its trust is below the blocks') does not size the prompt: the small
// row gets one it holds, or none (windowWaits). Sized for the large one the
// small row would be left out, and the call would end without a row. A large
// row in cooldown sizes it:
// the prompt stays whole and goes to that row, and nothing is decided on the
// part the healthy small row could hold.
func TestDreamPromptsAreBuiltForTheRowsOfTheirCall(t *testing.T) {
	for name, call := range windowCalls() {
		run := func(small int, mut func(p *backends.Pool, rows []backends.Backend)) (window, runes int) {
			t.Helper()
			r := windowRouter(393216, small)
			if mut != nil {
				mut(r.Pool, r.Pool.Snapshot())
			}
			mockChatJSON(t, func(_ context.Context, host, _, _ string, _ *bool, sys, usr string, _ llm.Options, _ time.Duration) (*llm.ChatResponse, error) {
				if window == 0 {
					window, _ = strconv.Atoi(host)
					runes = budgetRunes(sys, usr)
				}
				return &llm.ChatResponse{Message: llm.Message{Role: "assistant", Content: `["alpha","beta","gamma"]`}, EvalCount: 1,
					TopLogprobs: logprobsFor(map[string]float64{"A": 0.9, "C": 0.05, "E": 0.05})}, nil
			})
			if err := call(r); window == 0 && (windowWaits[name] == nil || !errors.Is(err, windowWaits[name])) {
				t.Errorf("%s: no call (err %v)", name, err)
			}
			return window, runes
		}
		_, full := run(1, nil)
		small := promptguard.TokenEstimate(full) * 9 / 10
		if w, n := run(small, func(p *backends.Pool, rows []backends.Backend) {
			rows[0].Trust = backends.TrustPublic
			p.SeedSnapshotForTest(rows)
		}); windowWaits[name] != nil && w != 0 || windowWaits[name] == nil && (w != small || n > promptguard.RuneBudget(small)) {
			t.Errorf("%s, the large row below the trust: %d runes to the row of %d, want the row of %d, which holds %d, or no call", name, n, w, small, promptguard.RuneBudget(small))
		}
		if w, n := run(small, func(p *backends.Pool, rows []backends.Backend) {
			p.ReportFailure(rows[0].ID, backends.ClassTransport, 0)
		}); w != 393216 || n != full {
			t.Errorf("%s, the large row in cooldown: %d runes to the row of %d, want the whole %d on the large one", name, n, w, full)
		}
	}
}

// TestDreamPromptsKeepTheirCeilingOnALargeWindow: a chain whose windows hold
// the ceiling, or declare none, gets the prompt it got before the budget knew
// a window: byte for byte the one built at the ceiling.
func TestDreamPromptsKeepTheirCeilingOnALargeWindow(t *testing.T) {
	src, cands := budgetBlock(0, budgetKinds["prose"], 1), budgetCandidates(budgetKinds["prose"], 1)
	for _, windows := range [][]int{{393216}, {0}, {0, 1048576}} {
		r := windowRouter(windows...)
		req, err := buildEvalRequest(src, cands, 0, r.promptBudget(backends.RoleDream, backends.SensInternal, promptguard.BudgetDreamEval))
		if err != nil {
			t.Fatal(err)
		}
		_, want := buildEvalPromptWith(req.nonce, src, cands, promptguard.BudgetDreamEval)
		if req.user != want || req.budget.Cut() {
			t.Errorf("windows %v: the prompt differs from the one at the ceiling (report %+v)", windows, req.budget)
		}
	}
}

// TestDreamWindowFallbackCountsForARowWithoutOne: pool.external_num_ctx_fallback
// is the window of a row that declares none; the larger of it and a declared
// one beside it counts, and without it the ceiling stands beside such a row.
func TestDreamWindowFallbackCountsForARowWithoutOne(t *testing.T) {
	for _, tc := range []struct {
		windows  []int
		fallback int
		want     int
	}{
		{[]int{0}, 0, promptguard.BudgetDreamEval},
		{[]int{0}, 8192, promptguard.RuneBudget(8192)},
		{[]int{16384, 0}, 8192, promptguard.RuneBudget(16384)},
		{[]int{4096, 0}, 8192, promptguard.RuneBudget(8192)},
		{[]int{4096, 0}, 0, promptguard.BudgetDreamEval},
		{[]int{393216, 0}, 393216, promptguard.BudgetDreamEval},
	} {
		r := windowRouter(tc.windows...)
		r.WindowFallback = tc.fallback
		if got := r.promptBudget(backends.RoleDream, backends.SensInternal, promptguard.BudgetDreamEval); got != tc.want {
			t.Errorf("windows %v, fallback %d: budget %d, want %d", tc.windows, tc.fallback, got, tc.want)
		}
	}
}

// TestDreamPromptBudgetReadsTheCallsOwnRows: the budget reads the rows the
// call's chain resolves to. A row below the required trust, a disabled one,
// one of another role, one of another tenant and one without a model do not
// raise it.
func TestDreamPromptBudgetReadsTheCallsOwnRows(t *testing.T) {
	row := func(id string, w int, mut func(*backends.Backend)) backends.Backend {
		b := backends.Backend{ID: id, Name: id, Host: "h", Trust: backends.TrustFull, Locality: "lan", NumCtx: w,
			Roles: []string{backends.RoleDream}, ModelMap: map[string]backends.ModelSpec{"default": {Model: "m"}}, Priority: 1, Enabled: true}
		if mut != nil {
			mut(&b)
		}
		return b
	}
	p := backends.NewPool(nil, nil)
	p.SeedSnapshotForTest([]backends.Backend{
		row("own", 4096, nil),
		row("public-only", 16384, func(b *backends.Backend) { b.Trust = backends.TrustPublic }),
		row("disabled", 16384, func(b *backends.Backend) { b.Enabled = false }),
		row("other-role", 16384, func(b *backends.Backend) { b.Roles = []string{backends.RoleSynthesis} }),
		row("other-tenant", 16384, func(b *backends.Backend) { b.Scope = "elsewhere" }),
		row("no-model", 16384, func(b *backends.Backend) { b.ModelMap = nil }),
	})
	r := &Router{Pool: p, Admit: testAdmit(), Tenant: "private"}
	if got, want := r.promptBudget(backends.RoleDream, backends.SensPersonal, promptguard.BudgetDreamEval), promptguard.RuneBudget(4096); got != want {
		t.Errorf("budget %d, want %d of the one row the call can walk", got, want)
	}
	if got, want := r.promptBudget(backends.RoleDream, backends.SensPublic, promptguard.BudgetDreamEval), promptguard.RuneBudget(16384); got != want {
		t.Errorf("budget %d at public, want %d: the row below the trust serves that level", got, want)
	}
}

// TestDreamDecidePairWithoutRoomTakesTheGeneratingPrompt: a pair no window of
// the chain holds is no failed evaluation (which would come back in five
// minutes, forever): the block goes on with the generating prompt, whose pass
// leaves the candidate out and names it, so that the write keeps its existing
// link.
func TestDreamDecidePairWithoutRoomTakesTheGeneratingPrompt(t *testing.T) {
	src := budgetBlock(0, budgetKinds["prose"], 1)
	small := budgetBlock(1, budgetKinds["prose"], 1)
	// Title and category of the second candidate render 3 500 runes.
	wide := budgetBlock(2, budgetKinds["quote"], budgetTitleCap)
	sent := sentPrompts(t, `[]`)
	const window = 3500 // 6 300 runes: the first pair fits, the second one's header does not
	r := windowRouter(window)
	r.DecideMode = DecideModeEval
	_, omitted, err := evaluateRelationships(context.Background(), nil, r, DreamOptions(), src, []BlockInfo{small, wide}, 0)
	if err != nil {
		t.Fatalf("err %v, want the generating prompt's answer", err)
	}
	last := (*sent)[len(*sent)-1]
	if !strings.HasPrefix(last[0], dreamSystemPrompt) {
		t.Errorf("the last call is not the generating prompt")
	}
	if !slices.Equal(omitted, []string{wide.ID}) {
		t.Errorf("omitted %v, want the candidate without room", omitted)
	}
	for i, p := range *sent {
		if n := budgetRunes(p[0], p[1]); n > promptguard.RuneBudget(window) {
			t.Errorf("call %d: %d runes, the window holds %d", i, n, promptguard.RuneBudget(window))
		}
	}
}

// TestDecidePromptFitsWithEverySystemPromptOfItsRows: a row can pick a
// variant of the decide prompt, so the pass counts the longest of them.
func TestDecidePromptFitsWithEverySystemPromptOfItsRows(t *testing.T) {
	// The variants of today are shorter than the body; this one is not.
	decideEvalVariants["longer"] = decideEvalSystemPrompt + strings.Repeat(" More of the body.", 20)
	t.Cleanup(func() { delete(decideEvalVariants, "longer") })
	src, cand := budgetBlock(0, budgetKinds["quote"], 1), budgetBlock(1, budgetKinds["quote"], 1)
	const budget = 8000
	system, user, variants, rep := buildDecideEvalPrompt(src, cand, budgetNonce, budget)
	if user == "" || rep.Truncated != 1 || variants.Systems["longer"] == "" {
		t.Fatalf("premise: a prompt with the candidate cut, and a variant (report %+v)", rep)
	}
	for name, s := range variants.Systems {
		if n := budgetRunes(s, user); n > budget {
			t.Errorf("variant %s: %d runes against %d", name, n, budget)
		}
	}
	if n := budgetRunes(system, user); n > budget {
		t.Errorf("body: %d runes against %d", n, budget)
	}
}

// TestDreamSourceOverTheWindowMakesNoCall: a source block no row's window
// holds beside the system prompt makes no call, and the evaluation ends not
// as a transient failure (#745 point 4) but naming the windows as the reason
// (ErrEvalNoWindow; how it is booked:
// TestDreamCooldownWithoutAWindowCountsNoEvaluation).
func TestDreamSourceOverTheWindowMakesNoCall(t *testing.T) {
	sent := sentPrompts(t, `[]`)
	src := budgetBlock(0, budgetKinds["quote"], 1) // 4 800 runes of content in the prompt
	for _, mode := range []string{DecideModeOff, DecideModeEval} {
		r := windowRouter(2500)
		r.DecideMode = mode
		_, _, err := evaluateRelationships(context.Background(), nil, r, DreamOptions(), src, []BlockInfo{budgetBlock(1, "x", 1)}, 0)
		if !errors.Is(err, ErrEvalNoWindow) || !evalEndsInert(err) {
			t.Errorf("mode %s: err %v, want ErrEvalNoWindow, not transient", mode, err)
		}
	}
	if len(*sent) != 0 {
		t.Errorf("%d calls, want none", len(*sent))
	}
}

// TestKeywordsWithoutRoomTakeTheDeterministicPath: a window that holds no
// content beside the keyword prompt makes no call; the block gets the
// deterministic keywords.
func TestKeywordsWithoutRoomTakeTheDeterministicPath(t *testing.T) {
	sent := sentPrompts(t, `["a","b","c"]`)
	b := srcBlock(uuidA)
	b.Title, b.Content = "Traefik reverse proxy", "postgres vector index migration backup restore certificate"
	kws, err := GenerateKeywords(context.Background(), nil, windowRouter(256), &b)
	if err != nil || len(kws) < MinKeywords {
		t.Errorf("keywords %v (err %v), want the deterministic ones", kws, err)
	}
	if len(*sent) != 0 {
		t.Errorf("%d calls, want none", len(*sent))
	}
}

// TestDailyReportLeavesTheRarestClassesOut (#745, the question on the
// report's structural link section): the classes a tenant's own block types
// name have no bound, and the statement no LIMIT. A day the ceiling holds
// is shown whole; one it does not hold keeps every new block, dream link and
// decision, leaves the rarest classes out and says how many. The pass's count
// is the prompt's length with the longest system prompt a row can get.
func TestDailyReportLeavesTheRarestClassesOut(t *testing.T) {
	in := dailyInputs{Date: "2026-12-22", Budget: promptguard.BudgetDailyReport,
		Decisions:  []dailyDecisionStat{{Decision: "ADD", Count: 3}},
		DreamLinks: []dailyDreamLinkStat{{Relationship: "topical", Count: 9}},
		NewBlocks:  []dailyNewBlock{{ID: budgetID(1), Title: "first", Category: "infra"}, {ID: budgetID(2), Title: "second", Category: "infra"}},
		GuardQueue: &dailyGuardStat{NeedsReview: 2, OldestDays: 4}}
	for i := range 1000 {
		in.StructLinks = append(in.StructLinks, dailyStructuralLinkStat{LinkClass: fmt.Sprintf("acme-class-%04d", i), Origin: "sync", Count: 1000 - i})
	}
	user, blocks, rep := buildDailyPrompt(in)
	if n := dailySystemRunes("") + budgetRunes(user); n > promptguard.BudgetDailyReport {
		t.Errorf("%d runes, the ceiling is %d", n, promptguard.BudgetDailyReport)
	}
	if rep.Dropped == 0 || len(blocks) != 2 {
		t.Fatalf("report %+v, %d new blocks shown; want link classes left out and both blocks shown", rep, len(blocks))
	}
	shown := strings.Count(user, "acme-class-")
	if shown == 0 || shown+rep.Dropped != 1000 || !strings.Contains(user, "acme-class-0000") || strings.Contains(user, "acme-class-0999") {
		t.Errorf("%d classes shown, %d lines left out; want the most frequent shown and the rest counted", shown, rep.Dropped)
	}
	for _, want := range []string{"- ADD: 3\n", "- topical: 9\n", "- [infra] first\n", "- [infra] second\n", "- needs_review: 2\n",
		fmt.Sprintf("(%d weitere Zeilen ohne Platz ausgelassen)", rep.Dropped)} {
		if !strings.Contains(user, want) {
			t.Errorf("the prompt misses %q", want)
		}
	}

	in.StructLinks = in.StructLinks[:20]
	if user, _, rep := buildDailyPrompt(in); rep.Cut() || strings.Count(user, "acme-class-") != 20 || strings.Contains(user, "ausgelassen") {
		t.Errorf("a day the ceiling holds: report %+v; want every line and no note", rep)
	}

	in.Budget = promptguard.RuneBudget(128)
	if user, _, _ := buildDailyPrompt(in); user != "" {
		t.Errorf("a window of 128 tokens: a prompt of %d runes, want none", budgetRunes(user))
	}
}
