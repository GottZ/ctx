//go:build integration

// Issue #239, the background arm's side: backfillStep peeks the oldest
// pending block of the tenant's owned scopes on idx_embedding_pending
// (created_at), and when that block has no embed chain it narrows the pick to
// the classes the chain serves and peeks again, filtering scope and class row
// by row. Each pick so walked past every pending block no embed backend may
// receive and, on the generic plan a driver-cached statement switches to
// after its fifth execution, past the pending blocks of every scope the
// tenant does not own.
//
// The cost pin: every pick statement of one backfillStep costs no more than
// reading the block it picks by primary key once for every class and set it asks
// (pickCost), whether 10 000 or 100 000 such rows are pending, on the generic
// plan and on the custom plan. The fixture, oldest first, per size n: n credentials
// blocks of the tenant's scope (the embed pool takes no credentials); n
// servable blocks of a scope no tenant here owns; n blocks of an owned scope
// whose floor is above every embed backend; then the one servable block S of
// the tenant. The owned pass picks S; the legacy unbounded pass (owned ==
// nil) picks the oldest block of the scope nobody owns.
//
//	go test -tags=integration ./internal/events/ -run TestBackfillStepPickCost -count=1 -v
package events

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/config"
	"github.com/GottZ/ctx/internal/dispatch"
	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

// pickTracer keeps the backfill pick statements a pool runs.
type pickTracer struct {
	mu    sync.Mutex
	stmts []pickStmt
}

type pickStmt struct {
	sql  string
	args []any
}

func (p *pickTracer) TraceQueryStart(ctx context.Context, _ *pgx.Conn, d pgx.TraceQueryStartData) context.Context {
	if strings.HasPrefix(strings.TrimSpace(d.SQL), "SELECT") &&
		strings.Contains(d.SQL, "FROM context_blocks") && strings.Contains(d.SQL, "embedding IS NULL") {
		p.mu.Lock()
		p.stmts = append(p.stmts, pickStmt{d.SQL, d.Args})
		p.mu.Unlock()
	}
	return ctx
}

func (p *pickTracer) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func (p *pickTracer) take() []pickStmt {
	p.mu.Lock()
	defer p.mu.Unlock()
	s := p.stmts
	p.stmts = nil
	return s
}

// pickCost is what a pick statement of the fixture may cost, in the state it is
// measured in. A pick has a branch per class for the unembedded set and one for
// the stale set. The classes are the fixture's, whatever the statement was sent
// with: every level but credentials, of the one owned scope that takes blocks or
// of all. A pick may cost, per branch, the block the pass picked, read by
// primary key, with what decides on it: its memo, the rows of its type in the
// registry, the tenant of its scope. Most branches find no block and read less,
// one descent of an index of fewer rows; one that walks rows it does not return
// reads hundreds. On top, the definitions of the indexes the statement checks
// before a stale branch runs. The re-read of the picked block by its id may
// cost two such reads: it locks the row, and the type's answer comes to the
// registry twice.
func pickCost(t *testing.T, pool *pgxpool.Pool, st pickStmt, picked string) (buffers int64) {
	t.Helper()
	const read = `SELECT b.id, EXISTS (SELECT 1 FROM context_embed_failures f WHERE f.block_id = b.id),
		       (SELECT count(*) FROM context_block_types t WHERE t.name = b.type_name),
		       (SELECT count(*) FROM context_tenant_scopes s WHERE s.scope = b.scope)
		  FROM context_blocks b WHERE b.id = $1::uuid`
	reads := 2
	for _, ix := range []string{store.StaleSensIndex, store.StaleScopeSensIndex} {
		if strings.Contains(st.sql, ix) {
			buffers += testdb.IndexDefinitionBuffers(t, pool, ix)
			reads = 2 * (len(backfillSensLevels) - 1)
		}
	}
	testdb.ExplainCustom(t, pool, read, picked) // unmeasured: what the connection has not cached yet
	return buffers + int64(reads)*testdb.ExplainCustom(t, pool, read, picked).Buffers
}

const (
	stepCostOwned   = "bsc-owned"
	stepCostLifted  = "bsc-lifted"
	stepCostForeign = "bsc-foreign"
)

// seedStepCost grows the fixture of the file comment from its current size
// to n. Group g's row i stands at 2026-01-01 + g days + i ms, so every
// group is older than the next one and all are older than S.
func seedStepCost(t *testing.T, pool *pgxpool.Pool, from, n int) {
	t.Helper()
	ctx := context.Background()
	if from == 0 {
		if _, err := pool.Exec(ctx,
			`INSERT INTO context_blocks (category, title, content, scope, sensitivity, created_at, updated_at)
			 VALUES ('learnings', 'bsc servable', 'the block the owned pass picks', $1, 'public', '2026-02-01', now())`,
			stepCostOwned); err != nil {
			t.Fatalf("seed S: %v", err)
		}
	}
	// Groups 3 to 5 are the same classes marked stale (issue #198, part B),
	// younger than groups 0 to 2, so the unbounded pass still picks the
	// foreign group's oldest row: the stale branches of every pick have n
	// rows per class they cannot return. They carry no vector (a vector per
	// row would cost 4 kB each), which puts them in the unembedded set as
	// well; the unembedded branches read no row of these classes either.
	var inserts []testdb.Statement
	for g, grp := range []struct {
		scope, sens string
		stale       bool
	}{
		{stepCostOwned, "credentials", false},
		{stepCostForeign, "public", false},
		{stepCostLifted, "public", false},
		{stepCostOwned, "credentials", true},
		{stepCostForeign, "public", true},
		{stepCostLifted, "public", true},
	} {
		inserts = append(inserts, testdb.Statement{SQL: `INSERT INTO context_blocks (category, title, content, scope, sensitivity, embedding_stale, created_at, updated_at)
			 SELECT 'learnings', 'bsc ' || $1 || ' ' || $6::text || i, 'pending row ' || i, $1, $2, $7,
			        timestamptz '2026-01-01' + make_interval(days => $3::int, secs => i / 1000.0), now()
			   FROM generate_series($4::int + 1, $5::int) i`,
			Args: []any{grp.scope, grp.sens, g, from, n, map[bool]string{true: "stale ", false: ""}[grp.stale], grp.stale}})
	}
	testdb.ExecSideBySide(t, pool, inserts)
	if _, err := pool.Exec(ctx, `ANALYZE context_blocks`); err != nil {
		t.Fatalf("analyze: %v", err)
	}
}

