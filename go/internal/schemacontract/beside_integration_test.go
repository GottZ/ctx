//go:build integration

package schemacontract

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/GottZ/ctx/internal/testdb"
)

// besideCase is a state no definition of a table shows: what makes it, what the
// contract says, and the statements of the detail that end it.
type besideCase struct {
	what          string
	damage        []string
	want          map[string]string
	object        string
	after, before string
}

// TestCheck_WhatNoDefinitionShows: each state is a finding, and the statements in
// it end it.
func TestCheck_WhatNoDefinitionShows(t *testing.T) {
	pool, dsn := testdb.SetupTestDBWithDSN(t)
	const guardKeys, sources = "index:idx_blocks_guard_keys", "table:context_sources"
	execAll(t, pool, `CREATE SCHEMA zz`)
	for _, tc := range []besideCase{
		{what: "the statistics target of an index", damage: []string{`ALTER INDEX idx_blocks_guard_keys ALTER COLUMN 1 SET STATISTICS DEFAULT`},
			want: map[string]string{guardKeys: "definition_drift/param"}, object: guardKeys, after: "goes by it:"},
		{what: "the statistics target of a column", damage: []string{`ALTER TABLE context_blocks ALTER scope SET STATISTICS DEFAULT`},
			want: map[string]string{"table:context_blocks.scope": "definition_drift/param"}, object: "table:context_blocks.scope", after: "live=(default); "},
		{what: "an unlogged table", damage: []string{`ALTER TABLE context_block_counts SET UNLOGGED`},
			want: map[string]string{"table:context_block_counts": "definition_drift/param"}, object: "table:context_block_counts", after: "has its rows. ", before: " writes it anew"},
		{what: "foreign keys switched off", damage: []string{`ALTER TABLE context_chat_messages DISABLE TRIGGER ALL`},
			want: map[string]string{"table:context_chat_messages": "inactive_object/param"}, object: "table:context_chat_messages", after: "As a superuser: "},
		{what: "foreign keys switched off at the other end", damage: []string{`ALTER TABLE context_sources DISABLE TRIGGER ALL`},
			want: map[string]string{sources: "inactive_object/param"}, object: sources, after: "As a superuser: "},
		{what: "an heir in another schema", damage: []string{`CREATE TABLE zz."Mine" (x int) INHERITS (public.context_sources)`},
			want: map[string]string{`table:zz."Mine"`: "unknown_object/param"}, object: `table:zz."Mine"`, after: "its rows too. "},
	} {
		t.Run(tc.what, func(t *testing.T) {
			execAll(t, pool, tc.damage...)
			reportHolds(t, pool, tc.what, tc.want, nil)
			follow(t, dsn, adviceOn(t, pool, tc.object), tc.after, tc.before)
			reportHolds(t, pool, "after the advice", nil, nil)
		})
	}
}

