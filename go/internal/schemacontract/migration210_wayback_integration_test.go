//go:build integration

package schemacontract

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

// wayBack210 is the way back of migration 210 as docs/operations.md has it.
func wayBack210(t *testing.T) string {
	t.Helper()
	doc, err := os.ReadFile("../../../docs/operations.md")
	if err != nil {
		t.Fatal(err)
	}
	_, section, ok := strings.Cut(string(doc), "\n### Migration 210")
	if !ok {
		t.Fatal("docs/operations.md has no section of migration 210")
	}
	section, _, _ = strings.Cut(section, "\n### ")
	_, sql, ok := strings.Cut(section, "```sql\nBEGIN;\n")
	sql, _, end := strings.Cut(sql, "\n```")
	if !ok || !end || !strings.Contains(sql, "DELETE FROM _migrations WHERE version = 210;") {
		t.Fatal("the section of migration 210 has no way back")
	}
	return "BEGIN;\n" + sql
}

// TestMigration210WayBack: the statements of docs/operations.md take a database
// from 210 to the schema a database at 209 has, counters included, and the next
// start takes it to 210 again.
func TestMigration210WayBack(t *testing.T) {
	ctx := context.Background()
	schema := func(pool *pgxpool.Pool) string {
		t.Helper()
		live, err := Introspect(ctx, pool)
		if err != nil {
			t.Fatal(err)
		}
		// What the contract does not read: constraints, the statistics of the
		// title and the comments.
		var rest string
		if err := pool.QueryRow(ctx, `SELECT
			(SELECT string_agg(conrelid::regclass || ' ' || conname || ' ' || pg_get_constraintdef(oid), E'\n' ORDER BY conrelid::regclass::text, conname) FROM pg_constraint WHERE connamespace = 'public'::regnamespace)
			|| (SELECT COALESCE(attstattarget::text, 'default') FROM pg_attribute WHERE attrelid = 'context_blocks'::regclass AND attname = 'title')
			|| obj_description('context_block_counts'::regclass)
			|| (SELECT max(version) FROM _migrations)`).Scan(&rest); err != nil {
			t.Fatal(err)
		}
		out, err := json.MarshalIndent(live, "", " ")
		if err != nil {
			t.Fatal(err)
		}
		return string(out) + rest
	}
	want := schema(testdb.SetupTestDBUpTo(t, 209))

	for name, c := range map[string]struct{ unfinished, others bool }{
		"after the drops":                          {},
		"beside unfinished old indexes":            {unfinished: true},
		"beside other indexes under the new names": {others: true},
	} {
		t.Run(name, func(t *testing.T) { testWayBack210(t, schema, want, c.unfinished, c.others) })
	}
}

// others are indexes of an operator that hold two of the names of migration 210:
// the file leaves them alone, and so has its way back to.
func testWayBack210(t *testing.T, schema func(*pgxpool.Pool) string, want string, unfinished, others bool) {
	ctx := context.Background()
	operators := []string{"idx_embedding_stale_type_scope", "idx_blobs_scope_updated"}
	pool := testdb.SetupTestDBUpTo(t, 209)
	write := func(from, to int) {
		t.Helper()
		if _, err := pool.Exec(ctx, `INSERT INTO context_blocks (category, title, content, scope, type_name, is_archived)
			SELECT 'c-' || i % 3, 't ' || i, 'b', 's-' || i % 2, (ARRAY['knowledge', 'reference'])[i % 2 + 1], i % 5 = 0 FROM generate_series($1::int, $2::int) i`, from, to); err != nil {
			t.Fatal(err)
		}
	}
	write(1, 100)
	if others {
		if _, err := pool.Exec(ctx, `CREATE INDEX `+operators[0]+` ON context_blocks (type_name); CREATE INDEX `+operators[1]+` ON context_blobs (scope)`); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.RunMigrationsUpTo(ctx, pool, 210); err != nil {
		t.Fatal(err)
	}
	write(101, 150)
	if _, err := store.FoldBlockCountDeltas(ctx, pool); err != nil {
		t.Fatal(err)
	}
	write(151, 170)
	if unfinished {
		for _, s := range []string{
			`CREATE UNIQUE INDEX uq_context_category_title_scope ON context_blocks (category, title, scope) WHERE NOT is_archived`,
			`CREATE INDEX idx_blocks_dream_keywords_pending ON context_blocks (id) WHERE dream_keywords IS NULL AND NOT is_archived`,
			`UPDATE pg_index SET indisvalid = false WHERE indexrelid IN ('uq_context_category_title_scope'::regclass, 'idx_blocks_dream_keywords_pending'::regclass)`,
		} {
			if _, err := pool.Exec(ctx, s); err != nil {
				t.Fatal(err)
			}
		}
	}
	if _, err := pool.Exec(ctx, wayBack210(t)); err != nil {
		t.Fatalf("way back: %v", err)
	}
	if others {
		for _, name := range operators {
			if _, err := pool.Exec(ctx, `DROP INDEX `+name); err != nil {
				t.Errorf("the way back took an index that is not migration 210's: %v", err)
			}
		}
	}
	if got := schema(pool); got != want {
		g, w := strings.Split(got, "\n"), strings.Split(want, "\n")
		for i := range min(len(g), len(w)) {
			if g[i] != w[i] {
				t.Fatalf("the schema after the way back differs from 209's at line %d:\n %s\nwant\n %s", i, strings.Join(g[i:min(i+6, len(g))], "\n "), w[i])
			}
		}
		t.Fatalf("the schema after the way back has %d lines, 209's %d", len(g), len(w))
	}
	var invalid int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM pg_index WHERE NOT indisvalid`).Scan(&invalid); err != nil || invalid != 0 {
		t.Errorf("%d invalid indexes after the way back (%v)", invalid, err)
	}
	// The store of the releases before 210 finds its target.
	if _, err := pool.Exec(ctx, `INSERT INTO context_blocks (category, title, content, scope) VALUES ('c-1', 't 1', 'again', 's-1')
		ON CONFLICT (category, title, scope) WHERE NOT is_archived DO UPDATE SET content = EXCLUDED.content`); err != nil {
		t.Errorf("a store after the way back: %v", err)
	}
	write(171, 180) // the triggers of 209 count on
	var drift int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM (
		SELECT scope, category, is_archived, guard_status, sum(n) AS n FROM (SELECT * FROM context_block_counts UNION ALL SELECT * FROM context_block_count_deltas) k GROUP BY 1, 2, 3, 4) k
		FULL JOIN (SELECT scope::text, category::text, is_archived, guard_status::text, count(*) AS n FROM context_blocks GROUP BY 1, 2, 3, 4) b
		  ON (k.scope, k.category, k.is_archived) = (b.scope, b.category, b.is_archived) AND k.guard_status IS NOT DISTINCT FROM b.guard_status
		WHERE k.n IS DISTINCT FROM b.n`).Scan(&drift); err != nil || drift != 0 {
		t.Errorf("%d counters differ from the blocks after the way back (%v)", drift, err)
	}

	if err := store.RunMigrations(ctx, pool); err != nil {
		t.Fatalf("210 again: %v", err)
	}
	if err := store.BackfillChecksums(ctx, pool); err != nil {
		t.Fatal(err)
	}
	if _, err := store.SettleIndexes(ctx, pool, true, time.Minute); err != nil { // migration 212's
		t.Fatal(err)
	}
	report, err := Check(ctx, pool)
	if err != nil || report.Status != StatusOK {
		t.Errorf("210 again: %s, %+v, %v", report.Status, report.Drifts, err)
	}
}
