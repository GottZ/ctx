package oai

import (
	"bytes"
	"encoding/json"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/modelalias"
)

// The consumer's thinking request (design: PR "gateway thinking"): three CTX
// keys a client may steer thinking with, read in place like every other value
// of the parse (no copy, no decode of a value past its allowlist):
//
//   - reasoning_effort — OpenAI's: none, minimal, low, medium, high, xhigh;
//   - reasoning — OpenRouter's object: effort (as above), enabled, exclude,
//     max_tokens (a budget ctx cannot hold on every engine: it turns thinking
//     on and is named in X-Ctx-Ignored-Params); its other members are not
//     read;
//   - chat_template_kwargs — the engines' own: enable_thinking, and
//     reasoning_effort (as above, plus the chat templates' off); its other
//     members are dropped and the key named in X-Ctx-Ignored-Params, as
//     before.
//
// The keys are read in sort order (chat_template_kwargs, reasoning,
// reasoning_effort), the members of an object in sort order too. Every one
// that names a decision adds it: thinking on or off, an effort (which means
// on; none and off mean off). A decision that contradicts an earlier one — on
// against off, two different efforts — is a 400 unsupported_value at the
// later param, naming the earlier: ctx does not guess which one a client
// meant. Nothing named: no request, the alias's and the row's default.

// thinkingEfforts are the effort values of reasoning_effort and
// reasoning.effort: none (thinking off) and the efforts of the stage ladder
// (backends.ThinkingEfforts).
var thinkingEfforts = append([]string{"none"}, backends.ThinkingEfforts...)

// templateEfforts are those of chat_template_kwargs.reasoning_effort: the
// chat templates' own off besides.
var templateEfforts = append([]string{"off"}, thinkingEfforts...)

// effortRawMax is the longest raw JSON form of an effort value (every
// character a 6-byte escape): a longer string names none, unread.
const effortRawMax = len("minimal") * len(`\u0000`)

// The members of the two objects the parse reads, in sort order.
var (
	reasoningKeys = []string{"effort", "enabled", "exclude", "max_tokens"}
	templateKeys  = []string{"enable_thinking", "reasoning_effort"}
)

// thinkingRequest is what a request asked of thinking.
type thinkingRequest struct {
	decided    bool   // on or off was named
	on         bool   // the decision
	from       string // the param that named it first
	effort     string // the effort named ("" none), effortFrom its param
	effortFrom string
	exclude    bool  // reasoning.exclude: think, but answer without the trace
	budget     bool  // reasoning.max_tokens was sent (not held — named ignored)
	named      uint8 // the top-level keys that named something (thinkingKeys bits)
}

// thinkingKeys are the three top-level keys, in sort order; bit i of
// thinkingRequest.named stands for thinkingKeys[i] (no allocation in the
// parse).
var thinkingKeys = [...]string{"chat_template_kwargs", "reasoning", "reasoning_effort"}

// stage is the request's stage: "" (none named), off, on or an effort.
func (t *thinkingRequest) stage() string {
	switch {
	case !t.decided:
		return ""
	case !t.on:
		return backends.ThinkingOff
	case t.effort != "":
		return t.effort
	}
	return backends.ThinkingOn
}

// thinks reports a request to think.
func (t *thinkingRequest) thinks() bool { return t.decided && t.on }

func thinkingConflict(param, earlier string) *paramError {
	return unsupportedValue(param, "conflicts with "+earlier)
}

// toggle adds "thinking on/off" named by param.
func (t *thinkingRequest) toggle(param string, on bool) *paramError {
	switch {
	case !t.decided:
		t.decided, t.on, t.from = true, on, param
	case t.on != on:
		return thinkingConflict(param, t.from)
	}
	return nil
}

