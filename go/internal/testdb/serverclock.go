//go:build integration

package testdb

import (
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// ServerClock reads the clock of the database's server; the function it
// returns reads it again and says how far it has moved. PostgreSQL ends a wait
// at a lock_timeout by that clock (GetCurrentTimestamp), and a file that waits
// until a clock_timestamp() does the same. If the clock is stepped forward
// meanwhile, the wait is shorter by every other clock, the test's included. So
// a test that wants a wait not to end early reads this one before the wait
// begins and after it has ended: the whole timeout lies between the two, with
// nothing to allow for. Only a clock that is set back outside the wait, between
// a reading and the wait's own beginning or end, shows less.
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
