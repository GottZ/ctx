//go:build integration

// Migration 210 (issues #525, #536, #619), the indexes it retires, and the ones
// the daemon builds (schema_indexes.go).
//
//	go test -tags=integration -p 1 ./internal/store/ -run 'TestMigration210|TestSettleIndexes' -count=1 -v
package store_test

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

// m210Seed stores n blocks over three scopes, four categories and three types,
// every seventh archived, one of them unfolded in the delta table.
func m210Seed(t *testing.T, pool *pgxpool.Pool, n int) {
	t.Helper()
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `INSERT INTO context_blocks (category, title, content, scope, type_name, is_archived)
		SELECT 'cat-' || i % 4, 'title ' || i, 'body ' || i, (ARRAY['m210-a', 'm210-b', 'm210-c'])[i % 3 + 1],
		       (ARRAY['knowledge', 'reference', 'issue'])[i % 5 % 3 + 1], i % 7 = 0
		  FROM generate_series(1, $1) i`, n); err != nil {
		t.Fatalf("seed: %v", err)
	}
	if _, err := store.FoldBlockCountDeltas(ctx, pool); err != nil && !strings.Contains(err.Error(), "type_name") {
		t.Fatalf("fold: %v", err)
	}
}

type indexRow struct {
	def   string
	valid bool
	oid   uint32
}

