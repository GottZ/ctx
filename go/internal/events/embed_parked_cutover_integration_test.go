//go:build integration

package events

import (
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

// parkedInStep returns the number of blocks marked embed_parked, and how many
// marks are not their memo's (migration 212).
func parkedInStep(t *testing.T, pool *pgxpool.Pool) (parked, wrong int) {
	t.Helper()
	if err := pool.QueryRow(context.Background(), `SELECT count(*) FILTER (WHERE b.embed_parked),
		count(*) FILTER (WHERE b.embed_parked <> EXISTS (SELECT 1 FROM context_embed_failures f
			WHERE f.block_id = b.id AND f.migration_id IS NULL AND f.next_attempt_at = 'infinity'))
		FROM context_blocks b`).Scan(&parked, &wrong); err != nil {
		t.Fatal(err)
	}
	return parked, wrong
}

// TestCutoverParksInBlockOrder: the confirm of a re-embed migration parks the
// blocks that did not fit its model page by page, each page taking its blocks
// before their memos: a content change that holds one of the blocks and writes
// its memo next is waited for. With the memo first the two closed a cycle
// (40P01), since a park writes the block too (migration 212). The changed block
// is not parked by what the migration found out about its old text. The sweep of
// vectors of another model takes the memos of what it cleared, parks included.
func TestCutoverParksInBlockOrder(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	const n = memoCopyPage + 5
	var mig, held string
	for _, s := range []string{
		`INSERT INTO context_embed_models (model_key, family, native_dims, stored_dims) VALUES ('m212', 'test', 1024, 1024)`,
		`INSERT INTO context_embed_migrations (from_model, to_model, to_backend, status) VALUES ('qwen3-embedding-8b', 'm212', 'b', 'running')`,
	} {
		if _, err := pool.Exec(ctx, s); err != nil {
			t.Fatal(err)
		}
	}
	if err := pool.QueryRow(ctx, `SELECT id::text FROM context_embed_migrations`).Scan(&mig); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `WITH b AS (
		  INSERT INTO context_blocks (category, title, content, scope) SELECT 'learnings', 'm212 ' || g, 'text', 'private' FROM generate_series(1, $1) g RETURNING id)
		INSERT INTO context_embed_failures (block_id, migration_id, last_error, last_class, next_attempt_at) SELECT id, $2, 'x', 'oversize', 'infinity' FROM b`, n, mig); err != nil {
		t.Fatal(err)
	}
	// The block of the first page with a backoff of its own.
	if err := pool.QueryRow(ctx, `SELECT min(block_id::text) FROM context_embed_failures`).Scan(&held); err != nil {
		t.Fatal(err)
	}
	if err := store.RecordEmbedFailure(ctx, pool, held, store.EmbedFailureWire, "wire: x", time.Hour, time.Hour); err != nil {
		t.Fatal(err)
	}

	writer, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = writer.Rollback(ctx) }()
	if _, err := writer.Exec(ctx, `UPDATE context_blocks SET content = 'changed' WHERE id = $1`, held); err != nil {
		t.Fatal(err)
	}
	type result struct {
		n   int64
		err error
	}
	done := make(chan result, 1)
	go func() {
		n, err := copyInfinityMemosToBackfill(ctx, pool, mig)
		done <- result{n, err}
	}()
	select {
	case r := <-done:
		t.Fatalf("the copy did not wait for the held block: %+v", r)
	case <-time.After(300 * time.Millisecond):
	}
	if err := store.InvalidateEmbeddingTx(ctx, writer, held); err != nil {
		t.Errorf("the content change beside the copy: %v", err)
	}
	if err := writer.Commit(ctx); err != nil {
		t.Errorf("the content change beside the copy: %v", err)
	}
	if r := <-done; r.err != nil || r.n != n-1 {
		t.Fatalf("copied %d, %v; want %d", r.n, r.err, n-1)
	}
	if parked, wrong := parkedInStep(t, pool); parked != n-1 || wrong != 0 {
		t.Errorf("after the copy %d blocks are marked, %d wrongly; want %d and 0", parked, wrong, n-1)
	}
	if left, err := countPostSwapPending(ctx, pool); err != nil || left != 1 {
		t.Errorf("%d blocks wait for the backfill, %v; want the changed one", left, err)
	}

	if _, err := pool.Exec(ctx, `UPDATE context_blocks SET embedding = array_fill(1::real, ARRAY[1024])::vector, embed_model = 'another' WHERE id = ANY(ARRAY(SELECT id FROM context_blocks WHERE embed_parked LIMIT 10))`); err != nil {
		t.Fatal(err)
	}
	// Beside a content change that takes one of the blocks after the sweep's
	// first statement and its memo next: the advisory lock holds the second
	// statement back until the change has the block.
	if err := pool.QueryRow(ctx, `SELECT min(id::text) FROM context_blocks WHERE embed_model = 'another'`).Scan(&held); err != nil {
		t.Fatal(err)
	}
	gate, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer gate.Release()
	for _, s := range []string{
		`SELECT pg_advisory_lock(212)`,
		`CREATE FUNCTION m212_hold() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN PERFORM pg_advisory_xact_lock_shared(212); RETURN NULL; END $$`,
		`CREATE TRIGGER m212_hold BEFORE DELETE ON context_embed_failures FOR EACH STATEMENT EXECUTE FUNCTION m212_hold()`,
	} {
		if _, err := gate.Exec(ctx, s); err != nil {
			t.Fatal(err)
		}
	}
	waiting := func(kind string) {
		t.Helper()
		for deadline, waits := time.Now().Add(10*time.Second), false; !waits; time.Sleep(10 * time.Millisecond) {
			if err := gate.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_locks WHERE NOT granted AND locktype = ANY(string_to_array($1, ',')))`, kind).Scan(&waits); err != nil {
				t.Fatal(err)
			}
			if time.Now().After(deadline) {
				t.Fatalf("nobody waits for a lock of %s", kind)
			}
		}
	}
	go func() {
		n, err := sweepForeignServingVectors(ctx, pool, "m212")
		done <- result{n, err}
	}()
	waiting("advisory")
	change, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = change.Rollback(ctx) }()
	if _, err := change.Exec(ctx, `UPDATE context_blocks SET content = 'changed' WHERE id = $1`, held); err != nil {
		t.Fatal(err)
	}
	if _, err := gate.Exec(ctx, `SELECT pg_advisory_unlock(212)`); err != nil {
		t.Fatal(err)
	}
	waiting("transactionid,tuple")
	if err := store.InvalidateEmbeddingTx(ctx, change, held); err != nil {
		t.Errorf("the content change beside the sweep: %v", err)
	}
	if err := change.Commit(ctx); err != nil {
		t.Errorf("the content change beside the sweep: %v", err)
	}
	if r := <-done; r.err != nil || r.n != 10 {
		t.Fatalf("swept %d, %v; want 10", r.n, r.err)
	}
	if parked, wrong := parkedInStep(t, pool); parked != n-11 || wrong != 0 {
		t.Errorf("after the sweep %d blocks are marked, %d wrongly; want %d and 0", parked, wrong, n-11)
	}
	if left, err := countPostSwapPending(ctx, pool); err != nil || left != 11 {
		t.Errorf("%d blocks wait for the backfill, %v; want the 10 swept ones and the changed one", left, err)
	}
}
