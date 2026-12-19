//go:build integration

// What a page of POST /api/search costs under the sensitivity ceiling.
//
// The ceiling was first a rank computed per row, GREATEST(CASE sensitivity …,
// CASE floor …) <= $n. No index serves that form, and next to the scope/grant
// OR of the statement it left the planner nothing to enter the table by: a
// page read every row of the read scopes (measured on the draft, #670 review
// 2.9: 77 006 buffers per page at 1 000 000 rows, 55 without the ceiling).
// As `sensitivity = ANY($levels)` over the admitted read scopes, planned with
// its parameters, page 1 read the admitted rows of the read scopes and a
// later page the read scopes' rows after the cursor (review of #744: 80 389
// to 200 094 buffers for page 1 of a scope of 400 000 rows under
// `credentials`, 16 871 for a later page under any ceiling).
//
// A browse under a ceiling now reads a walk (store/blocks_list.go,
// ceilingWalk): under `credentials` one arm per admitted scope on an index of
// migration 195, below it one arm per admitted scope and admitted level on
// the index of migration 206. TestSearchSensitivityCeilingPageCost seeds a
// store of 60 000 rows with three read scopes of 15 000 rows each — one in
// which one row in forty is public, one in forty internal and one in forty
// personal; one that is mostly internal (the broad case); one whose only
// public rows are its 100 oldest, behind 7 400 personal ones (where the walk
// of 195 with the level as a filter read the whole scope) — and EXPLAINs
// page 1 and a page at 80 % depth of each case as the store sends it, at
// both random_page_cost values, as a generic and as a custom plan. A page
// may read ceilCostArmBuffers per arm, whatever its scopes hold (no case
// here sets types_exclude, which is a filter in the arms: an arm then reads
// past the excluded rows and the bound does not hold). A browse
// with a category below `credentials` keeps the statement before, planned
// with its parameters; its page may not read more than a tenth of the heap.
//
//	go test -tags=integration ./internal/store/ -run TestSearchSensitivityCeilingPageCost -count=1 -v

package store_test

import (
	"context"
	"fmt"
	"slices"
	"strings"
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
	ceilCostBroad = "cc-broad"
	ceilCostOld   = "cc-old"
)

