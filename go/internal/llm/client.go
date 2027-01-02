// Package llm provides an HTTP client for LLM inference.
// Supports three wire protocols via the backend's Protocol field:
//   - "ollama": Ollama-native /api/chat (supports think, num_ctx)
//   - "openai": OpenAI-compatible /v1/chat/completions (works with any provider)
//   - "anthropic": native Anthropic Messages API /v1/messages (anthropic.go:
//     cached system prompt, output_config.effort, no sampling parameters)
package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/fedhop"
	"github.com/GottZ/ctx/internal/httpx"
)

// httpClients is this family's plain/guarded pool pair; every wire call picks
// its client with httpClients.For(b.EgressGuarded()) — tenant rows dial
// through ssrfguard (GHSA 2026-10-31 §3), operator rows do not.
var httpClients = httpx.NewClients()

const (
	ChatTimeout      = 60 * time.Second
	TranslateTimeout = 15 * time.Second
	RerankTimeout    = 30 * time.Second
)

// Message represents a single chat message.
type Message struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

// Options holds sampling parameters.
type Options struct {
	Temperature     float64 `json:"temperature"`
	TopP            float64 `json:"top_p,omitempty"`
	TopK            int     `json:"top_k,omitempty"`
	MinP            float64 `json:"min_p,omitempty"`
	RepeatPenalty   float64 `json:"repeat_penalty,omitempty"`
	PresencePenalty float64 `json:"presence_penalty,omitempty"`
	NumPredict      int     `json:"num_predict,omitempty"`
	NumCtx          int     `json:"num_ctx,omitempty"`
	// NumPredictScale multiplies NumPredict once the chain has RESOLVED it —
	// after a model_map num_predict/max_tokens override, inside
	// applyModelParams, which is the only point where the effective cap of an
	// attempt is known. A caller-side doubling would be a no-op on precisely
	// the rows that override the cap. Values <= 1 (the zero value included)
	// change nothing, so every existing call site is untouched.
	//
	// json:"-" is load-bearing: this whole struct is marshalled verbatim as
	// the Ollama request's "options" object (see ollamaChatRequest), and a
	// scale factor is a ctx-internal instruction, not a sampling parameter any
	// backend knows.
	NumPredictScale float64 `json:"-"`
	// CapLocked marks NumPredict as NOT overridable by model_map
	// num_predict/max_tokens params (applyModelParams). Extraction phases
	// with a hard budget — dream keyword generation (200) — use it so a
	// serving row's generous eval cap (e.g. 1200) cannot silently inflate a
	// phase whose degenerate output then burns tokens to the cap and
	// truncates the JSON (prod: BRADES block, 9× completion_tokens=1200,
	// "keywords too few (1)"). JSON-tagged off: never a wire field.
	CapLocked bool `json:"-"`
	// OutputCeiling > 0 is the most output tokens the request may state after
	// every body overlay: a row's extra_body, which replaces NumPredict on the
	// wire, is held to it (clampOutputCap). The web chat sets it to what the
	// turn's budget has left (chat.Engine.outputCeiling); NumPredict, the
	// caller's own limit, stays at or below it. The anthropic wire adds its
	// thinking reserve to it as to NumPredict. chatOpenAI and chatOllama do
	// not read it: no caller there has a budget over several calls.
	// JSON-tagged off: never an Ollama option.
	OutputCeiling int `json:"-"`
	// Extra carries model_map params that have no dedicated Options field
	// (e.g. chat_template_kwargs.enable_thinking for vLLM/LiteLLM-served
	// models) to the OpenAI wire path. JSON-tagged off on purpose: Ollama's
	// /api/chat `options` block must not receive arbitrary keys. Merged into
	// the OpenAI request body AFTER marshal and BEFORE the backend's
	// extra_body — a backend row's extra_body therefore still wins on key
	// collision (applyOpenAIBodyExtras, last write wins).
	Extra map[string]any `json:"-"`
	// TopLogprobs > 0 asks the OpenAI wire for the top-N alternatives of
	// every generated token (`logprobs:true, top_logprobs:N`). The decide
	// primitive (decide.go) reads the FIRST token's alternatives as a
	// probability distribution over answer labels — no text is decoded, the
	// answer is a logit read. JSON-tagged off: Ollama's /api/chat options
	// block has no such key, and the Ollama path never reports logprobs
	// (ChatResponse.TopLogprobs stays nil there, which DecideChoice surfaces
	// as ErrNoLogprobs so a caller can fall back to a generation prompt).
	TopLogprobs int `json:"-"`
	// DecideAfterThinking moves the decide read-out from the FIRST generated
	// token to the first token of the visible answer: a call that thinks
	// before it answers (the guard verdict) emits its reasoning first, and
	// the provider lists those tokens too (SGLang with a reasoning parser
	// keeps them in logprobs.content, closed by a "</think>" token). The
	// read-out then sits on the first non-blank token after the LAST
	// "</think>"; a list without one (a server that reports the answer's
	// tokens only, or a call that did not think) is read from its first
	// non-blank token. ChatResponse.Thought reports which case it was.
	// JSON-tagged off: never an Ollama option.
	DecideAfterThinking bool `json:"-"`
	// DecideBehindMarkup reads the decide read-out through the markup an
	// answer starts with: a model told to answer with one letter writes
	// "**A**" for some prompts, and its first token is then no letter. Where
	// the first token holds neither a letter nor a digit, its alternatives
	// are completed by those of the token behind it, each with the
	// probability of the way to it, and so on up to the first token that
	// holds one (behindMarkup). NumPredict has to leave room for them. Off
	// with DecideAfterThinking, whose answer token is found in its own way.
	// JSON-tagged off: never an Ollama option.
	DecideBehindMarkup bool `json:"-"`
	// ToolChoiceNone marks a call that must not produce a tool call although
	// the conversation carries tool use — the chat harness's closing call
	// (chat/engine.go finalCall). Only the anthropic wire reads it: it keeps
	// the tools array the loop sent and adds tool_choice {"type":"none"}, so
	// the conversation prefix a replayed thinking block is bound to (system,
	// tools, earlier messages) stays unchanged. The openai wire never sees it
	// — its closing call sends no tools array at all (E4). JSON-tagged off:
	// never an Ollama option.
	ToolChoiceNone bool `json:"-"`
	// ExactMaxTokens: the anthropic wire sends NumPredict as max_tokens
	// verbatim — no thinking reserve — and accepts an answer that stopped at
	// max_tokens before any text. Set only by the calls whose answer is NOT
	// read from the text: the backend-test connectivity probe (ProbeOptions,
	// one token, a reachability check) and the decide primitive
	// (DecideOptions, which reads logprobs — this wire returns none, so the
	// call only has to be cheap). Every other wire ignores it. JSON-tagged
	// off: never an Ollama option.
	ExactMaxTokens bool `json:"-"`
	// Caller is the llmlog pipeline the call logs under: the identity a
	// row's thinking.callers keys a stage on (ApplyThinking). ChainCall sets
	// it from its Pipeline; "" names no caller. JSON-tagged off: never an
	// Ollama option.
	Caller string `json:"-"`
	// Variants is the call's prompt per variant of its body (PromptVariants):
	// ChatChainVia sends each attempt the variant its row picks, else the
	// call's own prompt. nil: every row gets the call's own prompt.
	// JSON-tagged off: never an Ollama option.
	Variants *PromptVariants `json:"-"`
	// thinking is the stage ApplyThinking resolved for the attempt's row
	// (nil: the row's default). Unexported: only the resolution sets it.
	thinking *thinkingWire
}

