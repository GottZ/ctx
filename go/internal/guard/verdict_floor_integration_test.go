//go:build integration

// Issue #764, point 7: the LLM verdict's candidate query compares the full
// cosine with the candidate floor (the type's review threshold), and rounds
// it to four decimals only for the row it returns — the value the block's
// metadata and the audit row record. Rounded before the comparison, a
// candidate below the floor passed it (0.93497 rounds to 0.9350 and met a
// floor of 0.935, the live calibration of harrier-oss-v1-0.6b) and was put
// before the model, which can archive the block against it; and with a floor
// of more than four decimals,
// which a calibration may carry, a candidate at or above it fell out (0.93453
// rounds to 0.9345, below 0.93452).
//
// The cosines are the ones the query computes (halfvec(1024)), measured for
// each fixture vector before it is written and again from the stored rows;
// the fixtures go through the production write path (store.UpsertBlock,
// store.StoreEmbedding). Both routes of the query (the HNSW index, and exact
// for a small scope), with and without a serving model (the statement bound
// to the model's labels, issue #651 point 1).
//
//	go test -tags=integration ./internal/guard/ -run TestVerdictCandidatesCompareTheUnroundedCosine -count=1 -v
package guard_test

import (
	"context"
	"math/rand"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	pgvec "github.com/pgvector/pgvector-go"

	"github.com/GottZ/ctx/internal/blocktype"
	"github.com/GottZ/ctx/internal/embedmigration"
	"github.com/GottZ/ctx/internal/guard"
	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

// vfCosineSQL is the cosine of the guard's statements, between two vectors.
const vfCosineSQL = `SELECT 1 - ($1::vector(1024)::halfvec(1024) <=> $2::vector(1024)::halfvec(1024))`

// vfNear returns a vector whose cosine to n, as the guard computes it, lies in
// [lo, hi): it walks the cosine before the halfvec cast across the band and a
// little beyond, a fresh direction at every step, and measures each candidate.
func vfNear(t *testing.T, pool *pgxpool.Pool, rng *rand.Rand, n []float32, lo, hi float64) []float32 {
	t.Helper()
	ctx := context.Background()
	const step = 0.000002
	for c := lo - 0.0002; c < hi+0.0002; c += step {
		v := epNear(rng, n, c)
		var raw float64
		if err := pool.QueryRow(ctx, vfCosineSQL, pgvec.NewVector(n), pgvec.NewVector(v)).Scan(&raw); err != nil {
			t.Fatal(err)
		}
		if raw >= lo && raw < hi {
			return v
		}
	}
	t.Fatalf("no vector with a cosine in [%v, %v) found", lo, hi)
	return nil
}

// vfWrite stores a knowledge block of scope private with its vector of model.
func vfWrite(t *testing.T, pool *pgxpool.Pool, title, model string, vec []float32) string {
	t.Helper()
	ctx := context.Background()
	b, err := store.UpsertBlock(ctx, pool, "vf764", title, "body of "+title, nil, nil,
		"private", true, store.SensitivityWrite{}, "knowledge")
	if err != nil {
		t.Fatalf("upsert %q: %v", title, err)
	}
	if err := store.StoreEmbedding(ctx, pool, b.ID, model, vec); err != nil {
		t.Fatalf("embed %q: %v", title, err)
	}
	return b.ID
}

// vfStored reads the full cosine of two stored blocks and its four-decimal
// rounding, as the guard's statements compute them.
func vfStored(t *testing.T, pool *pgxpool.Pool, a, b string) (raw, rounded float64) {
	t.Helper()
	if err := pool.QueryRow(context.Background(),
		`SELECT s, round(s::numeric, 4)::float8 FROM (
		   SELECT 1 - (x.embedding::halfvec(1024) <=> y.embedding::halfvec(1024)) AS s
		     FROM context_blocks x, context_blocks y WHERE x.id = $1::uuid AND y.id = $2::uuid) q`,
		a, b).Scan(&raw, &rounded); err != nil {
		t.Fatal(err)
	}
	return raw, rounded
}

func TestVerdictCandidatesCompareTheUnroundedCosine(t *testing.T) {
	const (
		model    = "vf764-model"
		liveRev  = 0.935   // harrier-oss-v1-0.6b's review threshold, live since 2026-12-17
		fineRev  = 0.93452 // a review threshold of five decimals, which Validate accepts
		belowLo  = 0.93495 // [belowLo, liveRev): below 0.935, rounds to 0.9350
		atLo     = 0.93452 // [atLo, atHi): at or above 0.93452, rounds to 0.9345
		atHi     = 0.93455
		farAbove = 0.97
	)
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	rng := rand.New(rand.NewSource(764))

	nVec := epVec(rng)
	n := vfWrite(t, pool, "vf764 n", model, nVec)
	below := vfWrite(t, pool, "vf764 below", model, vfNear(t, pool, rng, nVec, belowLo, liveRev))
	at := vfWrite(t, pool, "vf764 at", model, vfNear(t, pool, rng, nVec, atLo, atHi))
	far := vfWrite(t, pool, "vf764 far", model, vfNear(t, pool, rng, nVec, farAbove-0.005, farAbove+0.005))

	// The fixture as stored: each candidate in its band, and the bands are
	// the ones rounding moves across the floors.
	for _, c := range []struct {
		id      string
		lo, hi  float64
		rounded float64
	}{{below, belowLo, liveRev, 0.935}, {at, atLo, atHi, 0.9345}} {
		raw, rounded := vfStored(t, pool, n, c.id)
		if raw < c.lo || raw >= c.hi || rounded != c.rounded {
			t.Fatalf("fixture %s: cosine %v (rounded %v), want in [%v, %v) rounding to %v", c.id, raw, rounded, c.lo, c.hi, c.rounded)
		}
	}

	check := func(t *testing.T, set *blocktype.Set, label string) {
		t.Helper()
		for _, exactMax := range []int{0, 400} {
			for _, tc := range []struct {
				floor float64
				want  []string // most similar first
			}{
				// below's cosine is under 0.935: no candidate (rounded, it passed).
				{liveRev, []string{far}},
				// at's cosine is at or above 0.93452: a candidate (rounded, it fell out).
				{fineRev, []string{far, below, at}},
			} {
				cands, err := guard.VerdictCandidates(ctx, pool, set, n, 5, 800, exactMax, tc.floor, nil)
				if err != nil {
					t.Fatalf("%s, exact limit %d, floor %v: %v", label, exactMax, tc.floor, err)
				}
				got := make([]string, len(cands))
				for i, c := range cands {
					got[i] = c.ID
					// The row still carries the cosine rounded to four
					// decimals: what the block's metadata and the audit row record.
					if _, rounded := vfStored(t, pool, n, c.ID); c.Similarity != rounded {
						t.Errorf("%s, exact limit %d, floor %v: similarity of %s = %v, want %v (four decimals)",
							label, exactMax, tc.floor, c.ID, c.Similarity, rounded)
					}
				}
				if len(got) != len(tc.want) {
					t.Errorf("%s, exact limit %d, floor %v: candidates %v, want %v (far %s, below %s, at %s)",
						label, exactMax, tc.floor, got, tc.want, far, below, at)
					continue
				}
				for i := range got {
					if got[i] != tc.want[i] {
						t.Errorf("%s, exact limit %d, floor %v: candidates %v, want %v (far %s, below %s, at %s)",
							label, exactMax, tc.floor, got, tc.want, far, below, at)
						break
					}
				}
			}
		}
	}

	// Without a serving model: the statements without labels.
	check(t, blocktype.NewRegistry().Snapshot(), "no serving model")

	// Bound to a serving model: the statements among its labels.
	cal := &embedmigration.Calibration{Guard: &embedmigration.GuardCalibration{
		ThresholdDuplicate: 0.995, ThresholdReview: liveRev}, Source: "test"}
	servingRegister(t, pool, model, cal)
	servingSwitch(t, pool, model)
	bound, err := guard.BindServing(ctx, pool, blocktype.NewRegistry().Snapshot())
	if err != nil {
		t.Fatal(err)
	}
	if _, floor := bound.GuardThresholds("knowledge"); floor != liveRev {
		t.Fatalf("bound review threshold = %v, want %v", floor, liveRev)
	}
	check(t, bound, "serving model")
}
