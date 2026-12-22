package llm

import (
	"encoding/json"
	"fmt"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/callarchive"
)

// The confidence label of an answer a reranker ranked (rerank measurement
// 2026-12-19 §B6, K1 2026-12-20): query.confident_threshold is calibrated for
// the fusion's scores, while the blend puts at least the blend weight on the
// best candidate of every call. Read on that scale every reranked answer was
// confident, an off-topic question included. The label reads the
// cross-encoder's own relevance instead (rerank.confident_threshold), and
// after the LLM judge the score before the judge.

func f64(v float64) *float64 { return &v }

// rerankLabelSettings is the production pair of query thresholds and the
// rerank threshold's default.
func rerankLabelSettings() SynthesisSettings {
	return SynthesisSettings{ScoreThreshold: 0.001, ConfidentThreshold: 0.008, RerankConfidentThreshold: 0.06}
}

// blended is a source list as the cross-encoder path leaves it at the given
// blend weight: the best candidate's normalised score is 1, so its blend is
// at least w; relevance is the sigmoid of each candidate's logit.
func blended(w float64, relevance ...float64) []Source {
	best := 0.0
	for _, r := range relevance {
		best = math.Max(best, r)
	}
	out := make([]Source, len(relevance))
	for i, r := range relevance {
		norm := r / best
		rrfNorm := 1.0 - 0.1*float64(i)
		out[i] = Source{ID: "s" + itoa(i), Score: w*norm + (1-w)*rrfNorm,
			RerankScore: f64(norm), RRFScoreOriginal: f64(0.009 - 0.0005*float64(i)), RerankRelevance: f64(r)}
	}
	return out
}

