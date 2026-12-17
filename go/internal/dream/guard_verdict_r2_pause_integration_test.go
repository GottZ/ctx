//go:build integration

package dream

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	pgvec "github.com/pgvector/pgvector-go"

	"github.com/GottZ/ctx/internal/blocktype"
	"github.com/GottZ/ctx/internal/guard"
	"github.com/GottZ/ctx/internal/llm"
	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

// gvR2Due makes a paused block due again (the pause is the subject of other
// tests; these run passes back to back).
func gvR2Due(t *testing.T, pool *pgxpool.Pool, id string) {
	t.Helper()
	if _, err := pool.Exec(context.Background(), `UPDATE context_blocks SET metadata = metadata - 'guard_verdict_retry_at' WHERE id = $1::uuid`, id); err != nil {
		t.Fatal(err)
	}
}

// TestGuardVerdictR2_B5_EveryFailurePauses: a long run of failures, a backend
// whose error body is cut inside a character, and a verdict whose write fails
// each pause the block — no pass after the first calls the model again at
// once.
func TestGuardVerdictR2_B5_EveryFailurePauses(t *testing.T) {
	ctx := context.Background()
	t.Run("many attempts", func(t *testing.T) {
		pool := testdb.SetupTestDB(t)
		gvSeed(t, pool)
		for _, n := range []int{8, 20, 33, 34, 35, 40, 60, 1100} {
			if _, err := pool.Exec(ctx, `UPDATE context_blocks SET metadata = (metadata || jsonb_build_object('guard_verdict_attempts', $2::int)) - 'guard_verdict_retry_at' WHERE id = $1::uuid`, gvNew, n); err != nil {
				t.Fatal(err)
			}
			if err := guard.DeferVerdict(ctx, pool, gvNew, 15*time.Minute, "backend", true); err != nil {
				t.Errorf("DeferVerdict after %d attempts: %v", n, err)
			}
			if w := gvR2Waiting(t, pool, gvNew); w.retry == "" {
				t.Errorf("no pause after %d attempts", n)
			}
		}
		if _, err := pool.Exec(ctx, `UPDATE context_blocks SET metadata = (metadata || '{"guard_verdict_attempts": 34}') - 'guard_verdict_retry_at' WHERE id = $1::uuid`, gvNew); err != nil {
			t.Fatal(err)
		}
		calls := gvR2Seam(t, func(int, string) (*llm.ChatResponse, error) { return nil, errors.New("down") })
		for i := 0; i < 5; i++ {
			gvRun(t, pool)
		}
		if *calls > 1 {
			t.Errorf("5 passes back to back after 34 attempts: %d model calls, want at most 1", *calls)
		}
	})
	t.Run("error body cut inside a character", func(t *testing.T) {
		pool := testdb.SetupTestDB(t)
		gvSeed(t, pool)
		var mu sync.Mutex
		hits := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			hits++
			mu.Unlock()
			w.WriteHeader(400)
			_, _ = io.WriteString(w, "x"+strings.Repeat("ü", 1000))
		}))
		defer srv.Close()
		set := blocktype.NewRegistry().Snapshot()
		for i := 0; i < 3; i++ {
			if _, err := RunGuardVerdicts(ctx, pool, gvR2HTTPRouter(srv.URL), set, []string{"private"}, GuardVerdictOptions{Batch: 10, Candidates: 3, EfSearch: 800}); err != nil {
				t.Fatal(err)
			}
		}
		// Paused, and not counted: a 400 is a refusal before a model read
		// the prompt (follow-up of #641).
		if w := gvR2Waiting(t, pool, gvNew); hits != 1 || w.attempts != 0 || w.retry == "" {
			t.Errorf("3 passes back to back: %d requests, deferral %+v — want 1 request, paused, uncounted", hits, w)
		}
	})
	t.Run("the verdict's write fails", func(t *testing.T) {
		pool := testdb.SetupTestDB(t)
		gvSeed(t, pool)
		if _, err := pool.Exec(ctx, `ALTER TABLE context_write_log ADD CONSTRAINT r2_no_verdict CHECK (decision NOT LIKE 'verdict_%')`); err != nil {
			t.Fatal(err)
		}
		calls := gvR2Seam(t, func(int, string) (*llm.ChatResponse, error) { return gvLetter("F"), nil })
		for i := 0; i < 5; i++ {
			gvRun(t, pool)
		}
		if w := gvR2Waiting(t, pool, gvNew); *calls != 1 || w.attempts != 1 || w.deferred != "store" {
			t.Errorf("5 passes back to back with a failing write: %d calls, deferral %+v — want 1 call, counted as store", *calls, w)
		}
	})
}

