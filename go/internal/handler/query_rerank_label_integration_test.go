//go:build integration

// The confidence label of a reranked answer through the production request
// path (POST /api/query, HandleQuery with stub backends) on a corpus written
// through store.UpsertBlock and store.StoreEmbedding (rerank measurement
// 2026-12-19 §B6, K1 2026-12-20). Before the change the label read the
// blended score, which is at least the blend weight for the best candidate of
// every call: every reranked answer was confident, an off-topic question
// included, and the low-confidence cut never applied. The label now reads the
// cross-encoder's own relevance against rerank.confident_threshold (its
// default), at either blend weight; a failed cross-encoder call leaves the
// fusion's scores and the label on them; after the LLM judge the label reads
// the score before the judge.

package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/auth"
	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/blocktype"
	"github.com/GottZ/ctx/internal/config"
	"github.com/GottZ/ctx/internal/llm"
	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
	"github.com/jackc/pgx/v5/pgxpool"
)

// rlResp reads the fields the label tests need.
type rlResp struct {
	Confidence string `json:"confidence"`
	Sources    []struct {
		ID               string   `json:"id"`
		Score            float64  `json:"score"`
		RerankScore      *float64 `json:"rerank_score"`
		RRFScoreOriginal *float64 `json:"rrf_score_original"`
		RerankRelevance  *float64 `json:"rerank_relevance"`
		CitationIndex    *int     `json:"citation_index"`
	} `json:"sources"`
}

func (r rlResp) cited() int {
	n := 0
	for _, s := range r.Sources {
		if s.CitationIndex != nil {
			n++
		}
	}
	return n
}

func (r rlResp) maxScore() float64 {
	m := 0.0
	for _, s := range r.Sources {
		m = max(m, s.Score)
	}
	return m
}

func (r rlResp) maxOriginal() float64 {
	m := 0.0
	for _, s := range r.Sources {
		if s.RRFScoreOriginal != nil {
			m = max(m, *s.RRFScoreOriginal)
		}
	}
	return m
}

// rlEnv is eight notes in the title-floor scope and the stub backends of its
// handlers. The rerank stub answers what mode says: "offtopic" scores every
// document unrelated (best logit -3, relevance 0.047 — eval.sh's N01 measured
// 0.048), "carrying" puts logit +3 (0.95) on the document of note 05,
// "error" answers 500. The chat stub answers the synthesis with a plain
// answer (no refusal, so the model does not move the label) and the LLM judge
// with one integer per document.
type rlEnv struct {
	pool      *pgxpool.Pool
	srv       *httptest.Server
	mode      atomic.Value // string
	rerankHit atomic.Int64
}

func newRLEnv(t *testing.T) *rlEnv {
	t.Helper()
	e := &rlEnv{pool: testdb.SetupTestDB(t)}
	e.mode.Store("offtopic")
	ctx := context.Background()
	for j := 0; j < 8; j++ {
		b, err := store.UpsertBlock(ctx, e.pool, "learnings", fmt.Sprintf("Kitchen note %02d", j),
			fmt.Sprintf("Kitchen note %02d: potatoes, onions, a pot of soup.", j), nil, nil, titleFloorScope, true, store.SensitivityWrite{}, "knowledge")
		if err != nil {
			t.Fatalf("seed %d: %v", j, err)
		}
		if err := store.StoreEmbedding(ctx, e.pool, b.ID, "stub-tf507", titleFloorVec(0.90-0.02*float64(j), j)); err != nil {
			t.Fatalf("seed %d: embedding: %v", j, err)
		}
	}
	qvec := make([]float64, 1024)
	qvec[0] = 1
	e.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/embed":
			_ = json.NewEncoder(w).Encode(map[string]any{"embeddings": [][]float64{qvec}})
		case "/api/chat":
			var req struct {
				Messages []struct {
					Role    string `json:"role"`
					Content string `json:"content"`
				} `json:"messages"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			answer := "The notes describe a pot of soup [1]."
			if len(req.Messages) > 0 && strings.Contains(req.Messages[0].Content, "Rate how well each document") {
				n := len(rlJudgeDoc.FindAllString(req.Messages[len(req.Messages)-1].Content, -1))
				scores := make([]string, n)
				for i := range scores {
					scores[i] = fmt.Sprint(n - i)
				}
				answer = "[" + strings.Join(scores, ",") + "]"
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"message": map[string]any{"role": "assistant", "content": answer},
				"done":    true, "eval_count": 1, "prompt_eval_count": 1,
			})
		case "/v1/rerank":
			e.rerankHit.Add(1)
			mode := e.mode.Load().(string)
			if mode == "error" {
				w.WriteHeader(http.StatusInternalServerError)
				_ = json.NewEncoder(w).Encode(map[string]any{"error": "boom"})
				return
			}
			var req struct {
				Documents []string `json:"documents"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			res := make([]map[string]any, len(req.Documents))
			for i, d := range req.Documents {
				logit := -4.0 - 0.1*float64(i)
				if i == 0 {
					logit = -3.0
				}
				if mode == "carrying" && strings.HasPrefix(d, "Kitchen note 05\n") {
					logit = 3.0
				}
				res[i] = map[string]any{"index": i, "relevance_score": logit}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"model": "stub-rerank", "object": "list", "results": res})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(e.srv.Close)
	return e
}

