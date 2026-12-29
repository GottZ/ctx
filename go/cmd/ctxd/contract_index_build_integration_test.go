//go:build integration

package main

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/schemacontract"
	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

// Issue #753 at the boot: an index of the manifest with indisvalid false
// stops a boot in mode enforce when it is the leftover of an aborted
// CREATE INDEX CONCURRENTLY, and does not stop it while the build runs.

// The index of migration 195 and the build of its runbook.
const (
	bootIndex753 = "idx_blocks_scope_updated"
	bootCIC753   = `CREATE INDEX CONCURRENTLY idx_blocks_scope_updated ON context_blocks (scope, updated_at DESC, id DESC) WHERE NOT is_archived`
)

// buildBehindSnapshot drops the index of 195 and starts the runbook's build
// behind a transaction holding an older snapshot: the build builds the index
// (indisready) and waits for that snapshot with indisvalid false. It returns
// the builder's pid, the build's outcome and the func that ends the snapshot.
func buildBehindSnapshot(t *testing.T, pool *pgxpool.Pool) (int, <-chan error, func()) {
	t.Helper()
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `DROP INDEX `+bootIndex753); err != nil {
		t.Fatalf("drop %s: %v", bootIndex753, err)
	}
	holder, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}
	if _, err := holder.Exec(ctx, `BEGIN ISOLATION LEVEL REPEATABLE READ; SELECT count(*) FROM _migrations`); err != nil {
		holder.Release()
		t.Fatalf("snapshot holder: %v", err)
	}
	ended := false
	release := func() {
		if !ended {
			ended = true
			_, _ = holder.Exec(ctx, `ROLLBACK`)
			holder.Release()
		}
	}
	t.Cleanup(release)

	outcome := make(chan error, 1)
	go func() {
		_, err := pool.Exec(ctx, bootCIC753)
		outcome <- err
	}()
	deadline := time.Now().Add(30 * time.Second)
	for {
		var pid int
		err := pool.QueryRow(ctx, `
SELECT p.pid FROM pg_stat_progress_create_index p JOIN pg_class c ON c.oid = p.index_relid
 WHERE c.relname = $1 AND p.phase = 'waiting for old snapshots'`, bootIndex753).Scan(&pid)
		if err == nil {
			return pid, outcome, release
		}
		if time.Now().After(deadline) {
			t.Fatalf("the build of %s did not reach its wait for old snapshots: %v", bootIndex753, err)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// TestSchemaContractBoot_Enforce_ExitsOnAnAbortedIndexBuild: the runbook's
// build cancelled leaves the index of 195 INVALID with its exact definition.
// Before #753 the contract read it as present and an enforce boot started on
// it; it is breaking now, as the missing index is.
func TestSchemaContractBoot_Enforce_ExitsOnAnAbortedIndexBuild(t *testing.T) {
	pool, dsn := testdb.SetupTestDBWithDSN(t)
	pid, outcome, release := buildBehindSnapshot(t, pool)
	if _, err := pool.Exec(context.Background(), `SELECT pg_cancel_backend($1)`, pid); err != nil {
		t.Fatalf("cancel the build: %v", err)
	}
	var pgErr *pgconn.PgError
	if err := <-outcome; !errors.As(err, &pgErr) || pgErr.Code != "57014" {
		t.Fatalf("cancelled build ended with %v, want 57014", err)
	}
	release()

	out, exitCode := runContractBootHelper(t, dsn, schemacontract.ModeEnforce)
	if exitCode != 1 {
		t.Fatalf("exit code = %d, want 1 — an aborted build's INVALID index is breaking\noutput:\n%s", exitCode, out)
	}
	for _, want := range []string{"inactive_object", bootIndex753, "DROP INDEX CONCURRENTLY"} {
		if !strings.Contains(out, want) {
			t.Errorf("output does not contain %q:\n%s", want, out)
		}
	}
}

// TestSchemaContractBoot_Enforce_StartsWhileAnIndexIsBuilt: a boot in mode
// enforce while the runbook's CREATE INDEX CONCURRENTLY runs (indisvalid
// false until its last phase) starts: the index is a param drift while it is
// built. A restart during the build of a large table must not turn the
// runbook into an outage. Green before #753 as well (the contract did not
// read validity); it holds the line the aborted build's test draws.
func TestSchemaContractBoot_Enforce_StartsWhileAnIndexIsBuilt(t *testing.T) {
	pool, dsn := testdb.SetupTestDBWithDSN(t)
	_, outcome, release := buildBehindSnapshot(t, pool)

	out, exitCode := runContractBootHelper(t, dsn, schemacontract.ModeEnforce)
	if exitCode != 0 || !strings.Contains(out, "schemaContractBoot returned") {
		t.Fatalf("exit code = %d, want 0 — an index being built must not stop an enforce boot\noutput:\n%s", exitCode, out)
	}

	release()
	if err := <-outcome; err != nil {
		t.Fatalf("the build after the snapshot ended: %v", err)
	}
	out, exitCode = runContractBootHelper(t, dsn, schemacontract.ModeEnforce)
	if exitCode != 0 {
		t.Fatalf("exit code after the build = %d, want 0\noutput:\n%s", exitCode, out)
	}
}

// TestSchemaContractBoot_Enforce_StartsWhileALeftoverIsReindexed: the other
// repair of a leftover, REINDEX INDEX CONCURRENTLY, builds a copy and reports
// the copy from its build phase on. A boot in mode enforce whose role sees
// that progress row (here the role that runs the REINDEX) refused to start
// in the middle of the repair, with advice to drop the index. It starts, and
// after the repair the contract is ok.
func TestSchemaContractBoot_Enforce_StartsWhileALeftoverIsReindexed(t *testing.T) {
	pool, dsn := testdb.SetupTestDBWithDSN(t)
	ctx := context.Background()
	pid, outcome, release := buildBehindSnapshot(t, pool)
	if _, err := pool.Exec(ctx, `SELECT pg_cancel_backend($1)`, pid); err != nil {
		t.Fatalf("cancel the build: %v", err)
	}
	var pgErr *pgconn.PgError
	if err := <-outcome; !errors.As(err, &pgErr) || pgErr.Code != "57014" {
		t.Fatalf("cancelled build ended with %v, want 57014", err)
	}
	release()

	holder, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}
	if _, err := holder.Exec(ctx, `BEGIN ISOLATION LEVEL REPEATABLE READ; SELECT count(*) FROM _migrations`); err != nil {
		holder.Release()
		t.Fatalf("snapshot holder: %v", err)
	}
	ended := false
	endSnapshot := func() {
		if !ended {
			ended = true
			_, _ = holder.Exec(ctx, `ROLLBACK`)
			holder.Release()
		}
	}
	t.Cleanup(endSnapshot)
	repaired := make(chan error, 1)
	go func() {
		_, err := pool.Exec(ctx, `REINDEX INDEX CONCURRENTLY `+bootIndex753)
		repaired <- err
	}()
	deadline := time.Now().Add(30 * time.Second)
	for {
		var n int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM pg_stat_progress_create_index
			WHERE command = 'REINDEX CONCURRENTLY' AND phase = 'waiting for old snapshots'`).Scan(&n); err == nil && n == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the REINDEX did not reach its wait for old snapshots")
		}
		time.Sleep(20 * time.Millisecond)
	}

	out, exitCode := runContractBootHelper(t, dsn, schemacontract.ModeEnforce)
	if exitCode != 0 || !strings.Contains(out, "schemaContractBoot returned") {
		t.Fatalf("exit code = %d, want 0 — a leftover in repair must not stop an enforce boot\noutput:\n%s", exitCode, out)
	}

	endSnapshot()
	if err := <-repaired; err != nil {
		t.Fatalf("the REINDEX after the snapshot ended: %v", err)
	}
	out, exitCode = runContractBootHelper(t, dsn, schemacontract.ModeEnforce)
	if exitCode != 0 {
		t.Fatalf("exit code after the repair = %d, want 0\noutput:\n%s", exitCode, out)
	}
}

// TestSettleIndexesMarksTheParkedBlocks: the step a start runs in the
// background marks what is parked without its mark (migration 212, issue #536),
// also where it builds no index.
func TestSettleIndexesMarksTheParkedBlocks(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	for _, s := range []string{
		`INSERT INTO context_blocks (category, title, content, scope) VALUES ('c', 'parked', 'x', 'private'), ('c', 'free', 'x', 'private')`,
		`ALTER TABLE context_embed_failures DISABLE TRIGGER USER`,
		`INSERT INTO context_embed_failures (block_id, last_error, last_class, next_attempt_at) SELECT id, 'x', 'oversize', 'infinity' FROM context_blocks WHERE title = 'parked'`,
		`ALTER TABLE context_embed_failures ENABLE TRIGGER USER`,
	} {
		if _, err := pool.Exec(ctx, s); err != nil {
			t.Fatal(err)
		}
	}
	settleIndexes(ctx, pool, false)
	var marked string
	if err := pool.QueryRow(ctx, `SELECT COALESCE(string_agg(title, ','), '') FROM context_blocks WHERE embed_parked`).Scan(&marked); err != nil || marked != "parked" {
		t.Errorf("marked %q, %v; want the parked block", marked, err)
	}

	// A mark without a park while the index it is looked for on is missing: the
	// start builds the index and then takes the mark.
	for _, s := range []string{`UPDATE context_blocks SET embed_parked = true WHERE title = 'free'`, `DROP INDEX idx_blocks_embed_parked`} {
		if _, err := pool.Exec(ctx, s); err != nil {
			t.Fatal(err)
		}
	}
	settleIndexes(ctx, pool, true)
	if err := pool.QueryRow(ctx, `SELECT COALESCE(string_agg(title, ','), '') FROM context_blocks WHERE embed_parked`).Scan(&marked); err != nil || marked != "parked" {
		t.Errorf("after the index was built again marked %q, %v; want the parked block alone", marked, err)
	}
}

// TestSchemaContractBoot_Warn_TheIndexesOfAMigrationAreNoError: the first start
// on a store with blocks finds the indexes migration 212 leaves to the daemon
// missing or of the definition before. It builds them, so it logs no error and
// tells nobody to rename one. With contract.build_indexes off the missing one
// stays an error.
func TestSchemaContractBoot_Warn_TheIndexesOfAMigrationAreNoError(t *testing.T) {
	pool, dsn := testdb.SetupTestDBUpToWithDSN(t, 211)
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `INSERT INTO context_blocks (category, title, content, scope) VALUES ('c', 't', 'x', 'private')`); err != nil {
		t.Fatal(err)
	}
	if err := store.RunMigrations(ctx, pool); err != nil {
		t.Fatal(err)
	}
	if err := store.BackfillChecksums(ctx, pool); err != nil {
		t.Fatal(err)
	}
	const missing = "index:idx_blocks_embed_parked"

	out, exitCode := runContractBootHelper(t, dsn, schemacontract.ModeWarn)
	if exitCode != 0 || !strings.Contains(out, "breaking drift") || !strings.Contains(out, missing) {
		t.Errorf("exit code %d, want 0 and %s as a breaking drift while nothing is built:\n%s", exitCode, missing, out)
	}

	t.Setenv(contractBootHelperBuildEnv, "1")
	out, exitCode = runContractBootHelper(t, dsn, schemacontract.ModeWarn)
	if exitCode != 0 || strings.Contains(out, "ERROR") || strings.Contains(out, "breaking drift") || strings.Contains(out, "RENAME") {
		t.Errorf("exit code %d, want 0, no error and no advice to rename:\n%s", exitCode, out)
	}
	for _, want := range []string{"is built now", "idx_blocks_embed_parked", "Nothing to rename or build"} {
		if !strings.Contains(out, want) {
			t.Errorf("output does not contain %q:\n%s", want, out)
		}
	}
}

// TestSettleIndexesComputesTheMarksOfTheMappings: a start has the marks of
// migration 213 computed, also where it builds no index: the one the file left at
// true goes, and one a write past the triggers left at false comes back, or its
// block would never be pushed.
func TestSettleIndexesComputesTheMarksOfTheMappings(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, err := pool.Exec(ctx, `
		INSERT INTO context_tenant_scopes (scope, tenant_id) SELECT 'm213', id FROM context_tenants ORDER BY created_at LIMIT 1;
		INSERT INTO context_projects (tenant_id, scope, identity) SELECT tenant_id, scope, 'manual:m213' FROM context_tenant_scopes WHERE scope = 'm213';
		INSERT INTO context_blocks (category, title, content, scope, type_name) VALUES ('c', 'in sync', 'x', 'm213', 'issue'), ('c', 'written', 'x', 'm213', 'issue');
		SET session_replication_role = replica;
		INSERT INTO context_project_sync_map (project_id, entity_kind, forge_id, block_id, base_hash, synced_at, ahead)
		  SELECT p.id, 'issue', 1, b.id, 'base', CASE b.title WHEN 'written' THEN '-infinity' ELSE b.updated_at END, b.title <> 'written'
		    FROM context_blocks b JOIN context_projects p ON p.scope = b.scope;
		SET session_replication_role = origin`); err != nil {
		t.Fatal(err)
	}
	settleIndexes(ctx, pool, false)
	var ahead string
	if err := pool.QueryRow(ctx, `SELECT COALESCE(string_agg(b.title, ','), '') FROM context_project_sync_map m JOIN context_blocks b ON b.id = m.block_id WHERE m.ahead`).Scan(&ahead); err != nil || ahead != "written" {
		t.Errorf("ahead: %q, %v; want the written one alone", ahead, err)
	}
}
