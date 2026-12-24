//go:build integration

package schemacontract

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/GottZ/ctx/internal/testdb"
)

// What stands beside the tables of ctx and acts on them: constraints, foreign
// keys of other tables, event triggers, rights.

// TestCheck_ConstraintsOfTheTables: a constraint on a table of ctx that no
// migration made, a declared one of another definition, and a declared one that
// is gone are drifts of severity param. Whether one is VALID is none.
func TestCheck_ConstraintsOfTheTables(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	execAll(t, pool,
		`CREATE TABLE zz_owner (id int PRIMARY KEY, CONSTRAINT zz_owner_pos CHECK (id > 0))`,
		`ALTER TABLE context_blocks ADD COLUMN zz_owner int`,
		`ALTER TABLE context_blocks ADD CONSTRAINT zz_check CHECK (title <> 'x') NOT VALID,
			ADD CONSTRAINT zz_fk FOREIGN KEY (zz_owner) REFERENCES zz_owner(id)`,
		`ALTER TABLE context_blocks VALIDATE CONSTRAINT context_blocks_sensitivity_source_check`,
		`ALTER TABLE context_sources DROP CONSTRAINT chk_source_status`, `ALTER TABLE context_chat_messages DROP CONSTRAINT context_chat_messages_role_check`,
		`ALTER TABLE context_sources ADD CONSTRAINT chk_source_status CHECK (false) NOT VALID`)
	report := reportHolds(t, pool, "constraints", map[string]string{
		"table:zz_owner":                                                    "unknown_object/param",
		"index:zz_owner_pkey":                                               "unknown_object/param",
		"table:context_blocks.zz_owner":                                     "unknown_object/param",
		"constraint:context_blocks.zz_check":                                "unknown_object/param",
		"constraint:context_blocks.zz_fk":                                   "unknown_object/param",
		"constraint:context_sources.chk_source_status":                      "definition_drift/param",
		"constraint:context_chat_messages.context_chat_messages_role_check": "missing_object/param",
	}, map[string]string{})
	for object, def := range map[string]string{
		"constraint:context_blocks.zz_check":           "CHECK ((title <> 'x'::text))",
		"constraint:context_sources.chk_source_status": "CHECK (false)",
	} {
		if d := findDrift(report.Drifts, object); d == nil || !strings.HasSuffix(d.Detail, def) {
			t.Errorf("finding %+v, want the live definition %s in it", d, def)
		}
	}
}

