package llm

// Gateway passthrough (design/02 §4.5.2, §4.5.3, §4.11.1; wave W02-06): the
// per-attempt body overlay, the two raw wire sites of the OpenAI-compatible
// gateway and the ONE chain walker every gateway path uses. No HTTP route
// lives here — the consumer is internal/oai (W02-07/W02-08), which never
// talks to a backend itself (wire pin 0, internal/chat census).

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/dispatch"
	"github.com/GottZ/ctx/internal/fedhop"
	"github.com/GottZ/ctx/internal/httpx"
	"github.com/GottZ/ctx/internal/llmlog"
)

// UpstreamSpec is the client side of one gateway chat request, parsed and
// allowlist-filtered by internal/oai (W02-07). BuildUpstreamBody adds the
// row side per attempt.
//
// There is deliberately no N field: n > 1 is RC-F (E4, waves W02-12/13), so
// the upstream always produces the engine default of one choice.
type UpstreamSpec struct {
	// Client carries the PASS keys verbatim (design/02 §4.5). The CTX keys
	// (model, messages, stream, stream_options, max_tokens,
	// max_completion_tokens, n, service_tier, reasoning*) are dropped here
	// whatever the caller passed — ctx sets them, never the client.
	Client map[string]json.RawMessage
	// Messages is the message array after the §4.5.1 checks. Required.
	Messages json.RawMessage
	// Role names the model_map entry the row is read for.
	Role   string
	Stream bool
	// MaxTokens is the caller's effective output ceiling (client, alias and
	// gateway defaults and ceilings — W02-07); the row caps only lower it.
	// Required (> 0): the ceiling always comes from the caller.
	MaxTokens int
	// ReasoningOff applies the reasoning-off policy (stage 4) of a request
	// without a thinking stage.
	ReasoningOff bool
	// Thinking is the consumer's stage ("" none): off, on or an effort
	// (backends.ThinkingStage). A stage replaces stage 4's rule — off writes
	// the reasoning-off object, any other drops it — and adds stage 5c, the
	// row's thinking level for it (ErrThinkingUnsupported when its levels
	// cannot serve it; internal/oai keeps such rows off the chain).
	Thinking string
	// Reserve, when set, is offered the exact size of the body before
	// BuildUpstreamBody allocates it; its error is BuildUpstreamBody's
	// (internal/oai books the copy against the request's in-flight
	// reservation, FOLGE-P).
	Reserve func(n int) error
}

// samplingKeys are the spec-named sampling parameters a row's model_map
// params supply as DEFAULTS only (stage 1) — never as overrides of the
// client.
var samplingKeys = [...]string{"temperature", "top_p", "top_k", "min_p", "presence_penalty", "frequency_penalty"}

// reasoningOffBody is the reasoning-off object both internal openai wires
// send (chatOpenAI for think=false, buildStreamBody always).
var reasoningOffBody = mustMarshal(reasoningOption{Enabled: false, Exclude: true})

func mustMarshal(v any) json.RawMessage {
	raw, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return raw
}

// isClientCTXKey reports a key ctx sets itself (design/02 §4.5 class CTX)
// or never lets a client set (the engine scheduling fields); the client's
// value never reaches the wire. priority is a CTX key since A03-W8
// (design/03 §5 X4, design/04 I-H5): a client priority would rank foreign
// traffic inside the engine above ctx's own order — ctx alone sets the
// engine priority, from its band (A03-W13).
func isClientCTXKey(k string) bool {
	switch k {
	case "model", "messages", "stream", "stream_options", "max_tokens", "max_completion_tokens", "n", "service_tier":
		return true
	}
	return strings.HasPrefix(k, "reasoning") || slices.Contains(engineSchedulingKeys, k)
}

// engineSchedulingKeys are the body fields with which a client could steer
// an engine's scheduling or placement past ctx's admission (design/03 §4.9
// step 7, §3.5 table: "priority and every engine scheduling field — always
// removed"; names from the DROP class of design/02 §4.5):
//
//   - priority — request priority of vLLM and SGLang (SGLang with priority
//     scheduling: higher first, design/03 §4.11);
//   - id_slot — llama.cpp server: pins the request to one slot;
//   - bootstrap_host, bootstrap_port, bootstrap_room — SGLang
//     prefill/decode disaggregation: the pairing of the request;
//   - kv_transfer_params — vLLM disaggregated prefill: the KV transfer of
//     the request.
//
// The other DROP-class keys (prompt caching, metadata, …) are W02-06's body
// parse; these are stripped here as well because they reach the engine's
// scheduler.
var engineSchedulingKeys = []string{"priority", "id_slot", "bootstrap_host", "bootstrap_port", "bootstrap_room", "kv_transfer_params"}

// BuildUpstreamBody renders one attempt's request body for row b. Stages in
// ascending precedence (design/02 §4.5.2, a later stage wins on a key):
//
//	1  row model_map[role].params sampling — defaults for absent client keys
//	2  client PASS keys, verbatim; spec.Messages
//	4  reasoning off (policy or row think=false; a stage: off only),
//	   provider-independent
//	5a row model_map[role].params non-sampling, via applyModelParams
//	5  row extra_body, with 5c the row's thinking level for the stage over
//	   it, + OpenRouter ZDR force, via applyOpenAIBodyExtras
//	3  the frame — model, stream, stream_options, max_tokens; no n
//
// The frame (stage 3) is written LAST so no row param and no extra_body can
// rewrite it: the model the alias routes to, the stream shape the relay
// parses, the max_tokens min() the output ceiling rests on (B10) and the
// absent n (E4). Its keys are disjoint from every other stage's, so the
// ZDR force is still the last word on provider. Stage 6 (band priority,
// A03-W13) does not exist yet; it goes after stage 5.
//
// The body is the merged map written by encodeUpstream: keys sorted, every
// value as it stands but its insignificant whitespace — a client value
// reaches the engine with the bytes it sent, no HTML or JS escaping — in one
// allocation of the exact size, offered to s.Reserve first. Its size is
// bounded by the client values plus the frame and row stages.
func BuildUpstreamBody(s UpstreamSpec, b *backends.Backend) ([]byte, error) {
	if s.MaxTokens <= 0 {
		return nil, fmt.Errorf("llm: passthrough spec max_tokens %d: the ceiling comes from the caller", s.MaxTokens)
	}
	if len(bytes.TrimSpace(s.Messages)) == 0 {
		return nil, errors.New("llm: passthrough spec without messages")
	}
	spec := b.ModelFor(s.Role)
	if spec.Model == "" {
		return nil, fmt.Errorf("llm: backend %q has no model for role %q", b.Name, s.Role)
	}
	resolved := *b // copy: never mutate the pool snapshot
	opts, think := applyModelParams(Options{}, spec.Params, &resolved)

	m := make(map[string]json.RawMessage, len(s.Client)+12)
	if err := putSamplingDefaults(m, spec.Params, &opts); err != nil {
		return nil, err
	}
	for k, v := range s.Client {
		if !isClientCTXKey(k) {
			m[k] = v
		}
	}
	switch s.Thinking {
	case "":
		if s.ReasoningOff || (think != nil && !*think) {
			m["reasoning"] = reasoningOffBody
		}
	case backends.ThinkingOff:
		m["reasoning"] = reasoningOffBody
	}
	extra := b.ExtraBody
	var level map[string]any
	if s.Thinking != "" {
		key, ok := spec.Thinking.Select(s.Thinking)
		if !ok {
			return nil, fmt.Errorf("%w (backend %q, stage %q)", ErrThinkingUnsupported, b.Name, s.Thinking)
		}
		if level = spec.Thinking.Level(key); len(level) > 0 {
			extra = maps.Clone(b.ExtraBody)
			if extra == nil {
				extra = make(map[string]any, len(level))
			}
			maps.Copy(extra, level)
		}
	}
	// Stage 5a: the same flat last-write-wins merge chatOpenAI does with
	// mergeJSONFields, after the client. The sampling keys left the set in
	// stage 1 (frequency_penalty is the one applyModelParams files under
	// Extra): a default must not come back as an override.
	for k, v := range opts.Extra {
		if isSamplingKey(k) {
			continue
		}
		raw, err := json.Marshal(v)
		if err != nil {
			return nil, fmt.Errorf("llm: marshal model_map param %s: %w", k, err)
		}
		m[k] = raw
	}
	if err := applyRowBody(m, b, extra); err != nil {
		return nil, err
	}
	if s.Thinking != "" {
		enforceStageReasoning(m, s.Thinking != backends.ThinkingOff, level)
	}
	putFrame(m, spec.Model, s.Stream, effectiveMaxTokens(s.MaxTokens, b.ChatMaxTokens(), opts.NumPredict))
	// The prompt is a frame key too: written after stages 5a and 5, so no
	// model_map param and no extra_body (a row misconfiguration, silent
	// otherwise) can replace what the client sent.
	m["messages"] = s.Messages
	return encodeUpstream(m, s.Reserve)
}

