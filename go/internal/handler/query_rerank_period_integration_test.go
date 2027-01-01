//go:build integration

// What the reranker is asked, through the production request path (POST
// /api/query, HandleQuery with stub backends): the question with the period
// the temporal stage resolved, and the question as it was typed where there is
// none (issue #980). The stub reranker judges the topic alone, as a
// cross-encoder does: it likes the older notes of a kind better than those of
// last week.

package handler

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/auth"
	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/config"
	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

// periodEnv is an rlEnv whose stubs keep what they were asked.
type periodEnv struct {
	*rlEnv
	mu       sync.Mutex
	rerank   [][]byte // bodies of the cross-encoder calls
	judge    []string // user prompts of the LLM judge
	synth    []string // user prompts of the synthesis
	fallback string   // the temporal fallback's answer
	purpose  float64  // how likely the model takes a time for asked; below 0 it fails
	purposes int      // calls that asked for it
	topic    float64  // how likely the model takes the period's blocks for an answer; below 0 it fails
	topics   []string // user prompts of the calls that asked for it
	// onRerank, if set, sees each cross-encoder call before it is answered; a
	// status other than 0 is the answer.
	onRerank func(question string, r *http.Request) int
	asTyped  float64 // the logit of last week's notes for a question without a period
	monday   time.Time
}

