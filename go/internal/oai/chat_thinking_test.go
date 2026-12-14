package oai_test

// The consumer's thinking request on /v1/chat/completions (thinking.go):
// the forms a client sends, their translation per row (model_map thinking
// levels — a Qwen4 row on SGLang/vLLM and a Qwen3.8 row), the answer's
// reasoning view (stripped, or under both names), the usage's reasoning
// tokens, a row that cannot think, a reasoning-off alias, tool calls and a
// cut in the thinking — non-streamed and streamed.

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/backends"
)

func ctkLevel(v map[string]any) map[string]any { return map[string]any{"chat_template_kwargs": v} }

// qwen4Levels: the Qwen4 chat template knows off, low, high and xhigh;
// enable_thinking false next to an effort is a template error, so every
// level replaces chat_template_kwargs as a whole.
func qwen4Levels() *backends.ThinkingSpec {
	return &backends.ThinkingSpec{Levels: map[string]map[string]any{
		"off":   ctkLevel(map[string]any{"enable_thinking": false}),
		"on":    ctkLevel(map[string]any{"enable_thinking": true}),
		"low":   ctkLevel(map[string]any{"reasoning_effort": "low"}),
		"high":  ctkLevel(map[string]any{"reasoning_effort": "high"}),
		"xhigh": ctkLevel(map[string]any{"reasoning_effort": "xhigh"}),
	}}
}

// qwen38Levels: Qwen3.8 thinks with enable_thinking true and takes the
// effort on the top level of the body (the comparison runs of 2026-12-11).
func qwen38Levels() *backends.ThinkingSpec {
	on := func(effort string) map[string]any {
		l := ctkLevel(map[string]any{"enable_thinking": true})
		if effort != "" {
			l["reasoning_effort"] = effort
		}
		return l
	}
	return &backends.ThinkingSpec{Levels: map[string]map[string]any{
		"off": ctkLevel(map[string]any{"enable_thinking": false}), "on": on(""),
		"low": on("low"), "medium": on("medium"), "high": on("high"),
	}}
}

// thinkRow is the live chat row's default (think false, enable_thinking
// false in extra_body) with spec as its thinking.
func thinkRow(u *upstream, spec *backends.ThinkingSpec) backends.Backend {
	b := u.row("spark", backends.TrustFull, 10)
	b.ModelMap = map[string]backends.ModelSpec{"default": {Model: "MODEL-CANARY", Params: map[string]any{"think": false}, Thinking: spec}}
	b.ExtraBody = map[string]any{"chat_template_kwargs": map[string]any{"enable_thinking": false}}
	return b
}

// answerThinking is an SGLang answer that thought: the trace in
// reasoning_content, its count in usage.reasoning_tokens (SGLang's place).
const answerThinking = `{"id":"x","object":"chat.completion","created":1,"model":"MODEL-CANARY",` +
	`"choices":[{"index":0,"message":{"role":"assistant","content":"hello","reasoning_content":"THINK","tool_calls":null},"logprobs":null,"finish_reason":"stop"}],` +
	`"usage":{"prompt_tokens":11,"total_tokens":58,"completion_tokens":47,"prompt_tokens_details":null,"reasoning_tokens":42}}`

// served posts body and decodes a 200 answer.
func served(t *testing.T, rig *chatRig, body string) (map[string]any, http.Header) {
	t.Helper()
	a := rig.post(t, body)
	if a.status != http.StatusOK {
		t.Fatalf("status %d, want 200: %s", a.status, a.body)
	}
	var m map[string]any
	if err := json.Unmarshal(a.body, &m); err != nil {
		t.Fatal(err)
	}
	return m, a.header
}

func message(t *testing.T, ans map[string]any) map[string]any {
	t.Helper()
	ch, _ := ans["choices"].([]any)
	if len(ch) != 1 {
		t.Fatalf("choices %v", ans["choices"])
	}
	m, _ := ch[0].(map[string]any)["message"].(map[string]any)
	return m
}

func ctkOf(body map[string]any) map[string]any {
	m, _ := body["chat_template_kwargs"].(map[string]any)
	return m
}

func reasoningTokensOf(ans map[string]any) any {
	u, _ := ans["usage"].(map[string]any)
	d, _ := u["completion_tokens_details"].(map[string]any)
	return d["reasoning_tokens"]
}

