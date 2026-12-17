//go:build integration

// Harrier wave 1c, review finding M3 (c): several rows supply the re-embed
// migration's vectors (a fallback, another instance's chain head), and a row
// can be added or moved to another address while the migration runs. The
// arm stores a vector only from a configuration (row, base_url, protocol,
// model) this instance checked against a vector the migration already stored
// — the same block embedded as the arm embeds it, at a cosine from the
// equivalence threshold on, and never against a block it stored itself.
// Before anything is stored only the migration's to_backend stores; two
// instances that loaded it at two addresses meet at the check.
//
// Run: `go test -tags=integration ./internal/events/ -run TestEmbedMigrateRowsAreCheckedAgainstTheStoredVectors -count=1 -v`.
package events

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/config"
	"github.com/GottZ/ctx/internal/dispatch"
	"github.com/GottZ/ctx/internal/dream"
	"github.com/GottZ/ctx/internal/embed"
	"github.com/GottZ/ctx/internal/embedmigration"
	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	pgvec "github.com/pgvector/pgvector-go"
)

// spaceServer answers every embed request with one vector of its space
// (seed), after delay; calls counts the requests.
type spaceServer struct {
	url   string
	calls atomic.Int64
}

func newSpaceServer(t *testing.T, seed int, delay time.Duration) *spaceServer {
	t.Helper()
	ss := &spaceServer{}
	vec := make([]float64, embed.TargetDims)
	for i := range vec {
		vec[i] = math.Sin(float64(i*seed)) + 0.01
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ss.calls.Add(1)
		time.Sleep(delay)
		_ = json.NewEncoder(w).Encode(map[string]any{"embeddings": [][]float64{vec}, "prompt_eval_count": 3})
	}))
	t.Cleanup(srv.Close)
	ss.url = srv.URL
	return ss
}

// anchorReadFailer fails the statements that read whether the migration
// stored a vector (embedmigration.AnchorsExist) while fail is set: the query
// runs under a cancelled context.
type anchorReadFailer struct{ fail atomic.Bool }

func (f *anchorReadFailer) TraceQueryStart(ctx context.Context, _ *pgx.Conn, d pgx.TraceQueryStartData) context.Context {
	if f.fail.Load() && strings.HasPrefix(strings.TrimSpace(d.SQL), "SELECT EXISTS (SELECT 1 FROM") && strings.Contains(d.SQL, "embed_model_next = $1") {
		cctx, cancel := context.WithCancel(ctx)
		cancel()
		return cctx
	}
	return ctx
}

func (f *anchorReadFailer) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

// queryHook runs before, once, right before the first statement whose SQL
// contains match.
type queryHook struct {
	match  string
	before func()
	once   sync.Once
}

func (h *queryHook) TraceQueryStart(ctx context.Context, _ *pgx.Conn, d pgx.TraceQueryStartData) context.Context {
	if strings.Contains(d.SQL, h.match) {
		h.once.Do(h.before)
	}
	return ctx
}

func (h *queryHook) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

// newGatedSpaceServer is a spaceServer whose first request closes reached
// and is answered only after release (or after a minute, so that a failed
// test still ends); release may be called more than once and runs at the
// latest before the server closes.
func newGatedSpaceServer(t *testing.T, seed int) (ss *spaceServer, reached <-chan struct{}, release func()) {
	t.Helper()
	ss = &spaceServer{}
	vec := make([]float64, embed.TargetDims)
	for i := range vec {
		vec[i] = math.Sin(float64(i*seed)) + 0.01
	}
	hit, gate := make(chan struct{}), make(chan struct{})
	var hitOnce, gateOnce sync.Once
	release = func() { gateOnce.Do(func() { close(gate) }) }
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ss.calls.Add(1)
		hitOnce.Do(func() { close(hit) })
		select {
		case <-gate:
		case <-time.After(time.Minute):
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"embeddings": [][]float64{vec}, "prompt_eval_count": 3})
	}))
	t.Cleanup(srv.Close)
	t.Cleanup(release) // runs before srv.Close (cleanups run last-in first-out)
	ss.url = srv.URL
	return ss, hit, release
}