func newPeriodEnv(t *testing.T) *periodEnv {
	t.Helper()
	now := time.Now().UTC()
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	e := &periodEnv{rlEnv: &rlEnv{pool: testdb.SetupTestDB(t)}, purpose: 1, topic: 1, monday: today.AddDate(0, 0, -(int(today.Weekday())+6)%7-7)}
	ctx := context.Background()
	add := func(j int, title string, day time.Time, cos float64) {
		category := "learnings"
		if strings.HasPrefix(title, "Decision") {
			category = "decisions"
		}
		b, err := store.UpsertBlock(ctx, e.pool, category, title, fmt.Sprintf("%s went live on %s.", title, day.Format("2006-01-02")),
			nil, nil, titleFloorScope, true, store.SensitivityWrite{}, "knowledge")
		if err != nil {
			t.Fatalf("seed %s: %v", title, err)
		}
		if err := store.StoreEmbedding(ctx, e.pool, b.ID, "stub-tf507", titleFloorVec(cos, j)); err != nil {
			t.Fatalf("seed %s: embedding: %v", title, err)
		}
	}
	add(20, "Decision week", e.monday.AddDate(0, 0, 2), 0.70)
	add(21, "Decision old", e.monday.AddDate(0, 0, -90), 0.71)
	for j := range 6 {
		add(j, fmt.Sprintf("Release old %d", j), e.monday.AddDate(0, 0, -100-20*j), 0.90-0.01*float64(j))
	}
	for j := range 3 {
		add(10+j, fmt.Sprintf("Release week %d", j), e.monday.AddDate(0, 0, 1+2*j), 0.80-0.01*float64(j))
	}
	qvec := make([]float64, 1024)
	qvec[0] = 1
	e.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/v1/rerank" && e.onRerank != nil {
			var got struct{ Query string }
			_ = json.Unmarshal(raw, &got)
			if status := e.onRerank(got.Query, r); status != 0 {
				w.WriteHeader(status)
				return
			}
		}
		e.mu.Lock()
		defer e.mu.Unlock()
		switch r.URL.Path {
		case "/api/embed":
			_ = json.NewEncoder(w).Encode(map[string]any{"embeddings": [][]float64{qvec}})
		case "/api/chat":
			var req struct {
				Messages []struct{ Content string } `json:"messages"`
			}
			_ = json.Unmarshal(raw, &req)
			system, user := req.Messages[0].Content, req.Messages[len(req.Messages)-1].Content
			answer := "A release [1]."
			switch {
			case strings.Contains(system, "fact extraction engine"):
				e.synth = append(e.synth, user)
			case strings.Contains(system, "temporal reference resolver"):
				answer = e.fallback
			case strings.Contains(system, "Rate how well each document"):
				e.judge = append(e.judge, user)
				answer = judgeOldFirst(user)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"message": map[string]any{"role": "assistant", "content": answer},
				"done": true, "eval_count": 1, "prompt_eval_count": 1})
		case "/v1/chat/completions": // the row that can be asked for a token's probabilities
			var req struct {
				Messages []struct{ Content string } `json:"messages"`
			}
			_ = json.Unmarshal(raw, &req)
			judged := e.topic
			switch {
			case isPurposeCall(req.Messages[0].Content):
				if judged = e.purpose; judged >= 0 {
					e.purposes++
				}
			case isTopicCall(req.Messages[0].Content):
				e.topics = append(e.topics, req.Messages[1].Content)
			default:
				_ = json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"message": map[string]any{"role": "assistant", "content": e.fallback}}}})
				return
			}
			if judged < 0 {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			_ = json.NewEncoder(w).Encode(judgedAnswer(judged))
		case "/v1/rerank":
			e.rerank = append(e.rerank, raw)
			var req struct {
				Query     string   `json:"query"`
				Documents []string `json:"documents"`
			}
			_ = json.Unmarshal(raw, &req)
			res := make([]map[string]any, len(req.Documents))
			for i, d := range req.Documents {
				logit := 2.0
				if strings.HasPrefix(d, "Release week") {
					logit = -0.5
					if !strings.Contains(req.Query, e.day(0)) {
						logit = e.asTyped
					}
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

// handler is rlEnv's with rerank at blend 0.5 and a row for the temporal
// fallback; the pool holds the rows named.
func (e *periodEnv) handler(t *testing.T, rerank bool, rows ...string) *QueryHandler {
	t.Helper()
	h := e.rlEnv.handler(t, true, func(c *config.Config) { rerankAt(0.5)(c); c.Rerank.Enabled = rerank })
	all := map[string]backends.Backend{
		"embed": {Host: e.srv.URL, Protocol: backends.ProtocolOllama, Model: "stub-tf507", Roles: []string{backends.RoleEmbed}},
		"chat": {Host: e.srv.URL, Protocol: backends.ProtocolOllama, Model: "stub-chat", NumCtx: 32768,
			Roles: []string{backends.RoleSynthesis, backends.RoleTranslate}},
		"purpose": {Host: e.srv.URL, Protocol: backends.ProtocolOpenAI, Model: "stub-purpose", NumCtx: 32768, Priority: 2,
			Roles: []string{backends.RoleTranslate}},
		"careful": {Host: e.srv.URL, Protocol: backends.ProtocolOpenAI, Model: "stub-purpose", NumCtx: 32768, Trust: backends.TrustNoCredentials,
			Roles: []string{backends.RoleTranslate}},
		"rerank": {Host: e.srv.URL, Protocol: "rerank", Model: "stub-rerank", Roles: []string{backends.RoleRerank}},
		"gone":   {Host: e.srv.URL + "/gone", Protocol: "rerank", Model: "stub-rerank", Roles: []string{backends.RoleRerank}},
	}
	var pool []backends.Backend
	for _, name := range rows {
		b := all[name]
		b.ID, b.Name, b.Trust, b.Enabled, b.Priority = name, name, cmp.Or(b.Trust, backends.TrustFull), true, max(b.Priority, 1)
		pool = append(pool, b)
	}
	h.backendPool.SeedSnapshotForTest(pool)
	return h
}

func (e *periodEnv) day(offset int) string {
	return e.monday.AddDate(0, 0, offset).Format("2006-01-02")
}

// query sends the request body and returns the titles of the sources and the
// question the reranker was asked ("" without a call).
func (e *periodEnv) query(t *testing.T, h *QueryHandler, admin bool, body map[string]any) (titles []string, asked string) {
	t.Helper()
	e.mu.Lock()
	e.rerank, e.judge = nil, nil
	e.mu.Unlock()
	body["synthesize"], body["limit"], body["category"] = false, 5, "learnings"
	raw, _ := json.Marshal(body)
	req := httptest.NewRequest(http.MethodPost, "/api/query", bytes.NewReader(raw))
	req.Header.Set("Content-Type", "application/json")
	ar := &auth.AuthResult{ApiKeyID: "rl-key", HomeScope: titleFloorScope, ReadScopes: []string{titleFloorScope}, IsValid: true, IsAdmin: admin}
	req = req.WithContext(context.WithValue(req.Context(), authResultKey, ar))
	rec := httptest.NewRecorder()
	h.HandleQuery(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("%v: status %d: %s", body, rec.Code, rec.Body.String())
	}
	var out struct {
		Sources []struct {
			Title string   `json:"title"`
			Score float64  `json:"score"`
			Orig  *float64 `json:"rrf_score_original"`
		} `json:"sources"`
	}
	if err := json.Unmarshal(bytes.TrimSpace(rec.Body.Bytes()), &out); err != nil {
		t.Fatal(err)
	}
	for _, s := range out.Sources {
		titles = append(titles, s.Title)
		if s.Orig == nil || *s.Orig > 0.2 {
			t.Errorf("%v: %q carries rrf_score_original %v, want the score before the reranker", body["query"], s.Title, s.Orig)
		}
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if len(e.rerank) == 1 {
		var got struct{ Query string }
		if err := json.Unmarshal(e.rerank[0], &got); err != nil {
			t.Fatal(err)
		}
		asked = got.Query
	}
	return titles, asked
}

// TestQueryRerankKnowsThePeriod: the cross-encoder is asked with the resolved
// period, by the rules and by the LLM fallback, and the notes of last week lead
// the answer. A question without a period, a guess of the fallback and a phase
// of a cycle among them, reaches it as typed, and one without a time keeps the
// reranker's order. So does every question under a temporal pin, which leaves
// the model out of the temporal stage.
func TestQueryRerankKnowsThePeriod(t *testing.T) {
	e := newPeriodEnv(t)
	h := e.handler(t, true, "embed", "chat", "purpose", "rerank")
	week := e.day(0) + " – " + e.day(6)
	dates := func(ref string) string {
		return fmt.Sprintf(`{"dates":[{"ref":%q,"date":%q,"end":%q,"dir":"past"}]}`, ref, e.day(0), e.day(6))
	}
	for _, c := range []struct {
		question, fallback, period string
		pin                        bool
	}{
		{question: "Release letzte Woche", period: week},
		{question: "Release " + e.monday.AddDate(0, 0, 1).Format("02.01.2006"), period: e.day(1)},
		{question: "Release last week", fallback: dates("last week"), period: week},
		{question: "Release letzte Woche", pin: true},
		{question: "Release"},
		{question: "Release of the last run", fallback: dates("last run")},
		{question: "Release at night"},
	} {
		e.fallback = c.fallback
		body := map[string]any{"query": c.question}
		if c.pin {
			body["arm_ranks"], body["pinned_temporal"] = true, ""
		}
		titles, asked := e.query(t, h, c.pin, body)
		want := c.question
		if c.period != "" {
			want += " (" + c.period + ")"
		}
		if asked != want {
			t.Errorf("the reranker was asked %q, want %q", asked, want)
		}
		first := ""
		switch {
		case c.period != "":
			first = "Release week"
		case c.question == "Release":
			first = "Release old"
		}
		if len(titles) == 0 || !strings.HasPrefix(titles[0], first) {
			t.Errorf("%q: the answer is led by %v, want a %q", want, titles, first)
		}
	}
}

// TestQueryPeriodIsJudged: a time the model takes for beside the point, one it
// does not judge and one no backend can judge leave the question to the
// reranker as it was typed, and the full text with the terms it had.
func TestQueryPeriodIsJudged(t *testing.T) {
	e := newPeriodEnv(t)
	const question = "Release letzte Woche"
	for name, c := range map[string]struct {
		purpose float64
		calls   int
		rows    []string
	}{
		"beside the point": {0.19, 1, []string{"embed", "purpose", "rerank"}},
		"it fails":         {-1, 0, []string{"embed", "purpose", "rerank"}},
		"no probabilities": {1, 0, []string{"embed", "chat", "rerank"}},
		"nobody to ask":    {1, 0, []string{"embed", "rerank"}},
	} {
		e.purpose, e.purposes = c.purpose, 0
		if _, asked := e.query(t, e.handler(t, true, c.rows...), false, map[string]any{"query": question}); asked != question || e.purposes != c.calls {
			t.Errorf("%s: the reranker was asked %q after %d judgements, want the question as typed after %d", name, asked, e.purposes, c.calls)
		}
		if got, want := e.temporalTerms(t, e.handler(t, true, c.rows...), question), e.day(0)+" OR "+e.monday.Format("2006-01")+" OR "; !strings.HasPrefix(got, want) {
			t.Errorf("%s: full-text terms %q, want those without a period", name, got)
		}
	}
	// A measurement of the fusion reports one, so it does not share the places:
	// it is the question's own unless the period has them all.
	for p, first := range map[float64]string{0.9: e.day(0) + " OR " + e.monday.Format("2006-01") + " OR ", 1: e.day(0) + " OR " + e.day(1) + " OR "} {
		e.purpose, e.rerank = p, nil
		if got := e.temporalTerms(t, e.handler(t, true, "embed", "purpose", "rerank"), question); !strings.HasPrefix(got, first) || len(e.rerank) != 1 {
			t.Errorf("a measurement at p=%v: full-text terms %q and %d calls of the reranker, want %s… and one", p, got, len(e.rerank), first)
		}
	}
}

// judgeOldFirst is the answer of a judge that likes the older notes of a kind
// better than those of last week, one score per document of its prompt.
func judgeOldFirst(prompt string) string {
	docs := rlJudgeDoc.FindAllStringIndex(prompt, -1)
	scores := make([]string, len(docs))
	for i, d := range docs {
		end := len(prompt)
		if i+1 < len(docs) {
			end = docs[i+1][0]
		}
		scores[i] = "7"
		if strings.Contains(prompt[d[0]:end], "Release week") {
			scores[i] = "4"
		}
	}
	return "[" + strings.Join(scores, ",") + "]"
}

// TestQueryJudgeKnowsThePeriod: the LLM judge, which stands in where no
// backend carries the rerank role, is asked the same question, and the gravity
// runs on its scores as it does on the cross-encoder's: it likes the older
// notes better, told the period or not, and the notes of the week lead the
// answer only where the question asks for them.
func TestQueryJudgeKnowsThePeriod(t *testing.T) {
	e := newPeriodEnv(t)
	h := e.handler(t, true, "embed", "chat", "purpose")
	for question, period := range map[string]string{"Release letzte Woche": " (" + e.day(0) + " – " + e.day(6) + ")", "Release": ""} {
		titles, _ := e.query(t, h, false, map[string]any{"query": question})
		if len(e.judge) != 1 || !strings.Contains(e.judge[0], question+period+"\n") {
			t.Fatalf("%q: the judge was asked %q", question, e.judge)
		}
		if period != "" && (len(titles) == 0 || !strings.HasPrefix(titles[0], "Release week")) {
			t.Errorf("%q: the answer is led by %v", question, titles)
		}
	}
	e.purpose = 0
	if titles, _ := e.query(t, h, false, map[string]any{"query": "Release letzte Woche"}); len(titles) == 0 || !strings.HasPrefix(titles[0], "Release old") {
		t.Errorf("a time beside the question: the answer is led by %v, want the judge's first", titles)
	}
}

// TestQueryPeriodWithoutScores: where no reranker scored the results (the
// cross-encoder fails, or the judge gets fewer than it judges) the answer is
// the one without a reranker: the gravity does not run on it twice.
func TestQueryPeriodWithoutScores(t *testing.T) {
	e := newPeriodEnv(t)
	answer := func(h *QueryHandler, category string) string {
		raw, _ := json.Marshal(map[string]any{"query": "Release letzte Woche", "synthesize": false, "limit": 5, "category": category})
		req := httptest.NewRequest(http.MethodPost, "/api/query", bytes.NewReader(raw))
		ar := &auth.AuthResult{ApiKeyID: "rl-key", HomeScope: titleFloorScope, ReadScopes: []string{titleFloorScope}, IsValid: true}
		rec := httptest.NewRecorder()
		h.HandleQuery(rec, req.WithContext(context.WithValue(req.Context(), authResultKey, ar)))
		return rec.Body.String()
	}
	for _, c := range []struct{ category, reranker, holds string }{
		{"learnings", "gone", "Release week"},
		{"decisions", "chat", "Decision week"},
	} {
		want := answer(e.handler(t, false, "embed", "purpose", c.reranker), c.category)
		if got := answer(e.handler(t, true, "embed", "purpose", c.reranker), c.category); got != want || !strings.Contains(want, c.holds) {
			t.Errorf("%s, %s: answered\n%s\nwant the answer without a reranker\n%s", c.category, c.reranker, got, want)
		}
	}
}

// TestQuerySearchesTheDaysOfThePeriod: the full text gets the days of the
// period, by the rules and by the LLM fallback, and not their month.
func TestQuerySearchesTheDaysOfThePeriod(t *testing.T) {
	e := newPeriodEnv(t)
	h := e.handler(t, true, "embed", "chat", "purpose", "rerank")
	e.fallback = fmt.Sprintf(`{"dates":[{"ref":"last week","date":%q,"end":%q,"dir":"past"}]}`, e.day(0), e.day(6))
	days := make([]string, 7)
	for i := range days {
		days[i] = e.day(i)
	}
	for _, q := range []string{"Release letzte Woche", "Release last week"} {
		if got, want := e.temporalTerms(t, h, q), strings.Join(days, " OR "); got != want {
			t.Errorf("%q: full-text terms %q, want %q", q, got, want)
		}
	}
}

// temporalTerms are the full-text terms the fusion of question ran with.
func (e *periodEnv) temporalTerms(t *testing.T, h *QueryHandler, question string) string {
	t.Helper()
	raw, _ := json.Marshal(map[string]any{"query": question, "synthesize": false, "arm_ranks": true})
	req := httptest.NewRequest(http.MethodPost, "/api/query", bytes.NewReader(raw))
	ar := &auth.AuthResult{ApiKeyID: "rl-key", HomeScope: titleFloorScope, ReadScopes: []string{titleFloorScope}, IsValid: true, IsAdmin: true}
	rec := httptest.NewRecorder()
	h.HandleQuery(rec, req.WithContext(context.WithValue(req.Context(), authResultKey, ar)))
	var out struct {
		Arms struct {
			Terms string `json:"effective_temporal"`
		} `json:"arm_ranks"`
	}
	if err := json.Unmarshal(bytes.TrimSpace(rec.Body.Bytes()), &out); err != nil {
		t.Fatalf("%q: %v in %.600s", question, err, rec.Body.String())
	}
	return out.Arms.Terms
}
