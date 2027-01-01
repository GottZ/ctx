//go:build integration

// The two readings of a question with a time (issue #980) through the
// production request path, on the corpus and the stubs of periodEnv: the
// answer of a question in doubt is put together from the answers the same
// question gets where the model is sure, and what fails costs the period its
// places.

package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/auth"
	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/dispatch"
	"github.com/GottZ/ctx/internal/llm"
	"github.com/GottZ/ctx/internal/store"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

const readingQuestion = "Release letzte Woche"

// answerOf sends readingQuestion where the model takes its time for asked with
// probability p, and returns the sources as the answer writes them, the
// questions the reranker was asked in their order, and the whole answer.
func (e *periodEnv) answerOf(ctx context.Context, t *testing.T, h *QueryHandler, p float64) (sources, asked []string, body string) {
	t.Helper()
	return e.answerTo(ctx, t, h, readingQuestion, p)
}

// answerTo is answerOf for another question.
func (e *periodEnv) answerTo(ctx context.Context, t *testing.T, h *QueryHandler, question string, p float64) (sources, asked []string, body string) {
	t.Helper()
	e.mu.Lock()
	e.purpose, e.rerank, e.judge = p, nil, nil
	e.mu.Unlock()
	raw, _ := json.Marshal(map[string]any{"query": question, "synthesize": false, "limit": 5, "category": "learnings"})
	req := httptest.NewRequest(http.MethodPost, "/api/query", bytes.NewReader(raw))
	ar := &auth.AuthResult{ApiKeyID: "rl-key", HomeScope: titleFloorScope, ReadScopes: []string{titleFloorScope}, IsValid: true}
	rec := httptest.NewRecorder()
	h.HandleQuery(rec, req.WithContext(context.WithValue(ctx, authResultKey, ar)))
	var out struct {
		Sources []json.RawMessage `json:"sources"`
	}
	if err := json.Unmarshal(bytes.TrimSpace(rec.Body.Bytes()), &out); err != nil || rec.Code != http.StatusOK {
		t.Fatalf("p=%v: status %d, %v: %s", p, rec.Code, err, rec.Body.String())
	}
	for _, s := range out.Sources {
		sources = append(sources, string(s))
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, raw := range e.rerank {
		var got struct{ Query string }
		if err := json.Unmarshal(raw, &got); err != nil {
			t.Fatal(err)
		}
		asked = append(asked, got.Query)
	}
	slices.Sort(asked)
	return sources, asked, rec.Body.String()
}

// sourceID is the id of a source as the answer writes it.
func sourceID(t *testing.T, source string) string {
	t.Helper()
	var s struct{ ID string }
	if err := json.Unmarshal([]byte(source), &s); err != nil {
		t.Fatal(err)
	}
	return s.ID
}

// share is what sharing the answer's places has to give: the first places of
// byPeriod, and the first others of typed.
func share(t *testing.T, byPeriod, typed []string, places int) []string {
	t.Helper()
	out := slices.Clone(byPeriod[:places])
	has := make(map[string]bool)
	for _, s := range out {
		has[sourceID(t, s)] = true
	}
	for _, s := range typed {
		if len(out) < len(typed) && !has[sourceID(t, s)] {
			out = append(out, s)
		}
	}
	return out
}

// TestQueryPlacesAreShared: the share of the places a time gets is the
// probability the model gives it. With none of them the answer is that of the
// question as typed, byte for byte, with all of them that of its period; in
// between the reranker is asked both ways and each source keeps the scores of
// the reading that put it there. The cross-encoder is asked once per reading,
// under the admission every call takes.
func TestQueryPlacesAreShared(t *testing.T) {
	e := newPeriodEnv(t)
	e.asTyped = -4 // told no days, the reranker has nothing for them
	h := e.handler(t, true, "embed", "purpose", "rerank")
	counted := &countingAdmitter{Admitter: h.admitter}
	h.admitter = counted
	ctx := t.Context()
	inPeriod := readingQuestion + " (" + e.day(0) + " – " + e.day(6) + ")"

	unjudged, asked, plain := e.answerOf(ctx, t, e.handler(t, true, "embed", "rerank"), 1)
	if !reflect.DeepEqual(asked, []string{readingQuestion}) {
		t.Fatalf("premise: without a judgement the reranker was asked %q", asked)
	}
	typed, asked, body := e.answerOf(ctx, t, h, 0.19)
	if !reflect.DeepEqual(asked, []string{readingQuestion}) || body != plain || !reflect.DeepEqual(typed, unjudged) {
		t.Errorf("no place: the reranker was asked %q, the answer is\n%s\nwant that without a judgement\n%s", asked, body, plain)
	}
	byPeriod, asked, _ := e.answerOf(ctx, t, h, 1)
	if !reflect.DeepEqual(asked, []string{inPeriod}) || !strings.Contains(byPeriod[0], `"title":"Release week`) || !strings.Contains(typed[0], `"title":"Release old`) {
		t.Fatalf("every place: the reranker was asked %q, the answer is led by %s, as typed by %s", asked, byPeriod[0], typed[0])
	}
	for p, places := range map[float64]int{0.3: 1, 0.5: 2, 0.7: 3, 0.95: 4} {
		counted.rerank.Store(0)
		got, asked, _ := e.answerOf(ctx, t, h, p)
		if want := share(t, byPeriod, typed, places); !reflect.DeepEqual(got, want) {
			t.Errorf("p=%v: the sources are\n%s\nwant %d of the period\n%s", p, strings.Join(got, "\n"), places, strings.Join(want, "\n"))
		}
		if want := []string{readingQuestion, inPeriod}; !reflect.DeepEqual(asked, want) || int(counted.rerank.Load()) != len(want) {
			t.Errorf("p=%v: the reranker was asked %q under %d admissions, want %q", p, asked, counted.rerank.Load(), want)
		}
	}
	// A block of the period's first places is among those of the question as
	// typed, so the cases above show that it stands once.
	if !slices.ContainsFunc(typed, func(s string) bool { return sourceID(t, s) == sourceID(t, byPeriod[3]) }) {
		t.Errorf("premise: %s is no source of the question as typed", byPeriod[3])
	}
}

// TestQuerySharedPlacesAreOneAnswer: the label and the synthesis read the
// shared list and nothing else. At a limit of three the week's notes, which the
// reranker takes for less than the threshold, are the period's answer alone; one
// of them beside two of the question as typed is as sure as those two are.
func TestQuerySharedPlacesAreOneAnswer(t *testing.T) {
	e := newPeriodEnv(t)
	e.asTyped = -4
	h := e.handler(t, true, "embed", "chat", "purpose", "rerank")
	h.cfg.Snapshot().Rerank.ConfidentThreshold = 0.7 // the week's notes have 0.38, the older ones 0.88
	for _, c := range []struct {
		p     float64
		label string
		week  int
	}{{0, llm.ConfidenceConfident, 0}, {0.5, llm.ConfidenceConfident, 1}, {1, llm.ConfidenceLow, 3}} {
		e.purpose, e.synth = c.p, nil
		raw, _ := json.Marshal(map[string]any{"query": readingQuestion, "limit": 3, "category": "learnings"})
		req := httptest.NewRequest(http.MethodPost, "/api/query", bytes.NewReader(raw))
		ar := &auth.AuthResult{ApiKeyID: "rl-key", HomeScope: titleFloorScope, ReadScopes: []string{titleFloorScope}, IsValid: true}
		rec := httptest.NewRecorder()
		h.HandleQuery(rec, req.WithContext(context.WithValue(req.Context(), authResultKey, ar)))
		var out struct {
			Confidence string `json:"confidence"`
			Sources    []struct {
				Title         string `json:"title"`
				CitationIndex *int   `json:"citation_index"`
			} `json:"sources"`
		}
		if err := json.Unmarshal(bytes.TrimSpace(rec.Body.Bytes()), &out); err != nil || len(e.synth) != 1 {
			t.Fatalf("p=%v: %d synthesis calls, %v: %s", c.p, len(e.synth), err, rec.Body.String())
		}
		week := 0
		for i, s := range out.Sources {
			if strings.HasPrefix(s.Title, "Release week") {
				week++
				if i >= c.week {
					t.Errorf("p=%v: %q stands at place %d, want the period's first", c.p, s.Title, i+1)
				}
			}
			if s.CitationIndex != nil != strings.Contains(e.synth[0], s.Title) {
				t.Errorf("p=%v: %q is cited as %v, the prompt holds it: %v", c.p, s.Title, s.CitationIndex, strings.Contains(e.synth[0], s.Title))
			}
		}
		if out.Confidence != c.label || week != c.week || len(out.Sources) != 3 {
			t.Errorf("p=%v: %s from %d of the week among %d sources, want %s from %d of 3", c.p, out.Confidence, week, len(out.Sources), c.label, c.week)
		}
	}
}

// countingAdmitter counts the admissions of the cross-encoder.
type countingAdmitter struct {
	dispatch.Admitter
	rerank atomic.Int32
}

func (c *countingAdmitter) Acquire(ctx context.Context, req dispatch.Request) (*dispatch.Lease, context.Context, error) {
	if req.Role == backends.RoleRerank {
		c.rerank.Add(1)
	}
	return c.Admitter.Acquire(ctx, req)
}

// TestQueryReadingsRunTogether: the two calls of the reranker are on the way at
// the same time, and both end with the request.
func TestQueryReadingsRunTogether(t *testing.T) {
	e := newPeriodEnv(t)
	e.asTyped = -4 // told no days, the reranker has nothing for them
	h := e.handler(t, true, "embed", "purpose", "rerank")
	met, calls := make(chan struct{}), atomic.Int32{}
	var alone atomic.Bool
	e.onRerank = func(_ string, r *http.Request) int {
		if calls.Add(1) == 2 {
			close(met)
		}
		select {
		case <-met:
		case <-r.Context().Done(): // its own time limit
			alone.Store(true)
		}
		return 0
	}
	if e.answerOf(t.Context(), t, h, 0.5); alone.Load() || calls.Load() != 2 {
		t.Fatalf("%d calls of the reranker, one waits for the other: %v", calls.Load(), alone.Load())
	}

	h.cfg.Snapshot().Rerank.Timeout = 0 // the wire's own limit: only the request ends a call here
	ctx, leave := context.WithCancel(t.Context())
	defer leave()
	over := make(chan struct{})
	t.Cleanup(func() { close(over) }) // before the stub closes, which waits for its answers
	var arrived, ended sync.WaitGroup
	arrived.Add(2)
	ended.Add(2)
	e.onRerank = func(_ string, r *http.Request) int {
		arrived.Done()
		select {
		case <-r.Context().Done():
			ended.Done()
		case <-over:
		}
		return http.StatusServiceUnavailable
	}
	gone := make(chan struct{})
	go func() {
		defer close(gone)
		raw, _ := json.Marshal(map[string]any{"query": readingQuestion, "synthesize": false, "category": "learnings"})
		req := httptest.NewRequest(http.MethodPost, "/api/query", bytes.NewReader(raw))
		ar := &auth.AuthResult{ApiKeyID: "rl-key", HomeScope: titleFloorScope, ReadScopes: []string{titleFloorScope}, IsValid: true}
		h.HandleQuery(httptest.NewRecorder(), req.WithContext(context.WithValue(ctx, authResultKey, ar)))
		ended.Wait()
	}()
	arrived.Wait()
	leave()
	select {
	case <-gone:
	case <-time.After(20 * time.Second):
		t.Fatal("a reading goes on behind the end of its request")
	}
}

// TestQueryReadingThatFails: what fails has no place in the answer. Where the
// reranker or the fusion fails for the period, the answer is that of the
// question as typed; where the reranker fails for the question as typed, or for
// both, it is the order before the reranker.
func TestQueryReadingThatFails(t *testing.T) {
	e := newPeriodEnv(t)
	e.asTyped = -4 // told no days, the reranker has nothing for them
	h := e.handler(t, true, "embed", "purpose", "rerank")
	ctx := t.Context()
	inPeriod := func(question string) bool { return question != readingQuestion }
	_, _, typed := e.answerOf(ctx, t, h, 0)
	_, _, unranked := e.answerOf(ctx, t, e.handler(t, false, "embed", "purpose", "rerank"), 0)
	byPeriod, _, _ := e.answerOf(ctx, t, h, 1)
	if typed == unranked || strings.Contains(typed, byPeriod[0]) {
		t.Fatalf("premise: the answers do not tell the readings apart\n%s\n%s\n%s", typed, unranked, byPeriod)
	}
	for name, c := range map[string]struct {
		fails func(question string) bool
		want  string
	}{
		"for the period":   {inPeriod, typed},
		"for the question": {func(q string) bool { return !inPeriod(q) }, unranked},
		"for both":         {func(string) bool { return true }, unranked},
	} {
		h := e.handler(t, true, "embed", "purpose", "rerank") // a row that failed rests
		e.onRerank = func(question string, _ *http.Request) int {
			if c.fails(question) {
				return http.StatusInternalServerError
			}
			return 0
		}
		if _, _, got := e.answerOf(ctx, t, h, 0.7); got != c.want {
			t.Errorf("the reranker fails %s: answered\n%s\nwant\n%s", name, got, c.want)
		}
	}
	e.onRerank = nil

	// The fusion fails for the terms of the period alone.
	days := make([]string, 7)
	for i := range days {
		days[i] = e.day(i)
	}
	terms := strings.Join(days, " OR ")
	h = e.handler(t, true, "embed", "purpose", "rerank") // the access log of the calls above still reads the old one's pool
	h.pool = failingPool(t, e.pool, func(q pgx.TraceQueryStartData) bool {
		return slices.ContainsFunc(q.Args, func(a any) bool {
			s, ok := a.(*string)
			return a == terms || ok && s != nil && *s == terms
		})
	})
	for _, p := range []float64{0.7, 1} {
		if _, asked, got := e.answerOf(ctx, t, h, p); got != typed || !reflect.DeepEqual(asked, []string{readingQuestion}) {
			t.Errorf("p=%v, the fusion of the period fails: the reranker was asked %q, answered\n%s\nwant\n%s", p, asked, got, typed)
		}
	}
}

// TestQueryPeriodNothingSpeaksOf: where no candidate speaks of a day of the
// period, the question is ranked as typed however sure the model is that it
// asks for it. A block counts by the days it speaks of: a review made after
// the period does, a block made in it that names another day does not, and
// neither does one the reranker is not asked about.
func TestQueryPeriodNothingSpeaksOf(t *testing.T) {
	e := newPeriodEnv(t)
	e.asTyped = -4
	h := e.handler(t, true, "embed", "purpose", "rerank")
	ctx := t.Context()
	const question = "Release vorletzte Woche"
	inPeriod := question + " (" + e.day(-7) + " – " + e.day(-1) + ")"
	_, _, typed := e.answerTo(ctx, t, h, question, 0)
	emptyPeriod := func(when string) {
		t.Helper()
		for _, p := range []float64{0.7, 1} {
			if _, asked, got := e.answerTo(ctx, t, h, question, p); got != typed || !reflect.DeepEqual(asked, []string{question}) {
				t.Errorf("%s, p=%v: the reranker was asked %q, answered\n%s\nwant\n%s", when, p, asked, got, typed)
			}
		}
	}
	emptyPeriod("no block of the period")
	if _, err := e.pool.Exec(ctx, `UPDATE context_blocks SET created_at = $1 WHERE title = 'Release old 0'`, e.monday.AddDate(0, 0, -5)); err != nil {
		t.Fatal(err)
	}
	emptyPeriod("a block made in the period that speaks of another day")

	b, err := store.UpsertBlock(ctx, e.pool, "learnings", "Rückblick", "Am "+e.monday.AddDate(0, 0, -5).Format("02.01.2006")+" fiel eine Auslieferung aus.",
		nil, nil, titleFloorScope, true, store.SensitivityWrite{}, "knowledge")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.StoreEmbedding(ctx, e.pool, b.ID, "stub-tf507", titleFloorVec(0.30, 30)); err != nil {
		t.Fatal(err)
	}
	sources, asked, _ := e.answerTo(ctx, t, h, question, 1)
	if !reflect.DeepEqual(asked, []string{inPeriod}) || sourceID(t, sources[0]) != b.ID {
		t.Errorf("a review made later: the reranker was asked %q, the answer is led by %s; want %q and the review", asked, sources[0], inPeriod)
	}
	h.cfg.Snapshot().Rerank.MaxDocs = 3
	if _, asked, _ := e.answerTo(ctx, t, h, question, 1); !reflect.DeepEqual(asked, []string{question}) {
		t.Errorf("a review the reranker is not asked about: it was asked %q, want the question as typed", asked)
	}

	// The dates of the candidates cannot be read, and the period has some.
	h = e.handler(t, true, "embed", "purpose", "rerank")
	h.pool = failingPool(t, e.pool, func(q pgx.TraceQueryStartData) bool { return strings.Contains(q.SQL, "SELECT id, content_times") })
	if _, asked, _ := e.answerOf(ctx, t, h, 1); !reflect.DeepEqual(asked, []string{readingQuestion}) {
		t.Errorf("unreadable dates: the reranker was asked %q, want the question as typed", asked)
	}
}

// failingPool is pool with every statement cancelled that fails says.
func failingPool(t *testing.T, pool *pgxpool.Pool, fails func(pgx.TraceQueryStartData) bool) *pgxpool.Pool {
	t.Helper()
	cfg := pool.Config()
	cfg.ConnConfig.Tracer = failingTracer(fails)
	p, err := pgxpool.NewWithConfig(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(p.Close)
	return p
}

type failingTracer func(pgx.TraceQueryStartData) bool

func (f failingTracer) TraceQueryStart(ctx context.Context, _ *pgx.Conn, q pgx.TraceQueryStartData) context.Context {
	if !f(q) {
		return ctx
	}
	ended, cancel := context.WithCancel(ctx)
	cancel()
	return ended
}

func (failingTracer) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}