// ceilCostSeed fills a store of rows rows through COPY, newest first by i.
// One row in four lies in each of ceilCostScope, ceilCostBroad and
// ceilCostOld, the rest over 30 other scopes. In ceilCostScope and the other
// scopes one row in forty is public, one internal, one personal and the rest
// credentials (the column's default and the common case of an instance that
// never lowered a block). ceilCostBroad is eight tenths internal, one tenth
// public and one tenth credentials. In ceilCostOld the 100 oldest rows are
// public and the others personal or credentials in turn.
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
						// scope gets its levels at the same rate.
						switch i % 4 {
						case 0:
							scope = ceilCostBroad
							switch (i / 4) % 10 {
							case 0:
							case 1:
								sens = "public"
							default:
								sens = "internal"
							}
						case 2:
							scope = ceilCostOld
							switch {
							case i >= rows-400:
								sens = "public"
							case (i/4)%2 == 0:
								sens = "personal"
							}
						default:
							switch (i / 4) % 40 {
							case 0:
								sens = "public"
							case 1:
								sens = "internal"
							case 2:
								sens = "personal"
							}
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

// ceilCostArmBuffers is what a page of a walk may read per arm: the descent
// and up to limit + 1 rows of the arm's range. Measured here: 5 to 20
// buffers per arm. It holds without types_exclude only: that filter makes
// an arm read past the rows it drops.
const ceilCostArmBuffers = 30

func TestSearchSensitivityCeilingPageCost(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	pool := testdb.SetupSeededTestDB(t, fmt.Sprintf("ceiling-walk-cost-%d", ceilCostRows), ceilCostSeed(ceilCostRows))
	ctx := context.Background()
	store.ResetListIndexReadingsForTest()
	tr := &listTracer{}
	tp := listTracedPool(t, pool, tr)

	var heapPages int64
	if err := pool.QueryRow(ctx, `SELECT relpages FROM pg_class WHERE oid = 'context_blocks'::regclass`).Scan(&heapPages); err != nil {
		t.Fatal(err)
	}
	if heapPages/10 < 100 {
		t.Fatalf("premise: a heap of %d pages is too small to tell a page from the store", heapPages)
	}
	three := []string{ceilCostScope, ceilCostBroad, ceilCostOld}
	rpcPools := map[string]*pgxpool.Pool{}
	for _, rpc := range testdb.RandomPageCosts {
		rpcPools[rpc] = testdb.WithRandomPageCost(t, pool, rpc)
	}
	for _, c := range []struct {
		name     string
		scopes   []string
		max      backends.Sensitivity
		category string
		// arms is the number of arms of the walk; 0 is the statement
		// before, sent for a custom plan.
		arms int
		// admitted bounds the rows the ceiling admits in the scopes: the
		// premise that the case is the one its name says.
		admittedMin, admittedMax int64
	}{
		{"narrow: public, one row in forty", []string{ceilCostScope}, backends.SensPublic, "", 1, 300, 400},
		{"three levels, one in forty each", []string{ceilCostScope}, backends.SensPersonal, "", 3, 1000, 1200},
		{"broad: internal over a scope that is mostly internal", []string{ceilCostBroad}, backends.SensInternal, "", 2, 13000, 14000},
		{"few and old: public behind the scope's other rows", []string{ceilCostOld}, backends.SensPublic, "", 1, 100, 100},
		{"three scopes, personal", three, backends.SensPersonal, "", 9, 20000, 23000},
		{"credentials: the walk of 195", []string{ceilCostBroad}, backends.SensCredentials, "", 1, 15000, 15000},
		{"credentials with a category: the walk of 195", three, backends.SensCredentials, "cat-1", 3, 2900, 3100},
		{"a category below credentials: the statement before", []string{ceilCostScope}, backends.SensPublic, "cat-1", 0, 300, 400},
	} {
		ceiling := &store.SearchSensitivityCeiling{Max: c.max}
		levels, _ := store.CeilingBindsForTest(*ceiling, c.scopes)
		admittedSQL := `FROM context_blocks WHERE NOT is_archived AND scope = ANY($1::text[]) AND sensitivity = ANY($2::text[]) AND ($3 = '' OR category = $3)`
		var admitted int64
		if err := pool.QueryRow(ctx, `SELECT count(*) `+admittedSQL, c.scopes, levels, c.category).Scan(&admitted); err != nil {
			t.Fatal(err)
		}
		if admitted < c.admittedMin || admitted > c.admittedMax {
			t.Fatalf("%s: premise: the ceiling admits %d rows, want %d to %d", c.name, admitted, c.admittedMin, c.admittedMax)
		}
		for _, deep := range []bool{false, true} {
			name := c.name + ", page 1"
			var after *store.SearchCursor
			if deep {
				name = c.name + ", deep page"
				after = &store.SearchCursor{}
				if err := pool.QueryRow(ctx, `SELECT updated_at, id::text `+admittedSQL+`
					ORDER BY updated_at DESC, id DESC OFFSET $4 LIMIT 1`, c.scopes, levels, c.category, admitted*4/5).Scan(&after.UpdatedAt, &after.ID); err != nil {
					t.Fatalf("%s: cursor: %v", name, err)
				}
			}
			rows, more, err := store.SearchBlocksPage(ctx, tp, nil, "", c.scopes, c.category, nil, nil, 10, true, after, nil, nil, nil, nil, ceiling)
			if err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			if len(rows) != 10 || !more {
				t.Fatalf("%s: %d rows (more %v), want a full page of 10 and more", name, len(rows), more)
			}
			for _, r := range rows {
				if !slices.Contains(levels, r.Sensitivity) || !slices.Contains(c.scopes, r.Scope) {
					t.Fatalf("%s: row %s is %s in %s under a %s ceiling over %v", name, r.ID, r.Sensitivity, r.Scope, c.max, c.scopes)
				}
			}
			sql, args := tr.last(t)
			if len(args) == 0 {
				t.Fatalf("%s: no arguments traced", name)
			}
			_, custom := args[0].(pgx.QueryExecMode)
			if c.arms == 0 {
				// The statement before goes out planned with its
				// parameters: the generic plan cannot see which levels and
				// scopes the ceiling admits.
				if !custom || strings.Contains(sql, "CROSS JOIN LATERAL") {
					t.Fatalf("%s: want the statement before, sent for a custom plan (custom %v):\n%s", name, custom, sql)
				}
				args = args[1:]
				bound := heapPages / 10
				for _, rpc := range testdb.RandomPageCosts {
					cost := testdb.ExplainCustom(t, rpcPools[rpc], sql, args...)
					t.Logf("%s (rpc %s): %d buffers; heap %d pages, bound %d", name, rpc, cost.Buffers, heapPages, bound)
					if cost.Buffers > bound {
						t.Errorf("%s (rpc %s): the page reads %d buffers of a heap of %d pages, more than %d: it reads the read scope, not its page\n%s",
							name, rpc, cost.Buffers, heapPages, bound, cost.Plan)
					}
				}
				continue
			}
			if custom || !strings.Contains(sql, "CROSS JOIN LATERAL") || strings.Contains(sql, "AS lv(level)") != (c.max != backends.SensCredentials) {
				t.Fatalf("%s: want the walk, by level below credentials, sent as every statement (custom %v):\n%s", name, custom, sql)
			}
			bound := int64(c.arms * ceilCostArmBuffers)
			for _, rpc := range testdb.RandomPageCosts {
				rp := rpcPools[rpc]
				explains := map[string]func(*testing.T, *pgxpool.Pool, string, ...any) testdb.PlanCost{"custom": testdb.ExplainCustom}
				if deep || c.category != "" {
					// ExplainGeneric takes a plan for generic only when it
					// names a parameter. Page 1 without a category names
					// none in its plan (the scopes, the levels and the limit
					// are not part of any node's condition), so the generic
					// plan is pinned on the pages with a cursor.
					explains["generic"] = testdb.ExplainGeneric
				}
				for kind, explain := range explains {
					cost := explain(t, rp, sql, args...)
					t.Logf("%s (rpc %s, %s plan): %d buffers; %d arms, bound %d; the ceiling admits %d rows", name, rpc, kind, cost.Buffers, c.arms, bound, admitted)
					if cost.Buffers > bound {
						t.Errorf("%s (rpc %s, %s plan): a page of %d arms reads %d buffers, more than %d: it reads past its page\n%s",
							name, rpc, kind, c.arms, cost.Buffers, bound, cost.Plan)
					}
				}
			}
		}
	}
}
