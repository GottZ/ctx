package pgxdb

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/jackc/pgx/v5"
)

// slowCommitTx answers its COMMIT after answer, or with ctx's error when ctx
// ends first, as pgx does.
type slowCommitTx struct {
	fakeTx
	answer time.Duration
}

func (tx *slowCommitTx) Commit(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(tx.answer):
		return nil
	}
}

type slowCommitBeginner struct{ tx *slowCommitTx }

func (b slowCommitBeginner) BeginTx(context.Context, pgx.TxOptions) (pgx.Tx, error) { return b.tx, nil }

// The caller leaves one second into the COMMIT (or before it). Marked, the
// answer is waited for, at most rollbackGrace and not past the caller's own
// deadline; unmarked, the COMMIT is cut off as it always was.
func TestAwaitedCommitOutlivesItsCaller(t *testing.T) {
	for _, tc := range []struct {
		name   string
		marked bool
		leaves time.Duration // after the bracket began; fn takes one second
		bound  time.Duration // the caller's own deadline
		answer time.Duration
		after  time.Duration // when Write returns
		err    error
	}{
		{"marked, answered in time", true, 2 * time.Second, 2 * time.Hour, 4 * time.Second, 5 * time.Second, nil},
		{"marked, never answered", true, 2 * time.Second, 2 * time.Hour, time.Hour, 2*time.Second + rollbackGrace, context.Canceled},
		{"marked, the caller stays", true, time.Hour, 2 * time.Hour, 30 * time.Second, 31 * time.Second, nil},
		{"marked, left before the COMMIT", true, 500 * time.Millisecond, 2 * time.Hour, time.Second, time.Second, context.Canceled},
		{"marked, its deadline", true, time.Hour, 3 * time.Second, time.Hour, 3 * time.Second, context.DeadlineExceeded},
		{"marked, left and then its deadline", true, 2 * time.Second, 3 * time.Second, time.Hour, 3 * time.Second, context.DeadlineExceeded},
		{"unmarked", false, 2 * time.Second, 2 * time.Hour, 4 * time.Second, 2 * time.Second, context.Canceled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				bounded, done := context.WithTimeout(context.Background(), tc.bound)
				defer done()
				ctx, cancel := context.WithCancel(bounded)
				defer cancel()
				if tc.marked {
					ctx = WithAwaitedCommit(ctx)
				}
				start := time.Now()
				defer time.AfterFunc(tc.leaves, cancel).Stop()
				err := Write(ctx, slowCommitBeginner{&slowCommitTx{answer: tc.answer}}, At("probe"), func(pgx.Tx) error {
					time.Sleep(time.Second)
					return nil
				})
				if !errors.Is(err, tc.err) {
					t.Errorf("err = %v, want %v", err, tc.err)
				}
				if took := time.Since(start); took != tc.after {
					t.Errorf("Write returned after %v, want %v", took, tc.after)
				}
			})
		})
	}
}
