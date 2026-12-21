package rrf

import (
	"testing"

	"github.com/GottZ/ctx/internal/llm"
)

// Issue #764 point 2: the score before the reranker (RRFScoreOriginal) is
// compared with query.score_threshold and query.confident_threshold
// (llm.ClassifySources) and with query.confident_threshold by the semantic
// floor. applyRerankScores stored it rounded to four decimals, so a score
// within half a unit below a threshold on that grid passed it (0.00096 against
// 0.001, 0.00796 against 0.008), and one just above a threshold off the grid
// failed it (0.00124 against 0.00123).

// TestApplyRerankScoresKeepsTheFullScoreBeforeTheReranker: every result,
// the reranked window and the tail past it, carries its fusion score as it
// was.
func TestApplyRerankScoresKeepsTheFullScoreBeforeTheReranker(t *testing.T) {
	in := []SearchResult{res("a", 0.00796), res("b", 0.00124), res("c", 0.00096)}
	want := map[string]float64{"a": 0.00796, "b": 0.00124, "c": 0.00096}
	out := applyRerankScores(in, []float64{0.9, 0.1}, 2, 1.0)
	for _, r := range out {
		if r.RRFScoreOriginal == nil || *r.RRFScoreOriginal != want[r.ID] {
			t.Errorf("%s: rrf_score_original %v, want %v", r.ID, ptr(r.RRFScoreOriginal), want[r.ID])
		}
	}
}

// labelOf runs one result list through the reranker's blend (with the
// cross-encoder's relevance when relevance is set) and labels it the way the
// query handler builds the sources (handler/query.go Step 7).
func labelOf(t *testing.T, orig []float64, relevance []float64, s llm.SynthesisSettings) string {
	t.Helper()
	in := make([]SearchResult, len(orig))
	for i, o := range orig {
		in[i] = res(string(rune('a'+i)), o)
	}
	scores := make([]float64, len(in))
	for i := range scores {
		scores[i] = 1 - 0.1*float64(i)
	}
	out := applyRerankScores(in, scores, len(in), 1.0)
	if relevance != nil {
		keepRelevance(out, in, relevance)
	}
	src := make([]llm.Source, len(out))
	for i, r := range out {
		src[i] = llm.Source{ID: r.ID, Score: r.RRFScore, RerankScore: r.RerankScore,
			RRFScoreOriginal: r.RRFScoreOriginal, RerankRelevance: r.RerankRelevance}
	}
	return llm.ClassifySources(src, s)
}

// TestRerankedLabelComparesTheUnroundedScore: both thresholds, both
// directions, after the cross-encoder (score_threshold decides
// no_relevant_blocks_found) and after the LLM judge (both thresholds decide
// the label).
func TestRerankedLabelComparesTheUnroundedScore(t *testing.T) {
	at := func(score, confident float64) llm.SynthesisSettings {
		return llm.SynthesisSettings{ScoreThreshold: score, ConfidentThreshold: confident, RerankConfidentThreshold: 0.06}
	}
	carrying := []float64{0.9, 0.5}
	cases := []struct {
		name      string
		orig      []float64
		relevance []float64
		s         llm.SynthesisSettings
		want      string
	}{
		{"cross-encoder, every source below score_threshold by less than half a unit",
			[]float64{0.00096, 0.0009}, carrying, at(0.001, 0.008), llm.ConfidenceNoRelevant},
		{"cross-encoder, best source above an off-grid score_threshold",
			[]float64{0.00124, 0.0009}, carrying, at(0.00123, 0.008), llm.ConfidenceConfident},
		{"judge, best source below score_threshold by less than half a unit",
			[]float64{0.00096, 0.0009}, nil, at(0.001, 0.008), llm.ConfidenceNoRelevant},
		{"judge, best source above an off-grid score_threshold",
			[]float64{0.00124, 0.0009}, nil, at(0.00123, 0.008), llm.ConfidenceLow},
		{"judge, best source below confident_threshold by less than half a unit",
			[]float64{0.00796, 0.004}, nil, at(0.001, 0.008), llm.ConfidenceLow},
		{"judge, best source above an off-grid confident_threshold",
			[]float64{0.00824, 0.004}, nil, at(0.001, 0.00823), llm.ConfidenceConfident},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := labelOf(t, tc.orig, tc.relevance, tc.s); got != tc.want {
				t.Errorf("label %q, want %q", got, tc.want)
			}
		})
	}
}

func ptr(p *float64) any {
	if p == nil {
		return nil
	}
	return *p
}
