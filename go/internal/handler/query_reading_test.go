package handler

import (
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/auth"
	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/config"
	"github.com/GottZ/ctx/internal/llm"
	"github.com/GottZ/ctx/internal/rrf"
)

// TestSharedResults: the first places come from the period, the rest from the
// question as typed in its order, each block once and with the scores of the
// reading that put it there.
func TestSharedResults(t *testing.T) {
	list := func(score float64, ids string) []rrf.SearchResult {
		var rs []rrf.SearchResult
		for _, id := range strings.Fields(ids) {
			rs = append(rs, rrf.SearchResult{ID: id, RRFScore: score, RRFScoreOriginal: &score})
		}
		return rs
	}
	for name, c := range map[string]struct {
		period, typed string
		places        int
		want          string // ids, those of the period in capitals
	}{
		"two places":                      {"a b c d", "e f g a", 2, "A B e f g C D"},
		"a block of both":                 {"a b c d", "b e a f", 2, "A B e f C D"},
		"it stands first where it is due": {"c b a", "a b c", 1, "C a b"},
		"no place":                        {"a b", "c d", 0, "c d A B"},
		"the question alone has too few":  {"a b c d", "a", 2, "A B C D"},
		"the period has too few":          {"a", "b c", 3, "A b c"},
		"the period has none":             {"", "b c", 3, "b c"},
	} {
		got := ""
		for _, r := range sharedResults(list(1, c.period), list(2, c.typed), c.places) {
			id := r.ID
			if *r.RRFScoreOriginal == 1 {
				id = strings.ToUpper(id)
			}
			if r.RRFScore != *r.RRFScoreOriginal {
				t.Errorf("%s: %s has scores of two readings", name, id)
			}
			got += id + " "
		}
		if got = strings.TrimSpace(got); got != c.want {
			t.Errorf("%s: %q, want %q", name, got, c.want)
		}
	}
}

// TestTogether: two readings run at the same time, and a panic of either
// reaches the caller after both are done.
func TestTogether(t *testing.T) {
	a, b := &reading{terms: "a"}, &reading{terms: "b"}
	var met sync.WaitGroup
	met.Add(2)
	done := make(chan struct{})
	go func() { together(func(*reading) { met.Done(); met.Wait() }, a, b); close(done) }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the second reading waits for the first")
	}

	for _, rs := range [][]*reading{{a}, {a, b}, {b, a}} {
		var mu sync.Mutex
		var done []string
		func() {
			defer func() {
				if rec := recover(); rec == nil || len(rs) > 1 && !strings.Contains(rec.(error).Error(), "gone") {
					t.Errorf("%d readings: recovered %v, want the panic", len(rs), rec)
				}
			}()
			together(func(r *reading) {
				mu.Lock()
				done = append(done, r.terms)
				mu.Unlock()
				if r == a {
					panic("gone")
				}
			}, rs...)
		}()
		if slices.Sort(done); len(done) != len(rs) {
			t.Errorf("%d readings: %v ran", len(rs), done)
		}
	}
}

// TestTemporalJudgeIsTheCallers: the judgements of a question's time run for
// its caller, under the caller's quota and the handler's admission.
func TestTemporalJudgeIsTheCallers(t *testing.T) {
	h := &QueryHandler{backendPool: backends.NewPool(nil, nil), quota: backends.NewQuotaAccountant(nil, 0), admitter: snapshotTestAdmitter(t)}
	cfg := &config.Config{}
	cfg.Pool.ExternalNumCtxFallback = 4096
	got := h.temporalJudge(&auth.AuthResult{ApiKeyID: "key", HomeScope: "home", ReadScopes: []string{"home", "other"}}, cfg)
	want := llm.TemporalJudge{Pool: h.backendPool, Quota: h.quota, QuotaScope: "home", APIKeyID: "key", WindowFallback: 4096, Adm: h.admission()}
	if got != want {
		t.Errorf("the judge is %+v, want %+v", got, want)
	}
}
