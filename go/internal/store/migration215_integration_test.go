//go:build integration

// Migration 215 (issue #342): the pending lists of the two full-text indexes
// end at 1 MB. What the file sets and what it leaves alone, whom it waits for,
// and the plan of a search beside two full lists.
//
//	go test -tags=integration ./internal/store/ -run 'TestMigration215|TestFullTextPendingList' -count=1 -v
package store_test

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/blocktype"
	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
	"github.com/GottZ/ctx/migrations"
)

const (
	ftDe = "idx_context_ts_de"
	ftEn = "idx_context_ts_en"
)

// ftPending is the number of pages in the pending list of each of the two
// full-text indexes.
func ftPending(t *testing.T, pool *pgxpool.Pool) (de, en int) {
	t.Helper()
	if err := pool.QueryRow(context.Background(), `SELECT (public.gin_metapage_info(public.get_raw_page('idx_context_ts_de', 0))).n_pending_pages,
		(public.gin_metapage_info(public.get_raw_page('idx_context_ts_en', 0))).n_pending_pages`).Scan(&de, &en); err != nil {
		t.Fatal(err)
	}
	return de, en
}

// ftOptions is what the two indexes have as storage parameters.
func ftOptions(t *testing.T, pool *pgxpool.Pool) map[string]string {
	t.Helper()
	rows, err := pool.Query(context.Background(), `SELECT relname::text, COALESCE(array_to_string(reloptions, ','), '') FROM pg_class
		WHERE relname = ANY($1) AND relnamespace = 'public'::regnamespace`, []string{ftDe, ftEn})
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	got := map[string]string{}
	for rows.Next() {
		var name, options string
		if err := rows.Scan(&name, &options); err != nil {
			t.Fatal(err)
		}
		got[name] = options
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return got
}

// ftFill stores ranked blocks one by one, as a client does, until both lists
// hold three quarters of what the limit in force lets them grow to. (Full to the
// last page they are for one write only, which has them sorted in.)
func ftFill(t *testing.T, pool *pgxpool.Pool, from int) (next int) {
	t.Helper()
	ctx := context.Background()
	var full int
	if err := pool.QueryRow(ctx, `SELECT COALESCE((SELECT split_part(o, '=', 2)::int FROM pg_class c, unnest(c.reloptions) o
		 WHERE c.relname = 'idx_context_ts_de' AND o LIKE 'gin_pending_list_limit=%'),
		(SELECT setting::int FROM pg_settings WHERE name = 'gin_pending_list_limit')) / 8`).Scan(&full); err != nil {
		t.Fatal(err)
	}
	for i := from; i < from+5000; i++ {
		if _, err := store.UpsertBlock(ctx, pool, "notes", fmt.Sprintf("late note %d", i), unrankedText(uint64(i)|1<<41, 6000, "", 0),
			nil, nil, "private", true, store.SensitivityWrite{Value: backends.SensInternal}, "knowledge"); err != nil {
			t.Fatal(err)
		}
		if de, en := ftPending(t, pool); de >= full*3/4 && en >= full*3/4 {
			t.Logf("%d blocks stored: %d and %d pages pending, of at most %d", i-from+1, de, en, full)
			return i + 1
		}
	}
	t.Fatal("the lists did not fill")
	return 0
}

// ftStore is a store in which the scan of context_blocks costs the planner what
// it costs on the one of issue #342 (12 600 blocks, about 2 300 points): 1 200
// ranked blocks with text, 20 of them with unrankedTerm, among 11 400 rows of a
// type a search leaves out, narrow but for their metadata.
func ftStore(ctx context.Context, pool *pgxpool.Pool) error {
	if _, err := pool.Exec(ctx, `CREATE EXTENSION IF NOT EXISTS pageinspect;
		INSERT INTO context_blocks (category, title, content, scope, type_name, metadata)
		SELECT 'compaction-checkpoints', 'part ' || g, 'x', 'private', 'checkpoint',
		       jsonb_build_object('pad', (SELECT string_agg(md5(g::text || i), '') FROM generate_series(1, 30) i))
		  FROM generate_series(1, 11400) g`); err != nil {
		return err
	}
	i := 0
	if _, err := pool.CopyFrom(ctx, pgx.Identifier{"context_blocks"}, []string{"category", "title", "content", "scope", "type_name"},
		pgx.CopyFromFunc(func() ([]any, error) {
			if i++; i > 1200 {
				return nil, nil
			}
			times := 0
			if i%60 == 0 {
				times = 3
			}
			return []any{"notes", fmt.Sprintf("note %d", i), unrankedText(uint64(i)|1<<42, 6000, unrankedTerm, times), "private", "knowledge"}, nil
		})); err != nil {
		return err
	}
	_, err := pool.Exec(ctx, `VACUUM ANALYZE context_blocks`)
	return err
}

// TestFullTextPendingListLeavesThePlan: a full-text search that leaves the
// never-ranked types out goes through the two full-text indexes also while
// their pending lists are three quarters full. Without migration 215 the lists grow to 4 MB
// each, and the planner takes the scan of the whole table for the cheaper way,
// which reads the text vectors of every ranked block. The statement is explained
// as it stands: the planner settings a search runs it under hold the plan beside
// longer lists as well (TestSearchRankedFullTextFrequentWord).
func TestFullTextPendingListLeavesThePlan(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	pool := testdb.SetupSeededTestDB(t, "i342m-pending", ftStore)
	ctx := context.Background()
	reg := blocktype.NewRegistry()
	reg.Boot(ctx, pool)
	sql, args := store.SearchBlocksSQLForTest(store.SearchBlocksParams{
		Query: unrankedTerm, ReadScopes: []string{"private"}, Limit: store.SearchDefaultLimit, Compact: true,
		ProbeNext: true, TypesExclude: store.SearchTypesExclude(reg.Snapshot(), true, unrankedTerm, nil, nil),
	})
	explain := map[string]func(*testing.T, *pgxpool.Pool, string, ...any) testdb.PlanCost{"custom": testdb.ExplainCustom, "generic": testdb.ExplainGeneric}

	empty := map[string]int64{}
	for name, run := range explain {
		empty[name] = run(t, pool, sql, args...).Buffers
	}
	ftFill(t, pool, 0)
	de, en := ftPending(t, pool)
	for name, run := range explain {
		got := run(t, pool, sql, args...)
		t.Logf("%s plan: %d buffers with empty lists, %d (%.1f ms) with %d and %d pages pending", name, empty[name], got.Buffers, got.ExecMs, de, en)
		for _, idx := range []string{ftDe, ftEn} {
			if !strings.Contains(got.Plan, `"Index Name": "`+idx+`"`) {
				t.Errorf("%s plan beside %d and %d pending pages does not use %s", name, de, en, idx)
			}
		}
		// The lists themselves are read, the vectors of the store are not.
		if bound := empty[name] + 2*int64(de+en); got.Buffers > bound {
			t.Errorf("%s plan: %d buffers, more than %d", name, got.Buffers, bound)
		}
	}
}

// TestMigration215: the file bounds both lists and empties them, sets nothing
// an operator has decided, and finds nothing to do a second time.
func TestMigration215(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	ctx := context.Background()
	file, err := migrations.FS.ReadFile("215_fulltext_pending_list.sql")
	if err != nil {
		t.Fatal(err)
	}
	const set = "gin_pending_list_limit=1024"
	hits := func(t *testing.T, pool *pgxpool.Pool) (n int) {
		t.Helper()
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM context_blocks WHERE type_name <> ALL (ARRAY['checkpoint', 'system-meta'])
			AND (ts_de @@ plainto_tsquery('german', 'late note') OR ts_en @@ plainto_tsquery('english', 'late note'))`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}

	t.Run("a store with full lists", func(t *testing.T) {
		pool := testdb.SetupTestDBUpTo(t, 214)
		testdb.StoreColumns(t, pool)
		m212Exec(t, pool, `CREATE EXTENSION IF NOT EXISTS pageinspect`)
		stored := ftFill(t, pool, 0)
		if err := store.RunMigrations(ctx, pool); err != nil {
			t.Fatal(err)
		}
		if got, want := ftOptions(t, pool), (map[string]string{ftDe: set, ftEn: set}); !maps.Equal(got, want) {
			t.Errorf("options %v, want %v", got, want)
		}
		if de, en := ftPending(t, pool); de != 0 || en != 0 {
			t.Errorf("%d and %d pages pending after the file, want none", de, en)
		}
		if got := hits(t, pool); got != stored {
			t.Errorf("a search finds %d of %d blocks", got, stored)
		}
		// Again beside a transaction that has the indexes: it asks for nothing.
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback(ctx) }()
		if _, err := tx.Exec(ctx, `SELECT count(*) FROM context_blocks WHERE title = 'x'`); err != nil {
			t.Fatal(err)
		}
		start := time.Now()
		m212Exec(t, pool, string(file))
		if took := time.Since(start); took > time.Second {
			t.Errorf("the second run took %s: it asked for a lock", took)
		}
	})

	for _, tc := range []struct {
		name   string
		before []string
		want   map[string]string
	}{
		{"an operator's limit and an index without a list stay",
			[]string{`ALTER INDEX idx_context_ts_de SET (gin_pending_list_limit = 256)`, `ALTER INDEX idx_context_ts_en SET (fastupdate = off)`},
			map[string]string{ftDe: "gin_pending_list_limit=256", ftEn: "fastupdate=off"}},
		{"one of the two",
			[]string{`ALTER INDEX idx_context_ts_en SET (gin_pending_list_limit = 8192)`},
			map[string]string{ftDe: set, ftEn: "gin_pending_list_limit=8192"}},
		{"a list turned on by name has no limit yet", []string{`ALTER INDEX idx_context_ts_de SET (fastupdate = on)`},
			map[string]string{ftDe: "fastupdate=on," + set, ftEn: set}},
		{"a missing index", []string{`DROP INDEX idx_context_ts_de`}, map[string]string{ftEn: set}},
		{"no GIN index under the name",
			[]string{`DROP INDEX idx_context_ts_en`, `CREATE INDEX idx_context_ts_en ON context_blocks (scope)`},
			map[string]string{ftDe: set, ftEn: ""}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pool := testdb.SetupTestDBUpTo(t, 214)
			testdb.StoreColumns(t, pool)
			m212Exec(t, pool, tc.before...)
			if err := store.RunMigrations(ctx, pool); err != nil {
				t.Fatal(err)
			}
			if got := ftOptions(t, pool); !maps.Equal(got, tc.want) {
				t.Errorf("options %v, want %v", got, tc.want)
			}
		})
	}

	t.Run("the server's lower limit stays", func(t *testing.T) {
		pool := testdb.SetupTestDBUpTo(t, 214)
		testdb.StoreColumns(t, pool)
		m212Exec(t, pool, `DO $$ BEGIN EXECUTE format('ALTER DATABASE %I SET gin_pending_list_limit = ''512kB''', current_database()); END $$`)
		pool.Reset() // the setting is a new session's
		if err := store.RunMigrations(ctx, pool); err != nil {
			t.Fatal(err)
		}
		if got, want := ftOptions(t, pool), (map[string]string{ftDe: "", ftEn: ""}); !maps.Equal(got, want) {
			t.Errorf("options %v, want %v", got, want)
		}
	})
}

// TestMigration215BesideOthers: the file goes through beside a dump, waits for a
// transaction that has planned a statement on context_blocks, 3 s and no longer,
// has an autovacuum give way, and ends in no deadlock beside one that takes the
// two indexes in the other order.
func TestMigration215BesideOthers(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	ctx := context.Background()
	start := func(t *testing.T, stmts ...string) (*pgxpool.Pool, func(sql string) error) {
		t.Helper()
		pool := testdb.SetupTestDBUpTo(t, 214)
		testdb.StoreColumns(t, pool)
		conn, err := pool.Acquire(ctx)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(conn.Release)
		run := func(sql string) error {
			_, err := conn.Exec(ctx, sql)
			return err
		}
		t.Cleanup(func() { _ = run(`ROLLBACK`) }) // before the release
		for _, s := range stmts {
			if err := run(s); err != nil {
				t.Fatal(err)
			}
		}
		return pool, run
	}
	bounded := func(t *testing.T, pool *pgxpool.Pool) bool {
		t.Helper()
		got := ftOptions(t, pool)
		return strings.HasPrefix(got[ftDe], "gin_pending") && strings.HasPrefix(got[ftEn], "gin_pending")
	}

	t.Run("a dump", func(t *testing.T) {
		// What pg_dump runs for a table: its lock, and the copy.
		pool, _ := start(t, `BEGIN ISOLATION LEVEL REPEATABLE READ READ ONLY`, `LOCK TABLE context_blocks IN ACCESS SHARE MODE`,
			`COPY context_blocks (id, title) TO STDOUT`)
		began := time.Now()
		// This file alone: a later one that adds a column to context_blocks
		// (219) waits for a dump, as any ALTER TABLE does.
		if err := store.RunMigrationsUpTo(ctx, pool, 215); err != nil {
			t.Fatal(err)
		}
		if took := time.Since(began); took > time.Second || !bounded(t, pool) {
			t.Errorf("the file took %s beside a dump, options %v", took, ftOptions(t, pool))
		}
	})

	t.Run("an open reader", func(t *testing.T) {
		pool, run := start(t, `BEGIN`, `SELECT count(*) FROM context_blocks WHERE title = 'x'`)
		took, waited := testdb.MeasureWait(t, m18xLockTimeout, func() (_, _ time.Duration) {
			since, began := testdb.ServerClock(t, pool), time.Now()
			err := store.RunMigrations(ctx, pool)
			took := time.Since(began)
			var pgErr *pgconn.PgError
			if !errors.As(err, &pgErr) || pgErr.Code != "55P03" {
				t.Fatalf("the file beside an open reader: %v, want 55P03", err)
			}
			if took > 6*time.Second {
				t.Errorf("it gave up after %s, want about %s", took, m18xLockTimeout)
			}
			return took, since()
		})
		if took < m18xLockTimeout {
			t.Errorf("it gave up after %s, %s by the server's clock, want about %s and no less", took, waited, m18xLockTimeout)
		}
		if got := ftOptions(t, pool); got[ftDe] != "" || got[ftEn] != "" {
			t.Errorf("the refused file left %v", got)
		}
		if err := run(`COMMIT`); err != nil {
			t.Fatal(err)
		}
		if err := store.RunMigrations(ctx, pool); err != nil || !bounded(t, pool) {
			t.Errorf("the next start: %v, %v", err, ftOptions(t, pool))
		}
	})

	t.Run("an autovacuum", func(t *testing.T) {
		pool := testdb.SetupTestDBUpTo(t, 214)
		testdb.StoreColumns(t, pool)
		// One page, then a pause: it runs for as long as the test does.
		m212Exec(t, pool,
			`INSERT INTO context_blocks (category, title, content, scope, type_name, metadata) SELECT 'c', 'v ' || g, 'x', 'private', 'checkpoint', jsonb_build_object('pad', repeat(md5(g::text), 20)) FROM generate_series(1, 4000) g`,
			`ALTER TABLE context_blocks SET (autovacuum_vacuum_cost_delay = 100, autovacuum_vacuum_cost_limit = 1, autovacuum_vacuum_threshold = 1, autovacuum_vacuum_scale_factor = 0, autovacuum_analyze_threshold = 1000000000)`,
			`ALTER SYSTEM SET autovacuum_naptime = '1s'`, `SELECT pg_reload_conf()`,
			`UPDATE context_blocks SET metadata = metadata || '{"written": true}'`)
		defer m212Exec(t, pool, `ALTER SYSTEM RESET autovacuum_naptime`, `SELECT pg_reload_conf()`)
		for end := time.Now().Add(time.Minute); ; time.Sleep(50 * time.Millisecond) {
			var held bool
			if err := pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_locks l JOIN pg_stat_activity a ON a.pid = l.pid
				WHERE a.backend_type = 'autovacuum worker' AND l.granted AND l.relation = 'idx_context_ts_de'::regclass)`).Scan(&held); err != nil {
				t.Fatal(err)
			}
			if held {
				break
			}
			if time.Now().After(end) {
				t.Fatal("no autovacuum of context_blocks came")
			}
		}
		began := time.Now()
		if err := store.RunMigrations(ctx, pool); err != nil {
			t.Fatalf("the file beside an autovacuum: %v after %s", err, time.Since(began).Round(time.Millisecond))
		}
		if took := time.Since(began); took < 900*time.Millisecond || !bounded(t, pool) {
			t.Errorf("the file took %s: it did not meet the autovacuum; options %v", took, ftOptions(t, pool))
		}
	})

	t.Run("the other order", func(t *testing.T) {
		// A cached plan locks the indexes it scans, as it comes to them, and no
		// other one. This reader has the index the file takes second, and asks for
		// the first one while the file is at it.
		pool, run := start(t, `SET enable_seqscan = off`)
		var first, second string
		if err := pool.QueryRow(ctx, `SELECT min(c.oid)::regclass::text, max(c.oid)::regclass::text FROM pg_class c WHERE relname = ANY($1)`,
			[]string{ftDe, ftEn}).Scan(&first, &second); err != nil {
			t.Fatal(err)
		}
		for _, idx := range []string{first, second} {
			for _, s := range []string{
				`PREPARE by_` + idx + ` AS SELECT count(*) FROM context_blocks WHERE ` + strings.TrimPrefix(idx, "idx_context_") + ` @@ 'x'::tsquery AND type_name <> ALL (ARRAY['checkpoint'::text, 'system-meta'::text])`,
				`EXECUTE by_` + idx, // the plan
			} {
				if err := run(s); err != nil {
					t.Fatal(err)
				}
			}
		}
		for _, s := range []string{`BEGIN`, `EXECUTE by_` + second} {
			if err := run(s); err != nil {
				t.Fatal(err)
			}
		}
		var held string
		if err := pool.QueryRow(ctx, `SELECT string_agg(relation::regclass::text, ' ') FROM pg_locks WHERE locktype = 'relation' AND relation IN ($1::regclass, $2::regclass)`,
			first, second).Scan(&held); err != nil || held != second {
			t.Fatalf("the reader holds %q (%v), want %s alone", held, err, second)
		}
		done := make(chan error, 1)
		go func() { done <- store.RunMigrations(ctx, pool) }()
		time.Sleep(500 * time.Millisecond) // some rounds of the file
		if err := run(`EXECUTE by_` + first); err != nil {
			t.Fatalf("the reader: %v", err)
		}
		if err := run(`COMMIT`); err != nil {
			t.Fatal(err)
		}
		if err := <-done; err != nil || !bounded(t, pool) {
			t.Fatalf("the file: %v, options %v", err, ftOptions(t, pool))
		}
	})
}
