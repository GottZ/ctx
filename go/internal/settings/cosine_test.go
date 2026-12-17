package settings

import (
	"testing"

	"github.com/GottZ/ctx/internal/store"
)

// A cosine-scale row counts while no model is named, or while its stamp names
// the serving model; every other key's rows pass unchanged (migration 202).
func TestBindCosineRowsTo(t *testing.T) {
	rows := []store.SettingOverride{
		{Key: "query.semantic_floor", Scope: "_global", EmbedModel: "eight"},
		{Key: "query.semantic_floor", Scope: "tenant-a", EmbedModel: "next"},
		{Key: "query.semantic_floor", Scope: "tenant-b"},
		{Key: "recall_check.epsilon", Scope: "_global", EmbedModel: "eight"},
		{Key: "rerank.blend_weight", Scope: "_global", EmbedModel: "eight"},
		{Key: "rerank.blend_weight", Scope: "tenant-a"},
	}
	ids := func(rs []store.SettingOverride) []string {
		var out []string
		for _, r := range rs {
			out = append(out, r.Key+"@"+r.Scope)
		}
		return out
	}
	for _, c := range []struct {
		model string
		want  []string
	}{
		{"", ids(rows)},
		{"eight", []string{"query.semantic_floor@_global", "recall_check.epsilon@_global", "rerank.blend_weight@_global", "rerank.blend_weight@tenant-a"}},
		{"next", []string{"query.semantic_floor@tenant-a", "rerank.blend_weight@_global", "rerank.blend_weight@tenant-a"}},
	} {
		got := ids(bindCosineRowsTo(c.model, rows))
		if len(got) != len(c.want) {
			t.Errorf("model %q: %v, want %v", c.model, got, c.want)
			continue
		}
		for i := range got {
			if got[i] != c.want[i] {
				t.Errorf("model %q: %v, want %v", c.model, got, c.want)
				break
			}
		}
	}
	if len(rows) != 6 {
		t.Errorf("bindCosineRowsTo changed its input: %d rows", len(rows))
	}
}