// ChatResponse is the unified response from any provider.
// EvalCount is the completion (output) token count.
// PromptTokens is the input token count — 0 when the provider does not report it
// (older Ollama, some OpenAI-compatibles), or when a cached prefill returns 0.
//
// The three provider fields are filled for provider_class=openrouter only
// (G29): CostUSD from usage.cost (response BODY, not headers — inventory A8),
// ServedModel from the top-level model (the model that ACTUALLY answered;
// OpenRouter's models-fallback can differ from the request), and
// ProviderRequestID from the response id (async audit via
// GET /api/v1/generation?id=…). Local backends leave all three zero —
// llmlog's cost_usd stays NULL by construction.
//
// FinishReason is the non-stream twin of StreamResult.FinishReason
// (stream.go): the provider's own stop reason for this completion, decoded
// from done_reason (Ollama) resp. choices[0].finish_reason (OpenAI). Observed
// values are stop | length | tool_calls | content_filter; "" when the provider
// reports none — several OpenAI-compatible servers omit the field entirely, so
// an empty value is "unknown", never "stop". The value stays RAW: the two
// vocabularies are not normalized or translated into one another here, because
// a consumer that wants to distinguish providers can only do so on what the
// provider actually said. length is the output-cap signal the dream pipeline
// reads to tell a truncated answer from a malformed one.
type ChatResponse struct {
	Message      Message
	EvalCount    int
	PromptTokens int
	// CacheReadTokens / CacheCreationTokens are the prompt-cache counters of
	// the anthropic wire (usage.cache_read_input_tokens /
	// cache_creation_input_tokens). They are ALREADY INCLUDED in
	// PromptTokens — that field is the total prompt on every wire — and
	// travel separately only so llmlog can record the cache hit rate
	// (ApplyProviderTelemetry → metadata). Zero on every other wire.
	CacheReadTokens     int
	CacheCreationTokens int
	FinishReason        string
	CostUSD             *float64
	ServedModel         string
	ProviderRequestID   string
	// TopLogprobs are the provider's top-N alternatives for the FIRST
	// generated token (token text + natural-log probability), present only
	// when the request asked for them (Options.TopLogprobs > 0) AND the
	// provider honoured it (OpenAI wire; SGLang, vLLM, llama.cpp server,
	// most OpenRouter routes). nil otherwise — including the whole Ollama
	// path. The sampled token itself is included when the provider lists it,
	// which every OpenAI-compatible server does.
	TopLogprobs []TokenLogprob
	// Thought reports that the answer came after a reasoning trace: the
	// provider sent a reasoning field, or (Options.DecideAfterThinking) the
	// token list carried a "</think>" before the answer. A decide caller that
	// calibrated its read-out on thinking answers tells the two apart by it.
	Thought bool
	// PromptVariant is the variant of the call's prompt the answering row got
	// (Options.Variants, set by ChatChainVia) — "" for the call's own prompt.
	// A caller that derives something from the text it sent reads back here
	// which text that was.
	PromptVariant string
	// OutputCap is the output cap the answering attempt was sent (outputCap,
	// set by ChatChainVia): the caller's NumPredict after NumPredictScale and
	// the row's params and extra_body. 0: the request states none as a
	// positive number. A provider that names no stop reason cut an answer
	// whose EvalCount reaches it.
	OutputCap int
}


