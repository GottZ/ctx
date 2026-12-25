//go:build integration

package schemacontract

import (
	"context"
	"maps"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/testdb"
)

// reportHolds runs one check and wants exactly these drifts (object to
// "class/severity") and these notes (object to class), and nothing else.
func reportHolds(t *testing.T, pool *pgxpool.Pool, what string, wantDrifts, wantNotes map[string]string) Report {
	t.Helper()
	report, err := Check(context.Background(), pool)
	if err != nil {
		t.Fatalf("%s: Check: %v", what, err)
	}
	drifts, notes := map[string]string{}, map[string]string{}
	for _, d := range report.Drifts {
		drifts[d.Object] = string(d.Class) + "/" + string(d.Severity)
	}
	for _, n := range report.Notes {
		notes[n.Object] = string(n.Class)
	}
	if !maps.Equal(drifts, wantDrifts) || len(report.Drifts) != len(wantDrifts) {
		t.Errorf("%s: drifts %+v, want %v", what, report.Drifts, wantDrifts)
	}
	if !maps.Equal(notes, wantNotes) || len(report.Notes) != len(wantNotes) {
		t.Errorf("%s: notes %+v, want %v", what, report.Notes, wantNotes)
	}
	if want := map[bool]string{true: StatusOK, false: StatusDrift}[len(wantDrifts) == 0]; report.Status != want {
		t.Errorf("%s: status %s, want %s", what, report.Status, want)
	}
	return report
}

func execAll(t *testing.T, pool *pgxpool.Pool, stmts ...string) {
	t.Helper()
	for _, s := range stmts {
		if _, err := pool.Exec(context.Background(), s); err != nil {
			t.Fatalf("%s: %v", s, err)
		}
	}
}

