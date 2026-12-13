package backends

import (
	"slices"
	"strings"
	"testing"
)

// qwen4Levels are the levels of a Qwen4 row (chat template: off, low, high,
// xhigh; enable_thinking with an effort other than off is a template error,
// so every level replaces chat_template_kwargs as a whole).
func qwen4Levels() map[string]map[string]any {
	ctk := func(v map[string]any) map[string]any { return map[string]any{"chat_template_kwargs": v} }
	return map[string]map[string]any{
		"off":   ctk(map[string]any{"enable_thinking": false}),
		"on":    ctk(map[string]any{"enable_thinking": true}),
		"low":   ctk(map[string]any{"reasoning_effort": "low"}),
		"high":  ctk(map[string]any{"reasoning_effort": "high"}),
		"xhigh": ctk(map[string]any{"reasoning_effort": "xhigh"}),
	}
}

func TestThinkingSelect(t *testing.T) {
	levels := func(keys ...string) *ThinkingSpec {
		s := &ThinkingSpec{Levels: map[string]map[string]any{}}
		for _, k := range keys {
			s.Levels[k] = map[string]any{"k": k}
		}
		return s
	}
	for _, tc := range []struct {
		name  string
		spec  *ThinkingSpec
		stage string
		key   string
		ok    bool
	}{
		{"no spec: off is the row default", nil, "off", "", true},
		{"no spec: on is refused", nil, "on", "", false},
		{"no spec: an effort is refused", nil, "low", "", false},
		{"off level", levels("off", "on"), "off", "off", true},
		{"no off level: the row default", levels("on"), "off", "", true},
		{"on level", levels("on", "low"), "on", "on", true},
		{"on without its level: the effort nearest medium", levels("low", "high"), "on", "low", true},
		{"on without its level, high only", levels("off", "high"), "on", "high", true},
		{"an effort's own level", levels("on", "low", "high"), "high", "high", true},
		{"medium on qwen4: equal distance, the lower", levels("on", "low", "high", "xhigh"), "medium", "low", true},
		{"minimal on qwen4: low", levels("on", "low", "high", "xhigh"), "minimal", "low", true},
		{"xhigh without its level: high", levels("low", "high"), "xhigh", "high", true},
		{"an effort without effort levels: on", levels("off", "on"), "low", "on", true},
		{"off only: no thinking", levels("off"), "low", "", false},
		{"off only: on refused", levels("off"), "on", "", false},
		{"no stage", levels("on"), "max", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			key, ok := tc.spec.Select(tc.stage)
			if key != tc.key || ok != tc.ok {
				t.Fatalf("Select(%q) = %q %v, want %q %v", tc.stage, key, ok, tc.key, tc.ok)
			}
			if tc.stage == "on" && tc.spec.CanThink() != tc.ok {
				t.Fatalf("CanThink = %v, want %v", !tc.ok, tc.ok)
			}
		})
	}
}

func TestThinkingCallersAreSortedAndCloseTheSet(t *testing.T) {
	if !slices.IsSorted(ThinkingCallers) {
		t.Fatal("ThinkingCallers must be sorted (BinarySearch)")
	}
	for _, c := range []string{"web-chat", "query-translate", "query-synthesize", "dream-eval", "dream-daily-synthesis"} {
		if !ThinkingCaller(c) {
			t.Errorf("%s takes no stage", c)
		}
	}
	// Fixed at the row default: the gateway's consumer decides, the recording
	// translation is off; a dream decide call names no caller at all.
	for _, c := range []string{"gateway-chat", "recording-translate", ""} {
		if ThinkingCaller(c) {
			t.Errorf("%q must take no stage from a row", c)
		}
	}
}

func thinkingRow(spec *ThinkingSpec) *Backend {
	return &Backend{
		Name: "spark2-chat", Host: "http://10.13.37.30:8000", Protocol: ProtocolOpenAI, ProviderClass: ProviderLlamaCpp,
		Trust: TrustFull, Locality: LocalityLAN, Roles: []string{"chat"},
		ModelMap: map[string]ModelSpec{"default": {Model: "Qwen4-35B-A3B-Spark", Params: map[string]any{"think": false}, Thinking: spec}},
	}
}

func thinkingErrors(b *Backend) []string {
	var out []string
	for _, e := range validateThinking(b) {
		out = append(out, e.Field+": "+e.Message)
	}
	return out
}

