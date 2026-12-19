package embed

import "github.com/GottZ/ctx/internal/backends"

// Name is the side's name in the call archive (#680 layer 3): "query" or
// "document".
func (p Prefix) Name() string {
	switch p {
	case PrefixQuery:
		return "query"
	case PrefixDocument:
		return "document"
	default:
		return ""
	}
}

// ArchiveInputs are the inputs of an embed call that the call archive keeps
// (#680 layer 3): the side and the texts as the caller handed them, before
// the prefix the answering model embeds the side under. A row's request is
// rendered again from them and its attempt (callarchive.Attempt): the model,
// and the prefix and num_ctx of ArchiveDecode.
type ArchiveInputs struct {
	Side  string   `json:"side"`
	Texts []string `json:"texts"`
	// BlockIDs are the ids of the blocks the texts are, in the texts'
	// order; none for a text that is no block (a search query, a dream
	// keyword).
	BlockIDs []string `json:"block_ids,omitempty"`
}

// ArchiveDecode is an embed attempt's options for the call archive (#680
// layer 3) — the parts of its request that come from the attempt's row and
// not from the inputs, and what its answer is read with: the prefix the
// row's model embeds the side under (PrefixFor), the num_ctx an ollama-wire
// row sends, the length the answer is held to (the model's register row,
// 0 without one), and the cut and the normalization of Embed and EmbedBatch.
func ArchiveDecode(b *backends.Backend, model string, side Prefix) map[string]any {
	prof, _ := b.EmbedProfile(model)
	m := map[string]any{
		"prefix":      side.For(prof),
		"native_dims": prof.NativeDims,
		"target_dims": TargetDims,
		"normalize":   "l2",
	}
	if b.Protocol != backends.ProtocolOpenAI && b.NumCtx > 0 {
		m["num_ctx"] = b.NumCtx
	}
	return m
}
