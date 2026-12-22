//go:build integration

package rrf_test

import (
	"context"
	"fmt"
	"math"
	"math/rand"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	pgvec "github.com/pgvector/pgvector-go"

	"github.com/GottZ/ctx/internal/pgxdb"
	"github.com/GottZ/ctx/internal/rrf"
	"github.com/GottZ/ctx/internal/testdb"
)

// TestMeasureEfSearch measures what query.ef_search buys and costs (issue
// #694), through rrf.Search: recall@10 against the exact order and the latency
// of one search, per depth, over one scope that holds nine tenths of the store
// and one that holds a tenth. Depth 0 is the key not set (the statement alone,
// at pgvector's 40); 40 is the same depth set by the key, so the difference
// between the two is the transaction around the statement. The index scans say
// whether the planner took the index: pgvector prices it by the depth, and on a
// small store an exact scan can be cheaper.
//
// The vectors are synthetic. Blocks lie around centres that share a
// low-dimensional space; a query is a block's vector moved by one offset all
// queries share (an instruction in front of the query does that) and by noise.
// How much a depth loses depends on that shape, hence several.
//
//	CTX_EF_SEARCH_MEASURE=1 go test -tags=integration -run 'TestMeasureEfSearch/20000' -v -timeout 60m ./internal/rrf/
func TestMeasureEfSearch(t *testing.T) {
	if os.Getenv("CTX_EF_SEARCH_MEASURE") == "" {
		t.Skip("measurement; set CTX_EF_SEARCH_MEASURE=1")
	}
	for _, blocks := range []int{4000, 12000, 20000} {
		for _, s := range []efmShape{{48, 0.8, 2}, {128, 0.8, 2}, {128, 1, 3}, {256, 1, 2}} {
			t.Run(fmt.Sprintf("%d/dim%d-spread%g-offset%g", blocks, s.dim, s.spread, s.offset),
				func(t *testing.T) { measureEfSearch(t, blocks, s) })
		}
	}
}

// efmShape is one synthetic store: the dimensions of the shared space, how far
// a block lies from its centre and how far a query from its block, both in
// units of how far a centre lies from the middle.
type efmShape struct {
	dim            int
	spread, offset float64
}

const (
	efmQueries = 100
	efmRounds  = 3
)

func measureEfSearch(t *testing.T, blocks int, shape efmShape) {
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	rng := rand.New(rand.NewSource(694))
	space := efmSpace(rng, shape.dim)
	centres := make([][]float64, max(blocks/40, 1))
	for i := range centres {
		centres[i] = efmGauss(rng, len(space))
	}
	docs := make([][]float64, blocks)
	batch := &pgx.Batch{}
	flush := func() {
		if err := pool.SendBatch(ctx, batch).Close(); err != nil {
			t.Fatalf("insert: %v", err)
		}
		batch = &pgx.Batch{}
	}
	start := time.Now()
	for i := range docs {
		c := centres[rng.Intn(len(centres))]
		docs[i] = efmAdd(c, efmGauss(rng, len(space)), shape.spread)
		scope := "efm-large"
		if i%10 == 0 {
			scope = "efm-small"
		}
		batch.Queue(`INSERT INTO context_blocks (category, title, content, scope, embedding, type_name)
			VALUES ('knowledge', $1, 'measured', $2, $3, 'knowledge')`,
			fmt.Sprintf("m-%d", i), scope, pgvec.NewVector(efmLift(rng, space, docs[i], 0.3)))
		if batch.Len() == 500 {
			flush()
		}
	}
	flush()
	if _, err := pool.Exec(ctx, `VACUUM ANALYZE context_blocks`); err != nil {
		t.Fatal(err)
	}
	t.Logf("%d blocks in %s", blocks, time.Since(start).Round(time.Second))

	offset := efmGauss(rng, len(space))
	queries := make([][]float32, efmQueries)
	for i := range queries {
		q := efmAdd(docs[rng.Intn(blocks)], offset, shape.offset)
		queries[i] = efmLift(rng, space, q, 0.3)
	}

	for _, scope := range []string{"efm-large", "efm-small"} {
		exact := make([][]string, efmQueries)
		for i, q := range queries {
			exact[i] = efmExact(t, pool, q, scope)
		}
		type reading struct {
			hits, missedBest int
			ms               []float64
			scans            int64
		}
		depths := []int{0, 40, 100, 200, 400}
		read := make([]reading, len(depths))
		// One session per depth: ctx_rrf's plan is cached per session, and the
		// index price depends on the depth it was planned at.
		pools := make([]*pgxpool.Pool, len(depths))
		for d := range depths {
			cfg := pool.Config()
			cfg.MaxConns = 1
			p, err := pgxpool.NewWithConfig(ctx, cfg)
			if err != nil {
				t.Fatal(err)
			}
			defer p.Close()
			pools[d] = p
		}
		for round := range efmRounds + 1 { // round 0 warms up and is not read
			for k := range depths {
				d := k
				if round%2 == 1 {
					d = len(depths) - 1 - k
				}
				before := efmScans(t, pools[d])
				for i, q := range queries {
					began := time.Now()
					res, _, err := rrf.Search(ctx, pools[d], q, "zzqqxx", "zzqqxx", []string{scope}, nil, nil, 10, "", "",
						testVisibleTypes, nil, nil, nil, nil, nil, rrf.SelectorPolicy{EfSearch: depths[d]})
					took := time.Since(began)
					if err != nil {
						t.Fatal(err)
					}
					if round == 0 {
						continue
					}
					read[d].ms = append(read[d].ms, float64(took.Microseconds())/1000)
					ids := w022IDs(res)
					for _, id := range exact[i] {
						if slices.Contains(ids, id) {
							read[d].hits++
						}
					}
					if !slices.Contains(ids, exact[i][0]) {
						read[d].missedBest++
					}
				}
				read[d].scans += efmScans(t, pools[d]) - before
			}
		}
		for d, depth := range depths {
			slices.Sort(read[d].ms)
			n := len(read[d].ms)
			t.Logf("%-9s depth %3d: recall@10 %.4f, best missing %d of %d, p50 %.2f ms, p95 %.2f ms, %d index scans over %d searches",
				scope, depth, float64(read[d].hits)/float64(10*n), read[d].missedBest/efmRounds, efmQueries,
				read[d].ms[n/2], read[d].ms[n*95/100], read[d].scans, efmQueries*(efmRounds+1))
		}
	}
}

