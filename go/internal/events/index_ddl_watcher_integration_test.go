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
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/testdb"
	"github.com/jackc/pgx/v5/pgxpool"
)

// slowIndexBuild runs table/index DDL whose index build takes about 1.5 s
// (one row through a sleeping index expression) in a rolled-back transaction
// on its own pool, and returns when the build has ended.
func slowIndexBuild(t *testing.T, pool *pgxpool.Pool, table, index string) <-chan error {
	t.Helper()
	p := instancePool(t, pool, 1)
	done := make(chan error, 1)
	go func() {
		ctx := context.Background()
		tx, err := p.Begin(ctx)
		if err != nil {
			done <- err
			return
		}
		defer func() { _ = tx.Rollback(ctx) }()
		for _, q := range []string{
			`CREATE TABLE ` + table + ` (id int)`,
			`INSERT INTO ` + table + ` VALUES (1)`,
			`CREATE INDEX ` + index + ` ON ` + table + ` ((n1_slow_id(id)))`,
		} {
			if _, err := tx.Exec(ctx, q); err != nil {
				done <- err
				return
			}
		}
		done <- nil
	}()
	return done
}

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
	if _, err := pool.Exec(context.Background(), `CREATE FUNCTION n1_slow_id(i int) RETURNS int IMMUTABLE LANGUAGE plpgsql
		AS $$ BEGIN PERFORM pg_sleep(1.5); RETURN i; END $$`); err != nil {
		t.Fatalf("slow function: %v", err)
	}

	t.Run("the_definition_probe_is_not_index_DDL", func(t *testing.T) {
		done := slowIndexBuild(t, pool, "ctx_index_probe_n1watch", "ctx_index_probe_n1watch_i")
		waitActive(t, pool, "CREATE INDEX ctx_index_probe_n1watch_i")
		if seen := indexDDLBesides(t, pool, 0); len(seen) > 0 {
			t.Errorf("the watcher counts the definition probe: %v", seen)
		}
		if err := <-done; err != nil {
			t.Fatalf("probe build: %v", err)
		}
	})

	t.Run("any_other_index_build_is_seen", func(t *testing.T) {
		done := slowIndexBuild(t, pool, "n1_watch_control", "n1_watch_control_i")
		waitActive(t, pool, "CREATE INDEX n1_watch_control_i")
		if seen := indexDDLBesides(t, pool, 0); len(seen) != 1 {
			t.Errorf("the watcher sees %v, want the one build", seen)
		}
		if err := <-done; err != nil {
			t.Fatalf("control build: %v", err)
		}
	})
}
