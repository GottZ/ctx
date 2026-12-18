//go:build integration

package record_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/pgxdb"
	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

// Migration 204 (issue #677): the table, its hypertable and its indexes; the
// file applies beside transactions that hold the tables ctx writes most
// (a block row, a fresh context_llm_log chunk) without waiting for them;
// and the way back of its header — DROP TABLE, DELETE the _migrations row —
// leaves the catalog of 203.
//
//	go test -tags=integration ./internal/callarchive/record/ -run TestMigration204 -count=1 -v

const m204 = 204

// m204Catalog is what a migration of this kind can touch: the relations of
// the schema and of TimescaleDB's internal schema, the columns and indexes of
// the schema, the hypertables and the version rows.
func m204Catalog(t *testing.T, ctx context.Context, pool *pgxpool.Pool) string {
	t.Helper()
	var parts []string
	for _, sql := range []string{
		`SELECT n.nspname || '.' || c.relname || ' ' || c.relkind::text FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
		  WHERE n.nspname IN (current_schema(), '_timescaledb_internal') ORDER BY 1`,
		`SELECT table_name || '.' || column_name || ' ' || data_type || ' ' || is_nullable || ' ' || coalesce(column_default, '')
		   FROM information_schema.columns WHERE table_schema = current_schema() ORDER BY table_name, ordinal_position`,
		`SELECT indexdef FROM pg_indexes WHERE schemaname = current_schema() ORDER BY indexname`,
		`SELECT schema_name || '.' || table_name FROM _timescaledb_catalog.hypertable ORDER BY 1`,
		`SELECT version::text FROM _migrations ORDER BY version`,
	} {
		rows, err := pool.Query(ctx, sql)
		if err != nil {
			t.Fatalf("catalog: %v", err)
		}
		lines, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			t.Fatalf("catalog: %v", err)
		}
		parts = append(parts, lines...)
	}
	return strings.Join(parts, "\n")
}

func TestMigration204WayBack(t *testing.T) {
	ctx := context.Background()
	pool := testdb.SetupTestDBUpTo(t, m204-1)
	at203 := m204Catalog(t, ctx, pool)

	// Beside the writers: a transaction that holds a block row and one that
	// created a new chunk of context_llm_log stay open while 204 applies.
	holdBlock, err := pool.Begin(ctx) //nolint:forbidigo // test: a transaction held open on purpose
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = holdBlock.Rollback(ctx) }()
	if _, err := holdBlock.Exec(ctx, `INSERT INTO context_blocks (category, title, content, scope) VALUES ('learnings', 'm204', 'held', 'private')`); err != nil {
		t.Fatal(err)
	}
	holdLog, err := pool.Begin(ctx) //nolint:forbidigo // test: a transaction held open on purpose
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = holdLog.Rollback(ctx) }()
	if _, err := holdLog.Exec(ctx, `INSERT INTO context_llm_log (pipeline, model, host, created_at) VALUES ('m204', 'm', 'h', now() + interval '400 days')`); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	if err := store.RunMigrationsUpTo(ctx, pool, m204); err != nil {
		t.Fatalf("migrate to 204 beside open writers: %v", err)
	}
	took := time.Since(start)
	t.Logf("migration 204 applied in %s beside an open block insert and an open new llm_log chunk", took.Round(time.Microsecond))
	if took > 2*time.Second {
		t.Errorf("204 took %s beside the writers — it waited for one of them", took)
	}
	_ = holdBlock.Rollback(ctx)
	_ = holdLog.Rollback(ctx)

	var interval string
	if err := pool.QueryRow(ctx, `SELECT time_interval::text FROM timescaledb_information.dimensions
	  WHERE hypertable_schema = current_schema() AND hypertable_name = 'context_call_archive'`).Scan(&interval); err != nil {
		t.Fatalf("the archive is no hypertable: %v", err)
	}
	if interval != "1 day" {
		t.Errorf("chunk interval %s, want 1 day", interval)
	}
	var idx int
	if err := pool.QueryRow(ctx, `SELECT count(*)::int FROM pg_indexes WHERE schemaname = current_schema() AND tablename = 'context_call_archive'
	  AND indexname IN ('idx_call_archive_scopes', 'idx_call_archive_block_ids', 'idx_call_archive_call', 'idx_call_archive_pipeline')`).Scan(&idx); err != nil || idx != 4 {
		t.Errorf("indexes %d (err %v), want 4", idx, err)
	}
	// A row in it, so the way back drops chunks too.
	if _, err := pool.Exec(ctx, `INSERT INTO context_call_archive (pipeline, scopes) VALUES ('m204', ARRAY['private'])`); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO context_call_archive (pipeline, scopes) VALUES ('m204', ARRAY[]::text[])`); err == nil {
		t.Error("a row without a scope was accepted")
	}

	// The way back, exactly the statements of the header.
	if err := pgxdb.Write(ctx, pool, pgxdb.At("m204 way back"), func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `DROP TABLE context_call_archive`); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `DELETE FROM _migrations WHERE version = 204`)
		return err
	}); err != nil {
		t.Fatalf("way back: %v", err)
	}
	if back := m204Catalog(t, ctx, pool); back != at203 {
		t.Errorf("the way back does not leave the catalog of 203:\n%s", diffLines(at203, back))
	}
	// And forward again: the file applies a second time.
	if err := store.RunMigrationsUpTo(ctx, pool, m204); err != nil {
		t.Fatalf("migrate to 204 after the way back: %v", err)
	}
}

func diffLines(a, b string) string {
	in := map[string]int{}
	for _, l := range strings.Split(a, "\n") {
		in[l]++
	}
	var out []string
	for _, l := range strings.Split(b, "\n") {
		if in[l] > 0 {
			in[l]--
			continue
		}
		out = append(out, "+ "+l)
	}
	for l, n := range in {
		for range n {
			out = append(out, "- "+l)
		}
	}
	return strings.Join(out, "\n")
}
