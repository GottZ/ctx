//go:build integration

package store_test

// Migration 206 (PR #744): idx_blocks_scope_sensitivity_updated, the range a
// browse under a sensitivity ceiling below `credentials` reads per scope and
// level (store/blocks_list.go, ceilingWalk), and
// idx_blocks_scope_category_sensitivity_updated, the range per scope,
// category and level of a browse with a category. Built inline below 500 000
// rows under SHARE (a reader goes on, a writer waits); above, on an INVALID
// index of a name, a same-named index of another definition and a relation
// of the name that is not an index the file warns about that index, and
// after the runbook it adopts it. Their columns are columns other indexes of
// context_blocks already carry, so they take no update off the HOT path, and
// they name no embedding column.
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
	m206CatName      = "idx_blocks_scope_category_sensitivity_updated"
	m206CatDef       = `CREATE INDEX idx_blocks_scope_category_sensitivity_updated ON public.context_blocks USING btree (scope, category, sensitivity, updated_at DESC, id DESC) WHERE ((NOT is_archived) AND (sensitivity <> 'credentials'::text))`
	m206CatBare      = `idx_blocks_scope_category_sensitivity_updated ON context_blocks (scope, category, sensitivity, updated_at DESC, id DESC) WHERE NOT is_archived AND sensitivity <> 'credentials'`
	m206Read         = `SELECT count(*) FROM context_blocks WHERE category = 'm206'`
	m206Write        = `UPDATE context_blocks SET updated_at = updated_at WHERE category = 'm206'`
)

// m206Indexes are the two indexes of the file: the name, the deparsed
// definition, the build without its first words, the same key without the
// predicate on the level (another index under the name), and the category
// of the browse that reads the index.
var m206Indexes = []struct{ name, def, bare, foreign, category string }{
	{m206Name, m206Def, m206Bare,
		m206Name + ` ON context_blocks (scope, sensitivity, updated_at DESC, id DESC) WHERE NOT is_archived`, ""},
	{m206CatName, m206CatDef, m206CatBare,
		m206CatName + ` ON context_blocks (scope, category, sensitivity, updated_at DESC, id DESC) WHERE NOT is_archived`, "m206"},
}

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
// ceiling, through the store, without a category and with the fixture's
// (every block of the fixture has it, so the two pages are the same rows;
// the second reads the index with the category).
func m206Listing(t *testing.T, pool *pgxpool.Pool) []string {
	t.Helper()
	plain := m206ListingOf(t, pool, "")
	if withCategory := m206ListingOf(t, pool, "m206"); strings.Join(withCategory, "|") != strings.Join(plain, "|") {
		t.Errorf("the listing with the category is %v, without it %v", withCategory, plain)
	}
	return plain
}

