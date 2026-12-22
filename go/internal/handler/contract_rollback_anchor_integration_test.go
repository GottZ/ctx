//go:build integration

// Issue #693: the schema contract and the rollback anchor of a confirmed
// re-embed migration, over the operator's own surfaces — the manage actions
// embed-migration-confirm, -rollback and -cleanup, GET /api/contract and
// GET /health — against a real Postgres.
//
//	go test -tags=integration ./internal/handler/ -run TestContractRollbackAnchor -count=1 -v
package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/auth"
	"github.com/GottZ/ctx/internal/events"
	"github.com/GottZ/ctx/internal/schemacontract"
	"github.com/GottZ/ctx/internal/testdb"
)

// anchorObjects are the ten objects a confirm leaves for the rollback, as the
// production switch of 2026-12-17 showed them.
var anchorObjects = []string{
	"index:idx_blocks_stratify_covering_old",
	"index:idx_dream_pending_old",
	"index:idx_embedding_hnsw_old",
	"index:idx_embedding_pending_old",
	"index:idx_embedding_pending_scope_sens_old",
	"index:idx_embedding_pending_sens_old",
	"index:idx_embedding_pending_type_scope_old",
	"index:idx_guard_pending_type_old",
	"table:context_blocks.embed_model_old",
	"table:context_blocks.embedding_old",
}

// contractAnswer is the part of GET /api/contract these tests read.
type contractAnswer struct {
	Status string `json:"status"`
	Drifts []struct {
		Class    string `json:"class"`
		Severity string `json:"severity"`
		Object   string `json:"object"`
		Detail   string `json:"detail"`
	} `json:"drifts"`
	RollbackAnchor *struct {
		MigrationID string   `json:"migration_id"`
		Detail      string   `json:"detail"`
		Objects     []string `json:"objects"`
	} `json:"rollback_anchor"`
}

func (a contractAnswer) driftObjects() []string {
	var out []string
	for _, d := range a.Drifts {
		out = append(out, d.Class+" "+d.Object)
	}
	slices.Sort(out)
	return out
}

// getContract reads GET /api/contract: the stored report (refresh false), or
// a fresh check.
func getContract(t *testing.T, pool *pgxpool.Pool, refresh bool) contractAnswer {
	t.Helper()
	path := "/api/contract"
	if refresh {
		path += "?refresh=1"
	}
	rec := httptest.NewRecorder()
	adminAuthRouter(&auth.AuthResult{IsValid: true, IsAdmin: true}, NewContractHandler(pool)).
		ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET %s = %d: %s", path, rec.Code, rec.Body.String())
	}
	var a contractAnswer
	if err := json.Unmarshal(rec.Body.Bytes(), &a); err != nil {
		t.Fatalf("GET %s: %v\n%s", path, err, rec.Body.String())
	}
	return a
}

// wantAnchor asserts that the contract is ok and names all ten objects as
// migration id's anchor.
func wantAnchor(t *testing.T, step string, a contractAnswer, id string) {
	t.Helper()
	if a.Status != schemacontract.StatusOK || len(a.Drifts) != 0 {
		t.Errorf("%s: contract %s with %q; want ok without a drift", step, a.Status, a.driftObjects())
	}
	if a.RollbackAnchor == nil {
		t.Errorf("%s: the contract names no rollback anchor; want the one of %s", step, id)
		return
	}
	if a.RollbackAnchor.MigrationID != id || !strings.Contains(a.RollbackAnchor.Detail, "rollback anchor of migration "+id) {
		t.Errorf("%s: anchor of %q (%q), want migration %s", step, a.RollbackAnchor.MigrationID, a.RollbackAnchor.Detail, id)
	}
	if got := slices.Sorted(slices.Values(a.RollbackAnchor.Objects)); !slices.Equal(got, anchorObjects) {
		t.Errorf("%s: anchor objects %q, want %q", step, got, anchorObjects)
	}
}

func wantHealthContract(t *testing.T, step string, pool *pgxpool.Pool, contract, status string) {
	t.Helper()
	if h := healthRequest(t, pool); h.SchemaContract != contract || h.Status != status {
		t.Errorf("%s: /health says schema_contract %s, status %s; want %s, %s", step, h.SchemaContract, h.Status, contract, status)
	}
}

