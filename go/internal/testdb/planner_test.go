//go:build integration

package testdb

import (
	"context"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
)

// TestDeploymentRandomPageCostIsThePostgresDefault: DeploymentRandomPageCost
// is what a server plans with that sets nothing (boot_val), on every image. The
// tests below and runPostgres take the constant as it is: with "1.1" in it
// every pull request would plan as timescaledb-tune does, and
// RandomPageCosts would hold one value twice.
func TestDeploymentRandomPageCostIsThePostgresDefault(t *testing.T) {
	var boot string
	if err := SetupTestDB(t).QueryRow(context.Background(),
		"SELECT boot_val FROM pg_settings WHERE name = 'random_page_cost'").Scan(&boot); err != nil {
		t.Fatal(err)
	}
	if boot != DeploymentRandomPageCost {
		t.Errorf("DeploymentRandomPageCost is %s, PostgreSQL's default %s", DeploymentRandomPageCost, boot)
	}
}

// TestContainerStartsAtTheDeploymentRandomPageCost: the server's own
// random_page_cost — what a session gets that sets none, read on a pool
// without the test binary's PGOPTIONS — is DeploymentRandomPageCost, and it
// comes from the command line runPostgres passes, on whatever image the run
// uses (the CI image's postgresql.conf says 1.1; the production image's
// default is 4 without any setting, which source tells apart).
func TestContainerStartsAtTheDeploymentRandomPageCost(t *testing.T) {
	pool := SetupTestDB(t)
	ctx := context.Background()
	cfg := pool.Config()
	delete(cfg.ConnConfig.RuntimeParams, "options") // PGOPTIONS
	p, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(p.Close)
	var setting, source string
	if err := p.QueryRow(ctx,
		"SELECT setting, source FROM pg_settings WHERE name = 'random_page_cost'").Scan(&setting, &source); err != nil {
		t.Fatal(err)
	}
	if setting != DeploymentRandomPageCost || source != "command line" {
		t.Errorf("the test container plans with random_page_cost %s (source %q), want %s from the command line", setting, source, DeploymentRandomPageCost)
	}
}

// TestExplainCustomStaysCustom: a driver-cached statement may turn to its
// generic plan at the sixth execution of a connection; an EXPLAIN that gets
// the arguments with it does not. Ten in a row on one connection keep the
// argument in the plan, and ExplainGeneric on the same one does not.
func TestExplainCustomStaysCustom(t *testing.T) {
	cfg := SetupTestDB(t).Config()
	cfg.MaxConns = 1
	one, err := pgxpool.NewWithConfig(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(one.Close)
	const sql = `SELECT id FROM context_blocks WHERE title = $1`
	for i := range 10 {
		if plan := ExplainCustom(t, one, sql, "the argument").Plan; !strings.Contains(plan, "the argument") {
			t.Fatalf("execution %d is not planned with its argument:\n%s", i+1, plan)
		}
	}
	if plan := ExplainGeneric(t, one, sql, "the argument").Plan; strings.Contains(plan, "the argument") {
		t.Errorf("the generic plan holds the argument:\n%s", plan)
	}
}

// TestClientToolSeesPGOPTIONS: a client program in the container runs with the
// test binary's PGOPTIONS, as every pool does.
func TestClientToolSeesPGOPTIONS(t *testing.T) {
	_, dsn := SetupTestDBWithDSN(t)
	for _, v := range RandomPageCosts {
		t.Setenv("PGOPTIONS", "-c random_page_cost="+v)
		if code, out := RunClientTool(t, dsn, "psql", "-XAtc", "SHOW random_page_cost"); code != 0 || strings.TrimSpace(out) != v {
			t.Errorf("psql with PGOPTIONS random_page_cost=%s: exit %d, %q", v, code, out)
		}
	}
}

// TestWithRandomPageCostHoldsOnEveryConnection: every connection of the pool
// plans with the value, a RESET ALL keeps it (it is the session default), and
// the caller's pool keeps its own.
func TestWithRandomPageCostHoldsOnEveryConnection(t *testing.T) {
	pool := SetupTestDB(t)
	ctx := context.Background()
	var own string
	if err := pool.QueryRow(ctx, "SHOW random_page_cost").Scan(&own); err != nil {
		t.Fatal(err)
	}
	for _, v := range RandomPageCosts {
		p := WithRandomPageCost(t, pool, v)
		for i := 0; i < 3; i++ {
			conn, err := p.Acquire(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Release()
			for _, st := range []string{"", "RESET ALL"} {
				if st != "" {
					if _, err := conn.Exec(ctx, st); err != nil {
						t.Fatal(err)
					}
				}
				var got string
				if err := conn.QueryRow(ctx, "SHOW random_page_cost").Scan(&got); err != nil {
					t.Fatal(err)
				}
				if got != v {
					t.Errorf("connection %d of the pool with %s, after %q: random_page_cost %s", i, v, st, got)
				}
			}
		}
	}
	var after string
	if err := pool.QueryRow(ctx, "SHOW random_page_cost").Scan(&after); err != nil {
		t.Fatal(err)
	}
	if after != own {
		t.Errorf("the caller's pool runs with random_page_cost %s, had %s", after, own)
	}
}
