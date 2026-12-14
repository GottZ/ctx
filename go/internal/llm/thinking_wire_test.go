package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/dispatch"
)

// thinkingCapture is an OpenAI-wire engine that records every body it gets
// and answers with answer (a chat completion).
type thinkingCapture struct {
	srv    *httptest.Server
	mu     sync.Mutex
	bodies [][]byte
	answer string
}

func newThinkingCapture(t *testing.T, answer string) *thinkingCapture {
	t.Helper()
	c := &thinkingCapture{answer: answer}
	c.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		c.mu.Lock()
		c.bodies = append(c.bodies, b)
		c.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, c.answer)
	}))
	t.Cleanup(c.srv.Close)
	return c
}

func (c *thinkingCapture) last(t *testing.T) []byte {
	t.Helper()
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.bodies) == 0 {
		t.Fatal("the engine got no request")
	}
	return c.bodies[len(c.bodies)-1]
}

const plainAnswer = `{"choices":[{"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":3,"completion_tokens":1}}`

// liveChatRow is the live chat row as v5.96.0 runs it (spark-chat: think
// false, extra_body forcing enable_thinking off) — the default every
// internal caller keeps.
func liveChatRow(host string) backends.Backend {
	return backends.Backend{
		ID: "spark-chat", Name: "spark-chat", Host: host, Protocol: backends.ProtocolOpenAI, ProviderClass: backends.ProviderLlamaCpp,
		Trust: backends.TrustFull, Locality: backends.LocalityLAN, Enabled: true,
		Roles:     []string{"synthesis", "translate", "chat", "digest", "dream", "classify"},
		ModelMap:  map[string]backends.ModelSpec{"default": {Model: "qwen38-27b", Params: map[string]any{"think": false}}},
		ExtraBody: map[string]any{"chat_template_kwargs": map[string]any{"enable_thinking": false}},
	}
}

// qwen4Thinking is the thinking object of a Qwen4 row with web-chat at low.
func qwen4Thinking(callers map[string]string) *backends.ThinkingSpec {
	ctk := func(v map[string]any) map[string]any { return map[string]any{"chat_template_kwargs": v} }
	return &backends.ThinkingSpec{
		Levels: map[string]map[string]any{
			"off":   ctk(map[string]any{"enable_thinking": false}),
			"on":    ctk(map[string]any{"enable_thinking": true}),
			"low":   ctk(map[string]any{"reasoning_effort": "low"}),
			"high":  ctk(map[string]any{"reasoning_effort": "high"}),
			"xhigh": ctk(map[string]any{"reasoning_effort": "xhigh"}),
		},
		Callers: callers,
	}
}

// withThinking is row with spec on its default entry.
func withThinking(row backends.Backend, spec *backends.ThinkingSpec) backends.Backend {
	mm := map[string]backends.ModelSpec{}
	for k, v := range row.ModelMap {
		v.Thinking = spec
		mm[k] = v
	}
	row.ModelMap = mm
	return row
}

// internalCallers are every internal caller of the chat-class roles with
// the role it walks and its code-default options — the callers whose wire
// must stay as it is (dream names none: "").
var internalCallers = []struct {
	caller, role string
	opts         Options
	format       string
}{
	{"query-synthesize", backends.RoleSynthesis, SynthesisOptions(0), ""},
	{"query-translate", backends.RoleTranslate, TranslateOptions(0), ""},
	{"query-temporal", backends.RoleTranslate, Options{Temperature: 0.1, NumPredict: 300}, ""},
	{"query-rerank-judge", backends.RoleSynthesis, RerankOptions(0), ""},
	{"sensitivity-audit", backends.RoleClassify, Options{NumPredict: 32}, "json"},
	{"distill-insights", backends.RoleDigest, Options{Temperature: 0.1, NumPredict: 1536}, "json"},
	{"cluster-label", backends.RoleDigest, Options{Temperature: 0.2, NumPredict: 128}, "json"},
	{"dream-daily-synthesis", backends.RoleDigest, Options{Temperature: 0.7, TopP: 0.8, TopK: 20}, ""},
	{"recording-translate", backends.RoleChat, Options{Temperature: 0, NumPredict: 4096}, ""},
	{"dream-eval", backends.RoleDream, Options{Temperature: 0.7, TopP: 0.8, TopK: 20, NumPredict: 600}, "json"},
	{"dream-keywords", backends.RoleDream, Options{Temperature: 0.1, NumPredict: 400}, "json"},
	{"dream-recurrence", backends.RoleDream, Options{Temperature: 0.7, TopP: 0.8, TopK: 20, NumPredict: 600}, "json"},
	{"dream-temporal", backends.RoleDream, Options{Temperature: 0.1, NumPredict: 1000}, "json"},
	{"", backends.RoleDream, DecideOptions(), ""}, // a decide call names no caller
}