func readIndexes(t *testing.T, pool *pgxpool.Pool, names ...string) map[string]indexRow {
	t.Helper()
	rows, err := pool.Query(context.Background(), `SELECT c.relname, pg_get_indexdef(c.oid), i.indisvalid, c.oid
		FROM pg_index i JOIN pg_class c ON c.oid = i.indexrelid JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE n.nspname = 'public' AND c.relname = ANY($1)`, names)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]indexRow{}
	for rows.Next() {
		var name string
		var r indexRow
		if err := rows.Scan(&name, &r.def, &r.valid, &r.oid); err != nil {
			t.Fatal(err)
		}
		out[name] = r
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

var m210Built = []string{"uq_blocks_identity", "idx_embedding_stale_type_scope", "idx_blobs_scope_updated"}

var m210Retired = []string{"uq_context_category_title_scope", "idx_blocks_dream_keywords_pending"}

// m210Def is the definition of one of m210Built.
func m210Def(name string) string {
	for _, x := range store.LeftOutIndexesForTest() {
		if x[0] == name {
			return x[1]
		}
	}
	return store.BlockIdentityDefForTest
}

// settle is one pass of the daemon's index step.
func settle(t *testing.T, pool *pgxpool.Pool, build bool, want int) {
	t.Helper()
	if n, err := store.SettleIndexes(context.Background(), pool, build, 0); n != want || err != nil {
		t.Fatalf("settled %d indexes, %v; want %d", n, err, want)
	}
}

// wantMigrated210 checks what every way to 210 ends with: the three indexes
// valid with their definitions, the retired ones gone, and counters by type
// that a real count finds without drift.
func wantMigrated210(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	ctx := context.Background()
	got := readIndexes(t, pool, append(slices.Clone(m210Built), m210Retired...)...)
	for _, name := range m210Built {
		if r := got[name]; !r.valid || r.def != m210Def(name) {
			t.Errorf("%s: valid=%v, definition\n %s\nwant\n %s", name, r.valid, r.def, m210Def(name))
		}
	}
	for _, name := range m210Retired {
		if _, stands := got[name]; stands {
			t.Errorf("%s still stands", name)
		}
	}
	res, err := store.ReconcileBlockCounts(ctx, pool, "")
	if err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if len(res.Corrections) != 0 {
		t.Errorf("the counters drift from the blocks: %+v", res.Corrections)
	}
	var blocks, counted int
	if err := pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM context_blocks), (SELECT COALESCE(sum(n), 0) FROM `+store.BlockCountRowsSQL+` k)`).Scan(&blocks, &counted); err != nil {
		t.Fatal(err)
	}
	if blocks != counted {
		t.Errorf("the counters hold %d blocks, the table %d", counted, blocks)
	}
}

func TestMigration210(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	ctx := context.Background()

	t.Run("upgrade with rows", func(t *testing.T) {
		pool := testdb.SetupTestDBUpTo(t, 209)
		m210Seed(t, pool, 400)
		if err := store.RunMigrations(ctx, pool); err != nil {
			t.Fatalf("migrate: %v", err)
		}
		wantMigrated210(t, pool)
		// The triggers of the file count by type from here on.
		if _, err := pool.Exec(ctx, `UPDATE context_blocks SET type_name = 'knowledge' WHERE scope = 'm210-a' AND type_name = 'reference'`); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, `DELETE FROM context_blocks WHERE scope = 'm210-b' AND category = 'cat-1'`); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, `INSERT INTO context_blocks (category, title, content, scope) VALUES ('new', 'n', 'n', 'm210-c')`); err != nil {
			t.Fatal(err)
		}
		if _, err := store.FoldBlockCountDeltas(ctx, pool); err != nil {
			t.Fatalf("fold: %v", err)
		}
		wantMigrated210(t, pool)
		before := readIndexes(t, pool, m210Built...)
		if err := store.RunMigrations(ctx, pool); err != nil {
			t.Fatalf("second start: %v", err)
		}
		if after := readIndexes(t, pool, m210Built...); fmt.Sprint(after) != fmt.Sprint(before) {
			t.Errorf("a second start changed the indexes: %v, before %v", after, before)
		}
	})

	t.Run("an index that stands is kept", func(t *testing.T) {
		pool := testdb.SetupTestDBUpTo(t, 209)
		m210Seed(t, pool, 50)
		for _, name := range m210Built {
			if _, err := pool.Exec(ctx, m210Def(name)); err != nil {
				t.Fatal(err)
			}
		}
		before := readIndexes(t, pool, m210Built...)
		if err := store.RunMigrations(ctx, pool); err != nil {
			t.Fatalf("migrate: %v", err)
		}
		if after := readIndexes(t, pool, m210Built...); fmt.Sprint(after) != fmt.Sprint(before) {
			t.Errorf("the file built an index again that stood: %v, before %v", after, before)
		}
		wantMigrated210(t, pool)
	})

	t.Run("beside an open reader of the table", func(t *testing.T) {
		pool := testdb.SetupTestDBUpTo(t, 209)
		m210Seed(t, pool, 50)
		// A dump, for one: it holds ACCESS SHARE on the tables and a snapshot.
		snap, err := pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = snap.Rollback(ctx) }()
		if _, err := snap.Exec(ctx, `SELECT (SELECT count(*) FROM context_blocks), (SELECT count(*) FROM context_blobs)`); err != nil {
			t.Fatal(err)
		}
		if err := store.RunMigrationsUpTo(ctx, pool, 210); err != nil {
			t.Fatalf("migrate: %v", err)
		}
		// Both identities stand, both valid: an ON CONFLICT takes either.
		got := readIndexes(t, pool, append(slices.Clone(m210Built), m210Retired...)...)
		for name, r := range got {
			if !r.valid {
				t.Errorf("%s is left invalid", name)
			}
		}
		if len(got) != len(m210Built)+len(m210Retired) {
			t.Errorf("%d indexes stand, want the new ones and the retired ones, whose drop the reader holds up: %v", len(got), got)
		}
		if n, err := store.SettleIndexes(ctx, pool, false, 0); n != 0 || err == nil {
			t.Errorf("the daemon's step beside the reader: %d, %v; want nothing done and an error that says so", n, err)
		}
		if err := snap.Rollback(ctx); err != nil {
			t.Fatal(err)
		}
		settle(t, pool, false, len(m210Retired)) // whatever contract.build_indexes says
		wantMigrated210(t, pool)
	})

	t.Run("beside first stores of the same identities", func(t *testing.T) {
		pool := testdb.SetupTestDBUpTo(t, 209)
		m210Seed(t, pool, 2000)
		cfg := pool.Config()
		cfg.MaxConns = 12
		busy, err := pgxpool.NewWithConfig(ctx, cfg)
		if err != nil {
			t.Fatal(err)
		}
		defer busy.Close()
		stop := make(chan struct{})
		var wg sync.WaitGroup
		var stores, failed atomic.Int64
		var first atomic.Value
		for range 10 {
			wg.Go(func() {
				for i := 0; ; i++ {
					select {
					case <-stop:
						return
					default:
					}
					// The upsert of the releases before 210, all ten on one title.
					if _, err := busy.Exec(ctx, `INSERT INTO context_blocks (category, title, content, scope) VALUES ('race', 'first ' || $1::int, 'x', 'm210-a')
						ON CONFLICT (category, title, scope) WHERE NOT is_archived DO UPDATE SET content = EXCLUDED.content`, i); err != nil {
						failed.Add(1)
						first.CompareAndSwap(nil, err.Error())
					}
					stores.Add(1)
				}
			})
		}
		time.Sleep(50 * time.Millisecond)
		err = store.RunMigrations(ctx, pool)
		for try := 0; err == nil && try < 200; try++ { // the drops, beside the stores
			if _, serr := store.SettleIndexes(ctx, pool, true, 0); serr == nil {
				break
			}
		}
		close(stop)
		wg.Wait()
		if err != nil {
			t.Fatalf("migrate: %v", err)
		}
		if failed.Load() != 0 {
			t.Errorf("%d of %d stores failed beside the start: %v", failed.Load(), stores.Load(), first.Load())
		}
		wantMigrated210(t, pool)
	})

	t.Run("an unfinished identity is built again, another index of the name is not", func(t *testing.T) {
		pool := testdb.SetupTestDBUpTo(t, 209)
		m210Seed(t, pool, 50)
		for _, name := range []string{"uq_blocks_identity", "idx_embedding_stale_type_scope"} {
			if _, err := pool.Exec(ctx, m210Def(name)); err != nil {
				t.Fatal(err)
			}
			if _, err := pool.Exec(ctx, `UPDATE pg_index SET indisvalid = false WHERE indexrelid = $1::regclass`, name); err != nil {
				t.Fatal(err)
			}
		}
		if err := store.RunMigrations(ctx, pool); err != nil {
			t.Fatalf("migrate: %v", err)
		}
		if got := readIndexes(t, pool, m210Built...); !got["uq_blocks_identity"].valid || got["idx_embedding_stale_type_scope"].valid {
			t.Errorf("after the file: %v; want the identity built again and the other unfinished one left to the daemon", got)
		}
		settle(t, pool, true, 1+len(m212Indexes))
		wantMigrated210(t, pool)

		pool = testdb.SetupTestDBUpTo(t, 209)
		m210Seed(t, pool, 50)
		if _, err := pool.Exec(ctx, `CREATE INDEX uq_blocks_identity ON context_blocks (scope)`); err != nil {
			t.Fatal(err)
		}
		if err := store.RunMigrations(ctx, pool); err != nil {
			t.Fatalf("migrate: %v", err)
		}
		got := readIndexes(t, pool, append(slices.Clone(m210Built), m210Retired...)...)
		if r := got["uq_blocks_identity"]; !strings.Contains(r.def, "(scope)") {
			t.Errorf("the foreign index of the name is replaced: %s", r.def)
		}
		if !got["uq_context_category_title_scope"].valid {
			t.Error("the old identity is dropped although the new one does not stand")
		}
		if _, err := pool.Exec(ctx, `ALTER INDEX uq_blocks_identity RENAME TO m210_foreign`); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, store.BlockIdentityDefForTest); err != nil {
			t.Fatal(err)
		}
		settle(t, pool, true, 1+len(m212Indexes))
		wantMigrated210(t, pool)
	})

	t.Run("two instances start together", func(t *testing.T) {
		pool := testdb.SetupTestDBUpTo(t, 209)
		m210Seed(t, pool, 200)
		errs := make(chan error, 2)
		for range 2 {
			go func() { errs <- store.RunMigrations(ctx, pool) }()
		}
		for range 2 {
			if err := <-errs; err != nil {
				t.Errorf("a start failed: %v", err)
			}
		}
		wantMigrated210(t, pool)
	})
}

// TestSettleIndexes: the daemon builds the indexes a migration left out at its
// row threshold, an unfinished one again, and leaves the name of another index
// alone.
func TestSettleIndexes(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	ctx := context.Background()
	pool := testdb.SetupTestDB(t)
	left := store.LeftOutIndexesForTest()
	names := make([]string, len(left))
	for i, x := range left {
		names[i] = x[0]
	}
	stands := readIndexes(t, pool, names...)
	for _, x := range left {
		if r := stands[x[0]]; !r.valid || r.def != x[1] {
			t.Fatalf("%s: the migrations build\n %s\nthe list has\n %s", x[0], r.def, x[1])
		}
	}
	settle(t, pool, true, 0)
	for _, x := range left {
		if _, err := pool.Exec(ctx, `DROP INDEX `+x[0]); err != nil {
			t.Fatal(err)
		}
	}
	settle(t, pool, false, 0) // contract.build_indexes off
	// One of them unfinished, one name taken.
	if _, err := pool.Exec(ctx, left[0][1]); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE pg_index SET indisvalid = false WHERE indexrelid = $1::regclass`, left[0][0]); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `CREATE INDEX `+left[1][0]+` ON context_blocks (sensitivity)`); err != nil {
		t.Fatal(err)
	}
	// Another instance at it: this one says so and builds nothing.
	other, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := other.Exec(ctx, `SELECT pg_advisory_lock(hashtext('ctx:migrations'), hashtext('indexes'))`); err != nil {
		t.Fatal(err)
	}
	if n, err := store.SettleIndexes(ctx, pool, true, 0); n != 0 || err == nil {
		t.Errorf("beside another instance's builds: %d, %v; want nothing built and an error", n, err)
	}
	unlocked := make(chan struct{})
	time.AfterFunc(300*time.Millisecond, func() {
		defer close(unlocked)
		_, _ = other.Exec(ctx, `SELECT pg_advisory_unlock_all()`)
	})
	n, err := store.SettleIndexes(ctx, pool, true, time.Minute)
	<-unlocked
	defer other.Release()
	if n != len(left)-1 {
		t.Errorf("built %d, want %d", n, len(left)-1)
	}
	if err == nil || !strings.Contains(err.Error(), left[1][0]) {
		t.Errorf("the taken name is not reported: %v", err)
	}
	stands = readIndexes(t, pool, names...)
	for i, x := range left {
		if r := stands[x[0]]; i != 1 && (!r.valid || r.def != x[1]) {
			t.Errorf("%s: valid=%v %s", x[0], r.valid, r.def)
		}
	}
	// Every name is held by a valid index now, one of them by another one: the
	// next pass says so again, and builds once the name is free.
	if n, err := store.SettleIndexes(ctx, pool, true, 0); n != 0 || err == nil || !strings.Contains(err.Error(), left[1][0]) {
		t.Errorf("with one name held by another index: %d, %v; want nothing built and an error naming %s", n, err, left[1][0])
	}
	if _, err := pool.Exec(ctx, `ALTER INDEX `+left[1][0]+` RENAME TO somebody_elses`); err != nil {
		t.Fatal(err)
	}
	settle(t, pool, true, 1)
	// One with another fillfactor is still that index.
	if _, err := pool.Exec(ctx, `ALTER INDEX `+left[2][0]+` SET (fillfactor = 80)`); err != nil {
		t.Fatal(err)
	}
	settle(t, pool, true, 0)
	if r := readIndexes(t, pool, left[1][0])[left[1][0]]; !r.valid || r.def != left[1][1] {
		t.Errorf("%s after its name was free: valid=%v %s", left[1][0], r.valid, r.def)
	}
	var target int
	if err := pool.QueryRow(ctx, `SELECT attstattarget FROM pg_attribute WHERE attrelid = 'idx_blocks_guard_keys'::regclass AND attnum = 1`).Scan(&target); err != nil || target != 0 {
		t.Errorf("statistics target of the guard keys = %d, %v; want 0 as migration 208 sets it", target, err)
	}
}
