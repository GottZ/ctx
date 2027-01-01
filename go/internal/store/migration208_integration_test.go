//go:build integration

package store_test

// Migration 208 (issue #783): ctx_guard_keys and idx_blocks_guard_keys, what
// the duplicate guard's second candidate source reads. Built inline below
// 150 000 rows under SHARE; above, and on anything else that holds the name,
// the file warns and builds nothing; after the runbook it adopts the index.
// The register's note on qwen3-embedding-8b becomes English (issue #702)
// unless an operator wrote another. What the guard does with and without the
// index: internal/guard, TestGuardSecondSource*.
//
//	go test -tags=integration ./internal/store/ -run 'TestMigration208' -count=1 -v

import (
	"context"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
	"github.com/GottZ/ctx/migrations"
)

const (
	m208File = "208_blocks_guard_keys_index.sql"
	m208Name = "idx_blocks_guard_keys"
	m208Def  = `CREATE INDEX idx_blocks_guard_keys ON public.context_blocks USING gin (ctx_guard_keys(title, (content_hash)::text)) WITH (fastupdate=off) WHERE ((NOT is_archived) AND ((lifecycle_state)::text <> 'chunk'::text))`
	m208Bare = `idx_blocks_guard_keys ON context_blocks USING gin (ctx_guard_keys(title, content_hash)) WITH (fastupdate = off) WHERE NOT is_archived AND lifecycle_state <> 'chunk'`
	m208Read = `SELECT count(*) FROM context_blocks WHERE category = 'm208'`
	// A write of a column no index of the file reads: it waits for SHARE.
	m208Write = `UPDATE context_blocks SET updated_at = updated_at WHERE category = 'm208'`
)

// m208Seed writes, through the production write path, two live blocks and an
// archived one.
func m208Seed(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	ctx := context.Background()
	for _, title := range []string{"Plan of the move", "Plan of the move, second floor", "Archived plan"} {
		b, err := store.UpsertBlock(ctx, pool, "m208", title, "body of "+title, nil, nil, "m208", true, store.SensitivityWrite{}, "knowledge")
		if err != nil {
			t.Fatal(err)
		}
		if title == "Archived plan" {
			if _, err := store.DeleteBlock(ctx, pool, b.ID, []string{"m208"}); err != nil {
				t.Fatal(err)
			}
		}
	}
}

// m208FunctionOnly is the file's CREATE FUNCTION statement, what the runbook
// runs before an upgrade.
func m208FunctionOnly(t *testing.T, body string) string {
	t.Helper()
	_, rest, ok := strings.Cut(body, "\nCREATE OR REPLACE FUNCTION ctx_guard_keys(")
	fn, _, ok2 := strings.Cut(rest, "\n$$;\n")
	if !ok || !ok2 {
		t.Fatal("the file has no CREATE FUNCTION ctx_guard_keys statement")
	}
	return "CREATE OR REPLACE FUNCTION ctx_guard_keys(" + fn + "\n$$;"
}

