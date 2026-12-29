//go:build integration

// embed-parallel, part B: the re-embed migration arm runs its rounds in
// parallel and sends lists. On a target that counts slots a round holds one
// unit per text and sends them in ONE wire call; a failed list goes again
// text by text, so one bad text costs the others nothing; the first refused
// answer stops every worker before it stores; no block is embedded twice or
// skipped; the counters and the cursor stay exact.
//
// Run: `go test -tags=integration ./internal/events/ -run TestEmbedMigrateBatched -count=1 -v`.
package events

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/config"
	"github.com/GottZ/ctx/internal/dispatch"
	"github.com/GottZ/ctx/internal/embed"
	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
	"github.com/jackc/pgx/v5/pgxpool"
)

// ctxdSizedPool opens a second pool on the test database the way ctxd opens
// its own (store.NewPool: 20 connections). The arms' parallelism follows from
// the pool's size (armWorkerCap: a quarter of it), and the test database's
// pool has pgx's default size, max(4, NumCPU) — one worker on the two-core
// CI runner, three on a twelve-core host. A test of parallel rounds runs on
// the pool ctxd runs on, whatever host it runs on.
func ctxdSizedPool(t *testing.T, pool *pgxpool.Pool) *pgxpool.Pool {
	t.Helper()
	p, err := store.NewPool(context.Background(), pool.Config().ConnString())
	if err != nil {
		t.Fatalf("ctxd-sized pool: %v", err)
	}
	t.Cleanup(p.Close)
	return p
}

// smallPool opens a second pool on the test database with maxConns
// connections: the parallelism of an instance whose pool is that small.
func smallPool(t *testing.T, pool *pgxpool.Pool, maxConns int32) *pgxpool.Pool {
	t.Helper()
	cfg := pool.Config()
	cfg.MaxConns = maxConns
	p, err := pgxpool.NewWithConfig(context.Background(), cfg)
	if err != nil {
		t.Fatalf("small pool: %v", err)
	}
	t.Cleanup(p.Close)
	return p
}

// listEmbedServer answers the ollama wire with a string or a list input. It
// records every request's block markers (blk-NNN in the title), the
// requests in flight at once, and which block got a vector in a 200 answer.
type listEmbedServer struct {
	srv         *httptest.Server
	mu          sync.Mutex
	calls       [][]string
	okFor       map[string]int
	inflight    atomic.Int64
	maxInflight atomic.Int64
	// answer decides a request: status (0 = 200), the vector length, a delay.
	answer func(blocks []string) (status, dims int, delay time.Duration)
}

var blockMarker = regexp.MustCompile(`blk-\d+`)