// --- Ollama wire format ---.

type ollamaChatRequest struct {
	Model    string    `json:"model"`
	Messages []Message `json:"messages"`
	Stream   bool      `json:"stream"`
	Think    *bool     `json:"think,omitempty"`
	Format   string    `json:"format,omitempty"`
	Options  Options   `json:"options"`
}

type ollamaChatResponse struct {
	Message         Message `json:"message"`
	EvalCount       int     `json:"eval_count"`
	PromptEvalCount int     `json:"prompt_eval_count"`
	// DoneReason is Ollama's stop reason on the final (non-streaming) object:
	// "stop" on a natural end, "length" when num_predict cut the generation.
	// Absent on older Ollama builds and on /api/chat lookalikes — the zero
	// value then travels as the documented "unknown".
	DoneReason string `json:"done_reason"`
}

// --- OpenAI wire format ---.

// openAIChatRequest: top_p/top_k/min_p/presence_penalty pass through since
// F3-P2 — locally the llama.cpp server start compensated for the silent
// drop, externally NOTHING does, and the wire carries them (OpenRouter A3).
type openAIChatRequest struct {
	Model            string             `json:"model"`
	Messages         []Message          `json:"messages"`
	Stream           bool               `json:"stream"`
	MaxTokens        int                `json:"max_tokens,omitempty"`
	Temperature      float64            `json:"temperature"`
	TopP             float64            `json:"top_p,omitempty"`
	TopK             int                `json:"top_k,omitempty"`
	MinP             float64            `json:"min_p,omitempty"`
	PresencePenalty  float64            `json:"presence_penalty,omitempty"`
	FrequencyPenalty float64            `json:"frequency_penalty,omitempty"`
	ResponseFormat   *respFormat        `json:"response_format,omitempty"`
	Reasoning        *reasoningOption   `json:"reasoning,omitempty"`
	// Logprobs/TopLogprobs mirror Options.TopLogprobs (decide primitive).
	// Both omitted on ordinary chat: an OpenAI-compatible server that does
	// not know them would otherwise reject or ignore the whole pair.
	Logprobs    bool `json:"logprobs,omitempty"`
	TopLogprobs int  `json:"top_logprobs,omitempty"`
}