// enforceStageReasoning makes a stage's own decision the last word on the
// body's reasoning object: a row's params or extra_body may carry one
// (OpenRouter's), and merged after stage 4 it would turn thinking on against
// a request for off, or keep it off against a request to think. A level that
// sets reasoning itself has said what it wants and keeps it.
func enforceStageReasoning(m map[string]json.RawMessage, thinks bool, level map[string]any) {
	if _, own := level["reasoning"]; own {
		return
	}
	if thinks {
		delete(m, "reasoning")
		return
	}
	m["reasoning"] = reasoningOffBody
}

// encodeUpstream writes m as one JSON object — the keys in sorted order and
// spelled as json.Marshal spells a map key, every value checked and compacted
// (insignificant whitespace removed, nothing escaped: json.Marshal rewrote <,
// >, & and U+2028/U+2029 inside a client string to six bytes each, FOLGE-P
// P-4) — into one buffer whose size is fixed and offered to reserve before it
// is allocated (compacting only shrinks a value). json.Compact is not used:
// the jsonv2 implementation buffers the whole value once more.
func encodeUpstream(m map[string]json.RawMessage, reserve func(int) error) ([]byte, error) {
	keys := slices.Sorted(maps.Keys(m))
	quoted := make([][]byte, len(keys))
	size := 2 // the braces
	for i, k := range keys {
		q, err := json.Marshal(k)
		if err != nil {
			return nil, fmt.Errorf("llm: encode key %q: %w", k, err)
		}
		quoted[i] = q
		size += len(q) + 1 + max(len(m[k]), len("null")) + 1 // key, colon, value, comma
	}
	if reserve != nil {
		if err := reserve(size); err != nil {
			return nil, err
		}
	}
	buf := bytes.NewBuffer(make([]byte, 0, size))
	buf.WriteByte('{')
	for i, k := range keys {
		if i > 0 {
			buf.WriteByte(',')
		}
		buf.Write(quoted[i])
		buf.WriteByte(':')
		v := m[k]
		if v == nil {
			buf.WriteString("null") // json.Marshal's form of a nil RawMessage
			continue
		}
		if !json.Valid(v) {
			return nil, fmt.Errorf("llm: encode %s: the value is no valid JSON", k)
		}
		buf.Write(appendCompact(buf.AvailableBuffer(), v))
	}
	buf.WriteByte('}')
	return buf.Bytes(), nil
}

// appendCompact appends the valid JSON value v without the whitespace
// between its tokens — json.Compact's output — and nothing else changed.
func appendCompact(dst, v []byte) []byte {
	inString, escaped := false, false
	start := 0
	for i, c := range v {
		switch {
		case inString:
			switch {
			case escaped:
				escaped = false
			case c == '\\':
				escaped = true
			case c == '"':
				inString = false
			}
		case c == '"':
			inString = true
		case c == ' ' || c == '\t' || c == '\n' || c == '\r':
			dst = append(dst, v[start:i]...)
			start = i + 1
		}
	}
	return append(dst, v[start:]...)
}

func isSamplingKey(k string) bool {
	for _, s := range samplingKeys {
		if s == k {
			return true
		}
	}
	return false
}

// putSamplingDefaults is stage 1: the sampling values applyModelParams
// resolves from the row's params, in the internal openai wire's form
// (chatOpenAI): a zero top_p/top_k/min_p/presence_penalty/frequency_penalty
// is the parameter's neutral value and stays off the wire exactly like that
// request's omitempty fields; temperature 0 is greedy decoding, so it follows
// the param's presence. frequency_penalty is the row's own param (Extra) or,
// failing that, repeat_penalty − 1 — chatOpenAI's mapping.
func putSamplingDefaults(m map[string]json.RawMessage, params map[string]any, opts *Options) error {
	defaults := map[string]any{}
	switch params["temperature"].(type) {
	case float64, int: // the forms toFloat reads; anything else left opts at its zero
		defaults["temperature"] = opts.Temperature
	}
	if opts.TopP != 0 {
		defaults["top_p"] = opts.TopP
	}
	if opts.TopK != 0 {
		defaults["top_k"] = opts.TopK
	}
	if opts.MinP != 0 {
		defaults["min_p"] = opts.MinP
	}
	if opts.PresencePenalty != 0 {
		defaults["presence_penalty"] = opts.PresencePenalty
	}
	switch fp, ok := opts.Extra["frequency_penalty"]; {
	case ok:
		defaults["frequency_penalty"] = fp
	case opts.RepeatPenalty > 0 && opts.RepeatPenalty-1.0 != 0:
		defaults["frequency_penalty"] = opts.RepeatPenalty - 1.0
	}
	for k, v := range defaults {
		raw, err := json.Marshal(v)
		if err != nil {
			return fmt.Errorf("llm: marshal model_map sampling default %s: %w", k, err)
		}
		m[k] = raw
	}
	return nil
}

// applyRowBody is stage 5 — extra is the row's extra_body, with the thinking
// level of stage 5c over it — through the ONE implementation of the OpenRouter
// ZDR force (applyOpenAIBodyExtras, W02-01). The helper merges flat and then
// forces provider, so applying it to a seed holding only the current
// provider value and overlaying its output yields exactly what applying it
// to the whole body would — without decoding the messages (up to the
// request cap, vision data URIs included) into Go values and without
// rounding a client number beyond float64 precision (the client map stays
// verbatim).
func applyRowBody(m map[string]json.RawMessage, b *backends.Backend, extra map[string]any) error {
	seed := []byte("{}")
	if prov, ok := m["provider"]; ok {
		var err error
		if seed, err = json.Marshal(map[string]json.RawMessage{"provider": prov}); err != nil {
			return fmt.Errorf("llm: marshal provider: %w", err)
		}
	}
	out, err := applyOpenAIBodyExtras(seed, extra, b)
	if err != nil {
		return fmt.Errorf("llm: merge extra_body: %w", err)
	}
	var layer map[string]json.RawMessage
	if err := json.Unmarshal(out, &layer); err != nil {
		return fmt.Errorf("llm: merge extra_body: %w", err)
	}
	for k, v := range layer {
		m[k] = v
	}
	return nil
}

// effectiveMaxTokens is stage 3's min(): the caller's ceiling, lowered by the
// row's limits.chat_max_tokens and its model_map max_tokens/num_predict when
// those are > 0 (0 = no cap, the row default).
func effectiveMaxTokens(ceiling, rowCap, modelMapCap int) int {
	v := ceiling
	for _, c := range [...]int{rowCap, modelMapCap} {
		if c > 0 && c < v {
			v = c
		}
	}
	return v
}

func putFrame(m map[string]json.RawMessage, model string, stream bool, maxTokens int) {
	m["model"] = mustMarshal(model)
	m["max_tokens"] = mustMarshal(maxTokens)
	delete(m, "max_completion_tokens")
	delete(m, "n")
	if stream {
		m["stream"] = json.RawMessage("true")
		m["stream_options"] = json.RawMessage(`{"include_usage":true}`)
		return
	}
	m["stream"] = json.RawMessage("false")
	delete(m, "stream_options")
}

// ErrPassthroughProtocol refuses a row whose wire does not speak the OpenAI
// chat-completions shape (anthropic: W02-12, RC-F; rerank rows never chat).
// The chain builder (W02-07) keeps such rows off the chain; this is the
// wire's own refusal, before any byte leaves the process.
var ErrPassthroughProtocol = errors.New("llm: passthrough needs an openai-wire row")

// ErrThinkingUnsupported refuses a consumer's stage on a row whose thinking
// levels cannot serve it. The chain builder keeps such rows off the chain;
// this is the body's own refusal, before any byte leaves the process.
var ErrThinkingUnsupported = errors.New("llm: the row's thinking levels cannot serve the stage")

func passthroughRow(b *backends.Backend, timeout time.Duration) error {
	switch b.Protocol {
	case backends.ProtocolOpenAI, backends.ProtocolOllama:
	default:
		return fmt.Errorf("%w (backend %q, protocol %q)", ErrPassthroughProtocol, b.Name, b.Protocol)
	}
	if timeout <= 0 {
		return fmt.Errorf("llm: passthrough to %q without an attempt timeout", b.Name)
	}
	return nil
}

