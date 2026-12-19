package embed_test

import (
	"testing"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/embed"
)

// TestArchiveDecodeNamesWhatTheAttemptsRowAdds (#680 layer 3): an embed
// attempt's options in the call archive are what its row adds to the inputs
// — the prefix the row's model embeds the side under (its register row, the
// built-in one without), num_ctx on the ollama wire only — and what its
// answer is read with: the model's native length (0 without a register
// row), the cut to TargetDims and the L2 normalization.
func TestArchiveDecodeNamesWhatTheAttemptsRowAdds(t *testing.T) {
	profiles := backends.EmbedProfiles{
		"card": {QueryPrefix: strp("Q: "), DocumentPrefix: strp(""), NativeDims: 1024},
	}
	ollama := &backends.Backend{Protocol: backends.ProtocolOllama, NumCtx: 8192, EmbedProfiles: profiles}
	openai := &backends.Backend{Protocol: backends.ProtocolOpenAI, NumCtx: 8192, EmbedProfiles: profiles}
	cases := []struct {
		name  string
		b     *backends.Backend
		model string
		side  embed.Prefix
		want  map[string]any
	}{
		{"query side of a register row, ollama", ollama, "card", embed.PrefixQuery,
			map[string]any{"prefix": "Q: ", "native_dims": 1024, "target_dims": embed.TargetDims, "normalize": "l2", "num_ctx": 8192}},
		{"document side of a register row, openai", openai, "card", embed.PrefixDocument,
			map[string]any{"prefix": "", "native_dims": 1024, "target_dims": embed.TargetDims, "normalize": "l2"}},
		{"a model without a row", openai, "other", embed.PrefixQuery,
			map[string]any{"prefix": embed.PrefixQuery.Builtin(), "native_dims": 0, "target_dims": embed.TargetDims, "normalize": "l2"}},
	}
	for _, c := range cases {
		got := embed.ArchiveDecode(c.b, c.model, c.side)
		if len(got) != len(c.want) {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
			continue
		}
		for k, v := range c.want {
			if got[k] != v {
				t.Errorf("%s: %s = %v, want %v", c.name, k, got[k], v)
			}
		}
		if p := embed.PrefixFor(c.b, c.model, c.side); got["prefix"] != p {
			t.Errorf("%s: prefix %q is not PrefixFor's %q", c.name, got["prefix"], p)
		}
	}
	if embed.PrefixQuery.Name() != "query" || embed.PrefixDocument.Name() != "document" {
		t.Errorf("side names %q, %q", embed.PrefixQuery.Name(), embed.PrefixDocument.Name())
	}
}
