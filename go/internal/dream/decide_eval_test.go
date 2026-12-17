package dream

import (
	"context"
	"errors"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/llm"
)

// resetDecideIncapable clears the process-wide capability memo between tests.
func resetDecideIncapable() {
	decideIncapable.mu.Lock()
	decideIncapable.seen = map[string]time.Time{}
	decideIncapable.mu.Unlock()
}

// decideRouter is newTestRouter with decide mode armed.
func decideRouter(mode string) *Router {
	r := newTestRouter()
	r.DecideMode = mode
	return r
}

// logprobsFor builds a first-token top-logprobs list from label→probability.
func logprobsFor(probs map[string]float64) []llm.TokenLogprob {
	out := make([]llm.TokenLogprob, 0, len(probs))
	for tok, p := range probs {
		out = append(out, llm.TokenLogprob{Token: tok, Logprob: math.Log(p)})
	}
	return out
}

// decideSeam installs a chatJSON seam answering call i with answers[i] (the
// last answer repeats). Every call is recorded: system prompt, user prompt and
// the resolved Options, so a test can pin the wire shape of a decide call.
type decideCall struct {
	system, user string
	opts         llm.Options
}

func decideSeam(t *testing.T, answers ...*llm.ChatResponse) *[]decideCall {
	t.Helper()
	calls := make([]decideCall, 0, len(answers))
	mockChatJSON(t, func(_ context.Context, _, _, _ string, _ *bool, sys, usr string, opts llm.Options, _ time.Duration) (*llm.ChatResponse, error) {
		calls = append(calls, decideCall{system: sys, user: usr, opts: opts})
		a := answers[len(answers)-1]
		if len(calls) <= len(answers) {
			a = answers[len(calls)-1]
		}
		return a, nil
	})
	return &calls
}

func decideResp(probs map[string]float64) *llm.ChatResponse {
	return &llm.ChatResponse{
		Message:      llm.Message{Role: "assistant", Content: "D"},
		EvalCount:    1,
		PromptTokens: 300,
		FinishReason: "length",
		TopLogprobs:  logprobsFor(probs),
	}
}

func TestDecideEval_HappyPath_OneRowPerCandidate(t *testing.T) {
	calls := decideSeam(t,
		decideResp(map[string]float64{"D": 0.80, "E": 0.15, "C": 0.05}), // topical, P(link)=0.85
		decideResp(map[string]float64{"E": 0.90, "D": 0.10}),            // none
		decideResp(map[string]float64{"C": 0.50, "D": 0.30, "E": 0.20}), // factual, P(link)=0.80
	)
	links, err := EvaluateRelationships(context.Background(), nil, decideRouter(DecideModeEval), DreamOptions(),
		srcBlock(uuidA), []BlockInfo{candBlock(uuidB), candBlock(uuidC), candBlock(uuidD)})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(*calls) != 3 {
		t.Fatalf("calls = %d, want one per candidate", len(*calls))
	}
	if len(links) != 2 {
		t.Fatalf("links = %+v, want 2", links)
	}
	if links[0].TargetID != uuidB || links[0].Relationship != "topical" || math.Abs(links[0].Confidence-0.85) > 1e-9 || links[0].Floored {
		t.Fatalf("link 0 = %+v", links[0])
	}
	if links[1].TargetID != uuidD || links[1].Relationship != "factual" || math.Abs(links[1].Confidence-0.80) > 1e-9 {
		t.Fatalf("link 1 = %+v", links[1])
	}
	// Wire shape of a decide call: one token, top-20 alternatives, greedy,
	// pairwise prompt (the candidate id appears, the other candidates do not).
	c0 := (*calls)[0]
	if c0.opts.NumPredict != 1 || c0.opts.TopLogprobs != 20 || c0.opts.Temperature != 0 {
		t.Fatalf("decide options on the wire = %+v", c0.opts)
	}
	if !strings.Contains(c0.user, uuidB) || strings.Contains(c0.user, uuidC) {
		t.Fatalf("pairwise prompt must carry exactly its candidate: %s", c0.user)
	}
	if !strings.Contains(c0.system, "A = supersedes") {
		t.Fatalf("decide system prompt missing letter contract")
	}
}