// setEffort adds the effort e named by param (none and off: thinking off).
func (t *thinkingRequest) setEffort(param, e string) *paramError {
	if e == "none" || e == "off" {
		return t.toggle(param, false)
	}
	if t.effort != "" && t.effort != e {
		return thinkingConflict(param, t.effortFrom)
	}
	if perr := t.toggle(param, true); perr != nil {
		return perr
	}
	t.effort, t.effortFrom = e, param
	return nil
}

// note records that the top-level key thinkingKeys[i] named something.
func (t *thinkingRequest) note(i int) { t.named |= 1 << i }

// effortOf is the effort v names (a string of allowed), compared in place.
func effortOf(param string, v []byte, allowed []string) (string, *paramError) {
	s, ok := stringContent(v)
	if !ok {
		return "", invalidType(param, "a string")
	}
	if len(s) <= effortRawMax {
		for _, e := range allowed {
			if cmpKeyName(s, e) == 0 {
				return e, nil
			}
		}
	}
	return "", unsupportedValue(param, "must be one of "+joinNames(allowed))
}

func joinNames(names []string) string {
	var b bytes.Buffer
	for i, n := range names {
		if i > 0 {
			b.WriteString(", ")
		}
		b.WriteString(n)
	}
	return b.String()
}

// boolOf is the literal v (absent — nil — and null: not set).
func boolOf(param string, v []byte) (val, set bool, perr *paramError) {
	if v == nil {
		return false, false, nil
	}
	switch t := bytes.TrimSpace(v); string(t) {
	case "true":
		return true, true, nil
	case "false":
		return false, true, nil
	case "null":
		return false, false, nil
	}
	return false, false, invalidType(param, "a boolean")
}

// readReasoningEffort reads the top-level reasoning_effort.
func (req *chatRequest) readReasoningEffort(v json.RawMessage) *paramError {
	e, perr := effortOf("reasoning_effort", v, thinkingEfforts)
	if perr != nil {
		return perr
	}
	req.thinking.note(2)
	return req.thinking.setEffort("reasoning_effort", e)
}

// readReasoning reads the reasoning object: its four members in sort order,
// a repeated one or a letter-case variant refused as on every checked level.
func (req *chatRequest) readReasoning(v json.RawMessage) *paramError {
	var vals [4][]byte
	isObject, perr := checkHull("reasoning", -1, v, reasoningKeys, vals[:])
	if perr != nil {
		return perr
	}
	if !isObject {
		return invalidType("reasoning", "an object")
	}
	t := &req.thinking
	if raw := vals[0]; raw != nil && !isNull(raw) {
		e, perr := effortOf("reasoning.effort", raw, thinkingEfforts)
		if perr != nil {
			return perr
		}
		t.note(1)
		if perr := t.setEffort("reasoning.effort", e); perr != nil {
			return perr
		}
	}
	if on, set, perr := boolOf("reasoning.enabled", vals[1]); perr != nil {
		return perr
	} else if set {
		t.note(1)
		if perr := t.toggle("reasoning.enabled", on); perr != nil {
			return perr
		}
	}
	if ex, set, perr := boolOf("reasoning.exclude", vals[2]); perr != nil {
		return perr
	} else if set {
		t.note(1)
		t.exclude = ex
	}
	if raw := vals[3]; raw != nil && !isNull(raw) {
		n, ok := intLiteral(raw)
		if !ok {
			return invalidType("reasoning.max_tokens", "an integer")
		}
		if n < 1 {
			return unsupportedValue("reasoning.max_tokens", "must be at least 1")
		}
		t.note(1)
		t.budget = true
		return t.toggle("reasoning.max_tokens", true)
	}
	return nil
}