// RawChatResult is one non-streamed upstream answer. Body is the response
// verbatim (internal/oai rewrites it, design/02 §4.6); the other fields are
// read from it for the lease, llmlog and the cost column.
type RawChatResult struct {
	Body             []byte
	PromptTokens     int
	CompletionTokens int
	FinishReason     string
	// CostUSD, ServedModel and ProviderRequestID are filled for
	// provider_class=openrouter only — chatOpenAI's provenance gate.
	CostUSD           *float64
	ServedModel       string
	ProviderRequestID string
}

// rawChatMeta is the part of a chat completion ChatRaw reads.
type rawChatMeta struct {
	ID      string `json:"id"`
	Model   string `json:"model"`
	Choices []struct {
		FinishReason string `json:"finish_reason"`
	} `json:"choices"`
	Usage *usageBody `json:"usage"`
}

// ChatRaw is the gateway's non-stream wire site: one POST of an already
// built body (BuildUpstreamBody) to b's /v1/chat/completions. The client is
// chosen inside, by the one egress predicate — there is no client and no
// header parameter (B19, R-02-2). maxResp caps the body read (≤
// httpx.MaxResponseBytes; ≤ 0 means that cap). A non-200 is a StatusError
// for the failover classifier, exactly like chatOpenAI.
//
// Headers come ONLY from the row and the hop stamp (setChatHeaders:
// extra_headers, then fedhop.Stamp for the row's hop target, then
// Content-Type and the row's Authorization): no parameter of either wire can
// carry an inbound header, so nothing of the client's request
// (Authorization, X-Api-Key, Cookie, Ctx-*, X-Request-ID) reaches a backend
// (design/04 §5.2 S1, R-02-2, I-F1) — an inbound hop chain reaches the stamp
// through the request context only, set by the ingress. A server-side
// X-Request-ID for provider_class=ctx rows (K28) arrives with the federation
// tier of that class, at both sites.
func ChatRaw(ctx context.Context, b backends.Backend, body []byte, timeout time.Duration, maxResp int64) (*RawChatResult, error) {
	if err := passthroughRow(&b, timeout); err != nil {
		return nil, err
	}
	if maxResp <= 0 || maxResp > httpx.MaxResponseBytes {
		maxResp = httpx.MaxResponseBytes
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, b.Host+"/v1/chat/completions", bytes.NewReader(body)) //nolint:gosec // G704: host from the F3 backend pool (context_backends), admin-gated; tenant rows dial through ssrfguard (httpClients.For below).
	if err != nil {
		return nil, fmt.Errorf("llm: create request: %w", err)
	}
	hop := b.HopTarget(fedhop.WireChat)
	setChatHeaders(req, &b, hop)
	resp, err := httpx.DoRetryOnce(httpClients.For(b.EgressGuarded()), req, body, httpx.WireOpenAIChatRaw)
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
	raw, err := readAnswer(resp, maxResp, growthBookingFrom(ctx))
	if err != nil {
		return nil, fmt.Errorf("llm: read response: %w", err)
	}
	var meta rawChatMeta
	if err := json.Unmarshal(raw, &meta); err != nil {
		return nil, fmt.Errorf("llm: decode response: %w", err)
	}
	if len(meta.Choices) == 0 {
		return nil, errors.New("llm: empty choices in response")
	}
	out := &RawChatResult{Body: raw, FinishReason: meta.Choices[0].FinishReason}
	if meta.Usage != nil {
		out.PromptTokens = meta.Usage.PromptTokens
		out.CompletionTokens = meta.Usage.CompletionTokens
	}
	if b.ProviderClass == backends.ProviderOpenRouter {
		if meta.Usage != nil {
			out.CostUSD = meta.Usage.Cost
		}
		out.ServedModel = meta.Model
		out.ProviderRequestID = meta.ID
	}
	return out, nil
}

// readAnswer reads a non-streamed answer of at most maxResp bytes, as
// io.ReadAll over httpx.CapBody did, into one buffer (FOLGE-S S4): an answer
// with a Content-Length within the cap is one allocation of exactly its
// length, any other grows by doubling from 512 bytes up to the cap. A full buffer is grown only when a small probe read finds more:
// an answer that ends exactly at the buffer's end costs no doubled buffer.
// book (nil: none) is told the capacity of every buffer a growth discards,
// before the larger one is made (WithGrowthBooking); its error ends the
// read.
func readAnswer(resp *http.Response, maxResp int64, book func(int) error) ([]byte, error) {
	r := httpx.CapBody(resp.Body, maxResp)
	size := int64(512)
	if cl := resp.ContentLength; cl >= 0 && cl <= maxResp {
		size = cl // the end is seen by the probe read, not by a byte more: cl + 1 cost a page at a power of two
	}
	buf := make([]byte, 0, size)
	var probe []byte
	for {
		var n int
		var err error
		if len(buf) < cap(buf) {
			n, err = r.Read(buf[len(buf):cap(buf)])
			buf = buf[:len(buf)+n]
		} else {
			if probe == nil {
				probe = make([]byte, 512)
			}
			if n, err = r.Read(probe); n > 0 {
				c := min(max(2*int64(cap(buf)), int64(len(buf)+n)), maxResp+1)
				if c < int64(len(buf)+n) { // the cap reader delivers at most maxResp bytes: unreachable
					return buf, fmt.Errorf("%w (%d bytes)", httpx.ErrResponseTooLarge, maxResp)
				}
				if book != nil {
					if berr := book(cap(buf)); berr != nil {
						return buf, berr
					}
				}
				grown := make([]byte, len(buf), c)
				copy(grown, buf)
				buf = append(grown, probe[:n]...)
			}
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				return buf, nil
			}
			return buf, err
		}
	}
}

// RawStreamResult is the outcome of one relayed upstream stream. ChatRawStream
// returns it whenever the backend answered 200 — on a later error too, with
// what was seen so far — so the caller can tell a committed failure (Frames
// > 0: the relay may have written to its client, no failover) from one
// before the first data frame, and charge partial usage.
type RawStreamResult struct {
	// Frames counts the data frames handed to onFrame.
	Frames           int
	PromptTokens     int
	CompletionTokens int
	FinishReason     string
	// openrouter-class provenance only, as on RawChatResult.
	CostUSD           *float64
	ServedModel       string
	ProviderRequestID string
}

// ChatRawStream is the gateway's stream wire site: it POSTs body (a stream
// body from BuildUpstreamBody) and hands every SSE data payload — verbatim,
// the JSON of one chunk — to onFrame, in order. Never relayed: comment lines,
// [DONE] (the relay writes its own end), a mid-stream error object (lifted
// to a StreamError, the classifier's input, design/02 §4.10.3) and a chunk
// with finish_reason "error". maxFrame caps one line and one data frame
// (≤ the harness cap 4 MiB; ≤ 0 means that cap), the whole stream keeps the
// harness's 64 MiB. Client choice and headers as ChatRaw, plus Accept.
//
// The payload onFrame gets is valid only during the call (FOLGE-S): it is a
// slice of the relay's line buffer, which the next line overwrites — a
// caller copies what it keeps beyond the callback.
func ChatRawStream(ctx context.Context, b backends.Backend, body []byte, timeout time.Duration, maxFrame int64,
	onFrame func(payload []byte) error) (*RawStreamResult, error) {
	if err := passthroughRow(&b, timeout); err != nil {
		return nil, err
	}
	if onFrame == nil {
		return nil, errors.New("llm: passthrough stream without a frame callback")
	}
	frameCap := maxSSEFrameBytes
	if maxFrame > 0 && maxFrame < int64(frameCap) {
		frameCap = int(maxFrame)
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, b.Host+"/v1/chat/completions", bytes.NewReader(body)) //nolint:gosec // G704: host from the F3 backend pool (context_backends), admin-gated; tenant rows dial through ssrfguard (httpClients.For below).
	if err != nil {
		return nil, fmt.Errorf("llm: create request: %w", err)
	}
	hop := b.HopTarget(fedhop.WireChat)
	setChatHeaders(req, &b, hop)
	req.Header.Set("Accept", "text/event-stream")
	resp, err := httpx.DoRetryOnce(httpClients.For(b.EgressGuarded()), req, body, httpx.WireOpenAIChatRawStrm)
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
	rl := &sseRelay{onFrame: onFrame, grow: growthBookingFrom(ctx), data: sseFrame{limit: frameCap}}
	rl.data.grow = rl.grow
	err = rl.run(resp.Body, frameCap)
	// Read to its [DONE] or its error event, the stream is whole in the call
	// archive's copy, whatever the server writes behind it (#680 layer 4).
	archiveStreamEnd(resp.Body, err)
	res := rl.result()
	if b.ProviderClass != backends.ProviderOpenRouter {
		res.CostUSD, res.ServedModel, res.ProviderRequestID = nil, "", ""
	}
	return res, err
}