func TestMigration208(t *testing.T) {
	ctx := context.Background()
	raw, err := migrations.FS.ReadFile(m208File)
	if err != nil {
		t.Fatal(err)
	}
	statsTarget := func(t *testing.T, pool *pgxpool.Pool) (target *int16) {
		t.Helper()
		if err := pool.QueryRow(ctx, `SELECT attstattarget FROM pg_attribute WHERE attrelid = 'idx_blocks_guard_keys'::regclass AND attnum = 1`).Scan(&target); err != nil {
			t.Fatal(err)
		}
		return target
	}

	t.Run("inline_below_threshold", func(t *testing.T) {
		pool, dsn := testdb.SetupTestDBUpToWithDSN(t, 207)
		testdb.StoreColumns(t, pool)
		m208Seed(t, pool)
		run := m18xApply(t, dsn, pool, raw, "context_blocks", 0, m208Read, m208Write)
		t.Logf("migration 208 inline: %s; locks %v; reader waited %v, writer waited %v", run.took, run.modes, run.readerWaited, run.writerWaited)
		if run.err != nil {
			t.Fatal(run.err)
		}
		if !m182Holds(run.modes, "ShareLock") || m182Holds(run.modes, "AccessExclusiveLock") || m182Holds(run.modes, "ExclusiveLock") {
			t.Errorf("the inline build holds %v on context_blocks, want SHARE and nothing stronger", run.modes)
		}
		if run.readerWaited || !run.writerWaited {
			t.Errorf("reader waited %v (want false), writer waited %v (want true)", run.readerWaited, run.writerWaited)
		}
		if len(run.warnings) != 0 {
			t.Errorf("warnings: %v", run.warnings)
		}
		built := m182Index(t, pool, m208Name)
		if built.def != m208Def || !built.valid {
			t.Errorf("the index deparses as\n  %s (valid %v)\nwant\n  %s", built.def, built.valid, m208Def)
		}
		if target := statsTarget(t, pool); target == nil || *target != 0 {
			t.Errorf("the key's statistics target is %v, want 0", target)
		}
		again := m18xApply(t, dsn, pool, raw, "context_blocks", 0, m208Read, m208Write)
		if again.err != nil || len(again.warnings) != 0 || m182Holds(again.modes, "ShareLock") {
			t.Errorf("second application: err %v, warnings %v, locks %v; want no build", again.err, again.warnings, again.modes)
		}
		if after := m182Index(t, pool, m208Name); after.oid != built.oid {
			t.Errorf("second application rebuilt the index: oid %d -> %d", built.oid, after.oid)
		}
	})

	fn := m208FunctionOnly(t, string(raw))
	for _, c := range []struct {
		name      string
		setup     []string
		reltuples float64
		clear     string
	}{
		{"above_threshold", nil, 160000, ""},
		{"invalid", []string{fn, "CREATE INDEX " + m208Bare, `UPDATE pg_index SET indisvalid = false WHERE indexrelid = 'idx_blocks_guard_keys'::regclass`}, 0,
			`DROP INDEX CONCURRENTLY idx_blocks_guard_keys`},
		{"foreign_definition", []string{fn, `CREATE INDEX idx_blocks_guard_keys ON context_blocks USING gin (ctx_guard_keys(title, content_hash))`}, 0,
			`ALTER INDEX idx_blocks_guard_keys RENAME TO idx_blocks_guard_keys_foreign`},
		{"view", []string{`CREATE VIEW idx_blocks_guard_keys AS SELECT 1 AS x`}, 0,
			`ALTER VIEW idx_blocks_guard_keys RENAME TO idx_blocks_guard_keys_foreign`},
	} {
		t.Run(c.name, func(t *testing.T) {
			pool, dsn := testdb.SetupTestDBUpToWithDSN(t, 207)
			testdb.StoreColumns(t, pool)
			m208Seed(t, pool)
			if c.reltuples > 0 {
				m193Analysed(t, pool)
			}
			for _, s := range c.setup {
				m182Exec(t, pool, s)
			}
			before, kind := m182Index(t, pool, m208Name), m18xRelkind(t, pool, m208Name)
			run := m18xApply(t, dsn, pool, raw, "context_blocks", c.reltuples, m208Read, m208Write)
			t.Logf("%s: %s; locks %v; warnings %v", c.name, run.took, run.modes, run.warnings)
			if run.err != nil {
				t.Fatal(run.err)
			}
			if m18xWarns(run, m208Name+" ") != 1 {
				t.Errorf("warnings %v, want one naming the index", run.warnings)
			}
			if after := m182Index(t, pool, m208Name); after.found != before.found || after.oid != before.oid || m18xRelkind(t, pool, m208Name) != kind {
				t.Errorf("the file changed what holds the name: %+v -> %+v", before, after)
			}
			if m182Holds(run.modes, "ShareLock") || run.writerWaited {
				t.Errorf("the file holds %v on context_blocks (writer waited %v), want no build", run.modes, run.writerWaited)
			}
			// The runbook, then the file adopts what it built.
			if c.clear != "" {
				m182Exec(t, pool, c.clear)
			}
			m182Exec(t, pool, "CREATE INDEX CONCURRENTLY "+m208Bare)
			m182Exec(t, pool, `ALTER INDEX idx_blocks_guard_keys ALTER COLUMN 1 SET STATISTICS 0`)
			again := m18xApply(t, dsn, pool, raw, "context_blocks", c.reltuples, m208Read, m208Write)
			if again.err != nil || len(again.warnings) != 0 || m182Holds(again.modes, "ShareLock") {
				t.Errorf("after the runbook: err %v, warnings %v, locks %v", again.err, again.warnings, again.modes)
			}
			if got := m182Index(t, pool, m208Name); got.def != m208Def || !got.valid {
				t.Errorf("after the runbook: %s (valid %v)", got.def, got.valid)
			}
		})
	}

	// Building the index before the upgrade (mode enforce): the function
	// first, then the index; the runner adopts both.
	t.Run("built_before_the_upgrade", func(t *testing.T) {
		pool := testdb.SetupTestDBUpTo(t, 207)
		testdb.StoreColumns(t, pool)
		m208Seed(t, pool)
		m182Exec(t, pool, fn)
		m182Exec(t, pool, "CREATE INDEX CONCURRENTLY "+m208Bare)
		kept := m182Index(t, pool, m208Name)
		if err := store.RunMigrationsUpTo(ctx, pool, 208); err != nil {
			t.Fatal(err)
		}
		if got := m182Index(t, pool, m208Name); got.oid != kept.oid || got.def != m208Def || !got.valid {
			t.Errorf("the runner did not adopt the index: %+v -> %+v", kept, got)
		}
	})

	// pg_trgm in a schema of its own, as some hosted databases keep their
	// extensions: the function finds it, and so does the index build.
	t.Run("extension_schema", func(t *testing.T) {
		pool, dsn := testdb.SetupTestDBUpToWithDSN(t, 207)
		testdb.StoreColumns(t, pool)
		m208Seed(t, pool)
		m182Exec(t, pool, `CREATE SCHEMA "ext-783"; ALTER EXTENSION pg_trgm SET SCHEMA "ext-783"`)
		run := m18xApply(t, dsn, pool, raw, "context_blocks", 0, m208Read, m208Write)
		if run.err != nil || len(run.warnings) != 0 {
			t.Fatalf("err %v, warnings %v", run.err, run.warnings)
		}
		if got := m182Index(t, pool, m208Name); got.def != m208Def || !got.valid {
			t.Errorf("the index: %s (valid %v)", got.def, got.valid)
		}
	})

	t.Run("register_note", func(t *testing.T) {
		note := func(pool *pgxpool.Pool) (n string) {
			t.Helper()
			if err := pool.QueryRow(ctx, `SELECT notes FROM context_embed_models WHERE model_key = 'qwen3-embedding-8b'`).Scan(&n); err != nil {
				t.Fatal(err)
			}
			return n
		}
		pool := testdb.SetupTestDBUpTo(t, 207)
		testdb.StoreColumns(t, pool)
		if before := note(pool); !strings.HasPrefix(before, "Kanonisches") {
			t.Fatalf("the note on 207 is %q", before)
		}
		if err := store.RunMigrationsUpTo(ctx, pool, 208); err != nil {
			t.Fatal(err)
		}
		if after := note(pool); !strings.HasPrefix(after, "The canonical label") {
			t.Errorf("the note on 208 is %q, want the English text", after)
		}

		own := testdb.SetupTestDBUpTo(t, 207)

		testdb.StoreColumns(t, own)
		m182Exec(t, own, `UPDATE context_embed_models SET notes = 'our own words' WHERE model_key = 'qwen3-embedding-8b'`)
		if err := store.RunMigrationsUpTo(ctx, own, 208); err != nil {
			t.Fatal(err)
		}
		if after := note(own); after != "our own words" {
			t.Errorf("an operator's note became %q", after)
		}
	})
}
