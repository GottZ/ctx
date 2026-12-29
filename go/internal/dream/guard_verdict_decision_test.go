package dream

import (
	"testing"

	"github.com/GottZ/ctx/internal/llm"
)

// TestGuardVerdictArchiveDecision pins when two answers archive (review M3):
// both want it, both after thinking, both from logprobs, both from one row
// and model, N shown whole — cut neither at the cap nor by the prompt budget
// (#733: nWhole, set by guardVerdictPrompt).
func TestGuardVerdictArchiveDecision(t *testing.T) {
	ans := func(letter string, thought, logprobs bool, backend, model string) verdictAnswer {
		return verdictAnswer{d: llm.Decision{Best: letter, Probs: map[string]float64{letter: 1}}, thought: thought,
			logprobs: logprobs, nWhole: true, backend: backend, model: model}
	}
	cut := ans("A", true, true, "spark-chat", "Qwen4")
	cut.nWhole = false
	ok := ans("A", true, true, "spark-chat", "Qwen4")
	for _, tc := range []struct {
		name          string
		first, second verdictAnswer
		want          bool
	}{
		{"measured form", ok, ans("B", true, true, "spark-chat", "Qwen4"), true},
		{"second keeps", ok, ans("F", true, true, "spark-chat", "Qwen4"), false},
		{"second from another row", ok, ans("A", true, true, "openrouter", "Qwen4"), false},
		{"second from another model", ok, ans("A", true, true, "spark-chat", "qwen3.6:27b"), false},
		{"no thinking", ans("A", false, true, "spark-chat", "Qwen4"), ans("A", false, true, "spark-chat", "Qwen4"), false},
		{"letter without logprobs", ans("A", true, false, "spark-chat", "Qwen4"), ans("A", true, false, "spark-chat", "Qwen4"), false},
		{"N cut in the first order", cut, ok, false},
		{"N cut in the second order", ok, cut, false},
	} {
		if got := archiveDecision(tc.first, tc.second); got != tc.want {
			t.Errorf("%s: archiveDecision = %v, want %v", tc.name, got, tc.want)
		}
	}
}