// anchorRig is a migration that waits at its green verdict, with the report a
// boot stored before it.
func anchorRig(t *testing.T) (*pgxpool.Pool, *ManageHandler, string) {
	t.Helper()
	t.Setenv(schemacontract.EnvContractMode, "")
	pool := testdb.SetupTestDB(t)
	h := emcHandler(pool)
	emcSeedModels(t, pool)
	emcSeedBackend(t, pool)
	emcNextIndexes(t, pool)
	// The migration arm's own index, which stands while the row waits in
	// verifying (events.migrationPendingIndexDDL).
	execAll(t, pool, `CREATE INDEX idx_embedding_next_pending ON context_blocks (created_at)
		WHERE embedding IS NOT NULL AND embedding_next IS NULL AND NOT is_archived`)
	id := emcSeedVerifying(t, pool)
	if _, err := schemacontract.RunCheckSingleFlight(context.Background(), pool); err != nil {
		t.Fatalf("boot check: %v", err)
	}
	return pool, h, id
}

func execAll(t *testing.T, pool *pgxpool.Pool, stmts ...string) {
	t.Helper()
	for _, sql := range stmts {
		if _, err := pool.Exec(context.Background(), sql); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
}

// TestContractRollbackAnchorIsExpectedUntilTheCleanup: from the confirm to the
// cleanup the ten objects the confirm leaves are named as the migration's
// anchor and are no drift, /health is ok, and both the confirm and the
// cleanup refresh the stored report themselves. An object the confirm did not
// leave stays drift whatever its name, and after the cleanup the anchor's
// names are unknown again.
func TestContractRollbackAnchorIsExpectedUntilTheCleanup(t *testing.T) {
	pool, h, id := anchorRig(t)

	mustSuccess(t, manageAdmin(t, h, map[string]any{"action": "embed-migration-confirm"}))
	// The stored report, with no refresh asked for: the confirm made it.
	wantAnchor(t, "after the confirm", getContract(t, pool, false), id)
	wantHealthContract(t, "after the confirm", pool, "ok", "ok")

	// Names that end in _old and that no confirm left.
	execAll(t, pool,
		`CREATE INDEX idx_embedding_stale_scope_sens_old ON context_blocks (scope) WHERE embedding_old IS NULL`,
		`ALTER TABLE context_blocks ADD COLUMN content_old text`)
	a := getContract(t, pool, true)
	if got, want := a.driftObjects(), []string{
		"unknown_object index:idx_embedding_stale_scope_sens_old",
		"unknown_object table:context_blocks.content_old",
	}; a.Status != schemacontract.StatusDrift || !slices.Equal(got, want) {
		t.Errorf("foreign _old objects: contract %s with %q; want drift with exactly %q", a.Status, got, want)
	}
	if a.RollbackAnchor == nil || len(a.RollbackAnchor.Objects) != len(anchorObjects) {
		t.Errorf("foreign _old objects: anchor %+v, want the ten objects beside the drift", a.RollbackAnchor)
	}
	wantHealthContract(t, "foreign _old objects", pool, "attention", "degraded")
	execAll(t, pool, `DROP INDEX idx_embedding_stale_scope_sens_old`, `ALTER TABLE context_blocks DROP COLUMN content_old`)
	wantAnchor(t, "foreign objects dropped", getContract(t, pool, true), id)

	mustSuccess(t, manageAdmin(t, h, map[string]any{"action": "embed-migration-cleanup"}))
	a = getContract(t, pool, false)
	if a.Status != schemacontract.StatusOK || len(a.Drifts) != 0 || a.RollbackAnchor != nil {
		t.Errorf("after the cleanup: contract %s with %q, anchor %+v; want ok, no drift, no anchor", a.Status, a.driftObjects(), a.RollbackAnchor)
	}
	wantHealthContract(t, "after the cleanup", pool, "ok", "ok")

	// The anchor's own names are foreign once it is cleaned up.
	execAll(t, pool,
		`CREATE INDEX idx_embedding_pending_old ON context_blocks (created_at) WHERE embedding IS NULL AND NOT is_archived`,
		`ALTER TABLE context_blocks ADD COLUMN embed_model_old text`)
	a = getContract(t, pool, true)
	if got, want := a.driftObjects(), []string{
		"unknown_object index:idx_embedding_pending_old",
		"unknown_object table:context_blocks.embed_model_old",
	}; !slices.Equal(got, want) || a.RollbackAnchor != nil {
		t.Errorf("the anchor's names after the cleanup: %q, anchor %+v; want %q and no anchor", got, a.RollbackAnchor, want)
	}
}

// TestContractRollbackAnchorRollback: the rollback refreshes the stored
// report too, and with the _old names back on the serving objects no anchor
// is expected or missed. (The _next twins the rollback puts back are objects
// the contract does not know, as before the confirm.)
func TestContractRollbackAnchorRollback(t *testing.T) {
	pool, h, _ := anchorRig(t)
	mustSuccess(t, manageAdmin(t, h, map[string]any{"action": "embed-migration-confirm"}))
	before := schemacontract.CheckRunCountForTest()
	mustSuccess(t, manageAdmin(t, h, map[string]any{"action": "embed-migration-rollback", "data": map[string]any{"reason": "issue 693"}}))
	if got := schemacontract.CheckRunCountForTest() - before; got != 1 {
		t.Errorf("the rollback ran %d checks, want 1", got)
	}
	a := getContract(t, pool, false)
	if a.RollbackAnchor != nil {
		t.Errorf("after the rollback the contract names an anchor: %+v", a.RollbackAnchor)
	}
	for _, d := range a.Drifts {
		if d.Class != string(schemacontract.ClassUnknownObject) || !strings.Contains(d.Object, "_next") {
			t.Errorf("after the rollback: drift %+v, want only the _next twins", d)
		}
	}
}

// TestContractRollbackAnchorBroken: an object of the anchor that is gone, or
// is another one, before the cleanup is a finding of its own class — the way
// back is lost or changed — and /health says so. The finding names what
// builds an index again. When the whole anchor is gone, the cleanup records
// that and ends the finding.
func TestContractRollbackAnchorBroken(t *testing.T) {
	pool, h, id := anchorRig(t)
	mustSuccess(t, manageAdmin(t, h, map[string]any{"action": "embed-migration-confirm"}))

	// wantFindings asserts exactly these findings of the anchor's class,
	// each param and naming the migration.
	wantFindings := func(step string, a contractAnswer, objects ...string) {
		t.Helper()
		var want []string
		for _, o := range objects {
			want = append(want, "rollback_anchor "+o)
		}
		if got := a.driftObjects(); a.Status != schemacontract.StatusDrift || !slices.Equal(got, want) {
			t.Errorf("%s: contract %s with %q, want drift with exactly %q", step, a.Status, got, want)
		}
		for _, d := range a.Drifts {
			if d.Severity != string(schemacontract.SeverityParam) || !strings.Contains(d.Detail, id) {
				t.Errorf("%s: %+v, want severity param and migration %s in the detail", step, d, id)
			}
		}
	}

	// An index of the anchor is gone: the HNSW twin the rollback refuses
	// without, and one a rollback skips.
	execAll(t, pool, `DROP INDEX idx_embedding_hnsw_old`, `DROP INDEX idx_guard_pending_type_old`)
	a := getContract(t, pool, true)
	wantFindings("two indexes dropped", a, "index:idx_embedding_hnsw_old", "index:idx_guard_pending_type_old")
	if a.RollbackAnchor == nil || len(a.RollbackAnchor.Objects) != len(anchorObjects)-2 {
		t.Errorf("two indexes dropped: anchor %+v, want the eight objects left", a.RollbackAnchor)
	}
	wantHealthContract(t, "two indexes dropped", pool, "attention", "degraded")

	// The statement of the finding brings each back.
	for _, d := range a.Drifts {
		_, stmt, ok := strings.Cut(d.Detail, "Build it again: ")
		if !ok {
			t.Fatalf("finding without its build: %+v", d)
		}
		stmt, _, _ = strings.Cut(stmt, "; or ")
		execAll(t, pool, stmt)
	}
	wantAnchor(t, "indexes built again", getContract(t, pool, true), id)

	// Another index under an anchor's name.
	execAll(t, pool, `DROP INDEX idx_dream_pending_old`, `CREATE INDEX idx_dream_pending_old ON context_blocks (title)`)
	wantFindings("another index under the name", getContract(t, pool, true), "index:idx_dream_pending_old")

	// The whole anchor gone by hand, the state an older release's cleanup
	// leaves too: the columns, and not once more every index that went with
	// them.
	execAll(t, pool, `DROP INDEX idx_dream_pending_old`,
		`ALTER TABLE context_blocks DROP COLUMN embedding_old`)
	wantFindings("the vector column dropped", getContract(t, pool, true), "table:context_blocks.embedding_old")
	if rec := manageAdmin(t, h, map[string]any{"action": "embed-migration-cleanup"}); rec.Code != http.StatusBadRequest ||
		!strings.Contains(rec.Body.String(), "_old resources missing") {
		t.Errorf("cleanup of a partial anchor: %d %s; want the refusal", rec.Code, rec.Body.String())
	}
	execAll(t, pool, `ALTER TABLE context_blocks DROP COLUMN embed_model_old`)
	wantFindings("both columns dropped", getContract(t, pool, true),
		"table:context_blocks.embed_model_old", "table:context_blocks.embedding_old")

	mustSuccess(t, manageAdmin(t, h, map[string]any{"action": "embed-migration-cleanup"}))
	a = getContract(t, pool, false)
	if a.Status != schemacontract.StatusOK || a.RollbackAnchor != nil {
		t.Errorf("after the cleanup of a lost anchor: contract %s with %q, anchor %+v; want ok and no anchor", a.Status, a.driftObjects(), a.RollbackAnchor)
	}
	// Once more there is nothing to clean up.
	if rec := manageAdmin(t, h, map[string]any{"action": "embed-migration-cleanup"}); rec.Code != http.StatusBadRequest {
		t.Errorf("second cleanup: %d %s; want the refusal", rec.Code, rec.Body.String())
	}
}

// TestContractRollbackAnchorIsWhatTheConfirmLeft: an optional index that did
// not exist before the confirm left nothing (migration 182 builds its index
// inline below a row threshold only). It is not missed, and an index someone
// else put under its _old name is not taken for it, although its definition is
// the one the confirm would have left.
func TestContractRollbackAnchorIsWhatTheConfirmLeft(t *testing.T) {
	pool, h, id := anchorRig(t)
	execAll(t, pool, `DROP INDEX idx_guard_pending_type`)
	mustSuccess(t, manageAdmin(t, h, map[string]any{"action": "embed-migration-confirm"}))

	a := getContract(t, pool, false)
	if a.Status != schemacontract.StatusOK || a.RollbackAnchor == nil || a.RollbackAnchor.MigrationID != id ||
		len(a.RollbackAnchor.Objects) != len(anchorObjects)-1 || slices.Contains(a.RollbackAnchor.Objects, "index:idx_guard_pending_type_old") {
		t.Errorf("without idx_guard_pending_type before the confirm: contract %s with %q, anchor %+v; want ok and the other nine objects",
			a.Status, a.driftObjects(), a.RollbackAnchor)
	}

	execAll(t, pool, `CREATE INDEX idx_guard_pending_type_old ON context_blocks (type_name, timezone('UTC', created_at))
		WHERE NOT is_archived AND (metadata->>'guard_checked_at') IS NULL AND embedding_old IS NOT NULL
		  AND NOT embedding_stale AND category <> 'index' AND lifecycle_state = 'knowledge'`)
	if a := getContract(t, pool, true); !slices.Equal(a.driftObjects(), []string{"unknown_object index:idx_guard_pending_type_old"}) {
		t.Errorf("a foreign index under a name the confirm did not leave: %q, want exactly it as unknown", a.driftObjects())
	}
}

// TestContractRollbackAnchorOfAnOlderConfirm: a migration confirmed by a
// release before issue #693 has no record of what its confirm left. While
// embedding_old stands its anchor is read from the catalog — the declared
// indexes of the serving columns, on the _old ones —, and after that
// release's cleanup nothing is expected or missed.
func TestContractRollbackAnchorOfAnOlderConfirm(t *testing.T) {
	pool, h, id := anchorRig(t)
	mustSuccess(t, manageAdmin(t, h, map[string]any{"action": "embed-migration-confirm"}))
	execAll(t, pool, `UPDATE context_embed_migrations SET verify_report = verify_report - 'rollback_anchor'`)

	wantAnchor(t, "no record", getContract(t, pool, true), id)

	execAll(t, pool, `CREATE INDEX idx_blocks_scope_updated_old ON context_blocks (scope) WHERE embedding_old IS NULL`)
	if a := getContract(t, pool, true); !slices.Equal(a.driftObjects(), []string{"unknown_object index:idx_blocks_scope_updated_old"}) {
		t.Errorf("a foreign index without a record: %q, want exactly it as unknown", a.driftObjects())
	}
	execAll(t, pool, `DROP INDEX idx_blocks_scope_updated_old`)

	mustSuccess(t, manageAdmin(t, h, map[string]any{"action": "embed-migration-cleanup"}))
	if a := getContract(t, pool, false); a.Status != schemacontract.StatusOK || a.RollbackAnchor != nil {
		t.Errorf("after the cleanup: contract %s with %q, anchor %+v; want ok and no anchor", a.Status, a.driftObjects(), a.RollbackAnchor)
	}

	// This release's cleanup ends the reading of the catalog: a column of the
	// name is a foreign one now.
	execAll(t, pool, `ALTER TABLE context_blocks ADD COLUMN embedding_old vector(1024)`, `ALTER TABLE context_blocks ALTER COLUMN embedding_old SET STORAGE EXTERNAL`)
	if a := getContract(t, pool, true); !slices.Equal(a.driftObjects(), []string{"unknown_object table:context_blocks.embedding_old"}) || a.RollbackAnchor != nil {
		t.Errorf("embedding_old after the cleanup: %q, anchor %+v; want exactly it as unknown and no anchor", a.driftObjects(), a.RollbackAnchor)
	}
}

// TestContractRollbackAnchorOfAnOlderConfirmLost: without a record a lost
// column is a finding too, and once the rest is dropped the cleanup ends it.
func TestContractRollbackAnchorOfAnOlderConfirmLost(t *testing.T) {
	pool, h, _ := anchorRig(t)
	mustSuccess(t, manageAdmin(t, h, map[string]any{"action": "embed-migration-confirm"}))
	execAll(t, pool, `UPDATE context_embed_migrations SET verify_report = verify_report - 'rollback_anchor'`,
		`ALTER TABLE context_blocks DROP COLUMN embed_model_old`)
	if a := getContract(t, pool, true); !slices.Equal(a.driftObjects(), []string{"rollback_anchor table:context_blocks.embed_model_old"}) {
		t.Errorf("a column gone without a record: %q, want exactly its finding", a.driftObjects())
	}
	execAll(t, pool, `ALTER TABLE context_blocks DROP COLUMN embedding_old`)
	mustSuccess(t, manageAdmin(t, h, map[string]any{"action": "embed-migration-cleanup"}))
	if a := getContract(t, pool, false); a.Status != schemacontract.StatusOK || a.RollbackAnchor != nil {
		t.Errorf("after the cleanup: contract %s with %q, anchor %+v; want ok and no anchor", a.Status, a.driftObjects(), a.RollbackAnchor)
	}
}

// onStatement is a pgx tracer that runs do once, before the first statement
// whose text holds needle is sent; with fail that statement then fails.
type onStatement struct {
	needle string
	once   sync.Once
	do     func()
	fail   bool
}

func (o *onStatement) TraceQueryStart(ctx context.Context, _ *pgx.Conn, d pgx.TraceQueryStartData) context.Context {
	if strings.Contains(d.SQL, o.needle) {
		o.once.Do(func() {
			o.do()
			if o.fail {
				gone, cancel := context.WithCancel(ctx)
				cancel()
				ctx = gone
			}
		})
	}
	return ctx
}

func (o *onStatement) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

// poolOnStatement is another pool on pool's database, with tracer.
func poolOnStatement(t *testing.T, pool *pgxpool.Pool, tracer *onStatement) *pgxpool.Pool {
	t.Helper()
	cfg := pool.Config()
	cfg.ConnConfig.Tracer = tracer
	p, err := pgxpool.NewWithConfig(context.Background(), cfg)
	if err != nil {
		t.Fatalf("traced pool: %v", err)
	}
	t.Cleanup(p.Close)
	return p
}

// TestContractRollbackAnchorStepDuringACheck: a step that commits while
// another ctxd checks the contract — it has read the tables and the indexes,
// not yet everything — leaves that instance no report of two states: neither
// "the way back is gone" after a confirm nor ten unknown objects after a
// cleanup. Nor an unchecked one when the statement beside the step fails, as
// one does that deparses an index the step has dropped.
func TestContractRollbackAnchorStepDuringACheck(t *testing.T) {
	t.Run("the statement goes on", func(t *testing.T) { stepDuringACheck(t, false) })
	t.Run("the statement fails", func(t *testing.T) { stepDuringACheck(t, true) })
}

func stepDuringACheck(t *testing.T, fail bool) {
	t.Helper()
	pool, h, id := anchorRig(t)
	for _, step := range []string{"embed-migration-confirm", "embed-migration-cleanup"} {
		ran := false
		other := poolOnStatement(t, pool, &onStatement{needle: "FROM pg_policy", fail: fail, do: func() {
			ran = true
			mustSuccess(t, manageAdmin(t, h, map[string]any{"action": step}))
		}})
		// Check, not RunCheckSingleFlight: the flight is per process, and this
		// is the other one.
		report, err := schemacontract.Check(context.Background(), other)
		if err != nil || !ran {
			t.Fatalf("%s during the check: ran=%v err=%v", step, ran, err)
		}
		if report.Status != schemacontract.StatusOK {
			t.Errorf("%s during the check: contract %s with %+v, want ok", step, report.Status, report.Drifts)
		}
		if step == "embed-migration-confirm" && (report.RollbackAnchor == nil || report.RollbackAnchor.MigrationID != id) {
			t.Errorf("%s during the check: anchor %+v, want migration %s", step, report.RollbackAnchor, id)
		}
	}
}

// TestContractRollbackAnchorStepBesideACheck: a check of the same process that
// has read the schema and has not ended when the cleanup commits is not the
// cleanup's fresh check: the report stored in the end is of one that began
// after the commit.
func TestContractRollbackAnchorStepBesideACheck(t *testing.T) {
	pool, h, id := anchorRig(t)
	mustSuccess(t, manageAdmin(t, h, map[string]any{"action": "embed-migration-confirm"}))

	entered, release := make(chan struct{}), make(chan struct{})
	slow := poolOnStatement(t, pool, &onStatement{needle: "FROM _migrations", do: func() { close(entered); <-release }})
	recheck, cleanup := make(chan error, 1), make(chan error, 1)
	go func() {
		_, err := schemacontract.RunCheckSingleFlight(context.Background(), slow)
		recheck <- err
	}()
	select {
	case <-entered:
	case err := <-recheck:
		t.Fatalf("the check ended before it was held: %v", err)
	}
	go func() { cleanup <- events.CleanupEmbedMigration(context.Background(), pool, id) }()
	// The cleanup has committed once the column is gone; then it stands at the
	// check that is held.
	stands := true
	for deadline := time.Now().Add(30 * time.Second); stands && time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if err := pool.QueryRow(context.Background(), `SELECT EXISTS (SELECT 1 FROM pg_attribute
			WHERE attrelid = 'context_blocks'::regclass AND attname = 'embedding_old')`).Scan(&stands); err != nil {
			break
		}
	}
	time.Sleep(300 * time.Millisecond)
	close(release)
	if err := <-recheck; err != nil {
		t.Errorf("the held check: %v", err)
	}
	if err := <-cleanup; err != nil || stands {
		t.Fatalf("the cleanup beside the check: %v (embedding_old stands: %v)", err, stands)
	}
	if a := getContract(t, pool, false); a.Status != schemacontract.StatusOK || a.RollbackAnchor != nil {
		t.Errorf("stored after the cleanup: %s with %q, anchor %+v; want ok and no anchor", a.Status, a.driftObjects(), a.RollbackAnchor)
	}
}

// TestContractRollbackAnchorCallerGone: the caller of a cleanup that goes away
// once it has committed does not take the fresh check with it.
func TestContractRollbackAnchorCallerGone(t *testing.T) {
	pool, h, id := anchorRig(t)
	mustSuccess(t, manageAdmin(t, h, map[string]any{"action": "embed-migration-confirm"}))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	gone := poolOnStatement(t, pool, &onStatement{needle: "FROM pg_extension", do: cancel})
	if err := events.CleanupEmbedMigration(ctx, gone, id); err != nil {
		t.Fatalf("cleanup: %v", err)
	}
	if ctx.Err() == nil {
		t.Fatal("the caller did not go away at the check: not the case under test")
	}
	if a := getContract(t, pool, false); a.Status != schemacontract.StatusOK || a.RollbackAnchor != nil {
		t.Errorf("stored after the cleanup: %s with %q, anchor %+v; want ok and no anchor", a.Status, a.driftObjects(), a.RollbackAnchor)
	}
}
