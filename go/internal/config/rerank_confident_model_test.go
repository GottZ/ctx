package config

import "testing"

// TestRerankConfidentModelKey: rerank.confident_model is a hot,
// tenant-overridable key beside the threshold it belongs to (issue #764), and
// CalibratedFor reads it as the part of a model name a rerank row sends.
func TestRerankConfidentModelKey(t *testing.T) {
	k1Entry(t, "rerank.confident_model", "CTX_RERANK_CONFIDENT_MODEL", "bge-reranker-v2-m3")

	for _, tc := range []struct {
		setting, model string
		want           bool
	}{
		{"", "any-reranker", true}, // empty over a settings row: every model
		{"*", "any-reranker", true},
		{"bge-reranker-v2-m3", "bge-reranker-v2-m3", true},
		{"bge-reranker-v2-m3", "BAAI/bge-reranker-v2-m3", true},
		{"bge-reranker-v2-m3", "BGE-Reranker-v2-M3-Q8_0.gguf", true},
		{" bge-reranker-v2-m3 ", "bge-reranker-v2-m3", true},
		{"bge-reranker-v2-m3", "bge-reranker-v2-gemma", false},
		{"bge-reranker-v2-m3", "rerank", false},
		{"bge-reranker-v2-m3", "", false},
	} {
		if got := (RerankConfig{ConfidentModel: tc.setting}).CalibratedFor(tc.model); got != tc.want {
			t.Errorf("CalibratedFor(%q) with rerank.confident_model %q = %v, want %v", tc.model, tc.setting, got, tc.want)
		}
	}
	if !Defaults().Rerank.CalibratedFor("bge-reranker-v2-m3") || Defaults().Rerank.CalibratedFor("another-cross-encoder") {
		t.Error("the default threshold belongs to bge-reranker-v2-m3 and to no other model")
	}
}
