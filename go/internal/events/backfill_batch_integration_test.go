//go:build integration

// embed-parallel, part B: the embed backfill takes as many pending blocks as
// its units on a slot target allow and embeds them in one wire call; a list
// the endpoint refuses goes again block by block; a single new block is
// embedded at once; the dedicated arm runs its workers in parallel.
//
// Run: `go test -tags=integration ./internal/events/ -run TestBackfillBatched -count=1 -v`.
package events

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/config"
	"github.com/GottZ/ctx/internal/embed"
	"github.com/GottZ/ctx/internal/testdb"
)

func seedMarkedPending(t *testing.T, s *Scheduler, n int) {
	t.Helper()
	for i := range n {
		seedPendingBlock(t, s.pool, fmt.Sprintf("blk-%03d", i), time.Duration(n-i)*time.Minute)
	}
}

func bfCfg(interval time.Duration, maxTokens int) *config.Config {
	return &config.Config{EmbedBackfill: config.EmbedBackfillConfig{
		Interval: interval, MaxTokens: maxTokens, BackoffBase: time.Hour, BackoffCap: 24 * time.Hour,
	}}
}

func TestBackfillBatched_Integration(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	// The pool ctxd runs on (ctxdSizedPool): the arm's workers do not
	// depend on the host's cores.
	pool := ctxdSizedPool(t, testdb.SetupTestDB(t))
	ctx := context.Background()
	s := NewScheduler(pool, config.NewStore(&config.Config{}), backends.NewPool(nil, nil), StartupConfig{})

	// On a target with four slots a pick takes three pending blocks (the
	// fourth slot stays for interactive work) and embeds them in one wire
	// call.
	t.Run("lists_on_a_slot_target", func(t *testing.T) {
		defer clearBlocks(t, pool)
		seedMarkedPending(t, s, 8)
		srv := newListEmbedServer(t, nil)
		bpool := backends.NewPool(nil, nil)
		bpool.SeedSnapshotForTest([]backends.Backend{embedPoolRow("embed-a", srv.srv.URL, 100)})
		d := slotDispatcher(t, map[string]int{srv.srv.URL: 4})

		for range 8 {
			if _, err := s.backfillStep(ctx, backfillRouter(bpool, d), bfCfg(0, 0), nil); err != nil {
				t.Fatalf("backfill: %v", err)
			}
		}
		calls := srv.recorded()
		t.Logf("wire calls: %v", calls)
		if got := pendingCount(t, pool); got != 0 {
			t.Fatalf("pending %d, want 0", got)
		}
		if sizes := callSizes(calls); len(calls) >= 8 || slices.Max(sizes) < 2 || slices.Max(sizes) > 3 {
			t.Fatalf("wire call sizes %v, want lists of up to 3 (four slots, one left for interactive work)", sizes)
		}
		for b, n := range srv.okCounts() {
			if n != 1 {
				t.Errorf("block %s embedded %d times, want once", b, n)
			}
		}
		var model string
		if err := pool.QueryRow(ctx, `SELECT string_agg(DISTINCT embed_model, ',') FROM context_blocks`).Scan(&model); err != nil || model != "test-embed" {
			t.Fatalf("embed_model %q (%v), want the serving row's model", model, err)
		}
	})

	// A list refused as a whole goes again block by block: the bad block is
	// memoized (oversize: parked), the others are embedded.
	t.Run("failed_list_goes_single", func(t *testing.T) {
		defer clearBlocks(t, pool)
		defer func() { _, _ = pool.Exec(ctx, `DELETE FROM context_embed_failures`) }()
		seedMarkedPending(t, s, 4)
		srv := newListEmbedServer(t, func(blocks []string) (int, int, time.Duration) {
			if slices.Contains(blocks, "blk-001") {
				return http.StatusBadRequest, 0, 0
			}
			return 0, embed.TargetDims, 0
		})
		bpool := backends.NewPool(nil, nil)
		bpool.SeedSnapshotForTest([]backends.Backend{embedPoolRow("embed-a", srv.srv.URL, 100)})
		// Five slots: the background share of four takes the four blocks.
		d := slotDispatcher(t, map[string]int{srv.srv.URL: 5})

		out, err := s.backfillStep(ctx, backfillRouter(bpool, d), bfCfg(0, 0), nil)
		if err != nil {
			t.Fatalf("backfill: %v", err)
		}
		calls := srv.recorded()
		t.Logf("wire calls: %v, outcome %d", calls, out)
		if len(calls) != 5 || len(calls[0]) != 4 {
			t.Fatalf("calls %v, want one list of 4, then the four blocks one by one", calls)
		}
		if got := pendingCount(t, pool); got != 1 {
			t.Fatalf("pending %d, want 1 (the refused block, parked)", got)
		}
		var class string
		if err := pool.QueryRow(ctx, `SELECT f.last_class FROM context_embed_failures f JOIN context_blocks b ON b.id = f.block_id WHERE b.title = 'blk-001'`).Scan(&class); err != nil || class != "oversize" {
			t.Fatalf("memo of blk-001: %q (%v), want oversize", class, err)
		}
		if out != backfillEmbedded {
			t.Fatalf("outcome %d, want embedded (the tenant stays due)", out)
		}
	})

	// One new block among none: one wire call with that block, at once — a
	// pick never waits for a list to fill.
	t.Run("single_new_block_goes_at_once", func(t *testing.T) {
		defer clearBlocks(t, pool)
		seedMarkedPending(t, s, 1)
		srv := newListEmbedServer(t, nil)
		bpool := backends.NewPool(nil, nil)
		bpool.SeedSnapshotForTest([]backends.Backend{embedPoolRow("embed-a", srv.srv.URL, 100)})
		d := slotDispatcher(t, map[string]int{srv.srv.URL: 4})

		start := time.Now()
		out, err := s.backfillStep(ctx, backfillRouter(bpool, d), bfCfg(0, 0), nil)
		if err != nil || out != backfillEmbedded {
			t.Fatalf("backfill = %d, %v; want embedded", out, err)
		}
		if calls := srv.recorded(); len(calls) != 1 || len(calls[0]) != 1 {
			t.Fatalf("calls %v, want the one block alone", calls)
		}
		if took := time.Since(start); took > 2*time.Second {
			t.Fatalf("the pick took %v", took)
		}
		if snap := d.Snapshot(); len(snap.Targets) != 1 || snap.Targets[0].Held != 0 {
			t.Fatalf("units held after the pick: %+v", snap.Targets)
		}
	})

	// The dedicated arm runs its workers in parallel: two slot targets of
	// equal priority, every block embedded once, requests in flight on both.
	t.Run("arm_workers_in_parallel", func(t *testing.T) {
		defer clearBlocks(t, pool)
		// Requests in flight on both targets together.
		var both, maxBoth atomic.Int64
		slow := func([]string) (int, int, time.Duration) {
			n := both.Add(1)
			for m := maxBoth.Load(); n > m && !maxBoth.CompareAndSwap(m, n); m = maxBoth.Load() {
			}
			time.Sleep(80 * time.Millisecond)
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
		seedMarkedPending(t, sArm, 24)

		stop := startBackfillArm(t, ctx, sArm)
		deadline := time.Now().Add(20 * time.Second)
		for pendingCount(t, pool) > 0 && time.Now().Before(deadline) {
			time.Sleep(25 * time.Millisecond)
		}
		stop()
		if got := pendingCount(t, pool); got != 0 {
			t.Fatalf("pending %d after the arm ran", got)
		}
		t.Logf("a: %v (max %d in flight); b: %v (max %d in flight)", callSizes(srvA.recorded()), srvA.maxInflight.Load(), callSizes(srvB.recorded()), srvB.maxInflight.Load())
		if got := maxBoth.Load(); got < 2 {
			t.Fatalf("at most %d request in flight on the two targets together, want the arm's workers in parallel", got)
		}
		if len(srvA.recorded()) == 0 || len(srvB.recorded()) == 0 {
			t.Fatalf("one target got nothing: a %d, b %d calls", len(srvA.recorded()), len(srvB.recorded()))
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
		if len(ok) != 24 {
			t.Fatalf("%d blocks embedded, want 24", len(ok))
		}
	})
}

// TestBatchedArmsBookNoFailureForABusyPeer (busy failover #654 beside part
// B): a ctx peer that answers busy (429 server_busy) gives a capacity answer,
// no failure of the blocks — a list it refuses so leaves no memo, no failed
// count and no failure of the row, in the backfill and in the migration.
func TestBatchedArmsBookNoFailureForABusyPeer(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	s := NewScheduler(pool, config.NewStore(&config.Config{}), backends.NewPool(nil, nil), StartupConfig{})
	s.embedVerifySync = true
	busyServer := func(t *testing.T) *httptest.Server {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Retry-After", "2")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"error":{"type":"rate_limit_error","code":"server_busy","message":"The server is busy."}}`))
		}))
		t.Cleanup(srv.Close)
		return srv
	}
	memos := func(t *testing.T) int {
		var n int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM context_embed_failures`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	rowFailed := func(t *testing.T, bp *backends.Pool) {
		for _, st := range bp.Status() {
			if st.ConsecutiveFails != 0 {
				t.Fatalf("peer row after busy: %+v, want no failure", st)
			}
		}
	}

	t.Run("backfill", func(t *testing.T) {
		defer clearBlocks(t, pool)
		seedMarkedPending(t, s, 4)
		srv := busyServer(t)
		row := embedPoolRow("peer", srv.URL, 100)
		row.ProviderClass = backends.ProviderCtx
		bpool := backends.NewPool(nil, nil)
		bpool.SeedSnapshotForTest([]backends.Backend{row})
		d := slotDispatcher(t, map[string]int{srv.URL: 5})
		if _, err := s.backfillStep(ctx, backfillRouter(bpool, d), bfCfg(0, 0), nil); err != nil {
			t.Fatalf("backfill: %v", err)
		}
		if n := memos(t); n != 0 {
			t.Fatalf("%d memo(s) after a busy peer, want 0", n)
		}
		if got := pendingCount(t, pool); got != 4 {
			t.Fatalf("pending %d, want 4 (deferred, not lost)", got)
		}
		rowFailed(t, bpool)
	})

	t.Run("migration", func(t *testing.T) {
		defer resetMigrationFixture(t, pool)
		migID := seedMigrationRow(t, pool, "running")
		seedMarkedBlocks(t, func(title, content string, age time.Duration) string {
			return seedMigratableBlock(t, pool, title, content, "internal", age)
		}, 4, 40)
		srv := busyServer(t)
		row := embedNextPoolRow("embed-a", srv.URL, 100)
		row.ProviderClass = backends.ProviderCtx
		bpool := backends.NewPool(nil, nil)
		bpool.SeedSnapshotForTest([]backends.Backend{row})
		d := slotDispatcher(t, map[string]int{srv.URL: 5})
		if err := s.runEmbedMigrationCycle(ctx, backfillRouter(bpool, d), migCfg(8, 0)); err != nil {
			t.Fatalf("cycle: %v", err)
		}
		st := readMigrationRow(t, pool, migID)
		if n := memos(t); n != 0 || st.Failed != 0 || st.Skipped != 0 || st.Migrated != 0 {
			t.Fatalf("after a busy peer: %d memo(s), counters (m/f/s) %d/%d/%d — want none", n, st.Migrated, st.Failed, st.Skipped)
		}
		if st.Status != "running" {
			t.Fatalf("status %q, want running (busy is no reason to pause)", st.Status)
		}
		rowFailed(t, bpool)
	})
}
