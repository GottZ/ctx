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

// TestMigration216WayBack: the statements of docs/operations.md take a database
// from 216 to the schema of one at 215, catalog and orders in it or not, and
// the next start takes it to 216 again.
func TestMigration216WayBack(t *testing.T) {
	ctx := context.Background()
	wayBack := wayBack216(t)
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
	pool := testdb.SetupTestDBUpTo(t, 215)
	want := schema(pool)
	if err := store.RunMigrationsUpTo(ctx, pool, 216); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `
		WITH c AS (INSERT INTO context_call_archive_cold (id, range_start, range_end, state) VALUES (uuidv7(), '2026-12-01Z', '2026-12-02Z', 'packing') RETURNING id),
		     s AS (INSERT INTO context_call_archive_stores (id, place) VALUES (uuidv7(), '/cold') RETURNING id),
		     p AS (INSERT INTO context_call_archive_copies (archive_id, generation, store_id, file_name, file_bytes, file_sha256, state)
		           SELECT c.id, 1, s.id, 'day.ctxarc', 1, sha256('x'), 'present' FROM c, s),
		     e AS (INSERT INTO context_call_archive_erasures (deletion_id, reason, covers, scopes, as_of) VALUES (uuidv7(), 'clear', 'scopes', '{a}', now()) RETURNING id)
		INSERT INTO context_call_archive_erasure_targets (erasure_id, archive_id) SELECT e.id, c.id FROM e, c`); err != nil {
		t.Fatal(err)
	}
	for range 2 { // a second run of it finds nothing to do
		if _, err := pool.Exec(ctx, wayBack); err != nil {
			t.Fatalf("way back: %v", err)
		}
	}
	if got := schema(pool); got != want {
		t.Errorf("the schema after the way back is not 215's:\n%s", firstDifference(got, want))
	}

	if err := store.RunMigrations(ctx, pool); err != nil {
		t.Fatalf("216 again: %v", err)
	}
	if err := store.BackfillChecksums(ctx, pool); err != nil {
		t.Fatal(err)
	}
	if report, err := Check(ctx, pool); err != nil || report.Status != StatusOK {
		t.Errorf("216 again: %s, %+v, %v", report.Status, report.Drifts, err)
	}
}

// TestMigration216LocksNoTableThatWasThere: 216 goes through beside a
// transaction that holds the call archive and one of its chunks as hard as a
// table can be held, and the tables its deletions touch.
func TestMigration216LocksNoTableThatWasThere(t *testing.T) {
	ctx := context.Background()
	pool := testdb.SetupTestDBUpTo(t, 215)
	if _, err := pool.Exec(ctx, `INSERT INTO context_call_archive (pipeline, scopes) VALUES ('p', '{a}')`); err != nil {
		t.Fatal(err)
	}
	hold, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = hold.Rollback(ctx) }()
	if _, err := hold.Exec(ctx, `DO $$ DECLARE c text; BEGIN
	  LOCK TABLE context_call_archive, context_blocks, context_tenants, context_tenant_scopes, context_api_keys, context_llm_log IN ACCESS EXCLUSIVE MODE;
	  SELECT format('%I.%I', chunk_schema, chunk_name) INTO STRICT c FROM timescaledb_information.chunks WHERE hypertable_name = 'context_call_archive';
	  EXECUTE 'LOCK TABLE ' || c || ' IN ACCESS EXCLUSIVE MODE';
	END $$`); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	if err := store.RunMigrationsUpTo(ctx, pool, 216); err != nil {
		t.Fatalf("216 beside a transaction that holds every table it could wait for: %v after %s", err, time.Since(start))
	}
	t.Logf("216 took %s", time.Since(start).Round(time.Millisecond))
}

// wayBack216 is the way back of migration 216 in docs/operations.md.
func wayBack216(t *testing.T) string {
	t.Helper()
	doc, err := os.ReadFile("../../../docs/operations.md")
	if err != nil {
		t.Fatal(err)
	}
	_, section, _ := strings.Cut(string(doc), "\n### Migration 216")
	section, _, _ = strings.Cut(section, "\n### ")
	_, wayBack, _ := strings.Cut(section, "**Way back**")
	_, wayBack, found := strings.Cut(wayBack, "```sql\n")
	wayBack, _, ended := strings.Cut(wayBack, "\n```")
	if !found || !ended || !strings.Contains(wayBack, "DELETE FROM _migrations WHERE version = 216;") {
		t.Fatal("docs/operations.md has no way back of migration 216")
	}
	return wayBack
}
