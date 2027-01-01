//go:build integration

// Migration 201 replaces the body of ctx_guard_check in place: a block
// another block supersedes is no candidate. On a database at 200, with the
// fixture written through the production path (store.UpsertBlock,
// store.UpsertBlockSupersedes, store.StoreEmbedding, store.CreateTenant,
// store.AssignTenantScope): next to an open guard transaction that has run
// the old function (prepared on its connection by pgx's statement cache, as
// every binary before 201 has it) and holds a block row as a verdict does,
// the migration finishes within its lock_timeout; the next transaction on
// that connection runs the same prepared call against the new body. The
// runner's turns with a session that runs the file by hand are those of
// migration 188 (TestMigration188ConcurrentRuns): the same statement kind
// under the same lock_timeout.
package guard_test

import (
	"context"
	"math/rand"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/blocktype"
	"github.com/GottZ/ctx/internal/guard"
	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

func TestMigration201ReplacesTheFunctionInPlace(t *testing.T) {
	pool := testdb.SetupTestDBUpTo(t, 200)
	testdb.StoreColumns(t, pool)
	ctx := context.Background()
	set := blocktype.NewRegistry().Snapshot()
	rng := rand.New(rand.NewSource(2011))
	epTenant(t, pool, "m201", "m201")
	v := epVec(rng)
	c := epWrite(t, pool, "m201", "knowledge", "m201-c", v)
	d, err := store.UpsertBlockSupersedes(ctx, pool, "ep381", "m201-d", "body of m201-d", nil, nil, "m201", true,
		store.SensitivityWrite{}, "knowledge", store.SupersedesDeclaration{TargetID: c, APIKeyID: "m201", Types: set})
	if err != nil {
		t.Fatalf("declare: %v", err)
	}
	if err := store.StoreEmbedding(ctx, pool, d.ID, "ep381-model", epVec(rng)); err != nil {
		t.Fatal(err)
	}
	n := epWrite(t, pool, "m201", "knowledge", "m201-n", v)

	own := epOwnPool(t, pool, nil)
	conn, err := own.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Release()
	dup, rev := set.GuardThresholds("knowledge")

	// The guard transaction before 201, left open with a block row held.
	tx, err := conn.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	r, err := guard.CheckBlockForTest(ctx, tx, n, dup, rev, set.GuardCandidateTypes(), false, false)
	if err != nil {
		t.Fatalf("check on 200: %v", err)
	}
	if r.Decision != "near_duplicate" || r.MatchedID == nil || *r.MatchedID != c {
		t.Fatalf("fixture: on 200 N is answered %q against %v, want near_duplicate against the superseded C (the defect)", r.Decision, r.MatchedID)
	}
	if _, err := tx.Exec(ctx, `UPDATE context_blocks SET guard_status = 'clean' WHERE id = $1`, n); err != nil {
		t.Fatal(err)
	}

	start := time.Now()
	err = store.RunMigrationsUpTo(ctx, pool, 201)
	took := time.Since(start)
	if err != nil {
		t.Fatalf("migration 201 next to an open guard transaction: %v (after %s)", err, took)
	}
	var applied bool
	if err := pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM _migrations WHERE version = 201)`).Scan(&applied); err != nil {
		t.Fatal(err)
	}
	if !applied {
		t.Fatal("201 not recorded")
	}
	t.Logf("migration 201 next to an open guard transaction: %s", took)
	if took > 2*time.Second {
		t.Errorf("migration 201 took %s next to an open guard transaction, want no wait", took)
	}
	if err := tx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}

	tx, err = conn.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	r, err = guard.CheckBlockForTest(ctx, tx, n, dup, rev, set.GuardCandidateTypes(), false, false)
	if err != nil {
		t.Fatalf("check after 201: %v", err)
	}
	if r.Decision != "clean" || r.MatchedID == nil || *r.MatchedID != d.ID {
		t.Errorf("after 201, same connection and prepared call: %s against %v, want clean against D (C left out)", r.Decision, r.MatchedID)
	}
}
