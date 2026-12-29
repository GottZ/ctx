//go:build integration

package schemacontract

import (
	"context"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/testdb"
)

// otherPrints are settings of a session, each at a value under which PostgreSQL
// writes a definition differently.
var otherPrints = []struct{ name, value string }{
	{"TimeZone", "Europe/Berlin"}, {"TimeZone", "America/New_York"},
	{"DateStyle", "German, DMY"}, {"DateStyle", "SQL, DMY"},
	{"IntervalStyle", "iso_8601"}, {"extra_float_digits", "0"}, {"bytea_output", "escape"},
	{"quote_all_identifiers", "on"}, {"standard_conforming_strings", "off"},
	{"search_path", "public, pg_catalog"},
}

// TestCheck_ReadsTheSameUnderEverySession: the verdict is the schema's and not
// the session's. A database created under TZ=Europe/Berlin read
// idx_temporal_source_time as another index and stood at degraded for good.
func TestCheck_ReadsTheSameUnderEverySession(t *testing.T) {
	ctx := context.Background()
	pool := testdb.SetupTestDB(t)
	for _, s := range otherPrints {
		report := mustCheck(t, testdb.WithSessionSettings(t, pool, map[string]string{s.name: s.value}))
		var other []Drift
		for _, d := range report.Drifts {
			if d.Class != ClassSessionSetting {
				other = append(other, d)
			}
		}
		if len(other) != 0 {
			t.Errorf("%s=%s: %d findings about the schema, want none; the first: %+v", s.name, s.value, len(other), other[0])
		}
	}

	// The same as defaults of the database, which is where an operator has them.
	var name string
	if err := pool.QueryRow(ctx, `SELECT quote_ident(current_database())`).Scan(&name); err != nil {
		t.Fatal(err)
	}
	execAll(t, pool, `ALTER DATABASE `+name+` SET TimeZone = 'Europe/Berlin'`, `ALTER DATABASE `+name+` SET DateStyle = 'German'`,
		`ALTER DATABASE `+name+` SET default_transaction_isolation = 'serializable'`)
	later := testdb.WithSessionSettings(t, pool, nil)
	var zone string
	if err := later.QueryRow(ctx, `SHOW TimeZone`).Scan(&zone); err != nil || zone != "Europe/Berlin" {
		t.Fatalf("a session opened now has TimeZone %q (%v): the defaults are not under test", zone, err)
	}
	reportHolds(t, later, "as defaults of the database", nil, nil)
	if err := later.QueryRow(ctx, `SHOW TimeZone`).Scan(&zone); err != nil || zone != "Europe/Berlin" {
		t.Errorf("after a check the session has TimeZone %q (%v), want its own", zone, err)
	}
}

// TestIntrospect_ConstantsOfEveryKind reads objects whose definitions hold a
// constant each of the settings prints differently, more kinds than ctx has: a
// migration may bring the next one. They stand on a table of ctx, since on
// another one no definition is read.
func TestIntrospect_ConstantsOfEveryKind(t *testing.T) {
	ctx := context.Background()
	pool := testdb.SetupTestDB(t)
	before := len(Embedded().Tables["context_sources"].Columns)
	execAll(t, pool, `CREATE FUNCTION zz_fn() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RETURN NULL; END $$`, `
		ALTER TABLE context_sources
			ADD zz_at timestamptz DEFAULT '2020-01-02 03:04:05+00', ADD zz_long interval DEFAULT '1 day 02:03:04',
			ADD zz_third float8 DEFAULT '0.30000000000000004'::float8, ADD zz_raw bytea DEFAULT '\x00ff', ADD zz_path text DEFAULT 'a\b'`,
		`CREATE INDEX zz_forms_at ON context_sources (id) WHERE zz_at > '2020-01-02 03:04:05+00'`,
		`CREATE TRIGGER zz_forms_at AFTER INSERT ON context_sources FOR EACH ROW WHEN (NEW.zz_at > '2020-01-02 03:04:05+00') EXECUTE FUNCTION zz_fn()`,
		`CREATE RULE zz_forms_at AS ON DELETE TO context_sources WHERE OLD.zz_at > '2020-01-02 03:04:05+00' DO ALSO NOTHING`)
	read := func(q Querier) LiveSnapshot {
		live, err := Introspect(ctx, q)
		if err != nil {
			t.Fatal(err)
		}
		return live
	}
	want := read(pool)
	added := want.Tables["context_sources"].Columns[before:]
	if len(added) != 5 || slices.ContainsFunc(added, func(c ColumnSpec) bool { return c.Default == "" }) {
		t.Fatalf("read of the added columns: %+v, want five with their defaults", added)
	}
	for _, s := range otherPrints {
		other := testdb.WithSessionSettings(t, pool, map[string]string{s.name: s.value})
		if !reflect.DeepEqual(read(other), want) {
			t.Errorf("%s=%s: another reading", s.name, s.value)
		}
		// In a transaction of the caller's, which keeps its settings.
		tx, err := other.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(read(tx), want) {
			t.Errorf("%s=%s: another reading inside a transaction", s.name, s.value)
		}
		var after string
		if err := tx.QueryRow(ctx, `SELECT current_setting($1)`, s.name).Scan(&after); err != nil || after != s.value {
			t.Errorf("%s in the caller's transaction after the read: %q (%v), want %q", s.name, after, err, s.value)
		}
		if err := tx.Rollback(ctx); err != nil {
			t.Fatal(err)
		}
	}
}