// reasoningOption — OpenRouter-extension to disable thinking/reasoning models
// from emitting chain-of-thought traces. When think=false: enabled=false,
// exclude=true → content-only output, fast, no reasoning tokens billed.
type reasoningOption struct {
	Enabled bool `json:"enabled"`
	Exclude bool `json:"exclude"`
}

type respFormat struct {
	Type string `json:"type"`
}

// openAILogprobToken is one position of an OpenAI logprobs.content list.
type openAILogprobToken struct {
	Token string `json:"token"`
	// Pointers on purpose: llama.cpp serialises a masked token's −∞ as JSON
	// null, and a plain float64 would read it as 0 = probability 1
	// (FirstTokenLogprobs drops nil).
	Logprob     *float64 `json:"logprob"`
	TopLogprobs []struct {
		Token   string   `json:"token"`
		Logprob *float64 `json:"logprob"`
	} `json:"top_logprobs"`
}

type openAIChatResponse struct {
	// ID and Model feed the OpenRouter provenance fields of ChatResponse;
	// Usage.Cost is OpenRouter's USD charge (absent on local backends).
	ID      string `json:"id"`
	Model   string `json:"model"`
	Choices []struct {
		Message struct {
			Role      string `json:"role"`
			Content   string `json:"content"`
			Reasoning string `json:"reasoning"`
			// ReasoningContent is the trace under the name SGLang and vLLM
			// with a reasoning parser use. Read for Thought only: the
			// content fallback above keeps to the reasoning field.
			ReasoningContent string `json:"reasoning_content"`
		} `json:"message"`
		// FinishReason is the OpenAI stop reason of this choice — the same
		// field the SSE path reads per delta (stream.go). Only choice 0 is
		// consumed, mirroring the Message above.
		FinishReason string `json:"finish_reason"`
		// Logprobs is the OpenAI logprobs object of this choice; nil unless
		// requested. Only content[0].top_logprobs is consumed (decide.go).
		Logprobs *struct {
			Content []openAILogprobToken `json:"content"`
		} `json:"logprobs"`
	} `json:"choices"`
	Usage struct {
		CompletionTokens int      `json:"completion_tokens"`
		PromptTokens     int      `json:"prompt_tokens"`
		Cost             *float64 `json:"cost"`
	} `json:"usage"`
}

// Chat sends a non-streaming chat request to the given backend. The wire path
// (/api/chat vs /v1/chat/completions) follows b.Protocol — host and protocol
// travel as one tuple, never as loose parameters (F1-W3).
func Chat(ctx context.Context, b backends.Backend, systemPrompt, userPrompt string, opts Options, timeout time.Duration) (*ChatResponse, error) {
	return chatWithFormat(ctx, b, systemPrompt, userPrompt, opts, "", timeout)
}

// ChatJSON sends a non-streaming chat request with JSON-mode enabled to the
// given backend.
func ChatJSON(ctx context.Context, b backends.Backend, systemPrompt, userPrompt string, opts Options, timeout time.Duration) (*ChatResponse, error) {
	return chatWithFormat(ctx, b, systemPrompt, userPrompt, opts, "json", timeout)
}

// chatWithFallback died in F3-P2: its single consumer (the synthesize step)
// walks the pool chain via ChatChain, which generalizes the hardwired
// two-leg semantics (transport failure ⇒ next backend, HTTP 500 ⇒ stop).

