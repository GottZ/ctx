//go:build integration

package schemacontract

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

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
	busy          string // the table a statement of ctx is at, which the advice waits for
}

// TestCheck_WhatNoDefinitionShows: each state is a finding, and the statements in
// it end it. One that needs a table to itself, or without its writers, does not
// wait there with everybody behind it: it gives up, changes nothing and is run
// again.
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
			want: map[string]string{"table:context_block_counts": "definition_drift/param"}, object: "table:context_block_counts", after: "has its rows. ", before: " It writes the table", busy: "context_block_counts"},
		{what: "foreign keys switched off", damage: []string{`ALTER TABLE context_chat_messages DISABLE TRIGGER ALL`},
			want: map[string]string{"table:context_chat_messages": "inactive_object/param"}, object: "table:context_chat_messages", after: "As a superuser: ", before: " (Behind", busy: "context_chat_messages"},
		{what: "foreign keys switched off at the other end", damage: []string{`ALTER TABLE context_sources DISABLE TRIGGER ALL`},
			want: map[string]string{sources: "inactive_object/param"}, object: sources, after: "As a superuser: ", before: " (Behind", busy: "context_sources"},
		{what: "an heir in another schema", damage: []string{`CREATE TABLE zz."Mine" (x int) INHERITS (public.context_sources)`},
			want: map[string]string{`table:zz."Mine"`: "unknown_object/param"}, object: `table:zz."Mine"`, after: "its rows too. ", before: " (Behind", busy: "context_sources"},
		{what: "a publication of every table", damage: []string{`CREATE PUBLICATION "zz All" FOR ALL TABLES`},
			want: map[string]string{"publication:zz All": "unknown_object/param"}, object: "publication:zz All", after: "to itself for a moment: ", before: " (Behind", busy: "context_temporal"},
		{what: "a publication of a table that has a key and does not use it", damage: []string{`DROP PUBLICATION "zz All"`, `ALTER TABLE context_blocks REPLICA IDENTITY FULL`, `CREATE PUBLICATION zz_blocks FOR TABLE context_blocks`},
			want: map[string]string{"publication:zz_blocks": "unknown_object/param"}, object: "publication:zz_blocks", after: "to itself for a moment: ", before: " (Behind", busy: "context_blocks"},
	} {
		t.Run(tc.what, func(t *testing.T) {
			execAll(t, pool, tc.damage...)
			reportHolds(t, pool, tc.what, tc.want, nil)
			detail := adviceOn(t, pool, tc.object)
			if tc.busy != "" {
				givesUp(t, pool, dsn, `LOCK TABLE `+tc.busy+` IN ROW EXCLUSIVE MODE`, statementsOf(t, detail, tc.after, tc.before))
				reportHolds(t, pool, "after an advice that gave up", tc.want, nil)
			}
			follow(t, dsn, detail, tc.after, tc.before)
			reportHolds(t, pool, "after the advice", nil, nil)
		})
	}
	// The key is enough for the last one: nothing more goes to its subscriber.
	var identity, generated string
	if err := pool.QueryRow(context.Background(), `SELECT (SELECT relreplident::text FROM pg_class WHERE oid = 'context_blocks'::regclass), pubgencols::text
		FROM pg_publication WHERE pubname = 'zz_blocks'`).Scan(&identity, &generated); err != nil || identity != "d" || generated != "n" {
		t.Errorf("after the advice: replica identity %s, generated columns %s (%v), want the default of both", identity, generated, err)
	}
}

// givesUp pastes stmts beside a transaction that has run at, and wants its first
// statement to end at the lock_timeout.
func givesUp(t *testing.T, pool *pgxpool.Pool, dsn, at, stmts string) (failures []string) {
	t.Helper()
	ctx := context.Background()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, at); err != nil {
		t.Fatal(err)
	}
	if failures = testdb.Paste(t, dsn, stmts); len(failures) == 0 || !strings.Contains(failures[0], "lock timeout") {
		t.Errorf("%q beside a transaction that is at the table: %q, want it to give up", stmts, failures)
	}
	return failures
}

