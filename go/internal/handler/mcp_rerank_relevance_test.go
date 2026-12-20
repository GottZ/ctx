package handler

import (
	"encoding/json"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// The query tool's retrieval-only JSON carries rerank_relevance, the value
// the confidence label reads when a cross-encoder scored the sources, under
// /api/query's name; a source without one keeps its bytes.
func TestMCPRetrievalOnlyCarriesTheRerankRelevance(t *testing.T) {
	body := []byte(`{"success":true,"confidence":"low_confidence","sources":[` +
		`{"id":"a","title":"t","category":"c","score":0.69,"rerank_relevance":0.0472},` +
		`{"id":"b","title":"u","category":"c","score":0.41}]}`)
	res, _, err := renderMCPRetrievalOnly(body)
	if err != nil {
		t.Fatal(err)
	}
	var out struct {
		Confidence string            `json:"confidence"`
		Sources    []json.RawMessage `json:"sources"`
	}
	if err := json.Unmarshal([]byte(res.Content[0].(*mcp.TextContent).Text), &out); err != nil {
		t.Fatal(err)
	}
	var a, b map[string]any
	_ = json.Unmarshal(out.Sources[0], &a)
	_ = json.Unmarshal(out.Sources[1], &b)
	if out.Confidence != "low_confidence" || a["rerank_relevance"] != 0.0472 {
		t.Errorf("confidence %q, rerank_relevance %v; want low_confidence and 0.0472", out.Confidence, a["rerank_relevance"])
	}
	if _, ok := b["rerank_relevance"]; ok {
		t.Errorf("a source without a relevance carries the field: %s", out.Sources[1])
	}
}