// TestCheck_ForeignKeysOntoTheTables: a key of a table that is not ctx's, in
// whichever schema and also of an extension, is a note. The copies of ctx's own
// keys on the chunks of its hypertables are none, and the keys that migration 194
// leaves to the operator above its threshold are notes.
func TestCheck_ForeignKeysOntoTheTables(t *testing.T) {
	ctx := context.Background()
	pool := testdb.SetupTestDB(t)
	// The way back of migration 194, as docs/operations.md has it, and a chunk
	// behind it.
	execAll(t, pool, `ALTER TABLE context_pending_writes
			ADD CONSTRAINT context_pending_writes_api_key_id_fkey FOREIGN KEY (api_key_id) REFERENCES context_api_keys(id) ON DELETE CASCADE,
			ADD CONSTRAINT context_pending_writes_principal_id_fkey FOREIGN KEY (principal_id) REFERENCES context_principals(id)`,
		`WITH p AS (INSERT INTO context_principals (display_name) VALUES ('zz') RETURNING id), k AS (INSERT INTO context_api_keys (key_hash, label, home_scope, principal_id) SELECT 'zz-key', 'zz', 'private', id FROM p RETURNING id)
			INSERT INTO context_pending_writes (api_key_id, scope, op, origin, payload, payload_hash) SELECT id, 'private', 'store', 'mcp', '{}', 'x' FROM k`)
	var copies int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM pg_constraint c JOIN pg_class t ON t.oid = c.conrelid
		WHERE c.contype = 'f' AND t.relnamespace <> 'public'::regnamespace AND c.confrelid = 'public.context_api_keys'::regclass`).Scan(&copies); err != nil {
		t.Fatal(err)
	}
	if copies == 0 {
		t.Fatal("no chunk repeats the key, the test shows nothing about chunks")
	}
	left := map[string]string{
		"constraint:context_pending_writes.context_pending_writes_api_key_id_fkey":   "undeclared_constraint",
		"constraint:context_pending_writes.context_pending_writes_principal_id_fkey": "undeclared_constraint",
	}
	reportHolds(t, pool, "the keys of migration 194", map[string]string{}, left)

	// Another constraint under such a name is a drift like any.
	execAll(t, pool, `CREATE SCHEMA zz_crm`, `CREATE EXTENSION pageinspect`,
		`CREATE TABLE zz_crm.notes (block uuid CONSTRAINT zz_notes_fk REFERENCES public.context_blocks(id))`,
		`CREATE TABLE zz_crm.seen (block uuid CONSTRAINT zz_seen_fk REFERENCES public.context_blocks(id) ON DELETE CASCADE)`,
		`ALTER EXTENSION pageinspect ADD TABLE zz_crm.seen`,
		`ALTER TABLE context_pending_writes DROP CONSTRAINT context_pending_writes_principal_id_fkey`,
		`ALTER TABLE context_pending_writes ADD CONSTRAINT context_pending_writes_principal_id_fkey CHECK (api_key_id IS NOT NULL)`)
	reportHolds(t, pool, "keys of other tables",
		map[string]string{"constraint:context_pending_writes.context_pending_writes_principal_id_fkey": "unknown_object/param"},
		map[string]string{
			"constraint:context_pending_writes.context_pending_writes_api_key_id_fkey": "undeclared_constraint",
			"constraint:zz_crm.notes.zz_notes_fk":                                      "undeclared_constraint",
			"constraint:zz_crm.seen.zz_seen_fk":                                        "undeclared_constraint",
			"extension:pageinspect":                                                    "undeclared_extension",
		})
}

// TestLeftToOperatorIsWhatTheMigrationLeaves: the keys the contract takes as
// migration 194's are the ones a store has that has not run it.
func TestLeftToOperatorIsWhatTheMigrationLeaves(t *testing.T) {
	live, err := Introspect(context.Background(), testdb.SetupTestDBUpTo(t, 193))
	if err != nil {
		t.Fatal(err)
	}
	for key, def := range leftToOperator {
		if live.ConstraintDefs[key] != def {
			t.Errorf("%s before migration 194 is %q, the contract takes %q for it", key, live.ConstraintDefs[key], def)
		}
	}
}

// TestCheck_EventTriggers: an event trigger is a note with what it runs, one of
// an undeclared extension too; those of timescaledb, in every store, are none
// (TestCheck_FreshDB_NoDrift).
func TestCheck_EventTriggers(t *testing.T) {
	ctx := context.Background()
	pool := testdb.SetupTestDB(t)
	var brought int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM pg_event_trigger`).Scan(&brought); err != nil {
		t.Fatal(err)
	}
	if brought == 0 {
		t.Error("timescaledb brings no event trigger here, the fresh store shows nothing about them")
	}
	execAll(t, pool, `CREATE EXTENSION pageinspect`, `CREATE SCHEMA zz_dba`,
		`CREATE FUNCTION zz_dba.on_ddl() RETURNS event_trigger LANGUAGE plpgsql AS $$ BEGIN NULL; END $$`,
		`CREATE EVENT TRIGGER zz_all ON ddl_command_end EXECUTE FUNCTION zz_dba.on_ddl()`,
		`CREATE EVENT TRIGGER zz_off ON ddl_command_start WHEN TAG IN ('CREATE INDEX', 'DROP INDEX') EXECUTE FUNCTION zz_dba.on_ddl()`,
		`ALTER EVENT TRIGGER zz_off DISABLE`,
		`CREATE EVENT TRIGGER zz_ext ON sql_drop EXECUTE FUNCTION zz_dba.on_ddl()`,
		`ALTER EXTENSION pageinspect ADD EVENT TRIGGER zz_ext`)
	report := reportHolds(t, pool, "event triggers", map[string]string{}, map[string]string{
		"event_trigger:zz_all":  "undeclared_event_trigger",
		"event_trigger:zz_off":  "undeclared_event_trigger",
		"event_trigger:zz_ext":  "undeclared_event_trigger",
		"extension:pageinspect": "undeclared_extension",
	})
	for _, n := range report.Notes {
		want, ok := map[string]string{
			"event_trigger:zz_all": "runs zz_dba.on_ddl() on ddl_command_end, in ctx's statements too",
			"event_trigger:zz_off": "runs zz_dba.on_ddl() on ddl_command_start (CREATE INDEX, DROP INDEX), in ctx's statements too; disabled",
			"event_trigger:zz_ext": "runs zz_dba.on_ddl() on sql_drop, in ctx's statements too; of extension pageinspect",
		}[n.Object]
		if ok && n.Detail != want {
			t.Errorf("%s: detail %q, want %q", n.Object, n.Detail, want)
		}
	}
}

