//go:build integration

// The passes over the call archive (#698 points C and J): each goes on behind
// its last row, and locks its rows in one order.
//
//	go test -tags=integration ./internal/store/ -run TestCallArchivePass -count=1 -v
package store_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

func archiveRows(t *testing.T, pool *pgxpool.Pool, where string) int {
	t.Helper()
	var n int
	if err := pool.QueryRow(context.Background(), `SELECT count(*)::int FROM context_call_archive WHERE `+where).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// TestCallArchivePassReachesEveryRow: a pass of more rows than two batches
// hold, with rows it leaves between those it deletes, many of them at one
// created_at and spread over several chunks: the clear of one tenant's scope
// and the unfiltered purge of a scope delete exactly their rows, the other
// tenant's stay.
func TestCallArchivePassReachesEveryRow(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	const n = 9000 // batches of 2000
	if _, err := pool.Exec(ctx, `WITH b AS (INSERT INTO context_blocks (category, title, content, scope) VALUES ('learnings', 'shown', 'c', 'ap-other') RETURNING id)
	  INSERT INTO context_call_archive (created_at, pipeline, scopes, block_ids)
	  SELECT date_trunc('hour', now()) - make_interval(hours => (g / 100)), 'guard-verdict',
	         CASE g % 3 WHEN 0 THEN ARRAY['ap-a'] WHEN 1 THEN ARRAY['ap-b'] ELSE ARRAY['ap-a','ap-b'] END,
	         CASE WHEN g % 6 = 0 THEN ARRAY[b.id] END
	    FROM generate_series(1, $1) g, b`, n); err != nil {
		t.Fatal(err)
	}
	// The purge of ap-a: its rows without block ids, a third of them shared
	// with ap-b; the rows that show the block of another scope stay.
	zero := int64(0)
	res, err := store.PurgeScope(ctx, pool, store.PurgeQuery{Scope: "ap-a", AllTenants: true, ConfirmBlocks: &zero})
	if err != nil {
		t.Fatal(err)
	}
	if want := int64(n/3*2 - n/6); res.Counted.CallArchive != want || res.Deleted.CallArchive != want {
		t.Errorf("the purge counted %d and deleted %d rows, want %d", res.Counted.CallArchive, res.Deleted.CallArchive, want)
	}
	if kept, other := archiveRows(t, pool, `scopes = ARRAY['ap-a']`), archiveRows(t, pool, `scopes = ARRAY['ap-b']`); kept != n/6 || other != n/3 {
		t.Errorf("%d rows of ap-a and %d of ap-b left, want the %d that show a block and all %d", kept, other, n/6, n/3)
	}
	deleted, err := store.ClearCallArchive(ctx, pool, store.ArchiveClear{Scopes: []string{"ap-b"}})
	if err != nil || deleted.Rows != n/3 || archiveRows(t, pool, `true`) != n/6 {
		t.Errorf("the clear deleted %d (err %v), %d rows left; want %d and %d", deleted.Rows, err, archiveRows(t, pool, `true`), n/3, n/6)
	}
}

// TestCallArchivePassLocksInOrder (#698 point C): rows that name two scopes
// (a /v1 consumer without a tenant scope) are deleted by an unfiltered purge
// of the one while another transaction works through them in the order of
// (created_at, id), as every pass does. The purge meets it at the first row
// and holds none behind it, so both finish. The passes took their rows in the
// table's order, here the other way round: PostgreSQL ended one of two such
// purges with a deadlock.
func TestCallArchivePassLocksInOrder(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	// The later row first: the table's order is not the passes'.
	var late, early string
	for _, r := range []struct {
		ago string
		id  *string
	}{{"1 minute", &late}, {"2 minutes", &early}} {
		if err := pool.QueryRow(ctx, `INSERT INTO context_call_archive (created_at, pipeline, scopes)
		  VALUES (now() - $1::interval, 'gateway-chat', ARRAY['po-1','po-2']) RETURNING id::text`, r.ago).Scan(r.id); err != nil {
			t.Fatal(err)
		}
	}
	other, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = other.Rollback(ctx) }()
	if _, err := other.Exec(ctx, `SELECT 1 FROM context_call_archive WHERE id = $1::uuid FOR UPDATE`, early); err != nil {
		t.Fatal(err)
	}
	type out struct {
		res *store.PurgeResult
		err error
	}
	done := make(chan out, 1)
	go func() {
		zero := int64(0)
		res, err := store.PurgeScope(ctx, pool, store.PurgeQuery{Scope: "po-1", AllTenants: true, ConfirmBlocks: &zero})
		done <- out{res, err}
	}()
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		var n int
		if err := pool.QueryRow(ctx, `SELECT count(*)::int FROM pg_stat_activity WHERE datname = current_database()
		  AND wait_event_type = 'Lock' AND query LIKE '%FOR UPDATE OF a%'`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the purge's pass does not wait for the locked row")
		}
	}
	if _, err := other.Exec(ctx, `SELECT 1 FROM context_call_archive WHERE id = $1::uuid FOR UPDATE`, late); err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) {
			t.Fatalf("the second row: SQLSTATE %s: the purge holds it while it waits for the first", pgErr.Code)
		}
		t.Fatal(err)
	}
	if err := other.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if o := <-done; o.err != nil || o.res.Deleted.CallArchive != 2 || archiveRows(t, pool, `true`) != 0 {
		t.Errorf("the purge: %+v, err %v; want both rows deleted", o.res, o.err)
	}
}