func m206ListingOf(t *testing.T, pool *pgxpool.Pool, category string) []string {
	t.Helper()
	rows, _, err := store.SearchBlocksPage(context.Background(), pool, nil, "", []string{"m206-a", "m206-b"}, category, "", "", nil, nil, 50, true, nil, nil, nil, nil, nil,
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
		testdb.StoreColumns(t, pool)
		want := m206Seed(t, pool)
		store.ResetListIndexReadingsForTest()
		before := m206Listing(t, pool)
		if len(before) != 3 {
			t.Fatalf("the listing on 205 is %v, want the three blocks below credentials", before)
		}
		if err := store.RunMigrationsUpTo(ctx, pool, 206); err != nil {
			t.Fatalf("run migrations: %v", err)
		}
		for _, ix := range m206Indexes {
			got := m182Index(t, pool, ix.name)
			if got.def != ix.def || !got.valid {
				t.Errorf("%s deparses as\n  %s (valid %v)\nwant\n  %s", ix.name, got.def, got.valid, ix.def)
			}
			if got.entries != want {
				t.Errorf("%s holds %d entries, want %d (the live blocks below credentials)", ix.name, got.entries, want)
			}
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
		testdb.StoreColumns(t, pool)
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
		before := map[string]uint32{}
		for _, ix := range m206Indexes {
			built := m182Index(t, pool, ix.name)
			if built.def != ix.def || !built.valid {
				t.Errorf("%s: %s (valid %v)", ix.name, built.def, built.valid)
			}
			before[ix.name] = built.oid
		}
		again := m18xApply(t, dsn, pool, body, "context_blocks", 0, m206Read, m206Write)
		if again.err != nil || len(again.warnings) != 0 || len(again.modes) != 0 {
			t.Errorf("second application: err %v, warnings %v, locks %v; want a no-op", again.err, again.warnings, again.modes)
		}
		for _, ix := range m206Indexes {
			if after := m182Index(t, pool, ix.name); after.oid != before[ix.name] {
				t.Errorf("second application rebuilt %s: oid %d -> %d", ix.name, before[ix.name], after.oid)
			}
		}
	})

	// One index stands, the other is missing: the file builds the missing one
	// and leaves the standing one alone.
	t.Run("one_of_two", func(t *testing.T) {
		pool, dsn := testdb.SetupTestDBUpToWithDSN(t, 205)
		testdb.StoreColumns(t, pool)
		m206Seed(t, pool)
		m182Exec(t, pool, "CREATE INDEX CONCURRENTLY "+m206Indexes[0].bare)
		kept := m182Index(t, pool, m206Indexes[0].name)
		run := m18xApply(t, dsn, pool, body, "context_blocks", 0, m206Read, m206Write)
		if run.err != nil || len(run.warnings) != 0 {
			t.Fatalf("err %v, warnings %v", run.err, run.warnings)
		}
		if got := m182Index(t, pool, m206Indexes[0].name); got.oid != kept.oid {
			t.Errorf("the standing index was rebuilt")
		}
		if got := m182Index(t, pool, m206Indexes[1].name); got.def != m206Indexes[1].def || !got.valid {
			t.Errorf("the missing index: %s (valid %v)", got.def, got.valid)
		}
	})

	for n, ix := range m206Indexes {
		for _, c := range []struct {
			name      string
			setup     []string
			reltuples float64
			clear     string
		}{
			{"above_threshold", nil, 600000, ""},
			{"invalid", []string{"CREATE INDEX " + ix.bare, `UPDATE pg_index SET indisvalid = false WHERE indexrelid = '` + ix.name + `'::regclass`}, 0,
				`DROP INDEX CONCURRENTLY ` + ix.name},
			// The full key without the predicate on the level is another index.
			{"foreign_definition", []string{`CREATE INDEX ` + ix.foreign}, 0,
				`ALTER INDEX ` + ix.name + ` RENAME TO ` + ix.name + `_foreign`},
			{"view", []string{`CREATE VIEW ` + ix.name + ` AS SELECT 1 AS x`}, 0,
				`ALTER VIEW ` + ix.name + ` RENAME TO ` + ix.name + `_foreign`},
		} {
			t.Run(ix.name+"/"+c.name, func(t *testing.T) {
				pool, dsn := testdb.SetupTestDBUpToWithDSN(t, 205)
				testdb.StoreColumns(t, pool)
				m206Seed(t, pool)
				if c.reltuples > 0 {
					m193Analysed(t, pool)
				}
				for _, s := range c.setup {
					m182Exec(t, pool, s)
				}
				before := m182Index(t, pool, ix.name)
				kind := m18xRelkind(t, pool, ix.name)
				run := m18xApply(t, dsn, pool, body, "context_blocks", c.reltuples, m206Read, m206Write)
				t.Logf("%s: %s; locks %v; warnings %v", c.name, run.took, run.modes, run.warnings)
				if run.err != nil {
					t.Fatal(run.err)
				}
				if m18xWarns(run, ix.name+" ") != 1 {
					t.Errorf("warnings %v, want one naming %s", run.warnings, ix.name)
				}
				if after := m182Index(t, pool, ix.name); after.found != before.found || after.oid != before.oid {
					t.Errorf("the file changed the index: %+v -> %+v", before, after)
				}
				if k := m18xRelkind(t, pool, ix.name); k != kind {
					t.Errorf("the file changed what holds the name: relkind %q -> %q", kind, k)
				}
				other := m206Indexes[1-n]
				if c.reltuples > 0 {
					// Above the threshold nothing is built: no SHARE lock, no
					// writer waits, and the other index stays missing.
					if m182Holds(run.modes, "ShareLock") || run.writerWaited {
						t.Errorf("the file holds %v on context_blocks (writer waited %v)", run.modes, run.writerWaited)
					}
					if m182Index(t, pool, other.name).found {
						t.Errorf("above the threshold the file built %s", other.name)
					}
				} else if got := m182Index(t, pool, other.name); got.def != other.def || !got.valid {
					// Below it a taken name does not stop the build of the
					// other index, which is missing (review round 3, F7).
					t.Errorf("with %s taken the file did not build %s: %q (found %v, valid %v)", ix.name, other.name, got.def, got.found, got.valid)
				}
				// Without this index the browse that reads it answers the
				// same rows with the statement before.
				store.ResetListIndexReadingsForTest()
				if got := m206Listing(t, pool); len(got) != 3 {
					t.Errorf("the listing without the index is %v, want the three blocks below credentials", got)
				}
				if c.clear != "" {
					m182Exec(t, pool, c.clear)
				}
				// The runbook builds what is missing; the file then adopts it.
				for _, missing := range m206Indexes {
					if !m182Index(t, pool, missing.name).found {
						m182Exec(t, pool, "CREATE INDEX CONCURRENTLY "+missing.bare)
					}
				}
				again := m18xApply(t, dsn, pool, body, "context_blocks", c.reltuples, m206Read, m206Write)
				if again.err != nil || len(again.warnings) != 0 || len(again.modes) != 0 {
					t.Errorf("after the runbook: err %v, warnings %v, locks %v", again.err, again.warnings, again.modes)
				}
				if got := m182Index(t, pool, ix.name); got.def != ix.def || !got.valid {
					t.Errorf("after the runbook: %s (valid %v)", got.def, got.valid)
				}
			})
		}
	}
}

