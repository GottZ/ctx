package dream

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/llm"
	"github.com/GottZ/ctx/internal/promptguard"
)

// nonceOf is the one nonce a prompt pair carries: every marker id in the user
// prompt and the id the system prompt's rule names must be the same.
func nonceOf(t *testing.T, system, user string) string {
	t.Helper()
	ms := noncePat.FindAllStringSubmatch(user, -1)
	if len(ms) == 0 {
		t.Fatalf("no marker in the user prompt:\n%s", user)
	}
	for _, m := range ms {
		if m[1] != ms[0][1] {
			t.Fatalf("two nonces in one prompt (%s vs %s)", ms[0][1], m[1])
		}
	}
	if !strings.Contains(system, "id="+ms[0][1]) {
		t.Fatalf("the rule names another id than the markers")
	}
	return ms[0][1]
}

// TestDecideSeriesSharesOneNonce: every pair of one source block's decide
// link evaluation carries the same nonce — so the system prompt and the
// source block are one cacheable prefix — and the next block draws a new one.
func TestDecideSeriesSharesOneNonce(t *testing.T) {
	calls := decideSeam(t, decideResp(map[string]float64{"E": 0.9, "D": 0.1}))
	r := decideRouter(DecideModeEval)
	cands := []BlockInfo{candBlock(uuidB), candBlock(uuidC), candBlock(uuidD)}
	if _, err := EvaluateRelationships(context.Background(), nil, r, DreamOptions(), srcBlock(uuidA), cands); err != nil {
		t.Fatal(err)
	}
	if _, err := EvaluateRelationships(context.Background(), nil, r, DreamOptions(), srcBlock(uuidB), []BlockInfo{candBlock(uuidC), candBlock(uuidD)}); err != nil {
		t.Fatal(err)
	}
	if len(*calls) != 5 {
		t.Fatalf("%d calls, want 3 + 2", len(*calls))
	}
	first := nonceOf(t, (*calls)[0].system, (*calls)[0].user)
	for i, c := range (*calls)[:3] {
		if n := nonceOf(t, c.system, c.user); n != first {
			t.Errorf("pair %d of the series carries %s, want the series' %s", i, n, first)
		}
	}
	// The shared prefix: system prompt and everything up to the candidate.
	head := func(u string) string { return u[:strings.Index(u, "<candidate>")] }
	if (*calls)[1].system != (*calls)[0].system || head((*calls)[1].user) != head((*calls)[0].user) {
		t.Error("two pairs of one series do not share system prompt and source block byte for byte")
	}
	second := nonceOf(t, (*calls)[3].system, (*calls)[3].user)
	if second == first {
		t.Error("the next source block reuses the previous series' nonce")
	}
	if n := nonceOf(t, (*calls)[4].system, (*calls)[4].user); n != second {
		t.Errorf("the second series is split: %s vs %s", n, second)
	}
}

// TestDecideFallbackDrawsAFreshNonce: when the decide series falls back to
// the generating path for the block, that prompt carries its own nonce —
// nothing of the series reaches it.
func TestDecideFallbackDrawsAFreshNonce(t *testing.T) {
	resetDecideIncapable()
	t.Cleanup(resetDecideIncapable)
	calls := decideSeam(t,
		&llm.ChatResponse{Message: llm.Message{Role: "assistant", Content: "D"}, EvalCount: 1, PromptTokens: 300}, // no logprobs
		&llm.ChatResponse{Message: llm.Message{Role: "assistant", Content: "[]"}, EvalCount: 2, PromptTokens: 500},
	)
	if _, err := EvaluateRelationships(context.Background(), nil, decideRouter(DecideModeEval), DreamOptions(),
		srcBlock(uuidA), []BlockInfo{candBlock(uuidB), candBlock(uuidC)}); err != nil {
		t.Fatal(err)
	}
	if len(*calls) != 2 || (*calls)[1].opts.TopLogprobs != 0 {
		t.Fatalf("want one decide attempt and the generating fallback, got %d calls", len(*calls))
	}
	series := nonceOf(t, (*calls)[0].system, (*calls)[0].user)
	gen := noncePat.FindStringSubmatch((*calls)[1].user)
	if gen == nil || gen[1] == series || strings.Contains((*calls)[1].system, series) || strings.Contains((*calls)[1].user, series) {
		t.Errorf("the generating fallback carries the series' nonce %s", series)
	}
}