// TestCheck_SessionSettingsCtxNeeds: two settings change what the statements of
// ctx do, so the check names them now that its own reads do not mind them. What
// the detail says takes the finding away.
func TestCheck_SessionSettingsCtxNeeds(t *testing.T) {
	ctx := context.Background()
	pool := testdb.SetupTestDB(t)
	var name string
	if err := pool.QueryRow(ctx, `SELECT quote_ident(current_database())`).Scan(&name); err != nil {
		t.Fatal(err)
	}
	execAll(t, pool, `ALTER DATABASE `+name+` SET quote_all_identifiers = on`, `ALTER DATABASE `+name+` SET standard_conforming_strings = off`)
	fresh := func() *pgxpool.Pool { return testdb.WithSessionSettings(t, pool, nil) }
	report := reportHolds(t, fresh(), "both", map[string]string{
		"setting:quote_all_identifiers":       "session_setting/param",
		"setting:standard_conforming_strings": "session_setting/param",
	}, nil)
	for _, d := range report.Drifts {
		if !strings.Contains(d.Detail, "remove the setting") {
			t.Errorf("%s says no way out: %s", d.Object, d.Detail)
		}
	}
	execAll(t, pool, `ALTER DATABASE `+name+` RESET quote_all_identifiers`, `ALTER DATABASE `+name+` RESET standard_conforming_strings`)
	reportHolds(t, fresh(), "without them", nil, nil)
}

// TestCheck_TheSearchPathStaysTheSessions: a table of another schema that comes
// before public takes the place of ctx's in every statement of ctx, so a check
// that read public whatever the path is would say ok over it.
func TestCheck_TheSearchPathStaysTheSessions(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	execAll(t, pool, `CREATE SCHEMA zz`, `CREATE TABLE zz.context_blocks (id uuid)`)
	report := mustCheck(t, testdb.WithSessionSettings(t, pool, map[string]string{"search_path": "zz, public"}))
	if report.Status != StatusDrift || findDrift(report.Drifts, "constraint:context_dream_links.context_dream_links_source_block_id_fkey") == nil {
		t.Errorf("status %s with %d drifts, want the foreign keys onto the hidden table among them", report.Status, len(report.Drifts))
	}
	// The same for a function of PostgreSQL's, when a path names its schema last.
	execAll(t, pool, `CREATE SCHEMA zy`, `CREATE FUNCTION zy.length(text) RETURNS int LANGUAGE sql AS 'SELECT 1'`)
	if report := mustCheck(t, testdb.WithSessionSettings(t, pool, map[string]string{"search_path": "zy, public, pg_catalog"})); report.Status != StatusDrift {
		t.Errorf("status %s under a length() that is not PostgreSQL's, want drift", report.Status)
	}
	reportHolds(t, testdb.WithSessionSettings(t, pool, map[string]string{"search_path": "zz_none, public"}), "a path that hides nothing", nil, nil)
}