// TestCheck_APublicationRefusesWrites: why a publication is a finding. The
// database of a store that somebody replicates takes ctx's rows and refuses to
// change them in every table that has no primary key.
func TestCheck_APublicationRefusesWrites(t *testing.T) {
	ctx := context.Background()
	pool := testdb.SetupTestDB(t)
	refused := func() (tables []string) {
		for table := range Embedded().Tables {
			if _, err := pool.Exec(ctx, `DELETE FROM `+table+` WHERE false`); err != nil {
				tables = append(tables, table)
			}
		}
		slices.Sort(tables)
		return tables
	}
	named := func(what string) []string {
		t.Helper()
		report := reportHolds(t, pool, what, map[string]string{"publication:zz_ours": "unknown_object/param"}, nil)
		_, tables, _ := strings.Cut(report.Drifts[0].Detail, "updates or deletes of ")
		tables, _, _ = strings.Cut(tables, ", which have no primary key")
		return strings.Split(tables, ", ")
	}
	execAll(t, pool, `CREATE PUBLICATION zz_ours FOR ALL TABLES`)
	without := refused()
	if got := named("every table published"); len(without) == 0 || !slices.Equal(got, without) {
		t.Errorf("the finding names %q, PostgreSQL refuses a DELETE on %q", got, without)
	}
	for _, table := range without {
		execAll(t, pool, `ALTER TABLE `+table+` REPLICA IDENTITY FULL`)
	}
	if got, want := named("with an identity each"), refused(); len(want) == 0 || !slices.Equal(got, want) {
		t.Errorf("with an identity each: the finding names %q, PostgreSQL refuses a DELETE on %q", got, want)
	}
	execAll(t, pool, `ALTER PUBLICATION zz_ours SET (publish_generated_columns = stored)`)
	reportHolds(t, pool, "and the generated columns", nil, nil)
	if got := refused(); got != nil {
		t.Errorf("no finding, and PostgreSQL refuses a DELETE on %q", got)
	}
	for _, table := range without {
		execAll(t, pool, `ALTER TABLE `+table+` REPLICA IDENTITY DEFAULT`)
	}
	execAll(t, pool, `DROP PUBLICATION zz_ours`, `CREATE PUBLICATION zz_ours FOR TABLE context_blocks, context_sources`)
	reportHolds(t, pool, "without them", nil, nil)
}

// TestCheck_EveryTriggerSwitchedOff: what a pg_restore --disable-triggers sends
// before the rows takes ctx's own triggers along. A trigger somebody else has
// switched off stays off through the advice.
func TestCheck_EveryTriggerSwitchedOff(t *testing.T) {
	pool, dsn := testdb.SetupTestDBWithDSN(t)
	execAll(t, pool, `CREATE TRIGGER zz_off BEFORE UPDATE ON context_dream_links FOR EACH ROW EXECUTE FUNCTION suppress_redundant_updates_trigger()`,
		`ALTER TABLE context_dream_links DISABLE TRIGGER ALL`)
	report := reportHolds(t, pool, "every trigger off", map[string]string{
		"table:context_dream_links":                           "inactive_object/param",
		"trigger:context_dream_links.trg_dream_link_truncate": "inactive_object/breaking",
		"trigger:context_dream_links.trg_dream_link_write":    "inactive_object/breaking",
		"trigger:context_dream_links.zz_off":                  "unknown_active_object/breaking",
	}, nil)
	for _, d := range report.Drifts {
		if d.Object == "table:context_dream_links" {
			follow(t, dsn, d.Detail, "As a superuser: ", "")
		} else if d.Class == ClassInactiveObject {
			follow(t, dsn, d.Detail, "did not pass it: ", "")
		}
	}
	var enabled string
	if err := pool.QueryRow(context.Background(), `SELECT tgenabled::text FROM pg_trigger WHERE tgname = 'zz_off'`).Scan(&enabled); err != nil || enabled != "D" {
		t.Errorf("somebody else's trigger after the advice: %s (%v), want it off as before", enabled, err)
	}
	execAll(t, pool, `DROP TRIGGER zz_off ON context_dream_links`)
	reportHolds(t, pool, "after the advice", nil, nil)
}