// TestRecurrenceSeriesHasItsOwnNonce: the recurrence decide pairs of one
// source share a nonce, and it is not the link series' of the same source;
// a generating confirm (recurrence not decided) draws one per prompt.
func TestRecurrenceSeriesHasItsOwnNonce(t *testing.T) {
	resetDecideIncapable()
	t.Cleanup(resetDecideIncapable)
	calls := decideSeam(t, decideResp(map[string]float64{"C": 0.9, "A": 0.1}))
	r := decideRouter(DecideModeAll)
	if _, err := EvaluateRelationships(context.Background(), nil, r, DreamOptions(), srcBlock(uuidA), []BlockInfo{candBlock(uuidB)}); err != nil {
		t.Fatal(err)
	}
	confirmRecurrences(context.Background(), nil, r, DreamOptions(), srcBlock(uuidA), []recurrenceCandidate{recCand(uuidB), recCand(uuidC), recCand(uuidD)})
	if len(*calls) != 4 {
		t.Fatalf("%d calls, want 1 link + 3 recurrence", len(*calls))
	}
	link := nonceOf(t, (*calls)[0].system, (*calls)[0].user)
	rec := nonceOf(t, (*calls)[1].system, (*calls)[1].user)
	for i, c := range (*calls)[1:] {
		if n := nonceOf(t, c.system, c.user); n != rec {
			t.Errorf("recurrence pair %d carries %s, want the series' %s", i, n, rec)
		}
	}
	if rec == link {
		t.Error("the recurrence run reuses the link series' nonce")
	}

	// Mode eval: the recurrence confirm generates — one nonce per prompt, as before.
	gen := decideSeam(t, &llm.ChatResponse{Message: llm.Message{Role: "assistant", Content: `{"verdict":"none","pattern":"","confidence":0.9}`}, EvalCount: 5, PromptTokens: 100})
	confirmRecurrences(context.Background(), nil, decideRouter(DecideModeEval), DreamOptions(), srcBlock(uuidA), []recurrenceCandidate{recCand(uuidB), recCand(uuidC)})
	if len(*gen) != 2 {
		t.Fatalf("%d generating calls, want 2", len(*gen))
	}
	a, b := noncePat.FindStringSubmatch((*gen)[0].user), noncePat.FindStringSubmatch((*gen)[1].user)
	if a == nil || b == nil || a[1] == b[1] {
		t.Error("two generating recurrence prompts share a nonce")
	}
}

// TestDecideSeriesNoncesStayWithTheirBlock: four blocks evaluated at once
// (dream.parallelism 4) — every block's pairs carry one nonce, and no nonce
// crosses to another block.
func TestDecideSeriesNoncesStayWithTheirBlock(t *testing.T) {
	var mu sync.Mutex
	byBlock := map[string]map[string]bool{}
	mockChatJSON(t, func(_ context.Context, _, _, _ string, _ *bool, sys, usr string, _ llm.Options, _ time.Duration) (*llm.ChatResponse, error) {
		src := strings.TrimPrefix(strings.SplitN(usr, "\n", 3)[1], "ID: ")
		n := noncePat.FindStringSubmatch(usr)[1]
		if !strings.Contains(sys, "id="+n) {
			return nil, fmt.Errorf("rule and markers disagree")
		}
		mu.Lock()
		if byBlock[src] == nil {
			byBlock[src] = map[string]bool{}
		}
		byBlock[src][n] = true
		mu.Unlock()
		time.Sleep(time.Millisecond) // let the four series interleave
		return decideResp(map[string]float64{"E": 0.9, "D": 0.1}), nil
	})
	r := decideRouter(DecideModeEval)
	sources := []string{uuidA, uuidB, uuidC, uuidD}
	var wg sync.WaitGroup
	for _, s := range sources {
		wg.Add(1)
		go func(s string) {
			defer wg.Done()
			cands := make([]BlockInfo, 0, 5)
			for i := 0; i < 5; i++ {
				cands = append(cands, candBlock(fmt.Sprintf("019d0000-0000-7000-9000-0000000009%02d", i)))
			}
			if _, err := EvaluateRelationships(context.Background(), nil, r, DreamOptions(), srcBlock(s), cands); err != nil {
				t.Error(err)
			}
		}(s)
	}
	wg.Wait()
	seen := map[string]string{}
	for _, s := range sources {
		ns := byBlock[s]
		if len(ns) != 1 {
			t.Errorf("block %s: %d nonces over its series, want 1", s, len(ns))
		}
		for n := range ns {
			if other, ok := seen[n]; ok {
				t.Errorf("nonce %s shared by blocks %s and %s", n, other, s)
			}
			seen[n] = s
		}
	}
}

