//go:build integration

package store_test

import (
	"context"
	"strings"
	"testing"

	"github.com/GottZ/ctx/internal/pgxdb"
	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

// The booking of a blob write is taken back by its id when nothing was stored.
// A request that ends in the COMMIT of the booking still learns the id; as one
// statement without a bracket it left a row nobody could name.
func TestLogAccessRefTellsItsRowToARequestThatEnds(t *testing.T) {
	pool, dsn := testdb.SetupTestDBWithDSN(t)
	ctx, leave := context.WithCancel(pgxdb.WithAwaitedCommit(testdb.HangGuard(t)))
	defer leave()
	key, _, err := store.CreateApiKey(ctx, pool, "access-ref", "private", nil, store.DefaultTenantID)
	if err != nil {
		t.Fatal(err)
	}
	held, hold := testdb.HoldCommitPool(t, dsn, func(sql string) bool { return strings.Contains(sql, "INSERT INTO context_access_log") })
	type booked struct {
		id  string
		err error
	}
	done := make(chan booked, 1)
	go func() {
		id, err := store.LogAccessRef(ctx, held, key.ID, "", store.ActionBlobWrite)
		done <- booked{id, err}
	}()
	hold.Wait(t)
	leave()
	hold.Release()
	b := <-done
	if b.err != nil || b.id == "" {
		t.Fatalf("the booking of a request that ended in its COMMIT: %q, %v; want the id of the row", b.id, b.err)
	}
	after := testdb.HangGuard(t)
	rows := func() int {
		return countRows(t, pool, `SELECT count(*)::int FROM context_access_log WHERE action = $1`, store.ActionBlobWrite)
	}
	if n := rows(); n != 1 {
		t.Errorf("%d rows, want 1", n)
	}
	if err := store.TakeBackAccess(after, pool, b.id); err != nil {
		t.Fatal(err)
	}
	if n := rows(); n != 0 {
		t.Errorf("%d rows after the intent was taken back, want none", n)
	}
}
