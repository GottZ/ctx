package dream

import (
	"testing"

	"github.com/GottZ/ctx/internal/guard"
	"github.com/GottZ/ctx/internal/llm"
)

// TestGuardVerdictArchiveDecision pins when two answers archive (review M3):
// both want it, both after thinking, both from logprobs, both from one row
// and model, N shown whole.
func TestGuardVerdictArchiveDecision(t *testing.T) {
	ans := func(letter string, thought, logprobs bool, backend, model string) verdictAnswer {
		return verdictAnswer{d: llm.Decision{Best: letter, Probs: map[string]float64{letter: 1}}, thought: thought,
			logprobs: logprobs, backend: backend, model: model}
	}
	n := &guard.VerdictBlock{Content: "kurz"}
	ok := ans("A", true, true, "spark-chat", "Qwen4")
	for _, tc := range []struct {
		name          string
		first, second verdictAnswer
		n             *guard.VerdictBlock
		want          bool
	}{
		{"measured form", ok, ans("B", true, true, "spark-chat", "Qwen4"), n, true},
		{"second keeps", ok, ans("F", true, true, "spark-chat", "Qwen4"), n, false},
		{"second from another row", ok, ans("A", true, true, "openrouter", "Qwen4"), n, false},
		{"second from another model", ok, ans("A", true, true, "spark-chat", "qwen3.6:27b"), n, false},
		{"no thinking", ans("A", false, true, "spark-chat", "Qwen4"), ans("A", false, true, "spark-chat", "Qwen4"), n, false},
		{"letter without logprobs", ans("A", true, false, "spark-chat", "Qwen4"), ans("A", true, false, "spark-chat", "Qwen4"), n, false},
		{"N cut in the prompt", ok, ok, &guard.VerdictBlock{Content: string(make([]rune, guardVerdictContentCap+1))}, false},
	} {
		if got := archiveDecision(tc.first, tc.second, tc.n); got != tc.want {
			t.Errorf("%s: archiveDecision = %v, want %v", tc.name, got, tc.want)
		}
	}
}