func TestDecideEval_ConfidenceIsLinkProbability_GateApplies(t *testing.T) {
	// D wins the argmax, but P(none)=0.40 → P(link)=0.60 < the built-in
	// decide link gate 0.7: the link is dropped, as production would.
	decideSeam(t, decideResp(map[string]float64{"D": 0.60, "E": 0.40}))
	links, err := EvaluateRelationships(context.Background(), nil, decideRouter(DecideModeAll), DreamOptions(),
		srcBlock(uuidA), []BlockInfo{candBlock(uuidB)})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(links) != 0 {
		t.Fatalf("below-gate link must be dropped, got %+v", links)
	}
}

func TestDecideEval_SupersedesDirectionDowngraded(t *testing.T) {
	// Source created BEFORE the candidate was updated → supersedes is
	// direction-inverted and downgrades to topical (Welle 46 constraint).
	decideSeam(t, decideResp(map[string]float64{"A": 0.90, "E": 0.10}))
	links, err := EvaluateRelationships(context.Background(), nil, decideRouter(DecideModeEval), DreamOptions(),
		srcBlock(uuidA), []BlockInfo{candBlock(uuidB)})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(links) != 1 || links[0].Relationship != "topical" {
		t.Fatalf("want direction downgrade to topical, got %+v", links)
	}
}

func TestDecideEval_HardCapFive(t *testing.T) {
	decideSeam(t, decideResp(map[string]float64{"D": 0.95, "E": 0.05}))
	cands := []BlockInfo{candBlock(uuidB), candBlock(uuidC), candBlock(uuidD), candBlock(uuidE), candBlock(uuidF), candBlock(uuidG)}
	links, err := EvaluateRelationships(context.Background(), nil, decideRouter(DecideModeEval), DreamOptions(), srcBlock(uuidA), cands)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(links) != MaxLinksPerCycle {
		t.Fatalf("links = %d, want hard cap %d", len(links), MaxLinksPerCycle)
	}
}

func TestDecideEval_NoLogprobs_FallsBackToGeneration(t *testing.T) {
	resetDecideIncapable()
	t.Cleanup(resetDecideIncapable)
	// First call: a backend that ignored top_logprobs. The block is then
	// re-evaluated through the generating path, whose answer is a JSON array.
	calls := decideSeam(t,
		&llm.ChatResponse{Message: llm.Message{Role: "assistant", Content: "D"}, EvalCount: 1, PromptTokens: 300},
		&llm.ChatResponse{Message: llm.Message{Role: "assistant", Content: `[{"target_id":"` + uuidB + `","type":"topical","confidence":0.9}]`}, EvalCount: 20, PromptTokens: 500},
	)
	links, err := EvaluateRelationships(context.Background(), nil, decideRouter(DecideModeEval), DreamOptions(),
		srcBlock(uuidA), []BlockInfo{candBlock(uuidB), candBlock(uuidC)})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(*calls) != 2 {
		t.Fatalf("calls = %d, want 1 decide attempt + 1 generating fallback", len(*calls))
	}
	if (*calls)[1].opts.TopLogprobs != 0 || (*calls)[1].opts.NumPredict != DefaultNumPredict {
		t.Fatalf("fallback must be the generating call: %+v", (*calls)[1].opts)
	}
	if len(links) != 1 || links[0].TargetID != uuidB || links[0].Relationship != "topical" {
		t.Fatalf("fallback links = %+v", links)
	}
}

func TestDecideEval_ThinkingToken_FallsBack(t *testing.T) {
	// Logprobs present but the first token is a thinking tag: no label mass →
	// fallback, not a fabricated decision.
	calls := decideSeam(t,
		decideResp(map[string]float64{"<think>": 0.99}),
		&llm.ChatResponse{Message: llm.Message{Role: "assistant", Content: "[]"}, EvalCount: 2, PromptTokens: 500},
	)
	links, err := EvaluateRelationships(context.Background(), nil, decideRouter(DecideModeEval), DreamOptions(),
		srcBlock(uuidA), []BlockInfo{candBlock(uuidB)})
	if err != nil || len(links) != 0 || len(*calls) != 2 {
		t.Fatalf("links=%+v err=%v calls=%d", links, err, len(*calls))
	}
}

