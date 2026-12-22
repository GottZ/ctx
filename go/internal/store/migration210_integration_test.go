//go:build integration

// Migration 210 (issues #525, #536, #619) and the two things its runner does
// around it (migrations_online.go): the indexes built CONCURRENTLY before the
// file and the retired ones dropped after the chain.
//
//	go test -tags=integration -p 1 ./internal/store/ -run 'TestMigration210|TestOnline|TestLeftOut' -count=1 -v
package store_test

import (
	"context"
	"fmt"
	"slices"
	"strings"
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

// wantMigrated210 checks what every way to 210 ends with: the three indexes
// valid with their definitions, the retired ones gone, and counters by type
// that a real count finds without drift.
func wantMigrated210(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	ctx := context.Background()
	got := readIndexes(t, pool, append(slices.Clone(m210Built), m210Retired...)...)
	for _, x := range store.OnlineBuildsForTest(210) {
		if r := got[x[0]]; !r.valid || r.def != x[1] {
			t.Errorf("%s: valid=%v, definition\n %s\nwant\n %s", x[0], r.valid, r.def, x[1])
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

	t.Run("the file adopts what the runner built", func(t *testing.T) {
		pool := testdb.SetupTestDBUpTo(t, 209)
		m210Seed(t, pool, 50)
		var built map[string]indexRow
		store.SetBeforeOnlineFileForTest(t, func(version int) {
			if version == 210 {
				built = readIndexes(t, pool, m210Built...)
			}
		})
		if err := store.RunMigrations(ctx, pool); err != nil {
			t.Fatalf("migrate: %v", err)
		}
		if len(built) != len(m210Built) {
			t.Fatalf("before the file %d of %d indexes stand: %v", len(built), len(m210Built), built)
		}
		for name, r := range readIndexes(t, pool, m210Built...) {
			if !built[name].valid || built[name].oid != r.oid {
				t.Errorf("%s: before the file valid=%v oid %d, after it oid %d: the file built it again", name, built[name].valid, built[name].oid, r.oid)
			}
		}
		wantMigrated210(t, pool)
	})

	t.Run("the file builds what the runner could not", func(t *testing.T) {
		pool := testdb.SetupTestDBUpTo(t, 209)
		m210Seed(t, pool, 50)
		// Another instance's re-embed migration holds the index lock.
		other, err := pool.Acquire(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer other.Release()
		if _, err := other.Exec(ctx, `SELECT pg_advisory_lock(hashtext('ctx:runtime_index'), hashtext('context_blocks'))`); err != nil {
			t.Fatal(err)
		}
		if err := store.RunMigrations(ctx, pool); err != nil {
			t.Fatalf("migrate: %v", err)
		}
		got := readIndexes(t, pool, append(slices.Clone(m210Built), m210Retired...)...)
		if len(got) != len(m210Built)+len(m210Retired) {
			t.Errorf("%d indexes stand, want the three new ones and the two retired ones, whose drop waits for the next start: %v", len(got), got)
		}
		if _, err := other.Exec(ctx, `SELECT pg_advisory_unlock_all()`); err != nil {
			t.Fatal(err)
		}
		// The daemon that came up with them drops them, whatever
		// contract.build_indexes says.
		if n, err := store.SettleIndexes(ctx, pool, false); n != len(m210Retired) || err != nil {
			t.Fatalf("settled %d indexes, %v; want the %d retired ones dropped", n, err, len(m210Retired))
		}
		wantMigrated210(t, pool)
	})

	t.Run("behind an open snapshot", func(t *testing.T) {
		pool := testdb.SetupTestDBUpTo(t, 209)
		m210Seed(t, pool, 50)
		// A dump, for one: it reads, and no CONCURRENTLY build ends before it.
		snap, err := pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = snap.Rollback(ctx) }()
		if _, err := snap.Exec(ctx, `SELECT count(*) FROM context_tenants`); err != nil {
			t.Fatal(err)
		}
		if err := store.RunMigrations(ctx, pool); err != nil {
			t.Fatalf("migrate: %v", err)
		}
		if err := snap.Rollback(ctx); err != nil {
			t.Fatal(err)
		}
		if err := store.RunMigrations(ctx, pool); err != nil {
			t.Fatalf("next start: %v", err)
		}
		wantMigrated210(t, pool)
	})

	t.Run("an unfinished build is replaced, another index of the name is not", func(t *testing.T) {
		pool := testdb.SetupTestDBUpTo(t, 209)
		m210Seed(t, pool, 50)
		if _, err := pool.Exec(ctx, `CREATE INDEX idx_embedding_stale_type_scope ON context_blocks (type_name, scope, id) WHERE embedding_stale AND NOT is_archived`); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, `UPDATE pg_index SET indisvalid = false WHERE indexrelid = 'idx_embedding_stale_type_scope'::regclass`); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, `CREATE INDEX uq_blocks_identity ON context_blocks (scope)`); err != nil {
			t.Fatal(err)
		}
		if err := store.RunMigrations(ctx, pool); err != nil {
			t.Fatalf("migrate: %v", err)
		}
		got := readIndexes(t, pool, append(slices.Clone(m210Built), m210Retired...)...)
		if !got["idx_embedding_stale_type_scope"].valid {
			t.Error("the unfinished index is not built again")
		}
		if r := got["uq_blocks_identity"]; !strings.Contains(r.def, "(scope)") {
			t.Errorf("the foreign index of the name is replaced: %s", r.def)
		}
		if !got["uq_context_category_title_scope"].valid {
			t.Error("the old identity is dropped although the new one does not stand")
		}
		if _, err := pool.Exec(ctx, `ALTER INDEX uq_blocks_identity RENAME TO m210_foreign`); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, store.OnlineBuildsForTest(210)[0][1]); err != nil {
			t.Fatal(err)
		}
		if err := store.RunMigrations(ctx, pool); err != nil {
			t.Fatalf("next start: %v", err)
		}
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
		if err := store.RunMigrations(ctx, pool); err != nil {
			t.Fatal(err)
		}
		wantMigrated210(t, pool)
	})
}

