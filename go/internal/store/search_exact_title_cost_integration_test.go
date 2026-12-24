//go:build integration

// What the search by exact title costs in a category of 100 000 heads
// (issue #343).
//
// The head search of the Hermes plugins sends the full title of a chain's head
// as text with types ["checkpoint"]. As a ranked search it read the vectors of
// every head: 320 309 buffers and 315 to 330 ms at 100 000 heads, 4 197 498
// and 3.6 to 4.0 s at 1 000 000. By the title it reads the identity index
// (uq_blocks_identity: scope, category, title), one descent for each read scope
// with a category and, without one, one more for each category of the scope.
//
// TestSearchExactTitleCost seeds 100 000 heads of one category and one scope
// beside exactTitleCategories other categories and a second scope that holds
// the same titles, sends each search through store.SearchBlocksPage and
// EXPLAINs the statement it sent, as a generic and as a custom plan, at both
// random_page_cost values. TestSearchExactTitleMeasure prints the same table
// for other sizes and category counts:
//
//	go test -tags=integration ./internal/store/ -run TestSearchExactTitleCost -count=1 -v
//	CTX_TITLE_MEASURE=1000000:40,1000000:2000 go test -tags=integration -p 1 ./internal/store/ -run TestSearchExactTitleMeasure -count=1 -v -timeout 2h
package store_test

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/blocktype"
	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

const (
	exactTitleHeads      = 100000
	exactTitleCategories = 40
	exactTitleScope      = "et-read"
	exactTitleTwinScope  = "et-twin"
	exactTitleForeign    = 300 // scopes no search here reads, each with heads of the same titles
	exactTitleHeadCat    = "compaction-checkpoints"
)

func exactTitleOf(root int) string {
	return fmt.Sprintf("Compaction checkpoint head r%07d", root)
}

