//go:build integration

package dream

import (
	"context"
	"math"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/blocktype"
	"github.com/GottZ/ctx/internal/embedmigration"
	"github.com/GottZ/ctx/internal/guard"
	"github.com/GottZ/ctx/internal/testdb"
)

// Migration 202: the verdict pass reads its candidate floor — the review
// threshold of the block's type — from the serving embedding model, as the
// guard batch does; on a model without calibration it judges nothing and its
// blocks wait until a calibration is written.
//
//	go test -tags=integration ./internal/dream/ -run TestGuardVerdictServingModel -count=1 -v

// gvServe registers model (with cal when given) and makes it the serving
// model through the swap's own call, the stored vectors labelled with it.
func gvServe(t *testing.T, pool *pgxpool.Pool, model string, cal *embedmigration.GuardCalibration) {
	t.Helper()
	ctx := context.Background()
	if _, err := embedmigration.RegisterModel(ctx, pool, embedmigration.ModelParams{
		ModelKey: model, Family: "test", NativeDims: 1024, StoredDims: 1024}, nil); err != nil {
		t.Fatalf("register %s: %v", model, err)
	}
	if cal != nil {
		if err := embedmigration.SetCalibration(ctx, pool, model, &embedmigration.Calibration{Guard: cal}); err != nil {
			t.Fatal(err)
		}
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := embedmigration.SwitchServing(ctx, tx, model); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	// The vectors of the serving column carry the model the pointer now
	// names, as a swap leaves them (issue #651, point 1: the pass reads in
	// that model's space only).
	if _, err := pool.Exec(ctx, `UPDATE context_blocks SET embed_model = $1 WHERE embedding IS NOT NULL`, model); err != nil {
		t.Fatal(err)
	}
}

// gvSeedAt writes an older block and a newer one at cosine sim to it, flags
// both through the guard batch in llm mode (no model named yet: review 0.92)
// and resolves the older one, so the pass judges the newer block only.
func gvSeedAt(t *testing.T, pool *pgxpool.Pool, sim float64) {
	t.Helper()
	ctx := context.Background()
	t0 := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	nv := make([]float32, 1024)
	nv[0], nv[1] = float32(sim), float32(math.Sqrt(1-sim*sim))
	gvInsert(t, pool, gvOld, "private", "Messung Guard", "Die Schwelle liegt bei 0,98; gemessen am 1. Dezember.", gvVec(0), t0)
	gvInsert(t, pool, gvNew, "private", "Messung Guard neu", "Gemessen am 1. Dezember: Schwelle 0,98. Neu: harrier braucht 0,995.", nv, t0.Add(24*time.Hour))
	if _, err := guard.RunGuardBatch(ctx, pool, blocktype.NewRegistry().Snapshot(), 10,
		guard.Search{EfSearch: 800, ExactMaxCandidates: 400, LLMVerdict: true}); err != nil {
		t.Fatalf("guard batch: %v", err)
	}
	if n := gvRead(t, pool, gvNew); n.status != "needs_review" {
		t.Fatalf("fixture: N after the batch = %+v, want needs_review", n)
	}
	if _, err := pool.Exec(ctx, `UPDATE context_blocks SET metadata = metadata || '{"guard_resolution":"keep"}' WHERE id = $1::uuid`, gvOld); err != nil {
		t.Fatal(err)
	}
}

func TestGuardVerdictServingModel(t *testing.T) {
	f := func(v float64) *float64 { return &v }
	t.Run("the candidate floor is the serving model's review threshold", func(t *testing.T) {
		for _, c := range []struct {
			name   string
			review float64
			calls  bool
		}{
			{"review 0.92: the 0.93 neighbour is a candidate", 0.92, true},
			{"review 0.935: it is not", 0.935, false},
		} {
			t.Run(c.name, func(t *testing.T) {
				pool := testdb.SetupTestDB(t)
				gvSeedAt(t, pool, 0.93)
				gvServe(t, pool, "vf-model", &embedmigration.GuardCalibration{ThresholdDuplicate: 0.99, ThresholdReview: c.review,
					Types: map[string]embedmigration.TypeCalibration{"issue": {ThresholdReview: f(c.review)}}})
				calls, _ := gvSeam(t, gvLetter("D"))
				st := gvRun(t, pool)
				if got := len(*calls) > 0; got != c.calls {
					t.Errorf("model asked = %v (%d calls, stats %+v), want %v", got, len(*calls), st, c.calls)
				}
				if !c.calls {
					if n := gvRead(t, pool, gvNew); n.status != "clean" {
						t.Errorf("N without a candidate above the floor: %+v, want clean", n)
					}
				}
			})
		}
	})
	t.Run("a model without calibration judges nothing until one is written", func(t *testing.T) {
		pool := testdb.SetupTestDB(t)
		gvSeedAt(t, pool, 1)
		gvServe(t, pool, "vf-bare", nil)
		calls, _ := gvSeam(t, gvLetter("D"))
		st := gvRun(t, pool)
		if st.Picked != 0 || len(*calls) != 0 {
			t.Fatalf("pass on an uncalibrated model: stats %+v, %d calls; want nothing picked, no call", st, len(*calls))
		}
		if n := gvRead(t, pool, gvNew); n.status != "needs_review" || n.verdict != "" || n.retryAt {
			t.Fatalf("N after the pass: %+v, want waiting, untouched", n)
		}
		if err := embedmigration.SetCalibration(context.Background(), pool, "vf-bare", &embedmigration.Calibration{
			Guard: blocktype.ShippedGuardCalibration()}); err != nil {
			t.Fatal(err)
		}
		st = gvRun(t, pool)
		if st.Picked != 1 || len(*calls) == 0 {
			t.Errorf("pass after the calibration: stats %+v, %d calls; want N judged", st, len(*calls))
		}
	})
}