// growthBookingKey carries the relay's growth booking in a context.
type growthBookingKey struct{}

// WithGrowthBooking returns ctx carrying a booking for the growth of the
// wire sites' buffers (FOLGE-S (d)), as httptrace carries its hooks — the
// wire signatures stay as R-02-2 pins them: before ChatRawStream's line,
// spare or frame buffer, or ChatRaw's answer buffer, is replaced by a
// larger one, book is told the old buffer's capacity — it is garbage until
// the next collection, and the caller's ledger holds it. Both start small
// and grow by doubling, so a stream of token frames and an answer with a
// Content-Length book nothing, a stream with frames near the cap or an
// answer without a length up to about one cap or the answer's size. An
// error of book ends the read with it; the gateway's book returns an
// admission outcome (oai.InflightBudget).
func WithGrowthBooking(ctx context.Context, book func(n int) error) context.Context {
	return context.WithValue(ctx, growthBookingKey{}, book)
}

// growthBookingFrom is ctx's growth booking (nil: none — nothing is booked).
func growthBookingFrom(ctx context.Context) func(int) error {
	book, _ := ctx.Value(growthBookingKey{}).(func(int) error)
	return book
}

// sseRelay is ChatRawStream's frame loop over the harness's SSE building
// blocks (the line reader, sseFrame, the chunk decode): the same line grammar
// and lenient end as parseSSEStream, but frames go out raw instead of as
// events. FOLGE-S: the loop reads every line into one buffer (line) that is
// reused for the whole stream — the second buffer (spare) takes the lines
// read while a frame of one line still holds the first (sseFrame.holds) —
// a frame of one line goes to onFrame as a slice of that buffer, and a
// chunk's text is never decoded (decodeChunkMeta): what one relayed frame
// costs the reader is its bytes, read once.
type sseRelay struct {
	onFrame     func([]byte) error
	grow        func(int) error // the context's WithGrowthBooking (nil: none)
	data        sseFrame
	line, spare []byte
	frames      int
	finish      string
	done        bool
	usage       *usageBody
	timings     *timingsBody
	id          string
	model       string
}

// dataPrefix is the field name of an SSE data line.
var dataPrefix = []byte("data:")

func (rl *sseRelay) run(r io.Reader, frameCap int) error {
	br := bufio.NewReader(httpx.CapBody(r, maxStreamBytes))
	for !rl.done {
		buf := &rl.line
		if rl.data.holds() {
			buf = &rl.spare
		}
		line, readErr := readSSELineInto(br, *buf, frameCap, rl.grow)
		*buf = line
		if readErr != nil && !errors.Is(readErr, io.EOF) {
			return fmt.Errorf("llm: read stream: %w", readErr)
		}
		line = bytes.TrimRight(line, "\r\n")
		var err error
		switch {
		case len(line) == 0:
			err = rl.dispatch()
		case bytes.HasPrefix(line, dataPrefix):
			v := line[len(dataPrefix):]
			if len(v) > 0 && v[0] == ' ' {
				v = v[1:]
			}
			err = rl.data.addBytes(v)
		}
		if err != nil {
			return err
		}
		if readErr != nil { // io.EOF: flush an unterminated trailing frame
			if err := rl.dispatch(); err != nil {
				return err
			}
			break
		}
	}
	if !rl.done && rl.finish == "" {
		return errors.New("llm: stream ended unexpectedly (no [DONE], no finish_reason)")
	}
	return nil
}

func (rl *sseRelay) dispatch() error {
	payload, ok := rl.data.takeBytes()
	if !ok {
		return nil
	}
	if string(bytes.TrimSpace(payload)) == doneSentinel {
		rl.done = true
		return nil
	}
	chunk, err := decodeChunkMeta(payload)
	if err != nil {
		return fmt.Errorf("llm: malformed stream chunk: %w", err)
	}
	if chunk.Error != nil {
		return chunk.Error.toStreamError()
	}
	switch fr := chunk.FinishReason; {
	case fr == "error":
		return &StreamError{Message: "stream finished with finish_reason \"error\""}
	case fr != "" && rl.finish == "":
		rl.finish = fr
	}
	if chunk.ID != "" {
		rl.id = chunk.ID
	}
	if chunk.Model != "" {
		rl.model = chunk.Model
	}
	if chunk.Usage != nil {
		rl.usage = chunk.Usage
	}
	if chunk.Timings != nil {
		rl.timings = chunk.Timings
	}
	rl.frames++
	if err := rl.onFrame(payload); err != nil {
		return fmt.Errorf("llm: stream frame callback: %w", err)
	}
	return nil
}

func (rl *sseRelay) result() *RawStreamResult {
	res := &RawStreamResult{Frames: rl.frames, FinishReason: rl.finish, ServedModel: rl.model, ProviderRequestID: rl.id}
	switch {
	case rl.usage != nil:
		res.PromptTokens = rl.usage.PromptTokens
		res.CompletionTokens = rl.usage.CompletionTokens
		res.CostUSD = rl.usage.Cost
	case rl.timings != nil:
		res.PromptTokens = rl.timings.PromptN
		res.CompletionTokens = rl.timings.PredictedN
	}
	return res
}

// --- the gateway chain walker (design/02 §4.11.1) ---.

// attemptClassAdmission is the chain-entry class (metadata.chain err_class)
// of an attempt that ended because a continuation acquire inside it failed
// — an admission outcome, never a backend error class.
const attemptClassAdmission = "admission"

// ErrNoContinuation is Acquirer.Continue's answer from an Acquirer without a
// continuation door (K21): a sub-block walk then stays at k = 1. The
// dispatcher's continuation acquire exists since A03-W17
// (llm.Admission.Continue).
var ErrNoContinuation = errors.New("llm: continuation acquire not available")

// ErrWalkClass refuses an Acquirer whose class is not in
// WalkRules.AllowedClasses — a planner bug (I-03-1), caught before any
// acquire. It is a code-bug sentinel, deliberately not an AdmissionError:
// no lease was ever asked for (/v1 maps it to 503, K29).
var ErrWalkClass = errors.New("llm: walk class not allowed")

// ErrPromptOverWindow ends a gateway walk no row of which can take the
// prompt when the window check before the call (WalkRules.OverWindow) proves
// the prompt over a row at the window floor the walk reached (walkEnd): no
// row has a larger or unknown window that could still take it. The check
// itself makes no wire attempt; /v1 answers it as context_length_exceeded,
// like a refusal of the prompt by the row (#721). A ChainCall whose prompt is
// sent whole or not at all ends with it when no row's window holds the prompt
// at the budget's ratio (ChainCall.Whole, #745).
var ErrPromptOverWindow = errors.New("llm: the prompt cannot fit the window of a row left in the chain")

// WindowError is the window answer of a gateway walk decided at a known
// window (walkEnd.windowAnswer, #732 point 5), of a ChainCall sent whole or
// not at all (rowsHolding) and of a synthesis whose question alone outgrows
// the window (ErrQuestionOverBudget, #745): Err is the answer at that
// window — ErrPromptOverWindow, an engine's refusal or a ctx row's —, Window
// the window, the largest one the prompt is shown not to fit (by an
// engine's refusal at its window, by the check before the call, or by the
// window a ctx row's refusal named). The /v1 routes name it in their
// answer (error.over_window), so the instance before this one raises its
// floor to it (backends.NamedWindow). A window answer without a known
// window (the refusal of a row of unknown window, a ctx row's that named
// none) is the refusal itself, never a WindowError.
type WindowError struct {
	Window int
	Err    error
}

func (e *WindowError) Error() string { return e.Err.Error() }

func (e *WindowError) Unwrap() error { return e.Err }

// OverWindow is the window a failed walk's answer was decided at (err is a
// WindowError), 0 when it names none.
func OverWindow(err error) int {
	if we, ok := errors.AsType[*WindowError](err); ok {
		return we.Window
	}
	return 0
}

// ExhaustedError ends a gateway walk that ran out of rows while a row that
// could still take the prompt — no window rule and no answer of its own
// ruled it out — had failed for another reason (walkEnd, #732): Err is the
// last such failure — the attempt whose answer the request gets — and
// OpenFailures every failure of such a row in walk order (Err is its last).
// The answer's Retry-After and its loop check read OpenFailures, never the
// failures of rows the prompt rules out. A walk whose rows all ruled
// themselves out without a refusal of the prompt ends with it too: then
// OpenFailures are the failures no retry heals (auth, billing, no_providers).
type ExhaustedError struct {
	Role         string
	Err          error
	OpenFailures []error
}