// handler is a query handler on the env's stubs (translation off, UTC); with
// crossEncoder false the pool carries no rerank row, so an enabled rerank
// stage runs the LLM judge. mod may adjust the configuration.
func (e *rlEnv) handler(t *testing.T, crossEncoder bool, mod func(*config.Config)) *QueryHandler {
	t.Helper()
	rows := []backends.Backend{
		{ID: "e", Name: "rl-embed", Host: e.srv.URL, Protocol: backends.ProtocolOllama, Model: "stub-tf507",
			Trust: backends.TrustFull, Enabled: true, Priority: 1, Roles: []string{backends.RoleEmbed}},
		{ID: "s", Name: "rl-synthesis", Host: e.srv.URL, Protocol: backends.ProtocolOllama, Model: "stub-chat",
			Trust: backends.TrustFull, Enabled: true, Priority: 1, NumCtx: 32768, Roles: []string{backends.RoleSynthesis}},
	}
	if crossEncoder {
		rows = append(rows, backends.Backend{ID: "r", Name: "rl-rerank", Host: e.srv.URL, Protocol: "rerank", Model: "stub-rerank",
			Trust: backends.TrustFull, Enabled: true, Priority: 1, Roles: []string{backends.RoleRerank}})
	}
	bpool := backends.NewPool(nil, nil)
	bpool.SeedSnapshotForTest(rows)
	cfg := bw2Config()
	q := config.Defaults().Query
	q.Timezone = time.UTC
	q.Translate = "off"
	cfg.Query = q
	if mod != nil {
		mod(cfg)
	}
	return NewQueryHandler(e.pool, config.NewStore(cfg), bpool, nil, blocktype.NewRegistry(), snapshotTestAdmitter(t))
}

// rerankAt switches the rerank stage on at blend weight w for the stub's
// model, every other rerank key at its registry default
// (rerank.confident_threshold among them).
func rerankAt(w float64) func(*config.Config) {
	return func(c *config.Config) {
		c.Rerank = config.Defaults().Rerank
		c.Rerank.ConfidentModel = "stub-rerank"
		c.Rerank.Enabled = true
		c.Rerank.MaxDocs = 50
		c.Rerank.BlendWeight = w
		c.Rerank.Timeout = 5 * time.Second
	}
}

func (e *rlEnv) ask(t *testing.T, h *QueryHandler, q string, synthesize bool) rlResp {
	t.Helper()
	body := map[string]any{"query": q, "limit": 5}
	if !synthesize {
		body["synthesize"] = false
	}
	raw, _ := json.Marshal(body)
	req := httptest.NewRequest(http.MethodPost, "/api/query", bytes.NewReader(raw))
	req.Header.Set("Content-Type", "application/json")
	ar := &auth.AuthResult{ApiKeyID: "rl-key", HomeScope: titleFloorScope, ReadScopes: []string{titleFloorScope}, IsValid: true}
	req = req.WithContext(context.WithValue(req.Context(), authResultKey, ar))
	rec := httptest.NewRecorder()
	h.HandleQuery(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("%q: status %d: %s", q, rec.Code, rec.Body.String())
	}
	var out rlResp
	if err := json.Unmarshal(bytes.TrimSpace(rec.Body.Bytes()), &out); err != nil {
		t.Fatalf("%q: decode: %v", q, err)
	}
	return out
}

const rlQuestion = "What is the recipe for Kartoffelsuppe?"