// efmExact is the exact order of a scope, 10 deep. The index is switched off for
// the statement: the planner answers this order from the HNSW index otherwise,
// and the reference would be the approximation at the database's depth.
func efmExact(t *testing.T, pool *pgxpool.Pool, q []float32, scope string) []string {
	t.Helper()
	ctx := context.Background()
	var ids []string
	if err := pgxdb.Read(ctx, pool, pgxdb.At("exact"), func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SET LOCAL enable_indexscan = off`); err != nil {
			return err
		}
		return tx.QueryRow(ctx, `SELECT array_agg(id::text) FROM (SELECT cb.id FROM context_blocks cb
			WHERE cb.embedding IS NOT NULL AND NOT cb.is_archived AND cb.type_name = ANY($2) AND cb.scope = $3
			ORDER BY cb.embedding::halfvec(1024) <=> $1, cb.id LIMIT 10) t`,
			pgvec.NewHalfVector(q), testVisibleTypes, scope).Scan(&ids)
	}); err != nil {
		t.Fatal(err)
	}
	if len(ids) != 10 {
		t.Fatalf("%d exact neighbours in %s, want 10", len(ids), scope)
	}
	return ids
}

// efmSpace is a random basis of dim directions in 1024 dimensions.
func efmSpace(rng *rand.Rand, dim int) [][]float64 {
	b := make([][]float64, dim)
	for i := range b {
		b[i] = efmGauss(rng, 1024)
	}
	return b
}

func efmGauss(rng *rand.Rand, n int) []float64 {
	v := make([]float64, n)
	for i := range v {
		v[i] = rng.NormFloat64()
	}
	return v
}

func efmAdd(a, b []float64, w float64) []float64 {
	v := make([]float64, len(a))
	for i := range v {
		v[i] = a[i] + w*b[i]
	}
	return v
}

// efmLift maps coordinates of the space to a unit vector with noise.
func efmLift(rng *rand.Rand, space [][]float64, c []float64, noise float64) []float32 {
	v := efmGauss(rng, 1024)
	for i := range v {
		v[i] *= noise * math.Sqrt(float64(len(space)))
	}
	for j, w := range c {
		for i := range v {
			v[i] += w * space[j][i]
		}
	}
	var norm float64
	for _, x := range v {
		norm += x * x
	}
	norm = math.Sqrt(norm)
	out := make([]float32, len(v))
	for i := range v {
		out[i] = float32(v[i] / norm)
	}
	return out
}

func efmScans(t *testing.T, pool *pgxpool.Pool) int64 {
	t.Helper()
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `SELECT pg_stat_force_next_flush()`); err != nil {
		t.Fatal(err)
	}
	var n int64
	if err := pool.QueryRow(ctx, `SELECT idx_scan FROM pg_stat_user_indexes WHERE indexrelname = 'idx_embedding_hnsw'`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}
