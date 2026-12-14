package dream

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/llm"
)

// thinkingDreamRow is a dream row with the live default (think false,
// enable_thinking false in extra_body) and thinking levels for callers.
func thinkingDreamRow(host string, callers map[string]string) backends.Backend {
	ctk := func(v map[string]any) map[string]any { return map[string]any{"chat_template_kwargs": v} }
	return backends.Backend{
		ID: "dream-row", Name: "dream-row", Host: host, Protocol: backends.ProtocolOpenAI,
		Trust: backends.TrustFull, Locality: "lan", Roles: []string{backends.RoleDream, backends.RoleDigest}, Priority: 100, Enabled: true,
		ModelMap: map[string]backends.ModelSpec{"default": {Model: "m", Params: map[string]any{"think": false},
			Thinking: &backends.ThinkingSpec{Levels: map[string]map[string]any{
				"off": ctk(map[string]any{"enable_thinking": false}), "low": ctk(map[string]any{"reasoning_effort": "low"}),
			}, Callers: callers}}},
		ExtraBody: map[string]any{"chat_template_kwargs": map[string]any{"enable_thinking": false}},
	}
}

// TestDreamStagesNameTheirCaller: a generating dream stage names its llmlog
// pipeline as caller, so a row's thinking.callers reaches it — the temporal
// review at its own stage, and not at another stage's.
func TestDreamStagesNameTheirCaller(t *testing.T) {
	var mu sync.Mutex
	var bodies []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var m map[string]any
		_ = json.Unmarshal(raw, &m)
		mu.Lock()
		bodies = append(bodies, m)
		mu.Unlock()
		_, _ = io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"{}"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1}}`)
	}))
	defer srv.Close()
	review := func(callers map[string]string) map[string]any {
		t.Helper()
		p := backends.NewPool(nil, nil)
		p.SeedSnapshotForTest([]backends.Backend{thinkingDreamRow(srv.URL, callers)})
		r := &Router{Pool: p, Admit: testAdmit()}
		block := srcBlock(uuidA)
		if _, _, _, err := r.temporalReview(context.Background(), &block, "user prompt", llm.Options{}); err != nil {
			t.Fatal(err)
		}
		mu.Lock()
		defer mu.Unlock()
		return bodies[len(bodies)-1]
	}
	at := review(map[string]string{"dream-temporal": "low"})
	if ctk, _ := at["chat_template_kwargs"].(map[string]any); ctk["reasoning_effort"] != "low" || len(ctk) != 1 {
		t.Errorf("dream-temporal at low: chat_template_kwargs = %v", at["chat_template_kwargs"])
	}
	if _, ok := at["reasoning"]; ok {
		t.Errorf("dream-temporal at low still sends reasoning = %v", at["reasoning"])
	}
	other := review(map[string]string{"dream-eval": "low", "dream-keywords": "low"})
	if ctk, _ := other["chat_template_kwargs"].(map[string]any); ctk["enable_thinking"] != false || len(ctk) != 1 {
		t.Errorf("another stage's caller moved the temporal review: chat_template_kwargs = %v", other["chat_template_kwargs"])
	}

	// The keyword stage through the test seam: the options it hands the
	// wire name dream-keywords and think at the row's stage.
	var seen []llm.Options
	prev := chatJSON
	chatJSON = func(_ context.Context, _, _, _ string, _ *bool, _, _ string, opts llm.Options, _ time.Duration) (*llm.ChatResponse, error) {
		seen = append(seen, opts)
		return &llm.ChatResponse{Message: llm.Message{Content: `["alpha","beta","gamma","delta","epsilon","zeta"]`}}, nil
	}
	defer func() { chatJSON = prev }()
	p := backends.NewPool(nil, nil)
	p.SeedSnapshotForTest([]backends.Backend{thinkingDreamRow(srv.URL, map[string]string{"dream-keywords": "low"})})
	blk := srcBlock(uuidA)
	if _, err := GenerateKeywords(context.Background(), nil, &Router{Pool: p, Admit: testAdmit()}, &blk); err != nil {
		t.Fatal(err)
	}
	if len(seen) == 0 || seen[0].Caller != "dream-keywords" || !seen[0].ThinkingOn() {
		t.Fatalf("keywords options %+v, want caller dream-keywords thinking", seen)
	}
}

// TestEvaluateRelationships_EmptyCutAnswerRetries: an empty answer cut at the
// output cap (a call that thinks ran out in its trace) is no zero-link
// verdict — it takes the bounded cap retry; an empty answer that stopped is
// the verdict it always was.
func TestEvaluateRelationships_EmptyCutAnswerRetries(t *testing.T) {
	seen := scriptedChat(t,
		scriptedAnswer{"", 600, "length"},
		scriptedAnswer{validArray, 300, "stop"},
	)
	links, err := EvaluateRelationships(context.Background(), nil, retryRouter(2), llm.Options{NumPredict: 600},
		srcBlock(uuidA), []BlockInfo{candBlock(uuidB)})
	if err != nil || len(links) != 1 || len(*seen) != 2 {
		t.Fatalf("links %+v err %v calls %d, want the retry's link after two calls", links, err, len(*seen))
	}
	// A provider that sends no finish_reason but the cap's tokens: the same
	// cut (capHit's token rule).
	seen = scriptedChat(t,
		scriptedAnswer{"", 600, ""},
		scriptedAnswer{validArray, 300, "stop"},
	)
	links, err = EvaluateRelationships(context.Background(), nil, retryRouter(2), llm.Options{NumPredict: 600},
		srcBlock(uuidA), []BlockInfo{candBlock(uuidB)})
	if err != nil || len(links) != 1 || len(*seen) != 2 {
		t.Fatalf("no finish_reason: links %+v err %v calls %d, want the retry's link after two calls", links, err, len(*seen))
	}
	seen = scriptedChat(t, scriptedAnswer{"", 1, "stop"})
	links, err = EvaluateRelationships(context.Background(), nil, retryRouter(2), llm.Options{NumPredict: 600},
		srcBlock(uuidA), []BlockInfo{candBlock(uuidB)})
	if err != nil || len(links) != 0 || len(*seen) != 1 {
		t.Fatalf("links %+v err %v calls %d, want the zero-link verdict after one call", links, err, len(*seen))
	}
}
