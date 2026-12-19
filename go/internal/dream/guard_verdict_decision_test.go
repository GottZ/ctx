package dream

import (
	"testing"

	"github.com/GottZ/ctx/internal/guard"
	"github.com/GottZ/ctx/internal/llm"
)

// TestGuardVerdictArchiveDecision pins when two answers archive (review M3):
// both want it, both after thinking, both from logprobs, both from one row
// and model, N shown whole — within the cap and not cut by the prompt
// budget (#733: nWhole, set by guardVerdictPrompt).
func TestGuardVerdictArchiveDecision(t *testing.T) {
	ans := func(letter string, thought, logprobs bool, backend, model string) verdictAnswer {
		return verdictAnswer{d: llm.Decision{Best: letter, Probs: map[string]float64{letter: 1}}, thought: thought,
			logprobs: logprobs, nWhole: true, backend: backend, model: model}
	}
	budgetCut := ans("A", true, true, "spark-chat", "Qwen4")
	budgetCut.nWhole = false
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
		{"N cut by the budget in the first order", budgetCut, ok, n, false},
		{"N cut by the budget in the second order", ok, budgetCut, n, false},
	} {
		if got := archiveDecision(tc.first, tc.second, tc.n); got != tc.want {
			t.Errorf("%s: archiveDecision = %v, want %v", tc.name, got, tc.want)
		}
	}
}
