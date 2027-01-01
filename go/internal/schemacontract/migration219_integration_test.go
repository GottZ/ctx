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

// TestMigration219: the upgrade writes no existing block, keeps a type row
// named pack that was there before it, and the statements of
// docs/operations.md take a database from 219 to the schema of one at 218,
// refuse while a block carries a mark, and leave a database the next start
// takes to 219 again.
func TestMigration219(t *testing.T) {
	ctx := context.Background()
	wayBack := wayBack219(t)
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
	// rows is every block as the heap holds it: a row the upgrade rewrote
	// would have another ctid and xmin.
	rows := func(pool *pgxpool.Pool) string {
		t.Helper()
		var digest string
		if err := pool.QueryRow(ctx,
			`SELECT COALESCE(string_agg(id::text || ctid::text || xmin::text || type_name, ',' ORDER BY id), '') FROM context_blocks`,
		).Scan(&digest); err != nil {
			t.Fatal(err)
		}
		return digest
	}
	want := schema(testdb.SetupTestDBUpTo(t, 218))

	pool := testdb.SetupTestDBUpTo(t, 218)
	if _, err := pool.Exec(ctx,
		`INSERT INTO context_blocks (category, title, content, scope)
		 SELECT 'learnings', 'before 219, ' || n, 'x', 'private' FROM generate_series(1, 50) n`); err != nil {
		t.Fatalf("blocks at 218: %v", err)
	}
	// A row of the name an operator made before the upgrade: wide, claimable.
	if _, err := pool.Exec(ctx,
		`INSERT INTO context_block_types (name, scope, display_name, builtin, is_default, config)
		 VALUES ('pack', '_global', 'Mine', false, false, '{"v":1}'::jsonb)`); err != nil {
		t.Fatalf("an operator's pack row at 218: %v", err)
	}
	before := rows(pool)
	if err := store.RunMigrations(ctx, pool); err != nil {
		t.Fatalf("219: %v", err)
	}
	if got := rows(pool); got != before {
		t.Error("219 wrote existing blocks")
	}
	var marked int
	var display string
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM context_blocks WHERE pack IS NOT NULL`).Scan(&marked); err != nil || marked != 0 {
		t.Errorf("after 219 %d blocks carry a mark (%v)", marked, err)
	}
	if err := pool.QueryRow(ctx,
		`SELECT display_name FROM context_block_types WHERE name = 'pack' AND scope = '_global'`).Scan(&display); err != nil || display != "Mine" {
		t.Errorf("the operator's pack row reads %q (%v), want it kept", display, err)
	}

	// The way back refuses while a block carries a mark and changes nothing.
	var id string
	if err := pool.QueryRow(ctx, `SELECT id::text FROM context_blocks LIMIT 1`).Scan(&id); err != nil {
		t.Fatal(err)
	}
	mark := func(value *string) {
		t.Helper()
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback(ctx) }()
		if _, err := tx.Exec(ctx, `SELECT set_config('ctx.pack_writer', 'on', true)`); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(ctx, `UPDATE context_blocks SET pack = $2::text::jsonb WHERE id = $1::uuid`, id, value); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(ctx); err != nil {
			t.Fatal(err)
		}
	}
	trusted := `{"id":"p","trust":"trusted"}`
	mark(&trusted)
	at219 := schema(pool)
	if _, err := pool.Exec(ctx, wayBack); err == nil || !strings.Contains(err.Error(), "blocks carry a pack mark") {
		t.Fatalf("way back beside a marked block = %v, want its refusal", err)
	}
	if got := schema(pool); got != at219 {
		t.Error("the refused way back changed the schema")
	}
	mark(nil)
	if _, err := pool.Exec(ctx, `DELETE FROM context_block_types WHERE name = 'pack' AND scope = '_global'`); err != nil {
		t.Fatalf("drop the operator's row: %v", err)
	}

	for range 2 { // a second run of it finds nothing to do
		if _, err := pool.Exec(ctx, wayBack); err != nil {
			t.Fatalf("way back: %v", err)
		}
	}
	if got := schema(pool); got != want {
		t.Errorf("the schema after the way back is not 218's:\n%s", firstDifference(got, want))
	}

	if err := store.RunMigrations(ctx, pool); err != nil {
		t.Fatalf("219 again: %v", err)
	}
	if err := store.BackfillChecksums(ctx, pool); err != nil {
		t.Fatal(err)
	}
	if report, err := Check(ctx, pool); err != nil || report.Status != StatusOK {
		t.Errorf("219 again: %s, %+v, %v", report.Status, report.Drifts, err)
	}
	var shipped bool
	if err := pool.QueryRow(ctx,
		`SELECT builtin AND config->'write'->'internal_only' = 'true'::jsonb AND config->'retrieval'->'untrusted' = 'true'::jsonb
		   FROM context_block_types WHERE name = 'pack' AND scope = '_global'`).Scan(&shipped); err != nil || !shipped {
		t.Errorf("after 219 again the pack row is not the shipped one (%v)", err)
	}
}

// wayBack219 is the way back of migration 219 in docs/operations.md.
func wayBack219(t *testing.T) string {
	t.Helper()
	doc, err := os.ReadFile("../../../docs/operations.md")
	if err != nil {
		t.Fatal(err)
	}
	_, section, _ := strings.Cut(string(doc), "\n### Migration 219")
	section, _, _ = strings.Cut(section, "\n### ")
	_, wayBack, _ := strings.Cut(section, "**Way back**")
	_, wayBack, found := strings.Cut(wayBack, "```sql\n")
	wayBack, _, ended := strings.Cut(wayBack, "\n```")
	if !found || !ended || !strings.Contains(wayBack, "DELETE FROM _migrations WHERE version = 219;") {
		t.Fatal("docs/operations.md has no way back of migration 219")
	}
	return wayBack
}