// TestThinkingNoRequestIsTodaysWire: a request without a thinking key gets
// the upstream body a row without thinking levels gets, byte for byte
// (enable_thinking false from extra_body, the reasoning-off object), and an
// answer without its trace.
func TestThinkingNoRequestIsTodaysWire(t *testing.T) {
	u := newUpstream(t, answerThinking)
	plain := thinkRow(u, nil)
	rig := newChatRig(t, []backends.Backend{plain}, 4, 1)
	ans, hdr := served(t, rig, chatBody("chat"))
	want := u.raws[len(u.raws)-1]
	rig2 := newChatRig(t, []backends.Backend{thinkRow(u, qwen4Levels())}, 4, 1)
	ans2, hdr2 := served(t, rig2, chatBody("chat"))
	if got := u.raws[len(u.raws)-1]; string(got) != string(want) {
		t.Fatalf("the upstream body moved with thinking levels on the row:\n got %s\nwant %s", got, want)
	}
	if ctk := ctkOf(u.lastBody(t)); len(ctk) != 1 || ctk["enable_thinking"] != false {
		t.Fatalf("chat_template_kwargs = %v", ctk)
	}
	if r, _ := u.lastBody(t)["reasoning"].(map[string]any); r["enabled"] != false || r["exclude"] != true {
		t.Fatalf("reasoning = %v, want the reasoning-off object", u.lastBody(t)["reasoning"])
	}
	for _, a := range []map[string]any{ans, ans2} {
		m := message(t, a)
		if _, ok := m["reasoning_content"]; ok || m["content"] != "hello" {
			t.Fatalf("message %v, want the content without a trace", m)
		}
		// The usage as before: SGLang's usage.reasoning_tokens is not
		// written into completion_tokens_details without a request to think.
		if u, _ := a["usage"].(map[string]any); u["completion_tokens_details"] != nil || u["completion_tokens"] != float64(47) {
			t.Fatalf("usage %v, want it as before (no completion_tokens_details)", a["usage"])
		}
	}
	if hdr.Get("X-Ctx-Ignored-Params") != "" || hdr2.Get("X-Ctx-Ignored-Params") != "" {
		t.Fatal("ignored params on a request without any")
	}
}

// TestThinkingTranslatesPerRow: the same consumer form reaches a Qwen4 row
// and a Qwen3.8 row each in its own wire; the reasoning-off object stays
// off; the answer carries the trace under both names and the reasoning
// tokens where clients read them.
func TestThinkingTranslatesPerRow(t *testing.T) {
	for _, tc := range []struct {
		name, form string
		spec       *backends.ThinkingSpec
		ctk        map[string]any
		effort     any // top-level reasoning_effort upstream (nil: none)
	}{
		{"qwen4 reasoning_effort", `"reasoning_effort":"low"`, qwen4Levels(), map[string]any{"reasoning_effort": "low"}, nil},
		{"qwen4 reasoning.effort", `"reasoning":{"effort":"xhigh"}`, qwen4Levels(), map[string]any{"reasoning_effort": "xhigh"}, nil},
		{"qwen4 medium: the nearer lower level", `"reasoning_effort":"medium"`, qwen4Levels(), map[string]any{"reasoning_effort": "low"}, nil},
		{"qwen4 minimal: low", `"reasoning_effort":"minimal"`, qwen4Levels(), map[string]any{"reasoning_effort": "low"}, nil},
		{"qwen4 enabled: on", `"reasoning":{"enabled":true}`, qwen4Levels(), map[string]any{"enable_thinking": true}, nil},
		{"qwen4 template effort", `"chat_template_kwargs":{"reasoning_effort":"high"}`, qwen4Levels(), map[string]any{"reasoning_effort": "high"}, nil},
		{"qwen4 max_tokens: on", `"reasoning":{"max_tokens":2000}`, qwen4Levels(), map[string]any{"enable_thinking": true}, nil},
		{"qwen38 reasoning_effort", `"reasoning_effort":"low"`, qwen38Levels(), map[string]any{"enable_thinking": true}, "low"},
		{"qwen38 enable_thinking", `"chat_template_kwargs":{"enable_thinking":true}`, qwen38Levels(), map[string]any{"enable_thinking": true}, nil},
		{"qwen38 xhigh: high", `"reasoning_effort":"xhigh"`, qwen38Levels(), map[string]any{"enable_thinking": true}, "high"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			u := newUpstream(t, answerThinking)
			rig := newChatRig(t, []backends.Backend{thinkRow(u, tc.spec)}, 4, 1)
			ans, hdr := served(t, rig, chatBody("chat", tc.form))
			up := u.lastBody(t)
			if ctk := ctkOf(up); len(ctk) != len(tc.ctk) || !mapsEqual(ctk, tc.ctk) {
				t.Errorf("chat_template_kwargs = %v, want %v", ctk, tc.ctk)
			}
			if up["reasoning_effort"] != tc.effort {
				t.Errorf("top-level reasoning_effort = %v, want %v", up["reasoning_effort"], tc.effort)
			}
			if _, ok := up["reasoning"]; ok {
				t.Errorf("a request to think still sends reasoning = %v", up["reasoning"])
			}
			m := message(t, ans)
			if m["content"] != "hello" || m["reasoning_content"] != "THINK" || m["reasoning"] != "THINK" {
				t.Errorf("message %v, want content hello and the trace under both names", m)
			}
			if reasoningTokensOf(ans) != float64(42) {
				t.Errorf("usage %v, want completion_tokens_details.reasoning_tokens 42", ans["usage"])
			}
			wantIgnored := ""
			if strings.Contains(tc.form, "max_tokens") {
				wantIgnored = "reasoning.max_tokens"
			}
			if got := hdr.Get("X-Ctx-Ignored-Params"); got != wantIgnored {
				t.Errorf("X-Ctx-Ignored-Params = %q, want %q", got, wantIgnored)
			}
		})
	}
}

