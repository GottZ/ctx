package oai

import (
	"slices"
	"strings"
	"testing"

	"github.com/GottZ/ctx/internal/modelalias"
)

// TestThinkingRequestTable pins the resolution of the consumer's thinking
// keys by hand-written expectations — independent of both the parse and its
// oracle (parse_oracle_test.go), which share the rules: the stage, exclude,
// the deciding param and the ignored names, or the refusal.
func TestThinkingRequestTable(t *testing.T) {
	l := policyLimits{toolsMaxCount: 64, toolsMaxBytes: 256 << 10, responseFormatMaxBytes: 64 << 10, logitBiasMaxEntries: 64, stopMaxEntries: 4, visionMaxBytes: 4 << 20}
	for _, tc := range []struct {
		extra, want string // want: "stage|exclude|from|ignored" or "!code|param|message part"
	}{
		{``, `|false||`},
		{`"reasoning_effort":"low"`, `low|false|reasoning_effort|`},
		{`"reasoning_effort":"none"`, `off|false|reasoning_effort|`},
		{`"reasoning_effort":"xhigh"`, `xhigh|false|reasoning_effort|`},
		{`"reasoning":{"enabled":true}`, `on|false|reasoning.enabled|`},
		{`"reasoning":{"max_tokens":100}`, `on|false|reasoning.max_tokens|reasoning.max_tokens`},
		{`"reasoning":{"exclude":true}`, `|true||`},
		{`"reasoning":{"enabled":null,"effort":null,"summary":"auto"}`, `|false||`},
		{`"reasoning":{"enabled":true},"reasoning_effort":"high"`, `high|false|reasoning.enabled|`},
		{`"reasoning_effort":"medium","chat_template_kwargs":{"reasoning_effort":"medium"}`, `medium|false|chat_template_kwargs.reasoning_effort|`},
		{`"chat_template_kwargs":{"enable_thinking":false,"x":1}`, `off|false|chat_template_kwargs.enable_thinking|chat_template_kwargs`},
		{`"chat_template_kwargs":{"reasoning_effort":"off"}`, `off|false|chat_template_kwargs.reasoning_effort|`},
		{`"chat_template_kwargs":{}`, `|false||`},
		{`"chat_template_kwargs":null`, `|false||`},
		{`"chat_template_kwargs":{"enable_thinking":true},"reasoning_effort":"none"`, `!unsupported_value|reasoning_effort|conflicts with chat_template_kwargs.enable_thinking`},
		{`"reasoning":{"effort":"high"},"reasoning_effort":"low"`, `!unsupported_value|reasoning_effort|conflicts with reasoning.effort`},
		{`"reasoning":{"effort":"low","enabled":false}`, `!unsupported_value|reasoning.enabled|conflicts with reasoning.effort`},
		{`"reasoning":{"max_tokens":10,"enabled":false}`, `!unsupported_value|reasoning.max_tokens|conflicts with reasoning.enabled`},
		{`"reasoning_effort":"Low"`, `!unsupported_value|reasoning_effort|must be one of none, minimal, low, medium, high, xhigh`},
		{`"reasoning_effort":"off"`, `!unsupported_value|reasoning_effort|must be one of`},
		{`"reasoning_effort":true`, `!invalid_type|reasoning_effort|a string`},
		{`"reasoning":{"enabled":"yes"}`, `!invalid_type|reasoning.enabled|a boolean`},
		{`"reasoning":{"max_tokens":0}`, `!unsupported_value|reasoning.max_tokens|at least 1`},
		{`"reasoning":[]`, `!invalid_type|reasoning|an object`},
		{`"reasoning":{"effort":"low","effort":"low"}`, `!invalid_json|reasoning.effort|repeats`},
		{`"chat_template_kwargs":{"Reasoning_effort":"low"}`, `!unsupported_parameter|chat_template_kwargs.Reasoning_effort|Unrecognized`},
		{`"chat_template_kwargs":"x"`, `!invalid_type|chat_template_kwargs|an object`},
	} {
		body := `{"model":"chat","messages":[{"role":"user","content":"x"}]`
		if tc.extra != "" {
			body += "," + tc.extra
		}
		body += "}"
		req, perr := parseTopLevel([]byte(body))
		if perr == nil {
			perr = req.parsePolicy(l, nil)
		}
		if perr != nil {
			want := strings.SplitN(strings.TrimPrefix(tc.want, "!"), "|", 3)
			if !strings.HasPrefix(tc.want, "!") || perr.code != want[0] || perr.param != want[1] || !strings.Contains(perr.message, want[2]) {
				t.Errorf("%s: got !%s|%s|%s, want %s", tc.extra, perr.code, perr.param, perr.message, tc.want)
			}
			continue
		}
		th := req.thinking
		got := th.stage() + "|" + map[bool]string{true: "true", false: "false"}[th.exclude] + "|" + th.from + "|" + strings.Join(req.ignored, ",")
		if got != tc.want {
			t.Errorf("%s: got %s, want %s", tc.extra, got, tc.want)
		}
	}
}

// TestThinkingViewTable pins the reasoning view of each request form on the
// three alias policies.
func TestThinkingViewTable(t *testing.T) {
	alias := func(p string) modelalias.Alias {
		a := modelalias.Alias{Name: "chat"}
		if p != "" {
			a.Policy.Reasoning = modelalias.Opt[modelalias.Reasoning]{V: modelalias.Reasoning(p), Set: true}
		}
		return a
	}
	for _, tc := range []struct {
		req                     thinkingRequest
		unset, passthrough, off reasoningView
	}{
		{thinkingRequest{}, reasoningStrip, reasoningVerbatim, reasoningStrip},
		{thinkingRequest{decided: true, on: true}, reasoningNormal, reasoningNormal, reasoningStrip},
		{thinkingRequest{decided: true}, reasoningStrip, reasoningStrip, reasoningStrip},
		{thinkingRequest{decided: true, on: true, exclude: true}, reasoningExcluded, reasoningExcluded, reasoningStrip},
		{thinkingRequest{exclude: true}, reasoningStrip, reasoningStrip, reasoningStrip},
	} {
		for p, want := range map[string]reasoningView{"": tc.unset, "passthrough": tc.passthrough, "off": tc.off} {
			req := &chatRequest{thinking: tc.req}
			req.applyThinkingPolicy(reasoningPinnedOff(alias(p)))
			if got := req.thinking.view(alias(p)); got != want {
				t.Errorf("%+v on policy %q: view %d, want %d", tc.req, p, got, want)
			}
		}
	}
	if !slices.Equal(allViews[:], []reasoningView{reasoningVerbatim, reasoningStrip, reasoningNormal, reasoningExcluded}) {
		t.Fatal("allViews")
	}
	// Only a request to think gets the reasoning tokens in the usage; only
	// the trace-free views strip.
	for v, want := range map[reasoningView][2]bool{
		reasoningVerbatim: {false, false}, reasoningStrip: {false, true},
		reasoningNormal: {true, false}, reasoningExcluded: {true, true},
	} {
		if got := [2]bool{v.countsReasoning(), v.strips()}; got != want {
			t.Errorf("view %d: counts/strips %v, want %v", v, got, want)
		}
	}
}
