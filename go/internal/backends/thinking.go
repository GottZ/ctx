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
// not name is served by the nearest one it does (ThinkingSpec.Select).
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
	"dream-recurrence", "dream-temporal", "query-rerank-judge", "query-synthesize",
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
// with ok means "no overlay". off is always servable — by its own level, else
// by the row's default, which is how every row sends today. on takes its own
// level, else the effort nearest to medium. An effort takes its own level,
// else the nearest effort level (equal distance: the lower one, the cheaper),
// else on. A stage the levels cannot serve is !ok: the row does not think.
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
		if k := nearestEffort("medium", has); k != "" {
			return k, true
		}
		return "", false
	case slices.Contains(ThinkingEfforts, stage):
		if k := nearestEffort(stage, has); k != "" {
			return k, true
		}
		if has(ThinkingOn) {
			return ThinkingOn, true
		}
	}
	return "", false
}

// nearestEffort is the effort level closest to want on the ladder that has
// reports present ("" when none is); the lower one on a tie.
func nearestEffort(want string, has func(string) bool) string {
	at := slices.Index(ThinkingEfforts, want)
	for d := 0; d < len(ThinkingEfforts); d++ {
		for _, i := range [...]int{at - d, at + d} {
			if i >= 0 && i < len(ThinkingEfforts) && has(ThinkingEfforts[i]) {
				return ThinkingEfforts[i]
			}
		}
	}
	return ""
}

// Level is the overlay of the levels key (Select's): nil for "" (no
// overlay), for a key the levels lack, and on a nil spec.
func (s *ThinkingSpec) Level(key string) map[string]any {
	if s == nil || key == "" {
		return nil
	}
	return s.Levels[key]
}

// CanThink reports whether the spec serves a request to think at all.
func (s *ThinkingSpec) CanThink() bool {
	_, ok := s.Select(ThinkingOn)
	return ok
}