// chatWithFormat is the protocol dispatch shared by Chat and ChatJSON. Since
// G29 the wire paths take the full Backend — ProviderClass, ExtraHeaders and
// ExtraBody are wire-relevant (OpenRouter forced zdr/deny, per-backend
// attribution headers), so the loose-parameter form would silently drop them.
func chatWithFormat(ctx context.Context, b backends.Backend, systemPrompt, userPrompt string, opts Options, format string, timeout time.Duration) (*ChatResponse, error) {
	switch b.Protocol {
	case backends.ProtocolOpenAI:
		return chatOpenAI(ctx, b, systemPrompt, userPrompt, opts, format, timeout)
	case backends.ProtocolAnthropic:
		return chatAnthropic(ctx, b, systemPrompt, userPrompt, opts, format, timeout)
	default:
		return chatOllama(ctx, b, systemPrompt, userPrompt, opts, format, timeout)
	}
}

func chatOllama(ctx context.Context, b backends.Backend, systemPrompt, userPrompt string, opts Options, format string, timeout time.Duration) (*ChatResponse, error) {
	reqBody := ollamaChatRequest{
		Model: b.Model,
		Messages: []Message{
			{Role: "system", Content: systemPrompt},
			{Role: "user", Content: userPrompt},
		},
		Stream:  false,
		Think:   b.Think.Ptr(),
		Format:  format,
		Options: opts,
	}

	body, err := json.Marshal(reqBody)
	if err != nil {
		return nil, fmt.Errorf("llm: marshal request: %w", err)
	}

	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, b.Host+"/api/chat", bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("llm: create request: %w", err)
	}
	hop := b.HopTarget(fedhop.WireChat)
	setChatHeaders(req, &b, hop)

	resp, err := httpx.DoRetryOnce(httpClients.For(b.EgressGuarded()), req, body, httpx.WireOllamaChat)
	if err != nil {
		return nil, fmt.Errorf("llm: request failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if err := fedhop.Observe(ctx, hop, resp.StatusCode, resp.Header); err != nil {
		return nil, fmt.Errorf("llm: %w", err)
	}

	if resp.StatusCode != http.StatusOK {
		errBody, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		// Typed wrap (F3-P1): errors.As reaches the status code for the
		// failover classifier; the rendered string stays byte-identical.
		return nil, fmt.Errorf("llm: %w", httpx.NewStatusError(resp, errBody))
	}

	var result ollamaChatResponse
	if err := httpx.DecodeAnswer(resp.Body, httpx.MaxResponseBytes, &result); err != nil {
		return nil, fmt.Errorf("llm: decode response: %w", err)
	}

	return &ChatResponse{
		Message:      result.Message,
		EvalCount:    result.EvalCount,
		PromptTokens: result.PromptEvalCount,
		FinishReason: result.DoneReason,
	}, nil
}