func TestEmbedMigrateRowsAreCheckedAgainstTheStoredVectors(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	pool, dsn := testdb.SetupTestDBWithDSN(t)
	ctx := context.Background()
	d := dispatch.New(nil, dispatch.DefaultSettings())
	t.Cleanup(d.Close)
	newSched := func() *Scheduler {
		s := NewScheduler(pool, config.NewStore(&config.Config{}), backends.NewPool(nil, nil), StartupConfig{})
		s.embedVerifySync = true
		return s
	}
	router := func(rows ...backends.Backend) *dream.Router {
		bp := backends.NewPool(nil, nil)
		bp.SeedSnapshotForTest(rows)
		return backfillRouter(bp, d)
	}
	seedBlocks := func(n int) {
		for i := 0; i < n; i++ {
			seedMigratableBlock(t, pool, fmt.Sprintf("rows-%d", i), fmt.Sprintf("content %d", i), "internal", time.Duration(n-i)*time.Minute)
		}
	}
	cycle := func(s *Scheduler, r *dream.Router, batch int) {
		t.Helper()
		if err := s.runEmbedMigrationCycle(ctx, r, migCfg(batch, 0)); err != nil {
			t.Fatalf("cycle: %v", err)
		}
	}

	t.Run("a_row_that_moved_waits_for_its_check_then_stores", func(t *testing.T) {
		defer resetMigrationFixture(t, pool)
		migID := seedMigrationRow(t, pool, "running")
		seedBlocks(4)
		a, moved := newSpaceServer(t, 1, 0), newSpaceServer(t, 1, 0)
		s := newSched()
		cycle(s, router(embedNextPoolRow("embed-a", a.url, 100)), 2)
		if got := countNextEmbedded(t, pool); got != 2 {
			t.Fatalf("stored after the first cycle = %d, want 2", got)
		}
		// The same row at another address: its first block waits.
		r := router(embedNextPoolRow("embed-a", moved.url, 100))
		cycle(s, r, 2)
		if got := countNextEmbedded(t, pool); got != 2 {
			t.Errorf("stored after the move = %d, want 2 (the moved row stores nothing before its check)", got)
		}
		cycle(s, r, 2)
		if got := countNextEmbedded(t, pool); got != 4 {
			t.Errorf("stored after the check = %d, want 4", got)
		}
		if st := readMigrationRow(t, pool, migID); st.Status == "paused" {
			t.Errorf("paused: %v", st.LastErr)
		}
	})

	t.Run("a_row_in_another_space_pauses_and_stores_nothing", func(t *testing.T) {
		defer resetMigrationFixture(t, pool)
		migID := seedMigrationRow(t, pool, "running")
		seedBlocks(4)
		a, other := newSpaceServer(t, 1, 0), newSpaceServer(t, 7, 0)
		s := newSched()
		cycle(s, router(embedNextPoolRow("embed-a", a.url, 100)), 2)
		r := router(embedNextPoolRow("embed-a", other.url, 100))
		cycle(s, r, 2)
		cycle(s, r, 2)
		st := readMigrationRow(t, pool, migID)
		if st.Status != "paused" || st.LastErr == nil || !strings.Contains(*st.LastErr, "another space") {
			t.Fatalf("status = %q, last_error = %v, want paused naming another space", st.Status, st.LastErr)
		}
		if got := countNextEmbedded(t, pool); got != 2 {
			t.Errorf("stored = %d, want 2 (nothing of the other space)", got)
		}
	})

	t.Run("a_row_added_beside_is_checked_before_it_stores", func(t *testing.T) {
		defer resetMigrationFixture(t, pool)
		migID := seedMigrationRow(t, pool, "running")
		seedBlocks(4)
		a, added := newSpaceServer(t, 1, 0), newSpaceServer(t, 1, 0)
		s := newSched()
		cycle(s, router(embedNextPoolRow("embed-a", a.url, 100)), 2)
		r := router(embedNextPoolRow("embed-a", a.url, 100), embedNextPoolRow("embed-added", added.url, 200))
		cycle(s, r, 2)
		if got := countNextEmbedded(t, pool); got != 2 {
			t.Errorf("stored after the row was added = %d, want 2", got)
		}
		cycle(s, r, 2)
		if got := countNextEmbedded(t, pool); got != 4 {
			t.Errorf("stored after its check = %d, want 4", got)
		}
		if st := readMigrationRow(t, pool, migID); st.Status == "paused" {
			t.Errorf("paused: %v", st.LastErr)
		}
	})

	t.Run("two_instances_that_started_in_two_spaces_meet_at_the_check", func(t *testing.T) {
		defer resetMigrationFixture(t, pool)
		migID := seedMigrationRow(t, pool, "running")
		seedBlocks(4)
		// The migration's to_backend (embed-a) as two instances loaded it, its
		// address changed between their snapshots. Instance one's endpoint
		// holds its answer: instance two runs its whole cycle once instance
		// one's request has arrived — after its read found nothing stored —
		// and before its first vector is committed; both store as to_backend,
		// each in its own space. The endpoint's signal orders them, not a
		// sleep (issue #650 point 8).
		slow, reached, release := newGatedSpaceServer(t, 1)
		other := newSpaceServer(t, 7, 0)
		one, two := newSched(), newSched()
		rOne := router(embedNextPoolRow("embed-a", slow.url, 100))
		rTwo := router(embedNextPoolRow("embed-a", other.url, 100))
		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := one.runEmbedMigrationCycle(ctx, rOne, migCfg(1, 0)); err != nil {
				t.Errorf("instance one: %v", err)
			}
		}()
		select {
		case <-reached:
		case <-time.After(30 * time.Second):
			release()
			wg.Wait()
			t.Fatal("instance one's request never reached its endpoint")
		}
		cycle(two, rTwo, 1)
		release()
		wg.Wait()
		if got := countNextEmbedded(t, pool); got != 2 {
			t.Fatalf("stored by the two first cycles = %d, want 2 (one each)", got)
		}
		cycle(one, rOne, 1)
		cycle(two, rTwo, 1)
		st := readMigrationRow(t, pool, migID)
		if st.Status != "paused" || st.LastErr == nil || !strings.Contains(*st.LastErr, "another space") {
			t.Fatalf("status = %q, last_error = %v, want paused naming another space", st.Status, st.LastErr)
		}
	})

	// Review of this wave (finding 1): a row of restricted trust may see only
	// blocks it stored itself; it was "checked" against its own vector and
	// stored a second space. Its own stores never count: it is checked
	// beside a checked row on a block both may see, and pauses.
	t.Run("a_restricted_row_is_never_its_own_anchor", func(t *testing.T) {
		defer resetMigrationFixture(t, pool)
		migID := seedMigrationRow(t, pool, "running")
		for i := 0; i < 4; i++ {
			sens := "internal"
			if i >= 2 {
				sens = "public"
			}
			seedMigratableBlock(t, pool, fmt.Sprintf("trust-%d", i), fmt.Sprintf("content %d", i), sens, time.Duration(10-i)*time.Minute)
		}
		a, c := newSpaceServer(t, 1, 0), newSpaceServer(t, 7, 0)
		rowC := embedNextPoolRow("embed-c", c.url, 200)
		rowC.Trust = backends.TrustPublic
		s := newSched()
		r := router(embedNextPoolRow("embed-a", a.url, 100), rowC)
		for i := 0; i < 4; i++ {
			cycle(s, r, 4)
		}
		st := readMigrationRow(t, pool, migID)
		if st.Status != "paused" || st.LastErr == nil || !strings.Contains(*st.LastErr, "two spaces") {
			t.Fatalf("status = %q, last_error = %v, want paused naming two spaces", st.Status, st.LastErr)
		}
		if n := distinctNextVectors(t, pool); n > 1 {
			t.Errorf("distinct stored vectors = %d, want 1 (nothing of the restricted row's space)", n)
		}
	})

	// Review of this wave (finding 2): a row of restricted trust that may see
	// none of the stored blocks held the arm without a pause. It is checked
	// beside a checked row on a live block both may see, and stores.
	t.Run("a_restricted_row_without_a_stored_block_it_may_see_is_checked_beside", func(t *testing.T) {
		defer resetMigrationFixture(t, pool)
		migID := seedMigrationRow(t, pool, "running")
		for i := 0; i < 12; i++ {
			sens := "internal"
			if i >= 8 {
				sens = "public"
			}
			seedMigratableBlock(t, pool, fmt.Sprintf("beside-%02d", i), fmt.Sprintf("content %d", i), sens, time.Duration(100-i)*time.Minute)
		}
		a, c := newSpaceServer(t, 1, 0), newSpaceServer(t, 1, 0)
		s := newSched()
		cycle(s, router(embedNextPoolRow("embed-a", a.url, 100)), 8) // the internal blocks
		rowC := embedNextPoolRow("embed-c", c.url, 200)
		rowC.Trust = backends.TrustPublic
		r := router(embedNextPoolRow("embed-a", a.url, 100), rowC)
		for i := 0; i < 4; i++ {
			cycle(s, r, 4)
		}
		st := readMigrationRow(t, pool, migID)
		if st.Status == "paused" {
			t.Fatalf("paused: %v", st.LastErr)
		}
		if got := countNextEmbedded(t, pool); got != 12 {
			t.Errorf("stored = %d of 12, want all (the restricted row checked beside embed-a)", got)
		}
	})

	t.Run("the_first_vectors_come_from_to_backend", func(t *testing.T) {
		defer resetMigrationFixture(t, pool)
		migID := seedMigrationRow(t, pool, "running")
		seedBlocks(2)
		b := newSpaceServer(t, 1, 0)
		s := newSched()
		r := router(embedNextPoolRow("embed-b", b.url, 100)) // not the migration's to_backend
		for i := 0; i < migrationRowMisses+1; i++ {
			cycle(s, r, 2)
		}
		st := readMigrationRow(t, pool, migID)
		if st.Status != "paused" || st.LastErr == nil || !strings.Contains(*st.LastErr, "to_backend") {
			t.Fatalf("status = %q, last_error = %v, want paused naming to_backend", st.Status, st.LastErr)
		}
		if got := countNextEmbedded(t, pool); got != 0 {
			t.Errorf("stored = %d, want 0", got)
		}
	})

	t.Run("to_backend_that_does_not_serve_pauses_the_wait", func(t *testing.T) {
		defer resetMigrationFixture(t, pool)
		migID := seedMigrationRow(t, pool, "running")
		seedBlocks(2)
		down := httptest.NewServer(http.NotFoundHandler())
		down.Close() // connection refused: the chain goes on to the next row
		b := newSpaceServer(t, 1, 0)
		s := newSched()
		r := router(embedNextPoolRow("embed-a", down.URL, 200), embedNextPoolRow("embed-b", b.url, 100))
		for i := 0; i < migrationRowMisses+1; i++ {
			cycle(s, r, 2)
		}
		st := readMigrationRow(t, pool, migID)
		if st.Status != "paused" || st.LastErr == nil || !strings.Contains(*st.LastErr, "has supplied none") {
			t.Fatalf("status = %q, last_error = %v, want paused naming to_backend that does not serve", st.Status, st.LastErr)
		}
		if got := countNextEmbedded(t, pool); got != 0 {
			t.Errorf("stored = %d, want 0", got)
		}
	})

	// Second review of this wave (R1): the counts of the wait for
	// to_backend stayed after their pause, and a resume in the same process
	// paused again at once, also once to_backend headed the chain.
	t.Run("a_resume_after_the_wait_for_to_backend_starts_the_count_over", func(t *testing.T) {
		defer resetMigrationFixture(t, pool)
		migID := seedMigrationRow(t, pool, "running")
		seedBlocks(2)
		x, a := newSpaceServer(t, 1, 0), newSpaceServer(t, 1, 0)
		s := newSched()
		// embed-a (to_backend) is among the rows but below embed-0, which heads
		// the chain and takes every block. Not at equal priority: rows of one
		// priority and one embed_next model share the load since #646, and
		// to_backend would serve its share.
		r := router(embedNextPoolRow("embed-0", x.url, 200), embedNextPoolRow("embed-a", a.url, 100))
		for i := 0; i < migrationRowMisses+1; i++ {
			cycle(s, r, 2)
		}
		if st := readMigrationRow(t, pool, migID); st.Status != "paused" {
			t.Fatalf("precondition: status %q, want paused", st.Status)
		}
		if _, err := pool.Exec(ctx, `UPDATE context_embed_migrations SET status = 'running', last_error = NULL WHERE id = $1::uuid`, migID); err != nil {
			t.Fatal(err)
		}
		cycle(s, router(embedNextPoolRow("embed-0", x.url, 100), embedNextPoolRow("embed-a", a.url, 200)), 2)
		if st := readMigrationRow(t, pool, migID); st.Status == "paused" || countNextEmbedded(t, pool) == 0 {
			t.Errorf("after the resume with to_backend at the head: status %q, stored %d, want running and stored", st.Status, countNextEmbedded(t, pool))
		}
	})

	// Second review of this wave (R2): a restricted row whose blocks lie past
	// the 32 oldest live blocks found no block shared with a checked row and
	// paused, though such blocks exist.
	t.Run("a_restricted_row_finds_a_shared_block_past_the_oldest", func(t *testing.T) {
		defer resetMigrationFixture(t, pool)
		migID := seedMigrationRow(t, pool, "running")
		for i := 0; i < 40; i++ {
			sens := "internal"
			if i >= 33 {
				sens = "public"
			}
			seedMigratableBlock(t, pool, fmt.Sprintf("past-%02d", i), fmt.Sprintf("content %d", i), sens, time.Duration(100-i)*time.Minute)
		}
		a, c := newSpaceServer(t, 1, 0), newSpaceServer(t, 1, 0)
		s := newSched()
		cycle(s, router(embedNextPoolRow("embed-a", a.url, 100)), 33)
		rowC := embedNextPoolRow("embed-c", c.url, 200)
		rowC.Trust = backends.TrustPublic
		r := router(embedNextPoolRow("embed-a", a.url, 100), rowC)
		for i := 0; i < 4; i++ {
			cycle(s, r, 10)
		}
		st := readMigrationRow(t, pool, migID)
		if st.Status == "paused" {
			t.Fatalf("paused: %v", st.LastErr)
		}
		if got := countNextEmbedded(t, pool); got != 40 {
			t.Errorf("stored = %d of 40, want all", got)
		}
	})

	// Review of #644 (CodeRabbit T8): the record starts empty at a restart.
	// A row of restricted trust that may see none of the stored blocks is
	// checked beside a checked row — and to_backend, which had stored them
	// all before the restart, has no record in the new process, is never due
	// and so never checked: the restricted row paused after 20 cycles, and
	// again after every resume.
	t.Run("a_restricted_row_is_checked_beside_to_backend_after_a_restart", func(t *testing.T) {
		defer resetMigrationFixture(t, pool)
		migID := seedMigrationRow(t, pool, "running")
		for i := 0; i < 12; i++ {
			sens := "internal"
			if i >= 8 {
				sens = "public"
			}
			seedMigratableBlock(t, pool, fmt.Sprintf("restart-%02d", i), fmt.Sprintf("content %d", i), sens, time.Duration(100-i)*time.Minute)
		}
		a, c := newSpaceServer(t, 1, 0), newSpaceServer(t, 1, 0)
		cycle(newSched(), router(embedNextPoolRow("embed-a", a.url, 100)), 8) // the internal blocks, then the process ends
		rowC := embedNextPoolRow("embed-c", c.url, 200)
		rowC.Trust = backends.TrustPublic
		s := newSched()
		r := router(embedNextPoolRow("embed-a", a.url, 100), rowC)
		for i := 0; i < migrationRowMisses+2; i++ {
			cycle(s, r, 4)
		}
		st := readMigrationRow(t, pool, migID)
		if st.Status == "paused" && st.LastErr != nil {
			t.Fatalf("paused: %s", *st.LastErr)
		}
		if got := countNextEmbedded(t, pool); got != 12 {
			t.Errorf("stored = %d of 12, want all (the restricted row checked beside to_backend)", got)
		}
	})

	// Review of #644 (CodeRabbit T7): the record of to_backend's own stores
	// before its check kept 64 blocks. A first batch of more stored the 65th
	// unrecorded, the check took it as to_backend's anchor — its own vector —
	// and a newer block another configuration stored in another space (an
	// instance that loaded to_backend at another address) was never compared.
	t.Run("to_backend_is_never_its_own_anchor_after_a_large_first_batch", func(t *testing.T) {
		defer resetMigrationFixture(t, pool)
		migID := seedMigrationRow(t, pool, "running")
		n := migrationRowOwnCap + 4
		ids := make([]string, n)
		for i := range n {
			ids[i] = seedMigratableBlock(t, pool, fmt.Sprintf("own-%03d", i), fmt.Sprintf("content %d", i), "internal", time.Duration(1000-i)*time.Minute)
		}
		a := newSpaceServer(t, 1, 0)
		s := newSched()
		r := router(embedNextPoolRow("embed-a", a.url, 100))
		cycle(s, r, migrationRowOwnCap+1) // the first batch: nothing stored yet, to_backend stores
		// Another configuration stored a newer block, in another space.
		other := make([]float32, embed.TargetDims)
		for i := range other {
			other[i] = float32(math.Sin(float64(i*7)) + 0.01)
		}
		if _, err := pool.Exec(ctx, `UPDATE context_blocks SET embedding_next = $2, embed_model_next = $3 WHERE id = $1::uuid`,
			ids[migrationRowOwnCap+1], pgvec.NewVector(other), migToModel); err != nil {
			t.Fatal(err)
		}
		cycle(s, r, 1)
		st := readMigrationRow(t, pool, migID)
		if st.Status != "paused" || st.LastErr == nil || !strings.Contains(*st.LastErr, "another space") {
			t.Fatalf("status = %q, last_error = %v, want paused naming another space (to_backend compared with the block another configuration stored)", st.Status, st.LastErr)
		}
	})

	// Issue #650 point 5: a row checked beside another took the first
	// checked row by name as its reference; when that one's embed of the
	// shared block failed on the wire, the check ended unmade at once — a
	// healthy row after it was never asked, and the row waited until its 20
	// cycles paused the migration.
	t.Run("a_wire_failure_of_the_first_checked_row_tries_the_next", func(t *testing.T) {
		defer resetMigrationFixture(t, pool)
		migID := seedMigrationRow(t, pool, "running")
		for i := 0; i < 16; i++ {
			sens := "internal"
			if i >= 8 {
				sens = "public"
			}
			seedMigratableBlock(t, pool, fmt.Sprintf("wire-%02d", i), fmt.Sprintf("content %d", i), sens, time.Duration(100-i)*time.Minute)
		}
		a, c := newSpaceServer(t, 1, 0), newSpaceServer(t, 1, 0)
		cycle(newSched(), router(embedNextPoolRow("embed-a", a.url, 100)), 8) // the internal blocks, then the process ends
		// embed-0 answers its first call (its own check on a stored block),
		// then fails on the wire.
		vec := make([]float64, embed.TargetDims)
		for i := range vec {
			vec[i] = math.Sin(float64(i)) + 0.01
		}
		var flakyCalls atomic.Int64
		flaky := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			if flakyCalls.Add(1) > 1 {
				http.Error(w, "boom", http.StatusInternalServerError)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"embeddings": [][]float64{vec}, "prompt_eval_count": 3})
		}))
		defer flaky.Close()
		rowC := embedNextPoolRow("embed-c", c.url, 300)
		rowC.Trust = backends.TrustPublic
		s := newSched()
		r := router(embedNextPoolRow("embed-0", flaky.URL, 50), embedNextPoolRow("embed-a", a.url, 100), rowC)
		cycle(s, r, 4) // embed-c serves a public block before its check: it waits
		cycle(s, r, 4) // embed-c is checked beside a checked row, then stores
		if got := countNextEmbedded(t, pool); got <= 8 {
			t.Fatalf("stored = %d, want more than the 8 internal blocks (embed-c checked beside embed-a after embed-0 failed on the wire)", got)
		}
		if flakyCalls.Load() < 2 {
			t.Errorf("embed-0 calls = %d, want its check and a failed call on the shared block", flakyCalls.Load())
		}
		if st := readMigrationRow(t, pool, migID); st.Status == "paused" {
			t.Errorf("paused: %v", st.LastErr)
		}
	})

	// Issue #650 point 4: to_backend's first batch filled the record of its
	// stores before the check (the cap of migrationRowOwnCap), and edits
	// cleared every one of those vectors before the next cycle. Nothing was
	// stored any more, so no check ran, and the cap refused every new store —
	// also after a pause and a resume. The record keeps only the blocks that
	// still carry a vector the row stored.
	t.Run("first_vectors_cleared_by_edits_leave_no_cap_behind", func(t *testing.T) {
		defer resetMigrationFixture(t, pool)
		migID := seedMigrationRow(t, pool, "running")
		ids := make([]string, migrationRowOwnCap+2)
		for i := range ids {
			ids[i] = seedMigratableBlock(t, pool, fmt.Sprintf("cleared-%03d", i), fmt.Sprintf("content %d", i), "internal", time.Duration(1000-i)*time.Minute)
		}
		a := newSpaceServer(t, 1, 0)
		s := newSched()
		r := router(embedNextPoolRow("embed-a", a.url, 100))
		cycle(s, r, migrationRowOwnCap)
		if got := countNextEmbedded(t, pool); got != migrationRowOwnCap {
			t.Fatalf("precondition: first batch stored %d, want %d", got, migrationRowOwnCap)
		}
		for _, id := range ids[:migrationRowOwnCap] {
			if err := store.InvalidateEmbeddingTx(ctx, pool, id); err != nil { // an edit of the block's text
				t.Fatal(err)
			}
		}
		cycle(s, r, 2)
		if got := countNextEmbedded(t, pool); got == 0 {
			t.Fatalf("stored after the first vectors were cleared = 0, want to_backend storing again")
		}
		if st := readMigrationRow(t, pool, migID); st.Status == "paused" {
			t.Errorf("paused: %v", st.LastErr)
		}
	})

	// The same reconciliation keeps a block whose first vector still stands —
	// here an archived one, which no lookup takes for an anchor until it is
	// restored: to_backend is never its own anchor once it is.
	t.Run("a_first_vector_that_still_stands_stays_in_the_record", func(t *testing.T) {
		defer resetMigrationFixture(t, pool)
		migID := seedMigrationRow(t, pool, "running")
		ids := make([]string, migrationRowOwnCap+2)
		for i := range ids {
			ids[i] = seedMigratableBlock(t, pool, fmt.Sprintf("kept-%03d", i), fmt.Sprintf("content %d", i), "internal", time.Duration(1000-i)*time.Minute)
		}
		a := newSpaceServer(t, 1, 0)
		s := newSched()
		r := router(embedNextPoolRow("embed-a", a.url, 100))
		cycle(s, r, migrationRowOwnCap)
		if _, err := pool.Exec(ctx, `UPDATE context_blocks SET is_archived = true WHERE id = $1::uuid`, ids[0]); err != nil {
			t.Fatal(err)
		}
		for _, id := range ids[1:migrationRowOwnCap] {
			if err := store.InvalidateEmbeddingTx(ctx, pool, id); err != nil {
				t.Fatal(err)
			}
		}
		cycle(s, r, 2) // nothing live is stored: to_backend stores again
		if _, err := pool.Exec(ctx, `UPDATE context_blocks SET is_archived = false WHERE id = $1::uuid`, ids[0]); err != nil {
			t.Fatal(err)
		}
		// Another configuration stored a block in another space, newer than
		// the restored one.
		other := make([]float32, embed.TargetDims)
		for i := range other {
			other[i] = float32(math.Sin(float64(i*7)) + 0.01)
		}
		if _, err := pool.Exec(ctx, `UPDATE context_blocks SET embedding_next = $2, embed_model_next = $3 WHERE id = $1::uuid`,
			ids[10], pgvec.NewVector(other), migToModel); err != nil {
			t.Fatal(err)
		}
		cycle(s, r, 1)
		st := readMigrationRow(t, pool, migID)
		if st.Status != "paused" || st.LastErr == nil || !strings.Contains(*st.LastErr, "another space") {
			t.Fatalf("status = %q, last_error = %v, want paused naming another space (to_backend compared with the block another configuration stored, not with its own restored one)", st.Status, st.LastErr)
		}
	})

	// Review of point 4: archiving (not editing) every first vector left them
	// in the record — their vectors stand, so they stay excluded as anchors —
	// and they kept the cap full: nothing live was stored, no check ran, and
	// every store waited until a restart. Archived first vectors stay in the
	// record without counting toward the cap.
	t.Run("archived_first_vectors_do_not_hold_the_cap", func(t *testing.T) {
		defer resetMigrationFixture(t, pool)
		migID := seedMigrationRow(t, pool, "running")
		ids := make([]string, migrationRowOwnCap+4)
		for i := range ids {
			ids[i] = seedMigratableBlock(t, pool, fmt.Sprintf("arch-%03d", i), fmt.Sprintf("content %d", i), "internal", time.Duration(1000-i)*time.Minute)
		}
		a := newSpaceServer(t, 1, 0)
		s := newSched()
		r := router(embedNextPoolRow("embed-a", a.url, 100))
		cycle(s, r, migrationRowOwnCap)
		if _, err := pool.Exec(ctx, `UPDATE context_blocks SET is_archived = true WHERE id = ANY($1::uuid[])`, ids[:migrationRowOwnCap]); err != nil {
			t.Fatal(err)
		}
		cycle(s, r, 2)
		var live int64
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM context_blocks WHERE embedding_next IS NOT NULL AND NOT is_archived`).Scan(&live); err != nil {
			t.Fatal(err)
		}
		if live == 0 {
			t.Fatalf("live vectors after the first vectors were archived = 0, want to_backend storing again")
		}
		if st := readMigrationRow(t, pool, migID); st.Status == "paused" {
			t.Errorf("paused: %v", st.LastErr)
		}
	})

	// The reconciliation reads the record, then the blocks, then filters the
	// record: a store recorded in between — a block the read could not see
	// yet, as a batch running beside the check would record it — stays in
	// the record, so the row never takes that vector for its own anchor.
	t.Run("a_store_recorded_beside_the_reconciliation_stays_in_the_record", func(t *testing.T) {
		defer resetMigrationFixture(t, pool)
		migID := seedMigrationRow(t, pool, "running")
		ids := make([]string, migrationRowOwnCap+2)
		for i := range ids {
			ids[i] = seedMigratableBlock(t, pool, fmt.Sprintf("beside-rec-%03d", i), fmt.Sprintf("content %d", i), "internal", time.Duration(1000-i)*time.Minute)
		}
		rowA := embedNextPoolRow("embed-a", newSpaceServer(t, 1, 0).url, 100)
		hook := &queryHook{match: "SELECT id::text, is_archived FROM context_blocks"}
		pcfg, err := pgxpool.ParseConfig(dsn)
		if err != nil {
			t.Fatal(err)
		}
		pcfg.ConnConfig.Tracer = hook
		traced, err := pgxpool.NewWithConfig(ctx, pcfg)
		if err != nil {
			t.Fatal(err)
		}
		defer traced.Close()
		s := NewScheduler(traced, config.NewStore(&config.Config{}), backends.NewPool(nil, nil), StartupConfig{})
		s.embedVerifySync = true
		r := router(rowA)
		cycle(s, r, migrationRowOwnCap)
		for _, id := range ids[:migrationRowOwnCap] {
			if err := store.InvalidateEmbeddingTx(ctx, pool, id); err != nil {
				t.Fatal(err)
			}
		}
		hook.before = func() { s.migRows.stored(migID, &rowA, migToModel, ids[migrationRowOwnCap+1]) }
		cycle(s, r, 0) // the check alone: nothing stored, the record is reconciled
		s.migRows.mu.Lock()
		rec := s.migRows.rows[migrationRowKey(&rowA, migToModel)]
		var own []string
		if rec != nil {
			own = append(own, rec.own...)
		}
		s.migRows.mu.Unlock()
		if len(own) != 1 || own[0] != ids[migrationRowOwnCap+1] {
			t.Fatalf("record after the reconciliation = %v, want only the block recorded beside it (%s)", own, ids[migrationRowOwnCap+1])
		}
	})

	// Review of point 2: a migration that counted nothing (migrated_count 0
	// — a reused abort, a cycle whose count was not written) read only the
	// oldest blocks; vectors stored past them went unseen, and to_backend at
	// another address stored beside them unchecked. "Nothing stored" is read
	// over the whole table when the oldest blocks hold none.
	t.Run("vectors_past_the_oldest_blocks_are_seen_with_nothing_counted", func(t *testing.T) {
		defer resetMigrationFixture(t, pool)
		seedMigrationRow(t, pool, "running")
		if _, err := pool.Exec(ctx, `INSERT INTO context_blocks (category, title, content, scope, is_archived, created_at, updated_at)
			SELECT 'learnings', 'old-' || g, 'x', 'shared', true, now() - interval '3000 days' + g * interval '1 second', now()
			  FROM generate_series(1, $1::int + 1) g`, embedmigration.AnchorWindow); err != nil {
			t.Fatal(err)
		}
		stored := make([]float32, embed.TargetDims)
		for i := range stored {
			stored[i] = float32(math.Sin(float64(i)) + 0.01)
		}
		var ids []string
		for i := 0; i < 6; i++ {
			ids = append(ids, seedMigratableBlock(t, pool, fmt.Sprintf("past-window-%02d", i), fmt.Sprintf("content %d", i), "internal", time.Duration(100-i)*time.Minute))
		}
		for _, id := range ids[:2] {
			if _, err := pool.Exec(ctx, `UPDATE context_blocks SET embedding_next = $2, embed_model_next = $3 WHERE id = $1::uuid`, id, pgvec.NewVector(stored), migToModel); err != nil {
				t.Fatal(err)
			}
		}
		cycle(newSched(), router(embedNextPoolRow("embed-a", newSpaceServer(t, 7, 0).url, 100)), 2)
		if got, n := countNextEmbedded(t, pool), distinctNextVectors(t, pool); got != 2 || n != 1 {
			t.Fatalf("stored %d in %d spaces, want 2 in 1 (to_backend at another address stores nothing before its check)", got, n)
		}
	})

	// Review of point 5: a reference not yet checked whose own check failed on
	// the wire left no trace; when every reference failed so, the pause named
	// a missing block instead of the failure.
	t.Run("a_reference_that_fails_its_own_check_is_named", func(t *testing.T) {
		defer resetMigrationFixture(t, pool)
		migID := seedMigrationRow(t, pool, "running")
		for i := 0; i < 12; i++ {
			sens := "internal"
			if i >= 8 {
				sens = "public"
			}
			seedMigratableBlock(t, pool, fmt.Sprintf("named-%02d", i), fmt.Sprintf("content %d", i), sens, time.Duration(100-i)*time.Minute)
		}
		cycle(newSched(), router(embedNextPoolRow("embed-a", newSpaceServer(t, 1, 0).url, 100)), 8) // the internal blocks, then the process ends
		down := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "boom", http.StatusInternalServerError)
		}))
		defer down.Close()
		rowC := embedNextPoolRow("embed-c", newSpaceServer(t, 1, 0).url, 300)
		rowC.Trust = backends.TrustPublic
		s := newSched()
		r := router(embedNextPoolRow("embed-a", down.URL, 100), rowC)
		for i := 0; i < migrationRowMisses+2; i++ {
			cycle(s, r, 2)
		}
		st := readMigrationRow(t, pool, migID)
		if st.Status != "paused" || st.LastErr == nil || !strings.Contains(*st.LastErr, "embed-a") || !strings.Contains(*st.LastErr, "500") {
			t.Fatalf("status = %q, last_error = %v, want paused naming embed-a's failure", st.Status, st.LastErr)
		}
	})

	// Issue #650 point 2: the record starts empty at a restart, and when the
	// read of whether the migration stored a vector failed, the cycle went on
	// as if nothing were stored — to_backend, now at another address, stored
	// unchecked beside the vectors that exist. A store before the check needs
	// a read that established that none exist.
	t.Run("an_unknown_anchor_state_stores_nothing_unchecked", func(t *testing.T) {
		defer resetMigrationFixture(t, pool)
		migID := seedMigrationRow(t, pool, "running")
		seedBlocks(4)
		a, moved := newSpaceServer(t, 1, 0), newSpaceServer(t, 7, 0)
		cycle(newSched(), router(embedNextPoolRow("embed-a", a.url, 100)), 2) // the first vectors, then the process ends
		failer := &anchorReadFailer{}
		pcfg, err := pgxpool.ParseConfig(dsn)
		if err != nil {
			t.Fatal(err)
		}
		pcfg.ConnConfig.Tracer = failer
		traced, err := pgxpool.NewWithConfig(ctx, pcfg)
		if err != nil {
			t.Fatal(err)
		}
		defer traced.Close()
		s := NewScheduler(traced, config.NewStore(&config.Config{}), backends.NewPool(nil, nil), StartupConfig{})
		s.embedVerifySync = true
		r := router(embedNextPoolRow("embed-a", moved.url, 100))
		failer.fail.Store(true)
		cycle(s, r, 2)
		if got, n := countNextEmbedded(t, pool), distinctNextVectors(t, pool); got != 2 || n != 1 {
			t.Fatalf("after a cycle whose read of the stored vectors failed: stored %d in %d spaces, want 2 in 1 (nothing stored before the check)", got, n)
		}
		failer.fail.Store(false)
		cycle(s, r, 2)
		st := readMigrationRow(t, pool, migID)
		if st.Status != "paused" || st.LastErr == nil || !strings.Contains(*st.LastErr, "another space") {
			t.Fatalf("status = %q, last_error = %v, want paused naming another space (the moved to_backend checked against the stored vectors)", st.Status, st.LastErr)
		}
	})
}

// distinctNextVectors counts the different vectors stored in embedding_next.
func distinctNextVectors(t *testing.T, pool *pgxpool.Pool) int {
	t.Helper()
	var n int
	if err := pool.QueryRow(context.Background(),
		`SELECT count(DISTINCT embedding_next::text) FROM context_blocks WHERE embedding_next IS NOT NULL`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}
