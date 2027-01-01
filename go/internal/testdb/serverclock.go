//go:build integration

package testdb

import (
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// MeasureWait holds a wait against the clock that ends it. measure lets the
// wait run once and returns how long it took by the test's clock and by the
// server's (ServerClock); MeasureWait returns the two.
//
// PostgreSQL ends a wait at a lock_timeout by the wall clock of its server
// (GetCurrentTimestamp), and a file that waits until a clock_timestamp() does
// the same. Both durations contain the whole wait, so as long as nobody steps
// that clock both reach timeout if the server kept it, and neither does if it
// gave up earlier. If only one of them reaches it, the run says nothing about
// the timeout: beside a clock stepped forward, a server that keeps it is early
// by the test's clock, and one that does not can be late enough by its own. Such
// a run is measured once more, and a second one fails the test.
//
// Only the last run is returned. Whatever else a run is held to, its error and
// the longest it may wait, measure checks itself: the clocks have no say in it.
func MeasureWait(t *testing.T, timeout time.Duration, measure func() (took, server time.Duration)) (took, server time.Duration) {
	t.Helper()
	for range 2 {
		took, server = measure()
		if (took < timeout) == (server < timeout) {
			return took, server
		}
		t.Logf("the clocks disagree on whether the wait lasted %s: %s, %s by the server's clock", timeout, took, server)
	}
	t.Fatalf("no verdict on the timeout of %s: in both measurements one clock says that the wait lasted that long and the other that it did not, at last %s and %s by the server's clock. Far apart, they show that the server's clock was stepped meanwhile, which says nothing about the code under test: run the test again. Only milliseconds apart, they show a wait that ended just short of its timeout, which is the code's fault", timeout, took, server)
	return took, server
}

// ServerClock reads the clock of the database's server; the function it
// returns reads it again and says how far it has moved. Read before a wait
// begins and after it has ended, the whole wait lies between the two.
func ServerClock(t *testing.T, pool *pgxpool.Pool) (since func() time.Duration) {
	t.Helper()
	read := func() (at time.Time) {
		t.Helper()
		if err := pool.QueryRow(context.Background(), `SELECT clock_timestamp()`).Scan(&at); err != nil {
			t.Fatalf("the server's clock: %v", err)
		}
		return at
	}
	began := read()
	return func() time.Duration {
		t.Helper()
		return read().Sub(began)
	}
}
