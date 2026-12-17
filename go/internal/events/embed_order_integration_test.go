//go:build integration

// embed-parallel, part B, point 5 (the order question): what runs while many
// blocks have no vector yet, and what the re-embed migration does to the
// serving space until its cutover.
//
//   - The dream loop embeds before it dreams only while a pick embeds: a pick
//     that ends in a memo (one block the endpoint refuses) lets the cycle
//     start beside every other pending block. Its source and the semantic
//     arms of its candidate search see only blocks with a vector
//     (dream/dream.go pickBlockSQL; ctx_rrf's semantic arms, migration 147),
//     so a block dreamed now gets no semantic neighbour among the pending
//     ones and carries its cooldown. This test pins that finding; the
//     proposal in the part B report (embed-parallel.md §5) would make the
//     cycle wait while servable blocks are pending.
//   - During a migration the backfill keeps embedding new blocks into the
//     serving column under the serving model, beside the arm that fills the
//     _next column: the old space stays complete up to the cutover.
//
// Run: `go test -tags=integration ./internal/events/ -run 'TestDreamCycleStartsBesidePendingEmbeds|TestOldSpaceStaysCompleteDuringMigration' -count=1 -v`.
package events

import (
	"context"
	"net/http"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/config"
	"github.com/GottZ/ctx/internal/dispatch"
	"github.com/GottZ/ctx/internal/dream"
	"github.com/GottZ/ctx/internal/embed"
	"github.com/GottZ/ctx/internal/llm"
	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
	"github.com/jackc/pgx/v5/pgxpool"
)

func TestDreamCycleStartsBesidePendingEmbeds_Integration(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	pool := testdb.SetupTestDB(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	for i, title := range []string{"blk-000", "blk-001", "blk-002"} {
		seedPendingBlock(t, pool, title, time.Duration(3-i)*time.Minute)
	}
	// The endpoint refuses the oldest block (HTTP 500), embeds the others.
	srv := newListEmbedServer(t, func(blocks []string) (int, int, time.Duration) {
		if slices.Contains(blocks, "blk-000") {
			return http.StatusInternalServerError, 0, 0
		}
		return 0, embed.TargetDims, 0
	})
	bpool := backends.NewPool(nil, nil)
	bpool.SeedSnapshotForTest([]backends.Backend{
		embedPoolRow("embed-a", srv.srv.URL, 100),
		dreamPoolRow("http://dream.example", "dream-model"),
	})
	d := dispatch.New(nil, dispatch.DefaultSettings())
	t.Cleanup(d.Close)
	cfg := captureTestConfig(t, 12)
	cfg.Scheduler.ReadScopes = []string{"private", "shared", "work"}
	cfg.EmbedBackfill = config.EmbedBackfillConfig{BackoffBase: time.Hour, BackoffCap: 24 * time.Hour}
	s := NewScheduler(pool, config.NewStore(cfg), bpool, StartupConfig{})
	s.SetDispatcher(d)
	s.backgroundTenantsFn = func(context.Context) []backgroundTenant {
		return []backgroundTenant{{scope: store.GlobalScope}}
	}

	var mu sync.Mutex
	pendingAtCycle := -1
	s.runCycle = func(context.Context, *pgxpool.Pool, *dream.Router, llm.Options, dream.BackoffConfig, []string, dream.Throttle) (int, error) {
		mu.Lock()
		if pendingAtCycle < 0 {
			var n int
			_ = pool.QueryRow(context.Background(),
				`SELECT count(*) FROM context_blocks b WHERE b.embedding IS NULL AND NOT b.is_archived
				   AND NOT EXISTS (SELECT 1 FROM context_embed_failures f WHERE f.block_id = b.id AND f.migration_id IS NULL)`).Scan(&n)
			pendingAtCycle = n
		}
		mu.Unlock()
		cancel()
		return 0, nil
	}
	done := make(chan struct{})
	go func() { s.runDreamLoop(ctx); close(done) }()
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		cancel()
		t.Fatal("the dream loop did not reach a cycle")
	}
	mu.Lock()
	defer mu.Unlock()
	t.Logf("wire calls before the first dream cycle: %v; servable blocks without a vector at its start: %d", srv.recorded(), pendingAtCycle)
	if pendingAtCycle != 2 {
		t.Fatalf("the first dream cycle started with %d servable blocks pending, want 2 (finding of part B: a memo lets the cycle start beside the backlog)", pendingAtCycle)
	}
}

