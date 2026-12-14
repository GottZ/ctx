package llm

import (
	"maps"

	"github.com/GottZ/ctx/internal/backends"
)

// thinkingWire is the thinking stage one call resolved on one row (Options.
// ApplyThinking): whether it thinks, whether its answer keeps the reasoning
// trace out (a call that thinks, and the rerun of one — ThinkingOff), and
// the levels overlay that writes the stage on the row's wire (nil: none —
// off served by the row's default).
type thinkingWire struct {
	on       bool
	traceOut bool
	overlay  map[string]any
}

// ApplyThinking resolves the stage the row's model spec gives o.Caller
// (thinking.callers, backends.ThinkingSpec) for the next wire call on that
// row: a caller the row names takes its stage, every other call — no caller,
// a caller outside backends.ThinkingCallers, a row without thinking, a stage
// the levels cannot serve (a row written past the validation) — keeps the
// row's default exactly as before. Called per attempt, after the row is
// chosen (ChatChainVia; the chat harness for its stream).
func (o *Options) ApplyThinking(spec backends.ModelSpec) {
	o.thinking = nil
	t := spec.Thinking
	if t == nil || !backends.ThinkingCaller(o.Caller) {
		return
	}
	stage, named := t.Callers[o.Caller]
	if !named {
		return
	}
	key, ok := t.Select(stage)
	if !ok {
		return
	}
	on := stage != backends.ThinkingOff
	o.thinking = &thinkingWire{on: on, traceOut: on, overlay: t.Levels[key]}
}

// ThinkingOn reports whether the call thinks by its row's stage: an empty
// answer is then a cut in the thinking, not a reply.
func (o Options) ThinkingOn() bool { return o.thinking != nil && o.thinking.on }

// traceIsNoAnswer reports a call whose answer never takes the reasoning trace
// as its content (chatOpenAI, the stream result): one that thinks, and the
// rerun without thinking of one that did — a provider that ignores the
// reasoning-off request then answers in the trace only, and that trace is
// still no answer.
func (o Options) traceIsNoAnswer() bool { return o.thinking != nil && o.thinking.traceOut }

// ThinkingOff turns a resolved stage off for a call that repeats one that
// thought (the chat harness's rerun after a cut in the thinking): the row's
// off level and the reasoning-off object; the trace stays out of the answer.
func (o *Options) ThinkingOff(spec backends.ModelSpec) {
	o.thinking = &thinkingWire{traceOut: true}
	if spec.Thinking == nil {
		return
	}
	key, _ := spec.Thinking.Select(backends.ThinkingOff)
	o.thinking.overlay = spec.Thinking.Levels[key]
}

// thinkingThink is the think toggle a wire writes: a resolved stage decides
// (on: no reasoning-off object, off: the object), else the row's think.
func (o Options) thinkingThink(rowThink *bool) *bool {
	if o.thinking == nil {
		return rowThink
	}
	if o.thinking.on {
		return nil
	}
	off := false
	return &off
}

// thinkingBody is extra with the stage's overlay on top — the map both openai
// wires merge last (before the OpenRouter ZDR force): the overlay's keys win,
// each as a whole. A reasoning object of the row's extra_body does not
// overrule the stage: unless the overlay sets reasoning itself, a stage that
// thinks drops it and off writes the reasoning-off object. extra itself (the
// row's extra_body, the pool snapshot) is never written.
func (o Options) thinkingBody(extra map[string]any) map[string]any {
	if o.thinking == nil {
		return extra
	}
	_, rowReasoning := extra["reasoning"]
	_, ownReasoning := o.thinking.overlay["reasoning"]
	if len(o.thinking.overlay) == 0 && !rowReasoning {
		return extra
	}
	out := maps.Clone(extra)
	if out == nil {
		out = make(map[string]any, len(o.thinking.overlay))
	}
	maps.Copy(out, o.thinking.overlay)
	if rowReasoning && !ownReasoning {
		if o.thinking.on {
			delete(out, "reasoning")
		} else {
			out["reasoning"] = map[string]any{"enabled": false, "exclude": true}
		}
	}
	return out
}