// TestCheck_WhatAnExtensionBringsIsNoDrift: what an extension creates in public
// belongs to it, and so does what stands on one of its relations: the index of
// its table, the rule of its view, a trigger, a policy, a hypertable. PostgreSQL
// makes none of those a member of the extension itself.
func TestCheck_WhatAnExtensionBringsIsNoDrift(t *testing.T) {
	ctx := context.Background()
	pool := testdb.SetupTestDB(t)
	none := map[string]string{}

	execAll(t, pool, `CREATE EXTENSION pageinspect`,
		`CREATE TABLE zz_ref (id int PRIMARY KEY, at timestamptz NOT NULL DEFAULT now(), CONSTRAINT zz_pos CHECK (id > 0))`,
		`CREATE INDEX zz_ref_at ON zz_ref (at)`,
		`CREATE TRIGGER zz_ref_trg AFTER INSERT ON zz_ref FOR EACH ROW EXECUTE FUNCTION notify_block_write()`,
		`CREATE POLICY zz_ref_pol ON zz_ref USING (true)`,
		`GRANT SELECT ON zz_ref TO PUBLIC`,
		`CREATE VIEW zz_view AS SELECT id FROM zz_ref`,
		`CREATE RULE zz_view_ins AS ON INSERT TO zz_view DO INSTEAD NOTHING`,
		`CREATE TABLE zz_hyper (at timestamptz NOT NULL)`,
		`SELECT create_hypertable('zz_hyper', 'at')`,
		`CREATE MATERIALIZED VIEW zz_mat AS SELECT 1 AS id`,
		`CREATE INDEX zz_mat_id ON zz_mat (id)`)
	handMade := map[string]string{
		"table:zz_ref":              "unknown_object/param",
		"table:zz_hyper":            "definition_drift/param", // the second finding of that name, unknown_object, comes later
		"index:zz_ref_pkey":         "unknown_object/param",
		"index:zz_ref_at":           "unknown_object/param",
		"index:zz_hyper_at_idx":     "unknown_object/param",
		"index:zz_mat_id":           "unknown_object/param",
		"trigger:zz_ref.zz_ref_trg": "unknown_active_object/breaking",
		"policy:zz_ref.zz_ref_pol":  "unknown_active_object/breaking",
		"rule:zz_view.zz_view_ins":  "unknown_active_object/breaking",
	}
	report, err := Check(ctx, pool)
	if err != nil {
		t.Fatal(err)
	}
	for object := range handMade {
		if findDrift(report.Drifts, object) == nil {
			t.Errorf("made by hand, %s is not named: %+v", object, report.Drifts)
		}
	}

	execAll(t, pool, `ALTER EXTENSION pageinspect ADD VIEW zz_view`, `ALTER EXTENSION pageinspect ADD TABLE zz_ref`,
		`ALTER EXTENSION pageinspect ADD TABLE zz_hyper`, `ALTER EXTENSION pageinspect ADD MATERIALIZED VIEW zz_mat`)
	reportHolds(t, pool, "as members", none, map[string]string{"extension:pageinspect": "undeclared_extension"})

	// PostGIS, where the image has it: three rules on a view and the key of a
	// table, all in public.
	var postgis bool
	if err := pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_available_extensions WHERE name = 'postgis')`).Scan(&postgis); err != nil {
		t.Fatal(err)
	}
	if postgis {
		execAll(t, pool, `DROP EXTENSION pageinspect CASCADE`, `CREATE EXTENSION postgis SCHEMA public`)
		reportHolds(t, pool, "postgis in public", none, map[string]string{"extension:postgis": "undeclared_extension"})
	}
}

// TestCheck_AnExtensionHidesNothingOnATableOfCtx: whoever created it, what stands
// on a table of ctx is named, also when the extension has made the table itself
// its own.
func TestCheck_AnExtensionHidesNothingOnATableOfCtx(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	execAll(t, pool, `CREATE EXTENSION pageinspect`,
		`CREATE FUNCTION zz_fn() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RETURN NULL; END $$`,
		`ALTER EXTENSION pageinspect ADD FUNCTION zz_fn()`,
		`CREATE TRIGGER zz_trg BEFORE INSERT ON context_blocks FOR EACH ROW EXECUTE FUNCTION zz_fn()`,
		`ALTER TRIGGER zz_trg ON context_blocks DEPENDS ON EXTENSION pageinspect`,
		`CREATE RULE zz_rule AS ON DELETE TO context_blocks DO ALSO NOTHING`,
		`CREATE POLICY zz_pol ON context_blocks USING (true)`,
		`CREATE INDEX zz_idx ON context_blocks (title)`,
		`ALTER INDEX zz_idx DEPENDS ON EXTENSION pageinspect`)
	named := map[string]string{
		"trigger:context_blocks.zz_trg": "unknown_active_object/breaking",
		"rule:context_blocks.zz_rule":   "unknown_active_object/breaking",
		"policy:context_blocks.zz_pol":  "unknown_active_object/breaking",
		"index:zz_idx":                  "unknown_object/param",
	}
	note := map[string]string{"extension:pageinspect": "undeclared_extension"}
	reportHolds(t, pool, "on a table of ctx", named, note)

	// context_pending_writes is a hypertable of ctx; the last two are tables of
	// the extension whose rows a read of context_sources returns, one of them
	// through two tables of another schema, whose rows it returns as well.
	execAll(t, pool, `ALTER EXTENSION pageinspect ADD TABLE context_blocks`, `ALTER EXTENSION pageinspect ADD TABLE context_pending_writes`,
		`CREATE TABLE zz_kid (PRIMARY KEY (id)) INHERITS (context_sources)`, `ALTER EXTENSION pageinspect ADD TABLE zz_kid`,
		`CREATE SCHEMA zz`, `CREATE TABLE zz.kid () INHERITS (context_sources)`, `CREATE TABLE zz.grandkid () INHERITS (zz.kid)`,
		`CREATE TABLE zz_great_grandkid () INHERITS (zz.grandkid)`, `ALTER EXTENSION pageinspect ADD TABLE zz_great_grandkid`)
	named["table:context_blocks"] = "missing_object/breaking"
	named["table:context_pending_writes"] = "missing_object/breaking"
	named["table:zz_kid"] = "unknown_object/param"
	named["table:zz_great_grandkid"] = "unknown_object/param"
	named["table:zz.kid"] = "unknown_object/param"
	named["table:zz.grandkid"] = "unknown_object/param"
	named["index:zz_kid_pkey"] = "unknown_object/param"
	report := reportHolds(t, pool, "on a table of ctx that is a member", named, note)
	if d := findDrift(report.Drifts, "table:context_blocks"); d == nil ||
		!strings.HasPrefix(d.Detail, "the table belongs to extension pageinspect: ") ||
		!strings.Contains(d.Detail, "ALTER EXTENSION pageinspect DROP TABLE public.context_blocks; ") {
		t.Errorf("finding %+v, want the extension named that holds the table, and the way back", d)
	}
}

// TestCheck_AnOIDOfAnotherCatalogIsNoMember: an OID is unique within one catalog
// only, so the member of an extension that a pg_depend row names is told by its
// catalog too. Without that, a table or a function whose OID a member of another
// catalog happens to have goes unnamed.
func TestCheck_AnOIDOfAnotherCatalogIsNoMember(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	execAll(t, pool, `CREATE EXTENSION pageinspect`,
		`CREATE TABLE zz_tab (id int)`, `CREATE INDEX zz_tab_id ON zz_tab (id)`,
		`CREATE FUNCTION zz_fn() RETURNS int LANGUAGE sql AS 'SELECT 1'`,
		`INSERT INTO pg_depend (classid, objid, objsubid, refclassid, refobjid, refobjsubid, deptype)
			SELECT c.classid, c.objid, 0, 'pg_extension'::regclass, e.oid, 0, 'e'
			  FROM pg_extension e, (VALUES ('pg_type'::regclass, 'zz_tab'::regclass::oid), ('pg_type'::regclass, 'zz_fn'::regproc::oid)) c (classid, objid)
			 WHERE e.extname = 'pageinspect'`)
	reportHolds(t, pool, "OIDs of another catalog", map[string]string{
		"table:zz_tab": "unknown_object/param", "index:zz_tab_id": "unknown_object/param", "function:zz_fn()": "unknown_active_object/breaking",
	}, map[string]string{"extension:pageinspect": "undeclared_extension"})
}