func TestOldSpaceStaysCompleteDuringMigration_Integration(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	s := NewScheduler(pool, config.NewStore(&config.Config{}), backends.NewPool(nil, nil), StartupConfig{})
	s.embedVerifySync = true

	migID := seedMigrationRow(t, pool, "running")
	seedMarkedBlocks(t, func(title, content string, age time.Duration) string {
		return seedMigratableBlock(t, pool, title, content, "internal", age)
	}, 16, 40)
	// New blocks written while the migration runs: no vector yet.
	for i := range 12 {
		seedPendingBlock(t, pool, "new-"+string(rune('a'+i)), time.Duration(i)*time.Second)
	}
	srv := newListEmbedServer(t, func([]string) (int, int, time.Duration) { return 0, embed.TargetDims, 10 * time.Millisecond })
	bpool := backends.NewPool(nil, nil)
	bpool.SeedSnapshotForTest([]backends.Backend{embedNextPoolRow("embed-a", srv.srv.URL, 100)})
	d := slotDispatcher(t, map[string]int{srv.srv.URL: 4})
	router := backfillRouter(bpool, d)

	// Both arms at once, as in production: backfill picks and migration
	// cycles until both queues are empty.
	var wg sync.WaitGroup
	wg.Go(func() {
		for range 40 {
			if _, err := s.backfillStep(ctx, router, bfCfg(0, 0), nil); err != nil {
				t.Errorf("backfill: %v", err)
				return
			}
			if pendingCount(t, pool) == 0 {
				return
			}
		}
	})
	wg.Go(func() {
		for range 40 {
			if err := s.runEmbedMigrationCycle(ctx, router, migCfg(8, 0)); err != nil {
				t.Errorf("migration cycle: %v", err)
				return
			}
			time.Sleep(20 * time.Millisecond)
		}
	})
	wg.Wait()
	// The migration catches up with the blocks the backfill embedded last.
	for range 10 {
		if err := s.runEmbedMigrationCycle(ctx, router, migCfg(64, 0)); err != nil {
			t.Fatalf("migration cycle: %v", err)
		}
	}

	var live, oldSpace, foreign, next int
	if err := pool.QueryRow(ctx, `SELECT count(*),
			count(*) FILTER (WHERE embedding IS NOT NULL AND embed_model = $1),
			count(*) FILTER (WHERE embed_model IS DISTINCT FROM $1),
			count(*) FILTER (WHERE embedding_next IS NOT NULL AND embed_model_next = $2)
		 FROM context_blocks WHERE NOT is_archived`, migFromModel, migToModel).Scan(&live, &oldSpace, &foreign, &next); err != nil {
		t.Fatal(err)
	}
	t.Logf("live %d, old space %d, other model in the serving column %d, new space %d", live, oldSpace, foreign, next)
	if oldSpace != live || foreign != 0 {
		t.Fatalf("serving column: %d of %d live blocks hold a %s vector, %d hold another model — the old space must stay complete until the cutover", oldSpace, live, migFromModel, foreign)
	}
	if next != live {
		t.Fatalf("embedding_next: %d of %d live blocks — the migration did not take the blocks the backfill embedded meanwhile", next, live)
	}
	if st := readMigrationRow(t, pool, migID); st.Migrated != int64(live) {
		t.Fatalf("migrated_count %d, want %d", st.Migrated, live)
	}
}