// rlJudgeDoc matches the header line of one document in the LLM judge's
// prompt (rrf.renderJudgeDoc).
var rlJudgeDoc = regexp.MustCompile(`(?m)^Doc [0-9]+ \[`)

// TestQueryRerankLabelReadsTheCrossEncoder: with a cross-encoder, an
// off-topic question is low_confidence before the model on both paths and
// its synthesis prompt carries the low-confidence cut; a question with a
// carrying source is confident with every source in the prompt — at blend
// 0.5 and 1.0. Every source the cross-encoder scored carries the relevance
// the label read.
func TestQueryRerankLabelReadsTheCrossEncoder(t *testing.T) {
	e := newRLEnv(t)
	for _, w := range []float64{0.5, 1.0} {
		h := e.handler(t, true, rerankAt(w))
		t.Run(fmt.Sprintf("off-topic/blend %.1f", w), func(t *testing.T) {
			e.mode.Store("offtopic")
			ro := e.ask(t, h, rlQuestion, false)
			if len(ro.Sources) == 0 || ro.Sources[0].RerankScore == nil {
				t.Fatalf("precondition: the cross-encoder did not rank the answer (%d sources)", len(ro.Sources))
			}
			if !(ro.maxScore() >= w) {
				t.Fatalf("precondition: the best blended score %v is below the blend weight %v", ro.maxScore(), w)
			}
			if ro.Confidence != llm.ConfidenceLow {
				t.Errorf("retrieval-only label %q, want low_confidence (best blended score %v, best relevance 0.047)", ro.Confidence, ro.maxScore())
			}
			for _, s := range ro.Sources {
				if s.RerankRelevance == nil || *s.RerankRelevance >= 0.06 {
					t.Errorf("source %s: rerank_relevance %v, want the cross-encoder's value below 0.06", s.ID, ptrVal(s.RerankRelevance))
				}
			}
			sy := e.ask(t, h, rlQuestion, true)
			if sy.Confidence != llm.ConfidenceLow {
				t.Errorf("synthesis label %q, want low_confidence before the model (the stub answers without a refusal)", sy.Confidence)
			}
			if n, want := sy.cited(), config.Defaults().Query.LowConfidenceMaxSources; n != want {
				t.Errorf("%d sources in the synthesis prompt, want the low-confidence cut of %d", n, want)
			}
		})
		t.Run(fmt.Sprintf("carrying/blend %.1f", w), func(t *testing.T) {
			e.mode.Store("carrying")
			ro := e.ask(t, h, rlQuestion, false)
			if ro.Confidence != llm.ConfidenceConfident {
				t.Errorf("retrieval-only label %q, want confident", ro.Confidence)
			}
			sy := e.ask(t, h, rlQuestion, true)
			if sy.Confidence != llm.ConfidenceConfident {
				t.Errorf("synthesis label %q, want confident", sy.Confidence)
			}
			if n := sy.cited(); n != len(sy.Sources) {
				t.Errorf("%d of %d sources in the synthesis prompt, want all", n, len(sy.Sources))
			}
		})
	}
}

// TestQueryRerankLabelOfAModelTheThresholdIsNotFor: rerank.confident_threshold
// is read only for the cross-encoder rerank.confident_model names (issue
// #764). With the default there the stub's model is another one: its order
// and its relevance stay, and the label is the fusion's on the score before
// the reranker, on both paths — the off-topic answer whose relevance lies
// below the threshold is confident at a query.confident_threshold below that
// score, and an answer with a carrying source is low_confidence above it. With
// "*" the threshold holds for every model.
func TestQueryRerankLabelOfAModelTheThresholdIsNotFor(t *testing.T) {
	e := newRLEnv(t)
	with := func(model string, confident float64) *QueryHandler {
		return e.handler(t, true, func(c *config.Config) {
			rerankAt(0.5)(c)
			c.Rerank.ConfidentModel = model
			if confident > 0 {
				c.Query.ConfidentThreshold = confident
			}
		})
	}
	def := config.Defaults().Rerank.ConfidentModel
	e.mode.Store("offtopic")
	ref := e.ask(t, with(def, 0), rlQuestion, false)
	if len(ref.Sources) == 0 || ref.Sources[0].RerankScore == nil || ref.Sources[0].RerankRelevance == nil || *ref.Sources[0].RerankRelevance >= 0.06 {
		t.Fatalf("precondition: the cross-encoder did not rank the answer below the threshold")
	}
	orig := ref.maxOriginal()
	for _, c := range []struct {
		mode, model string
		confident   float64
		want        string
	}{
		{"offtopic", def, orig - 0.0001, llm.ConfidenceConfident},
		{"carrying", def, orig + 0.0001, llm.ConfidenceLow},
		{"offtopic", "*", orig - 0.0001, llm.ConfidenceLow},
		{"carrying", "*", orig + 0.0001, llm.ConfidenceConfident},
	} {
		e.mode.Store(c.mode)
		h := with(c.model, c.confident)
		for _, synthesize := range []bool{false, true} {
			if got := e.ask(t, h, rlQuestion, synthesize); got.Confidence != c.want {
				t.Errorf("%s, rerank.confident_model %q, query.confident_threshold %v, synthesize %v: label %q, want %q",
					c.mode, c.model, c.confident, synthesize, got.Confidence, c.want)
			}
		}
	}
}

