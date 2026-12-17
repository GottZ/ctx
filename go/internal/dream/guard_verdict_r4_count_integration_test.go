//go:build integration

package dream

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/blocktype"
	"github.com/GottZ/ctx/internal/llm"
	"github.com/GottZ/ctx/internal/llmlog"
	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

const (
	gvR4X1 = "019f0000-0000-7000-8000-0000000000e1"
	gvR4X2 = "019f0000-0000-7000-8000-0000000000e2"
)

// gvR4Fillers are three blocks nearer to X1/X2 than N (cosine 0.5, below
// the review threshold), so X2's prompt shows them, not N, among its
// neighbours: a credentials neighbour would raise X2's sensitivity too.
var gvR4Fillers = []string{"019f0000-0000-7000-8000-0000000000f1", "019f0000-0000-7000-8000-0000000000f2", "019f0000-0000-7000-8000-0000000000f3"}

// TestGuardVerdictR4_F2_OnlyARequestAModelMayHaveGotCounts: a refused
// connection and an answer 401/403/404 reach no model; such attempts pause
// the block uncounted. A 500 may come from a model that got the request:
// it counts.
func TestGuardVerdictR4_F2_OnlyARequestAModelMayHaveGotCounts(t *testing.T) {
	ctx := context.Background()
	set := blocktype.NewRegistry().Snapshot()
	opts := GuardVerdictOptions{Batch: 10, Candidates: 3, EfSearch: 800}
	status := func(code int) string {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			w.WriteHeader(code)
			_, _ = io.WriteString(w, `{"error":"x"}`)
		}))
		t.Cleanup(srv.Close)
		return srv.URL
	}
	refused := httptest.NewServer(nil)
	refusedURL := refused.URL
	refused.Close()
	for _, tc := range []struct {
		name    string
		url     string
		counted bool
	}{
		{"connection refused", refusedURL, false},
		{"401", status(401), false},
		{"403", status(403), false},
		{"404", status(404), false},
		{"500", status(500), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pool := testdb.SetupTestDB(t)
			gvSeed(t, pool)
			r := gvR2HTTPRouter(tc.url)
			for i := 0; i < 3; i++ {
				gvR2Due(t, pool, gvNew)
				if _, err := RunGuardVerdicts(ctx, pool, r, set, []string{"private"}, opts); err != nil {
					t.Fatal(err)
				}
			}
			w := gvR2Waiting(t, pool, gvNew)
			if tc.counted && w.attempts != 3 {
				t.Errorf("%s: %d attempts counted, want 3 (a model may have got the request)", tc.name, w.attempts)
			}
			if !tc.counted && (w.attempts != 0 || w.retry == "" || w.deferred != "no_backend") {
				t.Errorf("%s: wait %+v — want paused as no_backend, no attempt counted", tc.name, w)
			}
		})
	}
}

