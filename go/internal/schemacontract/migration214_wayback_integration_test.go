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

// TestMigration214WayBack: the statements of docs/operations.md take a database
// from 214 to the schema of one at 213, and the next start takes it to 214
// again, with a table that says of no arm that it ran.
func TestMigration214WayBack(t *testing.T) {
	ctx := context.Background()
	wayBack := wayBack214(t)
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
	want := schema(testdb.SetupTestDBUpTo(t, 213))

	pool := testdb.SetupTestDBUpTo(t, 213)
	if err := store.RunMigrations(ctx, pool); err != nil {
		t.Fatal(err)
	}
	if taken, err := store.TakeArmTurn(ctx, pool, "six-hour janitor", store.ArmRun{}); err != nil || !taken {
		t.Fatalf("a turn at 214: %t, %v", taken, err)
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
	if _, err := pool.Exec(ctx, wayBack215(t)); err != nil {
		t.Fatalf("way back of 215, which comes next: %v", err)
	}
	for range 2 { // a second run of it finds nothing to do
		if _, err := pool.Exec(ctx, wayBack); err != nil {
			t.Fatalf("way back: %v", err)
		}
	}
	if got := schema(pool); got != want {
		t.Errorf("the schema after the way back is not 213's:\n%s", firstDifference(got, want))
	}

	if err := store.RunMigrations(ctx, pool); err != nil {
		t.Fatalf("214 again: %v", err)
	}
	if err := store.BackfillChecksums(ctx, pool); err != nil {
		t.Fatal(err)
	}
	if report, err := Check(ctx, pool); err != nil || report.Status != StatusOK {
		t.Errorf("214 again: %s, %+v, %v", report.Status, report.Drifts, err)
	}
	if last, err := store.LastArmRun(ctx, pool, "six-hour janitor"); err != nil || last.Turns != 0 {
		t.Errorf("last run after 214 again: %+v, %v; want none", last, err)
	}
}

// wayBack214 is the way back of migration 214 in docs/operations.md.
func wayBack214(t *testing.T) string {
	t.Helper()
	doc, err := os.ReadFile("../../../docs/operations.md")
	if err != nil {
		t.Fatal(err)
	}
	_, section, _ := strings.Cut(string(doc), "\n### Migration 214")
	section, _, _ = strings.Cut(section, "\n### ")
	_, wayBack, _ := strings.Cut(section, "**Way back**")
	_, wayBack, found := strings.Cut(wayBack, "```sql\n")
	wayBack, _, ended := strings.Cut(wayBack, "\n```")
	if !found || !ended || !strings.Contains(wayBack, "DELETE FROM _migrations WHERE version = 214;") {
		t.Fatal("docs/operations.md has no way back of migration 214")
	}
	return wayBack
}