// TestGuardVerdictR2_B6_OnlyTheTextMakesAVerdictStale: a change of C that
// leaves its text, title, type, category and scope as judged (here: its tags,
// on every call) does not stop the verdict; a change of C's content does, and
// that stale write is counted and paused like a failure. A block at the cap
// of attempts is no longer picked.
func TestGuardVerdictR2_B6_OnlyTheTextMakesAVerdictStale(t *testing.T) {
	ctx := context.Background()
	t.Run("tags of C change on every call", func(t *testing.T) {
		pool := testdb.SetupTestDB(t)
		gvSeed(t, pool)
		calls := gvR2Seam(t, func(i int, _ string) (*llm.ChatResponse, error) {
			if _, _, err := store.UpdateBlock(ctx, pool, gvOld, store.UpdateBlockData{Tags: []string{fmt.Sprint("t", i)}}, []string{"private"}); err != nil {
				t.Errorf("tags: %v", err)
			}
			return gvLetter("F"), nil
		})
		st := gvRun(t, pool)
		if n := gvRead(t, pool, gvNew); *calls != 1 || st.Stale != 0 || n.status != "clean" || n.verdict != guard.VerdictDistinct {
			t.Fatalf("after one pass: %d calls, stats %+v, N %+v — want the verdict written", *calls, st, n)
		}
	})
	t.Run("content of C changes on every call", func(t *testing.T) {
		pool := testdb.SetupTestDB(t)
		gvSeed(t, pool)
		calls := gvR2Seam(t, func(i int, _ string) (*llm.ChatResponse, error) {
			c := fmt.Sprintf("Die Schwelle liegt bei 0,98; Nachtrag %d.", i)
			if _, _, err := store.UpdateBlock(ctx, pool, gvOld, store.UpdateBlockData{Content: &c}, []string{"private"}); err != nil {
				t.Errorf("content: %v", err)
			}
			if _, err := pool.Exec(ctx, `UPDATE context_blocks SET embedding = $2, embedding_stale = false WHERE id = $1::uuid`, gvOld, pgvec.NewVector(gvVec(0))); err != nil {
				t.Errorf("vector: %v", err)
			}
			return gvLetter("F"), nil
		})
		gvRun(t, pool)
		w1 := gvR2Waiting(t, pool, gvNew)
		if gvRun(t, pool).Picked != 0 {
			t.Errorf("a stale block was picked again at once")
		}
		gvR2Due(t, pool, gvNew)
		gvRun(t, pool)
		w2 := gvR2Waiting(t, pool, gvNew)
		if w1.attempts != 1 || w2.attempts != 2 || w1.deferred != "stale" || w1.retry == "" || *calls != 2 {
			t.Fatalf("two stale writes: %+v then %+v after %d calls — want counted, paused, code stale", w1, w2, *calls)
		}
	})
	t.Run("a block at the cap is not picked", func(t *testing.T) {
		pool := testdb.SetupTestDB(t)
		gvSeed(t, pool)
		if _, err := pool.Exec(ctx, `UPDATE context_blocks SET metadata = (metadata || '{"guard_verdict_attempts": 1000}') - 'guard_verdict_retry_at' WHERE id = $1::uuid`, gvNew); err != nil {
			t.Fatal(err)
		}
		calls := gvR2Seam(t, func(int, string) (*llm.ChatResponse, error) { return gvLetter("F"), nil })
		if st := gvRun(t, pool); st.Picked != 0 || *calls != 0 {
			t.Fatalf("a block after 1000 attempts was judged again: %+v, %d calls", st, *calls)
		}
		if n := gvRead(t, pool, gvNew); n.archived || n.status != "needs_review" {
			t.Fatalf("a block at the cap must stay waiting and visible: %+v", n)
		}
	})
}
