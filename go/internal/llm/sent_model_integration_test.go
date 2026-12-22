//go:build integration

// Issue #708: a row whose extra_body sets model is asked for that model, but
// the llm log, the query's answer and the call archive named the model_map's:
// cost and quality were booked under a name its server never saw. The rows
// are written by the pipelines themselves, over the wire of a stand-in that
// answers whatever it is asked for.
//
//	go test -tags=integration ./internal/llm/ -run TestTheLogNamesTheModelTheRequestCarried -count=1 -v
package llm_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/llm"
	"github.com/GottZ/ctx/internal/testdb"
)

func TestTheLogNamesTheModelTheRequestCarried(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	var mu sync.Mutex
	var asked []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Model string `json:"model"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		asked = append(asked, body.Model)
		mu.Unlock()
		_, _ = w.Write([]byte(`{"model":"echo","choices":[{"message":{"role":"assistant","content":"{\"answer\": true}"}}],"usage":{"completion_tokens":1,"prompt_tokens":1}}`))
	}))
	defer srv.Close()
	for i, tc := range []struct {
		name  string
		extra map[string]any
		want  string
	}{
		{"extra_body.model", map[string]any{"model": "sent"}, "sent"},
		{"no model in extra_body", map[string]any{"top_k": 1}, "mapped"},
	} {
		bpool := backends.NewPool(nil, nil)
		bpool.SeedSnapshotForTest([]backends.Backend{{
			ID: "b", Name: "b", Host: srv.URL, Protocol: backends.ProtocolOpenAI, ProviderClass: backends.ProviderGeneric,
			Trust: backends.TrustFull, Locality: backends.LocalityLocal, Enabled: true, NumCtx: 32768,
			Roles:    []string{backends.RoleClassify, backends.RoleSynthesis},
			ModelMap: map[string]backends.ModelSpec{"default": {Model: "mapped"}}, ExtraBody: tc.extra,
		}})
		if _, err := llm.ClassifyBlockBool(context.Background(), pool, bpool, llm.QuestionCredentials, "title", "content",
			"00000000-0000-7000-8000-000000000708", "private", 0, integrationAdmission(t)); err != nil {
			t.Fatalf("%s: classify: %v", tc.name, err)
		}
		res, err := llm.Synthesize(context.Background(), pool, bpool, nil, llm.SynthesisSettings{ScoreThreshold: 0}, backends.SensPublic,
			"the question", []llm.Source{{ID: "00000000-0000-7000-8000-000000000709", Title: "t", Content: "c", Score: 1}}, nil, "", "", integrationAdmission(t))
		if err != nil {
			t.Fatalf("%s: synthesize: %v", tc.name, err)
		}
		if res.Model != tc.want {
			t.Errorf("%s: the answer names %q, want %q", tc.name, res.Model, tc.want)
		}
		for _, pipeline := range []string{"sensitivity-audit", "query-synthesize"} {
			waitForPipelineRows(t, pool, pipeline, i+1)
			var got string
			if err := pool.QueryRow(context.Background(),
				`SELECT model FROM context_llm_log WHERE pipeline = $1 ORDER BY created_at DESC LIMIT 1`, pipeline).Scan(&got); err != nil {
				t.Fatal(err)
			}
			if got != tc.want {
				t.Errorf("%s: the %s row names %q, the request asked for %q", tc.name, pipeline, got, tc.want)
			}
		}
		if model := bpool.PrimaryModel(backends.RoleSynthesis); model != tc.want {
			t.Errorf("%s: the answer without a synthesis would name %q, want %q", tc.name, model, tc.want)
		}
	}
	for i, want := range []string{"sent", "sent", "mapped", "mapped"} {
		if i >= len(asked) || asked[i] != want {
			t.Fatalf("premise: the server was asked for %v", asked)
		}
	}
}