func (e *ExhaustedError) Error() string {
	return fmt.Sprintf("llm: chain exhausted for role %q: %v", e.Role, e.Err)
}

func (e *ExhaustedError) Unwrap() error { return e.Err }

// Acquirer separates the ONE wait point of a gateway request from its
// follow-ups (design/02 §4.11.1, L5): First blocks (the wait budget lives in
// the dispatcher, A03-W4), Next never blocks (TryAcquire semantics — no
// second queue wait across failover), Continue serves a further sub-block of
// the same attempt (A03-W17). Class exposes the admission class for the
// walker's assert. The production implementation is the planner's
// (A03-W8, wired by W02-07): it binds llm.Admission's doors with the
// request's AdmitOptions — First = AcquireWith, Next = TryAcquire, Continue
// = Continue. llm.Admission itself is none (its doors take the options).
// Errors end the walk terminally (acquire-error doctrine, design/01 §4.3).
type Acquirer interface {
	Class() dispatch.Class
	First(ctx context.Context, b *backends.Backend, role string, timeout time.Duration) (*dispatch.Lease, context.Context, error)
	Next(ctx context.Context, b *backends.Backend, role string, timeout time.Duration) (*dispatch.Lease, context.Context, error)
	Continue(ctx context.Context, b *backends.Backend, role string, timeout time.Duration) (*dispatch.Lease, context.Context, error)
}

// StepAcquirer is the OPTIONAL side of an Acquirer that chooses among equal
// rows (balance.md): FirstAt and NextAt are First and Next for step i of the
// walk over the members of chain[i]'s group (llm.Admission.AcquireWithAt /
// TryAcquireAt); the admitted member stands at chain[i] afterwards. An
// Acquirer without it walks the chain row by row as before.
type StepAcquirer interface {
	FirstAt(ctx context.Context, chain []backends.Backend, i int, role string, usable func(*backends.Backend) bool, timeoutOf func(*backends.Backend) time.Duration) (*dispatch.Lease, context.Context, error)
	NextAt(ctx context.Context, chain []backends.Backend, i int, role string, usable func(*backends.Backend) bool, timeoutOf func(*backends.Backend) time.Duration) (*dispatch.Lease, context.Context, error)
}

// WalkRules parameterize WalkChain per gateway path.
type WalkRules struct {
	// WindowRule enables K27 for bad_request (see WalkChain).
	WindowRule bool
	// AllowedClasses is the class assert's set; empty admits nothing.
	AllowedClasses []dispatch.Class
	// Timeout resolves one attempt's wire timeout (alias policy over the
	// row's role timeout, W02-07); nil or ≤ 0 ⇒ b.TimeoutFor(role,
	// ChatTimeout). The walker hands the SAME value to the acquire as its
	// deadline hint and to the attempt as its wire deadline (rule V1).
	Timeout func(b *backends.Backend) time.Duration
	// OverWindow reports that the request's prompt cannot fit row b's
	// window (NumCtx > 0), proven before the call (#721). Such a row is
	// passed over without an acquire or an attempt and raises the window
	// floor as its refusal would (K27): later rows are tried only with a
	// larger or unknown window. nil: no check. It may be called from the
	// acquirer's goroutine (the equal-row choice) and must be safe for that.
	OverWindow func(b *backends.Backend) bool
}

// overWindow is rules.OverWindow for a row with a known window.
func (r *WalkRules) overWindow(b *backends.Backend) bool {
	return r.OverWindow != nil && b.NumCtx > 0 && r.OverWindow(b)
}

// AttemptFunc is one gateway attempt on row b under lease: build the body,
// make the wire call, relay. It reports the backend usage for the lease and
// whether it committed — handed a data frame on to its client — which ends
// every failover. The walker owns the lease: Release and ReportUsage are
// its, never the attempt's.
type AttemptFunc func(runCtx context.Context, b *backends.Backend, lease *dispatch.Lease, timeout time.Duration) (usage dispatch.Usage, committed bool, err error)

func (r *WalkRules) admits(c dispatch.Class) error {
	for _, a := range r.AllowedClasses {
		if a == c {
			return nil
		}
	}
	return fmt.Errorf("%w: class %s not in %v", ErrWalkClass, c, r.AllowedClasses)
}

func (r *WalkRules) timeoutFor(b *backends.Backend, role string) time.Duration {
	if r.Timeout != nil {
		if t := r.Timeout(b); t > 0 {
			return t
		}
	}
	return b.TimeoutFor(role, ChatTimeout)
}

// windowBound reports whether a bad_request is subject to the K27 window
// rule: a 4xx other than 404, or a provider error event without a status
// (request-specific by its type). 404 (the row does not know the model) and
// a 3xx (a cross-origin redirect the pool client refused, F-W1) are row
// configuration faults, never the client's — they move on unconditionally,
// and so do the status-less twins of a 404: the anthropic not_found_error
// and the gateway codes not_found/model_not_found (404 in oai.Codes).
func windowBound(err error) bool {
	var se *httpx.StatusError
	if errors.As(err, &se) {
		return se.Code >= 400 && se.Code < 500 && se.Code != http.StatusNotFound
	}
	var pe interface{ ProviderErrorType() string }
	if errors.As(err, &pe) {
		switch pe.ProviderErrorType() {
		case "not_found_error", "not_found", "model_not_found":
			return false
		}
	}
	return true
}

// windowAbove reports whether a row of window cand may still serve a prompt
// refused at window floor (the largest KNOWN window that answered
// bad_request): an unknown window (0, NULL) always may, a known one only
// when it is larger.
func windowAbove(cand, floor int) bool {
	return cand <= 0 || cand > floor
}

