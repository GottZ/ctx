//go:build integration

package store_test

// Achse 02 C-4 cost pin: GetBlocksOmitting reads 16 ids with one statement
// whose buffers do not grow with the corpus — a primary-key probe per id, at
// 2 000 and at 20 000 blocks in the reader's scope, as a custom and as a
// generic plan, under random_page_cost 1.1 and 4 (testdb.RandomPageCosts).
// The statement is the one the function sends (recorded by a tracer), not a
// copy of it.

import (
	"context"
	"strings"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

type getBlocksTracer struct {
	mu   sync.Mutex
	sql  string
	args []any
}

func (tr *getBlocksTracer) TraceQueryStart(ctx context.Context, _ *pgx.Conn, d pgx.TraceQueryStartData) context.Context {
	if strings.Contains(d.SQL, "id = ANY($1::uuid[])") {
		tr.mu.Lock()
		tr.sql, tr.args = d.SQL, d.Args
		tr.mu.Unlock()
	}
	return ctx
}

func (tr *getBlocksTracer) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func costIDs(t *testing.T, pool *pgxpool.Pool, where string, n int) []string {
	t.Helper()
	rows, err := pool.Query(context.Background(), `SELECT id::text FROM context_blocks WHERE `+where+` ORDER BY title LIMIT $1`, n)
	if err != nil {
		t.Fatal(err)
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil || len(ids) != n {
		t.Fatalf("ids %s: %d of %d: %v", where, len(ids), n, err)
	}
	return ids
}

func TestGetBlocksOmitting_CostIndependentOfCorpus(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	const small, large = 2000, 20000
	seedCostBlocks(t, pool, "cost-y", 1, 50)
	seedCostBlocks(t, pool, "cost-x", 1, small)

	// 16 ids: 8 live blocks of the reader's scope, 3 archived ones, 3 of a
	// scope it does not read, 2 that no block has.
	ids := costIDs(t, pool, `scope = 'cost-x' AND NOT is_archived`, 8)
	ids = append(ids, costIDs(t, pool, `scope = 'cost-x' AND is_archived`, 3)...)
	ids = append(ids, costIDs(t, pool, `scope = 'cost-y' AND NOT is_archived`, 3)...)
	ids = append(ids, "00000000-0000-7000-8000-0000000000c4", "00000000-0000-7000-8000-0000000000c5")

	tr := &getBlocksTracer{}
	cfg := pool.Config()
	cfg.ConnConfig.Tracer = tr
	traced, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer traced.Close()
	found, err := store.GetBlocksOmitting(ctx, traced, nil, ids, []string{"cost-x"}, nil, store.BlockReadOmit{})
	if err != nil || len(found) != 8 {
		t.Fatalf("GetBlocksOmitting: %d blocks, %v; want the 8 live blocks of cost-x", len(found), err)
	}
	if tr.sql == "" || len(tr.args) != 3 {
		t.Fatalf("no statement recorded (%q, %d args)", tr.sql, len(tr.args))
	}
	args := []any{ids, []string{"cost-x"}, []string{}}

	planners := map[string]*pgxpool.Pool{}
	for _, rpc := range testdb.RandomPageCosts {
		planners[rpc] = testdb.WithRandomPageCost(t, pool, rpc)
	}
	measure := func(rpc string, generic bool) testdb.PlanCost {
		// One unmeasured run first: the first read after the bulk insert sets
		// hint bits, a cost of the write (see statementBuffers).
		_ = testdb.ExplainCustom(t, planners[rpc], tr.sql, args...)
		if generic {
			return testdb.ExplainGeneric(t, planners[rpc], tr.sql, args...)
		}
		return testdb.ExplainCustom(t, planners[rpc], tr.sql, args...)
	}
	type key struct {
		generic bool
		rpc     string
	}
	before := map[key]int64{}
	for _, rpc := range testdb.RandomPageCosts {
		for _, g := range []bool{false, true} {
			pc := measure(rpc, g)
			before[key{g, rpc}] = pc.Buffers
			if !strings.Contains(pc.Plan, `"Index Name": "context_blocks_pkey"`) {
				t.Errorf("generic=%v random_page_cost %s: the plan does not probe the primary key:\n%s", g, rpc, pc.Plan)
			}
		}
	}
	seedCostBlocks(t, pool, "cost-x", small+1, large)
	for _, rpc := range testdb.RandomPageCosts {
		for _, g := range []bool{false, true} {
			pc := measure(rpc, g)
			k := key{g, rpc}
			t.Logf("generic=%-5v random_page_cost=%-3s buffers %d blocks: %d, %d blocks: %d (%s)", g, rpc, small, before[k], large, pc.Buffers, pc)
			if pc.Buffers > before[k]+costSlackBuffers {
				t.Errorf("generic=%v random_page_cost %s: %d buffers at %d blocks vs %d at %d — the read grows with the corpus",
					g, rpc, pc.Buffers, large, before[k], small)
			}
			if !strings.Contains(pc.Plan, `"Index Name": "context_blocks_pkey"`) {
				t.Errorf("generic=%v random_page_cost %s at %d blocks: the plan does not probe the primary key:\n%s", g, rpc, large, pc.Plan)
			}
		}
	}
}