// chainBody walks a one-row chain for caller and returns the body the
// engine got.
func chainBody(t *testing.T, row backends.Backend, cap *thinkingCapture, caller, role string, opts Options, format string) []byte {
	t.Helper()
	opts.Caller = caller
	if _, _, _, err := ChatChain(context.Background(), []backends.Backend{row}, role, "system", "user", opts, format, 5*time.Second, nil, testAdmission(t, dispatch.ClassBackground)); err != nil {
		t.Fatalf("%s: %v", caller, err)
	}
	return cap.last(t)
}

// TestInternalCallersKeepTheirWire pins the wire of every internal caller:
// with a row whose thinking puts web-chat at low — and even names the
// recording translation and the empty caller of a decide call, which only a
// row written past the validation can — every other caller's body is byte
// for byte the body of the same row without thinking (enable_thinking false
// from extra_body, the reasoning-off object from think=false).
func TestInternalCallersKeepTheirWire(t *testing.T) {
	cap := newThinkingCapture(t, plainAnswer)
	plain := liveChatRow(cap.srv.URL)
	thinking := withThinking(plain, qwen4Thinking(map[string]string{
		"web-chat": "low", "recording-translate": "low", "": "high",
	}))
	for _, c := range internalCallers {
		want := chainBody(t, plain, cap, c.caller, c.role, c.opts, c.format)
		got := chainBody(t, thinking, cap, c.caller, c.role, c.opts, c.format)
		if !bytes.Equal(got, want) {
			t.Errorf("caller %q (%s): the wire moved:\n got %s\nwant %s", c.caller, c.role, got, want)
		}
		var m map[string]any
		if err := json.Unmarshal(got, &m); err != nil {
			t.Fatal(err)
		}
		if ctk, _ := m["chat_template_kwargs"].(map[string]any); ctk["enable_thinking"] != false {
			t.Errorf("caller %q: chat_template_kwargs = %v, want enable_thinking false", c.caller, m["chat_template_kwargs"])
		}
		if r, _ := m["reasoning"].(map[string]any); r["enabled"] != false {
			t.Errorf("caller %q: reasoning = %v, want the reasoning-off object", c.caller, m["reasoning"])
		}
	}
}

// TestChainCallNamesItsPipelineAsCaller: ChainCall.Do hands its pipeline to
// the row's thinking.callers — a row that puts query-translate at low gets
// the low level over its extra_body, and no reasoning-off object; the
// recording translation, named by a row past the validation, stays off.
func TestChainCallNamesItsPipelineAsCaller(t *testing.T) {
	cap := newThinkingCapture(t, plainAnswer)
	row := withThinking(liveChatRow(cap.srv.URL), qwen4Thinking(map[string]string{"query-translate": "low", "recording-translate": "low"}))
	row.Roles = []string{backends.RoleTranslate, backends.RoleChat}
	bpool := backends.NewPool(nil, nil)
	bpool.SeedSnapshotForTest([]backends.Backend{row})
	do := func(pipeline, role string) map[string]any {
		t.Helper()
		if _, err := (ChainCall{Pool: bpool, Role: role, Required: backends.SensInternal, Pipeline: pipeline,
			System: "s", User: "u", Opts: TranslateOptions(0), DefTimeout: 5 * time.Second}).Do(context.Background(), nil, testAdmission(t, dispatch.ClassBackground)); err != nil {
			t.Fatal(err)
		}
		var m map[string]any
		if err := json.Unmarshal(cap.last(t), &m); err != nil {
			t.Fatal(err)
		}
		return m
	}
	m := do("query-translate", backends.RoleTranslate)
	if ctk, _ := m["chat_template_kwargs"].(map[string]any); len(ctk) != 1 || ctk["reasoning_effort"] != "low" {
		t.Errorf("query-translate at low: chat_template_kwargs = %v, want only reasoning_effort low (the level replaces extra_body's object)", m["chat_template_kwargs"])
	}
	if _, ok := m["reasoning"]; ok {
		t.Errorf("query-translate at low still sends reasoning = %v", m["reasoning"])
	}
	m = do("recording-translate", backends.RoleChat)
	if ctk, _ := m["chat_template_kwargs"].(map[string]any); ctk["enable_thinking"] != false || len(ctk) != 1 {
		t.Errorf("recording-translate: chat_template_kwargs = %v, want the row's enable_thinking false", m["chat_template_kwargs"])
	}
}