func TestValidateThinking(t *testing.T) {
	if errs := thinkingErrors(thinkingRow(&ThinkingSpec{Levels: qwen4Levels(), Callers: map[string]string{"web-chat": "low"}})); len(errs) != 0 {
		t.Fatalf("the Qwen4 levels with web-chat low are refused: %v", errs)
	}
	if errs := thinkingErrors(thinkingRow(nil)); len(errs) != 0 {
		t.Fatalf("a row without thinking is refused: %v", errs)
	}
	for _, tc := range []struct {
		name string
		edit func(b *Backend)
		want string
	}{
		{"ollama wire", func(b *Backend) { b.Protocol = ProtocolOllama }, `need an openai-wire row`},
		{"anthropic wire", func(b *Backend) { b.Protocol = ProtocolAnthropic }, `need an openai-wire row`},
		{"unknown stage", func(b *Backend) { b.ModelMap["default"].Thinking.Levels["max"] = map[string]any{} }, `"max" is no stage`},
		{"null level", func(b *Backend) { b.ModelMap["default"].Thinking.Levels["low"] = nil }, `levels.low must be an object`},
		{"frame key", func(b *Backend) {
			b.ModelMap["default"].Thinking.Levels["low"] = map[string]any{"max_tokens": 64}
		}, `levels.low.max_tokens`},
		{"provider", func(b *Backend) {
			b.ModelMap["default"].Thinking.Levels["on"] = map[string]any{"provider": map[string]any{"zdr": false}}
		}, `levels.on.provider`},
		{"logprobs", func(b *Backend) {
			b.ModelMap["default"].Thinking.Levels["off"] = map[string]any{"logprobs": false}
		}, `levels.off.logprobs`},
		{"credential", func(b *Backend) {
			b.ModelMap["default"].Thinking.Levels["on"] = map[string]any{"x": map[string]any{"api_key": "k"}}
		}, `credential semantics`},
		{"credential in an array", func(b *Backend) {
			b.ModelMap["default"].Thinking.Levels["on"] = map[string]any{"x": []any{"ok", map[string]any{"api_key": "k"}}}
		}, `"x.[1].api_key" has credential semantics`},
		{"gateway caller", func(b *Backend) { b.ModelMap["default"].Thinking.Callers["gateway-chat"] = "low" }, `"gateway-chat" takes no stage`},
		{"recording caller", func(b *Backend) { b.ModelMap["default"].Thinking.Callers["recording-translate"] = "off" }, `"recording-translate" takes no stage`},
		{"caller stage", func(b *Backend) { b.ModelMap["default"].Thinking.Callers["web-chat"] = "max" }, `"max" is no stage`},
		{"unservable caller stage", func(b *Backend) {
			b.ModelMap["default"].Thinking.Levels = map[string]map[string]any{"off": {"chat_template_kwargs": map[string]any{"enable_thinking": false}}}
		}, `no level serves "low"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := thinkingRow(&ThinkingSpec{Levels: qwen4Levels(), Callers: map[string]string{"web-chat": "low"}})
			tc.edit(b)
			errs := thinkingErrors(b)
			if !slices.ContainsFunc(errs, func(e string) bool { return strings.Contains(e, tc.want) }) {
				t.Fatalf("errors %v lack %q", errs, tc.want)
			}
			// ValidateBackend runs the check (the create and update paths).
			if _, all := ValidateBackend(b); !slices.ContainsFunc(all, func(e FieldError) bool { return strings.Contains(e.Message, tc.want) }) {
				t.Fatalf("ValidateBackend misses %q: %v", tc.want, all)
			}
		})
	}
}

func TestParseModelMapKeepsThinking(t *testing.T) {
	mm, err := ParseModelMap([]byte(`{"default":{"model":"m","params":{"think":false},` +
		`"thinking":{"levels":{"off":{"chat_template_kwargs":{"enable_thinking":false}},"low":{"chat_template_kwargs":{"reasoning_effort":"low"}}},` +
		`"callers":{"web-chat":"low"}}}}`))
	if err != nil {
		t.Fatal(err)
	}
	th := mm["default"].Thinking
	if th == nil || th.Callers["web-chat"] != "low" || th.Levels["low"]["chat_template_kwargs"] == nil {
		t.Fatalf("thinking lost in the parse: %+v", th)
	}
	if key, ok := th.Select("low"); key != "low" || !ok {
		t.Fatalf("Select(low) = %q %v", key, ok)
	}
}
