//go:build integration

// embed-parallel, part B, on a small database pool: the arms' parallelism is
// bounded by the pool (armWorkerCap, a quarter of its connections — every
// round holds one over its wire call). An instance whose pool gives one
// worker runs its rounds one after the other, and the rules of the parallel
// arm hold there as well: the first refused answer stops the migration
// before any later round stores; the backfill arm embeds every block once.
//
// Run: `go test -tags=integration ./internal/events/ -run TestEmbedArmsOnASmallPool -count=1 -v`.
package events

import (
	"context"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/config"
	"github.com/GottZ/ctx/internal/embed"
	"github.com/GottZ/ctx/internal/testdb"
)

func TestEmbedArmsOnASmallPool_Integration(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	// Four connections, the pgx default on a two-core host: one worker.
	pool := smallPool(t, testdb.SetupTestDB(t), 4)
	ctx := context.Background()
	s := NewScheduler(pool, config.NewStore(&config.Config{}), backends.NewPool(nil, nil), StartupConfig{})
	s.embedVerifySync = true
	if got := s.armWorkerCap(); got != 1 {
		t.Fatalf("fixture: armWorkerCap %d on a pool of 4, want 1", got)
	}
	seed := func(title, content string, age time.Duration) string {
		return seedMigratableBlock(t, pool, title, content, "internal", age)
	}
	oneRow := func(url string) *backends.Pool {
		row := embedNextPoolRow("embed-a", url, 100)
		row.EmbedProfiles = backends.EmbedProfiles{migFromModel: {NativeDims: 1024, StoredDims: 1024}, migToModel: {NativeDims: 1024, StoredDims: 1024}}
		bp := backends.NewPool(nil, nil)
		bp.SeedSnapshotForTest([]backends.Backend{row})
		return bp
	}

	// The slots would carry two lists at once (five slots, a share of four,
	// lists cut to two by the token budget); the pool gives one worker, so
	// the rounds go one after the other, and every block is migrated once.
	t.Run("migration_rounds_one_after_another", func(t *testing.T) {
		defer resetMigrationFixture(t, pool)
		migID := seedMigrationRow(t, pool, "running")
		seedMarkedBlocks(t, seed, 6, 400) // ≈ 100 estimated tokens each
		srv := newListEmbedServer(t, func([]string) (int, int, time.Duration) { return 0, embed.TargetDims, 100 * time.Millisecond })
		d := slotDispatcher(t, map[string]int{srv.srv.URL: 5})
		if err := s.runEmbedMigrationCycle(ctx, backfillRouter(oneRow(srv.srv.URL), d), migCfg(8, 250)); err != nil {
			t.Fatalf("cycle: %v", err)
		}
		calls := srv.recorded()
		t.Logf("wire calls %v, at most %d in flight", calls, srv.maxInflight.Load())
		if got := srv.maxInflight.Load(); got != 1 {
			t.Fatalf("%d requests in flight at once on a pool of 4, want one worker", got)
		}
		if sizes := callSizes(calls); len(calls) != 3 || slices.Max(sizes) != 2 {
			t.Fatalf("wire call sizes %v, want three lists of two", sizes)
		}
		if st := readMigrationRow(t, pool, migID); st.Migrated != 6 || countNextEmbedded(t, pool) != 6 {
			t.Fatalf("migrated %d, embedding_next %d — want 6 and 6", st.Migrated, countNextEmbedded(t, pool))
		}
	})

	// The halt holds for a single worker: the first round stores, the second
	// one's answer is refused (another model's length under to_model's
	// name), and no round goes to the wire after it — the migration pauses
	// with the two vectors of the round before the refusal and nothing else.
	t.Run("refused_answer_stops_the_next_round", func(t *testing.T) {
		defer resetMigrationFixture(t, pool)
		migID := seedMigrationRow(t, pool, "running")
		seedMarkedBlocks(t, seed, 6, 400)
		srv := newListEmbedServer(t, func(blocks []string) (int, int, time.Duration) {
			if slices.Contains(blocks, "blk-002") {
				return 0, 4096, 50 * time.Millisecond
			}
			return 0, embed.TargetDims, 50 * time.Millisecond
		})
		d := slotDispatcher(t, map[string]int{srv.srv.URL: 5})
		if err := s.runEmbedMigrationCycle(ctx, backfillRouter(oneRow(srv.srv.URL), d), migCfg(8, 250)); err != nil {
			t.Fatalf("cycle: %v", err)
		}
		calls := srv.recorded()
		t.Logf("wire calls %v", calls)
		st := readMigrationRow(t, pool, migID)
		if st.Status != "paused" || st.LastErr == nil || !strings.Contains(*st.LastErr, "model guard") {
			t.Fatalf("status %q, last_error %v — want paused by the model guard", st.Status, st.LastErr)
		}
		if len(calls) != 2 || !slices.Equal(calls[0], []string{"blk-000", "blk-001"}) || !slices.Contains(calls[1], "blk-002") {
			t.Fatalf("wire calls %v, want the first round, then the refused one, and none after it", calls)
		}
		if got := countNextEmbedded(t, pool); got != 2 || st.Migrated != 2 {
			t.Fatalf("%d vector(s) stored (migrated %d), want the first round's two", got, st.Migrated)
		}
	})

	// The backfill arm on two slot targets: one worker, one request in
	// flight on both together, every block embedded once.
	t.Run("backfill_arm_one_worker", func(t *testing.T) {
		defer clearBlocks(t, pool)
		var both, maxBoth atomic.Int64
		slow := func([]string) (int, int, time.Duration) {
			n := both.Add(1)
			for m := maxBoth.Load(); n > m && !maxBoth.CompareAndSwap(m, n); m = maxBoth.Load() {
			}
			time.Sleep(40 * time.Millisecond)
			both.Add(-1)
			return 0, embed.TargetDims, 0
		}
		srvA := newListEmbedServer(t, slow)
		srvB := newListEmbedServer(t, slow)
		bpool := backends.NewPool(nil, nil)
		bpool.SeedSnapshotForTest([]backends.Backend{embedPoolRow("embed-a", srvA.srv.URL, 100), embedPoolRow("embed-b", srvB.srv.URL, 100)})
		d := slotDispatcher(t, map[string]int{srvA.srv.URL: 2, srvB.srv.URL: 2})
		sArm := NewScheduler(pool, config.NewStore(bfCfg(100*time.Millisecond, 0)), bpool, StartupConfig{})
		sArm.SetDispatcher(d)
		seedMarkedPending(t, sArm, 12)

		stop := startBackfillArm(t, ctx, sArm)
		deadline := time.Now().Add(20 * time.Second)
		for pendingCount(t, pool) > 0 && time.Now().Before(deadline) {
			time.Sleep(25 * time.Millisecond)
		}
		stop()
		if got := pendingCount(t, pool); got != 0 {
			t.Fatalf("pending %d after the arm ran", got)
		}
		if got := maxBoth.Load(); got != 1 {
			t.Fatalf("%d requests in flight on the two targets together on a pool of 4, want one worker", got)
		}
		ok := srvA.okCounts()
		for b, n := range srvB.okCounts() {
			ok[b] += n
		}
		for b, n := range ok {
			if n != 1 {
				t.Errorf("block %s embedded %d times, want once", b, n)
			}
		}
		if len(ok) != 12 {
			t.Fatalf("%d blocks embedded, want 12", len(ok))
		}
	})
}
