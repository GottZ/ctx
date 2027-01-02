package handler

import (
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/GottZ/ctx/internal/backends"
)

// The backend row that judges the time of a question (issue #980) is an
// OpenAI-compatible server, since the answer is read off the token's
// probabilities.

// isPurposeCall reports whether system asks what a time in a question is for.
func isPurposeCall(system string) bool {
	return strings.Contains(system, "what a time in a search input is for")
}

// isTopicCall reports whether system asks whether the entries of a period
// answer the question.
func isTopicCall(system string) bool {
	return strings.Contains(system, "judge whether any of them can answer the input")
}

// judgedAnswer is the answer of a model that says yes (A) with probability p
// and no (B) otherwise.
func judgedAnswer(p float64) map[string]any {
	var top []map[string]any
	for token, p := range map[string]float64{"A": p, "B": 1 - p} {
		if p > 0 {
			top = append(top, map[string]any{"token": token, "logprob": math.Log(p)})
		}
	}
	return map[string]any{"choices": []any{map[string]any{
		"message":  map[string]any{"role": "assistant", "content": top[0]["token"]},
		"logprobs": map[string]any{"content": []any{map[string]any{"token": top[0]["token"], "logprob": top[0]["logprob"], "top_logprobs": top}}},
	}}, "usage": map[string]any{"completion_tokens": 1}}
}

// purposePool is a pool whose one row answers every purpose call with p.
func purposePool(t *testing.T, p float64) *backends.Pool {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(judgedAnswer(p))
	}))
	t.Cleanup(srv.Close)
	pool := backends.NewPool(nil, nil)
	pool.SeedSnapshotForTest([]backends.Backend{{ID: "p", Name: "p", Host: srv.URL, Protocol: backends.ProtocolOpenAI, Model: "stub-purpose",
		Trust: backends.TrustFull, Enabled: true, Priority: 1, Roles: []string{backends.RoleTranslate}}})
	return pool
}
