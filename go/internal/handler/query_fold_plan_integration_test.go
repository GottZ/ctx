//go:build integration

package handler

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/testdb"
)

const (
	probePlanScope  = "probe-plan"
	probePlanBlocks = 20_000
)

// probePlanSeed fills one scope with knowledge blocks and no block of an
// aggregating type, the corpus the presence probe has to search in vain. The
// rows carry fixed instants: nothing the planner reads depends on the day the
// test runs, and context_blocks is no hypertable.
func probePlanSeed(ctx context.Context, pool *pgxpool.Pool) error {
	for _, st := range []string{
		fmt.Sprintf(`INSERT INTO context_blocks (category, title, content, scope, type_name, created_at, updated_at)
			SELECT 'learnings', 'probe plan ' || g, 'probe plan body ' || g, '%s', 'knowledge',
			       timestamptz '2026-01-01 00:00:00+00' + g * interval '1 second',
			       timestamptz '2026-01-01 00:00:00+00' + g * interval '1 second'
			  FROM generate_series(1, %d) g`, probePlanScope, probePlanBlocks),
		`VACUUM (ANALYZE) context_blocks`,
	} {
		if _, err := pool.Exec(ctx, st); err != nil {
			return fmt.Errorf("%w\n%s", err, st)
		}
	}
	return nil
}

// explainedPool is a pool of one connection on the database of pool that
// hands every plan the server ran to the returned slice (auto_explain as a
// notice), so a test reads the plan of the very statement the handler sent.
// It is written and read on the test's goroutine: pgx delivers a notice
// while the call that caused it runs.
func explainedPool(t *testing.T, pool *pgxpool.Pool) (*pgxpool.Pool, *[]string) {
	t.Helper()
	var plans []string
	cfg := pool.Config()
	cfg.MaxConns = 1
	cfg.ConnConfig.OnNotice = func(_ *pgconn.PgConn, n *pgconn.Notice) {
		if strings.Contains(n.Message, "plan:") {
			plans = append(plans, n.Message)
		}
	}
	cfg.AfterConnect = func(ctx context.Context, c *pgx.Conn) error {
		for _, s := range []string{
			`LOAD 'auto_explain'`,
			`SET auto_explain.log_min_duration = 0`,
			`SET auto_explain.log_analyze = on`,
			`SET auto_explain.log_buffers = on`,
			`SET auto_explain.log_timing = off`,
			`SET auto_explain.log_level = 'notice'`,
		} {
			if _, err := c.Exec(ctx, s); err != nil {
				return fmt.Errorf("%s: %w", s, err)
			}
		}
		return nil
	}
	p, err := pgxpool.NewWithConfig(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(p.Close)
	return p, &plans
}

// TestAggregateOverFetchProbeKeepsItsIndex (issue #536): on an instance
// without an aggregating block the presence probe looks its types up in an
// index on every execution. Sent through pgx's statement cache it was a sequential scan of
// the whole table from its sixth execution on a connection: the generic plan
// knows neither the types nor the scopes, expects the first row to match and
// prices the scan at next to nothing. The plans read here are the ones the
// server ran for the handler's own statement.
func TestAggregateOverFetchProbeKeepsItsIndex(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	seeded := testdb.SetupSeededTestDB(t, fmt.Sprintf("probe-plan-%d", probePlanBlocks), probePlanSeed)
	ctx := context.Background()
	for _, rpc := range testdb.RandomPageCosts {
		t.Run("random_page_cost "+rpc, func(t *testing.T) {
			pool, plans := explainedPool(t, testdb.WithRandomPageCost(t, seeded, rpc))
			h := &QueryHandler{pool: pool}
			for i := 1; i <= 7; i++ { // past the five executions after which a named statement may turn generic
				*plans = nil
				if got := h.aggregateOverFetchLimit(ctx, 200, []string{"comment"}, []string{probePlanScope}); got != 200 {
					t.Fatalf("execution %d: limit %d, want the base 200 (no comment in the scope)", i, got)
				}
				if len(*plans) != 1 {
					t.Fatalf("execution %d: %d plans reported, want the probe's one: %q", i, len(*plans), *plans)
				}
				plan := (*plans)[0]
				if strings.Contains(plan, "Seq Scan") || !strings.Contains(plan, "Index Cond: (type_name = ANY") {
					t.Errorf("execution %d: the probe does not look its types up in an index:\n%s", i, plan)
				}
				if i == 7 {
					t.Logf("execution 7:\n%s", plan)
				}
			}
		})
	}
}

// TestAggregateOverFetchProbeWithoutDescriptionCache: the probe still answers
// on a pool whose connection string turns pgx's description cache off, where
// store.CustomPlanMode sends it in another mode. The probe degrades to the
// base limit on an error, so a refused mode would only show as a window that
// never widens.
func TestAggregateOverFetchProbeWithoutDescriptionCache(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	pool := testdb.SetupTestDB(t)
	seedScaleCorpus(t, pool)
	cfg := pool.Config()
	cfg.ConnConfig.DescriptionCacheCapacity = 0
	ctx := context.Background()
	bare, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(bare.Close)
	h := &QueryHandler{pool: bare}
	if got := h.aggregateOverFetchLimit(ctx, 200, []string{"comment"}, []string{scaleHome}); got != 400 {
		t.Errorf("limit %d with the description cache off, want 400 (the scope holds comments)", got)
	}
}
