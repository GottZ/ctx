//go:build integration

package schemacontract

import (
	"context"
	"os"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

// TestPendingListLimitIsTheOperators: the bound of the full-text indexes'
// pending lists (migration 215) is the operator's to change and to take away
// without a finding of the contract; every other difference of the two indexes
// stays one.
func TestPendingListLimitIsTheOperators(t *testing.T) {
	ctx := context.Background()
	pool := testdb.SetupTestDB(t)
	for _, c := range []struct{ stmt, detail string }{
		{`SELECT 1`, ""},
		{`ALTER INDEX idx_context_ts_de SET (gin_pending_list_limit = 256)`, ""},
		{`ALTER INDEX idx_context_ts_de RESET (gin_pending_list_limit)`, ""},
		// The guard knows this one by its whole definition and stops reading it.
		{`ALTER INDEX idx_blocks_guard_keys SET (gin_pending_list_limit = 256)`, "reloptions gin_pending_list_limit: manifest= live=256"},
		{`ALTER INDEX idx_embedding_pending_sens SET (fillfactor = 70)`, "reloptions fillfactor: manifest= live=70"},
		{`ALTER INDEX idx_context_ts_de SET (gin_pending_list_limit = 256, fastupdate = off)`, "reloptions fastupdate: manifest= live=off"},
		{`DROP INDEX idx_context_ts_de; CREATE INDEX idx_context_ts_de ON context_blocks USING gin (ts_de) WITH (gin_pending_list_limit = 1024)`, otherIndexDef},
	} {
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(ctx, c.stmt); err != nil {
			t.Fatalf("%s: %v", c.stmt, err)
		}
		live, err := Introspect(ctx, tx)
		_ = tx.Rollback(ctx)
		if err != nil {
			t.Fatal(err)
		}
		drifts := diffIndexes(Embedded(), live)
		if c.detail == "" && len(drifts) != 0 || c.detail != "" && (len(drifts) != 1 || !strings.HasPrefix(drifts[0].Detail, c.detail)) {
			t.Errorf("%s: %+v, want %q", c.stmt, drifts, c.detail)
		}
	}
}

// TestMigration215WayBack: the statements of docs/operations.md take a database
// from 215 to what it was at 214, the two parameters included, and the next
// start sets them again.
func TestMigration215WayBack(t *testing.T) {
	ctx := context.Background()
	wayBack := wayBack215(t)
	// What the contract leaves out is the whole of this file.
	state := func(pool *pgxpool.Pool) (s string) {
		t.Helper()
		if err := pool.QueryRow(ctx, `SELECT string_agg(pg_get_indexdef(oid), '; ' ORDER BY relname) || ' ' || (SELECT max(version) FROM _migrations)
			FROM pg_class WHERE relname IN ('idx_context_ts_de', 'idx_context_ts_en')`).Scan(&s); err != nil {
			t.Fatal(err)
		}
		return s
	}

	pool := testdb.SetupTestDBUpTo(t, 214)
	before := state(pool)
	if err := store.RunMigrations(ctx, pool); err != nil {
		t.Fatal(err)
	}
	after := state(pool)
	if strings.Count(after, "gin_pending_list_limit='1024'") != 2 {
		t.Fatalf("at 215: %s", after)
	}
	if _, err := pool.Exec(ctx, wayBack219(t)); err != nil {
		t.Fatalf("way back of 219, which comes first: %v", err)
	}
	if _, err := pool.Exec(ctx, wayBack218(t)); err != nil {
		t.Fatalf("way back of 218, which comes next: %v", err)
	}
	if _, err := pool.Exec(ctx, wayBack217(t)); err != nil {
		t.Fatalf("way back of 217, which comes next: %v", err)
	}
	if _, err := pool.Exec(ctx, wayBack216(t)); err != nil {
		t.Fatalf("way back of 216, which comes next: %v", err)
	}
	for range 2 { // a second run of it finds nothing to do
		for stmt := range strings.SplitSeq(wayBack, ";\n") { // each by itself, as psql sends them
			if _, err := pool.Exec(ctx, stmt); err != nil {
				t.Fatalf("way back, %s: %v", stmt, err)
			}
		}
	}
	if got := state(pool); got != before {
		t.Errorf("after the way back %s, want %s", got, before)
	}
	if err := store.RunMigrations(ctx, pool); err != nil {
		t.Fatalf("215 again: %v", err)
	}
	if err := store.BackfillChecksums(ctx, pool); err != nil {
		t.Fatal(err)
	}
	if got := state(pool); got != after {
		t.Errorf("215 again: %s, want %s", got, after)
	}
	if report, err := Check(ctx, pool); err != nil || report.Status != StatusOK {
		t.Errorf("215 again: %s, %+v, %v", report.Status, report.Drifts, err)
	}
}

// wayBack215 is the way back of migration 215 in docs/operations.md.
func wayBack215(t *testing.T) string {
	t.Helper()
	doc, err := os.ReadFile("../../../docs/operations.md")
	if err != nil {
		t.Fatal(err)
	}
	_, section, _ := strings.Cut(string(doc), "\n### Migration 215")
	section, _, _ = strings.Cut(section, "\n### ")
	_, wayBack, _ := strings.Cut(section, "**Way back**")
	_, wayBack, found := strings.Cut(wayBack, "```sql\n")
	wayBack, _, ended := strings.Cut(wayBack, "\n```")
	if !found || !ended || !strings.Contains(wayBack, "DELETE FROM _migrations WHERE version = 215;") {
		t.Fatal("docs/operations.md has no way back of migration 215")
	}
	return wayBack
}
