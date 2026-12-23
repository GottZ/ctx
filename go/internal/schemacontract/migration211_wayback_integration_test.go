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

// TestMigration211WayBack: the statements of docs/operations.md take a
// database from 211 to the schema of one at 210, with a re-embed migration of
// this release under way: its vectors, counters and status stay, its reference
// does not. The next start takes the schema to 211 again, and the migration
// then has no reference.
func TestMigration211WayBack(t *testing.T) {
	ctx := context.Background()
	doc, err := os.ReadFile("../../../docs/operations.md")
	if err != nil {
		t.Fatal(err)
	}
	_, section, _ := strings.Cut(string(doc), "\n### Migration 211")
	section, _, _ = strings.Cut(section, "\n### ")
	_, wayBack, found := strings.Cut(section, "```sql\n")
	wayBack, _, ended := strings.Cut(wayBack, "\n```")
	if !found || !ended || !strings.Contains(wayBack, "DELETE FROM _migrations WHERE version = 211;") {
		t.Fatal("docs/operations.md has no way back of migration 211")
	}
	schema := func(pool *pgxpool.Pool) string {
		t.Helper()
		live, err := Introspect(ctx, pool)
		if err != nil {
			t.Fatal(err)
		}
		out, err := json.MarshalIndent(live, "", " ")
		if err != nil {
			t.Fatal(err)
		}
		var last string
		if err := pool.QueryRow(ctx, `SELECT max(version)::text FROM _migrations`).Scan(&last); err != nil {
			t.Fatal(err)
		}
		return string(out) + last
	}
	want := schema(testdb.SetupTestDBUpTo(t, 210))

	pool := testdb.SetupTestDBUpTo(t, 211)
	for _, sql := range []string{
		`INSERT INTO context_embed_models (model_key, family, native_dims, stored_dims) VALUES ('m211', 'test', 1024, 1024)`,
		`INSERT INTO context_blocks (category, title, content, scope, embedding_next, embed_model_next)
			SELECT 'c', 't ' || i, 'b', 's', array_fill(i::real, ARRAY[1024])::vector, 'm211' FROM generate_series(1, 3) i`,
		`INSERT INTO context_embed_migrations (from_model, to_model, to_backend, status, migrated_count, referenced_count, reference_text, reference_vector)
			VALUES ('qwen3-embedding-8b', 'm211', 'b', 'running', 3, 3, 'text', array_fill(1::real, ARRAY[1024])::vector)`,
	} {
		if _, err := pool.Exec(ctx, sql); err != nil {
			t.Fatal(err)
		}
	}
	migration := func(when string) {
		t.Helper()
		var status string
		var counted, stored int
		if err := pool.QueryRow(ctx, `SELECT status, migrated_count, (SELECT count(*) FROM context_blocks WHERE embedding_next IS NOT NULL AND embed_model_next = to_model)
			FROM context_embed_migrations`).Scan(&status, &counted, &stored); err != nil || status != "running" || counted != 3 || stored != 3 {
			t.Errorf("%s: status %q, %d counted, %d stored (%v); want running, 3 and 3", when, status, counted, stored, err)
		}
	}
	if _, err := pool.Exec(ctx, wayBack); err != nil {
		t.Fatalf("way back: %v", err)
	}
	if got := schema(pool); got != want {
		t.Errorf("the schema after the way back is not 210's:\n%s", firstDifference(got, want))
	}
	migration("after the way back")

	if err := store.RunMigrations(ctx, pool); err != nil {
		t.Fatalf("211 again: %v", err)
	}
	if err := store.BackfillChecksums(ctx, pool); err != nil {
		t.Fatal(err)
	}
	if _, err := store.SettleIndexes(ctx, pool, true, time.Minute); err != nil { // migration 212's
		t.Fatal(err)
	}
	if report, err := Check(ctx, pool); err != nil || report.Status != StatusOK {
		t.Errorf("211 again: %s, %+v, %v", report.Status, report.Drifts, err)
	}
	migration("after 211 again")
	var none bool
	if err := pool.QueryRow(ctx, `SELECT reference_text IS NULL AND reference_vector IS NULL AND referenced_count = 0 FROM context_embed_migrations`).Scan(&none); err != nil || !none {
		t.Errorf("reference after 211 again: none = %t (%v), want none", none, err)
	}
}

// firstDifference is the first line in which got differs from want.
func firstDifference(got, want string) string {
	g, w := strings.Split(got, "\n"), strings.Split(want, "\n")
	for i := range min(len(g), len(w)) {
		if g[i] != w[i] {
			return g[i] + "\nwant\n" + w[i]
		}
	}
	return "one is longer than the other"
}
