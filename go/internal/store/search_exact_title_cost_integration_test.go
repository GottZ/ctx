//go:build integration

// What the search by exact title costs in a category of 100 000 heads
// (issue #343).
//
// The head search of the Hermes plugins sends the full title of a chain's head
// as text with types ["checkpoint"]. As a ranked search it read the vectors of
// every head: 320 309 buffers and 315 to 330 ms at 100 000 heads, 4 197 498
// and 3.6 to 4.0 s at 1 000 000. By the title it reads the identity index
// (uq_blocks_identity: scope, category, title), one descent for each read scope
// with a category and, without one, up to two for each category of the scope.
//
// TestSearchExactTitleCost seeds 100 000 heads of one category and one scope
// beside exactTitleCategories other categories and a second scope that holds
// the same titles, sends each search through store.SearchBlocksPage and
// EXPLAINs the statement it sent, under the settings it sent it with, as a
// generic and as a custom plan, at both random_page_cost values.
// TestSearchExactTitleBesideManyTenants does the same where the cost of a scope
// misleads the planner. TestSearchExactTitleMeasure prints the same table for
// other sizes, category counts and tenant counts:
//
//	go test -tags=integration ./internal/store/ -run 'TestSearchExactTitle(Cost|BesideManyTenants)' -count=1 -v
//	CTX_TITLE_MEASURE=1000000:40,1000000:2000,200000:40:100 go test -tags=integration -p 1 ./internal/store/ -run TestSearchExactTitleMeasure -count=1 -v -timeout 2h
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

