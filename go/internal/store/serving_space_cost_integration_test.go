//go:build integration

// The cost of the serving space check per vector write (harrier W1d),
// measured, not asserted: the write before W1d (one UPDATE) beside the
// checked write (LOCK + isolation in one round trip, ServingModel, UPDATE),
// in the backfill's form (inside a transaction that is open anyway) and in
// the query path's form (on the pool: the checked write opens its own
// transaction), with and without a migration row. Opt-in, it writes a few
// thousand rows:
//
//	CTX_W1D_COST=2000 go test -tags=integration ./internal/store/ -run TestServingSpaceWriteCost -count=1 -v
package store_test

import (
	"context"
	"os"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	pgvec "github.com/pgvector/pgvector-go"

	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

func TestServingSpaceWriteCost_Integration(t *testing.T) {
	n, _ := strconv.Atoi(os.Getenv("CTX_W1D_COST"))
	if n <= 0 {
		t.Skip("measurement: set CTX_W1D_COST=<writes per form>")
	}
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	f := w1dFixture{t: t, pool: pool}
	f.reset()
	ids := make([]string, 64)
	for i := range ids {
		ids[i] = f.block("w1d cost " + strconv.Itoa(i))
	}
	vec := w1dVec()
	const before = `UPDATE context_blocks SET embedding = $2, embed_model = $3, embedding_stale = false WHERE id = $1`

	type form struct {
		name string
		one  func(i int) error
	}
	inTx := func(write func(tx pgx.Tx, id string) error) func(int) error {
		return func(i int) error {
			tx, err := pool.Begin(ctx)
			if err != nil {
				return err
			}
			defer func() { _ = tx.Rollback(ctx) }()
			if err := write(tx, ids[i%len(ids)]); err != nil {
				return err
			}
			return tx.Commit(ctx)
		}
	}
	forms := []form{
		{"pool: UPDATE before W1d", func(i int) error {
			_, err := pool.Exec(ctx, before, ids[i%len(ids)], pgvec.NewVector(vec), w1dFrom)
			return err
		}},
		{"pool: StoreEmbedding (own tx, checked)", func(i int) error {
			return store.StoreEmbedding(ctx, pool, ids[i%len(ids)], w1dFrom, vec)
		}},
		{"tx: UPDATE before W1d (BEGIN+COMMIT)", inTx(func(tx pgx.Tx, id string) error {
			_, err := tx.Exec(ctx, before, id, pgvec.NewVector(vec), w1dFrom)
			return err
		})},
		{"tx: StoreEmbedding (checked, BEGIN+COMMIT)", inTx(func(tx pgx.Tx, id string) error {
			return store.StoreEmbedding(ctx, tx, id, w1dFrom, vec)
		})},
	}
	measure := func(label string) {
		// Interleaved rounds, so drift of the host hits every form alike.
		times := make([][]time.Duration, len(forms))
		for i := 0; i < n; i++ {
			for j, fm := range forms {
				start := time.Now()
				if err := fm.one(i); err != nil {
					t.Fatalf("%s / %s: %v", label, fm.name, err)
				}
				times[j] = append(times[j], time.Since(start))
			}
		}
		for j, fm := range forms {
			d := times[j]
			slices.Sort(d)
			var sum time.Duration
			for _, x := range d {
				sum += x
			}
			t.Logf("COST %-12s %-42s n=%d mean=%6.1fµs p50=%6.1fµs p90=%6.1fµs p99=%6.1fµs", label, fm.name, len(d),
				float64(sum.Microseconds())/float64(len(d)), w1dMicros(d[len(d)/2]), w1dMicros(d[len(d)*9/10]), w1dMicros(d[len(d)*99/100]))
		}
	}
	measure("no migration")
	f.migration("verifying")
	measure("migration")
}

func w1dMicros(d time.Duration) float64 { return float64(d.Nanoseconds()) / 1000 }