func chatOpenAI(ctx context.Context, b backends.Backend, systemPrompt, userPrompt string, opts Options, format string, timeout time.Duration) (*ChatResponse, error) {
	think := opts.thinkingThink(b.Think.Ptr())
	reqBody := openAIChatRequest{
		Model: b.Model,
		Messages: []Message{
			{Role: "system", Content: systemPrompt},
			{Role: "user", Content: userPrompt},
		},
		Stream:          false,
		MaxTokens:       opts.NumPredict,
		Temperature:     opts.Temperature,
		TopP:            opts.TopP,
		TopK:            opts.TopK,
		MinP:            opts.MinP,
		PresencePenalty: opts.PresencePenalty,
	}
	if opts.RepeatPenalty > 0 {
		reqBody.FrequencyPenalty = opts.RepeatPenalty - 1.0
	}
	if format == "json" {
		reqBody.ResponseFormat = &respFormat{Type: "json_object"}
	}
	if opts.TopLogprobs > 0 {
		reqBody.Logprobs = true
		reqBody.TopLogprobs = opts.TopLogprobs
	}
	// OpenRouter no-think: when think=false, disable reasoning + exclude reasoning
	// tokens from response. Saves cost (reasoning tokens billed at completion rate)
	// and avoids JSON-parse-errors when the model emits CoT in the reasoning field
	// while leaving content empty/truncated.
	if think != nil && !*think {
		reqBody.Reasoning = &reasoningOption{Enabled: false, Exclude: true}
	}

	body, err := json.Marshal(reqBody)
	if err != nil {
		return nil, fmt.Errorf("llm: marshal request: %w", err)
	}
	if params := opts.thinkingParams(opts.Extra); len(params) > 0 {
		// model_map params without a dedicated Options field reach the wire
		// here (last write wins within the map). Runs BEFORE the backend
		// extra_body merge so a backend row's extra_body keeps precedence.
		// With a stage, a reasoning param does not overrule it.
		body, err = mergeJSONFields(body, params)
		if err != nil {
			return nil, fmt.Errorf("llm: merge model_map params: %w", err)
		}
	}
	// The row's extra_body, and over it the thinking stage's overlay
	// (ApplyThinking): a stage can undo the row's forced default.
	body, err = applyOpenAIBodyExtras(body, opts.thinkingBody(b.ExtraBody), &b)
	if err != nil {
		return nil, fmt.Errorf("llm: merge extra_body: %w", err)
	}

	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, b.Host+"/v1/chat/completions", bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("llm: create request: %w", err)
	}
	hop := b.HopTarget(fedhop.WireChat)
	setChatHeaders(req, &b, hop)

	resp, err := httpx.DoRetryOnce(httpClients.For(b.EgressGuarded()), req, body, httpx.WireOpenAIChat)
	if err != nil {
		return nil, fmt.Errorf("llm: request failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if err := fedhop.Observe(ctx, hop, resp.StatusCode, resp.Header); err != nil {
		return nil, fmt.Errorf("llm: %w", err)
	}

	if resp.StatusCode != http.StatusOK {
		errBody, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return nil, fmt.Errorf("llm: %w", httpx.NewStatusError(resp, errBody))
	}

	var result openAIChatResponse
	if err := httpx.DecodeAnswer(resp.Body, httpx.MaxResponseBytes, &result); err != nil {
		return nil, fmt.Errorf("llm: decode response: %w", err)
	}

	if len(result.Choices) == 0 {
		return nil, fmt.Errorf("llm: empty choices in response")
	}

	choice := result.Choices[0].Message
	content := choice.Content
	// A provider that ignores the reasoning-off request answers in the
	// reasoning field only; that trace stands in for the answer. A call that
	// thinks on purpose never does: its trace is no answer, an empty content
	// is a cut in the thinking (traceIsNoAnswer).
	if content == "" && choice.Reasoning != "" && !opts.traceIsNoAnswer() {
		content = choice.Reasoning
	}

	out := &ChatResponse{
		Message:      Message{Role: choice.Role, Content: content},
		EvalCount:    result.Usage.CompletionTokens,
		PromptTokens: result.Usage.PromptTokens,
		FinishReason: result.Choices[0].FinishReason,
	}
	out.Thought = choice.Reasoning != "" || choice.ReasoningContent != ""
	if lp := result.Choices[0].Logprobs; lp != nil {
		var thought bool
		out.TopLogprobs, thought = decideLogprobs(lp.Content, opts.DecideAfterThinking)
		if opts.DecideBehindMarkup && !opts.DecideAfterThinking {
			out.TopLogprobs = behindMarkup(lp.Content)
		}
		out.Thought = out.Thought || thought
	}
	// Provider provenance is an openrouter-class contract (design 03 §2.7.4):
	// local /v1 servers also echo a model string, but only OpenRouter's may
	// legitimately differ from the requested one (models-fallback) — gating
	// here keeps llmlog's model column row-faithful for local backends.
	if b.ProviderClass == backends.ProviderOpenRouter {
		out.CostUSD = result.Usage.Cost
		out.ServedModel = result.Model
		out.ProviderRequestID = result.ID
	}
	return out, nil
}