// TestDecideBuildersTakeTheSeriesNonce: the two pair builders render with the
// nonce they are handed and draw none of their own (the census of draws is
// promptguard's nonce_scope_test.go).
func TestDecideBuildersTakeTheSeriesNonce(t *testing.T) {
	n := promptguard.NewNonce()
	s1, u1, _, _ := buildDecideEvalPrompt(srcBlock(uuidA), candBlock(uuidB), n, promptguard.BudgetDreamEval)
	s2, u2, _, _ := buildDecideEvalPrompt(srcBlock(uuidA), candBlock(uuidC), n, promptguard.BudgetDreamEval)
	if nonceOf(t, s1, u1) != n || nonceOf(t, s2, u2) != n {
		t.Error("the link pair builder does not render the nonce it was handed")
	}
	rs, ru, _ := buildDecideRecurrencePrompt(srcBlock(uuidA), recCand(uuidB), n, promptguard.BudgetDreamEval)
	if nonceOf(t, rs, ru) != n {
		t.Error("the recurrence pair builder does not render the nonce it was handed")
	}
}

// TestRecurrenceDecideFallbackDrawsAFreshNonce: in mode all a pair whose
// decide confirm falls back (no logprobs) takes the generating prompt — with
// its own nonce, not the series'.
func TestRecurrenceDecideFallbackDrawsAFreshNonce(t *testing.T) {
	resetDecideIncapable()
	t.Cleanup(resetDecideIncapable)
	calls := decideSeam(t,
		&llm.ChatResponse{Message: llm.Message{Role: "assistant", Content: "A"}, EvalCount: 1, PromptTokens: 300}, // no logprobs
		&llm.ChatResponse{Message: llm.Message{Role: "assistant", Content: `{"verdict":"none","pattern":"","confidence":0.9}`}, EvalCount: 5, PromptTokens: 100},
	)
	confirmRecurrences(context.Background(), nil, decideRouter(DecideModeAll), DreamOptions(), srcBlock(uuidA), []recurrenceCandidate{recCand(uuidB)})
	if len(*calls) != 2 || (*calls)[0].opts.TopLogprobs == 0 || (*calls)[1].opts.TopLogprobs != 0 {
		t.Fatalf("want a decide confirm and its generating fallback, got %d calls", len(*calls))
	}
	series := nonceOf(t, (*calls)[0].system, (*calls)[0].user)
	gen := noncePat.FindStringSubmatch((*calls)[1].user)
	if gen == nil || gen[1] == series || strings.Contains((*calls)[1].system, series) {
		t.Errorf("the generating recurrence fallback carries the series' nonce %s", series)
	}
}

// TestDecideNextSeriesOfTheSameSourceDrawsFresh: the exception is one nonce
// per SERIES, never one per source block — the next series of the same block
// (a re-dream in a later cycle, with a router built fresh as RunDreamCycle
// builds it) draws a new nonce, for the link evaluation and for the
// recurrence run alike. The other tests here compare one block's series with
// another block's; a nonce cached per source block (across cycles) would
// pass them all.
func TestDecideNextSeriesOfTheSameSourceDrawsFresh(t *testing.T) {
	resetDecideIncapable()
	t.Cleanup(resetDecideIncapable)
	calls := decideSeam(t, decideResp(map[string]float64{"E": 0.9, "D": 0.1}))
	for k := 0; k < 2; k++ {
		if _, err := EvaluateRelationships(context.Background(), nil, decideRouter(DecideModeEval), DreamOptions(),
			srcBlock(uuidA), []BlockInfo{candBlock(uuidB), candBlock(uuidC)}); err != nil {
			t.Fatal(err)
		}
	}
	if len(*calls) != 4 {
		t.Fatalf("%d calls, want 2 + 2", len(*calls))
	}
	if a, b := nonceOf(t, (*calls)[0].system, (*calls)[0].user), nonceOf(t, (*calls)[2].system, (*calls)[2].user); a == b {
		t.Errorf("link series: the next series of the same source block reuses the earlier one's nonce %s", a)
	}

	rec := decideSeam(t, decideResp(map[string]float64{"C": 0.9, "A": 0.1}))
	for k := 0; k < 2; k++ {
		confirmRecurrences(context.Background(), nil, decideRouter(DecideModeAll), DreamOptions(), srcBlock(uuidA),
			[]recurrenceCandidate{recCand(uuidB), recCand(uuidC)})
	}
	if len(*rec) != 4 {
		t.Fatalf("%d recurrence calls, want 2 + 2", len(*rec))
	}
	if a, b := nonceOf(t, (*rec)[0].system, (*rec)[0].user), nonceOf(t, (*rec)[2].system, (*rec)[2].user); a == b {
		t.Errorf("recurrence series: the next run for the same source block reuses the earlier one's nonce %s", a)
	}
}