// WalkChain walks a gateway chain — the ONE walker of every gateway path,
// with ChatChainVia's rules (design/02 §4.11.1) generic over the attempt:
//
//   - class assert before every acquire (I-03-1): ErrWalkClass, 0 acquires;
//   - one lease per attempt, acquired right before the wire call — First for
//     the walk's first acquire, Next for every later one — with `defer
//     Release` (panic-safe) and the attempt's usage reported to it;
//   - an acquire error is terminal (no attempt, no Classify, no report),
//     always an AdmissionError, so no llmlog line is written for it;
//   - a dispatcher abort (preempt/reap) is terminal without a report;
//   - an admission error the attempt returns (a continuation acquire of a
//     sub-block walk) is terminal without Classify and report, its entry
//     class attemptClassAdmission;
//   - otherwise Classify + report, then STOP on a parent cancel, on a
//     committed attempt (no failover after the first data frame) and on the
//     STOP classes (server_fault, timeout);
//   - window rule K27 (rules.WindowRule) for bad_request: a 404 or 3xx moves
//     on; any other bad_request on a row with a known NumCtx moves on only
//     to a later row whose NumCtx is larger or unknown (0) — smaller/equal
//     rows are skipped without an attempt, and with no such row left the
//     walk stops with the backend's error (the prompt, not the row, is at
//     fault). A refusal by a row of unknown window sets no floor. A ctx
//     row's refusal is the end of the peer's own walk, which may lie far
//     below the window declared for the row: it raises the floor to the
//     window its answer names (backends.NamedWindow) — larger or smaller
//     than the declared one —, and without one it sets none, like a row of
//     unknown window (refusalWindow);
//   - the window check before the call (rules.OverWindow, #721): a row the
//     prompt cannot fit is passed over as if it had refused the prompt —
//     no acquire, no attempt, the floor raised to its window — and with no
//     larger or unknown window left the walk stops with ErrPromptOverWindow;
//   - every end of a walk that ran out of rows — either stop, and the end of
//     the chain — gets one answer, decided over every row of the chain and
//     not over the order the walk met them in (walkEnd.end, #732): the
//     peer-busy refusal when a row that could still take the prompt
//     answered busy or was left out by the busy rule, else ExhaustedError
//     when such a row failed otherwise, else — no row can take the prompt —
//     the window answer (ErrPromptOverWindow or the engine's refusal). A row
//     that failed for a reason a retry cannot heal (auth, billing,
//     no_providers) cannot take it; a row that loops cannot only beside a
//     window answer (#732 point 5).
//
// attempts carries wire attempts only, one per lease: a row without a model
// for role and a window-skipped row leave no entry (a pseudo-attempt would
// defeat the len(attempts) == 0 admission check, A03-W1 B1). The walker
// writes no llmlog line — the caller does (W02-07).
func WalkChain(ctx context.Context, chain []backends.Backend, role string, acq Acquirer, report ReportFunc,
	rules WalkRules, attempt AttemptFunc,
) (served *backends.Backend, attempts []ChainAttempt, err error) {
	if acq == nil || attempt == nil {
		return nil, nil, errors.New("llm: gateway walk without acquirer or attempt")
	}
	if err := rules.admits(acq.Class()); err != nil {
		slog.Error("llm: gateway walk refused before any acquire", "role", role, "error", err)
		return nil, nil, err
	}
	if len(chain) == 0 {
		return nil, nil, fmt.Errorf("llm: chain for role %q is empty", role)
	}
	var lastErr error
	acquired, floored, floor := false, false, 0
	// What the walk learns of the rows it passes, for the answer it ends with
	// when it runs out of rows: over the chain as the caller gave it
	// (walkEnd).
	ends := &walkEnd{all: chain, rules: &rules, role: role, class: acq.Class()}
	// The walk may move a row forward (equal-priority balance, StepAcquirer):
	// it walks its own copy, never the caller's slice.
	chain = slices.Clone(chain)
	timeoutOf := func(b *backends.Backend) time.Duration { return rules.timeoutFor(b, role) }
	// How the walk goes on after a failed attempt (backends.Onward, F-W10):
	// the rest can shrink after a busy answer, so the loop reads len(chain).
	onward := backends.NewOnward(role, acq.Class())
	for i := 0; i < len(chain); i++ {
		b := &chain[i]
		if b.ModelFor(role).Model == "" {
			slog.Error("llm: gateway chain backend has no model for role — skipping", "backend", b.Name, "role", role)
			continue
		}
		if skip, ended := gatewaySkip(&rules, chain, i, role, &floored, &floor); skip {
			if ended {
				return nil, attempts, ends.end(floored, floor, lastErr)
			}
			continue
		}
		if err := rules.admits(acq.Class()); err != nil {
			slog.Error("llm: gateway walk refused before acquire", "role", role, "backend", b.Name, "error", err)
			return nil, attempts, err
		}
		// One resolution per row and step: the timeout the admission was
		// asked with is the one the wire attempt gets (WalkRules) — a
		// time-remaining cap resolved again after a queue wait would hand
		// the wire a shorter one than the lease hint.
		resolved := newStepTimeouts(timeoutOf)
		lease, runCtx, aerr := acquireStep(ctx, acq, &rules, acquired, chain, i, role, gatewayUsable(role, floored, floor, &rules), resolved.of)
		if aerr != nil {
			return nil, attempts, aerr
		}
		b = &chain[i] // the member the choice admitted (acquireStep)
		timeout := resolved.of(b)
		acquired = true
		waitMs := lease.WaitDur().Milliseconds()

		start := time.Now()
		committed, err := runAttempt(runCtx, b, lease, timeout, attempt)
		elapsed := time.Since(start)
		if err == nil {
			attempts = append(attempts, ChainAttempt{Backend: b.Name, Class: "ok", Ms: elapsed.Milliseconds(), WaitMs: waitMs})
			if report != nil {
				report(b.ID, backends.ClassOK, 0)
			}
			return b, attempts, nil
		}
		if class := terminalAttempt(runCtx, err, role, b); class != "" {
			attempts = append(attempts, ChainAttempt{Backend: b.Name, Class: class, Ms: elapsed.Milliseconds(), WaitMs: waitMs})
			return nil, attempts, err
		}
		class := b.Classify(err)
		attempts = append(attempts, ChainAttempt{Backend: b.Name, Class: class.String(), Ms: elapsed.Milliseconds(), WaitMs: waitMs})
		lastErr = err
		if report != nil && class.Reports() {
			report(b.ID, class, retryAfterOf(err))
		}
		slog.Warn("llm: gateway attempt failed", "role", role, "backend", b.Name,
			"attempt", len(attempts), "class", class.String(), "committed", committed, "error", logSafeError(err))
		if ctx.Err() != nil || committed {
			return nil, attempts, lastErr
		}
		next, stop := onward.After(chain, i, class, err)
		if stop != nil {
			return nil, attempts, stop
		}
		ends.saw(chain, next, i, class, err)
		chain = next
		// A refusal at a known window raises the floor (refusalWindow); every
		// answer that does not is in ends.saw. An engine passed the floor, so
		// its window is above it; a ctx row's named window may lie below it.
		win := refusalWindow(&rules, class, err, b)
		warnNamedAboveDeclared(role, b, win)
		if win > 0 && (!floored || win > floor) {
			floored, floor = true, win
			if !laterWindowAbove(chain[i+1:], role, floor) {
				return nil, attempts, ends.end(floored, floor, lastErr)
			}
		}
	}
	if lastErr == nil {
		return nil, attempts, fmt.Errorf("llm: no chain backend serves role %q", role)
	}
	return nil, attempts, ends.end(floored, floor, lastErr)
}

// refusalWindow is the window the failed attempt on b (class, err) refuses
// the prompt at, for the window rule K27 (0: none): a refusal the window
// rule binds, at b's KNOWN window. An unknown row's refusal says nothing
// about how large a known window would have to be (the briefing's "NumCtx >
// the failed row's" with 0 admits every known window), only that this row
// will not take the prompt — nor will a row that does not know the model
// (404, 3xx).
//
// A ctx row's refusal is the end of the peer's own walk over its rows
// (walkEnd there): a peer whose larger rows failed for a reason a retry
// cannot heal, or whose way to them loops back here, refuses far below the
// window declared for the row, so the declared window proves nothing (#732
// point 5). The peer names the window its answer was decided at (its floor:
// backends.NamedWindow), and that is the refusal's window — also above the
// declared one: it is the peer's evidence about the prompt, the declaration
// only this instance's guess about the peer, and a row of a window up to it
// would be sent a prompt the peer showed too long for it. Believing it gives
// the peer no reach it lacks: a 500 of its own ends this walk at its row. A
// named window above the declared one is logged (warnNamedAboveDeclared). A
// ctx row whose answer names none (an instance before #732 point 5, or one
// that decided at no known window) refuses like a row of unknown window.
func refusalWindow(rules *WalkRules, class backends.ErrClass, err error, b *backends.Backend) int {
	if class != backends.ClassBadRequest || !rules.WindowRule || !windowBound(err) {
		return 0
	}
	if b.ProviderClass == backends.ProviderCtx {
		return backends.NamedWindow(err, b.ProviderClass)
	}
	return max(b.NumCtx, 0)
}

// warnNamedAboveDeclared logs, once per answer, a ctx row's refusal whose
// named window (win, refusalWindow) lies above the window declared for the
// row. The walk believes it: the rows up to it are passed over, and a walk
// that ends there answers 400 with x-should-retry false, which blames the
// prompt. The line lets an operator see a peer that miscounts, a ctx row
// that points at another instance than the one it was declared for, or a
// declaration that is out of date. Numbers only: no byte of the answer or
// the prompt.
func warnNamedAboveDeclared(role string, b *backends.Backend, win int) {
	if b.ProviderClass != backends.ProviderCtx || b.NumCtx <= 0 || win <= b.NumCtx {
		return
	}
	slog.Warn("llm: gateway ctx row names a window above the one declared for it",
		"role", role, "backend", b.Name, "num_ctx", b.NumCtx, "over_window", win)
}

// gatewaySkip decides whether the gateway walk passes row i over without an
// acquire: below the window floor (K27), or proven over its window by the
// check before the call (rules.OverWindow). The check raises the floor to
// the row's window as the row's refusal of the prompt would — the row
// passed the floor, so its window is above it — and with no larger or
// unknown window left it ends the walk (ended; walkEnd.end says how).
func gatewaySkip(rules *WalkRules, chain []backends.Backend, i int, role string, floored *bool, floor *int) (skip, ended bool) {
	b := &chain[i]
	if *floored && !windowAbove(b.NumCtx, *floor) {
		slog.Info("llm: gateway window rule skips backend", "backend", b.Name, "role", role, "num_ctx", b.NumCtx, "failed_num_ctx", *floor)
		return true, false
	}
	if !rules.overWindow(b) {
		return false, false
	}
	slog.Info("llm: gateway window check passes backend over", "backend", b.Name, "role", role, "num_ctx", b.NumCtx)
	*floored, *floor = true, b.NumCtx
	return true, !laterWindowAbove(chain[i+1:], role, *floor)
}

