//go:build integration

package handler

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

// TestAStageWaitsForItsGateWithoutTheBudgetLock (issue #593, point 2): a
// stage that spends the write budget and meets the key step of a
// tenant-delete — its request key's gate, held exclusively — waits for the
// gate and holds nothing meanwhile, the key's budget lock least of all: the
// key's other writers hold their gate and wait for that lock, and the key
// step waits for them. With the budget lock first the three closed a cycle.
func TestAStageWaitsForItsGateWithoutTheBudgetLock(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	key, _, err := store.CreateApiKey(ctx, pool, "stage order", "private", nil, store.DefaultTenantID)
	if err != nil {
		t.Fatal(err)
	}
	step, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = step.Rollback(ctx) }()
	if _, err := step.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext('ctx:request-key'), hashtext($1::uuid::text))`, key.ID); err != nil {
		t.Fatal(err)
	}
	rctx := store.WithRequestKey(ctx, store.RequestKey{ID: key.ID, HomeScope: "private", AllowedScopes: key.AllowedScopes})
	budget := &store.WriteBudget{APIKeyID: key.ID, Limit: 5}
	staged := make(chan error, 1)
	go func() {
		_, err := stageWithIntent(rctx, pool, budget, 2, func(tx pgx.Tx) (*store.PendingWrite, error) {
			return store.StagePendingWriteTx(rctx, tx, key.ID, "private", "store", "mcp", json.RawMessage(`{"op":"store"}`), "stage-order", time.Hour)
		})
		staged <- err
	}()
	testdb.WaitBlockedBy(t, pool, step.Conn().PgConn().PID(), nil, "the stage", "advisory")
	free := false
	if err := pool.QueryRow(ctx, `SELECT pg_try_advisory_xact_lock(hashtext('ctx:write-budget'), hashtext($1::text))`, key.ID).Scan(&free); err != nil {
		t.Fatal(err)
	}
	if !free {
		t.Error("the stage holds the key's budget lock while it waits for its gate")
	}
	if err := step.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-staged:
		if err != nil {
			t.Fatalf("the stage after the key step let the gate go: %v", err)
		}
	case <-time.After(testdb.CommitHoldBound):
		t.Fatal("the stage did not end")
	}
	var cards, intents int
	if err := pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM context_pending_writes WHERE api_key_id = $1::uuid)::int,
		(SELECT count(*) FROM context_access_log WHERE api_key_id = $1::uuid AND action = 'write' AND block_id IS NULL)::int`, key.ID).Scan(&cards, &intents); err != nil {
		t.Fatal(err)
	}
	if cards != 1 || intents != 2 {
		t.Errorf("%d card(s) and %d booked intent(s), want 1 and 2", cards, intents)
	}
}

// TestAStageOverTheBudgetSendsNoCard (issue #593): a stage whose window is
// used up is refused before its card is written. The card's payload is the
// whole write; inserted and rolled back, each refused stage cost its pages
// and its WAL, and nothing was booked for it.
func TestAStageOverTheBudgetSendsNoCard(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	key, _, err := store.CreateApiKey(ctx, pool, "stage over", "private", nil, store.DefaultTenantID)
	if err != nil {
		t.Fatal(err)
	}
	budget := &store.WriteBudget{APIKeyID: key.ID, Limit: 1}
	sent := 0
	stage := func(hash string) error {
		_, err := stageWithIntent(ctx, pool, budget, 1, func(tx pgx.Tx) (*store.PendingWrite, error) {
			sent++
			return store.StagePendingWriteTx(ctx, tx, key.ID, "private", "store", "mcp", json.RawMessage(`{"op":"store"}`), hash, time.Hour)
		})
		return err
	}
	if err := stage("fits"); err != nil {
		t.Fatal(err)
	}
	var over *store.WriteBudgetError
	if err := stage("over"); !errors.As(err, &over) || over.Used != 1 {
		t.Errorf("a stage over the window: %v, want the refusal naming 1 used", err)
	}
	if sent != 1 {
		t.Errorf("%d cards sent, want the one that fits", sent)
	}
}