// TestCeilingIndexTakesNoUpdateOffHOT: every column an index of 206 names
// (key and predicate) is named by another index of context_blocks that 206
// does not build (idx_blocks_sensitivity the sensitivity,
// idx_blocks_scope_category_updated scope, category, updated_at, id and
// is_archived), so no update that was HOT before 206 stops being HOT. Neither
// names an embedding column, so they are not in the attnum class of the
// re-embed cutover.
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
	// The indexes 206 does not build: one of 206 does not vouch for the other.
	others := cols(`ic.relname NOT IN ('` + m206Name + `', '` + m206CatName + `')`)
	for _, ix := range m206Indexes {
		mine := cols(`ic.relname = '` + ix.name + `'`)
		want := []string{"scope", "sensitivity", "updated_at", "id", "is_archived"}
		if ix.category != "" {
			want = append(want, "category")
		}
		for _, w := range want {
			if !mine[w] {
				t.Errorf("%s does not name %s: is it missing?", ix.name, w)
			}
		}
		for c := range mine {
			if !others[c] {
				t.Errorf("%s names %s, which no index of context_blocks before 206 names: an update of it is no longer HOT", ix.name, c)
			}
			if strings.HasPrefix(c, "embedding") {
				t.Errorf("%s names %s: it would belong to the attnum class of the re-embed cutover", ix.name, c)
			}
		}
	}
}

