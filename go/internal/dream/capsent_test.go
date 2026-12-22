package dream

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/llm"
)

// silentAnswer is what a provider answers that names no stop reason: a
// content and its token count.
type silentAnswer struct {
	content string
	tokens  int
}

// silentRow is a dream row on a wire that answers call i with answers[i] and
// no stop reason; caps records the output cap of every request as the
// provider read it (options.num_predict, or max_completion_tokens where it is
// stated, else max_tokens).
func silentRow(t *testing.T, protocol backends.Protocol, answers ...silentAnswer) (row backends.Backend, caps *[]int) {
	t.Helper()
	caps = &[]int{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var req struct {
			MaxTokens           int `json:"max_tokens"`
			MaxCompletionTokens int `json:"max_completion_tokens"`
			Options             struct {
				NumPredict int `json:"num_predict"`
			} `json:"options"`
		}
		if err := json.Unmarshal(raw, &req); err != nil {
			t.Errorf("request body: %v", err)
		}
		sent := req.MaxTokens
		if protocol == backends.ProtocolOllama {
			sent = req.Options.NumPredict
		}
		if req.MaxCompletionTokens > 0 {
			sent = req.MaxCompletionTokens
		}
		*caps = append(*caps, sent)
		a := answers[min(len(*caps), len(answers))-1]
		var out any
		switch protocol {
		case backends.ProtocolAnthropic:
			out = map[string]any{"content": []any{map[string]any{"type": "text", "text": a.content}},
				"usage": map[string]any{"input_tokens": 100, "output_tokens": a.tokens}}
		case backends.ProtocolOpenAI:
			out = map[string]any{"choices": []any{map[string]any{"message": map[string]any{"role": "assistant", "content": a.content}}},
				"usage": map[string]any{"prompt_tokens": 100, "completion_tokens": a.tokens}}
		default:
			out = map[string]any{"message": map[string]any{"role": "assistant", "content": a.content},
				"prompt_eval_count": 100, "eval_count": a.tokens}
		}
		_ = json.NewEncoder(w).Encode(out)
	}))
	t.Cleanup(srv.Close)
	return backends.Backend{
		ID: "silent-row", Name: "silent-row", Host: srv.URL, Protocol: protocol,
		Trust: backends.TrustFull, Locality: "lan", Roles: []string{backends.RoleDream},
		ModelMap: map[string]backends.ModelSpec{"default": {Model: "m"}},
		Priority: 100, Enabled: true,
	}, caps
}

// TestEvaluateRelationships_CutAtTheRowsCap (issue #631): without a stop
// reason an answer is a cut when it reached the cap its attempt was sent —
// the row's params.max_tokens or its pin, not the caller's 600 — and an
// answer that stayed below a wider row cap is malformed, not cut. The whole
// path runs over the wire; what the retry sends is the scaled row cap.
func TestEvaluateRelationships_CutAtTheRowsCap(t *testing.T) {
	cut, empty, answer := truncatedObjectMap, "", validArray
	params := func(kv ...any) map[string]backends.ModelSpec {
		m := map[string]any{}
		for i := 0; i < len(kv); i += 2 {
			m[kv[i].(string)] = kv[i+1]
		}
		return map[string]backends.ModelSpec{"default": {Model: "m", Params: m}}
	}
	for _, tc := range []struct {
		name     string
		protocol backends.Protocol
		modelMap map[string]backends.ModelSpec
		extra    map[string]any
		answers  []silentAnswer
		caps     []int // what every request was sent
		links    int
		errIs    error // nil with links 0: the plain parse error
	}{
		{"openai, 300 of the row's 300", backends.ProtocolOpenAI, params("max_tokens", float64(300)), nil,
			[]silentAnswer{{cut, 300}, {answer, 250}}, []int{300, 600}, 1, nil},
		{"openai, an empty answer at the row's 300", backends.ProtocolOpenAI, params("max_tokens", float64(300)), nil,
			[]silentAnswer{{empty, 300}, {answer, 250}}, []int{300, 600}, 1, nil},
		{"ollama, 300 of the row's 300", backends.ProtocolOllama, params("num_predict", float64(300)), nil,
			[]silentAnswer{{cut, 300}, {answer, 250}}, []int{300, 600}, 1, nil},
		{"both attempts at the row's cap", backends.ProtocolOpenAI, params("max_tokens", float64(300)), nil,
			[]silentAnswer{{cut, 300}, {cut, 600}}, []int{300, 600}, 0, ErrOutputCapHit},
		{"the retry below its own cap", backends.ProtocolOpenAI, params("max_tokens", float64(300)), nil,
			[]silentAnswer{{cut, 300}, {cut, 450}}, []int{300, 600}, 0, nil},
		{"700 of the row's 1200", backends.ProtocolOpenAI, params("max_tokens", float64(1200)), nil,
			[]silentAnswer{{cut, 700}}, []int{1200}, 0, nil},
		// The anthropic wire adds its thinking reserve (medium: 8192) and
		// counts the thinking tokens: 700 of 8792 are no cut.
		{"anthropic, thinking tokens inside the reserve", backends.ProtocolAnthropic, nil, nil,
			[]silentAnswer{{cut, 700}}, []int{8792}, 0, nil},
		// A cap the scaled limit cannot move is not retried.
		{"a pinned max_tokens", backends.ProtocolOpenAI, nil, map[string]any{"max_tokens": float64(300)},
			[]silentAnswer{{cut, 300}}, []int{300}, 0, nil},
		{"a pinned max_completion_tokens", backends.ProtocolOpenAI, nil, map[string]any{"max_completion_tokens": float64(300)},
			[]silentAnswer{{cut, 300}}, []int{300}, 0, nil},
		{"max_completion_tokens among the params", backends.ProtocolOpenAI, params("max_completion_tokens", float64(300)), nil,
			[]silentAnswer{{cut, 300}}, []int{300}, 0, nil},
		{"a pinned max_completion_tokens above the caller's cap", backends.ProtocolOpenAI, nil, map[string]any{"max_completion_tokens": float64(900)},
			[]silentAnswer{{cut, 900}}, []int{900}, 0, nil},
		// The ollama wire sends no extra_body, so nothing is pinned there.
		{"ollama, an extra_body that is not sent", backends.ProtocolOllama, nil, map[string]any{"max_tokens": float64(600)},
			[]silentAnswer{{cut, 600}, {answer, 250}}, []int{600, 1200}, 1, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			row, caps := silentRow(t, tc.protocol, tc.answers...)
			if tc.modelMap != nil {
				row.ModelMap = tc.modelMap
			}
			row.ExtraBody = tc.extra
			r := retryRouter(2)
			r.Pool = backends.NewPool(nil, nil)
			r.Pool.SeedSnapshotForTest([]backends.Backend{row})

			links, err := EvaluateRelationships(context.Background(), nil, r, llm.Options{NumPredict: 600},
				srcBlock(uuidA), []BlockInfo{candBlock(uuidB)})
			if !slices.Equal(*caps, tc.caps) {
				t.Errorf("the requests were sent the caps %v, want %v", *caps, tc.caps)
			}
			if len(links) != tc.links || (err == nil) != (tc.links > 0) {
				t.Fatalf("%d links, err %v, want %d links", len(links), err, tc.links)
			}
			if err != nil && errors.Is(err, ErrOutputCapHit) != (tc.errIs != nil) {
				t.Errorf("err %v, want the second cap hit: %v", err, tc.errIs != nil)
			}
		})
	}
}