// mergeJSONFields merges extra top-level fields into a marshaled JSON request
// body, last write wins on key collision. Same shape as the backend extra_body
// merge inside applyOpenAIBodyExtras (marshal, merge, re-marshal) — kept
// separate because that path adds provider enforcement and must stay the
// final word on the body.
func mergeJSONFields(body []byte, extra map[string]any) ([]byte, error) {
	if len(extra) == 0 {
		return body, nil
	}
	var m map[string]any
	if err := json.Unmarshal(body, &m); err != nil {
		return nil, err
	}
	for k, v := range extra {
		m[k] = v
	}
	return json.Marshal(m)
}

// applyOpenAIBodyExtras merges extra into the marshaled request (last
// write wins on key collision — the stream path's escape-hatch semantics,
// buildStreamBody) and then FORCES provider.zdr=true +
// provider.data_collection="deny" for provider_class=openrouter,
// trust-INDEPENDENT (design 03 §3.3): trust decides WHICH content may flow,
// the provider class decides whether the provider may store it. extra_body
// can only tighten, never loosen — the force runs after the merge. The only
// way out is the explicit metadata.allow_data_collection=true escape,
// confirm-gated at backend-create/update.
//
// It is the one implementation of the force for both openai chat wires: the
// force is decided by b alone (provider class + escape), never by extra.
// chatOpenAI passes b.ExtraBody; ChatStream passes nil, because
// buildStreamBody already merged its extraBody. Either way the force writes
// into a clone of the provider map, never into the row's extra_body maps.
func applyOpenAIBodyExtras(body []byte, extra map[string]any, b *backends.Backend) ([]byte, error) {
	forceZDR := b.ProviderClass == backends.ProviderOpenRouter && !allowsDataCollection(b)
	if len(extra) == 0 && !forceZDR {
		return body, nil
	}
	var m map[string]any
	if err := json.Unmarshal(body, &m); err != nil {
		return nil, err
	}
	for k, v := range extra {
		m[k] = v
	}
	if forceZDR {
		// Clone before writing: the flat merge put extra's own provider map
		// into m, and for chatOpenAI that is the row's — the pool snapshot
		// every concurrent request on this backend shares. Writing into it
		// races (the runtime aborts with "concurrent map writes") and leaves
		// zdr/deny in the snapshot. One level suffices: the force writes
		// only provider's top-level keys.
		src, _ := m["provider"].(map[string]any)
		prov := maps.Clone(src)
		if prov == nil {
			prov = map[string]any{}
		}
		prov["zdr"] = true
		prov["data_collection"] = "deny"
		m["provider"] = prov
	}
	return json.Marshal(m)
}

// allowsDataCollection reads the explicit non-ZDR escape. Anything but a
// literal bool true (string "true", 1, absent) keeps the enforcement on.
func allowsDataCollection(b *backends.Backend) bool {
	v, ok := b.Metadata["allow_data_collection"].(bool)
	return ok && v
}

// setChatHeaders writes the headers of every chat wire on the OpenAI and
// Ollama shapes, in three layers: the row's ExtraHeaders (OpenRouter
// attribution: HTTP-Referer/X-Title), then the hop stamp for target hop
// (fedhop.Stamp: it first removes every Ctx-/X-Ctx- header a row edited past
// the denylist carries, then sets the hop marker by tier), then the core
// headers LAST, so such a row can override neither the marker nor the
// Authorization derived from api_key_ref. Order: ExtraHeaders → Stamp → core
// (design/04 §4.1).
func setChatHeaders(req *http.Request, b *backends.Backend, hop fedhop.Target) {
	for k, v := range b.ExtraHeaders {
		req.Header.Set(k, v)
	}
	fedhop.Stamp(req.Context(), req.Header, hop)
	req.Header.Set("Content-Type", "application/json")
	if b.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+b.APIKey)
	}
}

// SynthesisOptions returns default options for LLM synthesis.
// numCtx sets the model context window (0 = omit → model default). All chat-model
// call sites must pass the SAME ChatNumCtx so Ollama loads a single 27B runner.
func SynthesisOptions(numCtx int) Options {
	opts := Options{
		Temperature:   0.1,
		RepeatPenalty: 1.1,
		NumPredict:    500,
	}
	if numCtx > 0 {
		opts.NumCtx = numCtx
	}
	return opts
}