// exactTitleTenantSeed is exactTitleSeed beside tenants small scopes, each with
// 20 categories of its own and 5 blocks in each.
func exactTitleTenantSeed(heads, categories, foreignScopes, tenants int) func(ctx context.Context, pool *pgxpool.Pool) error {
	return func(ctx context.Context, pool *pgxpool.Pool) error {
		if err := exactTitleSeed(heads, categories, foreignScopes)(ctx, pool); err != nil || tenants == 0 {
			return err
		}
		if _, err := pool.Exec(ctx, `INSERT INTO context_blocks (category, title, content, scope, type_name)
			SELECT 't' || s || '-' || c, 'note ' || r, 'n', 'et-tenant-' || s, 'knowledge'
			  FROM generate_series(1, $1::int) s, generate_series(1, 20) c, generate_series(1, 5) r`, tenants); err != nil {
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
// skips over the 41 categories of the scope: 24 to 37 buffers. The bounds of 40
// and 80 leave room for one more level of the index, a page for each descent,
// not for a second way into the table. Each granted block is one more probe of
// the primary key: 37 to 72 buffers for 100 of them.
func exactTitleCases(root int) []exactTitleCase {
	title := exactTitleOf(root)
	head := []string{"checkpoint-head"}
	checkpoint := []string{"checkpoint"}
	one, two := []string{exactTitleScope}, []string{exactTitleScope, exactTitleTwinScope}
	return []exactTitleCase{
		{name: "ctx_checkpoint head search", query: title, category: exactTitleHeadCat, tags: head, types: checkpoint, scopes: one, rows: 1, bound: 40},
		{name: "ctx_handover head search", query: title, tags: head, types: checkpoint, scopes: one, rows: 1, bound: 80},
		{name: "title and category", title: title, category: exactTitleHeadCat, scopes: one, rows: 1, bound: 40},
		{name: "title alone", title: title, scopes: one, rows: 1, bound: 80},
		{name: "title of no block", title: "Compaction checkpoint head of no root", category: exactTitleHeadCat, scopes: one, rows: 0, bound: 40},
		{name: "title in two scopes", title: exactTitleOf(7), category: exactTitleHeadCat, scopes: two, rows: 2, bound: 40},
		{name: "title under a ceiling", title: title, category: exactTitleHeadCat, scopes: one, ceiling: backends.SensPersonal, rows: 1, bound: 40},
		{name: "title with 100 granted blocks", title: exactTitleOf(7), category: exactTitleHeadCat, scopes: one, grants: 100, rows: 2, bound: 440},
		{name: "title alone, of no block", title: "Compaction checkpoint head of no root", scopes: one, rows: 0, bound: 80},
		{name: "title alone, in two scopes and two categories", title: exactTitleOf(0), scopes: two, rows: 3, bound: 80},
		{name: "title alone under a ceiling", title: title, scopes: one, ceiling: backends.SensPersonal, rows: 1, bound: 80},
		{name: "title alone with 100 granted blocks", title: exactTitleOf(7), scopes: one, grants: 100, rows: 2, bound: 440},
	}
}

// exactTitleRun sends c through the search and explains the statement by title
// it sent, under the settings it sent it with, for each kind of plan and
// random_page_cost value.
func exactTitleRun(t *testing.T, pool *pgxpool.Pool, planners *rrPlanners, c exactTitleCase, report func(kind, rpc string, cost testdb.PlanCost)) {
	t.Helper()
	ctx := context.Background()
	reg := blocktype.NewRegistry()
	reg.Boot(ctx, pool)
	set := reg.Snapshot()
	tr := &exactTitleTracer{match: "WITH titled"}
	cfg := pool.Config()
	cfg.ConnConfig.Tracer = tr
	tp, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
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
	got, _, err := store.SearchBlocksPage(ctx, tp, set, c.query, c.scopes, c.category, c.title, "", c.tags, nil, 10, true, nil, grants, c.types, nil, nil, ceiling)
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
	if tr.sql == "" || tr.err != nil {
		t.Fatalf("%s: no statement by title was sent, or its settings were not read: %v", c.name, tr.err)
	}
	// The CI image has no JIT, so its plans cannot show it.
	if tr.settings["jit"] != "off" {
		t.Errorf("%s: the statement by title runs with jit %s", c.name, tr.settings["jit"])
	}
	for _, rpc := range testdb.RandomPageCosts {
		planner := planners.pool(pool, rpc, tr.settings)
		report("generic", rpc, testdb.ExplainGeneric(t, planner, tr.sql, tr.args...))
		report("custom", rpc, testdb.ExplainCustom(t, planner, tr.sql, tr.args...))
	}
}

// exactTitleTracer keeps the statement a search sent, known by match (the
// statement by title and the one of a root session), and the planner
// settings of the connection it ran on, read right after it and so inside its
// transaction. A setting made on another connection does not show here.
type exactTitleTracer struct {
	match    string
	sql      string
	args     []any
	settings map[string]string
	err      error
}

type exactTitleTraced struct{}

func (e *exactTitleTracer) TraceQueryStart(ctx context.Context, _ *pgx.Conn, d pgx.TraceQueryStartData) context.Context {
	if !strings.Contains(d.SQL, e.match) {
		return ctx
	}
	e.sql, e.args, e.settings = d.SQL, d.Args, map[string]string{}
	return context.WithValue(ctx, exactTitleTraced{}, true)
}

func (e *exactTitleTracer) TraceQueryEnd(ctx context.Context, conn *pgx.Conn, _ pgx.TraceQueryEndData) {
	if ctx.Value(exactTitleTraced{}) == nil {
		return
	}
	for _, name := range []string{"enable_sort", "enable_incremental_sort", "jit"} {
		var v string
		if err := conn.QueryRow(context.Background(), `SELECT current_setting($1)`, name).Scan(&v); err != nil {
			e.err = err
		}
		e.settings[name] = v
	}
}

func TestSearchExactTitleCost(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	pool := testdb.SetupSeededTestDB(t, fmt.Sprintf("i343-title-%d-%d", exactTitleHeads, exactTitleCategories), exactTitleSeed(exactTitleHeads, exactTitleCategories, exactTitleForeign))
	planners := &rrPlanners{t: t}
	// The premise: ranked, the head search reads the vectors of every head.
	head := exactTitleCases(exactTitleHeads / 2)[0]
	sql, args := store.SearchBlocksSQLForTest(store.SearchBlocksParams{Query: head.query, ReadScopes: head.scopes, Category: head.category, Tags: head.tags, Types: head.types, Limit: 10, Compact: true})
	ranked := testdb.ExplainCustom(t, planners.pool(pool, testdb.DeploymentRandomPageCost, nil), sql, args...)
	t.Logf("%s, ranked: %d buffers, %.0f ms", head.name, ranked.Buffers, ranked.ExecMs)
	if ranked.Buffers < exactTitleHeads/10 {
		t.Errorf("premise: the ranked head search reads %d buffers, the fixture does not show its cost", ranked.Buffers)
	}
	exactTitleHold(t, pool, planners)
}

// exactTitleHold holds every search of exactTitleCases to its bound.
func exactTitleHold(t *testing.T, pool *pgxpool.Pool, planners *rrPlanners) {
	t.Helper()
	for _, c := range exactTitleCases(exactTitleHeads / 2) {
		exactTitleRun(t, pool, planners, c, func(kind, rpc string, cost testdb.PlanCost) {
			t.Logf("%s (rpc %s, %s plan): %d buffers, bound %d: %s", c.name, rpc, kind, cost.Buffers, c.bound, headPlanChain(t, cost.Plan))
			if cost.Buffers > c.bound {
				t.Errorf("%s (rpc %s, %s plan): %d buffers, more than %d: %s", c.name, rpc, kind, cost.Buffers, c.bound, headPlanChain(t, cost.Plan))
			}
		})
	}
}

// TestSearchExactTitleBesideManyTenants: the scope of an arm is a column of the
// statement, so the planner counts the blocks of an average scope for it, in a
// custom plan too. Beside one large scope that average is far off, and an index
// of the scope with the title as a filter looks cheaper than the identity
// index. It then reads every block of the large scope.
//
// 100 small tenants are enough for that without a category. With one it takes
// an average scope of a single block, the store of many tenants that hold one
// block each; the statistic is set here instead of seeding a tenant for each
// head.
func TestSearchExactTitleBesideManyTenants(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	pool := testdb.SetupSeededTestDB(t, fmt.Sprintf("i343-title-%d-%d-1-100", exactTitleHeads, exactTitleCategories),
		exactTitleTenantSeed(exactTitleHeads, exactTitleCategories, 1, 100))
	t.Run("100 tenants of 100 blocks", func(t *testing.T) { exactTitleHold(t, pool, &rrPlanners{t: t}) })
	for _, sql := range []string{`ALTER TABLE context_blocks ALTER COLUMN scope SET (n_distinct = -1)`, `ANALYZE context_blocks`} {
		if _, err := pool.Exec(context.Background(), sql); err != nil {
			t.Fatal(err)
		}
	}
	t.Run("an average scope of one block", func(t *testing.T) { exactTitleHold(t, pool, &rrPlanners{t: t}) })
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
	planners := &rrPlanners{t: t}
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
		t.Skip("measurement; set CTX_TITLE_MEASURE to <heads>:<categories>[:<tenants>], comma separated")
	}
	for _, f := range strings.Split(sizes, ",") {
		var heads, categories, tenants int
		if n, err := fmt.Sscanf(f, "%d:%d:%d", &heads, &categories, &tenants); n < 2 || heads < 1000 || categories < 1 {
			t.Fatalf("size %q: %v", f, err)
		}
		start, foreign := time.Now(), exactTitleForeign
		if tenants > 0 {
			foreign = 1 // the tenants are the other scopes
		}
		pool := testdb.SetupSeededTestDB(t, fmt.Sprintf("i343-title-%d-%d-%d-%d", heads, categories, foreign, tenants), exactTitleTenantSeed(heads, categories, foreign, tenants))
		t.Logf("%d heads, %d other categories, %d tenants, seeded in %s", heads, categories, tenants, time.Since(start).Round(time.Second))
		planners := &rrPlanners{t: t}
		for _, c := range exactTitleCases(heads / 2) {
			exactTitleRun(t, pool, planners, c, func(kind, rpc string, cost testdb.PlanCost) {
				t.Logf("TITLE %d heads %d categories %d tenants | %s | rpc %s %s | %d buffers | %.2f ms | %s", heads, categories, tenants, c.name, rpc, kind, cost.Buffers, cost.ExecMs, headPlanChain(t, cost.Plan))
			})
		}
	}
}
