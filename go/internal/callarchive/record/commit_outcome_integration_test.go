//go:build integration

package record

import (
	"context"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/testdb"
)

// TestCommittedWaitsForTheDatabasesAnswer: committed answers what became of
// a transaction (#775) and, while the transaction is still in progress (the
// database still writes a COMMIT whose answer the writer did not wait for),
// asks again until the transaction ends, committed or rolled back.
func TestCommittedWaitsForTheDatabasesAnswer(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	r := New(Options{Pool: pool, InsertTimeout: time.Second})
	ctx := context.Background()
	for _, end := range []string{"commit", "rollback"} {
		t.Run(end, func(t *testing.T) {
			tx, err := pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = tx.Rollback(ctx) }()
			var xid string
			if err := tx.QueryRow(ctx, `SELECT pg_current_xact_id()::text`).Scan(&xid); err != nil {
				t.Fatal(err)
			}
			got := make(chan bool, 1)
			go func() { got <- r.committed(xid) }()
			select {
			case v := <-got:
				t.Fatalf("committed answered %v while the transaction was in progress", v)
			case <-time.After(300 * time.Millisecond):
			}
			if end == "commit" {
				err = tx.Commit(ctx)
			} else {
				err = tx.Rollback(ctx)
			}
			if err != nil {
				t.Fatal(err)
			}
			select {
			case v := <-got:
				if v != (end == "commit") {
					t.Errorf("committed = %v after %s", v, end)
				}
			case <-time.After(10 * time.Second):
				t.Fatalf("committed did not answer after %s", end)
			}
		})
	}
	if r.committed("") {
		t.Error("committed answered true for a row without a transaction id")
	}
}
