//go:build integration

// The lock order of the first confirm against a type delete (issue #651,
// point 3): store.DeleteBlockType locks the type row FOR UPDATE and then
// counts the blocks of the type in context_blocks. The first confirm stamps
// the unstamped type rows (bindFirstSwitch); after its column renames it held
// context_blocks exclusively and waited for the type row, while the delete
// waited for context_blocks: 40P01, the confirm aborted. bindFirstSwitch now
// runs before the swap touches context_blocks.
//
//	go test -tags=integration ./internal/events/ -run TestFirstConfirmBesideATypeDelete -count=1 -v
package events

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/embedmigration"
	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

func TestFirstConfirmBesideATypeDelete(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	defer resetCutoverFixture(t, pool)
	migID := seedConfirmReady(t, pool, 0)
	if err := embedmigration.SetCalibration(ctx, pool, migToModel, &embedmigration.Calibration{
		Guard: &embedmigration.GuardCalibration{ThresholdDuplicate: 0.995, ThresholdReview: 0.935}, Source: "test"}); err != nil {
		t.Fatal(err)
	}
	// A type with its own thresholds written while no model is named: the
	// first confirm stamps it.
	if _, err := store.CreateBlockType(ctx, pool, store.BlockTypeWrite{Name: "lk-tuned", Scope: store.GlobalScope,
		Config:               json.RawMessage(`{"v":1,"guard":{"threshold_duplicate":0.985,"threshold_review":0.95}}`),
		StampGuardThresholds: true}, nil, ""); err != nil {
		t.Fatal(err)
	}

	// The delete's two first statements (store.DeleteBlockType): the type row
	// FOR UPDATE, then the count of its blocks.
	del, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer del.Rollback(ctx) //nolint:errcheck
	var typeID string
	if err := del.QueryRow(ctx, `SELECT id::text FROM context_block_types WHERE name = 'lk-tuned' AND scope = '_global' FOR UPDATE`).Scan(&typeID); err != nil {
		t.Fatal(err)
	}

	done := make(chan error, 1)
	go func() {
		_, err := ConfirmEmbedMigration(ctx, pool, backends.NewPool(pool, nil), migID)
		done <- err
	}()
	waitForStatementWaiting(t, pool, "%context_block_types%")

	var n int
	countErr := del.QueryRow(ctx, `SELECT count(*)::int FROM context_blocks WHERE type_name = 'lk-tuned'`).Scan(&n)
	if countErr == nil {
		if _, err := del.Exec(ctx, `DELETE FROM context_block_types WHERE id = $1::uuid`, typeID); err != nil {
			t.Fatal(err)
		}
		if err := del.Commit(ctx); err != nil {
			t.Fatal(err)
		}
	} else {
		_ = del.Rollback(ctx)
	}
	var confirmErr error
	select {
	case confirmErr = <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("confirm did not return within 30s")
	}
	if countErr != nil || confirmErr != nil {
		t.Errorf("type delete beside the first confirm: delete's count %v, confirm %v; want both through (the confirm waits for the type row before it touches context_blocks)", countErr, confirmErr)
	}
}
