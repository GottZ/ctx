//go:build integration

package store_test

import (
	"context"
	"fmt"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

// longestWait runs one statement again and again until stop closes and returns
// the longest of its answers.
func longestWait(ctx context.Context, pool *pgxpool.Pool, stop <-chan struct{}, sql string, fails *atomic.Int64) time.Duration {
	var longest time.Duration
	for i := 0; ; i++ {
		select {
		case <-stop:
			return longest
		case <-time.After(2 * time.Millisecond):
		}
		start := time.Now()
		if _, err := pool.Exec(ctx, sql, i); err != nil {
			fails.Add(1)
		}
		longest = max(longest, time.Since(start))
	}
}

// TestMigration210LockWindow measures the migration on stores of the given
// sizes (CTX_M210_ROWS, comma-separated; skipped without it), rows of about
// 1.5 KB of heap in 50 scopes and 20 categories: the whole start, and the
// longest wait of a writer and of a reader beside it. Each size once with the
// indexes built by the runner before the file and once with them built by the
// file, as behind another instance's index build. Measurement only; the header of the file
// and docs/operations.md "Migration 210" carry the numbers.
func TestMigration210LockWindow(t *testing.T) {
	sizes := os.Getenv("CTX_M210_ROWS")
	if sizes == "" {
		t.Skip("CTX_M210_ROWS unset: measurement only")
	}
	ctx := context.Background()
	for _, n := range strings.Split(sizes, ",") {
		for _, ahead := range []bool{true, false} {
			t.Run(fmt.Sprintf("rows=%s/built_ahead=%v", n, ahead), func(t *testing.T) {
				pool := testdb.SetupTestDBUpTo(t, 209)
				for _, s := range []string{
					`DROP INDEX IF EXISTS idx_embedding_hnsw`,
					`DROP INDEX IF EXISTS idx_blocks_guard_keys`,
					`ALTER TABLE context_blocks DISABLE TRIGGER USER`,
					`INSERT INTO context_blocks (category, title, content, scope, type_name, is_archived, metadata, created_at, updated_at, embedding_stale)
					   SELECT 'cat-' || g % 20, 'a title of an ordinary length for block ' || g, repeat('lorem ipsum dolor sit amet ', 40) || g, 'm210-' || g % 50,
					          CASE WHEN g % 7 = 3 THEN 'checkpoint' ELSE 'knowledge' END, g % 13 = 0, jsonb_build_object('pad', repeat('m', 260)),
					          now() - g * interval '1 second', now() - g * interval '1 second', g % 100 = 0
					     FROM generate_series(1, ` + n + `) g`,
					`ALTER TABLE context_blocks ENABLE TRIGGER USER`,
					`VACUUM ANALYZE context_blocks`,
				} {
					if _, err := pool.Exec(ctx, s); err != nil {
						t.Fatalf("%s: %v", s[:40], err)
					}
				}
				if _, err := store.ReconcileBlockCounts(ctx, pool, ""); err != nil && !strings.Contains(err.Error(), "type_name") {
					t.Fatal(err)
				}
				if !ahead {
					c, err := pool.Acquire(ctx)
					if err != nil {
						t.Fatal(err)
					}
					defer c.Release()
					defer func() { _, _ = c.Exec(ctx, `SELECT pg_advisory_unlock_all()`) }()
					if _, err := c.Exec(ctx, `SELECT pg_advisory_lock(hashtext('ctx:runtime_index'), hashtext('context_blocks'))`); err != nil {
						t.Fatal(err)
					}
				}
				stop := make(chan struct{})
				var fails atomic.Int64
				waits := make(chan [2]time.Duration, 1)
				go func() {
					read := make(chan time.Duration, 1)
					go func() {
						read <- longestWait(ctx, pool, stop, `SELECT count(*) FROM (SELECT 1 FROM context_blocks WHERE scope = 'm210-1' AND $1::int >= 0 LIMIT 10) x`, &fails)
					}()
					w := longestWait(ctx, pool, stop, `INSERT INTO context_blocks (category, title, content, scope) VALUES ('w', 'written ' || $1::int, 'x', 'm210-w')`, &fails)
					waits <- [2]time.Duration{w, <-read}
				}()
				time.Sleep(100 * time.Millisecond)
				start := time.Now()
				if err := store.RunMigrations(ctx, pool); err != nil {
					t.Fatalf("migrate: %v", err)
				}
				took := time.Since(start)
				close(stop)
				w := <-waits
				t.Logf("MEASURE rows=%s built ahead=%v: the start took %s, a writer waited at most %s, a reader %s, %d statements failed",
					n, ahead, took.Round(time.Millisecond), w[0].Round(time.Millisecond), w[1].Round(time.Millisecond), fails.Load())
			})
		}
	}
}

// TestRareScriptTitlesMeasure measures the write and the analysis of 40 titles of
// 70 characters of CJK Extension B (CTX_M210_TITLES=1; skipped without it), at 209
// and at 210. Only on the production image, whose cluster compares by glibc's
// strcoll (CTX_TEST_PG_IMAGE=pgvector-timescaledb:pg18), do the two differ.
func TestRareScriptTitlesMeasure(t *testing.T) {
	if os.Getenv("CTX_M210_TITLES") == "" {
		t.Skip("CTX_M210_TITLES unset: measurement only")
	}
	ctx := context.Background()
	for _, version := range []int{209, 210} {
		pool := testdb.SetupTestDBUpTo(t, version)
		start := time.Now()
		for i := range 40 {
			title := []rune(strings.Repeat("\U00020000", 70))
			title[69-i%40] = rune(0x20001 + i*7)
			if _, err := pool.Exec(ctx, `INSERT INTO context_blocks (category, title, content, scope) VALUES ('c', $1, 'x', 's')`, string(title)); err != nil {
				t.Fatal(err)
			}
		}
		wrote := time.Since(start)
		start = time.Now()
		if _, err := pool.Exec(ctx, `ANALYZE context_blocks`); err != nil {
			t.Fatal(err)
		}
		t.Logf("MEASURE at %d: 40 titles written in %s, analysed in %s", version, wrote.Round(time.Millisecond), time.Since(start).Round(time.Millisecond))
	}
}