func TestDecideEval_WireError_Propagates(t *testing.T) {
	mockChatJSON(t, func(context.Context, string, string, string, *bool, string, string, llm.Options, time.Duration) (*llm.ChatResponse, error) {
		return nil, errors.New("boom")
	})
	_, err := EvaluateRelationships(context.Background(), nil, decideRouter(DecideModeEval), DreamOptions(),
		srcBlock(uuidA), []BlockInfo{candBlock(uuidB)})
	if err == nil || !strings.Contains(err.Error(), "dream: evaluate (decide)") {
		t.Fatalf("want wrapped wire error, got %v", err)
	}
}

func TestDecideEval_SupersedesSplit_FailsGate(t *testing.T) {
	// supersedes wins the argmax at 26 % while P(link)=0.90: with the type's
	// own probability the link fails the 0.7 gate and nothing is written.
	decideSeam(t, decideResp(map[string]float64{"A": 0.26, "B": 0.15, "C": 0.24, "D": 0.25, "E": 0.10}))
	links, err := EvaluateRelationships(context.Background(), nil, decideRouter(DecideModeEval), DreamOptions(),
		srcBlock(uuidA), []BlockInfo{candBlock(uuidB)})
	if err != nil || len(links) != 0 {
		t.Fatalf("links=%+v err=%v", links, err)
	}
}

func TestDecideEval_IncapableBackendMemo_SkipsDecideNextBlock(t *testing.T) {
	resetDecideIncapable()
	t.Cleanup(resetDecideIncapable)
	calls := decideSeam(t,
		&llm.ChatResponse{Message: llm.Message{Role: "assistant", Content: "D"}, EvalCount: 1, PromptTokens: 300}, // no logprobs
		&llm.ChatResponse{Message: llm.Message{Role: "assistant", Content: "[]"}, EvalCount: 2, PromptTokens: 500},
	)
	r := decideRouter(DecideModeEval)
	if _, err := EvaluateRelationships(context.Background(), nil, r, DreamOptions(), srcBlock(uuidA), []BlockInfo{candBlock(uuidB)}); err != nil {
		t.Fatalf("first block: %v", err)
	}
	if len(*calls) != 2 {
		t.Fatalf("first block: %d calls, want decide attempt + generating fallback", len(*calls))
	}
	// Second block on the same chain: the memo skips the decide attempt.
	if _, err := EvaluateRelationships(context.Background(), nil, r, DreamOptions(), srcBlock(uuidA), []BlockInfo{candBlock(uuidC)}); err != nil {
		t.Fatalf("second block: %v", err)
	}
	if len(*calls) != 3 || (*calls)[2].opts.TopLogprobs != 0 {
		t.Fatalf("second block must go straight to generation: %d calls, last opts %+v", len(*calls), (*calls)[len(*calls)-1].opts)
	}
	if decideCapable(r, "dream", srcBlock(uuidA).Sensitivity) {
		t.Fatal("memo must report the chain's first row as incapable")
	}
}

// decideRow is a dream row of model m at priority 100 in scope.
func decideRow(id, name, scope string) backends.Backend {
	return backends.Backend{
		ID: id, Name: name, Host: "h-" + id, APIKey: "k",
		Trust: backends.TrustFull, Locality: "lan", Scope: scope,
		Roles:    []string{backends.RoleDream},
		ModelMap: map[string]backends.ModelSpec{"default": {Model: "m"}},
		Priority: 100, Enabled: true,
	}
}

