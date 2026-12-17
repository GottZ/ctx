package embed

import (
	"context"
	"errors"
	"fmt"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/httpx"
)

// EmbedBatch is Embed for several texts in ONE wire call (the batched embed
// arms, embed-parallel part B): every text goes out behind the prefix b.Model
// embeds the side under, as a list in the body's input — on the ollama wire
// with truncate:false, so an overlong text is refused (HTTP 400) and never
// cut. The answer is re-aligned by data[].index on the OpenAI wire and read
// in input order on the ollama wire; its count must be the inputs' (alignVectors,
// checkVectors). Every vector is held against the model's register row
// (ErrRegisterDimensions), cut to TargetDims, normalized and quality-gated
// as Embed does it; one vector that fails fails the whole call — an answer
// with one wrong vector is not trusted for the others, and the caller, not
// this function, splits the texts. A failed list fails as ONE error (the
// server answered the request as a whole: llama.cpp answers HTTP 400 for the
// list when one text exceeds its slot, 500 when the request crashed it).
// promptTokens is the answer's count for the whole list.
//
// One text goes out exactly as Embed sends it (the bare-string body, W02-09
// G2): a batch of one is Embed.
func EmbedBatch(ctx context.Context, b backends.Backend, texts []string, prefix Prefix) (vecs [][]float32, promptTokens int, err error) {
	switch len(texts) {
	case 0:
		return nil, 0, errors.New("embed: batch without a text")
	case 1:
		v, toks, err := Embed(ctx, b, texts[0], prefix)
		if err != nil {
			return nil, 0, err
		}
		return [][]float32{v}, toks, nil
	}
	p := PrefixFor(&b, b.Model, prefix)
	in := wireInput{texts: make([]string, len(texts))}
	for i, t := range texts {
		in.texts[i] = p + t
	}
	raw, promptTokens, err := embedWire[float64](ctx, b, b.Model, in, httpx.MaxResponseBytes, rawAnswer{})
	if err != nil {
		return nil, 0, err
	}
	prof, registered := b.EmbedProfile(b.Model)
	out := make([][]float32, len(raw))
	for i, r := range raw {
		if registered {
			if err := checkRegisteredLength(b.Model, prof, len(r)); err != nil {
				return nil, 0, fmt.Errorf("embed: batch vector %d: %w", i, err)
			}
		}
		if len(r) < TargetDims {
			return nil, 0, fmt.Errorf("embed: batch vector %d too short: got %d, need >= %d", i, len(r), TargetDims)
		}
		v := l2Normalize(r[:TargetDims])
		if err := qualityGate(v); err != nil {
			return nil, 0, fmt.Errorf("embed: batch vector %d: %w", i, err)
		}
		out[i] = v
	}
	return out, promptTokens, nil
}
