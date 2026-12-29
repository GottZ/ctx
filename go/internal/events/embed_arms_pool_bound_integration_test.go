//go:build integration

// embed-parallel, part B, review finding 4: every round of the batched embed
// arms holds one database connection over its wire call (its pick's
// transaction holds the row locks), so the rounds of all arms together — the
// migration arm, the backfill arm, the dream loop's backfill — hold at most a
// quarter of the pool (armWorkerCap). Measured, not assumed: the test samples
// the lock table while both arms run on six pass-through rows (six workers
// each would want, five each are allowed) and counts the sessions that hold
// the round lock, which every round takes first in its transaction and holds
// to its end (embedmigration.RoundMayStart). Counted as "idle in transaction"
// in pg_stat_activity, the short transaction in which a migration cycle reads
// the definition of its index (expectedIndexDefinition) was a sixth beside
// five rounds now and then, and that view reads one session after the other.
// When the pool holds an arm below what its rows would keep busy, the arm
// says so in one log line.
//
// Run: `go test -tags=integration ./internal/events/ -run TestEmbedArmsHoldAQuarterOfThePool -count=1 -v`.
package events

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/config"
	"github.com/GottZ/ctx/internal/embed"
	"github.com/GottZ/ctx/internal/testdb"
)

func TestEmbedArmsHoldAQuarterOfThePool_Integration(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	logs := &lockedBuf{}
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelInfo})))
	defer slog.SetDefault(prev)

	base := testdb.SetupTestDB(t)
	pool := ctxdSizedPool(t, base) // 20 connections: a quarter is 5
	ctx := context.Background()

	// Wire calls in flight, logged: the row checks of the migration embed
	// outside any round's transaction, so they may exceed the bound.
	var inflight, maxInflight atomic.Int64
	slow := func([]string) (int, int, time.Duration) {
		n := inflight.Add(1)
		for m := maxInflight.Load(); n > m && !maxInflight.CompareAndSwap(m, n); m = maxInflight.Load() {
		}
		time.Sleep(300 * time.Millisecond)
		inflight.Add(-1)
		return 0, embed.TargetDims, 0
	}
	// Six pass-through rows of one group serve both arms (default model for
	// the backfill, embed_next for the migration): six workers per arm
	// wanted, five allowed.
	var rows []backends.Backend
	for i := range 6 {
		srv := newListEmbedServer(t, slow)
		name := fmt.Sprintf("embed-%c", 'a'+i) // embed-a is the migration's to_backend
		rows = append(rows, embedNextPoolRow(name, srv.srv.URL, 100))
	}
	bpool := backends.NewPool(nil, nil)
	bpool.SeedSnapshotForTest(rows)
	d := slotDispatcher(t, map[string]int{}) // no slots declared: pass-through
	s := NewScheduler(pool, config.NewStore(bfCfg(50*time.Millisecond, 0)), bpool, StartupConfig{})
	s.embedVerifySync = true
	s.SetDispatcher(d)
	if got := s.armWorkerCap(); got != 5 {
		t.Fatalf("fixture: armWorkerCap %d on ctxd's pool, want 5", got)
	}

	migID := seedMigrationRow(t, pool, "running")
	for i := range 40 {
		seedMigratableBlock(t, pool, fmt.Sprintf("mig-%03d", i), "content to migrate", "internal", time.Duration(80-i)*time.Minute)
		seedPendingBlock(t, pool, fmt.Sprintf("bf-%03d", i), time.Duration(40-i)*time.Minute)
	}

	// The sampler reads pg_locks, one moment of the whole lock table, on the
	// test database's own pool.
	var peak atomic.Int64
	sampleCtx, stopSampling := context.WithCancel(ctx)
	var sw sync.WaitGroup
	sw.Go(func() {
		for sampleCtx.Err() == nil {
			var n int64
			if err := base.QueryRow(sampleCtx, `SELECT count(DISTINCT pid) FROM pg_locks
				WHERE locktype = 'advisory' AND granted AND objsubid = 2
				  AND database = (SELECT oid FROM pg_database WHERE datname = current_database())
				  AND classid = hashtext('ctx:embed_arm_round')::oid AND objid = hashtext('context_blocks')::oid`).Scan(&n); err == nil && n > peak.Load() {
				peak.Store(n)
			}
			time.Sleep(5 * time.Millisecond)
		}
	})

	stop := startBackfillArm(t, ctx, s)
	router := backfillRouter(bpool, d)
	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		if err := s.runEmbedMigrationCycle(ctx, router, migCfg(64, 0)); err != nil {
			t.Fatalf("migration cycle: %v", err)
		}
	}
	stop()
	stopSampling()
	sw.Wait()

	st := readMigrationRow(t, pool, migID)
	backfilled := 40 - pendingCount(t, pool)
	t.Logf("peak %d round(s) in a transaction, %d wire call(s) in flight at most; migrated %d, backfilled %d",
		peak.Load(), maxInflight.Load(), st.Migrated, backfilled)
	if st.Migrated == 0 || backfilled == 0 {
		t.Fatalf("fixture: migrated %d, backfilled %d — both arms must run", st.Migrated, backfilled)
	}
	if got := peak.Load(); got > 5 || got < 2 {
		t.Errorf("peak %d round(s) in a transaction, want 2…5: the arms together hold at most a quarter of the pool, and in parallel", got)
	}

	out := logs.String()
	for _, arm := range []string{"migration", "backfill"} {
		var n int
		for line := range strings.SplitSeq(out, "\n") {
			if strings.Contains(line, "embed arm parallelism bounded by the database pool") &&
				strings.Contains(line, "arm="+arm+" ") && strings.Contains(line, "workers=5 wanted=6 pool_max_conns=20") {
				n++
			}
		}
		if n != 1 {
			t.Errorf("arm %s: %d log line(s) on its bound by the pool, want one (at its start, not per cycle)", arm, n)
		}
	}
}