// The memo is bound to the row that answered, not to its name: names are
// unique per scope only, so a row of another tenant with the same name never
// answered for the row that failed.
func TestDecideCapable_MemoIsTheRowsNotItsNames(t *testing.T) {
	resetDecideIncapable()
	t.Cleanup(resetDecideIncapable)
	p := backends.NewPool(nil, nil)
	p.SeedSnapshotForTest([]backends.Backend{decideRow("row-a", "spark", "tenant-a"), decideRow("row-b", "spark", "tenant-b")})
	ra := &Router{Pool: p, Admit: testAdmit(), Tenant: "tenant-a", DecideMode: DecideModeEval}
	rb := &Router{Pool: p, Admit: testAdmit(), Tenant: "tenant-b", DecideMode: DecideModeEval}
	decideSeam(t,
		&llm.ChatResponse{Message: llm.Message{Role: "assistant", Content: "D"}, EvalCount: 1, PromptTokens: 300}, // no logprobs
		&llm.ChatResponse{Message: llm.Message{Role: "assistant", Content: "[]"}, EvalCount: 2, PromptTokens: 500},
	)
	if _, err := EvaluateRelationships(context.Background(), nil, ra, DreamOptions(), srcBlock(uuidA), []BlockInfo{candBlock(uuidB)}); err != nil {
		t.Fatalf("tenant-a block: %v", err)
	}
	if decideCapable(ra, backends.RoleDream, srcBlock(uuidA).Sensitivity) {
		t.Fatal("tenant-a: its row answered without logprobs, the memo must skip decide there")
	}
	if !decideCapable(rb, backends.RoleDream, srcBlock(uuidA).Sensitivity) {
		t.Fatal("tenant-b: its own row of the same name never answered — the memo of tenant-a's row must not skip decide here")
	}
}

// Among the rows of the first equal-priority group, which share the calls,
// a member's failure says nothing about the others: decide is skipped only
// when every row the call may go to first is memoised.
func TestDecideCapable_PeerFailureDoesNotStandForTheGroup(t *testing.T) {
	resetDecideIncapable()
	t.Cleanup(resetDecideIncapable)
	p := backends.NewPool(nil, nil)
	p.SeedSnapshotForTest([]backends.Backend{decideRow("id-1", "p1", backends.GlobalScope), decideRow("id-2", "p2", backends.GlobalScope)})
	r := &Router{Pool: p, Admit: testAdmit(), DecideMode: DecideModeEval}
	chain, err := p.Chain(backends.RoleDream, srcBlock(uuidA).Sensitivity, "")
	if err != nil || len(chain) != 2 {
		t.Fatalf("chain = %v, %v", chain, err)
	}
	if members, _ := backends.Balanced(chain, 0, backends.RoleDream, func(*backends.Backend) bool { return true }, ""); len(members) != 2 {
		t.Fatalf("fixture: p1 and p2 must form one group, got members %v", members)
	}
	noteDecideIncapable(&chain[1], llm.ErrNoLogprobs)
	if !decideCapable(r, backends.RoleDream, srcBlock(uuidA).Sensitivity) {
		t.Fatal("one member without logprobs vetoed decide for its peer that never failed")
	}
	noteDecideIncapable(&chain[0], llm.ErrNoLogprobs)
	if decideCapable(r, backends.RoleDream, srcBlock(uuidA).Sensitivity) {
		t.Fatal("every member of the first group is memoised: decide must be skipped")
	}
}

func TestDecideEval_LowLabelMass_FallsBack(t *testing.T) {
	// Prose start with a sliver of label mass → ErrNoLabelMass → generating
	// path; no memo (a prompt property, not a backend property).
	resetDecideIncapable()
	t.Cleanup(resetDecideIncapable)
	calls := decideSeam(t,
		decideResp(map[string]float64{"The": 0.90, "D": 0.09, "E": 0.01}),
		&llm.ChatResponse{Message: llm.Message{Role: "assistant", Content: "[]"}, EvalCount: 2, PromptTokens: 500},
	)
	r := decideRouter(DecideModeEval)
	if _, err := EvaluateRelationships(context.Background(), nil, r, DreamOptions(), srcBlock(uuidA), []BlockInfo{candBlock(uuidB)}); err != nil {
		t.Fatal(err)
	}
	if len(*calls) != 2 || !decideCapable(r, "dream", srcBlock(uuidA).Sensitivity) {
		t.Fatalf("calls=%d capable=%v", len(*calls), decideCapable(r, "dream", srcBlock(uuidA).Sensitivity))
	}
}

