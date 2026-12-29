package pgxdb

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/jackc/pgx/v5"
)

// What a write spends goes in its own transaction, before the write, and
// neither is committed without the other.
func TestOpeningRunsInTheWritesTransaction(t *testing.T) {
	for _, tc := range []struct {
		name          string
		opening, body error
		ran           string
		commits       int
	}{
		{"both succeed", nil, nil, "open fn ", 1},
		{"the opening fails", errBoom, nil, "open ", 0},
		{"the write fails", nil, errBoom, "open fn ", 0},
		{"the write leaves", nil, ErrRollback, "open fn ", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, ran := newFake(), ""
			ctx := WithOpening(context.Background(), func(_ context.Context, tx pgx.Tx) error {
				if tx != pgx.Tx(db.tx) {
					t.Error("the opening got another transaction than the write")
				}
				ran += "open "
				return tc.opening
			})
			err := Write(ctx, db, At("probe"), func(pgx.Tx) error { ran += "fn "; return tc.body })
			if want := errors.Join(tc.opening, tc.body); (err == nil) != (want == nil) || err != nil && err != tc.opening && err != tc.body { //nolint:errorlint // unchanged is the promise
				t.Errorf("err = %v, want %v unchanged", err, want)
			}
			if ran != tc.ran || db.tx.commits != tc.commits || db.begins != 1 {
				t.Errorf("ran %q with %d commits of %d transactions, want %q and %d of 1", ran, db.tx.commits, db.begins, tc.ran, tc.commits)
			}
			ran = ""
			if err := Read(ctx, db, At("probe"), func(pgx.Tx) error { return nil }); err != nil || ran != "" {
				t.Errorf("a read-only bracket ran %q: %v", ran, err)
			}
		})
	}
}

func TestOutlive(t *testing.T) {
	type key struct{}
	for _, tc := range []struct {
		name          string
		leaves, bound time.Duration // of the caller; 0: never
		stops, ends   time.Duration
		err           error
	}{
		{"the caller stays", 0, 0, time.Hour, time.Hour, context.Canceled},
		{"the caller leaves", time.Second, 0, time.Hour, 11 * time.Second, context.Canceled},
		{"the step is over before the grace", time.Second, 0, 2 * time.Second, 2 * time.Second, context.Canceled},
		{"the caller's deadline", time.Second, 5 * time.Second, time.Hour, 5 * time.Second, context.DeadlineExceeded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(context.WithValue(context.Background(), key{}, "v"))
				defer cancel()
				if tc.bound > 0 {
					var end context.CancelFunc
					ctx, end = context.WithTimeout(ctx, tc.bound)
					defer end()
				}
				if tc.leaves > 0 {
					defer time.AfterFunc(tc.leaves, cancel).Stop()
				}
				out, stop := Outlive(ctx, 10*time.Second)
				defer stop()
				if out.Value(key{}) != "v" {
					t.Error("the caller's values are gone")
				}
				defer time.AfterFunc(tc.stops, stop).Stop()
				start := time.Now()
				<-out.Done()
				if took := time.Since(start); took != tc.ends || !errors.Is(out.Err(), tc.err) {
					t.Errorf("ended after %v with %v, want %v with %v", took, out.Err(), tc.ends, tc.err)
				}
			})
		})
	}
}