// readTemplateKwargs reads chat_template_kwargs: its thinking members; any
// other member is dropped, the key named in X-Ctx-Ignored-Params.
func (req *chatRequest) readTemplateKwargs(v json.RawMessage) *paramError {
	var vals [2][]byte
	isObject, perr := checkHull("chat_template_kwargs", -1, v, templateKeys, vals[:])
	if perr != nil {
		return perr
	}
	if !isObject {
		return invalidType("chat_template_kwargs", "an object")
	}
	known := 0
	t := &req.thinking
	if vals[0] != nil {
		known++
		on, set, perr := boolOf("chat_template_kwargs.enable_thinking", vals[0])
		if perr != nil {
			return perr
		}
		if set {
			t.note(0)
			if perr := t.toggle("chat_template_kwargs.enable_thinking", on); perr != nil {
				return perr
			}
		}
	}
	if raw := vals[1]; raw != nil {
		known++
		if !isNull(raw) {
			e, perr := effortOf("chat_template_kwargs.reasoning_effort", raw, templateEfforts)
			if perr != nil {
				return perr
			}
			t.note(0)
			if perr := t.setEffort("chat_template_kwargs.reasoning_effort", e); perr != nil {
				return perr
			}
		}
	}
	if objectMembers(v) > known {
		req.ignored = append(req.ignored, "chat_template_kwargs")
	}
	return nil
}

// applyThinkingPolicy is the alias's part (design/02 §3.2 reasoning): an
// alias whose policy pins reasoning off ignores the request — its keys are
// named in X-Ctx-Ignored-Params and the row's default holds, as before —;
// every other alias honours it. A budget ctx does not hold is named too.
func (req *chatRequest) applyThinkingPolicy(pinnedOff bool) {
	t := &req.thinking
	switch {
	case pinnedOff:
		for i, k := range thinkingKeys {
			if t.named&(1<<i) != 0 {
				req.ignored = append(req.ignored, k)
			}
		}
		req.thinking = thinkingRequest{}
	case t.budget:
		req.ignored = append(req.ignored, "reasoning.max_tokens")
	}
}

// reasoningPinnedOff reports an alias whose policy says reasoning off.
func reasoningPinnedOff(a modelalias.Alias) bool {
	return a.Policy.Reasoning.Set && a.Policy.Reasoning.V == modelalias.ReasoningOff
}

// reasoningView is what the client sees of the engine's reasoning trace.
type reasoningView uint8

const (
	// reasoningVerbatim: as the engine sent it (a passthrough alias, no
	// thinking request).
	reasoningVerbatim reasoningView = iota
	// reasoningStrip: none (a reasoning-off alias without a request, a
	// request for off, exclude).
	reasoningStrip
	// reasoningNormal: a request to think — the trace's text under both
	// names the clients read, reasoning_content and reasoning, whichever the
	// engine used; reasoning_details dropped (ctx refuses it as a message key
	// of the next turn).
	reasoningNormal
	// reasoningExcluded: a request to think with reasoning.exclude — no
	// trace, as reasoningStrip, but the usage's reasoning tokens.
	reasoningExcluded
)

// strips reports a view without the trace.
func (v reasoningView) strips() bool { return v == reasoningStrip || v == reasoningExcluded }

// countsReasoning reports a view of a request to think: its usage carries
// the engine's reasoning tokens where clients read them (appendUsage). Every
// other view writes the usage as before.
func (v reasoningView) countsReasoning() bool { return v == reasoningNormal || v == reasoningExcluded }

// view is the request's reasoning view on alias a.
func (t *thinkingRequest) view(a modelalias.Alias) reasoningView {
	switch {
	case t.exclude && t.thinks():
		return reasoningExcluded
	case t.exclude:
		return reasoningStrip
	case !t.decided:
		if reasoningOff(a) {
			return reasoningStrip
		}
		return reasoningVerbatim
	case !t.on:
		return reasoningStrip
	}
	return reasoningNormal
}

// viewBufferLen is the rewrite's first buffer for an upstream of n bytes:
// the normal view writes a trace twice, so its output can reach twice the
// upstream.
func viewBufferLen(v reasoningView, n int) int {
	if v == reasoningNormal {
		return 2 * n
	}
	return n
}
