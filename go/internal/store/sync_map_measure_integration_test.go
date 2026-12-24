//go:build integration

package store_test

import (
	"context"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

// TestSyncMapReadsMeasure measures the reads of a project's mappings (issue
// #509) at the sizes CTX_M213_MAPPINGS names (skipped without it), a fifth of
// them issues and the rest comments: the two candidate lists of a push that has
// nothing to send and of one with 500 local writes, the gated count and the
// first page of the gated and of the flagged list, 200 gated and 200 flagged.
// Then what a write of a block costs that has a mapping and of one that has
// none. With the lists of a push the two reads of what it leaves unsent (issue
// #839), at the end also with every mapping ahead. Measurement only.
//
//	CTX_TEST_PG_IMAGE=pgvector-timescaledb:pg18 CTX_M213_MAPPINGS=100000,1000000 go test -tags=integration ./internal/store/ -run TestSyncMapReadsMeasure -count=1 -v -timeout 60m
func TestSyncMapReadsMeasure(t *testing.T) {
	sizes := os.Getenv("CTX_M213_MAPPINGS")
	if sizes == "" {
		t.Skip("CTX_M213_MAPPINGS unset: measurement only")
	}
	ctx := context.Background()
	for size := range strings.SplitSeq(sizes, ",") {
		t.Run(size, func(t *testing.T) {
			pool := testdb.SetupTestDB(t)
			if draft := os.Getenv("CTX_M213_DRAFT"); draft != "" {
				sql, err := os.ReadFile(draft)
				if err != nil {
					t.Fatal(err)
				}
				syncMapExec(t, pool, string(sql))
			}
			project := seedSyncMaps(t, pool, "m213m", size)
			one := onePool(t, pool)
			read := func(what string, f func() (int, error)) {
				t.Helper()
				var took []time.Duration
				var bufs int64
				var n int
				for range 5 {
					before := syncMapBuffers(t, one)
					start := time.Now()
					var err error
					if n, err = f(); err != nil {
						t.Fatalf("%s: %v", what, err)
					}
					took = append(took, time.Since(start))
					bufs = syncMapBuffers(t, one) - before
				}
				slices.Sort(took)
				t.Logf("MEASURE mappings=%s, %s: %d rows, %d buffers, %s", size, what, n, bufs, took[len(took)/2].Round(10*time.Microsecond))
			}
			lists := func(what string) {
				read("the issue candidates, "+what, func() (int, error) {
					c, err := store.ListIssuePushCandidates(ctx, one, project, 500)
					return len(c), err
				})
				read("the comment candidates, "+what, func() (int, error) {
					c, err := store.ListCommentPushCandidates(ctx, one, project, 500)
					return len(c), err
				})
			}
			left := func(what string) {
				read("the refused, "+what, func() (int, error) {
					r, err := store.ListRefusedPushes(ctx, one, project, nil, 500)
					return len(r), err
				})
				read("the count of what a push left, "+what, func() (int, error) {
					l, err := store.CountPushLeft(ctx, one, project, nil)
					return l.Rest + l.Refused + l.NoIssue + l.Gated, err
				})
			}
			lists("nothing to send")
			left("nothing to send")
			syncMapExec(t, pool, `UPDATE context_blocks SET updated_at = now() + interval '1 hour' WHERE id IN (
				(SELECT block_id FROM context_project_sync_map WHERE entity_kind = 'issue' ORDER BY block_id LIMIT 500) UNION ALL
				(SELECT block_id FROM context_project_sync_map WHERE entity_kind = 'comment' ORDER BY block_id LIMIT 500))`)
			lists("500 local writes")
			left("1000 local writes")
			read("the gated count", func() (int, error) { return store.GatedCount(ctx, one, project, "m213m") })
			read("a page of the gated", func() (int, error) {
				m, err := store.ListGatedSyncMaps(ctx, one, project, "m213m", "", 50)
				return len(m), err
			})
			read("the conflict count", func() (int, error) { return store.ConflictCount(ctx, one, project) })
			read("a page of the flagged", func() (int, error) {
				m, err := store.ListFlaggedSyncMaps(ctx, one, project, "m213m", "", 50)
				return len(m), err
			})
			// A write as store.UpdateBlock's, the text and updated_at, by turns with
			// and without the trigger of the mark (none before migration 213).
			for _, w := range []struct{ what, scope string }{{"a mapped block", "m213m"}, {"a block without a mapping", "m213m-n"}} {
				var with, without time.Duration
				const turns, rows = 8, 1000
				for turn := range 2 * turns {
					mark := "ENABLE"
					if turn%2 == 1 {
						mark = "DISABLE"
					}
					syncMapExec(t, pool, `DO $$ BEGIN IF EXISTS (SELECT 1 FROM pg_trigger WHERE tgname = 'trg_block_sync_ahead') THEN
						ALTER TABLE context_blocks `+mark+` TRIGGER trg_block_sync_ahead; END IF; END $$`)
					start := time.Now()
					syncMapExec(t, pool, `DO $$ DECLARE i uuid; BEGIN
						FOR i IN SELECT id FROM context_blocks WHERE scope = '`+w.scope+`' ORDER BY id DESC LIMIT `+strconv.Itoa(rows)+` LOOP
							UPDATE context_blocks SET content = content || '.', updated_at = clock_timestamp() WHERE id = i;
						END LOOP; END $$`)
					if took := time.Since(start); mark == "ENABLE" {
						with += took
					} else {
						without += took
					}
				}
				t.Logf("MEASURE mappings=%s, a write of %s: %s with the trigger, %s without it", size, w.what,
					(with / (turns * rows)).Round(100*time.Nanosecond), (without / (turns * rows)).Round(100*time.Nanosecond))
			}
			// As after a bulk of local writes no push has come to yet.
			syncMapExec(t, pool, `UPDATE context_project_sync_map SET synced_at = '-infinity'`, `VACUUM ANALYZE context_project_sync_map`)
			lists("every mapping ahead")
			left("every mapping ahead")
		})
	}
}

// TestMigration213LockWindow measures the migration on stores of the given
// sizes (CTX_M213_STORES, "mappings" separated by commas, each with 5 000 blocks
// without one; skipped without it): the start, the daemon's marks and its
// indexes behind it, and beside each of the three the longest wait of a writer
// of a mapped block and of a reader of the mappings. Measurement only;
// docs/operations.md "Migration 213" carries the numbers.
func TestMigration213LockWindow(t *testing.T) {
	stores := os.Getenv("CTX_M213_STORES")
	if stores == "" {
		t.Skip("CTX_M213_STORES unset: measurement only")
	}
	ctx := context.Background()
	for rows := range strings.SplitSeq(stores, ",") {
		t.Run(rows, func(t *testing.T) {
			pool := testdb.SetupTestDBUpTo(t, 212)
			project := seedSyncMaps(t, pool, "m213m", rows)
			beside := func(what string, step func() error) {
				t.Helper()
				stop := make(chan struct{})
				var fails atomic.Int64
				reads, writes := make(chan time.Duration, 1), make(chan time.Duration, 1)
				go func() {
					reads <- longestWait(ctx, pool, stop, `SELECT count(*) FROM context_project_sync_map WHERE project_id = '`+project+`' AND conflict AND $1::int >= 0`, &fails)
				}()
				go func() {
					writes <- longestWait(ctx, pool, stop, `UPDATE context_blocks SET content = content || $1::int, updated_at = now() WHERE id = (SELECT id FROM context_blocks WHERE scope = 'm213m' ORDER BY id DESC LIMIT 1)`, &fails)
				}()
				time.Sleep(200 * time.Millisecond)
				start := time.Now()
				err := step()
				took := time.Since(start)
				// Both have ended before a step that failed ends the test.
				close(stop)
				wrote, read := <-writes, <-reads
				if err != nil {
					t.Fatalf("%s: %v", what, err)
				}
				t.Logf("MEASURE mappings=%s, %s: took %s, a writer waited at most %s, a reader %s, %d statements failed",
					rows, what, took.Round(time.Millisecond), wrote.Round(time.Millisecond), read.Round(time.Millisecond), fails.Load())
			}
			beside("the start", func() error { return store.RunMigrations(ctx, pool) })
			beside("the daemon's marks", func() error {
				// The writer of beside holds a mapping now and then, which the step passes over.
				_, err := store.SettleSyncMapAhead(ctx, pool)
				if err != nil {
					_, err = store.SettleSyncMapAhead(ctx, pool)
				}
				return err
			})
			beside("the marks, all right by now", func() error {
				_, err := store.SettleSyncMapAhead(ctx, pool)
				return err
			})
			beside("the daemon's indexes", func() error {
				_, err := store.SettleIndexes(ctx, pool, true, time.Minute)
				return err
			})
			var stands string
			if err := pool.QueryRow(ctx, `SELECT string_agg(relname || ' ' || pg_size_pretty(pg_relation_size(oid)), ', ' ORDER BY relname) FROM pg_class WHERE relname = ANY($1)`, append([]string{"context_project_sync_map"}, m213Indexes...)).Scan(&stands); err != nil {
				t.Fatal(err)
			}
			t.Logf("MEASURE mappings=%s: %s", rows, stands)
		})
	}
}

func syncMapExec(t *testing.T, pool *pgxpool.Pool, stmts ...string) {
	t.Helper()
	for _, s := range stmts {
		if _, err := pool.Exec(context.Background(), s); err != nil {
			t.Fatalf("%.80s: %v", s, err)
		}
	}
}

// seedSyncMaps makes a project of n mappings in the scope, every fifth an
// issue, all in sync but 200 behind the gate and 200 flagged, and 5 000 blocks
// without a mapping in scope-n.
func seedSyncMaps(t *testing.T, pool *pgxpool.Pool, scope, n string) (project string) {
	t.Helper()
	syncMapExec(t, pool,
		`DROP INDEX IF EXISTS idx_embedding_hnsw`,
		`DROP INDEX IF EXISTS idx_blocks_guard_keys`,
		`INSERT INTO context_tenant_scopes (scope, tenant_id) SELECT '`+scope+`', id FROM context_tenants ORDER BY created_at LIMIT 1 ON CONFLICT DO NOTHING`,
		`INSERT INTO context_projects (tenant_id, scope, identity) SELECT tenant_id, scope, '`+scope+`' FROM context_tenant_scopes WHERE scope = '`+scope+`'`,
		`SET session_replication_role = replica;
		 INSERT INTO context_blocks (id, category, title, content, scope, type_name, metadata, created_at, updated_at)
		   SELECT uuidv7((g - `+n+`) * interval '1 second'), 'issues', '#' || g, repeat('lorem ipsum dolor sit amet ', 20) || g, '`+scope+`',
		          CASE WHEN g % 5 = 0 THEN 'issue' ELSE 'comment' END, jsonb_build_object('g', g), now() - g * interval '1 second', now() - g * interval '1 second'
		     FROM generate_series(1, `+n+`) g;
		 INSERT INTO context_blocks (category, title, content, scope, created_at, updated_at)
		   SELECT 'c', 'plain ' || g, repeat('lorem ipsum dolor sit amet ', 20) || g, '`+scope+`-n', now(), now() FROM generate_series(1, 5000) g;
		 INSERT INTO context_project_sync_map (project_id, entity_kind, forge_id, block_id, base_hash, conflict, synced_at, forge_updated_at, metadata)
		   SELECT p.id, b.type_name, (b.metadata->>'g')::bigint, b.id, repeat('a', 64), (b.metadata->>'g')::int BETWEEN 201 AND 400,
		          CASE WHEN (b.metadata->>'g')::int <= 200 THEN 'infinity' ELSE b.updated_at END, b.updated_at,
		          jsonb_build_object('base_fields', jsonb_build_object('body', repeat('lorem ipsum ', 20)))
		     FROM context_blocks b JOIN context_projects p ON p.scope = b.scope WHERE b.scope = '`+scope+`';
		 SET session_replication_role = origin`)
	var marked bool
	if err := pool.QueryRow(context.Background(), `SELECT EXISTS (SELECT 1 FROM pg_attribute WHERE attrelid = 'context_project_sync_map'::regclass AND attname = 'ahead')`).Scan(&marked); err != nil {
		t.Fatal(err)
	}
	if marked {
		start := time.Now()
		syncMapExec(t, pool, `UPDATE context_project_sync_map SET ahead = true`)
		t.Logf("MEASURE mappings=%s: every mark set anew in %s", n, time.Since(start).Round(time.Millisecond))
	}
	syncMapExec(t, pool, `VACUUM ANALYZE context_blocks`, `VACUUM ANALYZE context_project_sync_map`)
	if err := pool.QueryRow(context.Background(), `SELECT id::text FROM context_projects WHERE scope = $1`, scope).Scan(&project); err != nil {
		t.Fatal(err)
	}
	return project
}

// onePool is a pool of one connection on pool's database.
func onePool(t *testing.T, pool *pgxpool.Pool) *pgxpool.Pool {
	t.Helper()
	cfg := pool.Config()
	cfg.MaxConns, cfg.MinConns = 1, 0
	one, err := pgxpool.NewWithConfig(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(one.Close)
	return one
}

// syncMapBuffers is the count of buffers the connection of one has read of the
// tables of a push listing, their indexes and TOAST included.
func syncMapBuffers(t *testing.T, one *pgxpool.Pool) (n int64) {
	t.Helper()
	syncMapExec(t, one, `SELECT pg_stat_force_next_flush()`, `SELECT pg_stat_clear_snapshot()`)
	if err := one.QueryRow(context.Background(), `SELECT sum(COALESCE(heap_blks_read + heap_blks_hit, 0) + COALESCE(idx_blks_read + idx_blks_hit, 0)
		+ COALESCE(toast_blks_read + toast_blks_hit, 0) + COALESCE(tidx_blks_read + tidx_blks_hit, 0))::bigint
		FROM pg_statio_user_tables WHERE relname IN ('context_project_sync_map', 'context_blocks', 'context_projects')`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}