func mapsEqual(a, b map[string]any) bool {
	ja, _ := json.Marshal(a)
	jb, _ := json.Marshal(b)
	return string(ja) == string(jb)
}

// TestThinkingOffAndExclude: a request for off writes the row's off level
// and the reasoning-off object; exclude thinks but answers without the
// trace — the reasoning tokens stay in the usage.
func TestThinkingOffAndExclude(t *testing.T) {
	u := newUpstream(t, answerThinking)
	rig := newChatRig(t, []backends.Backend{thinkRow(u, qwen4Levels())}, 4, 1)
	for _, form := range []string{`"reasoning":{"enabled":false}`, `"reasoning_effort":"none"`, `"chat_template_kwargs":{"enable_thinking":false}`, `"chat_template_kwargs":{"reasoning_effort":"off"}`} {
		ans, hdr := served(t, rig, chatBody("chat", form))
		up := u.lastBody(t)
		if ctk := ctkOf(up); len(ctk) != 1 || ctk["enable_thinking"] != false {
			t.Errorf("%s: chat_template_kwargs = %v, want the off level", form, ctk)
		}
		if r, _ := up["reasoning"].(map[string]any); r["enabled"] != false {
			t.Errorf("%s: reasoning = %v, want the reasoning-off object", form, up["reasoning"])
		}
		if _, ok := message(t, ans)["reasoning_content"]; ok {
			t.Errorf("%s: the trace reached the client", form)
		}
		if hdr.Get("X-Ctx-Ignored-Params") != "" {
			t.Errorf("%s: ignored %q", form, hdr.Get("X-Ctx-Ignored-Params"))
		}
	}
	ans, _ := served(t, rig, chatBody("chat", `"reasoning":{"effort":"low","exclude":true}`))
	if ctk := ctkOf(u.lastBody(t)); ctk["reasoning_effort"] != "low" {
		t.Errorf("exclude: chat_template_kwargs = %v, want the low level (it still thinks)", ctk)
	}
	m := message(t, ans)
	if _, ok := m["reasoning_content"]; ok || m["reasoning"] != nil || m["content"] != "hello" {
		t.Errorf("exclude: message %v, want the content alone", m)
	}
	if reasoningTokensOf(ans) != float64(42) {
		t.Errorf("exclude: usage %v, want the reasoning tokens counted", ans["usage"])
	}
}

