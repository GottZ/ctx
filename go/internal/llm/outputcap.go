package llm

import (
	"strings"

	"github.com/GottZ/ctx/internal/backends"
)

// outputCapKeys are the names a request body states its output cap under, the
// one that decides first: max_completion_tokens, which only a row's params or
// extra_body adds and the engines take over max_tokens (vLLM, SGLang), and
// max_tokens, which ctx writes.
var outputCapKeys = []string{"max_completion_tokens", "max_tokens"}

// clampOutputCap holds every output cap body states to ceiling
// (Options.OutputCeiling, after the body overlays; 0: no ceiling), under both
// names, since an engine may read either. A lower cap stays. What is no
// positive number bounds nothing and becomes the ceiling. null counts as left
// out: a row that takes max_tokens out so, for a server that refuses the
// name, gets the ceiling as max_completion_tokens.
func clampOutputCap(body map[string]any, ceiling int) {
	if ceiling <= 0 {
		return
	}
	stated := false
	for _, k := range outputCapKeys {
		if body[k] == nil {
			continue
		}
		stated = true
		if n, ok := numericValue(body[k]); !ok || n <= 0 || n > ceiling {
			body[k] = ceiling
		}
	}
	if !stated {
		body["max_completion_tokens"] = ceiling
	}
}

// outputCap is the output cap the wire of row b sends for opts, the count at
// which the provider cuts the answer: options.num_predict of chatOllama
// (which sends no extra_body), max_tokens with the thinking reserve on both
// anthropic wires, and in chatOpenAI the first of outputCapKeys the body
// states — a row's params and extra_body included, merged as the wire merges
// them. (A thinking level sets no cap: backends.validateThinking.) 0: no cap,
// or one that is no positive number.
// TestOutputCapIsWhatTheWireSent holds it to the bodies the wires send.
func outputCap(opts Options, b *backends.Backend) int {
	body := map[string]any{"max_tokens": opts.NumPredict}
	ceiling := 0
	switch b.Protocol {
	case backends.ProtocolOpenAI:
	case backends.ProtocolAnthropic:
		effort := resolveAnthropicEffort(opts, b)
		body["max_tokens"] = anthropicMaxTokens(opts, effort)
		ceiling = anthropicOutputCeiling(opts, effort)
	default:
		return max(opts.NumPredict, 0)
	}
	for _, overlay := range []map[string]any{opts.Extra, b.ExtraBody} {
		for _, k := range outputCapKeys {
			if v, ok := overlay[k]; ok {
				body[k] = v
			}
		}
	}
	clampOutputCap(body, ceiling)
	for _, k := range outputCapKeys {
		if body[k] != nil {
			n, _ := numericValue(body[k])
			return max(n, 0)
		}
	}
	return 0
}

// CutBy says what shows that the provider cut the answer at its output cap:
// "finish_reason" when it said so, "tokens" when it gave no stop reason and
// the answer counts as many tokens as the attempt was sent (OutputCap, with
// the row's params in it). "" when nothing shows a cut. A stated reason
// other than "length" is an answer to the question, so the count never
// overrules it; an OutputCap of 0 leaves nothing to count against.
func (r *ChatResponse) CutBy() string {
	switch {
	case strings.EqualFold(r.FinishReason, "length"):
		return "finish_reason"
	case r.FinishReason == "" && r.OutputCap > 0 && r.EvalCount >= r.OutputCap:
		return "tokens"
	default:
		return ""
	}
}

// endedEarly reports that the provider ended the answer before the model
// did: at the output cap (CutBy), at the end of the context window
// (model_length, Mistral's name for it), by its content filter (on the
// anthropic wire a refusal), or because the generation failed or was aborted
// (OpenRouter, vLLM, SGLang). Such an answer stands for a part of what was
// asked. A reason not named here counts as the model's own end: servers have
// several names for that one.
func (r *ChatResponse) endedEarly() bool {
	switch strings.ToLower(r.FinishReason) {
	case "content_filter", "model_length", "error", "abort":
		return true
	}
	return r.CutBy() != ""
}

// OutputCapFor is the output cap an attempt on row b for role sends for a
// call with the options base (ChatResponse.OutputCap of such an attempt):
// the row's params and base's NumPredictScale resolved as the chain walk
// resolves them.
func OutputCapFor(b *backends.Backend, role string, base Options) int {
	resolved := *b
	opts, _ := applyModelParams(base, b.ModelFor(role).Params, &resolved)
	return outputCap(opts, &resolved)
}
