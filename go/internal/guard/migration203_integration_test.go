//go:build integration

// Migration 203 adds the form of ctx_guard_check bound to an embedding model
// beside the form of 201 (issue #651, point 1). On a database at 202, with
// the fixture written through the production path (store.UpsertBlock,
// store.StoreEmbedding): next to an open guard transaction that has run the
// five parameter form (prepared on its connection by pgx's statement cache,
// as every binary before 203 has it) and holds a block row as a verdict
// does, the migration finishes within its lock_timeout; the next transaction
// on that connection runs the same prepared call and gets the answer of
// before, and the six parameter form takes only candidates of its model.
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

// migrationGuardModel is the number of the migration that adds the form
// bound to a model; the one place the tests name it.
const migrationGuardModel = 203

func TestMigration203AddsTheModelFormBesideThe201Form(t *testing.T) {
	pool := testdb.SetupTestDBUpTo(t, 202)
	testdb.StoreColumns(t, pool)
	ctx := context.Background()
	set := blocktype.NewRegistry().Snapshot()
	rng := rand.New(rand.NewSource(2041))
	epTenant(t, pool, "m203", "m203")
	v := epVec(rng)
	// c: the nearest, of another model; d: further, of the model asked for.
	c := epWrite(t, pool, "m203", "knowledge", "m203-c", epNear(rng, v, 0.99))
	d := epWrite(t, pool, "m203", "knowledge", "m203-d", epNear(rng, v, 0.95))
	n := epWrite(t, pool, "m203", "knowledge", "m203-n", v)
	if _, err := pool.Exec(ctx, `UPDATE context_blocks SET embed_model = 'm203-other' WHERE id = $1::uuid`, c); err != nil {
		t.Fatal(err)
	}
	var exists bool
	if err := pool.QueryRow(ctx, `SELECT to_regprocedure('ctx_guard_check(uuid, real, real, text[], boolean, text[])') IS NOT NULL`).Scan(&exists); err != nil {
		t.Fatal(err)
	}
	if exists {
		t.Fatal("fixture: the model form exists before the migration")
	}

	own := epOwnPool(t, pool, nil)
	conn, err := own.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Release()
	dup, rev := set.GuardThresholds("knowledge")
	check := func(t *testing.T, when string, wantMatch string) {
		t.Helper()
		tx, err := conn.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(ctx) //nolint:errcheck
		r, err := guard.CheckBlockForTest(ctx, tx, n, dup, rev, set.GuardCandidateTypes(), false, false)
		if err != nil {
			t.Fatalf("check %s: %v", when, err)
		}
		if r.MatchedID == nil || *r.MatchedID != wantMatch {
			t.Errorf("five parameter form %s: %s against %v, want the nearest of every model (c)", when, r.Decision, r.MatchedID)
		}
	}
	check(t, "on 202", c)

	// The guard transaction before the migration, left open with a block
	// row held.
	tx, err := conn.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := guard.CheckBlockForTest(ctx, tx, n, dup, rev, set.GuardCandidateTypes(), false, false); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `UPDATE context_blocks SET guard_status = 'clean' WHERE id = $1`, n); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	err = store.RunMigrationsUpTo(ctx, pool, migrationGuardModel)
	took := time.Since(start)
	if err != nil {
		t.Fatalf("migration %d next to an open guard transaction: %v (after %s)", migrationGuardModel, err, took)
	}
	t.Logf("migration %d next to an open guard transaction: %s", migrationGuardModel, took)
	if took > 2*time.Second {
		t.Errorf("migration %d took %s next to an open guard transaction, want no wait", migrationGuardModel, took)
	}
	if err := tx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}

	check(t, "after the migration, same connection and prepared call", c)
	tx, err = conn.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	for _, m := range []struct{ model, want string }{{"ep381-model", d}, {"m203-other", c}} {
		r, err := guard.CheckBlockOfForTest(ctx, tx, n, dup, rev, set.GuardCandidateTypes(), false, false, []string{m.model})
		if err != nil {
			t.Fatalf("model form %s: %v", m.model, err)
		}
		if r.MatchedID == nil || *r.MatchedID != m.want {
			t.Errorf("model form for %s: %s against %v, want %s", m.model, r.Decision, r.MatchedID, m.want)
		}
	}
}
