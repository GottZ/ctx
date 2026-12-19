//go:build integration

// What a page of POST /api/search costs under the sensitivity ceiling.
//
// The ceiling was first a rank computed per row, GREATEST(CASE sensitivity …,
// CASE floor …) <= $n. No index serves that form, and next to the scope/grant
// OR of the statement it left the planner nothing to enter the table by: a
// page read every row of the read scopes (measured on the draft, #670 review
// 2.9: 77 006 buffers per page at 1 000 000 rows, 55 without the ceiling).
// The ceiling is now `sensitivity = ANY($levels)` and the admitted read
// scopes as the statement's `scope = ANY($1)`, without the grant arm, sent
// for a custom plan (store.CustomPlanMode).
//
// TestSearchSensitivityCeilingPageCost seeds a store of 60 000 rows in which
// the read scope holds a quarter of the rows and one row in forty of them is
// public, and EXPLAINs the page a `public` ceiling asks for, page 1 and a
// deep page, at both random_page_cost values, planned with its parameters as
// it is sent. A page may not read more than a tenth of the heap. Measured
// here: about 400 buffers of a heap of 7 520 pages — the 375 public rows of
// the read scope, found through the index on sensitivity; the scope's 15 000
// rows are 2 232 buffers, which is what the generic plan of the same
// statement read for page 1 (it cannot see which levels the ceiling admits),
// and why the statement is not left to pgx's statement cache.
//
//	go test -tags=integration ./internal/store/ -run TestSearchSensitivityCeilingPageCost -count=1 -v

package store_test

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

const (
	ceilCostRows  = 60000
	ceilCostScope = "cc-read"
)

// ceilCostSeed fills a store of rows rows through COPY: one row in four in
// ceilCostScope, the rest over 30 other scopes; of every forty rows one is
// public, one internal, one personal and the rest credentials (the column's
// default and the common case of an instance that never lowered a block).
func ceilCostSeed(rows int) func(ctx context.Context, pool *pgxpool.Pool) error {
	return func(ctx context.Context, pool *pgxpool.Pool) error {
		newest := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
		const workers = 4
		var wg sync.WaitGroup
		errs := make(chan error, workers)
		for wk := 0; wk < workers; wk++ {
			wg.Add(1)
			go func(wk int) {
				defer wg.Done()
				conn, err := pool.Acquire(ctx)
				if err != nil {
					errs <- err
					return
				}
				defer conn.Release()
				next := wk
				_, err = conn.Conn().CopyFrom(ctx, pgx.Identifier{"context_blocks"},
					[]string{"category", "title", "content", "scope", "type_name", "sensitivity", "sensitivity_source", "created_at", "updated_at", "metadata", "tags"},
					pgx.CopyFromFunc(func() ([]any, error) {
						if next >= rows {
							return nil, nil
						}
						i := next
						next += workers
						ts := newest.Add(-time.Duration(i) * time.Second)
						scope := fmt.Sprintf("cc-o%02d", (i*7)%30)
						if i%4 == 1 {
							scope = ceilCostScope
						}
						sens := "credentials"
						// i/4 runs over the rows of one scope class, so each
						// scope gets every level at the same rate.
						switch (i / 4) % 40 {
						case 0:
							sens = "public"
						case 1:
							sens = "internal"
						case 2:
							sens = "personal"
						}
						return []any{fmt.Sprintf("cat-%d", i%20), fmt.Sprintf("cc row %d", i),
							fmt.Sprintf("%s %d", "lorem ipsum dolor sit amet consectetur adipiscing elit sed do eiusmod tempor incididunt ut labore et dolore magna aliqua", i),
							scope, "knowledge", sens, "manual", ts, ts, map[string]any{}, []string{"note"}}, nil
					}))
				if err != nil {
					errs <- fmt.Errorf("worker %d: %w", wk, err)
				}
			}(wk)
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			return err
		}
		_, err := pool.Exec(ctx, `VACUUM (ANALYZE) context_blocks`)
		return err
	}
}

func TestSearchSensitivityCeilingPageCost(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	pool := testdb.SetupSeededTestDB(t, fmt.Sprintf("pack-ceiling-cost-%d", ceilCostRows), ceilCostSeed(ceilCostRows))
	ctx := context.Background()
	tr := &listTracer{}
	tp := listTracedPool(t, pool, tr)

	var heapPages, publicInScope int64
	if err := pool.QueryRow(ctx, `SELECT relpages FROM pg_class WHERE oid = 'context_blocks'::regclass`).Scan(&heapPages); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM context_blocks WHERE scope = $1 AND sensitivity = 'public'`, ceilCostScope).Scan(&publicInScope); err != nil {
		t.Fatal(err)
	}
	// Premises: the ceiling keeps a small part of the scope, and more than
	// the two pages the test reads.
	if publicInScope < 100 || publicInScope > ceilCostRows/100 {
		t.Fatalf("premise: %d public rows in %s of %d rows", publicInScope, ceilCostScope, ceilCostRows)
	}
	bound := heapPages / 10
	if bound < 100 {
		t.Fatalf("premise: a heap of %d pages is too small to tell a page from the store", heapPages)
	}

	ceiling := &store.SearchSensitivityCeiling{Max: backends.SensPublic}
	for _, deep := range []bool{false, true} {
		var after *store.SearchCursor
		name := "page 1"
		if deep {
			name = "deep page"
			after = &store.SearchCursor{}
			if err := pool.QueryRow(ctx, `SELECT updated_at, id::text FROM context_blocks
				WHERE NOT is_archived AND scope = $1 AND sensitivity = 'public'
				ORDER BY updated_at DESC, id DESC OFFSET $2 LIMIT 1`,
				ceilCostScope, publicInScope*4/5).Scan(&after.UpdatedAt, &after.ID); err != nil {
				t.Fatalf("deep cursor: %v", err)
			}
		}
		rows, _, err := store.SearchBlocksPage(ctx, tp, nil, "", []string{ceilCostScope}, "", nil, nil, 10, true, after, nil, nil, nil, nil, ceiling)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if len(rows) != 10 {
			t.Fatalf("%s: %d rows, want a full page of 10", name, len(rows))
		}
		for _, r := range rows {
			if r.Sensitivity != "public" || r.Scope != ceilCostScope {
				t.Fatalf("%s: row %s is %s in %s under a public ceiling over %s", name, r.ID, r.Sensitivity, r.Scope, ceilCostScope)
			}
		}
		sql, args := tr.last(t)
		// The statement goes out planned with its parameters: the generic
		// plan cannot see which levels and scopes the ceiling admits.
		if len(args) == 0 {
			t.Fatalf("%s: no arguments traced", name)
		}
		if _, ok := args[0].(pgx.QueryExecMode); !ok {
			t.Fatalf("%s: the ceiling statement was sent without a custom-plan query mode (first argument %T)", name, args[0])
		}
		args = args[1:]
		for _, rpc := range testdb.RandomPageCosts {
			rp := testdb.WithRandomPageCost(t, pool, rpc)
			cost := testdb.ExplainCustom(t, rp, sql, args...)
			t.Logf("%s (rpc %s): %d buffers; heap %d pages, bound %d", name, rpc, cost.Buffers, heapPages, bound)
			if cost.Buffers > bound {
				t.Errorf("%s (rpc %s): a page under the ceiling reads %d buffers of a heap of %d pages, more than %d: it reads the read scope, not its page\n%s",
					name, rpc, cost.Buffers, heapPages, bound, cost.Plan)
			}
		}
	}
}
