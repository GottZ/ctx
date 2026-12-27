//go:build integration

package schemacontract

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
	"github.com/GottZ/ctx/migrations"
)

// TestMigration217WayBack: the command of docs/operations.md takes a database
// from 217 to the schema of one at 216, and the next start takes it to 217
// again.
func TestMigration217WayBack(t *testing.T) {
	ctx := context.Background()
	wayBack := wayBack217(t)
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
	pool := testdb.SetupTestDBUpTo(t, 216)
	want := schema(pool)
	if err := store.RunMigrationsUpTo(ctx, pool, 217); err != nil {
		t.Fatal(err)
	}
	if schema(pool) == want {
		t.Fatal("217 changes nothing the contract reads")
	}
	for range 2 { // a second run of it finds nothing to do
		if _, err := pool.Exec(ctx, wayBack); err != nil {
			t.Fatalf("way back: %v", err)
		}
	}
	if got := schema(pool); got != want {
		t.Errorf("the schema after the way back is not 216's:\n%s", firstDifference(got, want))
	}

	if err := store.RunMigrations(ctx, pool); err != nil {
		t.Fatalf("217 again: %v", err)
	}
	if err := store.BackfillChecksums(ctx, pool); err != nil {
		t.Fatal(err)
	}
	if report, err := Check(ctx, pool); err != nil || report.Status != StatusOK {
		t.Errorf("217 again: %s, %+v, %v", report.Status, report.Drifts, err)
	}
}

// wayBack217 is what the command docs/operations.md names as the way back of
// migration 217 runs: the file that wrote both functions before, then the row.
func wayBack217(t *testing.T) string {
	t.Helper()
	const file, row = "147_fts_tiebreak.sql", "DELETE FROM _migrations WHERE version = 217;"
	doc, err := os.ReadFile("../../../docs/operations.md")
	if err != nil {
		t.Fatal(err)
	}
	_, section, _ := strings.Cut(string(doc), "\n### Migration 217")
	section, _, _ = strings.Cut(section, "\n### ")
	_, wayBack, _ := strings.Cut(section, "**Way back**")
	if !strings.Contains(wayBack, "-1 -f go/migrations/"+file+" -c '"+row+"'") {
		t.Fatal("docs/operations.md has no way back of migration 217")
	}
	functions, err := migrations.Section(file)
	if err != nil {
		t.Fatal(err)
	}
	return string(functions) + row
}
