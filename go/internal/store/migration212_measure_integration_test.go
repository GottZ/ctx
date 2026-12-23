//go:build integration

package store_test

import (
	"context"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

// TestMigration212LockWindow measures the migration on stores of the given
// sizes (CTX_M212_STORES, "blocks:parked" separated by commas; skipped without
// it), rows of about 1.5 KB of heap in 50 scopes: the start, the daemon's marks
// and indexes behind it, and beside each of the three the longest wait of a writer and
// of a reader. Measurement only; docs/operations.md "Migration 212" carries the
// numbers.
func TestMigration212LockWindow(t *testing.T) {
	stores := os.Getenv("CTX_M212_STORES")
	if stores == "" {
		t.Skip("CTX_M212_STORES unset: measurement only")
	}
	ctx := context.Background()
	for _, s := range strings.Split(stores, ",") {
		rows, parked, _ := strings.Cut(s, ":")
		t.Run(s, func(t *testing.T) {
			pool := testdb.SetupTestDBUpTo(t, 211)
			m212Exec(t, pool,
				`DROP INDEX IF EXISTS idx_embedding_hnsw`,
				`DROP INDEX IF EXISTS idx_blocks_guard_keys`,
				`ALTER TABLE context_blocks DISABLE TRIGGER USER`,
				`INSERT INTO context_blocks (category, title, content, scope, type_name, embed_excluded, metadata, created_at, updated_at)
				   SELECT 'cat-' || g % 20, 'a title of an ordinary length for block ' || g, repeat('lorem ipsum dolor sit amet ', 40) || g, 'm212-' || g % 50,
				          CASE WHEN g > `+parked+` THEN 'checkpoint' ELSE 'knowledge' END, g > `+parked+`, jsonb_build_object('pad', repeat('m', 260)),
				          now() - g * interval '1 second', now() - g * interval '1 second'
				     FROM generate_series(1, `+rows+`) g`,
				`ALTER TABLE context_blocks ENABLE TRIGGER USER`,
				`INSERT INTO context_embed_failures (block_id, last_error, last_class, next_attempt_at) SELECT id, 'x', 'oversize', 'infinity' FROM context_blocks WHERE type_name = 'knowledge'`,
				`VACUUM ANALYZE context_blocks`)
			beside := func(what string, step func() error) {
				t.Helper()
				stop := make(chan struct{})
				var fails atomic.Int64
				reads, writes := make(chan time.Duration, 1), make(chan time.Duration, 1)
				go func() {
					reads <- longestWait(ctx, pool, stop, `SELECT count(*) FROM (SELECT 1 FROM context_blocks WHERE scope = 'm212-1' AND $1::int >= 0 LIMIT 10) x`, &fails)
				}()
				go func() {
					writes <- longestWait(ctx, pool, stop, `INSERT INTO context_blocks (category, title, content, scope) VALUES ('`+strings.ReplaceAll(what, "'", "")+`', 'written ' || $1::int, 'x', 'm212-w')`, &fails)
				}()
				time.Sleep(200 * time.Millisecond)
				start := time.Now()
				if err := step(); err != nil {
					t.Fatalf("%s: %v", what, err)
				}
				took := time.Since(start)
				close(stop)
				t.Logf("MEASURE blocks=%s parked=%s, %s: took %s, a writer waited at most %s, a reader %s, %d statements failed",
					rows, parked, what, took.Round(time.Millisecond), (<-writes).Round(time.Millisecond), (<-reads).Round(time.Millisecond), fails.Load())
			}
			beside("the start", func() error { return store.RunMigrations(ctx, pool) })
			beside("the daemon's marks", func() error {
				_, err := store.SettleEmbedParked(ctx, pool)
				return err
			})
			beside("the daemon's indexes", func() error {
				_, err := store.SettleIndexes(ctx, pool, true, time.Minute)
				return err
			})
			var stands string
			if err := pool.QueryRow(ctx, `SELECT string_agg(relname || ' ' || pg_size_pretty(pg_relation_size(oid)), ', ' ORDER BY relname) FROM pg_class WHERE relname = ANY($1)`, m212Indexes).Scan(&stands); err != nil {
				t.Fatal(err)
			}
			t.Logf("MEASURE blocks=%s parked=%s: %s", rows, parked, stands)
		})
	}
}
