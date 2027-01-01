//go:build integration

package record_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/callarchive"
	"github.com/GottZ/ctx/internal/callarchive/record"
	"github.com/GottZ/ctx/internal/testdb"
)

// TestTheCountBehindADeletionEnds (#698): nobody waits for the count of the erasure orders
// behind a deletion, and the request that asked for the deletion does not end it. So it has
// a bound of its own: on a database that does not get to it, it gives its connection back,
// the pool of a ctxd that ends can be closed, and the status says that nothing is known.
func TestTheCountBehindADeletionEnds(t *testing.T) {
	pool, dsn := testdb.SetupTestDBWithDSN(t)
	ctx := testdb.HangGuard(t)
	held, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	release := func() { _ = held.Rollback(context.Background()) }
	t.Cleanup(release)
	if _, err := held.Exec(ctx, `LOCK TABLE context_call_archive_erasures IN ACCESS EXCLUSIVE MODE`); err != nil {
		t.Fatal(err)
	}
	own, err := pgxpool.New(ctx, dsn) // a ctxd's
	if err != nil {
		t.Fatal(err)
	}
	if err := own.Ping(ctx); err != nil { // the time of the count is for the count
		t.Fatal(err)
	}
	const bound = callarchive.InsertTimeout // no other is set
	r := record.New(record.Options{Pool: own, CopyOrders: func(context.Context) (record.CopiedOrders, error) { return record.CopiedOrders{}, nil }})
	record.Install(r)
	defer record.Install(nil)
	request, leave := context.WithCancel(ctx)
	leave() // the client is gone before the count begins
	record.OrdersGiven(request)
	waitFor(t, testdb.CommitHoldBound, "the count, which waits for the table", func() bool {
		var n int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock' AND query LIKE '%FROM context_call_archive_erasures%'`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n == 1
	})
	closed := make(chan struct{})
	go func() { defer close(closed); own.Close() }()
	select {
	case <-closed:
	case <-time.After(4 * bound):
		t.Errorf("the pool is not closed %s after a count that may take %s", 4*bound, bound)
		release()
		<-closed
		return
	}
	waitFor(t, testdb.CommitHoldBound, "the status of a count that ended", func() bool { return r.Stats().OrderCopies != nil })
	if s := r.Stats().OrderCopies; s.NotCopied != nil || !strings.Contains(s.Error, "could not be counted") {
		t.Errorf("the status: %+v, want that it is not known", s)
	}
}