func newListEmbedServer(t *testing.T, answer func(blocks []string) (int, int, time.Duration)) *listEmbedServer {
	t.Helper()
	ls := &listEmbedServer{okFor: map[string]int{}, answer: answer}
	ls.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Input json.RawMessage `json:"input"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		var inputs []string
		if err := json.Unmarshal(req.Input, &inputs); err != nil {
			var one string
			_ = json.Unmarshal(req.Input, &one)
			inputs = []string{one}
		}
		if asksReference(inputs[0]) { // the check of the row, no call of a round
			_ = json.NewEncoder(w).Encode(map[string]any{"embeddings": [][]float32{migReferenceVec()}, "prompt_eval_count": 3})
			return
		}
		n := ls.inflight.Add(1)
		defer ls.inflight.Add(-1)
		for {
			m := ls.maxInflight.Load()
			if n <= m || ls.maxInflight.CompareAndSwap(m, n) {
				break
			}
		}
		blocks := make([]string, len(inputs))
		for i, in := range inputs {
			blocks[i] = blockMarker.FindString(in)
		}
		ls.mu.Lock()
		ls.calls = append(ls.calls, blocks)
		ls.mu.Unlock()
		status, dims, delay := 0, embed.TargetDims, time.Duration(0)
		if ls.answer != nil {
			status, dims, delay = ls.answer(blocks)
		}
		if delay > 0 {
			select {
			case <-time.After(delay):
			case <-r.Context().Done():
				return
			}
		}
		if status != 0 {
			w.WriteHeader(status)
			if status == http.StatusBadRequest {
				_, _ = w.Write([]byte(`{"error":{"code":400,"message":"request (24577 tokens) exceeds the available context size (24576 tokens)","type":"exceed_context_size_error"}}`))
			} else {
				_, _ = w.Write([]byte("boom"))
			}
			return
		}
		vec := make([]float64, dims)
		for i := range vec {
			vec[i] = float64((i % 2) * 2)
		}
		embs := make([][]float64, len(inputs))
		for i := range embs {
			embs[i] = vec
		}
		ls.mu.Lock()
		for _, b := range blocks {
			ls.okFor[b]++
		}
		ls.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{"embeddings": embs, "prompt_eval_count": 3 * len(inputs)})
	}))
	t.Cleanup(ls.srv.Close)
	return ls
}

func (ls *listEmbedServer) recorded() [][]string {
	ls.mu.Lock()
	defer ls.mu.Unlock()
	out := make([][]string, len(ls.calls))
	for i, c := range ls.calls {
		out[i] = slices.Clone(c)
	}
	return out
}

func (ls *listEmbedServer) okCounts() map[string]int {
	ls.mu.Lock()
	defer ls.mu.Unlock()
	out := make(map[string]int, len(ls.okFor))
	for k, v := range ls.okFor {
		out[k] = v
	}
	return out
}

func callSizes(calls [][]string) []int {
	out := make([]int, len(calls))
	for i, c := range calls {
		out[i] = len(c)
	}
	return out
}

// slotDispatcher is a dispatcher whose policy gives each url's origin its
// slot count.
func slotDispatcher(t *testing.T, slots map[string]int) *dispatch.Dispatcher {
	t.Helper()
	d := dispatch.New(nil, dispatch.DefaultSettings())
	t.Cleanup(d.Close)
	pol := dispatch.Policy{Targets: map[string]dispatch.TargetPolicy{}}
	for url, n := range slots {
		pol.Targets[originOf(t, url)] = dispatch.TargetPolicy{Slots: n}
	}
	d.UpdatePolicy(pol)
	return d
}

// seedMarkedBlocks seeds n migratable blocks titled blk-000… (oldest first)
// with content of size bytes, and returns their ids in that order.
func seedMarkedBlocks(t *testing.T, s func(title, content string, age time.Duration) string, n, size int) []string {
	t.Helper()
	ids := make([]string, n)
	for i := range n {
		content := fmt.Sprintf("content %d ", i) + strings.Repeat("y", max(0, size-12))
		ids[i] = s(fmt.Sprintf("blk-%03d", i), content, time.Duration(n-i)*time.Minute)
	}
	return ids
}

func TestEmbedMigrateBatched_Integration(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	// The pool ctxd runs on: two workers per slot target (armWorkerCap 5).
	pool := ctxdSizedPool(t, testdb.SetupTestDB(t))
	ctx := context.Background()
	s := NewScheduler(pool, config.NewStore(&config.Config{}), backends.NewPool(nil, nil), StartupConfig{})
	s.embedVerifySync = true
	seed := func(title, content string, age time.Duration) string {
		return seedMigratableBlock(t, pool, title, content, "internal", age)
	}

	// On a target with four slots a round takes the units its blocks need —
	// all but one: the last stays for interactive work — and sends them in
	// one list: eight blocks in lists of at most three, each block once, all
	// of them migrated and counted, never more than three units held.
	t.Run("lists_on_a_slot_target", func(t *testing.T) {
		defer resetMigrationFixture(t, pool)
		migID := seedMigrationRow(t, pool, "running")
		seedMarkedBlocks(t, seed, 8, 40)
		var d *dispatch.Dispatcher
		var maxHeld atomic.Int64
		srv := newListEmbedServer(t, func([]string) (int, int, time.Duration) {
			if h := int64(d.Snapshot().Targets[0].Held); h > maxHeld.Load() {
				maxHeld.Store(h)
			}
			return 0, embed.TargetDims, 30 * time.Millisecond
		})
		bpool := backends.NewPool(nil, nil)
		bpool.SeedSnapshotForTest([]backends.Backend{embedNextPoolRow("embed-a", srv.srv.URL, 100)})
		d = slotDispatcher(t, map[string]int{srv.srv.URL: 4})

		if err := s.runEmbedMigrationCycle(ctx, backfillRouter(bpool, d), migCfg(8, 0)); err != nil {
			t.Fatalf("cycle: %v", err)
		}
		calls := srv.recorded()
		sizes := callSizes(calls)
		t.Logf("wire calls: %v", calls)
		if len(calls) >= 8 || slices.Max(sizes) < 2 {
			t.Fatalf("wire call sizes %v, want lists (fewer calls than blocks, one with ≥ 2 texts)", sizes)
		}
		if slices.Max(sizes) > 3 || maxHeld.Load() > 3 {
			t.Fatalf("wire call sizes %v, at most %d units held: the background took the target's last slot", sizes, maxHeld.Load())
		}
		for b, n := range srv.okCounts() {
			if n != 1 {
				t.Errorf("block %s embedded %d times, want once", b, n)
			}
		}
		st := readMigrationRow(t, pool, migID)
		if st.Migrated != 8 || countNextEmbedded(t, pool) != 8 || st.Failed != 0 || st.Skipped != 0 {
			t.Fatalf("counters (m/f/s) %d/%d/%d, embedding_next %d — want 8/0/0 and 8", st.Migrated, st.Failed, st.Skipped, countNextEmbedded(t, pool))
		}
		if d.Snapshot().Targets[0].Held != 0 {
			t.Fatalf("units held after the cycle: %+v", d.Snapshot().Targets[0])
		}
	})

	// The token budget (embed_migration.max_tokens, the estimate of the
	// oversize gate) cuts a list to two blocks of this size, so the four
	// slots carry two lists at once: the cycle's two workers run in
	// parallel.
	t.Run("parallel_rounds", func(t *testing.T) {
		defer resetMigrationFixture(t, pool)
		migID := seedMigrationRow(t, pool, "running")
		seedMarkedBlocks(t, seed, 8, 400) // ≈ 100 estimated tokens each
		srv := newListEmbedServer(t, func([]string) (int, int, time.Duration) { return 0, embed.TargetDims, 150 * time.Millisecond })
		bpool := backends.NewPool(nil, nil)
		bpool.SeedSnapshotForTest([]backends.Backend{embedNextPoolRow("embed-a", srv.srv.URL, 100)})
		d := slotDispatcher(t, map[string]int{srv.srv.URL: 4})

		if err := s.runEmbedMigrationCycle(ctx, backfillRouter(bpool, d), migCfg(8, 250)); err != nil {
			t.Fatalf("cycle: %v", err)
		}
		sizes := callSizes(srv.recorded())
		t.Logf("wire call sizes %v, at most %d in flight", sizes, srv.maxInflight.Load())
		if got := srv.maxInflight.Load(); got < 2 {
			t.Fatalf("at most %d request(s) in flight at once (sizes %v), want two rounds in parallel", got, sizes)
		}
		if slices.Max(sizes) > 2 {
			t.Fatalf("wire call sizes %v, want lists cut to the token budget (2)", sizes)
		}
		if st := readMigrationRow(t, pool, migID); st.Migrated != 8 {
			t.Fatalf("migrated %d, want 8", st.Migrated)
		}
	})

	// A list the endpoint refuses as a whole (400 for one text past its
	// slot, 500 for a crash) goes again text by text under the same units:
	// the bad text is memoized on its own, the others migrate.
	for _, c := range []struct {
		name        string
		status      int
		wantSkipped int64
		wantFailed  int64
	}{
		{"failed_list_400_goes_single", http.StatusBadRequest, 1, 0},
		{"failed_list_500_goes_single", http.StatusInternalServerError, 0, 1},
	} {
		t.Run(c.name, func(t *testing.T) {
			defer resetMigrationFixture(t, pool)
			migID := seedMigrationRow(t, pool, "running")
			seedMarkedBlocks(t, seed, 4, 40)
			srv := newListEmbedServer(t, func(blocks []string) (int, int, time.Duration) {
				if slices.Contains(blocks, "blk-002") {
					return c.status, 0, 0
				}
				return 0, embed.TargetDims, 0
			})
			bpool := backends.NewPool(nil, nil)
			bpool.SeedSnapshotForTest([]backends.Backend{embedNextPoolRow("embed-a", srv.srv.URL, 100)})
			d := slotDispatcher(t, map[string]int{srv.srv.URL: 4})

			// A quota of three: the first worker to claim takes all three
			// (the target's share), the other none — one round, one list
			// of the three oldest blocks, whatever the interleaving. The
			// second cycle takes the fourth block.
			if err := s.runEmbedMigrationCycle(ctx, backfillRouter(bpool, d), migCfg(3, 0)); err != nil {
				t.Fatalf("cycle: %v", err)
			}
			calls := srv.recorded()
			if len(calls) != 4 || len(calls[0]) != 3 || !slices.Contains(calls[0], "blk-002") {
				t.Fatalf("calls %v, want one list of the three oldest blocks, then the three one by one", calls)
			}
			for k, b := range calls[0] {
				if c := calls[k+1]; len(c) != 1 || c[0] != b {
					t.Fatalf("calls %v: the failed list's blocks did not go again one by one in order", calls)
				}
			}
			if err := s.runEmbedMigrationCycle(ctx, backfillRouter(bpool, d), migCfg(3, 0)); err != nil {
				t.Fatalf("second cycle: %v", err)
			}
			t.Logf("wire calls: %v", srv.recorded())
			st := readMigrationRow(t, pool, migID)
			if st.Migrated != 3 || st.Skipped != c.wantSkipped || st.Failed != c.wantFailed {
				t.Fatalf("counters (m/f/s) %d/%d/%d, want 3/%d/%d — one bad text must not cost the others", st.Migrated, st.Failed, st.Skipped, c.wantFailed, c.wantSkipped)
			}
			var memo int
			if err := pool.QueryRow(ctx, `SELECT count(*) FROM context_embed_failures f JOIN context_blocks b ON b.id = f.block_id WHERE b.title = 'blk-002'`).Scan(&memo); err != nil || memo != 1 {
				t.Fatalf("memo of blk-002: %d (%v), want 1", memo, err)
			}
			for b, n := range srv.okCounts() {
				if n != 1 {
					t.Errorf("block %s embedded %d times, want once", b, n)
				}
			}
		})
	}

	// The first refused answer stops every worker before it stores: one list
	// comes back at once with another model's length, the other list's
	// answer — from the same endpoint — would come later. The migration
	// pauses, and nothing of the second list is stored after the halt.
	t.Run("refused_answer_halts_every_worker", func(t *testing.T) {
		defer resetMigrationFixture(t, pool)
		migID := seedMigrationRow(t, pool, "running")
		seedMarkedBlocks(t, seed, 4, 400)
		srv := newListEmbedServer(t, func(blocks []string) (int, int, time.Duration) {
			if slices.Contains(blocks, "blk-003") {
				return 0, 4096, 100 * time.Millisecond // another model under to_model's name
			}
			return 0, embed.TargetDims, 600 * time.Millisecond
		})
		row := embedNextPoolRow("embed-a", srv.srv.URL, 100)
		row.EmbedProfiles = backends.EmbedProfiles{migFromModel: {NativeDims: 1024, StoredDims: 1024}, migToModel: {NativeDims: 1024, StoredDims: 1024}}
		bpool := backends.NewPool(nil, nil)
		bpool.SeedSnapshotForTest([]backends.Backend{row})
		// Five slots: the background share of four carries two lists of two.
		d := slotDispatcher(t, map[string]int{srv.srv.URL: 5})

		if err := s.runEmbedMigrationCycle(ctx, backfillRouter(bpool, d), migCfg(8, 250)); err != nil {
			t.Fatalf("cycle: %v", err)
		}
		t.Logf("wire calls: %v", srv.recorded())
		st := readMigrationRow(t, pool, migID)
		if st.Status != "paused" || st.LastErr == nil || !strings.Contains(*st.LastErr, "model guard") {
			t.Fatalf("status %q, last_error %v — want paused by the model guard", st.Status, st.LastErr)
		}
		if got := countNextEmbedded(t, pool); got != 0 || st.Migrated != 0 {
			t.Fatalf("%d vector(s) stored (migrated %d) — a parallel worker stored after the halt", got, st.Migrated)
		}
	})

	// No block twice, none skipped, counters and cursor exact: 60 blocks over
	// cycles of parallel rounds; every list of more than one text fails the
	// first time it carries a block (the singles then embed it), and the
	// cycles run until the queue drains.
	t.Run("no_double_no_skip_under_split_lists", func(t *testing.T) {
		defer resetMigrationFixture(t, pool)
		migID := seedMigrationRow(t, pool, "running")
		ids := seedMarkedBlocks(t, seed, 60, 40)
		var seen sync.Map
		srv := newListEmbedServer(t, func(blocks []string) (int, int, time.Duration) {
			if len(blocks) > 1 {
				for _, b := range blocks {
					if _, dup := seen.LoadOrStore(b, true); !dup {
						return http.StatusInternalServerError, 0, 20 * time.Millisecond
					}
				}
			}
			return 0, embed.TargetDims, 20 * time.Millisecond
		})
		bpool := backends.NewPool(nil, nil)
		bpool.SeedSnapshotForTest([]backends.Backend{embedNextPoolRow("embed-a", srv.srv.URL, 100)})
		d := slotDispatcher(t, map[string]int{srv.srv.URL: 4})
		cfg := migCfg(16, 0)

		for i := 0; i < 30 && countNextEmbedded(t, pool) < int64(len(ids)); i++ {
			if err := s.runEmbedMigrationCycle(ctx, backfillRouter(bpool, d), cfg); err != nil {
				t.Fatalf("cycle %d: %v", i, err)
			}
		}
		t.Logf("wire call sizes %v, at most %d in flight", callSizes(srv.recorded()), srv.maxInflight.Load())
		if got := countNextEmbedded(t, pool); got != int64(len(ids)) {
			t.Fatalf("embedding_next %d of %d after the cycles — a block was skipped", got, len(ids))
		}
		for b, n := range srv.okCounts() {
			if n != 1 {
				t.Errorf("block %s got a vector %d times, want once", b, n)
			}
		}
		st := readMigrationRow(t, pool, migID)
		if st.Migrated != int64(len(ids)) || st.Failed != 0 || st.Skipped != 0 {
			t.Fatalf("counters (m/f/s) %d/%d/%d, want %d/0/0", st.Migrated, st.Failed, st.Skipped, len(ids))
		}
		if st.Status != "verifying" || st.Cursor != nil {
			t.Fatalf("status %q, cursor %v — want verifying and the cursor wrapped", st.Status, st.Cursor)
		}
	})

	// Interactive demand holds new rounds in the middle of a cycle: the round
	// in flight finishes, no round starts while the demand stands, and the
	// cycle goes on once it has cleared (before part B the cycle ended and
	// the arm waited for its next tick).
	t.Run("interactive_demand_holds_new_rounds", func(t *testing.T) {
		defer resetMigrationFixture(t, pool)
		migID := seedMigrationRow(t, pool, "running")
		seedMarkedBlocks(t, seed, 12, 40)
		var d *dispatch.Dispatcher
		var once sync.Once
		var mu sync.Mutex
		var starts []time.Time
		var demandFrom, demandTo time.Time
		srv := newListEmbedServer(t, func([]string) (int, int, time.Duration) {
			mu.Lock()
			starts = append(starts, time.Now())
			mu.Unlock()
			// The demand arrives with the first wire call and stands for
			// 300 ms.
			once.Do(func() {
				done := d.InteractiveArrived()
				mu.Lock()
				demandFrom, demandTo = time.Now(), time.Now().Add(300*time.Millisecond)
				mu.Unlock()
				time.AfterFunc(300*time.Millisecond, done)
			})
			return 0, embed.TargetDims, 100 * time.Millisecond
		})
		bpool := backends.NewPool(nil, nil)
		bpool.SeedSnapshotForTest([]backends.Backend{embedNextPoolRow("embed-a", srv.srv.URL, 100)})
		d = slotDispatcher(t, map[string]int{srv.srv.URL: 1})
		s.SetDispatcher(d)
		defer s.SetDispatcher(nil)

		if err := s.runEmbedMigrationCycle(ctx, backfillRouter(bpool, d), migCfg(12, 0)); err != nil {
			t.Fatalf("cycle: %v", err)
		}
		mu.Lock()
		defer mu.Unlock()
		t.Logf("wire calls: %v", srv.recorded())
		for i, at := range starts[1:] {
			if at.After(demandFrom) && at.Before(demandTo.Add(-20*time.Millisecond)) {
				t.Fatalf("wire call %d started %v into the interactive demand (window %v)", i+1, at.Sub(demandFrom), demandTo.Sub(demandFrom))
			}
		}
		if st := readMigrationRow(t, pool, migID); st.Migrated != 12 {
			t.Fatalf("migrated %d of 12 — the cycle did not go on after the demand cleared", st.Migrated)
		}
	})
}

// TestEmbedMigrateBatchedReview_Integration pins the findings of the
// independent review of part B.
func TestEmbedMigrateBatchedReview_Integration(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	// The pool ctxd runs on: two workers per slot target (armWorkerCap 5).
	pool := ctxdSizedPool(t, testdb.SetupTestDB(t))
	ctx := context.Background()
	s := NewScheduler(pool, config.NewStore(&config.Config{}), backends.NewPool(nil, nil), StartupConfig{})
	s.embedVerifySync = true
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

	// Finding 2: a cycle whose picks found nothing — every pending block
	// held by a foreign transaction — is no full cycle; the loop waits its
	// interval instead of starting the next cycle at once (a loop of reads,
	// admissions and empty transactions for as long as the locks hold).
	t.Run("a_cycle_of_empty_picks_is_not_full", func(t *testing.T) {
		defer resetMigrationFixture(t, pool)
		migID := seedMigrationRow(t, pool, "running")
		seedMarkedBlocks(t, seed, 3, 40)
		srv := newListEmbedServer(t, nil)
		d := slotDispatcher(t, map[string]int{srv.srv.URL: 4})
		// The runtime index first: its CREATE INDEX CONCURRENTLY would wait
		// for the foreign transaction below.
		if err := s.ensureMigrationPendingIndex(ctx, migID); err != nil {
			t.Fatalf("pending index: %v", err)
		}
		release := lockAllBlocks(t, pool)
		defer release()
		full, err := s.embedMigrationCycle(ctx, backfillRouter(oneRow(srv.srv.URL), d), migCfg(8, 0), keepRouterFloor)
		if err != nil {
			t.Fatalf("cycle: %v", err)
		}
		if full || len(srv.recorded()) != 0 {
			t.Fatalf("full=%v after %d wire calls with every block locked elsewhere — want a cycle that is not full", full, len(srv.recorded()))
		}
	})

	// Finding 3: blocks with one created_at are all taken in one pass — the
	// pick reads created_at >= cursor, so a block that ties with the cursor
	// is not left for the next pass.
	t.Run("ties_of_created_at_in_one_cycle", func(t *testing.T) {
		defer resetMigrationFixture(t, pool)
		migID := seedMigrationRow(t, pool, "running")
		seedMarkedBlocks(t, seed, 6, 40)
		if _, err := pool.Exec(ctx, `UPDATE context_blocks SET created_at = '2026-12-01 00:00:00+00'`); err != nil {
			t.Fatal(err)
		}
		srv := newListEmbedServer(t, nil)
		d := slotDispatcher(t, map[string]int{srv.srv.URL: 2}) // a share of one unit: rounds of one block
		if err := s.runEmbedMigrationCycle(ctx, backfillRouter(oneRow(srv.srv.URL), d), migCfg(16, 0)); err != nil {
			t.Fatalf("cycle: %v", err)
		}
		if st := readMigrationRow(t, pool, migID); st.Migrated != 6 {
			t.Fatalf("migrated %d of 6 blocks of one created_at in one cycle (wire calls %v)", st.Migrated, srv.recorded())
		}
	})

	// Finding 4: the commit gate alone keeps a round from storing after a
	// halt — a single whose answer came before the halt reaches its commit
	// after it and is rolled back.
	t.Run("commit_gate_refuses_a_round_after_the_halt", func(t *testing.T) {
		defer resetMigrationFixture(t, pool)
		migID := seedMigrationRow(t, pool, "running")
		seedMarkedBlocks(t, seed, 2, 400) // ≈ 100 estimated tokens each
		srv := newListEmbedServer(t, func(blocks []string) (int, int, time.Duration) {
			if slices.Contains(blocks, "blk-001") {
				return 0, 4096, 150 * time.Millisecond // another model under to_model's name
			}
			return 0, embed.TargetDims, 0
		})
		d := slotDispatcher(t, map[string]int{srv.srv.URL: 5})
		paused := make(chan struct{})
		var once sync.Once
		migrateBeforeCommitHook = func(rows []migrateRow) {
			for _, r := range rows {
				if r.title == "blk-000" {
					// Its vector is in the transaction; it commits only
					// after the other round's refusal halted the cycle.
					deadline := time.Now().Add(10 * time.Second)
					for time.Now().Before(deadline) {
						if readMigrationRow(t, pool, migID).Status == "paused" {
							once.Do(func() { close(paused) })
							return
						}
						time.Sleep(10 * time.Millisecond)
					}
				}
			}
		}
		t.Cleanup(func() { migrateBeforeCommitHook = nil })
		if err := s.runEmbedMigrationCycle(ctx, backfillRouter(oneRow(srv.srv.URL), d), migCfg(8, 150)); err != nil {
			t.Fatalf("cycle: %v", err)
		}
		select {
		case <-paused:
		default:
			t.Fatalf("fixture: the round of blk-000 never saw the halt (wire calls %v)", srv.recorded())
		}
		if got := countNextEmbedded(t, pool); got != 0 {
			t.Fatalf("%d vector(s) stored — the round of blk-000 committed after the halt", got)
		}
	})

	// Finding 5: the halt ends a single in flight too — its unit runs under
	// the cycle's wire context, not only the list.
	t.Run("halt_ends_a_single_in_flight", func(t *testing.T) {
		defer resetMigrationFixture(t, pool)
		seedMigrationRow(t, pool, "running")
		seedMarkedBlocks(t, seed, 2, 400)
		var canceled atomic.Bool
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var req struct {
				Input string `json:"input"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			dims, delay := embed.TargetDims, 3*time.Second
			if asksReference(req.Input) {
				delay = 0
			}
			if strings.Contains(req.Input, "blk-001") {
				dims, delay = 4096, 100*time.Millisecond
			}
			select {
			case <-time.After(delay):
			case <-r.Context().Done():
				canceled.Store(true)
				return
			}
			vec := make([]float64, dims)
			for i := range vec {
				vec[i] = float64((i % 2) * 2)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"embeddings": [][]float64{vec}, "prompt_eval_count": 3})
		}))
		t.Cleanup(srv.Close)
		d := slotDispatcher(t, map[string]int{srv.URL: 5})
		start := time.Now()
		if err := s.runEmbedMigrationCycle(ctx, backfillRouter(oneRow(srv.URL), d), migCfg(8, 150)); err != nil {
			t.Fatalf("cycle: %v", err)
		}
		if !canceled.Load() || time.Since(start) > 2500*time.Millisecond {
			t.Fatalf("canceled=%v after %v: the single of blk-000 ran on after the halt", canceled.Load(), time.Since(start))
		}
	})

	// Finding 8: a list the endpoint failed as a whole, and then the first
	// block alone as well, means the endpoint is down — the other blocks wait
	// for a later cycle instead of each earning a failure memo.
	t.Run("endpoint_down_after_a_failed_list_defers_the_rest", func(t *testing.T) {
		defer resetMigrationFixture(t, pool)
		migID := seedMigrationRow(t, pool, "running")
		seedMarkedBlocks(t, seed, 3, 40)
		srv := newListEmbedServer(t, func([]string) (int, int, time.Duration) { return http.StatusInternalServerError, 0, 0 })
		d := slotDispatcher(t, map[string]int{srv.srv.URL: 4})
		if err := s.runEmbedMigrationCycle(ctx, backfillRouter(oneRow(srv.srv.URL), d), migCfg(3, 0)); err != nil {
			t.Fatalf("cycle: %v", err)
		}
		var memos int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM context_embed_failures`).Scan(&memos); err != nil {
			t.Fatal(err)
		}
		st := readMigrationRow(t, pool, migID)
		t.Logf("wire calls %v, memos %d, counters (m/f/s) %d/%d/%d", srv.recorded(), memos, st.Migrated, st.Failed, st.Skipped)
		if memos != 1 || st.Failed != 1 {
			t.Fatalf("%d memo(s), failed %d — want one (the first block alone), the others deferred", memos, st.Failed)
		}
	})
}