// TestClassifySourcesOfAModelTheThresholdIsNotFor: the relevance of a
// cross-encoder rerank.confident_threshold was not measured for decides no
// label (RerankUncalibrated, issue #764); the score before the reranker does,
// on the fusion's scale, as after the LLM judge.
func TestClassifySourcesOfAModelTheThresholdIsNotFor(t *testing.T) {
	s := rerankLabelSettings()
	s.RerankUncalibrated = true
	low := blended(0.5, 0.95, 0.40)
	for i := range low {
		low[i].RRFScoreOriginal = f64(0.0079)
	}
	none := blended(0.5, 0.95, 0.40)
	for i := range none {
		none[i].RRFScoreOriginal = f64(0.0009)
	}
	for _, c := range []struct {
		name    string
		sources []Source
		want    string
	}{
		{"relevance below the threshold, fusion confident", blended(0.5, 0.0024, 0.0012), ConfidenceConfident},
		{"relevance far above it, fusion below query.confident_threshold", low, ConfidenceLow},
		{"relevance far above it, fusion below query.score_threshold", none, ConfidenceNoRelevant},
	} {
		if got := ClassifySources(c.sources, s); got != c.want {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
	}
}

// TestClassifySourcesReadsTheCrossEncodersRelevance: with a cross-encoder the
// label follows the highest relevance among the sources, at either blend
// weight; the blended score (at least the blend weight, far above 0.008)
// would call every case confident. The relevances are the measured ones:
// 0.048 is eval.sh's N01 (Kartoffelsuppe), 0.0024 its N02, 0.071 its I05.
func TestClassifySourcesReadsTheCrossEncodersRelevance(t *testing.T) {
	s := rerankLabelSettings()
	cases := []struct {
		name      string
		relevance []float64
		want      string
	}{
		{"off-topic, best relevance 0.048", []float64{0.0482, 0.0151, 0.0060}, ConfidenceLow},
		{"off-topic, best relevance 0.0024", []float64{0.0024, 0.0012, 0.0009}, ConfidenceLow},
		{"carrying source", []float64{0.95, 0.40, 0.02}, ConfidenceConfident},
		{"weakest answerable eval question, 0.071", []float64{0.0712, 0.05, 0.03}, ConfidenceConfident},
		{"exactly at the threshold", []float64{0.06, 0.01}, ConfidenceConfident},
		{"just below the threshold", []float64{0.0599, 0.01}, ConfidenceLow},
		{"the carrying source is not the first", []float64{0.03, 0.91, 0.05}, ConfidenceConfident},
	}
	for _, w := range []float64{0.5, 1.0} {
		for _, c := range cases {
			t.Run(fmt.Sprintf("%s/blend %.1f", c.name, w), func(t *testing.T) {
				src := blended(w, c.relevance...)
				if ClassifyConfidence(src[0].Score, s) != ConfidenceConfident {
					t.Fatalf("precondition: the blended score %v is not confident on the fusion's scale", src[0].Score)
				}
				if got := ClassifySources(src, s); got != c.want {
					t.Errorf("label %q, want %q (best relevance %v, blended score %v)", got, c.want, c.relevance, src[0].Score)
				}
			})
		}
	}
}

// TestClassifySourcesCrossEncoderEdges: the tail past rerank.max_docs (no
// relevance) does not count, at the zero value of the threshold no relevance
// lowers the label, a source below
// query.score_threshold does not count, and the cross-encoder never says
// no_relevant_blocks_found on its own.
func TestClassifySourcesCrossEncoderEdges(t *testing.T) {
	s := rerankLabelSettings()
	tail := Source{ID: "tail", Score: 0.4, RerankScore: f64(0), RRFScoreOriginal: f64(0.02)}
	low := blended(0.5, 0.01, 0.005)
	if got := ClassifySources(append(low, tail), s); got != ConfidenceLow {
		t.Errorf("an unscored tail source lifted the label to %q (its score before the reranker is 0.02)", got)
	}
	zero := s
	zero.RerankConfidentThreshold = 0
	if got := ClassifySources(low, zero); got != ConfidenceConfident {
		t.Errorf("threshold 0: label %q, want confident (no relevance lowers the label at 0)", got)
	}
	below := []Source{{ID: "a", Score: 0.0005, RerankScore: f64(1), RRFScoreOriginal: f64(0.01), RerankRelevance: f64(0.99)},
		{ID: "b", Score: 0.5, RerankScore: f64(0.01), RRFScoreOriginal: f64(0.009), RerankRelevance: f64(0.01)}}
	if got := ClassifySources(below, s); got != ConfidenceLow {
		t.Errorf("a source below query.score_threshold counted: label %q, want low_confidence", got)
	}
	if got := ClassifySources(blended(0.5, 0.0001, 0.00005), s); got != ConfidenceLow {
		t.Errorf("relevance near zero: label %q, want low_confidence — the model still reads the sources", got)
	}
	if got := ClassifySources(nil, s); got != ConfidenceNoRelevant {
		t.Errorf("no sources: label %q, want no_relevant_blocks_found", got)
	}
	// query.score_threshold keeps its rule on the scale it is calibrated
	// for: every source below it before the reranker is no relevant block,
	// whatever the relevance and the blend (the blend lifts the best to 1).
	noise := blended(0.5, 0.97, 0.4)
	for i := range noise {
		noise[i].RRFScoreOriginal = f64(0.0008 - 0.0001*float64(i))
	}
	if got := ClassifySources(noise, s); got != ConfidenceNoRelevant {
		t.Errorf("every score before the reranker below query.score_threshold: label %q, want no_relevant_blocks_found", got)
	}
	noise[1].RRFScoreOriginal = f64(0.001)
	if got := ClassifySources(noise, s); got != ConfidenceConfident {
		t.Errorf("one score before the reranker at query.score_threshold: label %q, want the relevance's label confident", got)
	}
}

// TestClassifySourcesJudgeReadsTheScoreBeforeTheJudge: the LLM judge sets
// RerankScore and a blend of at least 0.6 but no relevance; the label reads
// the highest score the sources had before the judge, on the fusion's scale.
func TestClassifySourcesJudgeReadsTheScoreBeforeTheJudge(t *testing.T) {
	s := rerankLabelSettings()
	judged := func(orig ...float64) []Source {
		out := make([]Source, len(orig))
		for i, o := range orig {
			out[i] = Source{ID: "j" + itoa(i), Score: 0.6 + 0.4*(1-0.1*float64(i)), RerankScore: f64(1 - 0.2*float64(i)), RRFScoreOriginal: f64(o)}
		}
		return out
	}
	for _, c := range []struct {
		name string
		orig []float64
		want string
	}{
		{"fusion below the confident threshold", []float64{0.0035, 0.0030}, ConfidenceLow},
		{"fusion at the confident threshold", []float64{0.0050, 0.0080}, ConfidenceConfident},
		{"fusion below the score threshold", []float64{0.0005, 0.0004}, ConfidenceNoRelevant},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := ClassifySources(judged(c.orig...), s); got != c.want {
				t.Errorf("label %q, want %q", got, c.want)
			}
		})
	}
}

// TestClassifySourcesWithoutRerankReadsTheFinalScore: without a reranker the
// label is ClassifyConfidence over the highest final score, as before — also
// for a source the gravity gave an RRFScoreOriginal.
func TestClassifySourcesWithoutRerankReadsTheFinalScore(t *testing.T) {
	s := rerankLabelSettings()
	for _, top := range []float64{0.0005, 0.001, 0.0079, 0.008, 0.02, 0.7} {
		src := []Source{{ID: "g", Score: top, RRFScoreOriginal: f64(top / 3)}, {ID: "h", Score: top / 2}}
		_, max := FilterByScore(src, s)
		if got, want := ClassifySources(src, s), ClassifyConfidence(max, s); got != want {
			t.Errorf("top score %v: label %q, want %q", top, got, want)
		}
	}
}

// relevanceSources are five short sources the cross-encoder scored at the
// given relevances, blended at 0.5.
func relevanceSources(relevance ...float64) []Source {
	out := blended(0.5, relevance...)
	for i := range out {
		out[i].Title, out[i].Category = "t", "c"
		out[i].Content = "MARKER" + itoa(i+1) + " body"
		out[i].Sensitivity = backends.SensPublic
	}
	return out
}