// TestCheck_ALeftoverIsReadAgainUnderTheSameSettings: the second read of the
// indexes, which confirms the leftover of an aborted build, finds the index of
// the first and not another one.
func TestCheck_ALeftoverIsReadAgainUnderTheSameSettings(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	execAll(t, pool, `UPDATE pg_index SET indisvalid = false WHERE indexrelid = 'idx_temporal_source_time'::regclass`)
	reads := countSecondReads(t, nil)
	reportHolds(t, testdb.WithSessionSettings(t, pool, map[string]string{"TimeZone": "Europe/Berlin"}), "a leftover",
		map[string]string{"index:idx_temporal_source_time": "inactive_object/breaking"}, nil)
	if *reads == 0 {
		t.Error("no second read: it is not under test")
	}
}

// TestRollbackAnchorFlaws_UnderAnotherSession: a rollback asks in its own
// transaction whether what stands is what the confirm left, and the confirm may
// have written its record under other settings.
func TestRollbackAnchorFlaws_UnderAnotherSession(t *testing.T) {
	ctx := context.Background()
	pool := testdb.SetupTestDB(t)
	hnsw := Embedded().Indexes["idx_embedding_hnsw"].Def
	execAll(t, pool, `ALTER TABLE context_blocks RENAME embedding TO embedding_old`, `ALTER TABLE context_blocks RENAME embedding_next TO embedding`,
		`ALTER TABLE context_blocks ALTER embedding_old SET DEFAULT array_fill(0::real, ARRAY[1024])::vector(1024)`, // no flaw: the values are the same
		`ALTER INDEX idx_embedding_hnsw RENAME TO idx_embedding_hnsw_old`, `DROP INDEX idx_embedding_pending_sens`, hnsw,
		`INSERT INTO context_embed_models (model_key, family, native_dims, stored_dims) VALUES ('e3-from', 'f', 1024, 1024), ('e3-to', 'f', 1024, 1024)`,
		`INSERT INTO context_embed_migrations (from_model, to_model, to_backend, status, finished_at, verify_report)
		 SELECT 'e3-from', 'e3-to', 'b', 'done', now(), jsonb_build_object('rollback_anchor', jsonb_build_object(
		        'columns', '[{"name": "embedding_old", "of": "embedding"}]'::jsonb,
		        'indexes', jsonb_build_array(jsonb_build_object('name', 'idx_embedding_hnsw_old', 'of', 'idx_embedding_hnsw',
		            'definition', pg_get_indexdef('idx_embedding_hnsw_old'::regclass)))))`)
	columns := []AnchorObject{{Name: "embedding_old", Of: "embedding"}}
	indexes := []AnchorObject{{Name: "idx_embedding_hnsw_old", Of: "idx_embedding_hnsw"}}
	for _, s := range []map[string]string{nil, {"quote_all_identifiers": "on"}, {"TimeZone": "Europe/Berlin"}} {
		tx, err := testdb.WithSessionSettings(t, pool, s).Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		flaws, err := RollbackAnchorFlaws(ctx, tx, columns, indexes)
		if err != nil || len(flaws) != 0 {
			t.Errorf("%v: flaws %+v (%v), want none", s, flaws, err)
		}
		if err := tx.Rollback(ctx); err != nil {
			t.Fatal(err)
		}
	}
}

// TestIntrospect_BehindALockReadsWhatStandsThen: a read that waited for a table
// goes on with the schema of after the wait, whatever isolation the session
// begins its transactions in.
func TestIntrospect_BehindALockReadsWhatStandsThen(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), testdb.CommitHoldBound)
	defer cancel()
	pool := testdb.SetupTestDB(t)
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	if _, err := tx.Exec(ctx, `LOCK TABLE context_blocks IN ACCESS EXCLUSIVE MODE`); err != nil {
		t.Fatal(err)
	}
	reader := testdb.WithSessionSettings(t, pool, map[string]string{"default_transaction_isolation": "repeatable read"})
	var live LiveSnapshot
	done := make(chan struct{})
	go func() {
		defer close(done)
		live, err = Introspect(ctx, reader)
	}()
	testdb.WaitBlockedBy(t, pool, tx.Conn().PgConn().PID(), done, "the read", "relation")
	if _, err := tx.Exec(ctx, `CREATE INDEX zz_meanwhile ON context_blocks (title)`); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	<-done
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := live.Indexes["zz_meanwhile"]; !ok {
		t.Error("the index that was committed while the read waited is missing from it")
	}
}
