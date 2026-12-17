//go:build integration

// Review finding N1 (harrier wave 1, round 3): the watcher of
// TestEmbedRuntimeIndexLock_Integration (indexDDLBesides) counted every
// active CREATE INDEX of another session — also the definition probe's
// (expectedIndexDefinition: CREATE INDEX ctx_index_probe_…_i on an empty
// copy of context_blocks, rolled back), which a second instance runs when it
// checks the definition of a valid pending index. That copy is no index DDL
// on context_blocks, and the test's statement is about context_blocks; the
// subtest verify_waits_for_the_build_of_another_instance failed whenever the
// 25 ms poll met the probe's few milliseconds. The watcher skips the probe,
// and still sees any other index build.
//
//	go test -tags=integration ./internal/events/ -run TestIndexDDLWatcherSkipsTheDefinitionProbe -count=1 -v
package events

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/testdb"
	"github.com/jackc/pgx/v5/pgxpool"
)

// heldIndexBuild runs table/index DDL whose index build waits — one row
// through an index expression that takes a shared advisory lock — until
// release is called: the test holds the lock exclusively on a connection of
// its own until then (PR #638 review: a build timed by pg_sleep could end
// between waitActive and the watcher's query). The DDL runs in a
// rolled-back transaction on its own pool; done delivers its end. Cleanup
// releases a build a failed subtest left held. The build's pool comes first:
// cleanups run last in, first out, so release runs before that pool's Close,
// which waits for the builder's connection — the other way round a subtest
// that failed before its release hung there until the binary's timeout (PR
// #638 review).
func heldIndexBuild(t *testing.T, pool *pgxpool.Pool, table, index string) (release func(), done <-chan error) {
	t.Helper()
	ctx := context.Background()
	p := instancePool(t, pool, 1)
	holder, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatalf("lock holder: %v", err)
	}
	if _, err := holder.Exec(ctx, `SELECT pg_advisory_lock($1)`, n1WatchLock); err != nil {
		holder.Release()
		t.Fatalf("hold the build: %v", err)
	}
	var once sync.Once
	release = func() {
		once.Do(func() {
			_, _ = holder.Exec(ctx, `SELECT pg_advisory_unlock($1)`, n1WatchLock)
			holder.Release()
		})
	}
	t.Cleanup(release)
	ch := make(chan error, 1)
	go func() {
		tx, err := p.Begin(ctx)
		if err != nil {
			ch <- err
			return
		}
		defer func() { _ = tx.Rollback(ctx) }()
		for _, q := range []string{
			`CREATE TABLE ` + table + ` (id int)`,
			`INSERT INTO ` + table + ` VALUES (1)`,
			`CREATE INDEX ` + index + ` ON ` + table + ` ((n1_held_id(id)))`,
		} {
			if _, err := tx.Exec(ctx, q); err != nil {
				ch <- err
				return
			}
		}
		ch <- nil
	}()
	return release, ch
}

// n1WatchLock is the advisory lock key a held build waits on.
const n1WatchLock = 4242001

// waitActive waits until a session runs a statement that starts with prefix.
func waitActive(t *testing.T, pool *pgxpool.Pool, prefix string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		var n int
		if err := pool.QueryRow(context.Background(),
			`SELECT count(*) FROM pg_stat_activity WHERE state = 'active' AND query LIKE $1 || '%'`, prefix).Scan(&n); err != nil {
			t.Fatalf("activity: %v", err)
		}
		if n > 0 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("no active %q within 10s", prefix)
}

func TestIndexDDLWatcherSkipsTheDefinitionProbe(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	pool := testdb.SetupTestDB(t)
	if _, err := pool.Exec(context.Background(), `CREATE FUNCTION n1_held_id(i int) RETURNS int IMMUTABLE LANGUAGE plpgsql
		AS $$ BEGIN PERFORM pg_advisory_lock_shared(4242001); PERFORM pg_advisory_unlock_shared(4242001); RETURN i; END $$`); err != nil {
		t.Fatalf("held function: %v", err)
	}

	t.Run("the_definition_probe_is_not_index_DDL", func(t *testing.T) {
		release, done := heldIndexBuild(t, pool, "ctx_index_probe_n1watch", "ctx_index_probe_n1watch_i")
		waitActive(t, pool, "CREATE INDEX ctx_index_probe_n1watch_i")
		if seen := indexDDLBesides(t, pool, 0); len(seen) > 0 {
			t.Errorf("the watcher counts the definition probe: %v", seen)
		}
		release()
		if err := <-done; err != nil {
			t.Fatalf("probe build: %v", err)
		}
	})

	t.Run("any_other_index_build_is_seen", func(t *testing.T) {
		release, done := heldIndexBuild(t, pool, "n1_watch_control", "n1_watch_control_i")
		waitActive(t, pool, "CREATE INDEX n1_watch_control_i")
		if seen := indexDDLBesides(t, pool, 0); len(seen) != 1 {
			t.Errorf("the watcher sees %v, want the one build", seen)
		}
		release()
		if err := <-done; err != nil {
			t.Fatalf("control build: %v", err)
		}
	})
}