// TestThinkingRefusals: a row that cannot think refuses a request to think
// before any backend is contacted (400 at the param that asked) and serves
// a request for off; contradicting keys are a 400 naming both.
func TestThinkingRefusals(t *testing.T) {
	u := newUpstream(t, answerSGLang)
	rig := newChatRig(t, []backends.Backend{thinkRow(u, nil)}, 4, 1)
	for _, tc := range []struct {
		form, param, msg string
	}{
		{`"reasoning_effort":"low"`, "reasoning_effort", "does not support reasoning"},
		{`"reasoning":{"enabled":true}`, "reasoning.enabled", "does not support reasoning"},
		{`"chat_template_kwargs":{"enable_thinking":true}`, "chat_template_kwargs.enable_thinking", "does not support reasoning"},
		{`"chat_template_kwargs":{"enable_thinking":false},"reasoning_effort":"low"`, "reasoning_effort", "conflicts with chat_template_kwargs.enable_thinking"},
		{`"reasoning":{"effort":"low","enabled":false}`, "reasoning.enabled", "conflicts with reasoning.effort"},
		{`"reasoning":{"effort":"high"},"reasoning_effort":"low"`, "reasoning_effort", "conflicts with reasoning.effort"},
		{`"reasoning_effort":"max"`, "reasoning_effort", "must be one of none, minimal, low, medium, high, xhigh"},
		{`"reasoning":{"Effort":"low"}`, "reasoning.Effort", "Unrecognized"},
		{`"chat_template_kwargs":"x"`, "chat_template_kwargs", "expected an object"},
	} {
		before := u.hits.Load()
		a := rig.post(t, chatBody("chat", tc.form))
		var e struct {
			Error struct{ Code, Param, Message string } `json:"error"`
		}
		_ = json.Unmarshal(a.body, &e)
		if a.status != http.StatusBadRequest || e.Error.Param != tc.param || !strings.Contains(e.Error.Message, tc.msg) {
			t.Errorf("%s: %d %s %q %q, want 400 at %s (%s)", tc.form, a.status, e.Error.Code, e.Error.Param, e.Error.Message, tc.param, tc.msg)
		}
		if u.hits.Load() != before {
			t.Errorf("%s: the backend was contacted", tc.form)
		}
	}
	served(t, rig, chatBody("chat", `"reasoning":{"enabled":false,"exclude":true}`)) // a request for off: 200 on a row that cannot think
}

// TestThinkingOnAReasoningOffAlias: an alias whose policy pins reasoning off
// ignores the request — its keys named in X-Ctx-Ignored-Params, the row's
// default upstream, no trace — and refuses nothing.
func TestThinkingOnAReasoningOffAlias(t *testing.T) {
	u := newUpstream(t, answerThinking)
	rig := newChatRig(t, []backends.Backend{thinkRow(u, qwen4Levels())}, 4, 1)
	rig.reg.reload(t, append(chatAliases(), chatAlias{"00000000-0000-4000-8000-0000000c4a7f", backends.GlobalScope, "pinned", "chat", "chat", backends.SensCredentials, `{"reasoning":"off"}`, true}))
	ans, hdr := served(t, rig, chatBody("pinned", `"reasoning_effort":"low"`, `"reasoning":{"exclude":false}`))
	if got := hdr.Get("X-Ctx-Ignored-Params"); got != "reasoning, reasoning_effort" {
		t.Errorf("X-Ctx-Ignored-Params = %q, want reasoning, reasoning_effort", got)
	}
	up := u.lastBody(t)
	if ctk := ctkOf(up); ctk["enable_thinking"] != false || len(ctk) != 1 {
		t.Errorf("chat_template_kwargs = %v, want the row's default", ctk)
	}
	if r, _ := up["reasoning"].(map[string]any); r["enabled"] != false {
		t.Errorf("reasoning = %v, want the reasoning-off object", up["reasoning"])
	}
	if _, ok := message(t, ans)["reasoning_content"]; ok {
		t.Error("the trace reached the client of a reasoning-off alias")
	}
}

