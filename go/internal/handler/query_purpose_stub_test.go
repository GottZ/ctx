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

// purposeStub is the backend row that is asked what a time in a question is
// for (issue #980): an OpenAI-compatible server, since the answer is read off
// the token's probabilities.

// isPurposeCall reports whether system is the prompt of that call.
func isPurposeCall(system string) bool {
	return strings.Contains(system, "what a time in a search input is for")
}

// purposeAnswer is the answer of a model that takes the time for asked with
// probability p and for beside the point otherwise.
func purposeAnswer(p float64) map[string]any {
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
		_ = json.NewEncoder(w).Encode(purposeAnswer(p))
	}))
	t.Cleanup(srv.Close)
	pool := backends.NewPool(nil, nil)
	pool.SeedSnapshotForTest([]backends.Backend{{ID: "p", Name: "p", Host: srv.URL, Protocol: backends.ProtocolOpenAI, Model: "stub-purpose",
		Trust: backends.TrustFull, Enabled: true, Priority: 1, Roles: []string{backends.RoleTranslate}}})
	return pool
}