// TestQueryRerankErrorKeepsTheFusionsLabel: a failed cross-encoder call keeps
// the pre-rerank order and scores, and the label reads them on the fusion's
// scale: confident at a threshold equal to the highest score, low_confidence
// just above it — the label of the same answer without a reranker.
func TestQueryRerankErrorKeepsTheFusionsLabel(t *testing.T) {
	e := newRLEnv(t)
	off := e.ask(t, e.handler(t, true, nil), rlQuestion, false)
	top := off.maxScore()
	if top <= 0 || off.Sources[0].RerankScore != nil {
		t.Fatalf("precondition: without the stage the answer has no score or a rerank score")
	}
	e.mode.Store("error")
	at := func(thr float64) func(*config.Config) {
		return func(c *config.Config) {
			rerankAt(0.5)(c)
			c.Query.ConfidentThreshold = thr
		}
	}
	before := e.rerankHit.Load()
	ro := e.ask(t, e.handler(t, true, at(top)), rlQuestion, false)
	if e.rerankHit.Load() == before {
		t.Fatalf("precondition: the cross-encoder was not called")
	}
	if ro.Sources[0].RerankScore != nil || ro.maxScore() != top {
		t.Fatalf("precondition: a failed call changed the scores (top %v, want %v)", ro.maxScore(), top)
	}
	if ro.Confidence != llm.ConfidenceConfident {
		t.Errorf("threshold at the highest fusion score: label %q, want confident", ro.Confidence)
	}
	if got := e.ask(t, e.handler(t, true, at(top*1.01)), rlQuestion, false).Confidence; got != llm.ConfidenceLow {
		t.Errorf("threshold above the highest fusion score: label %q, want low_confidence", got)
	}
}

// TestQueryRerankJudgeLabelReadsTheScoreBeforeTheJudge: without a rerank row
// an enabled stage runs the LLM judge, whose blend puts at least 0.6 on its
// best document. The label reads the highest score before the judge
// (rrf_score_original) on the fusion's scale: low_confidence at a threshold
// just above it, confident just below it. The response shows the value at
// four decimals while the label compares it unrounded (#764), so both
// thresholds lie one unit of that rounding away from the value shown.
func TestQueryRerankJudgeLabelReadsTheScoreBeforeTheJudge(t *testing.T) {
	e := newRLEnv(t)
	ref := e.ask(t, e.handler(t, false, rerankAt(0.5)), rlQuestion, false)
	if len(ref.Sources) == 0 || ref.Sources[0].RerankScore == nil || ref.Sources[0].RerankRelevance != nil {
		t.Fatalf("precondition: the LLM judge did not rank the answer, or a relevance came with it")
	}
	orig := ref.maxOriginal()
	if !(orig > 0 && ref.maxScore() >= 0.6) {
		t.Fatalf("precondition: score before the judge %v, best blended score %v", orig, ref.maxScore())
	}
	at := func(thr float64) func(*config.Config) {
		return func(c *config.Config) {
			rerankAt(0.5)(c)
			c.Query.ConfidentThreshold = thr
		}
	}
	if got := e.ask(t, e.handler(t, false, at(orig+0.0001)), rlQuestion, false).Confidence; got != llm.ConfidenceLow {
		t.Errorf("threshold above the highest score before the judge: label %q, want low_confidence", got)
	}
	if got := e.ask(t, e.handler(t, false, at(orig-0.0001)), rlQuestion, false).Confidence; got != llm.ConfidenceConfident {
		t.Errorf("threshold below the highest score before the judge: label %q, want confident", got)
	}
}