// walkEnd is what a gateway walk learns of the rows it passes, for the
// answer it ends with when it runs out of rows (end): all is the chain as
// the caller gave it, seen every failed wire attempt and every row the busy
// rule left out, in walk order.
type walkEnd struct {
	all   []backends.Backend
	rules *WalkRules
	role  string
	class dispatch.Class
	seen  []rowAnswer
}

// rowAnswer is what the walk learned of one row: its failed attempt's error
// and what that says about the row, or that the busy answer seen[by] left
// the row out (answerLeftOut: the row was not asked).
type rowAnswer struct {
	row  backends.Backend
	kind rowAnswerKind
	err  error
	by   int
	// win is the window a refusal was decided at (refusalWindow; 0: none).
	win int
}

// rowAnswerKind is what a row's answer says about the request.
type rowAnswerKind uint8

const (
	// answerFailed: a failure a retry may heal (a dead connection, a 502 to
	// 504, a rate limit, an endpoint that answered with another model under
	// the name, …) — the row may take the prompt later.
	answerFailed rowAnswerKind = iota
	// answerBusy: a peer's busy answer.
	answerBusy
	// answerLeftOut: the busy rule left the row out after a busy answer.
	answerLeftOut
	// answerRefused: the row refused the request itself (a bad_request the
	// window rule binds, windowBound) — the prompt, not the row.
	answerRefused
	// answerNoModel: the row does not know the model (a 404 or 3xx).
	answerNoModel
	// answerRowFault: the row failed for a reason a retry of the client
	// cannot heal (rowFault: auth, billing, no_providers) — ruled out like a
	// row that does not know the model (#732 point 5).
	answerRowFault
	// answerLoop: the request ran in a circle through the row, or too deep
	// (ClassLoop) — ruled out only beside a window answer (#732 point 5).
	answerLoop
)

// rowFault reports whether class is a failure of the row b that no retry of
// the client heals, only an operator: ctx's credentials for the row (auth:
// 401, 403, a peer's invalid_api_key, permission_denied,
// peer_instance_mismatch), the row's account (billing: 402) and the
// provider's routing for the model (no_providers). The class's cooldown only
// sorts the row behind the others — Pool.Chain never drops a cooled row —, so
// the next request meets the same answer. A key door's passing trouble
// (auth_overloaded, auth_unavailable) is gateway, not auth (Classify).
//
// A row refused because its key did not resolve at the last reload
// (ClassKeyUnresolved, issue #785) is one when that lookup answered that
// there is no key (Backend.KeyAbsent): the operator has to write it. When the
// lookup got no answer, a reload may bring the key, the refusal starts one,
// and a retry may be served.
func rowFault(class backends.ErrClass, b *backends.Backend) bool {
	switch class {
	case backends.ClassAuth, backends.ClassBilling, backends.ClassNoProviders:
		return true
	case backends.ClassKeyUnresolved:
		return b.KeyAbsent
	}
	return false
}

// saw records the failed attempt on chain[i] (class, err) that the walk goes
// on from with next (Onward.After): after a busy answer the rows of
// chain[i+1:] the busy rule kept out of next too.
func (w *walkEnd) saw(chain, next []backends.Backend, i int, class backends.ErrClass, err error) {
	kind := answerFailed
	switch {
	case class == backends.ClassBusy:
		kind = answerBusy
	case class == backends.ClassBadRequest && windowBound(err):
		kind = answerRefused
	case class == backends.ClassBadRequest:
		kind = answerNoModel
	case rowFault(class, &chain[i]):
		kind = answerRowFault
	case class == backends.ClassLoop:
		kind = answerLoop
	}
	w.seen = append(w.seen, rowAnswer{row: chain[i], kind: kind, err: err, win: refusalWindow(w.rules, class, err, &chain[i])})
	if kind != answerBusy {
		return
	}
	by := len(w.seen) - 1
	for j := i + 1; j < len(chain); j++ {
		k := rowKey(&chain[j])
		if !slices.ContainsFunc(next[i+1:], func(n backends.Backend) bool { return rowKey(&n) == k }) {
			w.seen = append(w.seen, rowAnswer{row: chain[j], kind: answerLeftOut, by: by})
		}
	}
}

// serves reports whether b has a model for the walk's role.
func (w *walkEnd) serves(b *backends.Backend) bool { return b.ModelFor(w.role).Model != "" }

// end is the error of a walk that ran out of rows, at the window floor it
// reached (floored, floor) and with lastErr its last wire attempt's error
// (nil: none). It is decided over every row of all, never over the order the
// walk met them in (#732):
//
//   - a row is open — it may still take the prompt — when it serves the role
//     and neither its window (known, at or below the floor), the check
//     before the call nor its own answer (a refusal of the prompt, a 404 or
//     3xx, a failure a retry of the client cannot heal: rowFault) rules it
//     out. The floor includes the window of every row the check proves the
//     prompt over, also of one the walk did not reach (left out after a busy
//     answer, passed by the floor): the proof needs no wire. A row that loops
//     is open only while the walk has no window answer: beside one, the
//     prompt is over every row that could serve it, and that is what the
//     client can act on; without one its 508 tells the instance before this
//     one to pass the row by (F-W10);
//   - an open row answered busy, or the busy rule left an open row out ⇒ the
//     peer-busy refusal over those busy answers only (their smallest hint is
//     its Retry-After; a busy row the window rules out is no reason to come
//     back);
//   - else an open row failed otherwise ⇒ ExhaustedError over the failures
//     of open rows;
//   - else the window answer (windowAnswer), when the walk has one;
//   - else every row ruled itself out by its own answer and none refused the
//     prompt: ExhaustedError over the failures a retry cannot heal — the
//     answer they had before #732 point 5 —, and with none of them (only
//     rows that do not know the model) the walk's last error.
//
// A row the busy rule left out was not asked: the walk answers for the busy
// answer that kept it out. Which rows the busy rule keeps follows their
// order, so for an open row of another reach behind a busy peer the walk can
// end busy in one order and with that row's own failure in another.
func (w *walkEnd) end(floored bool, floor int, lastErr error) error {
	floored, floor = w.endFloor(floored, floor)
	var busy []int
	var open []*rowAnswer
	var faults []error
	for i := range w.seen {
		// The window rules a row out at or below the floor — a row the check
		// proves the prompt over too, its window is in the floor —; a refusal,
		// a 404 or a row fault rules its own row out (a row fault's failure is
		// the answer only when there is no other, the last case below).
		a := &w.seen[i]
		if !w.serves(&a.row) || (floored && !windowAbove(a.row.NumCtx, floor)) {
			continue
		}
		switch a.kind {
		case answerFailed, answerLoop:
			open = append(open, a)
		case answerRowFault:
			faults = append(faults, a.err)
		case answerBusy:
			busy = append(busy, i)
		case answerLeftOut:
			busy = append(busy, a.by)
		}
	}
	if len(busy) > 0 {
		// Onward builds the refusal from the busy answers that count, each
		// once and in walk order; the rest After returns is the row itself.
		slices.Sort(busy)
		onward := backends.NewOnward(w.role, w.class)
		for _, i := range slices.Compact(busy) {
			_, _ = onward.After([]backends.Backend{w.seen[i].row}, 0, backends.ClassBusy, w.seen[i].err)
		}
		return onward.BusyError()
	}
	window := w.windowAnswer(floored, floor)
	var failed []error
	for _, a := range open {
		if a.kind != answerLoop || window == nil {
			failed = append(failed, a.err)
		}
	}
	switch {
	case len(failed) > 0:
		return &ExhaustedError{Role: w.role, Err: failed[len(failed)-1], OpenFailures: failed}
	case window != nil:
		return window
	case len(faults) > 0:
		return &ExhaustedError{Role: w.role, Err: faults[len(faults)-1], OpenFailures: faults}
	}
	// lastErr is set: a walk without a wire attempt ends at the check, whose
	// row stands at the floor (a window answer).
	return fmt.Errorf("llm: chain exhausted for role %q: %w", w.role, lastErr)
}

// endFloor is the window floor the end of a walk decides at: the floor the
// walk reached (floored, floor), raised to the window of every row the check
// proves the prompt over — also of one the walk did not reach: the proof
// needs no wire.
func (w *walkEnd) endFloor(floored bool, floor int) (bool, int) {
	for i := range w.all {
		if b := &w.all[i]; w.serves(b) && w.rules.overWindow(b) && (!floored || b.NumCtx > floor) {
			floored, floor = true, b.NumCtx
		}
	}
	return floored, floor
}