// TestThinkingAnswerForms: a tool call with thinking keeps its tool call
// and gets its trace under both names; a cut in the thinking answers with
// the engine's empty content, finish_reason length and the trace — never
// the trace as the content; vLLM's reasoning field and OpenRouter's
// reasoning_details come out in the same form.
func TestThinkingAnswerForms(t *testing.T) {
	for _, tc := range []struct {
		name, answer, finish string
		content              any
		tools                bool
	}{
		{"tool call", `{"choices":[{"index":0,"message":{"role":"assistant","content":"","reasoning_content":"THINK",` +
			`"tool_calls":[{"id":"call_1","type":"function","function":{"name":"get_weather","arguments":"{\"city\":\"Berlin\"}"}}]},"finish_reason":"tool_calls"}],` +
			`"usage":{"prompt_tokens":11,"completion_tokens":30,"reasoning_tokens":12}}`, "tool_calls", "", true},
		{"cut in the thinking", `{"choices":[{"index":0,"message":{"role":"assistant","content":null,"reasoning_content":"THINK"},"finish_reason":"length"}],` +
			`"usage":{"prompt_tokens":11,"completion_tokens":64,"reasoning_tokens":64}}`, "length", nil, false},
		{"vllm reasoning field", `{"choices":[{"index":0,"message":{"role":"assistant","content":"hello","reasoning":"THINK"},"finish_reason":"stop"}],` +
			`"usage":{"prompt_tokens":11,"completion_tokens":30,"completion_tokens_details":{"reasoning_tokens":7}}}`, "stop", "hello", false},
		{"openrouter details", `{"choices":[{"index":0,"message":{"role":"assistant","content":"hello","reasoning":"THINK","reasoning_details":[{"type":"reasoning.text","text":"THINK"}]},"finish_reason":"stop"}],` +
			`"usage":{"prompt_tokens":11,"completion_tokens":30}}`, "stop", "hello", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			u := newUpstream(t, tc.answer)
			rig := newChatRig(t, []backends.Backend{thinkRow(u, qwen4Levels())}, 4, 1)
			ans, _ := served(t, rig, chatBody("chat", `"reasoning_effort":"low"`))
			m := message(t, ans)
			if m["content"] != tc.content || m["reasoning_content"] != "THINK" || m["reasoning"] != "THINK" {
				t.Errorf("message %v, want content %v and the trace under both names", m, tc.content)
			}
			if _, ok := m["reasoning_details"]; ok {
				t.Error("reasoning_details reached the client")
			}
			if fin := ans["choices"].([]any)[0].(map[string]any)["finish_reason"]; fin != tc.finish {
				t.Errorf("finish_reason %v, want %s", fin, tc.finish)
			}
			if tcs, _ := m["tool_calls"].([]any); tc.tools != (len(tcs) == 1) {
				t.Errorf("tool_calls %v", m["tool_calls"])
			}
		})
	}
}