// TestChatOpenAIThinkingTraceIsNoAnswer: a call that thinks by its row's
// stage never takes the reasoning trace as its answer (a cut in the
// thinking stays empty); a call at the row's default keeps today's fallback
// for a provider that ignores the reasoning-off request.
func TestChatOpenAIThinkingTraceIsNoAnswer(t *testing.T) {
	cap := newThinkingCapture(t, `{"choices":[{"message":{"role":"assistant","content":"","reasoning":"TRACE"},"finish_reason":"length"}],"usage":{"prompt_tokens":3,"completion_tokens":64}}`)
	row := withThinking(liveChatRow(cap.srv.URL), qwen4Thinking(map[string]string{"query-translate": "low"}))
	opts := TranslateOptions(0)
	opts.Caller = "query-translate"
	resp, _, _, err := ChatChain(context.Background(), []backends.Backend{row}, backends.RoleTranslate, "s", "u", opts, "", 5*time.Second, nil, testAdmission(t, dispatch.ClassBackground))
	if err != nil {
		t.Fatal(err)
	}
	if resp.Message.Content != "" || resp.FinishReason != "length" {
		t.Fatalf("thinking call: content %q finish %q, want empty and length", resp.Message.Content, resp.FinishReason)
	}
	opts.Caller = "query-temporal" // no stage on this row: the row default
	resp, _, _, err = ChatChain(context.Background(), []backends.Backend{row}, backends.RoleTranslate, "s", "u", opts, "", 5*time.Second, nil, testAdmission(t, dispatch.ClassBackground))
	if err != nil {
		t.Fatal(err)
	}
	if resp.Message.Content != "TRACE" {
		t.Fatalf("default call: content %q, want today's fallback TRACE", resp.Message.Content)
	}
}

// TestGatewayBodyIgnoresRowCallers: the /v1 gateway takes no stage from a
// row's callers — web-chat at low leaves the gateway's upstream body as it
// is without thinking.
func TestGatewayBodyIgnoresRowCallers(t *testing.T) {
	row := liveChatRow("http://spark:30000")
	spec := UpstreamSpec{Messages: json.RawMessage(`[{"role":"user","content":"hi"}]`), Role: "chat", MaxTokens: 512, ReasoningOff: true}
	want, err := BuildUpstreamBody(spec, &row)
	if err != nil {
		t.Fatal(err)
	}
	thinking := withThinking(row, qwen4Thinking(map[string]string{"web-chat": "low"}))
	got, err := BuildUpstreamBody(spec, &thinking)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("the gateway body moved:\n got %s\nwant %s", got, want)
	}
}

