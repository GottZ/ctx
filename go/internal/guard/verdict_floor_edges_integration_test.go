//go:build integration

package guard_test

import (
	"context"
	"math/rand"
	"slices"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	pgvec "github.com/pgvector/pgvector-go"

	"github.com/GottZ/ctx/internal/blocktype"
	"github.com/GottZ/ctx/internal/guard"
	"github.com/GottZ/ctx/internal/testdb"
)

// vfWithin is vfNear for a band narrower than its steps: fresh directions at
// the middle of [lo, hi), until the rounding of halfvec lands one in it.
func vfWithin(t *testing.T, pool *pgxpool.Pool, rng *rand.Rand, n []float32, lo, hi float64) []float32 {
	t.Helper()
	for range 20000 {
		v := epNear(rng, n, (lo+hi)/2)
		var raw float64
		if err := pool.QueryRow(context.Background(), vfCosineSQL, pgvec.NewVector(n), pgvec.NewVector(v)).Scan(&raw); err != nil {
			t.Fatal(err)
		}
		if raw >= lo && raw < hi {
			return v
		}
	}
	t.Fatalf("no vector with a cosine in [%v, %v) found", lo, hi)
	return nil
}

// TestVerdictCandidatesAtTheEdgesOfTheFloor holds the three edges issue #764
// left of its point 7, on both routes of the query (index and exact): two
// candidates whose cosines round to the same four decimals stand in the order
// of the full ones; a vector without length, whose cosine is NaN and passes
// every threshold, is no candidate; and a floor of more than six significant
// digits is the one the batch compares with (a real read as its decimal), so
// no cosine is "clean" there and a candidate here.
func TestVerdictCandidatesAtTheEdgesOfTheFloor(t *testing.T) {
	const (
		model = "vfe764-model"
		// The batch compares fine as asBatch.
		fine, asBatch = 0.9345796, 0.934580
	)
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	rng := rand.New(rand.NewSource(7640))

	nVec := epVec(rng)
	n := vfWrite(t, pool, "vfe764 n", model, nVec)
	// Written nearer last, so that neither the insertion nor the id gives the order.
	farther := vfWrite(t, pool, "vfe764 farther", model, vfNear(t, pool, rng, nVec, 0.95011, 0.95012))
	nearer := vfWrite(t, pool, "vfe764 nearer", model, vfNear(t, pool, rng, nVec, 0.95013, 0.95014))
	between := vfWrite(t, pool, "vfe764 between", model, vfWithin(t, pool, rng, nVec, fine, asBatch))
	empty := vfWrite(t, pool, "vfe764 empty", model, make([]float32, 1024))

	for _, id := range []string{farther, nearer} {
		if _, rounded := vfStored(t, pool, n, id); rounded != 0.9501 {
			t.Fatalf("fixture %s rounds to %v, want 0.9501", id, rounded)
		}
	}
	if raw, _ := vfStored(t, pool, n, between); raw < fine || raw >= asBatch {
		t.Fatalf("fixture between: cosine %v, want in [%v, %v)", raw, fine, asBatch)
	}

	set := blocktype.NewRegistry().Snapshot()
	for _, exactMax := range []int{0, 400} {
		for _, tc := range []struct {
			floor float64
			want  []string
		}{
			{0.95, []string{nearer, farther}},
			{fine, []string{nearer, farther}},
			{0.93457, []string{nearer, farther, between}},
		} {
			cands, err := guard.VerdictCandidates(ctx, pool, set, n, 5, 800, exactMax, tc.floor, nil)
			if err != nil {
				t.Fatalf("exact limit %d, floor %v: %v", exactMax, tc.floor, err)
			}
			got := make([]string, len(cands))
			for i, c := range cands {
				got[i] = c.ID
			}
			if !slices.Equal(got, tc.want) {
				t.Errorf("exact limit %d, floor %v: candidates %v, want %v (nearer %s, farther %s, between %s, empty %s)",
					exactMax, tc.floor, got, tc.want, nearer, farther, between, empty)
			}
		}
	}
}