// TestSynthesizeCrossEncoderLabelCutsThePrompt: through Synthesize, a reranked
// answer whose best relevance is below rerank.confident_threshold is
// low_confidence before the model and its prompt carries the low-confidence
// cut; a carrying answer keeps every source. Read on the wire body.
func TestSynthesizeCrossEncoderLabelCutsThePrompt(t *testing.T) {
	s := rerankLabelSettings()
	s.PromptVersion = PromptVersionV52
	for _, c := range []struct {
		name      string
		relevance []float64
		wantConf  string
		wantInPrm int
	}{
		{"off-topic", []float64{0.0482, 0.03, 0.02, 0.01, 0.005}, ConfidenceLow, LowConfidenceMaxSources},
		{"carrying", []float64{0.93, 0.5, 0.2, 0.1, 0.05}, ConfidenceConfident, 5},
	} {
		t.Run(c.name, func(t *testing.T) {
			rec := newBudgetRecorder(t)
			res, err := runBudgetSynthesize(t, budgetBackend(rec.srv.URL, 32768), s, relevanceSources(c.relevance...))
			if err != nil {
				t.Fatalf("Synthesize: %v", err)
			}
			if res.Confidence != c.wantConf {
				t.Errorf("confidence %q, want %q", res.Confidence, c.wantConf)
			}
			got := 0
			for i := 1; i <= 5; i++ {
				if strings.Contains(rec.lastBody(), "MARKER"+itoa(i)+" ") {
					got++
				}
			}
			if got != c.wantInPrm {
				t.Errorf("prompt carries %d sources, want %d", got, c.wantInPrm)
			}
			for i, src := range res.Sources {
				if src.RerankRelevance == nil || *src.RerankRelevance != c.relevance[i] {
					t.Errorf("response source %d: rerank_relevance %v, want %v (the value the label read)", i+1, src.RerankRelevance, c.relevance[i])
				}
			}
		})
	}
}

// TestSynthesizeJudgeBelowTheScoreThresholdSkipsTheModel: after the LLM judge,
// sources whose scores before the judge are all below query.score_threshold
// are no_relevant_blocks_found without a model call — what the score filter
// does to the same sources without a reranker.
func TestSynthesizeJudgeBelowTheScoreThresholdSkipsTheModel(t *testing.T) {
	rec := newBudgetRecorder(t)
	src := []Source{
		{ID: "j1", Title: "t", Category: "c", Content: "MARKER1 body", Sensitivity: backends.SensPublic,
			Score: 0.85, RerankScore: f64(1), RRFScoreOriginal: f64(0.0006)},
		{ID: "j2", Title: "t", Category: "c", Content: "MARKER2 body", Sensitivity: backends.SensPublic,
			Score: 0.7, RerankScore: f64(0.6), RRFScoreOriginal: f64(0.0005)},
	}
	s := rerankLabelSettings()
	s.PromptVersion = PromptVersionV52
	res, err := runBudgetSynthesize(t, budgetBackend(rec.srv.URL, 32768), s, src)
	if err != nil {
		t.Fatalf("Synthesize: %v", err)
	}
	if res.Confidence != ConfidenceNoRelevant || !res.SkipLLM {
		t.Errorf("confidence %q, skip %v; want no_relevant_blocks_found without a model call", res.Confidence, res.SkipLLM)
	}
	if body := rec.lastBody(); body != "" {
		t.Errorf("the model was called: %.80q", body)
	}
}

// TestSynthesisArchiveKeepsTheLabelsValues: the call archive's synthesis
// inputs carry, per source, the values a reranked answer's label reads —
// rerank_relevance and rrf_score_original — beside the score.
func TestSynthesisArchiveKeepsTheLabelsValues(t *testing.T) {
	callarchive.SetEnabled(func() bool { return true })
	t.Cleanup(func() { callarchive.SetEnabled(nil) })
	src := relevanceSources(0.93, 0.2)
	for i := range src {
		src[i].Scope = "private"
	}
	a := synthesisArchive("q", nil, time.Unix(0, 0), "nonce", map[string]synthesisBuild{"": {sources: src}})
	if a == nil {
		t.Fatal("no archive inputs")
	}
	raw, err := json.Marshal(a.Inputs)
	if err != nil {
		t.Fatal(err)
	}
	var in struct {
		Renderings map[string]struct {
			Sources []struct {
				ID               string   `json:"id"`
				RerankRelevance  *float64 `json:"rerank_relevance"`
				RRFScoreOriginal *float64 `json:"rrf_score_original"`
			} `json:"sources"`
		} `json:"renderings"`
	}
	if err := json.Unmarshal(raw, &in); err != nil {
		t.Fatal(err)
	}
	got := in.Renderings[""].Sources
	if len(got) != 2 {
		t.Fatalf("archived %d sources, want 2", len(got))
	}
	for i, g := range got {
		if g.RerankRelevance == nil || *g.RerankRelevance != *src[i].RerankRelevance {
			t.Errorf("source %d: archived rerank_relevance %v, want %v", i+1, g.RerankRelevance, *src[i].RerankRelevance)
		}
		if g.RRFScoreOriginal == nil || *g.RRFScoreOriginal != *src[i].RRFScoreOriginal {
			t.Errorf("source %d: archived rrf_score_original %v, want %v", i+1, g.RRFScoreOriginal, *src[i].RRFScoreOriginal)
		}
	}
}
