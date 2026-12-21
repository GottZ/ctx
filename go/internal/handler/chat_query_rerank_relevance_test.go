package handler

// Issue #764 point 4: the web chat's ctx_query tool shows the cross-encoder's
// relevance of a source (rerank_relevance) as POST /api/query and the MCP
// query tool's retrieval-only JSON do.

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/chat"
	"github.com/GottZ/ctx/internal/llm"
)

// TestChatQueryToolCarriesRerankRelevance runs the real executor over the real
// query delegation (chatQueryRunner) against a query handler that answers two
// sources the cross-encoder scored and one past rerank.max_docs, which it did
// not. The tool result carries rerank_relevance on the first two and leaves
// the key out of the third.
func TestChatQueryToolCarriesRerankRelevance(t *testing.T) {
	fake := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{
			"success":    true,
			"confidence": "low_confidence",
			"sources": []map[string]any{
				{"id": "src-1", "title": "one", "category": "test", "score": 1, "content": "c1", "rerank_relevance": 0.047},
				{"id": "src-2", "title": "two", "category": "test", "score": 0.9, "content": "c2", "rerank_relevance": 0.0001234},
				{"id": "src-tail", "title": "tail", "category": "test", "score": 0, "content": "c3"},
			},
		})
	})
	// The sensitivity annotation reads the pool; a pool that cannot connect
	// makes it fail closed (credentials) without touching the result rows.
	pool, err := pgxpool.New(context.Background(), "postgres://t764:t764@127.0.0.1:1/t764?sslmode=disable&connect_timeout=1")
	if err != nil {
		t.Fatalf("dead pool: %v", err)
	}
	t.Cleanup(pool.Close)

	ex := chat.NewExecutor(pool, &chatQueryRunner{handler: fake}, 8000)
	out := ex.Run(context.Background(), "private", []string{"private"}, "", llm.ToolCall{
		ID: "c1", Type: "function",
		Function: llm.ToolCallFunction{Name: "ctx_query", Arguments: json.RawMessage(`{"query":"relevance"}`)},
	})
	if !out.OK {
		t.Fatalf("ctx_query outcome not OK: %s", out.Content)
	}
	var got struct {
		Blocks []map[string]any `json:"blocks"`
	}
	if err := json.Unmarshal([]byte(out.Content), &got); err != nil {
		t.Fatalf("tool result is no JSON object: %v (%s)", err, out.Content)
	}
	if len(got.Blocks) != 3 {
		t.Fatalf("tool result rows = %d, want 3: %s", len(got.Blocks), out.Content)
	}
	for i, want := range []float64{0.047, 0.0001234} {
		if v, ok := got.Blocks[i]["rerank_relevance"].(float64); !ok || v != want {
			t.Errorf("row %d: rerank_relevance = %v, want %v (%s)", i+1, got.Blocks[i]["rerank_relevance"], want, out.Content)
		}
	}
	if _, ok := got.Blocks[2]["rerank_relevance"]; ok {
		t.Errorf("row the cross-encoder did not score carries rerank_relevance: %s", out.Content)
	}
}