// TestCheck_RightsOnTheTables: the rights of another role are a note, those of
// PUBLIC a drift of severity param. A right the owner or the session's own role
// has is neither.
func TestCheck_RightsOnTheTables(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	role := func(name string) string {
		return `DO $$ BEGIN IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = '` + name + `') THEN CREATE ROLE "` + name + `"; END IF; END $$`
	}
	execAll(t, pool, role("zz_reader"), role("PUBLIC"),
		`CREATE TABLE zz_other (id int)`, `GRANT ALL ON zz_other TO PUBLIC, zz_reader`,
		`GRANT SELECT ON ALL TABLES IN SCHEMA public TO zz_reader`,
		`GRANT INSERT, UPDATE ON context_secrets, context_blocks TO "PUBLIC"`,
		`GRANT SELECT (title, content), UPDATE (title) ON context_blocks TO "PUBLIC"`,
		`GRANT SELECT ON context_blocks TO CURRENT_USER`)
	other := map[string]string{"table:zz_other": "unknown_object/param"}
	notes := map[string]string{"grant:zz_reader": "undeclared_grant", `grant:"PUBLIC"`: "undeclared_grant"}
	report := reportHolds(t, pool, "rights of roles", other, notes)
	for _, n := range report.Notes {
		want := map[string]string{
			"grant:zz_reader": fmt.Sprintf("the role has SELECT on every table of ctx (%d)", len(Embedded().Tables)),
			`grant:"PUBLIC"`:  "the role has INSERT, UPDATE on context_blocks, context_secrets; SELECT (title, content), UPDATE (title) on context_blocks",
		}[n.Object]
		if n.Detail != want {
			t.Errorf("%s: detail %q, want %q", n.Object, n.Detail, want)
		}
	}

	execAll(t, pool, `GRANT SELECT ON ALL TABLES IN SCHEMA public TO PUBLIC`, `REVOKE SELECT ON context_secrets FROM PUBLIC`)
	other["grant:PUBLIC"] = "unknown_object/param"
	report = reportHolds(t, pool, "rights of PUBLIC", other, notes)
	if d := findDrift(report.Drifts, "grant:PUBLIC"); d == nil || !strings.HasSuffix(d.Detail, " but context_secrets") {
		t.Errorf("finding %+v, want the one table named that PUBLIC does not read", d)
	}

	// A store whose tables belong to another role than the one ctx connects as.
	execAll(t, pool, role("zz_owner"), `REVOKE ALL ON ALL TABLES IN SCHEMA public FROM PUBLIC, zz_reader, "PUBLIC"`,
		`REVOKE ALL (title, content) ON context_blocks FROM "PUBLIC"`, `DROP TABLE zz_other`,
		`GRANT ALL ON context_secrets TO CURRENT_USER`, `ALTER TABLE context_secrets OWNER TO zz_owner`,
		`GRANT ALL ON context_secrets TO CURRENT_USER`)
	reportHolds(t, pool, "tables of another owner", map[string]string{}, map[string]string{})
}
