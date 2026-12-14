package backends

import (
	"reflect"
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
		{"on without its level: the lowest effort", levels("low", "high"), "on", "low", true},
		{"on without its level, high only", levels("off", "high"), "on", "high", true},
		{"an effort's own level", levels("on", "low", "high"), "high", "high", true},
		{"medium on qwen4: rounded down", levels("on", "low", "high", "xhigh"), "medium", "low", true},
		{"xhigh without its level: high", levels("low", "high"), "xhigh", "high", true},
		// Never up the ladder: no effort level at or below the stage is no
		// level at all — neither a higher effort nor on, whose thinking has
		// no bound (a {off,on} row, a row with xhigh only, minimal on qwen4).
		{"minimal on qwen4: nothing at or below it", levels("on", "low", "high", "xhigh"), "minimal", "", false},
		{"an effort without effort levels: not on", levels("off", "on"), "low", "", false},
		{"an effort below the only level: not xhigh", levels("off", "xhigh"), "low", "", false},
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
		{"caller stage only a higher level serves", func(b *Backend) {
			b.ModelMap["default"].Thinking.Callers["web-chat"] = "minimal"
		}, `no level serves "minimal"`},
		// A level that thinks needs the way back: the web chat's rerun
		// without thinking writes the off level (the reasoning-off object
		// alone is ignored by SGLang).
		{"thinking without an off level", func(b *Backend) { delete(b.ModelMap["default"].Thinking.Levels, "off") },
			`levels.off is required next to a level that thinks`},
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

// TestValidateThinkingLevelKeysAreAnAllowlist: a level sets the keys that
// switch thinking on the wires ctx serves — chat_template_kwargs (SGLang,
// vLLM, llama.cpp), reasoning_effort (OpenAI, Qwen3.8 on the top level) and
// reasoning (OpenRouter) — and nothing else. Every other key is refused,
// among them SGLang's separate_reasoning (false puts the trace into content),
// its structured-output and stop keys, the output caps under other names and
// the sampling keys; the names match exactly.
func TestValidateThinkingLevelKeysAreAnAllowlist(t *testing.T) {
	for _, k := range []string{"chat_template_kwargs", "reasoning_effort", "reasoning"} {
		b := thinkingRow(&ThinkingSpec{Levels: qwen4Levels(), Callers: map[string]string{"web-chat": "low"}})
		b.ModelMap["default"].Thinking.Levels["high"] = map[string]any{k: map[string]any{"effort": "high"}}
		if errs := thinkingErrors(b); len(errs) != 0 {
			t.Errorf("level key %q refused: %v", k, errs)
		}
	}
	for _, k := range []string{"separate_reasoning", "stream_reasoning", "ebnf", "regex", "json_schema", "stop", "ignore_eos",
		"min_tokens", "max_new_tokens", "logit_bias", "temperature", "Max_Tokens", "Chat_Template_Kwargs", "max_tokens", "model", "provider"} {
		b := thinkingRow(&ThinkingSpec{Levels: qwen4Levels(), Callers: map[string]string{"web-chat": "low"}})
		b.ModelMap["default"].Thinking.Levels["low"][k] = false
		want := "levels.low." + k + ": a thinking level sets only chat_template_kwargs, reasoning_effort and reasoning"
		if errs := thinkingErrors(b); !slices.ContainsFunc(errs, func(e string) bool { return strings.Contains(e, want) }) {
			t.Errorf("level key %q: errors %v lack %q", k, errs, want)
		}
	}
}

// TestValidateThinkingOffIsRequiredOnlyNextToThinking: the off level is
// asked for as soon as any level thinks — with or without callers (the /v1
// gateway reads the levels too) — and not on a row whose only level is off.
func TestValidateThinkingOffIsRequiredOnlyNextToThinking(t *testing.T) {
	for _, tc := range []struct {
		name   string
		levels map[string]map[string]any
		want   bool
	}{
		{"on only", map[string]map[string]any{"on": {"chat_template_kwargs": map[string]any{"enable_thinking": true}}}, true},
		{"an effort only", map[string]map[string]any{"high": {"reasoning_effort": "high"}}, true},
		{"off only", map[string]map[string]any{"off": {"chat_template_kwargs": map[string]any{"enable_thinking": false}}}, false},
		{"off as the row's default", map[string]map[string]any{"off": {}, "low": {"reasoning_effort": "low"}}, false},
	} {
		errs := thinkingErrors(thinkingRow(&ThinkingSpec{Levels: tc.levels}))
		got := slices.ContainsFunc(errs, func(e string) bool { return strings.Contains(e, "levels.off is required") })
		if got != tc.want {
			t.Errorf("%s: off required = %v, want %v (%v)", tc.name, got, tc.want, errs)
		}
	}
}

// TestReadModelMapDropsATypeWrongThinking: a stored row whose thinking has
// the wrong JSON type (written with psql past the validation) loses that
// object — with a warning that names the row — instead of failing the row's
// read and, with it, the pool's Reload for every row; origin/root, which knew
// no thinking field, ignored the same value. The API's parse stays strict,
// and model/params of the wrong type fail the read as before.
func TestReadModelMapDropsATypeWrongThinking(t *testing.T) {
	for _, raw := range []string{
		`{"default":{"model":"m","params":{"think":false},"thinking":"low"}}`,
		`{"default":{"model":"m","params":{"think":false},"thinking":{"levels":{"low":"x"}}}}`,
		`{"default":{"model":"m","params":{"think":false},"thinking":{"callers":{"web-chat":1}}}}`,
		`{"default":{"model":"m","params":{"think":false},"thinking":{"levels":[]}}}`,
		`{"default":{"model":"m","params":{"think":false},"Thinking":7}}`,
	} {
		mm, err := ReadModelMap("spark2-chat", []byte(raw))
		if err != nil {
			t.Errorf("%s: the row read fails: %v", raw, err)
			continue
		}
		if d := mm["default"]; d.Model != "m" || d.Params["think"] != false || d.Thinking != nil {
			t.Errorf("%s: read %+v, want model and params with no thinking", raw, d)
		}
		if _, err := ParseModelMap([]byte(raw)); err == nil {
			t.Errorf("%s: the API's parse accepts it", raw)
		}
	}
	// One entry's bad thinking leaves the other entries' thinking alone.
	mm, err := ReadModelMap("r", []byte(`{"chat":{"model":"a","thinking":"low"},`+
		`"dream":{"model":"b","thinking":{"levels":{"off":{},"low":{"reasoning_effort":"low"}},"callers":{"dream-eval":"low"}}}}`))
	if err != nil || mm["chat"].Thinking != nil || mm["dream"].Thinking == nil || mm["dream"].Thinking.Callers["dream-eval"] != "low" {
		t.Fatalf("read %+v err %v, want chat without and dream with its thinking", mm, err)
	}
	// model and params keep failing the read, as on origin/root.
	for _, raw := range []string{`{"default":{"model":7}}`, `{"default":{"model":"m","params":[]}}`, `{"default":[]}`} {
		if _, err := ReadModelMap("r", []byte(raw)); err == nil {
			t.Errorf("%s: read without an error", raw)
		}
	}
}

// TestReadModelMapReadsARepeatedKeyAsRoot: dropping a type-wrong thinking
// does not change how the rest of the entry is read. A row written with psql
// that repeats model or params in another letter case reads them as
// encoding/json reads them into origin/root's ModelSpec — the later key wins,
// a repeated params object merges into the first — and not in the order a
// re-encoded map would put them.
func TestReadModelMapReadsARepeatedKeyAsRoot(t *testing.T) {
	for _, tc := range []struct {
		raw    string
		model  string
		params map[string]any
	}{
		{`{"default":{"model":"a","Model":"b","thinking":"x"}}`, "b", nil},
		{`{"default":{"Model":"b","model":"a","thinking":"x"}}`, "a", nil},
		{`{"default":{"model":"m","params":{"think":false},"Params":{"x":1},"Thinking":7}}`, "m", map[string]any{"think": false, "x": float64(1)}},
		{`{"default":{"model":"m","params":{"think":false},"Params":{"think":true},"thinking":[]}}`, "m", map[string]any{"think": true}},
	} {
		mm, err := ReadModelMap("r", []byte(tc.raw))
		if err != nil {
			t.Errorf("%s: the row read fails: %v", tc.raw, err)
			continue
		}
		d := mm["default"]
		if d.Model != tc.model || !reflect.DeepEqual(d.Params, tc.params) || d.Thinking != nil {
			t.Errorf("%s: read %+v, want model %q, params %v and no thinking", tc.raw, d, tc.model, tc.params)
		}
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