// TestOnlineBuildsKeepWritersGoing: while the runner builds the indexes of 210,
// a writer on context_blocks waits for no build; the file itself is the only
// lock it can meet.
func TestOnlineBuildsKeepWritersGoing(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	ctx := context.Background()
	pool := testdb.SetupTestDBUpTo(t, 209)
	m210Seed(t, pool, 50)
	// A writer's open transaction: a plain CREATE INDEX would wait for it and
	// fail at lock_timeout. A build beside it gives up after the same time and
	// leaves its index to the file, which then waits for the writer.
	written := make(chan error, 1)
	store.SetBeforeOnlineFileForTest(t, func(version int) {
		if version != 210 {
			return
		}
		_, err := pool.Exec(ctx, `INSERT INTO context_blocks (category, title, content, scope) VALUES ('w', 'beside', 'x', 'm210-a')`)
		written <- err
	})
	if err := store.RunMigrations(ctx, pool); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	select {
	case err := <-written:
		if err != nil {
			t.Errorf("a write between the builds and the file: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("the hook did not run")
	}
	wantMigrated210(t, pool)
}

// TestLeftOutIndexes: a start builds the indexes a migration left out at its
// row threshold, an unfinished one again, and leaves the name of another index
// alone.
func TestLeftOutIndexes(t *testing.T) {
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
	if n, err := store.SettleIndexes(ctx, pool, true); n != 0 || err != nil {
		t.Fatalf("nothing missing: built %d, %v", n, err)
	}
	for _, x := range left {
		if _, err := pool.Exec(ctx, `DROP INDEX `+x[0]); err != nil {
			t.Fatal(err)
		}
	}
	if n, err := store.SettleIndexes(ctx, pool, false); n != 0 || err != nil {
		t.Fatalf("contract.build_indexes off: built %d, %v", n, err)
	}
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
	n, err := store.SettleIndexes(ctx, pool, true)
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
	var target int
	if err := pool.QueryRow(ctx, `SELECT attstattarget FROM pg_attribute WHERE attrelid = 'idx_blocks_guard_keys'::regclass AND attnum = 1`).Scan(&target); err != nil || target != 0 {
		t.Errorf("statistics target of the guard keys = %d, %v; want 0 as migration 208 sets it", target, err)
	}
}
