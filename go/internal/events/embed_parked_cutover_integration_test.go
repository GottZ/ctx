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
// (40P01), since a park writes the block too (migration 212). The sweep of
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
	if r := <-done; r.err != nil || r.n != n {
		t.Fatalf("copied %d, %v; want %d", r.n, r.err, n)
	}
	if parked, wrong := parkedInStep(t, pool); parked != n || wrong != 0 {
		t.Errorf("after the copy %d blocks are marked, %d wrongly; want %d and 0", parked, wrong, n)
	}
	if left, err := countPostSwapPending(ctx, pool); err != nil || left != 0 {
		t.Errorf("%d blocks wait for the backfill, %v; want none", left, err)
	}

	if _, err := pool.Exec(ctx, `UPDATE context_blocks SET embedding = array_fill(1::real, ARRAY[1024])::vector, embed_model = 'another' WHERE id = ANY(ARRAY(SELECT id FROM context_blocks LIMIT 10))`); err != nil {
		t.Fatal(err)
	}
	if cleared, err := sweepForeignServingVectors(ctx, pool, "m212"); err != nil || cleared != 10 {
		t.Fatalf("swept %d, %v; want 10", cleared, err)
	}
	if parked, wrong := parkedInStep(t, pool); parked != n-10 || wrong != 0 {
		t.Errorf("after the sweep %d blocks are marked, %d wrongly; want %d and 0", parked, wrong, n-10)
	}
	if left, err := countPostSwapPending(ctx, pool); err != nil || left != 10 {
		t.Errorf("%d blocks wait for the backfill, %v; want the 10 swept ones", left, err)
	}
}
