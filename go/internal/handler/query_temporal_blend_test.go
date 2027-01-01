package handler

import (
	"reflect"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/llm"
	"github.com/GottZ/ctx/internal/rrf"
)

// TestGravityOnTheBlendNeedsAPeriod: the scores the reranker left stay as they
// are for a question without a period to measure from. There is no pool here,
// so a case that reached the gravity would panic at its first read.
func TestGravityOnTheBlendNeedsAPeriod(t *testing.T) {
	one := 1.0
	scored := []rrf.SearchResult{{ID: "a", RRFScore: 1, RerankScore: &one, RRFScoreOriginal: &one}, {ID: "b", RRFScore: 0.9, RerankScore: &one}}
	end := "2026-12-27"
	now := time.Date(2026, 12, 30, 9, 0, 0, 0, time.UTC)
	h := &QueryHandler{admitter: snapshotTestAdmitter(t)}
	pool := purposePool(t, 1)
	for name, c := range map[string]struct {
		results  []rrf.SearchResult
		tr       *llm.TemporalResult
		question string
	}{
		"no time":        {scored, nil, "Was lief?"},
		"no dates":       {scored, &llm.TemporalResult{}, "Was lief?"},
		"a phase":        {scored, llm.NormalizeTemporalRules("Was lief nachts?", now), "Was lief nachts?"},
		"a weekend":      {scored, llm.NormalizeTemporalRules("Was lief am Wochenende?", now), "Was lief am Wochenende?"},
		"no first start": {scored, &llm.TemporalResult{Dates: []llm.TemporalDate{{Ref: "seit dem Umbau", End: &end}, {Ref: "gestern", Date: "2026-12-29"}}}, "Was war gestern und seit dem Umbau?"},
		"not reranked":   {[]rrf.SearchResult{{ID: "a", RRFScore: 1}}, llm.NormalizeTemporalRules("Was war gestern?", now), "Was war gestern?"},
		"no results":     {nil, llm.NormalizeTemporalRules("Was war gestern?", now), "Was war gestern?"},
	} {
		if err := c.tr.JudgePeriods(t.Context(), llm.TemporalJudge{Pool: pool, QuotaScope: "t", Adm: h.admission()}, backends.SensPersonal, c.question, now, 5); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		byPeriod, _ := c.tr.PeriodReading(5)
		if got := applyTemporalGravityToBlend(t.Context(), nil, c.results, byPeriod, ""); !reflect.DeepEqual(got, c.results) {
			t.Errorf("%s: %+v, want the input", name, got)
		}
	}
}
