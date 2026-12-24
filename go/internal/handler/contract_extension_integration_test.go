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
