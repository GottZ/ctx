//go:build integration

package store_test

// Migration 206 (PR #744): idx_blocks_scope_sensitivity_updated, the range a
// browse under a sensitivity ceiling below `credentials` reads per scope and
// level (store/blocks_list.go, ceilingWalk). Built inline below 500 000 rows
// under SHARE (a reader goes on, a writer waits); above, on an INVALID index
// of the name, a same-named index of another definition and a relation of
// the name that is not an index the file warns and takes no lock on
// context_blocks, and after the runbook it adopts the index. Its columns are
// columns other indexes of context_blocks already carry, so it takes no
// update off the HOT path, and it names no embedding column.
//
//	go test -tags=integration ./internal/store/ -run 'TestMigration206|TestCeilingIndex' -count=1 -v

import (
	"context"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
	"github.com/GottZ/ctx/migrations"
)

const (
	migration206File = "206_blocks_scope_sensitivity_index.sql"
	m206Name         = "idx_blocks_scope_sensitivity_updated"
	m206Def          = `CREATE INDEX idx_blocks_scope_sensitivity_updated ON public.context_blocks USING btree (scope, sensitivity, updated_at DESC, id DESC) WHERE ((NOT is_archived) AND (sensitivity <> 'credentials'::text))`
	m206Bare         = `idx_blocks_scope_sensitivity_updated ON context_blocks (scope, sensitivity, updated_at DESC, id DESC) WHERE NOT is_archived AND sensitivity <> 'credentials'`
	m206DDL          = `CREATE INDEX CONCURRENTLY ` + m206Bare
	m206Read         = `SELECT count(*) FROM context_blocks WHERE category = 'm206'`
	m206Write        = `UPDATE context_blocks SET updated_at = updated_at WHERE category = 'm206'`
)

