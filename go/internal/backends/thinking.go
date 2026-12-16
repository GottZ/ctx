package backends

import "slices"

// Thinking stages: the keys of a model_map entry's thinking.levels and the
// values of its thinking.callers. off and on are the toggle; the efforts are
// the names OpenAI's reasoning_effort and OpenRouter's reasoning.effort use,
// in ascending order (ThinkingEfforts).
const (
	ThinkingOff = "off"
	ThinkingOn  = "on"
)

// ThinkingEfforts are the effort stages, ascending. A stage a row's levels do
// not name is served by the next one below it (ThinkingSpec.Select), never by
// one above.
var ThinkingEfforts = []string{"minimal", "low", "medium", "high", "xhigh"}

// ThinkingCallers are the internal callers whose stage a row may set in
// thinking.callers — the llmlog pipeline names of the calls that carry their
// identity to the wire (llm.Options.Caller), sorted. The dream stages count
// with their generating calls only: a decide call (dream-eval,
// dream-recurrence) reads the first generated token and names no caller.
// Not among them, and so always at the row's default (params.think,
// extra_body): recording-translate (always off) and the /v1 gateway
// (gateway-chat: the consumer's own request decides, never a row default).
var ThinkingCallers = []string{
	"cluster-label", "distill-insights", "dream-daily-synthesis", "dream-eval", "dream-keywords",
	"dream-recurrence", "dream-temporal", "guard-verdict", "query-rerank-judge", "query-synthesize",
	"query-temporal", "query-translate", "sensitivity-audit", "web-chat",
}

// ThinkingSpec is the thinking object of a model_map entry — how a thinking
// stage is written on this row's wire, and which stage an internal caller
// gets. Data, so no model name lives in code:
//
//   - Levels maps a stage to a body overlay: its top-level keys replace the
//     request body's after extra_body (an object as a whole, like
//     extra_body's), so a stage can undo the row's forced default — e.g.
//     {"chat_template_kwargs":{"reasoning_effort":"low"}} over an extra_body
//     {"chat_template_kwargs":{"enable_thinking":false}}.
//   - Callers maps an internal caller (ThinkingCallers) to its stage. A
//     caller without an entry keeps the row's default byte for byte.
type ThinkingSpec struct {
	Levels  map[string]map[string]any `json:"levels,omitempty"`
	Callers map[string]string         `json:"callers,omitempty"`
}

// ThinkingStage reports whether s names a stage (off, on or an effort).
func ThinkingStage(s string) bool {
	return s == ThinkingOff || s == ThinkingOn || slices.Contains(ThinkingEfforts, s)
}

// ThinkingCaller reports whether caller may take a stage from thinking.callers.
func ThinkingCaller(caller string) bool {
	_, found := slices.BinarySearch(ThinkingCallers, caller)
	return found
}

// Select resolves a stage to the levels key whose overlay serves it; key ""
// with ok means "no overlay". A stage is only ever served at or below itself —
// a request names the most a call may think, so a row that lacks the stage
// never escalates it to a dearer one:
//
//   - off is always servable — by its own level, else by the row's default,
//     which is how every row sends today.
//   - An effort takes its own level, else the next effort level below it;
//     with none below it the levels cannot serve it (!ok) — neither a higher
//     effort nor on (thinking without a bound) stands in.
//   - on (thinking, no effort named) takes its own level, else the lowest
//     effort level, the cheapest thinking the row names.
//
// A stage the levels cannot serve is !ok: the row does not think at it.
func (s *ThinkingSpec) Select(stage string) (key string, ok bool) {
	has := func(k string) bool {
		if s == nil {
			return false
		}
		_, found := s.Levels[k]
		return found
	}
	switch {
	case stage == ThinkingOff:
		if has(ThinkingOff) {
			return ThinkingOff, true
		}
		return "", true
	case stage == ThinkingOn:
		if has(ThinkingOn) {
			return ThinkingOn, true
		}
		for _, e := range ThinkingEfforts {
			if has(e) {
				return e, true
			}
		}
	case slices.Contains(ThinkingEfforts, stage):
		for i := slices.Index(ThinkingEfforts, stage); i >= 0; i-- {
			if has(ThinkingEfforts[i]) {
				return ThinkingEfforts[i], true
			}
		}
	}
	return "", false
}

// Level is the overlay of the levels key (Select's): nil for "" (no
// overlay), for a key the levels lack, and on a nil spec.
func (s *ThinkingSpec) Level(key string) map[string]any {
	if s == nil || key == "" {
		return nil
	}
	return s.Levels[key]
}

// CanThink reports whether the spec serves a request to think at all: a level
// other than off (Select serves on by any of them).
func (s *ThinkingSpec) CanThink() bool {
	_, ok := s.Select(ThinkingOn)
	return ok
}