func TestDecideEval_ModeOff_UsesGeneration(t *testing.T) {
	calls := decideSeam(t, &llm.ChatResponse{Message: llm.Message{Role: "assistant", Content: "[]"}, EvalCount: 2, PromptTokens: 500})
	for _, mode := range []string{"", DecideModeOff} {
		*calls = (*calls)[:0]
		_, err := EvaluateRelationships(context.Background(), nil, decideRouter(mode), DreamOptions(),
			srcBlock(uuidA), []BlockInfo{candBlock(uuidB), candBlock(uuidC)})
		if err != nil {
			t.Fatalf("mode %q: %v", mode, err)
		}
		if len(*calls) != 1 || (*calls)[0].opts.TopLogprobs != 0 {
			t.Fatalf("mode %q must make ONE generating call, got %d (%+v)", mode, len(*calls), *calls)
		}
	}
}

func TestDecisionToLink_ArgmaxTypeAndLinkProbability(t *testing.T) {
	d := llm.Decision{Best: "D", Probs: map[string]float64{"A": 0.05, "B": 0.10, "C": 0.30, "D": 0.35, "E": 0.20}}
	l, ok := decisionToLink(uuidB, d)
	if !ok || l.Relationship != "topical" || math.Abs(l.Confidence-0.80) > 1e-9 || l.Floored {
		t.Fatalf("%+v %v", l, ok)
	}
	// supersedes carries its own probability, not 1 − P(none): a 26 % split
	// must not retire a block.
	d = llm.Decision{Best: "A", Probs: map[string]float64{"A": 0.26, "B": 0.15, "C": 0.24, "D": 0.25, "E": 0.10}}
	l, ok = decisionToLink(uuidB, d)
	if !ok || l.Relationship != "supersedes" || math.Abs(l.Confidence-0.26) > 1e-9 {
		t.Fatalf("supersedes confidence must be P(supersedes): %+v %v", l, ok)
	}
	if _, ok := decisionToLink(uuidB, llm.Decision{Best: "E", Probs: map[string]float64{"E": 0.9, "D": 0.1}}); ok {
		t.Fatal("none must yield no link")
	}
}

func TestWantDecide(t *testing.T) {
	cases := []struct {
		mode      string
		eval, rec bool
	}{
		{"", false, false}, {"off", false, false}, {"eval", true, false}, {"all", true, true}, {" ALL ", true, true},
	}
	for _, c := range cases {
		r := &Router{DecideMode: c.mode}
		if got := wantDecide(r, decideStageEval); got != c.eval {
			t.Fatalf("mode %q eval = %v", c.mode, got)
		}
		if got := wantDecide(r, decideStageRecurrence); got != c.rec {
			t.Fatalf("mode %q recurrence = %v", c.mode, got)
		}
	}
	if wantDecide(nil, decideStageEval) {
		t.Fatal("nil router must be off")
	}
}

func TestApplyTieDistance(t *testing.T) {
	phi := DecideTieOddsDefault
	link := func(id string, c float64) Link { return Link{TargetID: id, Relationship: "topical", Confidence: c} }
	ids := func(ls []Link) string {
		out := make([]string, len(ls))
		for i, l := range ls {
			out[i] = l.TargetID
		}
		return strings.Join(out, ",")
	}
	cases := []struct {
		name    string
		links   []Link
		odds    float64
		want    string
		dropped int
	}{
		// 0.97 → odds 32.3; 0.96 → 24 (ratio 1.35, tie); 0.95 → 19 (1.70, not
		// a tie under φ); 0.80 → 4 (8.1).
		{"off keeps all", []Link{link("a", .97), link("b", .80)}, 0, "a,b", 0},
		{"phi keeps anchor and near-tie", []Link{link("a", .97), link("b", .96), link("c", .95), link("d", .80)}, phi, "a,b", 2},
		{"anchor found anywhere, order kept", []Link{link("d", .80), link("b", .96), link("a", .97)}, phi, "b,a", 1},
		{"one = anchor and exact ties", []Link{link("a", .9), link("b", .9), link("c", .89)}, 1, "a,b", 1},
		{"relative, not absolute: low anchor keeps its tie", []Link{link("a", .75), link("b", .70)}, phi, "a,b", 0},
		{"saturated anchor stays finite", []Link{link("a", 1), link("b", .999999999)}, phi, "a,b", 0},
		{"single link untouched", []Link{link("a", .7)}, phi, "a", 0},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, dropped := applyTieDistance(c.links, c.odds)
			if ids(got) != c.want || dropped != c.dropped {
				t.Fatalf("got %s (dropped %d), want %s (dropped %d)", ids(got), dropped, c.want, c.dropped)
			}
		})
	}
}

