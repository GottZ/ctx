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

// TestMigration213WayBack: the statements of docs/operations.md take a database
// from 213 to the schema of one at 212, whether the daemon has already set the
// marks and built the indexes or not. The next start takes the schema to 213
// again: every mapping counts as ahead then, a block written in between among
// them, until the daemon has the marks set.
func TestMigration213WayBack(t *testing.T) {
	ctx := context.Background()
	wayBack := wayBack213(t)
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
	want := schema(testdb.SetupTestDBUpTo(t, 212))

	for name, settled := range map[string]bool{"after the daemon's step": true, "before it": false} {
		t.Run(name, func(t *testing.T) {
			pool := testdb.SetupTestDBUpTo(t, 212)
			for _, sql := range []string{
				`INSERT INTO context_tenant_scopes (scope, tenant_id) SELECT 's', id FROM context_tenants ORDER BY created_at LIMIT 1 ON CONFLICT DO NOTHING`,
				`INSERT INTO context_projects (tenant_id, scope, identity) SELECT tenant_id, scope, 'manual:m213' FROM context_tenant_scopes WHERE scope = 's'`,
				`INSERT INTO context_blocks (category, title, content, scope, type_name) SELECT 'c', 't ' || i, 'b', 's', 'issue' FROM generate_series(1, 3) i`,
				`INSERT INTO context_project_sync_map (project_id, entity_kind, forge_id, block_id, base_hash, synced_at)
				   SELECT p.id, 'issue', right(b.title, 1)::int, b.id, 'base', b.updated_at FROM context_blocks b JOIN context_projects p ON p.scope = b.scope`,
			} {
				if _, err := pool.Exec(ctx, sql); err != nil {
					t.Fatal(err)
				}
			}
			if err := store.RunMigrations(ctx, pool); err != nil {
				t.Fatal(err)
			}
			if settled {
				if _, err := store.SettleSyncMapAhead(ctx, pool); err != nil {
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
			if _, err := pool.Exec(ctx, wayBack); err != nil {
				t.Fatalf("way back: %v", err)
			}
			if got := schema(pool); got != want {
				t.Errorf("the schema after the way back is not 212's:\n%s", firstDifference(got, want))
			}

			// A write of the older release.
			if _, err := pool.Exec(ctx, `UPDATE context_blocks SET content = 'edited', updated_at = now() WHERE title = 't 2'`); err != nil {
				t.Fatal(err)
			}
			if err := store.RunMigrations(ctx, pool); err != nil {
				t.Fatalf("213 again: %v", err)
			}
			if err := store.BackfillChecksums(ctx, pool); err != nil {
				t.Fatal(err)
			}
			if _, err := store.SettleSyncMapAhead(ctx, pool); err != nil {
				t.Fatal(err)
			}
			if _, err := store.SettleIndexes(ctx, pool, true, time.Minute); err != nil {
				t.Fatal(err)
			}
			if report, err := Check(ctx, pool); err != nil || report.Status != StatusOK {
				t.Errorf("213 again: %s, %+v, %v", report.Status, report.Drifts, err)
			}
			var ahead string
			if err := pool.QueryRow(ctx, `SELECT string_agg(b.title, ', ' ORDER BY b.title) FROM context_project_sync_map m JOIN context_blocks b ON b.id = m.block_id WHERE m.ahead`).Scan(&ahead); err != nil || ahead != "t 2" {
				t.Errorf("ahead after 213 again: %q, %v; want t 2", ahead, err)
			}
		})
	}
}

// wayBack213 is the way back of migration 213 in docs/operations.md.
func wayBack213(t *testing.T) string {
	t.Helper()
	doc, err := os.ReadFile("../../../docs/operations.md")
	if err != nil {
		t.Fatal(err)
	}
	_, section, _ := strings.Cut(string(doc), "\n### Migration 213")
	section, _, _ = strings.Cut(section, "\n### ")
	_, wayBack, _ := strings.Cut(section, "**Way back**")
	_, wayBack, found := strings.Cut(wayBack, "```sql\n")
	wayBack, _, ended := strings.Cut(wayBack, "\n```")
	if !found || !ended || !strings.Contains(wayBack, "DELETE FROM _migrations WHERE version = 213;") {
		t.Fatal("docs/operations.md has no way back of migration 213")
	}
	return wayBack
}