// TestCheck_BesideTheTablesAndNoFinding: what an operator may have there, and
// what TimescaleDB makes.
func TestCheck_BesideTheTablesAndNoFinding(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	execAll(t, pool, `CREATE SCHEMA zz`, `CREATE TABLE zz.mine (id uuid PRIMARY KEY, block uuid REFERENCES context_blocks ON DELETE CASCADE, x int)`,
		`INSERT INTO context_llm_log (id, created_at, pipeline, model, host, metadata) VALUES (gen_random_uuid(), '2026-01-05', 'query', 'm', 'h', '{}')`, // a chunk
		`ALTER TABLE context_blocks ALTER scope SET STATISTICS 5000`, `ALTER TABLE context_blocks ALTER category SET STATISTICS 500`,
		`ALTER INDEX idx_blocks_guard_keys ALTER COLUMN 1 SET STATISTICS 10`,
		`CREATE PUBLICATION zz_blocks FOR TABLE context_blocks`,              // has a primary key
		`CREATE PUBLICATION zz_new FOR ALL TABLES WITH (publish = 'insert')`, // refuses nothing
		`ALTER TABLE zz.mine DISABLE TRIGGER ALL`)
	// The other end of somebody else's key is off as well, on ctx's own table.
	var trigger string
	if err := pool.QueryRow(context.Background(), `SELECT quote_ident(tgname) FROM pg_trigger WHERE tgrelid = 'context_blocks'::regclass AND tgconstrrelid = 'zz.mine'::regclass LIMIT 1`).Scan(&trigger); err != nil {
		t.Fatal(err)
	}
	execAll(t, pool, `ALTER TABLE context_blocks DISABLE TRIGGER `+trigger)
	reportHolds(t, pool, "nothing of ctx's", nil, map[string]string{"constraint:zz.mine.mine_block_fkey": "undeclared_constraint"})
}

// TestCheck_ColumnsThatOnlyLookDeclared: a column of another collation compares
// and sorts otherwise, and an identity takes no value of ctx's.
func TestCheck_ColumnsThatOnlyLookDeclared(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	execAll(t, pool, `ALTER TABLE context_sources ALTER file_path TYPE text COLLATE "C"`,
		`ALTER TABLE context_block_counts ALTER n ADD GENERATED ALWAYS AS IDENTITY`)
	report := mustCheck(t, pool)
	for object, want := range map[string]string{
		"table:context_sources.file_path": `collation: manifest=(the type's) live="C"`,
		"table:context_block_counts.n":    "live=GENERATED ALWAYS AS IDENTITY",
	} {
		if d := findDrift(report.Drifts, object); d == nil || !strings.Contains(d.Detail, want) {
			t.Errorf("%s: %+v, want %q in its detail", object, d, want)
		}
	}
}

// TestCheck_TablesOfEveryKind: a partitioned or a foreign table in public is as
// unknown as an ordinary one.
func TestCheck_TablesOfEveryKind(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	execAll(t, pool, `CREATE SCHEMA zz`, `CREATE TABLE zz_parts (x int) PARTITION BY LIST (x)`, `CREATE TABLE zz.part PARTITION OF zz_parts DEFAULT`)
	reportHolds(t, pool, "a partitioned table", map[string]string{"table:zz_parts": "unknown_object/param"}, nil)
}

// TestCheck_UnderSessionReplicationRole: triggers that stand and are enabled do
// not fire in ctx's sessions, and an import that left the setting on the role
// says so nowhere else.
func TestCheck_UnderSessionReplicationRole(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	for role, want := range map[string]map[string]string{
		"replica": {"setting:session_replication_role": "session_setting/param"},
		"local":   nil, // to a trigger the same as origin
	} {
		reportHolds(t, testdb.WithSessionSettings(t, pool, map[string]string{"session_replication_role": role}), role, want, nil)
	}
}

// TestCheck_BesideReadsNoOtherTable: the check opens no table that is not ctx's
// for a publication, and waits for none.
func TestCheck_BesideReadsNoOtherTable(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), testdb.CommitHoldBound)
	defer cancel()
	pool := testdb.SetupTestDB(t)
	execAll(t, pool, `CREATE SCHEMA zz`, `CREATE TABLE zz.mine (x int)`, `CREATE TABLE zz.heir () INHERITS (public.context_sources)`, `CREATE PUBLICATION zz_all FOR ALL TABLES`)
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	if _, err := tx.Exec(ctx, `LOCK TABLE zz.mine, zz.heir IN ACCESS EXCLUSIVE MODE`); err != nil {
		t.Fatal(err)
	}
	if _, err := Introspect(ctx, pool); err != nil {
		t.Errorf("the read beside a lock on somebody else's tables: %v", err)
	}
}