// m206Seed writes, through the production write path, blocks the index holds
// (below credentials, in two scopes) and blocks it leaves out (one at
// credentials, the column's default, and one archived), and returns how many
// it holds.
func m206Seed(t *testing.T, pool *pgxpool.Pool) int64 {
	t.Helper()
	ctx := context.Background()
	write := func(scope, title string, level backends.Sensitivity) string {
		w := store.SensitivityWrite{}
		if level != "" {
			w = store.SensitivityWrite{Value: level, Manual: true}
		}
		b, err := store.UpsertBlock(ctx, pool, "m206", title, "body of "+title, nil, nil, scope, true, w, "knowledge")
		if err != nil {
			t.Fatalf("write %s: %v", title, err)
		}
		return b.ID
	}
	write("m206-a", "m206 public", backends.SensPublic)
	write("m206-a", "m206 internal", backends.SensInternal)
	write("m206-b", "m206 personal", backends.SensPersonal)
	write("m206-a", "m206 default", "")
	if _, err := store.DeleteBlock(ctx, pool, write("m206-b", "m206 archived", backends.SensPublic), []string{"m206-b"}); err != nil {
		t.Fatal(err)
	}
	var below int64
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM context_blocks WHERE category = 'm206' AND NOT is_archived AND sensitivity <> 'credentials'`).Scan(&below); err != nil {
		t.Fatal(err)
	}
	if below != 3 {
		t.Fatalf("fixture: %d live m206 blocks below credentials, want 3", below)
	}
	return below
}

// m206Listing is the browse page of m206-a and m206-b under a `personal`
// ceiling, through the store.
func m206Listing(t *testing.T, pool *pgxpool.Pool) []string {
	t.Helper()
	rows, _, err := store.SearchBlocksPage(context.Background(), pool, nil, "", []string{"m206-a", "m206-b"}, "", nil, nil, 50, true, nil, nil, nil, nil, nil,
		&store.SearchSensitivityCeiling{Max: backends.SensPersonal})
	if err != nil {
		t.Fatal(err)
	}
	out := make([]string, len(rows))
	for i, r := range rows {
		out[i] = r.Title
	}
	return out
}

func TestMigration206(t *testing.T) {
	ctx := context.Background()
	body, err := migrations.FS.ReadFile(migration206File)
	if err != nil {
		t.Fatal(err)
	}

	t.Run("stock", func(t *testing.T) {
		pool := testdb.SetupTestDBUpTo(t, 205)
		want := m206Seed(t, pool)
		store.ResetListIndexReadingsForTest()
		before := m206Listing(t, pool)
		if len(before) != 3 {
			t.Fatalf("the listing on 205 is %v, want the three blocks below credentials", before)
		}
		if err := store.RunMigrationsUpTo(ctx, pool, 206); err != nil {
			t.Fatalf("run migrations: %v", err)
		}
		got := m182Index(t, pool, m206Name)
		if got.def != m206Def || !got.valid {
			t.Errorf("%s deparses as\n  %s (valid %v)\nwant\n  %s", m206Name, got.def, got.valid, m206Def)
		}
		if got.entries != want {
			t.Errorf("%s holds %d entries, want %d (the live blocks below credentials)", m206Name, got.entries, want)
		}
		store.ResetListIndexReadingsForTest()
		if after := m206Listing(t, pool); strings.Join(after, "|") != strings.Join(before, "|") {
			t.Errorf("the listing on 206 is %v, on 205 it was %v", after, before)
		}
		// Applied twice by the runner: nothing to do.
		if err := store.RunMigrations(ctx, pool); err != nil {
			t.Fatalf("run migrations again: %v", err)
		}
	})

	t.Run("inline_below_threshold", func(t *testing.T) {
		pool, dsn := testdb.SetupTestDBUpToWithDSN(t, 205)
		m206Seed(t, pool)
		run := m18xApply(t, dsn, pool, body, "context_blocks", 0, m206Read, m206Write)
		t.Logf("migration 206 inline: %s; locks %v; reader waited %v, writer waited %v", run.took, run.modes, run.readerWaited, run.writerWaited)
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
		built := m182Index(t, pool, m206Name)
		if built.def != m206Def || !built.valid {
			t.Errorf("%s: %s (valid %v)", m206Name, built.def, built.valid)
		}
		again := m18xApply(t, dsn, pool, body, "context_blocks", 0, m206Read, m206Write)
		if again.err != nil || len(again.warnings) != 0 || len(again.modes) != 0 {
			t.Errorf("second application: err %v, warnings %v, locks %v; want a no-op", again.err, again.warnings, again.modes)
		}
		if after := m182Index(t, pool, m206Name); after.oid != built.oid {
			t.Errorf("second application rebuilt %s: oid %d -> %d", m206Name, built.oid, after.oid)
		}
	})

	for _, c := range []struct {
		name      string
		setup     []string
		reltuples float64
		clear     string
	}{
		{"above_threshold", nil, 600000, ""},
		{"invalid", []string{"CREATE INDEX " + m206Bare, `UPDATE pg_index SET indisvalid = false WHERE indexrelid = '` + m206Name + `'::regclass`}, 0,
			`DROP INDEX CONCURRENTLY ` + m206Name},
		// The full key without the predicate on the level is another index.
		{"foreign_definition", []string{`CREATE INDEX ` + m206Name + ` ON context_blocks (scope, sensitivity, updated_at DESC, id DESC) WHERE NOT is_archived`}, 0,
			`ALTER INDEX ` + m206Name + ` RENAME TO ` + m206Name + `_foreign`},
		{"view", []string{`CREATE VIEW ` + m206Name + ` AS SELECT 1 AS x`}, 0,
			`ALTER VIEW ` + m206Name + ` RENAME TO ` + m206Name + `_foreign`},
	} {
		t.Run(c.name, func(t *testing.T) {
			pool, dsn := testdb.SetupTestDBUpToWithDSN(t, 205)
			m206Seed(t, pool)
			if c.reltuples > 0 {
				m193Analysed(t, pool)
			}
			for _, s := range c.setup {
				m182Exec(t, pool, s)
			}
			before := m182Index(t, pool, m206Name)
			kind := m18xRelkind(t, pool, m206Name)
			run := m18xApply(t, dsn, pool, body, "context_blocks", c.reltuples, m206Read, m206Write)
			t.Logf("%s: %s; locks %v; warnings %v", c.name, run.took, run.modes, run.warnings)
			if run.err != nil {
				t.Fatal(run.err)
			}
			if m18xWarns(run, m206Name+" ") != 1 {
				t.Errorf("warnings %v, want one naming %s", run.warnings, m206Name)
			}
			if after := m182Index(t, pool, m206Name); after.found != before.found || after.oid != before.oid {
				t.Errorf("the file changed the index: %+v -> %+v", before, after)
			}
			if k := m18xRelkind(t, pool, m206Name); k != kind {
				t.Errorf("the file changed what holds the name: relkind %q -> %q", kind, k)
			}
			// Nothing is built in any of these cases: no SHARE lock, no
			// writer waits.
			if m182Holds(run.modes, "ShareLock") || run.writerWaited {
				t.Errorf("the file holds %v on context_blocks (writer waited %v)", run.modes, run.writerWaited)
			}
			// Without the index the browse under a ceiling answers the same
			// rows with the statement before.
			store.ResetListIndexReadingsForTest()
			if got := m206Listing(t, pool); len(got) != 3 {
				t.Errorf("the listing without the index is %v, want the three blocks below credentials", got)
			}
			if c.clear != "" {
				m182Exec(t, pool, c.clear)
			}
			// The runbook builds the index; the file then adopts it.
			m182Exec(t, pool, m206DDL)
			again := m18xApply(t, dsn, pool, body, "context_blocks", c.reltuples, m206Read, m206Write)
			if again.err != nil || len(again.warnings) != 0 || len(again.modes) != 0 {
				t.Errorf("after the runbook: err %v, warnings %v, locks %v", again.err, again.warnings, again.modes)
			}
			if got := m182Index(t, pool, m206Name); got.def != m206Def || !got.valid {
				t.Errorf("after the runbook: %s (valid %v)", got.def, got.valid)
			}
		})
	}
}

// TestCeilingIndexTakesNoUpdateOffHOT: every column the index of 206 names
// (key and predicate) is named by another index of context_blocks already
// (idx_blocks_sensitivity the sensitivity, idx_blocks_scope_updated scope,
// updated_at, id and is_archived), so no update that was HOT before 206
// stops being HOT. It names no embedding column, so it is not in the attnum
// class of the re-embed cutover.
func TestCeilingIndexTakesNoUpdateOffHOT(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	cols := func(where string) map[string]bool {
		t.Helper()
		rows, err := pool.Query(context.Background(), `
			SELECT DISTINCT a.attname::text
			  FROM pg_index i
			  JOIN pg_class ic ON ic.oid = i.indexrelid
			  JOIN pg_attribute a ON a.attrelid = i.indrelid AND a.attnum > 0 AND NOT a.attisdropped
			 WHERE i.indrelid = 'public.context_blocks'::regclass AND `+where+`
			   AND (a.attnum = ANY(i.indkey)
			        OR COALESCE(pg_get_expr(i.indpred, i.indrelid), '') ~ ('\m' || a.attname || '\M')
			        OR COALESCE(pg_get_expr(i.indexprs, i.indrelid), '') ~ ('\m' || a.attname || '\M'))`)
		if err != nil {
			t.Fatal(err)
		}
		out, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			t.Fatal(err)
		}
		m := map[string]bool{}
		for _, c := range out {
			m[c] = true
		}
		return m
	}
	mine := cols(`ic.relname = '` + m206Name + `'`)
	others := cols(`ic.relname <> '` + m206Name + `'`)
	for _, want := range []string{"scope", "sensitivity", "updated_at", "id", "is_archived"} {
		if !mine[want] {
			t.Errorf("the index of 206 does not name %s: is it missing?", want)
		}
	}
	for c := range mine {
		if !others[c] {
			t.Errorf("the index of 206 names %s, which no other index of context_blocks names: an update of it is no longer HOT", c)
		}
		if strings.HasPrefix(c, "embedding") {
			t.Errorf("the index of 206 names %s: it would belong to the attnum class of the re-embed cutover", c)
		}
	}
}

// TestCeilingIndexReadinessIsTheMigrationsDefinition: the readiness a browse
// under a ceiling reads (store.listIndexReadySQL) compares with the
// definition migration 206 adopts, so an index the file would warn about is
// never read as standing; and the browse follows a drop and a rebuild once
// the reading is renewed. Under `credentials` the browse walks on the index
// of migration 195 and does not depend on this one.
func TestCeilingIndexReadinessIsTheMigrationsDefinition(t *testing.T) {
	ctx := context.Background()
	body, err := migrations.FS.ReadFile(migration206File)
	if err != nil {
		t.Fatal(err)
	}
	if lit := "'" + strings.ReplaceAll(m206Def, "'", "''") + "'"; !strings.Contains(string(body), lit) {
		t.Errorf("migration 206 does not adopt %s", m206Def)
	}
	if store.ScopeSensitivityIndexDefForTest() != strings.ReplaceAll(m206Def, "'", "''") {
		t.Errorf("the readiness probe compares with\n  %s\nwant (quoted for the probe's literal)\n  %s", store.ScopeSensitivityIndexDefForTest(), m206Def)
	}
	pool := testdb.SetupTestDB(t)
	m206Seed(t, pool)
	tr := &listTracer{}
	tp := listTracedPool(t, pool, tr)
	statement := func(max backends.Sensitivity) (sql string, custom bool) {
		t.Helper()
		if _, _, err := store.SearchBlocksPage(ctx, tp, nil, "", []string{"m206-a"}, "", nil, nil, 10, true, nil, nil, nil, nil, nil,
			&store.SearchSensitivityCeiling{Max: max}); err != nil {
			t.Fatal(err)
		}
		sql, args := tr.last(t)
		if len(args) > 0 {
			_, custom = args[0].(pgx.QueryExecMode)
		}
		return sql, custom
	}
	walks := func() bool {
		t.Helper()
		sql, custom := statement(backends.SensPersonal)
		levels := strings.Contains(sql, "AS lv(level)")
		if levels == custom {
			t.Errorf("the level walk (%v) and the custom plan (%v) go together: the walk is sent as every statement, the statement before for a custom plan", levels, custom)
		}
		return levels
	}
	store.ResetListIndexReadingsForTest()
	if !walks() {
		t.Fatal("with the index standing the browse under a ceiling does not walk")
	}
	for _, c := range []struct {
		name  string
		setup []string
	}{
		{"dropped", []string{`DROP INDEX ` + m206Name}},
		{"invalid", []string{`UPDATE pg_index SET indisvalid = false WHERE indexrelid = '` + m206Name + `'::regclass`}},
		{"foreign_definition", []string{`DROP INDEX ` + m206Name, `CREATE INDEX ` + m206Name + ` ON context_blocks (scope, sensitivity, updated_at DESC, id DESC) WHERE NOT is_archived`}},
	} {
		m182Exec(t, pool, `DROP INDEX IF EXISTS `+m206Name)
		m182Exec(t, pool, m206DDL)
		for _, s := range c.setup {
			m182Exec(t, pool, s)
		}
		// Within the reading's minute the browse keeps its form (and its
		// rows); a renewed reading sees the change.
		if !walks() {
			t.Errorf("%s: the reading of the last minute was not kept", c.name)
		}
		store.ResetListIndexReadingsForTest()
		if walks() {
			t.Errorf("%s: the browse under a ceiling walks without %s as 206 builds it", c.name, m206Name)
		}
		// Under credentials the walk of 195 serves the browse either way.
		if sql, custom := statement(backends.SensCredentials); !strings.Contains(sql, "CROSS JOIN LATERAL") || strings.Contains(sql, "AS lv(level)") || custom {
			t.Errorf("%s: under credentials the browse does not walk the scopes (custom plan %v):\n%s", c.name, custom, sql)
		}
		m182Exec(t, pool, `DROP INDEX IF EXISTS `+m206Name)
		m182Exec(t, pool, m206DDL)
		store.ResetListIndexReadingsForTest()
		if !walks() {
			t.Errorf("%s: after the runbook the browse under a ceiling does not walk", c.name)
		}
	}
}