func TestDecideEval_TieDistance_WritesAnchorAndNearTies(t *testing.T) {
	// Three gated links (all >= 0.7); under φ only the anchor 0.97 and its
	// near-tie 0.96 are ties, 0.80 is not — the pre-rule path wrote all three.
	decideSeam(t,
		decideResp(map[string]float64{"D": 0.80, "E": 0.20}),
		decideResp(map[string]float64{"D": 0.97, "E": 0.03}),
		decideResp(map[string]float64{"D": 0.96, "E": 0.04}),
	)
	r := decideRouter(DecideModeAll)
	r.DecideTieOdds = DecideTieOddsDefault
	links, err := EvaluateRelationships(context.Background(), nil, r, DreamOptions(),
		srcBlock(uuidA), []BlockInfo{candBlock(uuidB), candBlock(uuidC), candBlock(uuidD)})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	got := map[string]bool{}
	for _, l := range links {
		got[l.TargetID] = true
	}
	if len(links) != 2 || !got[uuidC] || !got[uuidD] {
		t.Fatalf("want anchor %s + near-tie %s, got %+v", uuidC, uuidD, links)
	}
}

func TestEnforceCausalDirection(t *testing.T) {
	src := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	older := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	newer := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	cands := []BlockInfo{
		{ID: "ok", CreatedAt: newer, UpdatedAt: newer},    // source predates target: causal stays
		{ID: "inv", CreatedAt: older, UpdatedAt: older},   // source newer: downgrade
		{ID: "gap", CreatedAt: older, UpdatedAt: newer},   // CreatedAt wins over UpdatedAt: downgrade
		{ID: "fallback", UpdatedAt: older},                // no CreatedAt: UpdatedAt approximation
		{ID: "topic", CreatedAt: older, UpdatedAt: older}, // non-causal untouched
	}
	in := []Link{
		{TargetID: "ok", Relationship: "causal"},
		{TargetID: "inv", Relationship: "causal"},
		{TargetID: "gap", Relationship: "causal"},
		{TargetID: "fallback", Relationship: "causal"},
		{TargetID: "topic", Relationship: "factual"},
		{TargetID: "unknown", Relationship: "causal"}, // not a candidate: left for filterValidCandidates
	}
	out, n := enforceCausalDirection(in, src, cands)
	want := []string{"causal", "topical", "topical", "topical", "factual", "causal"}
	for i, l := range out {
		if l.Relationship != want[i] {
			t.Errorf("%s: relationship %q, want %q", l.TargetID, l.Relationship, want[i])
		}
	}
	if n != 3 {
		t.Fatalf("downgraded = %d, want 3", n)
	}
}

func TestDecideEval_WrongDirectionCausalAnchor_KeepsItsTies(t *testing.T) {
	// The anchor (P(link) 0.99) is causal but the source does NOT predate the
	// candidate, so acceptCausal in WriteLinks would reject it at write time.
	// Before the fix it reached WriteLinks as causal, anchored the tie
	// distance on the way and was then dropped — the block could end with no
	// eval link at all. Now it is downgraded to topical before the tie
	// distance, and its near-tie (0.985: odds ratio 1.51 < φ) survives too.
	decideSeam(t,
		decideResp(map[string]float64{"B": 0.99, "E": 0.01}),
		decideResp(map[string]float64{"D": 0.985, "E": 0.015}),
	)
	r := decideRouter(DecideModeAll)
	r.DecideTieOdds = DecideTieOddsDefault
	src := srcBlock(uuidA)
	src.CreatedAt = time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC) // newer than both candidates
	links, err := EvaluateRelationships(context.Background(), nil, r, DreamOptions(),
		src, []BlockInfo{candBlock(uuidB), candBlock(uuidC)})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	got := map[string]string{}
	for _, l := range links {
		got[l.TargetID] = l.Relationship
	}
	if got[uuidB] != "topical" || got[uuidC] != "topical" || len(links) != 2 {
		t.Fatalf("want wrong-direction causal anchor downgraded to topical plus its tie, got %+v", links)
	}
}