// TranslateOptions returns default options for query translation.
// numCtx sets the model context window (0 = omit → model default).
func TranslateOptions(numCtx int) Options {
	opts := Options{
		Temperature: 0,
		NumPredict:  100,
	}
	if numCtx > 0 {
		opts.NumCtx = numCtx
	}
	return opts
}

// RerankOptions returns default options for reranking.
// numCtx sets the model context window (0 = omit → model default).
func RerankOptions(numCtx int) Options {
	opts := Options{
		Temperature: 0,
		NumPredict:  80,
	}
	if numCtx > 0 {
		opts.NumCtx = numCtx
	}
	return opts
}

// decideLogprobs is the read-out of a logprobs.content list: the alternatives
// of the first token, or with afterThinking of the answer token
// (answerTokenIndex), nil when there is none. thought reports a "</think>"
// in the list (afterThinking only).
func decideLogprobs(content []openAILogprobToken, afterThinking bool) ([]TokenLogprob, bool) {
	at, thought := 0, false
	if afterThinking {
		tokens := make([]string, len(content))
		for i, c := range content {
			tokens[i] = c.Token
		}
		at, thought = answerTokenIndex(tokens)
	}
	if at < 0 || at >= len(content) {
		return nil, thought
	}
	return content[at].alternatives(), thought
}

// alternatives is the read-out list of the position t was generated at.
func (t openAILogprobToken) alternatives() []TokenLogprob {
	alts := make([]TokenLogprob, 0, len(t.TopLogprobs))
	for _, alt := range t.TopLogprobs {
		if alt.Logprob == nil {
			continue
		}
		alts = append(alts, TokenLogprob{Token: alt.Token, Logprob: *alt.Logprob})
	}
	return FirstTokenLogprobs(t.Token, t.Logprob, alts)
}

// behindMarkup is the read-out of Options.DecideBehindMarkup: the
// alternatives of the first token, where a generated token of markup gives its
// probability to the alternatives of the token behind it. So the list stays
// one distribution: what the model would have answered at once, and what it
// answers behind the markup. Markup with nothing behind it (the answer ends or
// is cut there) stays in the list as what it is, no label: the letters beside
// it are a decision only where they hold MinLabelMass without it.
func behindMarkup(content []openAILogprobToken) []TokenLogprob {
	var list []TokenLogprob
	way := 0.0 // the log-probability of the markup so far
	for i, t := range content {
		goesOn := i < len(content)-1 && isMarkup(t.Token) && t.Logprob != nil && *t.Logprob <= 0
		for _, a := range t.alternatives() {
			if !goesOn || a.Token != t.Token {
				list = append(list, TokenLogprob{Token: a.Token, Logprob: way + a.Logprob})
			}
		}
		if !goesOn {
			break
		}
		way += *t.Logprob
	}
	return list
}

// isMarkup reports whether token holds neither a letter nor a digit, so that
// it is neither an answer nor the start of a sentence or of a thinking tag. A
// token that is a part of a character only is none.
func isMarkup(token string) bool {
	return !strings.ContainsFunc(token, func(r rune) bool {
		return unicode.IsLetter(r) || unicode.IsDigit(r) || r == utf8.RuneError
	})
}

// thinkCloseToken is the token that ends a reasoning trace in the logprob
// list of a thinking answer (Qwen-family chat templates; SGLang lists the
// trace's tokens with the answer's).
const thinkCloseToken = "</think>"

// answerTokenIndex finds the token Options.DecideAfterThinking reads: the
// first non-blank token after the last thinkCloseToken, or the first
// non-blank token of a list without one. thought reports whether the list
// carried the close token; -1 means no answer token followed.
func answerTokenIndex(tokens []string) (at int, thought bool) {
	start := 0
	for i, t := range tokens {
		if strings.TrimSpace(t) == thinkCloseToken {
			start, thought = i+1, true
		}
	}
	for i := start; i < len(tokens); i++ {
		if strings.TrimSpace(tokens[i]) != "" {
			return i, thought
		}
	}
	return -1, thought
}
