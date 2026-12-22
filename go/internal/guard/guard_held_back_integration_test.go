//go:build integration

// Issue #706: a guard batch holds the round lock from its first statement to
// its commit. Beside a swap or a naming that holds it or waits for it a batch
// does nothing, and one in flight ends with the block in hand. What the batch
// does not get to is deferred to the scheduler (it comes back), not to the
// count of verdicts deferred for a lock (guard-stats).
//
//	go test -tags=integration ./internal/guard/ -run TestGuardBatchBesideASwap -count=1 -v
package guard_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/blocktype"
	"github.com/GottZ/ctx/internal/embedmigration"
	"github.com/GottZ/ctx/internal/guard"
	"github.com/GottZ/ctx/internal/testdb"
)

// heldBackPool runs before once, before the batch's first statement that
// begins with at.
type heldBackPool struct {
	*pgxpool.Pool
	at     string
	before func()
}

func (p *heldBackPool) BeginTx(ctx context.Context, opts pgx.TxOptions) (pgx.Tx, error) {
	tx, err := p.Pool.BeginTx(ctx, opts)
	return &heldBackTx{Tx: tx, p: p}, err
}

type heldBackTx struct {
	pgx.Tx
	p *heldBackPool
}

func (t *heldBackTx) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	if before := t.p.before; before != nil && strings.HasPrefix(sql, t.p.at) {
		t.p.before = nil
		before()
	}
	return t.Tx.Exec(ctx, sql, args...)
}

func TestGuardBatchBesideASwap(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	set := blocktype.NewRegistry().Snapshot()
	at := time.Now().Add(-time.Hour)
	for i := 0; i < 4; i++ {
		v := make([]float32, 1024)
		v[i] = 1
		emInsert(t, pool, fmt.Sprintf("00000000-0000-4000-8000-0000007060%02d", i), "m", v, at.Add(time.Duration(i)*time.Minute), false)
	}
	undecided := func() (n int) {
		t.Helper()
		if err := pool.QueryRow(ctx, `SELECT count(*)::int FROM context_blocks WHERE metadata->>'guard_checked_at' IS NULL`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}

	// A swap that holds the round lock and the writes of context_blocks: the
	// batch answers at once instead of waiting behind it.
	swap, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = swap.Rollback(ctx) }()
	for _, sql := range []string{embedmigration.RoundHoldSQL, `LOCK TABLE context_blocks IN ACCESS EXCLUSIVE MODE`} {
		if _, err := swap.Exec(ctx, sql); err != nil {
			t.Fatal(err)
		}
	}
	bctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	n, deferred, err := guard.RunGuardBatchDeferring(bctx, pool, set, 100, guard.SearchDefaultForTest)
	cancel()
	if !errors.Is(err, guard.ErrHeldBack) || n != 0 || deferred != 0 {
		t.Errorf("a batch beside a swap = %d processed, %d deferred, %v; want ErrHeldBack at once", n, deferred, err)
	}
	if err := swap.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if n := undecided(); n != 4 {
		t.Fatalf("%d blocks undecided after a batch that was held back, want all 4", n)
	}

	// A swap that begins to wait while the batch checks its second block: the
	// batch decides that one, commits and leaves the other two.
	got := make(chan error, 1)
	wait, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = wait.Rollback(ctx) }()
	seen := 0
	pp := &heldBackPool{Pool: pool, at: `SAVEPOINT block_`}
	var arm func()
	arm = func() {
		if seen++; seen < 2 {
			pp.before = arm
			return
		}
		go func() {
			_, err := wait.Exec(ctx, embedmigration.RoundHoldSQL)
			got <- err
		}()
		for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
			waited, err := embedmigration.RoundWaitedFor(ctx, pool)
			if err != nil || time.Now().After(deadline) {
				t.Errorf("the swap does not wait for the round lock (%v)", err)
				return
			}
			if waited {
				return
			}
		}
	}
	pp.before = arm
	before, _ := guard.DeferredVerdicts()
	n, deferred, err = guard.RunGuardBatchDeferring(ctx, pp, set, 100, guard.SearchDefaultForTest)
	if err != nil || n != 2 || deferred != 2 {
		t.Errorf("a batch a swap began to wait for = %d processed, %d deferred, %v; want 2, 2 and no error", n, deferred, err)
	}
	if after, last := guard.DeferredVerdicts(); after != before || last != 0 {
		t.Errorf("verdicts deferred for a lock = %d since the start (%d before), %d in the last run; want none more: nothing held these blocks", after, before, last)
	}
	if err := <-got; err != nil {
		t.Errorf("the swap's wait = %v, want the lock once the batch has ended", err)
	}
	if n := undecided(); n != 2 {
		t.Errorf("%d blocks undecided, want the 2 the batch did not get to", n)
	}
	if err := wait.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if n, deferred, err := guard.RunGuardBatchDeferring(ctx, pool, set, 100, guard.SearchDefaultForTest); err != nil || n != 2 || deferred != 0 {
		t.Errorf("the batch after the swap = %d processed, %d deferred, %v; want the 2 left", n, deferred, err)
	}
}
