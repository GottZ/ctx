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

// TestMigration212WayBack: the statements of docs/operations.md take a database
// from 212 to the schema of one at 211, whether the daemon has already marked
// the parked blocks and put the new indexes in the place of the old ones or not, and the parked blocks stay
// parked by their memos. The next start takes the schema to 212 again and the
// daemon marks them.
func TestMigration212WayBack(t *testing.T) {
	ctx := context.Background()
	doc, err := os.ReadFile("../../../docs/operations.md")
	if err != nil {
		t.Fatal(err)
	}
	_, section, _ := strings.Cut(string(doc), "\n### Migration 212")
	section, _, _ = strings.Cut(section, "\n### ")
	_, wayBack, _ := strings.Cut(section, "**Way back**")
	_, wayBack, found := strings.Cut(wayBack, "```sql\n")
	wayBack, _, ended := strings.Cut(wayBack, "\n```")
	if !found || !ended || !strings.Contains(wayBack, "DELETE FROM _migrations WHERE version = 212;") {
		t.Fatal("docs/operations.md has no way back of migration 212")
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
	want := schema(testdb.SetupTestDBUpTo(t, 211))

	for name, settled := range map[string]bool{"after the daemon's step": true, "before it": false} {
		t.Run(name, func(t *testing.T) {
			pool := testdb.SetupTestDBUpTo(t, 211)
			for _, sql := range []string{
				`INSERT INTO context_blocks (category, title, content, scope) SELECT 'c', 't ' || i, 'b', 's' FROM generate_series(1, 3) i`,
				`INSERT INTO context_embed_failures (block_id, last_error, last_class, next_attempt_at) SELECT id, 'x', 'oversize', 'infinity' FROM context_blocks WHERE title <> 't 1'`,
			} {
				if _, err := pool.Exec(ctx, sql); err != nil {
					t.Fatal(err)
				}
			}
			if err := store.RunMigrations(ctx, pool); err != nil {
				t.Fatal(err)
			}
			if settled {
				if _, err := store.SettleEmbedParked(ctx, pool); err != nil {
					t.Fatal(err)
				}
				if _, err := store.SettleIndexes(ctx, pool, true, time.Minute); err != nil {
					t.Fatal(err)
				}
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
			if _, err := pool.Exec(ctx, wayBack214(t)); err != nil {
				t.Fatalf("way back of 214, which comes next: %v", err)
			}
			if _, err := pool.Exec(ctx, wayBack213(t)); err != nil {
				t.Fatalf("way back of 213, which comes first: %v", err)
			}
			// As psql sends it: the transaction, then each statement by itself.
			tx, after, _ := strings.Cut(wayBack, "COMMIT;")
			for _, sql := range append([]string{tx + "COMMIT;"}, strings.SplitAfter(after, ";")...) {
				if strings.TrimSpace(sql) == "" {
					continue
				}
				if _, err := pool.Exec(ctx, sql); err != nil {
					t.Fatalf("way back, %.60s: %v", strings.TrimSpace(sql), err)
				}
			}
			if got := schema(pool); got != want {
				t.Errorf("the schema after the way back is not 211's:\n%s", firstDifference(got, want))
			}

			if err := store.RunMigrations(ctx, pool); err != nil {
				t.Fatalf("212 again: %v", err)
			}
			if err := store.BackfillChecksums(ctx, pool); err != nil {
				t.Fatal(err)
			}
			if _, err := store.SettleEmbedParked(ctx, pool); err != nil {
				t.Fatal(err)
			}
			if _, err := store.SettleIndexes(ctx, pool, true, time.Minute); err != nil {
				t.Fatal(err)
			}
			if report, err := Check(ctx, pool); err != nil || report.Status != StatusOK {
				t.Errorf("212 again: %s, %+v, %v", report.Status, report.Drifts, err)
			}
			var parked int
			if err := pool.QueryRow(ctx, `SELECT count(*) FROM context_blocks WHERE embed_parked AND title <> 't 1'`).Scan(&parked); err != nil || parked != 2 {
				t.Errorf("%d blocks marked after 212 again, %v; want 2", parked, err)
			}
		})
	}
}
