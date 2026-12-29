package dream

import (
	"context"
	"encoding/json"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/callarchive"
	"github.com/GottZ/ctx/internal/guard"
	"github.com/GottZ/ctx/internal/llm"
	"github.com/GottZ/ctx/internal/llmlog"
	"github.com/GottZ/ctx/internal/promptguard"
)

// The call contexts the two dream decide sites build while the archive
// records (#677): the scopes of every block the prompt shows, the series'
// group and nonce, the inputs the bench shims render the same prompt from,
// and metadata.call_id on the llmlog row. The wire is the chatJSON seam, so
// no row is written; what is checked is what would go to the recorder.

func archiveOn(t *testing.T) {
	t.Helper()
	callarchive.SetEnabled(func() bool { return true })
	t.Cleanup(func() { callarchive.SetEnabled(nil) })
}

// seamCalls records the call context of every call through the seam.
func seamCalls(t *testing.T, answer *llm.ChatResponse) *[]*callarchive.Call {
	t.Helper()
	var calls []*callarchive.Call
	mockChatJSON(t, func(ctx context.Context, _, _, _ string, _ *bool, _, _ string, _ llm.Options, _ time.Duration) (*llm.ChatResponse, error) {
		calls = append(calls, callarchive.CallFrom(ctx))
		return answer, nil
	})
	return &calls
}

func TestArchiveCallOfTheEvalDecide(t *testing.T) {
	archiveOn(t)
	calls := seamCalls(t, &llm.ChatResponse{Message: llm.Message{Content: "A"}, EvalCount: 1,
		TopLogprobs: logprobsFor(map[string]float64{"A": 0.9, "E": 0.1})})
	src := srcBlock(uuidA)
	c1, c2 := candBlock(uuidB), candBlock(uuidC)
	c2.Scope = "shared"
	ctx := archiveSeries(context.Background())
	nonce := promptguard.NewNonce()
	for _, c := range []BlockInfo{c1, c2} {
		if _, _, err := decideOnePair(ctx, nil, decideRouter(DecideModeAll), src, c, 0, nonce); err != nil {
			t.Fatal(err)
		}
	}
	if len(*calls) != 2 || (*calls)[0] == nil || (*calls)[1] == nil {
		t.Fatalf("calls %v: a decide call reached the wire without a call context", *calls)
	}
	a, b := (*calls)[0], (*calls)[1]
	if a.Group == "" || a.Group != b.Group || a.ID == b.ID {
		t.Errorf("group %q/%q ids %q/%q: one series is one group of two calls", a.Group, b.Group, a.ID, b.ID)
	}
	if !slices.Equal(a.Scopes, []string{"private"}) || !slices.Equal(b.Scopes, []string{"private", "shared"}) {
		t.Errorf("scopes %v / %v, want the source's and the candidate's", a.Scopes, b.Scopes)
	}
	if !slices.Equal(b.Nonces, []string{nonce}) || b.Pipeline != "dream-eval" || b.PromptID != promptDecideEval.ID {
		t.Errorf("call %+v", b)
	}
	var in decideEvalInputs
	if err := json.Unmarshal(b.Inputs, &in); err != nil {
		t.Fatal(err)
	}
	src2 := BlockInfo{ID: in.Source.ID, Title: in.Source.Title, Category: in.Source.Category, Content: in.Source.Content, UpdatedAt: in.Source.UpdatedAt}
	cand2 := BlockInfo{ID: in.Candidate.ID, Title: in.Candidate.Title, Category: in.Candidate.Category, Content: in.Candidate.Content, UpdatedAt: in.Candidate.UpdatedAt}
	if in.Budget != promptguard.BudgetDreamEval {
		t.Errorf("archived budget %d, want the ceiling of a chain whose rows declare no window", in.Budget)
	}
	s1, u1, _, _ := buildDecideEvalPrompt(src, c2, nonce, promptguard.BudgetDreamEval)
	s2, u2, _, _ := buildDecideEvalPrompt(src2, cand2, nonce, in.Budget)
	if s1 != s2 || u1 != u2 {
		t.Error("the archived inputs do not render the prompt of the call")
	}
}