// windowAnswer is the answer of a walk no row of which can take the prompt,
// nil when the walk has none: at the floor's window a WindowError over the
// answer there — ErrPromptOverWindow when the check proves the prompt over a
// row of that window (the proof holds whichever of two rows of one window
// the walk met first), else the first refusal at that window the walk met
// (an engine's at its own window, a ctx row's at the one it named) —; without
// a floor the last refusal by a row of unknown window or by a ctx row that
// named none. A floor is always one of these: the check's proof or a
// refusal at a known window raised it.
func (w *walkEnd) windowAnswer(floored bool, floor int) error {
	if floored {
		for i := range w.all {
			if b := &w.all[i]; b.NumCtx == floor && w.serves(b) && w.rules.overWindow(b) {
				return &WindowError{Window: floor, Err: fmt.Errorf("%w (num_ctx %d)", ErrPromptOverWindow, floor)}
			}
		}
		for i := range w.seen {
			if a := &w.seen[i]; a.kind == answerRefused && a.win == floor {
				return &WindowError{Window: floor, Err: a.err}
			}
		}
	}
	for i := len(w.seen) - 1; i >= 0; i-- {
		if w.seen[i].kind == answerRefused {
			return w.seen[i].err
		}
	}
	return nil
}

// rowKey tells rows apart as stepTimeouts does.
func rowKey(b *backends.Backend) stepRowKey { return stepRowKey{b.ID, b.Name, b.Host} }

// stepTimeouts resolves each row's timeout once for one step of the gateway
// walk: the admission (every candidate of the step's group) and the wire
// attempt of the admitted row read the same value. Rows are told apart by
// ID, name and host (a hand-built chain may leave the ID empty); the step's
// choice may move the admitted row within the chain, so its address is no
// key. Safe for a dispatcher that resolves from another goroutine.
type stepTimeouts struct {
	resolve func(*backends.Backend) time.Duration
	mu      sync.Mutex
	got     map[stepRowKey]time.Duration
}

type stepRowKey struct{ id, name, host string }

func newStepTimeouts(resolve func(*backends.Backend) time.Duration) *stepTimeouts {
	return &stepTimeouts{resolve: resolve, got: map[stepRowKey]time.Duration{}}
}

// of is the timeout of b for this step: the first resolution, every time.
func (s *stepTimeouts) of(b *backends.Backend) time.Duration {
	k := stepRowKey{b.ID, b.Name, b.Host}
	s.mu.Lock()
	defer s.mu.Unlock()
	if t, ok := s.got[k]; ok {
		return t
	}
	t := s.resolve(b)
	s.got[k] = t
	return t
}

// logSafeError is the log form of a gateway attempt error (design/02 B20):
// a status error's body can echo the prompt of an external caller
// (httpx.StatusError.Error() carries up to 1 KiB of it), so the line names
// the status and the body's length and hash — enough to correlate, never the
// body. Every other error is its own text (transport, decode, deadline).
func logSafeError(err error) string {
	var se *httpx.StatusError
	if !errors.As(err, &se) {
		return err.Error()
	}
	sum := sha256.Sum256([]byte(se.Body))
	return fmt.Sprintf("upstream status %d (body %d bytes, sha256 %x)", se.Code, len(se.Body), sum[:8])
}

// gatewayUsable is the gateway walk's rule for a row it would attempt at
// this step: a model for the role, past a window floor a larger (or
// unknown) window, and a window the prompt can fit (rules.OverWindow) — the
// rows the loop itself skips are no candidates.
func gatewayUsable(role string, floored bool, floor int, rules *WalkRules) func(*backends.Backend) bool {
	return func(b *backends.Backend) bool {
		return b.ModelFor(role).Model != "" && (!floored || windowAbove(b.NumCtx, floor)) && !rules.overWindow(b)
	}
}

// acquireStep leases step i: through the StepAcquirer doors when acq has
// them (the member the choice admitted then stands at chain[i]), else
// acquireFor on chain[i] — with the same hull, contract checks and class
// assert either way.
func acquireStep(ctx context.Context, acq Acquirer, rules *WalkRules, acquired bool, chain []backends.Backend, i int, role string,
	usable func(*backends.Backend) bool, timeoutOf func(*backends.Backend) time.Duration,
) (*dispatch.Lease, context.Context, error) {
	sa, ok := acq.(StepAcquirer)
	if !ok {
		return acquireFor(ctx, acq, rules, acquired, &chain[i], role, timeoutOf(&chain[i]))
	}
	acquire := sa.FirstAt
	if acquired {
		acquire = sa.NextAt
	}
	before := chain[i]
	lease, runCtx, err := acquire(ctx, chain, i, role, usable, timeoutOf)
	return checkLease(lease, runCtx, err, acq, rules, &before, &chain[i], role)
}

// acquireFor leases one attempt: First for the walk's first acquire, Next
// for every later one. Any failure is terminal and comes back as an
// AdmissionError (an Acquirer's bare sentinel gets wrapped, so the
// no-llmlog-line check holds whatever the implementation returns); an
// Acquirer that answers without a lease or run context is refused as one,
// and a lease it returned next to an error is released.
func acquireFor(ctx context.Context, acq Acquirer, rules *WalkRules, acquired bool, b *backends.Backend, role string, timeout time.Duration) (*dispatch.Lease, context.Context, error) {
	acquire := acq.First
	if acquired {
		acquire = acq.Next
	}
	lease, runCtx, err := acquire(ctx, b, role, timeout)
	return checkLease(lease, runCtx, err, acq, rules, b, b, role)
}

// checkLease is the hull of every gateway acquire: a failure comes back as an
// AdmissionError (on the row the acquire concerned — asked, the step's row
// before the choice), a lease without run context is refused and released, and
// a lease outside the walk's classes is handed back (on the admitted row b).
func checkLease(lease *dispatch.Lease, runCtx context.Context, err error, acq Acquirer, rules *WalkRules, asked, b *backends.Backend, role string) (*dispatch.Lease, context.Context, error) {
	if err == nil && (lease == nil || runCtx == nil) {
		err = errors.New("llm: acquirer returned no lease")
	}
	if err != nil {
		if lease != nil {
			lease.Release() // a contract breach must not leak the slot
		}
		if !IsAdmissionError(err) {
			err = &AdmissionError{Err: err, Backend: asked.Name, Host: asked.Host}
		}
		return nil, nil, err
	}
	// The class assert also covers what was ADMITTED: a lease in another
	// class than the Acquirer declared (a B8 downgrade, a planner bug) is
	// handed back before any wire contact — a code-bug sentinel, as above.
	if cerr := rules.admits(lease.Class()); cerr != nil {
		lease.Release()
		slog.Error("llm: gateway lease admitted outside the walk's classes", "role", role, "backend", b.Name, "declared", acq.Class(), "error", cerr)
		return nil, nil, cerr
	}
	return lease, runCtx, nil
}

// terminalAttempt is the chain-entry class of a failed attempt that ends the
// walk without Classify and without a health report, "" for every other
// failure: a dispatcher abort of its lease (preempt/reap, WARN), or an
// admission error the attempt returns — a continuation acquire of the
// sub-block walk (Acquirer.Continue) failed: an admission outcome, not the
// row's, terminal like an acquire error of First/Next (doctrine §4.3; PR
// #142 bot review 4477069054). The attempt keeps its entry either way: its
// earlier wire work happened.
func terminalAttempt(runCtx context.Context, err error, role string, b *backends.Backend) string {
	if abort := llmlog.AbortClass(runCtx); abort != "" {
		slog.Warn("llm: gateway attempt aborted by dispatcher", "role", role, "backend", b.Name, "abort", abort, "error", err)
		return abort
	}
	if IsAdmissionError(err) {
		return attemptClassAdmission
	}
	return ""
}

// laterWindowAbove reports whether a later row may still serve the prompt.
func laterWindowAbove(rest []backends.Backend, role string, floor int) bool {
	for i := range rest {
		if rest[i].ModelFor(role).Model != "" && windowAbove(rest[i].NumCtx, floor) {
			return true
		}
	}
	return false
}

// runAttempt runs one attempt under its lease; defer is the only allowed
// release form (B1: panic-safe). Usage goes to the lease when the attempt
// succeeded or reported any (a partial stream).
func runAttempt(runCtx context.Context, b *backends.Backend, lease *dispatch.Lease, timeout time.Duration, attempt AttemptFunc) (bool, error) {
	defer lease.Release()
	usage, committed, err := attempt(runCtx, b, lease, timeout)
	if err == nil || usage != (dispatch.Usage{}) {
		lease.ReportUsage(usage)
	}
	return committed, err
}