// TestStreamBodyThinking: the stream wire (web-chat) at a stage drops the
// reasoning-off object and lays the level over extra_body; without a stage
// it is today's body.
func TestStreamBodyThinking(t *testing.T) {
	row := withThinking(liveChatRow("http://spark:30000"), qwen4Thinking(map[string]string{"web-chat": "low"}))
	msgs := []ChatMsg{{Role: "user", Content: "hi"}}
	opts := Options{Temperature: 0.7, NumPredict: 2048, Caller: "web-chat"}
	before, err := buildStreamBody("m", msgs, nil, Options{Temperature: 0.7, NumPredict: 2048}, row.ExtraBody)
	if err != nil {
		t.Fatal(err)
	}
	plain := opts
	live := liveChatRow("x")
	plain.ApplyThinking(live.ModelFor("chat"))
	same, err := buildStreamBody("m", msgs, nil, plain, row.ExtraBody)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(same, before) {
		t.Fatalf("a row without thinking moved the stream body:\n got %s\nwant %s", same, before)
	}
	opts.ApplyThinking(row.ModelFor("chat"))
	if !opts.ThinkingOn() {
		t.Fatal("web-chat at low does not think")
	}
	body, err := buildStreamBody("m", msgs, nil, opts, row.ExtraBody)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(body, &m); err != nil {
		t.Fatal(err)
	}
	if _, ok := m["reasoning"]; ok {
		t.Errorf("thinking stream body sends reasoning = %v", m["reasoning"])
	}
	if ctk, _ := m["chat_template_kwargs"].(map[string]any); len(ctk) != 1 || ctk["reasoning_effort"] != "low" {
		t.Errorf("chat_template_kwargs = %v, want only reasoning_effort low", m["chat_template_kwargs"])
	}
	if ctk := row.ExtraBody["chat_template_kwargs"].(map[string]any); ctk["enable_thinking"] != false || len(row.ExtraBody) != 1 {
		t.Fatalf("the row's extra_body was written: %v", row.ExtraBody)
	}
	off := opts
	off.ThinkingOff(row.ModelFor("chat"))
	body, err = buildStreamBody("m", msgs, nil, off, row.ExtraBody)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(body, []byte(`"enable_thinking":false`)) || !bytes.Contains(body, []byte(`"reasoning":{"enabled":false,"exclude":true}`)) {
		t.Fatalf("rerun without thinking: %s", body)
	}
}

// TestStageNeedsTheRowsOffLevel: a row written past the validation (psql)
// whose levels think but name no off has no way to turn the thinking off
// again — the web chat's rerun would send the reasoning-off object alone,
// which SGLang ignores, and think once more. Such a row gives no caller a
// stage that thinks: the call keeps the row's default byte for byte.
func TestStageNeedsTheRowsOffLevel(t *testing.T) {
	spec := backends.ModelSpec{Model: "Qwen4", Params: map[string]any{"think": false}, Thinking: &backends.ThinkingSpec{
		Levels:  map[string]map[string]any{"low": {"chat_template_kwargs": map[string]any{"reasoning_effort": "low"}}},
		Callers: map[string]string{"web-chat": "low"},
	}}
	msgs := []ChatMsg{{Role: "user", Content: "q"}}
	before, err := buildStreamBody("Qwen4", msgs, nil, Options{Temperature: 0.7, NumPredict: 2048}, nil)
	if err != nil {
		t.Fatal(err)
	}
	o := Options{Temperature: 0.7, NumPredict: 2048, Caller: "web-chat"}
	o.ApplyThinking(spec)
	if o.ThinkingOn() {
		t.Fatal("a row without an off level gives web-chat a stage that thinks")
	}
	body, err := buildStreamBody("Qwen4", msgs, nil, o, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(body, before) {
		t.Fatalf("the call moved off the row's default:\n got %s\nwant %s", body, before)
	}
}

// TestStreamThinkingTraceIsNoAnswer: under both field names a reasoning
// trace never becomes the stream's answer when the call thinks; at the row's
// default the reasoning field keeps today's fallback and reasoning_content
// stays unread, as before.
func TestStreamThinkingTraceIsNoAnswer(t *testing.T) {
	frame := func(delta string) string {
		return `data: {"choices":[{"index":0,"delta":` + delta + `,"finish_reason":null}]}` + "\n\n"
	}
	tail := `data: {"choices":[{"index":0,"delta":{},"finish_reason":"length"}]}` + "\n\n" +
		`data: {"choices":[],"usage":{"prompt_tokens":5,"completion_tokens":2048}}` + "\n\ndata: [DONE]\n\n"
	for _, tc := range []struct {
		name     string
		field    string
		thinking bool
		want     string
	}{
		{"reasoning_content, thinking", "reasoning_content", true, ""},
		{"reasoning, thinking", "reasoning", true, ""},
		{"reasoning, default: today's fallback", "reasoning", false, "TRACE more"},
		{"reasoning_content, default: unread as today", "reasoning_content", false, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stream := frame(`{"role":"assistant","`+tc.field+`":"TRACE"}`) + frame(`{"`+tc.field+`":" more"}`) + tail
			var deltas []string
			res, err := parseSSEStream(strings.NewReader(stream), func(ev StreamEvent) error {
				if ev.ContentDelta != "" {
					deltas = append(deltas, ev.ContentDelta)
				}
				return nil
			}, tc.thinking)
			if err != nil {
				t.Fatal(err)
			}
			if res.Content != tc.want || len(deltas) != 0 || res.FinishReason != "length" {
				t.Fatalf("content %q deltas %v finish %q, want %q, none, length", res.Content, deltas, res.FinishReason, tc.want)
			}
		})
	}
}

