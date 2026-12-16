//go:build integration

package dream

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/blocktype"
	"github.com/GottZ/ctx/internal/llm"
	"github.com/GottZ/ctx/internal/testdb"
)

// TestGuardVerdictR4_CandidatesAreChosenBeforeTheLimit (review of #641):
// N's nearest neighbours are seven blocks of another scope of the tenant —
// none may be a candidate — and C, in N's scope above the review threshold,
// stands behind them. C is judged; before, the candidates were filtered out
// of the first Candidates+3 neighbours and N went clean without a verdict.
func TestGuardVerdictR4_CandidatesAreChosenBeforeTheLimit(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	t0 := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	c := gvVec(0)
	c[0], c[1] = 0.95, 0.3122
	gvInsert(t, pool, gvOld, "private", "Messung Guard", "Die Schwelle liegt bei 0,98; gemessen am 1. Dezember.", c, t0)
	for i := 0; i < 7; i++ {
		v := gvVec(0)
		v[0], v[20+i] = 0.9995, 0.0316
		gvInsert(t, pool, fmt.Sprintf("019f0000-0000-7000-8000-0000000001%02d", i), "work", fmt.Sprintf("Anderer Scope %d", i), "Etwas im Scope work.", v, t0)
	}
	gvInsert(t, pool, gvNew, "private", "Messung Guard neu", "Gemessen am 1. Dezember: Schwelle 0,98. Neu: harrier braucht 0,995.", gvVec(0), t0.Add(24*time.Hour))
	if _, err := pool.Exec(ctx, `UPDATE context_blocks SET guard_status = 'needs_review', metadata = '{"guard_status":"needs_review"}' WHERE id = $1::uuid`, gvNew); err != nil {
		t.Fatal(err)
	}
	var judged []string
	calls := gvR2Seam(t, func(_ int, usr string) (*llm.ChatResponse, error) {
		judged = append(judged, usr)
		return gvLetter("F"), nil
	})
	gvRun(t, pool)
	if *calls == 0 || !strings.Contains(judged[0], "Titel: Messung Guard\n") {
		t.Fatalf("C (in N's scope, above the threshold, behind seven neighbours of another scope) was not judged: %d calls", *calls)
	}
	if n := gvRead(t, pool, gvNew); n.verdict != "distinct" {
		t.Fatalf("N: %+v, want the model's verdict on C", n)
	}
}

// TestGuardVerdictR4_ASmallScopeIsSearchedExactly: C (cosine 0.95) in N's
// scope behind 1 000 nearer blocks of another scope in random directions —
// the HNSW graph has no path to C (measured: no setting of the index scan
// finds it). N's scope is small, so its candidates are searched exactly and
// C is judged.
func TestGuardVerdictR4_ASmallScopeIsSearchedExactly(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	t0 := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	c := gvVec(0)
	c[0], c[1] = 0.95, 0.3122
	gvInsert(t, pool, gvOld, "private", "Messung Guard", "Die Schwelle liegt bei 0,98; gemessen am 1. Dezember.", c, t0)
	gvInsert(t, pool, gvNew, "private", "Messung Guard neu", "Gemessen am 1. Dezember: Schwelle 0,98. Neu: harrier braucht 0,995.", gvVec(0), t0.Add(24*time.Hour))
	if _, err := pool.Exec(ctx, `INSERT INTO context_blocks (category, title, content, scope, embedding, lifecycle_state, sensitivity)
		SELECT 'learnings', 'w' || g, 'w', 'work',
		       (SELECT array_agg(CASE WHEN j = 1 THEN 0.97 ELSE (random() - 0.5) * 0.02632 END ORDER BY j) FROM generate_series(1, 1024) j WHERE g > 0)::vector,
		       'knowledge', 'internal' FROM generate_series(1, 1000) g`); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE context_blocks SET guard_status = 'needs_review', metadata = '{"guard_status":"needs_review"}' WHERE id = $1::uuid`, gvNew); err != nil {
		t.Fatal(err)
	}
	calls := gvR2Seam(t, func(int, string) (*llm.ChatResponse, error) { return gvLetter("F"), nil })
	if _, err := RunGuardVerdicts(ctx, pool, newTestRouter(), blocktype.NewRegistry().Snapshot(), []string{"private"},
		GuardVerdictOptions{Batch: 10, Candidates: 3, EfSearch: 800, ExactMaxCandidates: 400}); err != nil {
		t.Fatal(err)
	}
	if n := gvRead(t, pool, gvNew); *calls == 0 || n.verdict != "distinct" {
		t.Fatalf("C was not judged: %d calls, N %+v", *calls, n)
	}
}
