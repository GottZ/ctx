//go:build integration

package store_test

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

// TestFullTextPendingListMeasure (CTX_M215_STORES=12600,1000000) measures on a
// store of that many blocks what a limit of the pending lists of the two
// full-text indexes costs a write (the time of 1 200 stored blocks one by one,
// their WAL, the longest list), and the file of migration 215 over two full
// lists of 4 MB: how long it takes, and the longest wait of a writer and of a
// reader beside it. Measurement only; docs/operations.md "Migration 215"
// carries the numbers.
func TestFullTextPendingListMeasure(t *testing.T) {
	stores := os.Getenv("CTX_M215_STORES")
	if stores == "" {
		t.Skip("CTX_M215_STORES unset: measurement only")
	}
	ctx := context.Background()
	const texts = 4000
	for _, blocks := range strings.Split(stores, ",") {
		t.Run(blocks, func(t *testing.T) {
			pool := testdb.SetupTestDBUpTo(t, 214)
			testdb.StoreColumns(t, pool)
			m212Exec(t, pool, `CREATE EXTENSION IF NOT EXISTS pageinspect`, `CREATE TABLE texts (i INT PRIMARY KEY, body TEXT)`)
			i := -1
			if _, err := pool.CopyFrom(ctx, pgx.Identifier{"texts"}, []string{"i", "body"}, pgx.CopyFromFunc(func() ([]any, error) {
				if i++; i == texts {
					return nil, nil
				}
				return []any{i, unrankedText(uint64(i)|1<<43, 1200, "", 0)}, nil
			})); err != nil {
				t.Fatal(err)
			}
			m212Exec(t, pool,
				`DROP INDEX IF EXISTS idx_embedding_hnsw, idx_blocks_guard_keys, idx_trgm_title, idx_trgm_title_gist, idx_context_ts_de, idx_context_ts_en`,
				`ALTER TABLE context_blocks DISABLE TRIGGER USER`,
				fmt.Sprintf(`WITH v AS MATERIALIZED (SELECT i, to_tsvector('german', body) d, to_tsvector('english', body) e FROM texts)
				 INSERT INTO context_blocks (category, title, content, scope, type_name, metadata, ts_de, ts_en)
				   SELECT 'cat-' || g %% 20, 'block ' || g, 'x', 'private', 'knowledge', jsonb_build_object('pad', repeat('m', 260)), v.d, v.e
				     FROM generate_series(1, %s) g JOIN v ON v.i = g %% %d`, blocks, texts),
				`ALTER TABLE context_blocks ENABLE TRIGGER USER`,
				`CREATE INDEX idx_context_ts_de ON context_blocks USING gin (ts_de) WHERE type_name <> ALL (ARRAY['checkpoint'::text, 'system-meta'::text])`,
				`CREATE INDEX idx_context_ts_en ON context_blocks USING gin (ts_en) WHERE type_name <> ALL (ARRAY['checkpoint'::text, 'system-meta'::text])`,
				`VACUUM ANALYZE context_blocks`, `CHECKPOINT`)

			next := 0
			for _, options := range []string{"gin_pending_list_limit = 4096", "gin_pending_list_limit = 1024", "gin_pending_list_limit = 512", "gin_pending_list_limit = 256", "fastupdate = off"} {
				for _, idx := range []string{ftDe, ftEn} {
					m212Exec(t, pool, `ALTER INDEX `+idx+` RESET (gin_pending_list_limit, fastupdate)`, `ALTER INDEX `+idx+` SET (`+options+`)`,
						`SELECT gin_clean_pending_list('`+idx+`')`)
				}
				m212Exec(t, pool, `CHECKPOINT`)
				var before string
				if err := pool.QueryRow(ctx, `SELECT pg_current_wal_insert_lsn()::text`).Scan(&before); err != nil {
					t.Fatal(err)
				}
				var took []time.Duration
				longest := 0
				for range 1200 {
					next++
					text := unrankedText(uint64(next)|1<<44, 3000, "", 0)
					start := time.Now()
					if _, err := store.UpsertBlock(ctx, pool, "notes", fmt.Sprintf("late note %d", next), text,
						nil, nil, "private", true, store.SensitivityWrite{Value: backends.SensInternal}, "knowledge"); err != nil {
						t.Fatal(err)
					}
					took = append(took, time.Since(start))
					de, en := ftPending(t, pool)
					longest = max(longest, de, en)
				}
				var wal int64
				if err := pool.QueryRow(ctx, `SELECT pg_wal_lsn_diff(pg_current_wal_insert_lsn(), $1::text::pg_lsn)::bigint`, before).Scan(&wal); err != nil {
					t.Fatal(err)
				}
				slices.Sort(took)
				ms := func(d time.Duration) string { return fmt.Sprintf("%.1f ms", float64(d.Microseconds())/1000) }
				t.Logf("MEASURE blocks=%s %s: longest list %d pages; a store takes %s, 95 of 100 %s, 99 of 100 %s, the longest %s; %d kB of WAL each",
					blocks, options, longest, ms(took[600]), ms(took[1140]), ms(took[1188]), ms(took[1199]), wal/1024/1200)
			}

			// The file, over two lists as full as 4 MB let them grow.
			for _, idx := range []string{ftDe, ftEn} {
				m212Exec(t, pool, `ALTER INDEX `+idx+` RESET (gin_pending_list_limit, fastupdate)`)
			}
			ftFill(t, pool, 1<<20)
			de, en := ftPending(t, pool)
			stop := make(chan struct{})
			var fails atomic.Int64
			reads, writes := make(chan time.Duration, 1), make(chan time.Duration, 1)
			go func() {
				reads <- longestWait(ctx, pool, stop, `SELECT count(*) FROM (SELECT 1 FROM context_blocks WHERE scope = 'private' AND $1::int >= 0 LIMIT 10) x`, &fails)
			}()
			go func() {
				writes <- longestWait(ctx, pool, stop, `INSERT INTO context_blocks (category, title, content, scope) VALUES ('beside', 'written ' || $1::int, 'x', 'private')`, &fails)
			}()
			time.Sleep(200 * time.Millisecond)
			start := time.Now()
			if err := store.RunMigrations(ctx, pool); err != nil {
				t.Fatal(err)
			}
			took := time.Since(start)
			close(stop)
			t.Logf("MEASURE blocks=%s, the file over %d and %d pending pages: took %s, a writer waited at most %s, a reader %s, %d statements failed",
				blocks, de, en, took.Round(time.Millisecond), (<-writes).Round(time.Millisecond), (<-reads).Round(time.Millisecond), fails.Load())
			start = time.Now()
			for _, idx := range []string{ftDe, ftEn} {
				m212Exec(t, pool, `ALTER INDEX `+idx+` SET (gin_pending_list_limit = 1025)`)
			}
			t.Logf("MEASURE blocks=%s, the two ALTER INDEX alone: %s", blocks, time.Since(start).Round(time.Microsecond))
		})
	}
}
