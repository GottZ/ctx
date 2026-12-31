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
)

// TestMigration218WayBack: the statements of docs/operations.md take a database
// from 218 to the schema of one at 217, and the next start takes it to 218
// again. The installation was one 218 found new; what docs/operations.md says
// of it after the round trip is that it counts as an upgraded one, while its
// Dream default, which 192 recorded, is what it was.
func TestMigration218WayBack(t *testing.T) {
	ctx := context.Background()
	wayBack := wayBack218(t)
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
	defaults := func(pool *pgxpool.Pool, when string, wantSearch bool) {
		t.Helper()
		dream, err := store.LoadDreamInstallDefault(ctx, pool)
		if err != nil || !dream {
			t.Errorf("%s: dream_default = %t (%v), want true", when, dream, err)
		}
		search, err := store.LoadSearchInstallDefault(ctx, pool)
		if err != nil || search != wantSearch {
			t.Errorf("%s: leave_out_never_ranked_default = %t (%v), want %t", when, search, err, wantSearch)
		}
	}
	want := schema(testdb.SetupTestDBUpTo(t, 217))
	pool := testdb.SetupTestDBUpTo(t, 218)
	defaults(pool, "at 218", true)
	if schema(pool) == want {
		t.Fatal("218 changes nothing the contract reads")
	}
	for range 2 { // a second run of it finds nothing to do
		if _, err := pool.Exec(ctx, wayBack); err != nil {
			t.Fatalf("way back: %v", err)
		}
	}
	if got := schema(pool); got != want {
		t.Errorf("the schema after the way back is not 217's:\n%s", firstDifference(got, want))
	}

	if err := store.RunMigrations(ctx, pool); err != nil {
		t.Fatalf("218 again: %v", err)
	}
	if err := store.BackfillChecksums(ctx, pool); err != nil {
		t.Fatal(err)
	}
	if report, err := Check(ctx, pool); err != nil || report.Status != StatusOK {
		t.Errorf("218 again: %s, %+v, %v", report.Status, report.Drifts, err)
	}
	defaults(pool, "at 218 again", false)
}

// wayBack218 is the way back of migration 218 in docs/operations.md.
func wayBack218(t *testing.T) string {
	t.Helper()
	doc, err := os.ReadFile("../../../docs/operations.md")
	if err != nil {
		t.Fatal(err)
	}
	_, section, _ := strings.Cut(string(doc), "\n### Migration 218")
	section, _, _ = strings.Cut(section, "\n### ")
	_, wayBack, _ := strings.Cut(section, "**Way back**")
	_, wayBack, found := strings.Cut(wayBack, "```sql\n")
	wayBack, _, ended := strings.Cut(wayBack, "\n```")
	if !found || !ended || !strings.Contains(wayBack, "DELETE FROM _migrations WHERE version = 218;") {
		t.Fatal("docs/operations.md has no way back of migration 218")
	}
	return wayBack
}