func TestArchiveCallOfTheRecurrenceDecide(t *testing.T) {
	archiveOn(t)
	calls := seamCalls(t, &llm.ChatResponse{Message: llm.Message{Content: "A"}, EvalCount: 1,
		TopLogprobs: logprobsFor(map[string]float64{"A": 0.9, "C": 0.1})})
	nonce := promptguard.NewNonce()
	if _, err := confirmRecurrenceDecide(context.Background(), nil, decideRouter(DecideModeAll), srcBlock(uuidA), recCand(uuidB), nonce); err != nil {
		t.Fatal(err)
	}
	if len(*calls) != 1 || (*calls)[0] == nil {
		t.Fatal("the recurrence decide reached the wire without a call context")
	}
	c := (*calls)[0]
	if !slices.Equal(c.Scopes, []string{"private"}) || c.Pipeline != "dream-recurrence" || !slices.Equal(c.Nonces, []string{nonce}) {
		t.Errorf("call %+v", c)
	}
	var in decideRecurrenceInputs
	if err := json.Unmarshal(c.Inputs, &in); err != nil || in.TargetID != uuidB || in.Source.ID != uuidA {
		t.Errorf("inputs %+v (err %v)", in, err)
	}
}

// TestArchiveCallOffCostsNothing: with recording off no call context is
// built and the llmlog row carries no call_id.
func TestArchiveCallOffCostsNothing(t *testing.T) {
	calls := seamCalls(t, &llm.ChatResponse{Message: llm.Message{Content: "A"}, EvalCount: 1,
		TopLogprobs: logprobsFor(map[string]float64{"A": 0.9})})
	entry := &llmlog.Entry{}
	ctx := archiveCall(context.Background(), "dream-eval", promptDecideEval, nil, "n", []string{"private"}, nil, "internal", entry)
	if callarchive.CallFrom(ctx) != nil || entry.Metadata != nil {
		t.Error("recording off built a call context or stamped the row")
	}
	if _, _, err := decideOnePair(context.Background(), nil, decideRouter(DecideModeAll), srcBlock(uuidA), candBlock(uuidB), 0, "n"); err != nil {
		t.Fatal(err)
	}
	if len(*calls) != 1 || (*calls)[0] != nil {
		t.Error("recording off: a call context reached the wire")
	}
}

// BenchmarkArchiveCallVerdict is what a verdict call site adds on its path
// while the archive records (#677, review L1): the call context with the
// builder inputs of a pair at the content cap, each with its neighbours and
// links, marshalled.
func BenchmarkArchiveCallVerdict(b *testing.B) {
	callarchive.SetEnabled(func() bool { return true })
	b.Cleanup(func() { callarchive.SetEnabled(nil) })
	block := func(id string) *guard.VerdictBlock {
		vb := &guard.VerdictBlock{ID: id, Scope: "private", TypeName: "knowledge", Category: "learnings",
			Title: "Messung Lüfter", Content: strings.Repeat("Lüfter 3 dreht bei 40 °C. ", guardVerdictContentCap/26),
			Sensitivity: "internal", Tags: []string{"a", "b"}, CreatedAt: time.Now(), UpdatedAt: time.Now()}
		for i := range guardVerdictNeighbours {
			vb.Neighbours = append(vb.Neighbours, guard.VerdictNeighbour{ID: id, Scope: "private", Title: "Nachbar " + strconv.Itoa(i), CreatedAt: time.Now()})
			vb.Links = append(vb.Links, guard.VerdictLink{Relationship: "topical", OtherID: id, OtherTitle: "Link " + strconv.Itoa(i), OtherCreated: time.Now()})
		}
		return vb
	}
	n, c := block(uuidA), block(uuidB)
	b.ReportAllocs()
	for b.Loop() {
		entry := &llmlog.Entry{}
		_ = archiveCall(context.Background(), GuardVerdictPipeline, promptGuardVerdict,
			guardVerdictInputs{N: n, C: c, NFirst: true}, "0123456789abcdef", verdictScopes(n, c), verdictBlockIDs(n, c), "internal", entry)
	}
}