// TestCeilingIndexReadinessIsTheMigrationsDefinition: the readiness a browse
// under a ceiling reads (store.listIndexReadySQL) compares with the
// definitions migration 206 adopts, so an index the file would warn about is
// never read as standing; and the browse follows a drop and a rebuild once
// the reading is renewed. Each index is read on its own: the browse without
// a category follows the first, the browse with a category the second, and
// neither the other's state. Under `credentials` the browse walks on an
// index of migration 195 and does not depend on these.
func TestCeilingIndexReadinessIsTheMigrationsDefinition(t *testing.T) {
	ctx := context.Background()
	body, err := migrations.FS.ReadFile(migration206File)
	if err != nil {
		t.Fatal(err)
	}
	probes := map[string]string{m206Name: store.ScopeSensitivityIndexDefForTest(), m206CatName: store.ScopeCategorySensitivityIndexDefForTest()}
	for _, ix := range m206Indexes {
		quoted := strings.ReplaceAll(ix.def, "'", "''")
		if !strings.Contains(string(body), "'"+quoted+"'") {
			t.Errorf("migration 206 does not adopt %s", ix.def)
		}
		if probes[ix.name] != quoted {
			t.Errorf("the readiness probe compares with\n  %s\nwant (quoted for the probe's literal)\n  %s", probes[ix.name], ix.def)
		}
	}
	pool := testdb.SetupTestDB(t)
	m206Seed(t, pool)
	tr := &listTracer{}
	tp := listTracedPool(t, pool, tr)
	statement := func(category string, max backends.Sensitivity) (sql string, custom bool) {
		t.Helper()
		if _, _, err := store.SearchBlocksPage(ctx, tp, nil, "", []string{"m206-a"}, category, "", "", nil, nil, 10, true, nil, nil, nil, nil, nil,
			&store.SearchSensitivityCeiling{Max: max}); err != nil {
			t.Fatal(err)
		}
		sql, args := tr.last(t)
		if len(args) > 0 {
			_, custom = args[0].(pgx.QueryExecMode)
		}
		return sql, custom
	}
	walks := func(category string) bool {
		t.Helper()
		sql, custom := statement(category, backends.SensPersonal)
		levels := strings.Contains(sql, "AS lv(level)")
		if levels == custom {
			t.Errorf("the level walk (%v) and the custom plan (%v) go together: the walk is sent as every statement, the statement before for a custom plan", levels, custom)
		}
		return levels
	}
	for n, ix := range m206Indexes {
		other := m206Indexes[1-n]
		ddl := "CREATE INDEX CONCURRENTLY " + ix.bare
		store.ResetListIndexReadingsForTest()
		if !walks(ix.category) {
			t.Fatalf("%s: with the index standing the browse under a ceiling does not walk", ix.name)
		}
		for _, c := range []struct {
			name  string
			setup []string
		}{
			{"dropped", []string{`DROP INDEX ` + ix.name}},
			{"invalid", []string{`UPDATE pg_index SET indisvalid = false WHERE indexrelid = '` + ix.name + `'::regclass`}},
			{"foreign_definition", []string{`DROP INDEX ` + ix.name, `CREATE INDEX ` + ix.foreign}},
		} {
			name := ix.name + ", " + c.name
			m182Exec(t, pool, `DROP INDEX IF EXISTS `+ix.name)
			m182Exec(t, pool, ddl)
			for _, s := range c.setup {
				m182Exec(t, pool, s)
			}
			// Within the reading's minute the browse keeps its form (and its
			// rows); a renewed reading sees the change.
			if !walks(ix.category) {
				t.Errorf("%s: the reading of the last minute was not kept", name)
			}
			store.ResetListIndexReadingsForTest()
			if walks(ix.category) {
				t.Errorf("%s: the browse under a ceiling walks without the index as 206 builds it", name)
			}
			// The browse that reads the other index still walks.
			if !walks(other.category) {
				t.Errorf("%s: the browse that reads %s stopped walking", name, other.name)
			}
			// Under credentials the walk of 195 serves the browse either way.
			if sql, custom := statement(ix.category, backends.SensCredentials); !strings.Contains(sql, "CROSS JOIN LATERAL") || strings.Contains(sql, "AS lv(level)") || custom {
				t.Errorf("%s: under credentials the browse does not walk the scopes (custom plan %v):\n%s", name, custom, sql)
			}
			m182Exec(t, pool, `DROP INDEX IF EXISTS `+ix.name)
			m182Exec(t, pool, ddl)
			store.ResetListIndexReadingsForTest()
			if !walks(ix.category) {
				t.Errorf("%s: after the runbook the browse under a ceiling does not walk", name)
			}
		}
	}
}