// TestThinkingStream: the trace's deltas reach a client that asked to think
// under both names, the content's as they are, the usage chunk with the
// reasoning tokens; with exclude no reasoning delta reaches it and the
// role still does.
func TestThinkingStream(t *testing.T) {
	chunk := func(delta, finish string) string {
		return `{"id":"x","object":"chat.completion.chunk","created":1,"model":"MODEL-CANARY","choices":[{"index":0,"delta":` + delta +
			`,"logprobs":null,"finish_reason":` + finish + `}]}`
	}
	steps := []sseStep{
		{data: chunk(`{"role":"assistant","content":null,"reasoning_content":"TH","tool_calls":null}`, "null")},
		{data: chunk(`{"role":null,"content":null,"reasoning_content":"INK","tool_calls":null}`, "null")},
		{data: chunk(`{"role":null,"content":"hello","reasoning_content":null,"tool_calls":null}`, "null")},
		{data: chunk(`{"role":null,"content":null,"reasoning_content":null,"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"get_weather","arguments":"{}"}}]}`, "null")},
		{data: chunk(`{}`, `"tool_calls"`)},
		{data: `{"id":"x","object":"chat.completion.chunk","created":1,"model":"MODEL-CANARY","choices":[],"usage":{"prompt_tokens":11,"completion_tokens":20,"reasoning_tokens":2}}`},
		{data: "[DONE]"},
	}
	for _, tc := range []struct {
		name, form string
		trace      bool
	}{
		{"thinking", `"reasoning_effort":"low"`, true},
		{"exclude", `"reasoning":{"effort":"low","exclude":true}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			u := newUpstream(t, answerSGLang)
			u.setRespond(sseRespond(steps, nil, nil))
			rig := newChatRig(t, []backends.Backend{thinkRow(u, qwen4Levels())}, 4, 1, withStreamSettings)
			srv := serveHTTP(t, rig.router)
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			a := postStream(ctx, t, srv, streamBody("chat", tc.form, `"stream_options":{"include_usage":true}`))
			if a.status != http.StatusOK {
				t.Fatalf("status %d", a.status)
			}
			if ctk := ctkOf(u.lastBody(t)); ctk["reasoning_effort"] != "low" {
				t.Fatalf("upstream chat_template_kwargs = %v", ctk)
			}
			var trace, content strings.Builder
			var role, tool bool
			var usage map[string]any
			for _, c := range a.chunks() {
				var m struct {
					Choices []struct {
						Delta map[string]any `json:"delta"`
					} `json:"choices"`
					Usage map[string]any `json:"usage"`
				}
				if err := json.Unmarshal([]byte(c), &m); err != nil {
					t.Fatalf("chunk %s: %v", c, err)
				}
				if m.Usage != nil {
					usage = m.Usage
				}
				for _, ch := range m.Choices {
					d := ch.Delta
					if rc, ok := d["reasoning_content"].(string); ok {
						if d["reasoning"] != rc {
							t.Errorf("delta %v: the trace not under both names", d)
						}
						trace.WriteString(rc)
					}
					if s, ok := d["content"].(string); ok {
						content.WriteString(s)
					}
					role = role || d["role"] == "assistant"
					tool = tool || d["tool_calls"] != nil
				}
			}
			if wantTrace := map[bool]string{true: "THINK", false: ""}[tc.trace]; trace.String() != wantTrace {
				t.Errorf("trace %q, want %q", trace.String(), wantTrace)
			}
			if content.String() != "hello" || !role || !tool {
				t.Errorf("content %q role %v tool %v", content.String(), role, tool)
			}
			if d, _ := usage["completion_tokens_details"].(map[string]any); d["reasoning_tokens"] != float64(2) {
				t.Errorf("usage %v, want completion_tokens_details.reasoning_tokens 2", usage)
			}
		})
	}
}

// TestThinkingTokensAreCompletionTokens: the reasoning tokens are part of the
// engine's completion_tokens, and that is what the request's usage row (the
// meter's settle reads the same counts) books.
func TestThinkingTokensAreCompletionTokens(t *testing.T) {
	u := newUpstream(t, answerThinking)
	rig := newChatRig(t, []backends.Backend{thinkRow(u, qwen4Levels())}, 4, 1)
	served(t, rig, chatBody("chat", `"reasoning_effort":"low"`))
	rows := rig.rows.all()
	if len(rows) != 1 || rows[0].Telemetry.CompletionTokens != 47 || rows[0].Telemetry.PromptTokens != 11 || rows[0].Gateway.Usage != "backend" {
		t.Fatalf("rows %+v, want one row booking 47 completion tokens (42 of them reasoning) from the backend's usage", rows)
	}
}

// TestThinkingRowReasoningDoesNotOverrule: a reasoning object a row carries
// (extra_body, OpenRouter's form) does not overrule the consumer's stage —
// off writes the reasoning-off object, a request to think drops it — unless
// the stage's own level sets reasoning.
func TestThinkingRowReasoningDoesNotOverrule(t *testing.T) {
	u := newUpstream(t, answerThinking)
	row := thinkRow(u, qwen4Levels())
	row.ExtraBody = map[string]any{"chat_template_kwargs": map[string]any{"enable_thinking": false}, "reasoning": map[string]any{"enabled": true}}
	rig := newChatRig(t, []backends.Backend{row}, 4, 1)
	served(t, rig, chatBody("chat", `"reasoning_effort":"none"`))
	if r, _ := u.lastBody(t)["reasoning"].(map[string]any); r["enabled"] != false || r["exclude"] != true {
		t.Errorf("off: reasoning = %v, want the reasoning-off object over the row's", u.lastBody(t)["reasoning"])
	}
	served(t, rig, chatBody("chat", `"reasoning_effort":"low"`))
	if _, ok := u.lastBody(t)["reasoning"]; ok {
		t.Errorf("low: reasoning = %v, want none (the row's object does not overrule the stage)", u.lastBody(t)["reasoning"])
	}
	own := qwen4Levels()
	own.Levels["low"] = map[string]any{"reasoning": map[string]any{"effort": "low"}}
	row.ModelMap = map[string]backends.ModelSpec{"default": {Model: "MODEL-CANARY", Params: map[string]any{"think": false}, Thinking: own}}
	rig2 := newChatRig(t, []backends.Backend{row}, 4, 1)
	served(t, rig2, chatBody("chat", `"reasoning_effort":"low"`))
	if r, _ := u.lastBody(t)["reasoning"].(map[string]any); r["effort"] != "low" || len(r) != 1 {
		t.Errorf("a level with its own reasoning: reasoning = %v, want the level's", u.lastBody(t)["reasoning"])
	}
}