// TestAdvice_AnIndexOfAHypertableBesideAWriter: the build waits for a writer
// whichever chunk he is at, and whoever writes comes behind it.
func TestAdvice_AnIndexOfAHypertableBesideAWriter(t *testing.T) {
	pool, dsn := testdb.SetupTestDBWithDSN(t)
	row := func(day string) string {
		return `INSERT INTO context_llm_log (id, created_at, pipeline, model, host, metadata) VALUES (gen_random_uuid(), '` + day + `', 'query', 'm', 'h', '{}')`
	}
	const name, object = "idx_llm_log_apikey", "index:idx_llm_log_apikey"
	execAll(t, pool, row("2026-01-05"), row("2026-06-05"), `UPDATE pg_index SET indisvalid = false WHERE indexrelid = '`+name+`'::regclass`)

	detail := adviceOn(t, pool, object)
	givesUp(t, pool, dsn, row("2026-01-06"), statementsOf(t, detail, "build it again: ", " The migration"))
	reportHolds(t, pool, "a leftover, and a writer in the way", map[string]string{object: "inactive_object/breaking"}, nil)
	follow(t, dsn, detail, "build it again: ", " The migration")
	reportHolds(t, pool, "built again", nil, nil)

	// The writer came between the DROP and the build: nothing stands, and the
	// finding has the build alone.
	execAll(t, pool, `DROP INDEX `+name)
	detail = adviceOn(t, pool, object)
	givesUp(t, pool, dsn, row("2026-01-06"), statementsOf(t, detail, "Build it: ", " The migration"))
	follow(t, dsn, detail, "Build it: ", " The migration")
	reportHolds(t, pool, "built alone", nil, nil)

	execAll(t, pool, `DROP INDEX `+name, `CREATE INDEX `+name+` ON context_llm_log (api_key_id)`)
	detail = adviceOn(t, pool, object)
	failures := givesUp(t, pool, dsn, row("2026-01-07"), statementsOf(t, detail, "swap the two: ", " The swap drops"))
	reportHolds(t, pool, "another index, and a writer in the way", map[string]string{object: "definition_drift/param"}, nil)
	if len(failures) != 2 {
		t.Errorf("failures %q, want the build's and the swap's", failures)
	}
	follow(t, dsn, detail, "swap the two: ", " The swap drops")
	reportHolds(t, pool, "swapped", nil, nil)

	// A build that got as far as an INVALID index says how to be rid of it.
	execAll(t, pool, `DROP INDEX `+name, `CREATE INDEX `+name+` ON context_llm_log (api_key_id)`)
	stmts := statementsOf(t, adviceOn(t, pool, object), "swap the two: ", " The swap drops")
	build, swap, _ := strings.Cut(stmts, " DO $$")
	if failures := testdb.Paste(t, dsn, build); len(failures) != 0 {
		t.Fatalf("the build: %q", failures)
	}
	execAll(t, pool, `UPDATE pg_index SET indisvalid = false WHERE indexrelid = '`+name+`_declared'::regclass`)
	refused := testdb.Paste(t, dsn, "DO $$"+swap)
	if len(refused) != 1 {
		t.Fatalf("the swap over an INVALID index: %q", refused)
	}
	follow(t, dsn, refused[0], "did not come about. ", " Then build it again")
	follow(t, dsn, adviceOn(t, pool, object), "swap the two: ", " The swap drops")
	reportHolds(t, pool, "built once more", nil, nil)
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
		tables, _, _ = strings.Cut(tables, ", which have no replica identity")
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
	execAll(t, pool, `DROP PUBLICATION zz_ours`, `ALTER TABLE context_sources ADD CONSTRAINT zz_key UNIQUE (id)`, `ALTER TABLE context_sources REPLICA IDENTITY USING INDEX zz_key`,
		`CREATE PUBLICATION zz_ours FOR TABLE context_sources`, `ALTER TABLE context_sources DROP CONSTRAINT zz_key`)
	if got, want := named("the index of the identity dropped"), refused(); len(want) != 1 || !slices.Equal(got, want) {
		t.Errorf("without the index of the identity: the finding names %q, PostgreSQL refuses a DELETE on %q", got, want)
	}
	execAll(t, pool, `ALTER TABLE context_sources REPLICA IDENTITY DEFAULT`)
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
			follow(t, dsn, d.Detail, "As a superuser: ", " (Behind")
		} else if d.Class == ClassInactiveObject {
			follow(t, dsn, d.Detail, "did not pass it: ", " (Behind")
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
	// So are those of a key ctx is correct without, which migration 194 left to the
	// operator above its threshold.
	const left = "context_pending_writes_principal_id_fkey"
	execAll(t, pool, `ALTER TABLE context_pending_writes ADD CONSTRAINT `+left+` `+leftToOperator["context_pending_writes."+left],
		`ALTER TABLE context_pending_writes DISABLE TRIGGER ALL`)
	reportHolds(t, pool, "nothing of ctx's", nil, map[string]string{
		"constraint:zz.mine.mine_block_fkey": "undeclared_constraint", "constraint:context_pending_writes." + left: "undeclared_constraint"})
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
	execAll(t, pool, `CREATE SCHEMA zz`, `CREATE TABLE zz_parts (x int) PARTITION BY LIST (x)`, `CREATE TABLE zz.part PARTITION OF zz_parts DEFAULT`,
		`CREATE EXTENSION postgres_fdw`, `CREATE SERVER zz_far FOREIGN DATA WRAPPER postgres_fdw`, `CREATE FOREIGN TABLE zz_theirs (x int) SERVER zz_far`)
	reportHolds(t, pool, "a partitioned and a foreign table", map[string]string{"table:zz_parts": "unknown_object/param", "table:zz_theirs": "unknown_object/param"},
		map[string]string{"extension:postgres_fdw": "undeclared_extension"})
}

// TestCheck_AnHeirOfAnHeir: what inherits through somebody else's table is out of
// ctx's reads once that table is, and stays that table's.
func TestCheck_AnHeirOfAnHeir(t *testing.T) {
	pool, dsn := testdb.SetupTestDBWithDSN(t)
	execAll(t, pool, `CREATE SCHEMA zz`, `CREATE TABLE zz.kid () INHERITS (public.context_sources)`, `CREATE TABLE zz.grandkid () INHERITS (zz.kid)`)
	reportHolds(t, pool, "two heirs", map[string]string{"table:zz.kid": "unknown_object/param", "table:zz.grandkid": "unknown_object/param"}, nil)
	if detail := adviceOn(t, pool, "table:zz.grandkid"); strings.Contains(detail, "ALTER TABLE") {
		t.Errorf("the finding would part two tables that are not ctx's: %s", detail)
	}
	follow(t, dsn, adviceOn(t, pool, "table:zz.kid"), "its rows too. ", " (Behind")
	reportHolds(t, pool, "without the first", nil, nil)
	var parent string
	if err := pool.QueryRow(context.Background(), `SELECT inhparent::regclass::text FROM pg_inherits WHERE inhrelid = 'zz.grandkid'::regclass`).Scan(&parent); err != nil || parent != "zz.kid" {
		t.Errorf("zz.grandkid inherits from %s (%v), want zz.kid as before", parent, err)
	}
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