// exactTitleSeed fills heads heads of one category in exactTitleScope, a
// hundredth as many with the same titles in exactTitleTwinScope, ten of them in
// each of foreignScopes scopes nobody here reads, and 20 blocks in each of
// categories other categories of exactTitleScope, one of them titled like a
// head. The foreign scopes are what a plan that leaves the scope out of the
// index condition reads.
func exactTitleSeed(heads, categories, foreignScopes int) func(ctx context.Context, pool *pgxpool.Pool) error {
	return func(ctx context.Context, pool *pgxpool.Pool) error {
		newest := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
		twins, foreign, others := heads/100, foreignScopes*10, categories*20
		row := func(i int) []any {
			ts := newest.Add(-time.Duration(i) * time.Second)
			scope, category, title, typeName, tags := exactTitleScope, exactTitleHeadCat, "", "checkpoint", []string{"hermes", "compaction", "checkpoint-head", "ctx", "control"}
			switch {
			case i < heads:
				title = exactTitleOf(i)
			case i < heads+twins:
				scope, title = exactTitleTwinScope, exactTitleOf(i-heads)
			case i < heads+twins+foreign:
				f := i - heads - twins
				scope, title = fmt.Sprintf("et-foreign-%03d", f%foreignScopes), exactTitleOf(f/foreignScopes)
			default:
				o := i - heads - twins - foreign
				category, typeName, tags = fmt.Sprintf("category-%05d", o%categories), "knowledge", []string{"note"}
				title = fmt.Sprintf("note %d on the compaction checkpoint head", o)
				if o == 0 {
					title = exactTitleOf(0)
				}
			}
			content := fmt.Sprintf("ctx checkpoint head: latest manifest 019a0000-0000-7000-8000-%012d. The head names the newest "+
				"manifest of this root's checkpoint chain; a restore reads that manifest and then its parts in order.", i)
			return []any{category, title, content, scope, typeName, "personal", "manual", ts, ts, map[string]any{"root_session_id": i}, tags}
		}
		total := heads + twins + foreign + others
		const workers = 4
		var wg sync.WaitGroup
		errs := make(chan error, workers)
		for wk := 0; wk < workers; wk++ {
			wg.Add(1)
			go func(next int) {
				defer wg.Done()
				_, err := pool.CopyFrom(ctx, pgx.Identifier{"context_blocks"},
					[]string{"category", "title", "content", "scope", "type_name", "sensitivity", "sensitivity_source", "created_at", "updated_at", "metadata", "tags"},
					pgx.CopyFromFunc(func() ([]any, error) {
						if next >= total {
							return nil, nil
						}
						r := row(next)
						next += workers
						return r, nil
					}))
				if err != nil {
					errs <- fmt.Errorf("copy: %w", err)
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

// exactTitleCase is one search as a caller sends it.
type exactTitleCase struct {
	name                   string
	query, category, title string
	tags, types, scopes    []string
	grants                 int // that many granted blocks of exactTitleTwinScope
	ceiling                backends.Sensitivity
	rows                   int
	// bound is the most buffers the statement may read; see exactTitleCases.
	bound int64
}

// exactTitleCases are the searches held to a bound. With a category a search
// reads one descent for each scope: 3 to 5 buffers, and up to 10 for the first
// statement of a session, which reads the catalog too. Without one the scan
// skips over the 41 categories of the scope: 24 to 28 buffers. The bound of 40
// leaves room for one more level of the index, not for a second way into the
// table. Each granted block is one more probe of the primary key: 51 to 63
// buffers for 100 of them.
func exactTitleCases(root int) []exactTitleCase {
	title := exactTitleOf(root)
	head := []string{"checkpoint-head"}
	checkpoint := []string{"checkpoint"}
	one, two := []string{exactTitleScope}, []string{exactTitleScope, exactTitleTwinScope}
	return []exactTitleCase{
		{name: "ctx_checkpoint head search", query: title, category: exactTitleHeadCat, tags: head, types: checkpoint, scopes: one, rows: 1, bound: 40},
		{name: "ctx_handover head search", query: title, tags: head, types: checkpoint, scopes: one, rows: 1, bound: 40},
		{name: "title and category", title: title, category: exactTitleHeadCat, scopes: one, rows: 1, bound: 40},
		{name: "title alone", title: title, scopes: one, rows: 1, bound: 40},
		{name: "title of no block", title: "Compaction checkpoint head of no root", category: exactTitleHeadCat, scopes: one, rows: 0, bound: 40},
		{name: "title in two scopes", title: exactTitleOf(7), category: exactTitleHeadCat, scopes: two, rows: 2, bound: 40},
		{name: "title under a ceiling", title: title, category: exactTitleHeadCat, scopes: one, ceiling: backends.SensPersonal, rows: 1, bound: 40},
		{name: "title with 100 granted blocks", title: exactTitleOf(7), category: exactTitleHeadCat, scopes: one, grants: 100, rows: 2, bound: 440},
	}
}

// exactTitleRun sends c through the search and explains the statement by title
// it sent, for each kind of plan and random_page_cost value.
func exactTitleRun(t *testing.T, pool *pgxpool.Pool, planners map[string]*pgxpool.Pool, c exactTitleCase, report func(kind, rpc string, cost testdb.PlanCost)) {
	t.Helper()
	ctx := context.Background()
	reg := blocktype.NewRegistry()
	reg.Boot(ctx, pool)
	set := reg.Snapshot()
	tr := &listTracer{}
	tp := listTracedPool(t, pool, tr)
	defer tp.Close()
	var grants []string
	if c.grants > 0 {
		rows, err := pool.Query(ctx, `SELECT id::text FROM context_blocks WHERE scope = $1 ORDER BY updated_at DESC LIMIT $2`, exactTitleTwinScope, c.grants)
		if err == nil {
			grants, err = pgx.CollectRows(rows, pgx.RowTo[string])
		}
		if err != nil || len(grants) != c.grants {
			t.Fatalf("%s: grants: %v (%d)", c.name, err, len(grants))
		}
	}
	var ceiling *store.SearchSensitivityCeiling
	if c.ceiling != "" {
		ceiling = &store.SearchSensitivityCeiling{Max: c.ceiling}
	}
	got, _, err := store.SearchBlocksPage(ctx, tp, set, c.query, c.scopes, c.category, c.title, c.tags, nil, 10, true, nil, grants, c.types, nil, nil, ceiling)
	if err != nil {
		t.Fatalf("%s: %v", c.name, err)
	}
	want := c.title + c.query // one of the two is the title
	for _, r := range got {
		if r.Title != want {
			t.Fatalf("%s: answers %q", c.name, r.Title)
		}
	}
	if len(got) != c.rows {
		t.Fatalf("%s: %d rows, want %d", c.name, len(got), c.rows)
	}
	sql, args := tr.last(t)
	if !strings.Contains(sql, "WITH titled") {
		t.Fatalf("%s: the last statement is not the one by title:\n%s", c.name, sql)
	}
	for _, rpc := range testdb.RandomPageCosts {
		report("generic", rpc, testdb.ExplainGeneric(t, planners[rpc], sql, args...))
		report("custom", rpc, testdb.ExplainCustom(t, planners[rpc], sql, args...))
	}
}

// exactTitlePlanners is one pool on pool's database per random_page_cost value.
func exactTitlePlanners(t *testing.T, pool *pgxpool.Pool) map[string]*pgxpool.Pool {
	t.Helper()
	out := map[string]*pgxpool.Pool{}
	for _, rpc := range testdb.RandomPageCosts {
		out[rpc] = testdb.WithRandomPageCost(t, pool, rpc)
	}
	return out
}

func TestSearchExactTitleCost(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	pool := testdb.SetupSeededTestDB(t, fmt.Sprintf("i343-title-%d-%d", exactTitleHeads, exactTitleCategories), exactTitleSeed(exactTitleHeads, exactTitleCategories, exactTitleForeign))
	planners := exactTitlePlanners(t, pool)
	// The premise: ranked, the head search reads the vectors of every head.
	head := exactTitleCases(exactTitleHeads / 2)[0]
	sql, args := store.SearchBlocksSQLForTest(store.SearchBlocksParams{Query: head.query, ReadScopes: head.scopes, Category: head.category, Tags: head.tags, Types: head.types, Limit: 10, Compact: true})
	ranked := testdb.ExplainCustom(t, planners[testdb.DeploymentRandomPageCost], sql, args...)
	t.Logf("%s, ranked: %d buffers, %.0f ms", head.name, ranked.Buffers, ranked.ExecMs)
	if ranked.Buffers < exactTitleHeads/10 {
		t.Errorf("premise: the ranked head search reads %d buffers, the fixture does not show its cost", ranked.Buffers)
	}
	for _, c := range exactTitleCases(exactTitleHeads / 2) {
		exactTitleRun(t, pool, planners, c, func(kind, rpc string, cost testdb.PlanCost) {
			t.Logf("%s (rpc %s, %s plan): %d buffers, bound %d: %s", c.name, rpc, kind, cost.Buffers, c.bound, headPlanChain(t, cost.Plan))
			if cost.Buffers > c.bound {
				t.Errorf("%s (rpc %s, %s plan): %d buffers, more than %d\n%s", c.name, rpc, kind, cost.Buffers, c.bound, cost.Plan)
			}
		})
	}
}

// TestSearchExactTitleReadsOnlyItsScopes: on a store of few scopes the planner
// takes the title across all of them for cheap, and a statement that lets it
// does: the arms of the read scopes became a join against the title's rows in
// every scope, other tenants' included. Every read of the identity index has to
// name the scope in its index condition.
func TestSearchExactTitleReadsOnlyItsScopes(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	pool := testdb.SetupSeededTestDB(t, "i343-title-few-scopes", exactTitleSeed(5000, 5, 2))
	planners := exactTitlePlanners(t, pool)
	for _, c := range exactTitleCases(2500) {
		if c.grants > 50 {
			c.grants = 50 // the twin scope holds 50
		}
		exactTitleRun(t, pool, planners, c, func(kind, rpc string, cost testdb.PlanCost) {
			var doc []struct {
				Plan exactTitleNode `json:"Plan"`
			}
			if err := json.Unmarshal([]byte(cost.Plan), &doc); err != nil || len(doc) != 1 {
				t.Fatalf("%s: plan: %v", c.name, err)
			}
			reads := 0
			for _, cond := range doc[0].Plan.identityConds(nil) {
				reads++
				if !strings.Contains(cond, "scope") {
					t.Errorf("%s (rpc %s, %s plan): reads the identity index by %q, across scopes: %s", c.name, rpc, kind, cond, headPlanChain(t, cost.Plan))
				}
			}
			if reads == 0 {
				t.Errorf("%s (rpc %s, %s plan): does not read the identity index: %s", c.name, rpc, kind, headPlanChain(t, cost.Plan))
			}
		})
	}
}

// exactTitleNode is the part of a plan node the test above reads.
type exactTitleNode struct {
	IndexName string           `json:"Index Name"`
	IndexCond string           `json:"Index Cond"`
	Plans     []exactTitleNode `json:"Plans"`
}

// identityConds appends the index condition of every read of the identity index.
func (n exactTitleNode) identityConds(conds []string) []string {
	if n.IndexName == "uq_blocks_identity" {
		conds = append(conds, n.IndexCond)
	}
	for _, p := range n.Plans {
		conds = p.identityConds(conds)
	}
	return conds
}

func TestSearchExactTitleMeasure(t *testing.T) {
	sizes := os.Getenv("CTX_TITLE_MEASURE")
	if testing.Short() || sizes == "" {
		t.Skip("measurement; set CTX_TITLE_MEASURE to <heads>:<categories>, comma separated")
	}
	for _, f := range strings.Split(sizes, ",") {
		var heads, categories int
		if _, err := fmt.Sscanf(f, "%d:%d", &heads, &categories); err != nil || heads < 1000 || categories < 1 {
			t.Fatalf("size %q: %v", f, err)
		}
		start := time.Now()
		pool := testdb.SetupSeededTestDB(t, fmt.Sprintf("i343-title-%d-%d", heads, categories), exactTitleSeed(heads, categories, exactTitleForeign))
		t.Logf("%d heads, %d other categories, seeded in %s", heads, categories, time.Since(start).Round(time.Second))
		planners := exactTitlePlanners(t, pool)
		for _, c := range exactTitleCases(heads / 2) {
			exactTitleRun(t, pool, planners, c, func(kind, rpc string, cost testdb.PlanCost) {
				t.Logf("TITLE %d heads %d categories | %s | rpc %s %s | %d buffers | %.2f ms | %s", heads, categories, c.name, rpc, kind, cost.Buffers, cost.ExecMs, headPlanChain(t, cost.Plan))
			})
		}
	}
}