func TestBackfillStepPickCost(t *testing.T) {
	pool, dsn := testdb.SetupTestDBWithDSN(t)
	ctx := context.Background()
	tracer := &pickTracer{}
	pcfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatalf("parse dsn: %v", err)
	}
	pcfg.ConnConfig.Tracer = tracer
	traced, err := pgxpool.NewWithConfig(ctx, pcfg)
	if err != nil {
		t.Fatalf("traced pool: %v", err)
	}
	t.Cleanup(traced.Close)

	srv := headOfLineEmbedServer(t)
	noCreds := embedPoolRow("embed-no-credentials", srv.URL, 100)
	noCreds.Trust = backends.TrustNoCredentials
	d := dispatch.New(nil, dispatch.DefaultSettings())
	t.Cleanup(d.Close)
	bpool := backends.NewPool(nil, nil)
	bpool.SeedSnapshotForTest([]backends.Backend{noCreds})
	cfg := &config.Config{
		EmbedBackfill: config.EmbedBackfillConfig{Interval: time.Hour, BackoffBase: time.Hour, BackoffCap: 24 * time.Hour},
	}
	cfg.Pool.ScopeSensitivityFloor = config.ScopeFloor{stepCostLifted: backends.SensCredentials}
	s := NewScheduler(traced, config.NewStore(cfg), bpool, StartupConfig{DreamEnabled: false})
	s.SetDispatcher(d)

	passes := []struct {
		name, tenant, want string
		owned              []string
	}{
		{"owned", stepCostOwned, "bsc servable", []string{stepCostOwned, stepCostLifted}},
		{"unbounded", "_global", "bsc " + stepCostForeign + " 1", nil},
	}
	sizes := []int{10_000, 100_000}
	sent := make(map[string]int)
	from := 0
	// The generic plan of ctx_block_type_never_embedded, which a pick asks for
	// the block it finds: its first five executions on a connection would each
	// be planned anew, and read the catalog for it, within the pick.
	measured := testdb.WithSessionSettings(t, pool, map[string]string{"plan_cache_mode": "force_generic_plan"})
	for _, n := range sizes {
		seedStepCost(t, pool, from, n)
		from = n
		for _, p := range passes {
			tracer.take()
			ok, err := s.backfillOneEmbedding(ctx, s.newRouter(cfg, p.tenant), cfg, p.owned)
			if err != nil || !ok {
				t.Fatalf("%s at %d: backfilled=%v err=%v, want true/nil", p.name, n, ok, err)
			}
			stmts := tracer.take()
			var picked, title string
			if err := pool.QueryRow(ctx, `SELECT id::text, title FROM context_blocks WHERE embedding IS NOT NULL`).Scan(&picked, &title); err != nil {
				t.Fatalf("%s at %d: the embedded block: %v", p.name, n, err)
			}
			if title != p.want {
				t.Fatalf("%s at %d: embedded %q, want %q", p.name, n, title, p.want)
			}
			// Back to pending, so every statement is read against the queue
			// it picked from.
			if _, err := pool.Exec(ctx, `UPDATE context_blocks SET embedding = NULL, embed_model = NULL WHERE embedding IS NOT NULL`); err != nil {
				t.Fatalf("reset: %v", err)
			}
			t.Logf("%s pass at %d rows per group:", p.name, n)
			if sent[p.name] == 0 {
				sent[p.name] = len(stmts)
			}
			if len(stmts) == 0 || len(stmts) != sent[p.name] {
				t.Fatalf("%s at %d: %d pick statements, %d at %d", p.name, n, len(stmts), sent[p.name], sizes[0])
			}
			// The pin is about what a pick reads; maintenance beside it is not
			// part of that.
			release := testdb.HoldMaintenance(t, pool)
			for i, st := range stmts {
				limit := pickCost(t, measured, st, picked)
				// Generic and custom plan of each statement: the first five
				// executions of a driver-cached statement run custom plans, and
				// the plan cache keeps them while they look cheaper.
				for _, plan := range []struct {
					form    string
					explain func(*testing.T, *pgxpool.Pool, string, ...any) testdb.PlanCost
				}{{"generic", testdb.ExplainGeneric}, {"custom", testdb.ExplainCustom}} {
					plan.explain(t, measured, st.sql, st.args...) // unmeasured: what the connection has not cached yet
					c := plan.explain(t, measured, st.sql, st.args...)
					t.Logf("statement %d (%s plan): %v, limit %d", i+1, plan.form, c, limit)
					if c.Buffers > limit {
						t.Errorf("%s pass at %d rows per group, statement %d (%s plan): %d buffers, more than %d — the pick reads rows it does not return",
							p.name, n, i+1, plan.form, c.Buffers, limit)
					}
				}
			}
			release()
		}
	}
}
