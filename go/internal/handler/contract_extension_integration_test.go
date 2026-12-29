//go:build integration

package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/auth"
	"github.com/GottZ/ctx/internal/schemacontract"
	"github.com/GottZ/ctx/internal/testdb"
)

// contractNoteRow is one note as both surfaces answer it.
type contractNoteRow struct {
	Class  string `json:"class"`
	Object string `json:"object"`
	Detail string `json:"detail"`
}

// contractSurfaces runs one check and reads what the operator's surfaces say
// about it: GET /api/contract, the db section of /api/status, and /health.
func contractSurfaces(t *testing.T, pool *pgxpool.Pool) (contract, status struct {
	Status string
	Drifts int
	Notes  []contractNoteRow
}, health healthProbeBody) {
	t.Helper()
	rec := httptest.NewRecorder()
	adminAuthRouter(&auth.AuthResult{IsValid: true, IsAdmin: true}, NewContractHandler(pool)).
		ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/contract?refresh=1", nil))
	var body struct {
		Status string            `json:"status"`
		Drifts []json.RawMessage `json:"drifts"`
		Notes  []contractNoteRow `json:"notes"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || rec.Code != http.StatusOK {
		t.Fatalf("GET /api/contract = %d, %v: %s", rec.Code, err, rec.Body.String())
	}
	contract.Status, contract.Drifts, contract.Notes = body.Status, len(body.Drifts), body.Notes

	raw, err := json.Marshal(buildDBStatus(context.Background(), pool))
	if err != nil {
		t.Fatal(err)
	}
	var db struct {
		Contract string            `json:"contract"`
		Drifts   int               `json:"contract_drifts"`
		Notes    []contractNoteRow `json:"contract_notes"`
	}
	if err := json.Unmarshal(raw, &db); err != nil {
		t.Fatal(err)
	}
	status.Status, status.Drifts, status.Notes = db.Contract, db.Drifts, db.Notes
	return contract, status, healthRequest(t, pool)
}

// TestContractNamesAnUndeclaredExtension: an extension the manifest does not
// declare is named with its version on both operator surfaces, and it changes
// no verdict: /health stays ok, since operators install extensions of their
// own on purpose.
func TestContractNamesAnUndeclaredExtension(t *testing.T) {
	t.Setenv(schemacontract.EnvContractMode, "")
	ctx := context.Background()
	pool := testdb.SetupTestDB(t)

	contract, status, health := contractSurfaces(t, pool)
	if contract.Status != "ok" || len(contract.Notes) != 0 || len(status.Notes) != 0 || health.Status != "ok" {
		t.Fatalf("before: contract %+v, status %+v, health %+v; want ok without a note", contract, status, health)
	}

	if _, err := pool.Exec(ctx, `CREATE EXTENSION pageinspect VERSION '1.12'`); err != nil {
		t.Fatal(err)
	}
	for _, version := range []string{"1.12", "1.13"} {
		if _, err := pool.Exec(ctx, `ALTER EXTENSION pageinspect UPDATE TO '`+version+`'`); err != nil {
			t.Fatal(err)
		}
		contract, status, health = contractSurfaces(t, pool)
		want := []contractNoteRow{{
			Class: "undeclared_extension", Object: "extension:pageinspect",
			Detail: "version " + version + " installed, not declared by ctx",
		}}
		if !slices.Equal(contract.Notes, want) {
			t.Errorf("/api/contract notes = %+v, want %+v", contract.Notes, want)
		}
		if !slices.Equal(status.Notes, want) {
			t.Errorf("/api/status contract_notes = %+v, want %+v", status.Notes, want)
		}
		if contract.Status != "ok" || contract.Drifts != 0 || status.Status != "ok" || status.Drifts != 0 {
			t.Errorf("contract %s with %d drifts, status %s with %d; want ok with none", contract.Status, contract.Drifts, status.Status, status.Drifts)
		}
		if health.SchemaContract != "ok" || health.Status != "ok" {
			t.Errorf("health %+v, want ok", health)
		}
	}
}

// TestContractNamesWhatActsBesideTheTables: an event trigger and the rights of a
// role are notes on both surfaces and leave /health ok; a constraint on a table
// of ctx and the rights of PUBLIC are drifts of severity param, and /health says
// so.
func TestContractNamesWhatActsBesideTheTables(t *testing.T) {
	t.Setenv(schemacontract.EnvContractMode, "")
	ctx := context.Background()
	pool := testdb.SetupTestDB(t)
	exec := func(stmts ...string) {
		t.Helper()
		for _, s := range stmts {
			if _, err := pool.Exec(ctx, s); err != nil {
				t.Fatalf("%s: %v", s, err)
			}
		}
	}
	exec(`DO $$ BEGIN IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'contract_dashboard') THEN CREATE ROLE contract_dashboard; END IF; END $$`,
		`GRANT SELECT ON context_blocks TO contract_dashboard`,
		`CREATE SCHEMA dba`,
		`CREATE FUNCTION dba.on_ddl() RETURNS event_trigger LANGUAGE plpgsql AS $$ BEGIN NULL; END $$`,
		`CREATE EVENT TRIGGER log_ddl ON ddl_command_end EXECUTE FUNCTION dba.on_ddl()`)
	want := []contractNoteRow{
		{Class: "undeclared_event_trigger", Object: "event_trigger:log_ddl", Detail: "runs dba.on_ddl() on ddl_command_end, in ctx's statements too"},
		{Class: "undeclared_grant", Object: "grant:contract_dashboard", Detail: "the role has SELECT on context_blocks"},
	}
	contract, status, health := contractSurfaces(t, pool)
	if !slices.Equal(contract.Notes, want) || !slices.Equal(status.Notes, want) {
		t.Errorf("notes of /api/contract %+v, of /api/status %+v, want %+v", contract.Notes, status.Notes, want)
	}
	if contract.Status != "ok" || contract.Drifts != 0 || health.SchemaContract != "ok" || health.Status != "ok" {
		t.Errorf("contract %s with %d drifts, health %+v; want ok", contract.Status, contract.Drifts, health)
	}

	exec(`ALTER TABLE context_blocks ADD CONSTRAINT short_titles CHECK (length(title) < 20)`, `GRANT SELECT ON context_secrets TO PUBLIC`)
	contract, status, health = contractSurfaces(t, pool)
	if contract.Status != "drift" || contract.Drifts != 2 || status.Drifts != 2 || health.SchemaContract != "attention" || health.Status != "degraded" {
		t.Errorf("contract %s with %d drifts, status with %d, health %+v; want the constraint and the grant as drifts, and degraded",
			contract.Status, contract.Drifts, status.Drifts, health)
	}
}