// TestRowReasoningDoesNotOverruleTheStage: a reasoning object in the row's
// extra_body does not overrule a caller's stage on the internal wire — low
// drops it, off writes the reasoning-off object.
func TestRowReasoningDoesNotOverruleTheStage(t *testing.T) {
	cap := newThinkingCapture(t, plainAnswer)
	row := withThinking(liveChatRow(cap.srv.URL), qwen4Thinking(map[string]string{"query-translate": "low", "query-temporal": "off"}))
	row.ExtraBody = map[string]any{"chat_template_kwargs": map[string]any{"enable_thinking": false}, "reasoning": map[string]any{"enabled": true}}
	var m map[string]any
	if err := json.Unmarshal(chainBody(t, row, cap, "query-translate", backends.RoleTranslate, TranslateOptions(0), ""), &m); err != nil {
		t.Fatal(err)
	}
	if _, ok := m["reasoning"]; ok {
		t.Errorf("low: reasoning = %v, want none", m["reasoning"])
	}
	m = nil
	if err := json.Unmarshal(chainBody(t, row, cap, "query-temporal", backends.RoleTranslate, TranslateOptions(0), ""), &m); err != nil {
		t.Fatal(err)
	}
	if r, _ := m["reasoning"].(map[string]any); r["enabled"] != false || r["exclude"] != true {
		t.Errorf("off: reasoning = %v, want the reasoning-off object", m["reasoning"])
	}
	m = nil
	if err := json.Unmarshal(chainBody(t, row, cap, "query-synthesize", backends.RoleSynthesis, SynthesisOptions(0), ""), &m); err != nil {
		t.Fatal(err)
	}
	if r, _ := m["reasoning"].(map[string]any); r["enabled"] != true {
		t.Errorf("a caller without a stage: reasoning = %v, want the row's object as before", m["reasoning"])
	}
}

// TestRowParamsReasoningDoesNotOverruleTheStage: the same for a reasoning
// object among the row's params (model_map params without an Options field,
// merged into the internal openai body): with a stage it does not reach the
// wire — off writes the reasoning-off object, low writes none —, and a
// caller without a stage keeps it as before.
func TestRowParamsReasoningDoesNotOverruleTheStage(t *testing.T) {
	cap := newThinkingCapture(t, plainAnswer)
	base := withThinking(liveChatRow(cap.srv.URL), qwen4Thinking(map[string]string{"query-translate": "low", "query-temporal": "off"}))
	withParams := func(reasoning map[string]any) backends.Backend {
		row := base
		row.ModelMap = map[string]backends.ModelSpec{}
		for k, v := range base.ModelMap {
			v.Params = map[string]any{"think": false, "reasoning": reasoning}
			row.ModelMap[k] = v
		}
		return row
	}
	body := func(row backends.Backend, caller, role string, opts Options) map[string]any {
		var m map[string]any
		if err := json.Unmarshal(chainBody(t, row, cap, caller, role, opts, ""), &m); err != nil {
			t.Fatal(err)
		}
		return m
	}
	m := body(withParams(map[string]any{"enabled": true}), "query-temporal", backends.RoleTranslate, TranslateOptions(0))
	if r, _ := m["reasoning"].(map[string]any); r["enabled"] != false || r["exclude"] != true {
		t.Errorf("off with params.reasoning enabled: reasoning = %v, want the reasoning-off object", m["reasoning"])
	}
	m = body(withParams(map[string]any{"enabled": false}), "query-translate", backends.RoleTranslate, TranslateOptions(0))
	if _, ok := m["reasoning"]; ok {
		t.Errorf("low with params.reasoning disabled: reasoning = %v, want none", m["reasoning"])
	}
	m = body(withParams(map[string]any{"enabled": true}), "query-synthesize", backends.RoleSynthesis, SynthesisOptions(0))
	if r, _ := m["reasoning"].(map[string]any); r["enabled"] != true {
		t.Errorf("a caller without a stage: reasoning = %v, want the row's params object as before", m["reasoning"])
	}
}