// TestGuardVerdictR4_F3_AnUnaskedBlockNeitherLeadsThePickNorWritesLogRows:
// N may be seen by no backend of the chain; X2, flagged later, could be
// judged. Passes of one block each, N due again every time: N must not take
// every slot (X2 is judged), its pause grows with each wait, and the waits
// write no llmlog rows.
func TestGuardVerdictR4_F3_AnUnaskedBlockNeitherLeadsThePickNorWritesLogRows(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	set := blocktype.NewRegistry().Snapshot()
	gvSeed(t, pool)
	t0 := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	gvInsert(t, pool, gvR4X1, "private", "Zweites Thema alt", "Der Importdienst nutzt drei Knoten; gemessen am 2. Dezember.", gvVec(5), t0)
	gvInsert(t, pool, gvR4X2, "private", "Zweites Thema neu", "Gemessen am 2. Dezember: drei Knoten. Neu: vier ab Januar.", gvVec(5), t0.Add(24*time.Hour))
	for i, id := range gvR4Fillers {
		v := gvVec(5)
		v[5], v[10+i] = 0.5, 0.866
		gvInsert(t, pool, id, "private", "Nachbar "+id[len(id)-2:], "Ein anderer Gegenstand im Umfeld des Importdienstes.", v, t0)
	}
	gvR2Batch(t, pool)
	gvR2Keep(t, pool, gvR4X1)
	for id, at := range map[string]string{gvNew: "2026-12-01T00:00:00Z", gvR4X2: "2026-12-02T00:00:00Z"} {
		if _, err := pool.Exec(ctx, `UPDATE context_blocks SET metadata = metadata || jsonb_build_object('guard_checked_at', $2::text) WHERE id = $1::uuid`, id, at); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := pool.Exec(ctx, `UPDATE context_blocks SET sensitivity = 'credentials' WHERE id = $1::uuid`, gvNew); err != nil {
		t.Fatal(err)
	}
	p := backends.NewPool(nil, nil)
	p.SeedSnapshotForTest([]backends.Backend{{ID: "b", Name: "test-backend", Host: "http://x", APIKey: "k", Protocol: "openai",
		Trust: backends.TrustNoCredentials, Locality: "lan", Roles: []string{backends.RoleDream},
		ModelMap: map[string]backends.ModelSpec{"default": {Model: "m"}}, Priority: 100, Enabled: true}})
	router := &Router{Pool: p, Admit: testAdmit()}
	calls := gvR2Seam(t, func(int, string) (*llm.ChatResponse, error) { return gvLetter("F"), nil })
	var logsBefore int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM context_llm_log`).Scan(&logsBefore); err != nil {
		t.Fatal(err)
	}
	var pauses []time.Duration
	for i := 0; i < 6; i++ {
		gvR2Due(t, pool, gvNew)
		if _, err := RunGuardVerdicts(ctx, pool, router, set, []string{"private"}, GuardVerdictOptions{Batch: 1, Candidates: 3, EfSearch: 800}); err != nil {
			t.Fatal(err)
		}
		var at time.Time
		if err := pool.QueryRow(ctx, `SELECT COALESCE((metadata->>'guard_verdict_retry_at')::timestamptz, now()) FROM context_blocks WHERE id = $1::uuid`, gvNew).Scan(&at); err != nil {
			t.Fatal(err)
		}
		pauses = append(pauses, time.Until(at))
	}
	if err := llmlog.Settle(ctx, pool); err != nil {
		t.Fatal(err)
	}
	var logsAfter int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM context_llm_log`).Scan(&logsAfter); err != nil {
		t.Fatal(err)
	}
	if x := gvRead(t, pool, gvR4X2); x.status == "needs_review" || *calls == 0 {
		t.Errorf("six passes of one block: the later block X2 was never judged (%+v, %d calls) — the unasked block took every slot", x, *calls)
	}
	if w := gvR2Waiting(t, pool, gvNew); w.attempts != 0 || w.deferred != "no_backend" {
		t.Errorf("the unasked block: %+v, want no counted attempt, reason no_backend", w)
	}
	if last := pauses[len(pauses)-1]; last < 2*time.Hour {
		t.Errorf("pauses of the unasked block %v: want them to grow (last ≥ 2 h), not stay at the base", pauses)
	}
	if n := logsAfter - logsBefore; n > *calls {
		t.Errorf("%d llmlog rows for %d model calls: the waits without a backend wrote rows", n, *calls)
	}
}

// TestGuardVerdictR4_ARefusedRequestIsGivenUpVisibly (comparison of #642):
// a backend that refuses the request itself — 400, 413, 422, the same on
// every retry of this pair — counts each attempt under its own reason
// (rejected), so the block is given up after 16 and listed as exhausted,
// instead of waiting for good under no_backend.
func TestGuardVerdictR4_ARefusedRequestIsGivenUpVisibly(t *testing.T) {
	ctx := context.Background()
	set := blocktype.NewRegistry().Snapshot()
	opts := GuardVerdictOptions{Batch: 10, Candidates: 3, EfSearch: 800}
	for _, code := range []int{400, 413, 422} {
		t.Run(http.StatusText(code), func(t *testing.T) {
			pool := testdb.SetupTestDB(t)
			gvSeed(t, pool)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)
				w.WriteHeader(code)
				_, _ = io.WriteString(w, `{"error":"prompt is too long"}`)
			}))
			defer srv.Close()
			r := gvR2HTTPRouter(srv.URL)
			for i := 0; i < 20; i++ {
				gvR2Due(t, pool, gvNew)
				if _, err := RunGuardVerdicts(ctx, pool, r, set, []string{"private"}, opts); err != nil {
					t.Fatal(err)
				}
			}
			if w := gvR2Waiting(t, pool, gvNew); w.attempts != 16 || w.deferred != "rejected" {
				t.Fatalf("20 passes against %d: %+v — want 16 counted attempts, reason rejected", code, w)
			}
			l, err := store.GuardList(ctx, pool, []string{"private"}, "", "verdict_exhausted", nil, 50)
			if err != nil || len(l) != 1 {
				t.Fatalf("guard list verdict_exhausted: %+v (%v), want N", l, err)
			}
		})
	}
}
