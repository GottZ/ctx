//go:build integration

// Harrier wave 1c, review finding M3 (c), and issue #650, point 1: several
// rows supply the re-embed migration's vectors (a fallback, another instance's
// chain head), and a row can be added or moved to another address while the
// migration runs. The arm stores a vector only from a configuration (row,
// base_url, protocol, model, key reference, context size) this instance has
// checked: it lands on the migration's space reference, and on the oldest
// stored block it may see, at a cosine from the equivalence threshold on.
// to_backend is held to it like every other row, from the first vector on. The
// two instances of the issue are in embed_migrate_two_instances_integration_test.go.
//
// Run: `go test -tags=integration ./internal/events/ -run TestEmbedMigrateRowsAreCheckedAgainstTheStoredVectors -count=1 -v`.
package events

import (
	"context"
	"encoding/json"
	"errors"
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
	"github.com/GottZ/ctx/internal/testdb"
	"github.com/GottZ/ctx/internal/testrefused"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	pgvec "github.com/pgvector/pgvector-go"
)

// spaceVec is the vector of the space seed.
func spaceVec(seed int) []float32 {
	vec := make([]float32, embed.TargetDims)
	for i := range vec {
		vec[i] = float32(math.Sin(float64(i*seed)) + 0.01)
	}
	return vec
}

// spaceServer answers every embed request with one vector of its space
// (seed); calls counts the requests, before (when set) sees each input first
// and answers the request itself by returning true.
type spaceServer struct {
	url    string
	calls  atomic.Int64
	before atomic.Pointer[func(w http.ResponseWriter, input string) bool]
}

func newSpaceServer(t *testing.T, seed int) *spaceServer {
	t.Helper()
	ss := &spaceServer{}
	vec := spaceVec(seed)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ss.calls.Add(1)
		var req struct {
			Input any `json:"input"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if f := ss.before.Load(); f != nil && (*f)(w, fmt.Sprint(req.Input)) {
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"embeddings": [][]float32{vec}, "prompt_eval_count": 3})
	}))
	t.Cleanup(srv.Close)
	ss.url = srv.URL
	return ss
}

// referenceReadFailer fails the read of the migration's space reference
// (embedmigration.ReadReference) while fail is set: the query runs under a
// cancelled context.
type referenceReadFailer struct{ fail atomic.Bool }

func (f *referenceReadFailer) TraceQueryStart(ctx context.Context, _ *pgx.Conn, d pgx.TraceQueryStartData) context.Context {
	if f.fail.Load() && strings.HasPrefix(d.SQL, "SELECT reference_text") {
		cctx, cancel := context.WithCancel(ctx)
		cancel()
		return cctx
	}
	return ctx
}

func (f *referenceReadFailer) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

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

// afterQuery runs after, once, when the first statement whose SQL contains
// match has ended, before the connection's next one.
type afterQuery struct {
	match string
	after func()
	once  sync.Once
}

type afterQueryKey struct{}

func (q *afterQuery) TraceQueryStart(ctx context.Context, _ *pgx.Conn, d pgx.TraceQueryStartData) context.Context {
	return context.WithValue(ctx, afterQueryKey{}, strings.Contains(d.SQL, q.match))
}

func (q *afterQuery) TraceQueryEnd(ctx context.Context, _ *pgx.Conn, _ pgx.TraceQueryEndData) {
	if hit, _ := ctx.Value(afterQueryKey{}).(bool); hit {
		q.once.Do(q.after)
	}
}

func TestEmbedMigrateRowsAreCheckedAgainstTheStoredVectors(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	pool, dsn := testdb.SetupTestDBWithDSN(t)
	ctx := context.Background()
	d := dispatch.New(nil, dispatch.DefaultSettings())
	t.Cleanup(d.Close)
	schedOn := func(db *pgxpool.Pool) *Scheduler {
		s := NewScheduler(db, config.NewStore(&config.Config{}), backends.NewPool(nil, nil), StartupConfig{})
		s.embedVerifySync = true
		return s
	}
	newSched := func() *Scheduler { return schedOn(pool) }
	traced := func(t *testing.T, tr pgx.QueryTracer) *pgxpool.Pool {
		t.Helper()
		pcfg, err := pgxpool.ParseConfig(dsn)
		if err != nil {
			t.Fatal(err)
		}
		pcfg.ConnConfig.Tracer = tr
		db, err := pgxpool.NewWithConfig(ctx, pcfg)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(db.Close)
		return db
	}
	router := func(rows ...backends.Backend) *dream.Router {
		bp := backends.NewPool(nil, nil)
		bp.SeedSnapshotForTest(rows)
		return backfillRouter(bp, d)
	}
	// start is a running migration whose reference is of space 1, over n blocks.
	start := func(n int) string {
		id := seedMigrationRow(t, pool, "running")
		seedReference(t, pool, id, spaceVec(1))
		for i := range n {
			seedMigratableBlock(t, pool, fmt.Sprintf("rows-%d", i), fmt.Sprintf("content %d", i), "internal", time.Duration(n-i)*time.Minute)
		}
		return id
	}
	cycle := func(s *Scheduler, r *dream.Router, batch int) {
		t.Helper()
		if err := s.runEmbedMigrationCycle(ctx, r, migCfg(batch, 0)); err != nil {
			t.Fatalf("cycle: %v", err)
		}
	}
	stored := func(when string, want int64) {
		t.Helper()
		if got := countNextEmbedded(t, pool); got != want {
			t.Errorf("stored %s = %d, want %d", when, got, want)
		}
	}
	running := func(id string) {
		t.Helper()
		if st := readMigrationRow(t, pool, id); st.Status == "paused" {
			t.Errorf("paused: %v", *st.LastErr)
		}
	}
	paused := func(id string, naming ...string) {
		t.Helper()
		st := readMigrationRow(t, pool, id)
		if st.Status != "paused" || st.LastErr == nil {
			t.Fatalf("status = %q, last_error = %v, want paused", st.Status, st.LastErr)
		}
		for _, n := range naming {
			if !strings.Contains(*st.LastErr, n) {
				t.Errorf("last_error = %q, want it to name %q", *st.LastErr, n)
			}
		}
	}

	// Issue #536: the lookup of a stored block kept to the 20 000 oldest blocks,
	// and a row was checked against none behind them.
	t.Run("a_stored_block_behind_many_older_ones_is_found", func(t *testing.T) {
		defer resetMigrationFixture(t, pool)
		if _, err := pool.Exec(ctx, `INSERT INTO context_blocks (category, title, content, scope, is_archived, created_at)
			SELECT 'learnings', 'older ' || n, 'older', 'shared', true, now() - interval '1 day' FROM generate_series(1, 20000) n`); err != nil {
			t.Fatal(err)
		}
		id := start(4)
		a, moved := newSpaceServer(t, 1), newSpaceServer(t, 1)
		s := newSched()
		cycle(s, router(embedNextPoolRow("embed-a", a.url, 100)), 2)
		cycle(s, router(embedNextPoolRow("embed-a", moved.url, 100)), 2)
		if got := moved.calls.Load(); got != 4 {
			t.Errorf("calls of the row at its new address = %d, want 4: the reference, the stored block, two blocks", got)
		}
		stored("after both cycles", 4)
		running(id)
	})

	t.Run("a_row_that_moved_is_checked_and_stores", func(t *testing.T) {
		defer resetMigrationFixture(t, pool)
		id := start(4)
		a, moved := newSpaceServer(t, 1), newSpaceServer(t, 1)
		s := newSched()
		cycle(s, router(embedNextPoolRow("embed-a", a.url, 100)), 2)
		stored("after the first cycle", 2)
		calls := a.calls.Load()
		cycle(s, router(embedNextPoolRow("embed-a", moved.url, 100)), 2)
		stored("after the move", 4)
		if got := moved.calls.Load(); got != 4 {
			t.Errorf("calls of the row at its new address = %d, want 4: the reference, a stored block, two blocks", got)
		}
		if got := a.calls.Load(); calls != 3 || got != calls {
			t.Errorf("calls at the old address = %d before and %d after the move, want 3 and 3: the reference and two blocks", calls, got)
		}
		running(id)
	})

	t.Run("a_row_in_another_space_pauses_and_stores_nothing", func(t *testing.T) {
		defer resetMigrationFixture(t, pool)
		id := start(4)
		a, other := newSpaceServer(t, 1), newSpaceServer(t, 7)
		s := newSched()
		cycle(s, router(embedNextPoolRow("embed-a", a.url, 100)), 2)
		cycle(s, router(embedNextPoolRow("embed-a", other.url, 100)), 2)
		paused(id, "embed-a", "another space")
		stored("of the row's space", 2)
		if got := other.calls.Load(); got != 1 {
			t.Errorf("calls of the row in the other space = %d, want the reference alone", got)
		}
	})

	t.Run("to_backend_in_another_space_stores_no_first_vector", func(t *testing.T) {
		defer resetMigrationFixture(t, pool)
		id := start(2)
		cycle(newSched(), router(embedNextPoolRow("embed-a", newSpaceServer(t, 7).url, 100)), 2)
		paused(id, "embed-a", "another space", "to_backend")
		stored("by a to_backend of another space", 0)
	})

	t.Run("a_row_added_beside_is_checked_before_it_stores", func(t *testing.T) {
		defer resetMigrationFixture(t, pool)
		id := start(4)
		a, added := newSpaceServer(t, 1), newSpaceServer(t, 1)
		s := newSched()
		cycle(s, router(embedNextPoolRow("embed-a", a.url, 100)), 2)
		cycle(s, router(embedNextPoolRow("embed-a", a.url, 100), embedNextPoolRow("embed-added", added.url, 200)), 2)
		stored("after the row was added", 4)
		if got := added.calls.Load(); got != 4 {
			t.Errorf("calls of the added row = %d, want 4: the reference, a stored block, two blocks", got)
		}
		running(id)
	})

	// The pool is reloaded between a cycle's checks and its rounds: the row
	// serves a block in a configuration no check has seen. The block waits, and
	// the next cycle checks it.
	t.Run("a_row_that_moves_inside_a_cycle_waits_for_the_next_check", func(t *testing.T) {
		defer resetMigrationFixture(t, pool)
		id := start(4)
		a, moved := newSpaceServer(t, 1), newSpaceServer(t, 1)
		bp := backends.NewPool(nil, nil)
		bp.SeedSnapshotForTest([]backends.Backend{embedNextPoolRow("embed-a", a.url, 100)})
		s := schedOn(traced(t, &queryHook{match: "octet_length(title) + octet_length(content) + 2", before: func() {
			bp.SeedSnapshotForTest([]backends.Backend{embedNextPoolRow("embed-a", moved.url, 100)})
		}}))
		r := backfillRouter(bp, d)
		cycle(s, r, 2)
		if moved.calls.Load() == 0 {
			t.Fatal("premise: the row served no block at its new address")
		}
		stored("by a configuration nobody checked", 0)
		cycle(s, r, 2)
		stored("after its check", 2)
		running(id)
	})

	// A row of restricted trust may see only some of the blocks, maybe none the
	// migration stored: the reference carries no block's content.
	t.Run("a_restricted_row_is_held_to_the_reference", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			seed int
			want int64
		}{{"of_the_space", 1, 12}, {"of_another_space", 7, 8}} {
			t.Run(tc.name, func(t *testing.T) {
				defer resetMigrationFixture(t, pool)
				id := start(0)
				for i := range 12 {
					sens := "internal"
					if i >= 8 {
						sens = "public"
					}
					seedMigratableBlock(t, pool, fmt.Sprintf("trust-%02d", i), fmt.Sprintf("content %d", i), sens, time.Duration(100-i)*time.Minute)
				}
				a := embedNextPoolRow("embed-a", newSpaceServer(t, 1).url, 100)
				s := newSched()
				cycle(s, router(a), 8) // the internal blocks
				c := embedNextPoolRow("embed-c", newSpaceServer(t, tc.seed).url, 200)
				c.Trust = backends.TrustPublic
				cycle(s, router(a, c), 4)
				stored("with the restricted row at the head", tc.want)
				if tc.seed == 1 {
					running(id)
				} else {
					paused(id, "embed-c", "another space")
				}
			})
		}
	})

	// A row an active disable-profile takes out of the chain gets no request of
	// the check either, and its answer pauses nothing.
	t.Run("a_row_taken_out_by_a_profile_is_not_asked", func(t *testing.T) {
		defer resetMigrationFixture(t, pool)
		id := start(2)
		out := newSpaceServer(t, 7)
		bp := backends.NewPool(nil, nil)
		off := embedNextPoolRow("embed-off", out.url, 200)
		bp.SeedSnapshotDisabledByForTest([]backends.Backend{embedNextPoolRow("embed-a", newSpaceServer(t, 1).url, 100), off}, map[string]string{off.ID: "eject"})
		cycle(newSched(), backfillRouter(bp, d), 2)
		stored("by the other row", 2)
		running(id)
		if got := out.calls.Load(); got != 0 {
			t.Errorf("calls of the row the profile takes out = %d, want 0", got)
		}
	})

	// The first vectors came from to_backend alone, and the other rows waited
	// for them: one that was down paused the migration though another row
	// served.
	t.Run("to_backend_that_is_down_holds_no_other_row", func(t *testing.T) {
		defer resetMigrationFixture(t, pool)
		id := start(2)
		cycle(newSched(), router(embedNextPoolRow("embed-a", testrefused.URL(t), 200), embedNextPoolRow("embed-b", newSpaceServer(t, 1).url, 100)), 2)
		stored("by the row beside to_backend", 2)
		running(id)
	})

	// A row that serves its blocks and fails the check on the wire: they wait,
	// and after migrationRowMisses cycles the migration says why. A resume gives
	// the row its full time again (second review of harrier wave 1c, R1).
	t.Run("a_check_that_cannot_be_made_pauses_with_the_reason", func(t *testing.T) {
		defer resetMigrationFixture(t, pool)
		id := start(2)
		a := newSpaceServer(t, 1)
		fail := func(w http.ResponseWriter, input string) bool {
			if strings.Contains(input, embedmigration.ReferenceText) {
				http.Error(w, "boom", http.StatusInternalServerError)
				return true
			}
			return false
		}
		a.before.Store(&fail)
		s := newSched()
		r := router(embedNextPoolRow("embed-a", a.url, 100))
		for i := range migrationRowMisses + 1 {
			if st := readMigrationRow(t, pool, id); st.Status == "paused" {
				t.Fatalf("paused after %d cycles: %s", i, *st.LastErr)
			}
			cycle(s, r, 2)
		}
		paused(id, "embed-a", "500", fmt.Sprintf("%d cycles", migrationRowMisses))
		stored("before the check was made", 0)
		if err := embedmigration.Transition(ctx, pool, id, embedmigration.StatusPaused, embedmigration.StatusRunning); err != nil {
			t.Fatal(err)
		}
		cycle(s, r, 2)
		running(id)
		a.before.Store(nil)
		cycle(s, r, 2)
		stored("once the check is made", 2)
	})

	// The reference is of the migration's space, a vector the migration stored
	// is not: whatever put it there, the row is compared with it as well.
	t.Run("a_stored_vector_in_another_space_pauses", func(t *testing.T) {
		defer resetMigrationFixture(t, pool)
		id := start(3)
		var block string
		if err := pool.QueryRow(ctx, `UPDATE context_blocks SET embedding_next = $1, embed_model_next = $2 WHERE title = 'rows-0' RETURNING id::text`,
			pgvec.NewVector(spaceVec(7)), migToModel).Scan(&block); err != nil {
			t.Fatal(err)
		}
		cycle(newSched(), router(embedNextPoolRow("embed-a", newSpaceServer(t, 1).url, 100)), 2)
		paused(id, "embed-a", "another space", block)
		stored("beside it", 1)
	})

	// Issue #650, point 2: a read that failed left the cycle to go on as if
	// nothing were stored. The reference that cannot be read holds back every
	// configuration not checked yet, and only those.
	t.Run("a_reference_that_cannot_be_read_stores_nothing_unchecked", func(t *testing.T) {
		defer resetMigrationFixture(t, pool)
		id := start(6)
		failer := &referenceReadFailer{}
		s := schedOn(traced(t, failer))
		a := router(embedNextPoolRow("embed-a", newSpaceServer(t, 1).url, 100))
		failer.fail.Store(true)
		cycle(s, a, 2)
		stored("with the reference unread", 0)
		failer.fail.Store(false)
		cycle(s, a, 2)
		stored("after the check", 2)
		failer.fail.Store(true)
		cycle(s, a, 2)
		stored("by the checked row with the reference unread", 4)
		running(id)
	})

	// A migration of a release before 211 has no reference, and one whose
	// vectors such a release stored beside it counts more than were held to it:
	// nothing is stored, the pause says why, and the confirm refuses.
	t.Run("a_migration_without_a_reference_or_with_vectors_beside_it", func(t *testing.T) {
		for _, tc := range []struct {
			name, sql, naming, way string
			want                   error
		}{
			{"no_reference", `UPDATE context_embed_migrations SET reference_text = NULL, reference_vector = NULL`, "no space reference", "the release that created it", embedmigration.ErrNoReference},
			{"vectors_beside_it", `UPDATE context_embed_migrations SET migrated_count = migrated_count + 3`, "3 counted", "stop that ctxd", embedmigration.ErrVectorsBesideReference},
		} {
			t.Run(tc.name, func(t *testing.T) {
				defer resetMigrationFixture(t, pool)
				id := start(4)
				r := router(embedNextPoolRow("embed-a", newSpaceServer(t, 1).url, 100))
				s := newSched()
				cycle(s, r, 2)
				if _, err := pool.Exec(ctx, tc.sql); err != nil {
					t.Fatal(err)
				}
				cycle(s, r, 2)
				paused(id, tc.naming, tc.way, "Migration 211", "purge")
				stored("after it", 2)
				if _, err := pool.Exec(ctx, `UPDATE context_embed_migrations SET status = 'verifying', verify_started_at = now(),
					verify_report = '{"result":"green"}'`); err != nil {
					t.Fatal(err)
				}
				if _, err := ConfirmEmbedMigration(ctx, pool, backends.NewPool(pool, nil), id); !errors.Is(err, ErrConfirmUnreferenced) || !errors.Is(err, tc.want) {
					t.Errorf("confirm: %v, want %v for %v", err, ErrConfirmUnreferenced, tc.want)
				}
			})
		}
	})

	// An abort that comes after the round's last look waits for its commit, so
	// the purge or the create after the abort sees what it stored.
	t.Run("an_abort_beside_a_commit_waits_for_it", func(t *testing.T) {
		defer resetMigrationFixture(t, pool)
		id := start(1)
		aborted := make(chan error, 1)
		look := &afterQuery{match: "SELECT true FROM context_embed_migrations", after: func() {
			go func() {
				aborted <- embedmigration.Transition(ctx, pool, id, embedmigration.StatusRunning, embedmigration.StatusAborted, embedmigration.WithAbortReason("test"))
			}()
			for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
				var waits bool
				if err := pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_stat_activity WHERE wait_event_type = 'Lock' AND query LIKE 'UPDATE context_embed_migrations SET status%')`).Scan(&waits); err != nil {
					t.Error(err)
					return
				}
				if waits {
					return
				}
				if len(aborted) > 0 {
					t.Error("the abort went through between the round's look and its commit")
					return
				}
			}
			t.Error("the abort neither waited nor went through")
		}}
		cycle(schedOn(traced(t, look)), router(embedNextPoolRow("embed-a", newSpaceServer(t, 1).url, 100)), 1)
		select {
		case err := <-aborted:
			if err != nil {
				t.Fatalf("abort: %v", err)
			}
		case <-time.After(30 * time.Second):
			t.Fatal("the abort did not end after the round's commit, or the round never looked")
		}
		if n, err := embedmigration.Purge(ctx, pool, 0); err != nil || n != 1 {
			t.Errorf("purge after the abort cleared %d (%v), want the round's vector", n, err)
		}
	})

	// A round holds its blocks over the wire call, and meanwhile the migration
	// is aborted, its vectors purged and the next one created for another space.
	// What the round got belongs to neither.
	t.Run("a_round_of_an_aborted_migration_stores_nothing_beside_the_next", func(t *testing.T) {
		defer resetMigrationFixture(t, pool)
		first := start(2)
		a := newSpaceServer(t, 1)
		reached, release := make(chan struct{}), make(chan struct{})
		var once sync.Once
		hold := func(_ http.ResponseWriter, input string) bool {
			if strings.Contains(input, "rows-") {
				once.Do(func() { close(reached) })
				select {
				case <-release:
				case <-time.After(time.Minute):
				}
			}
			return false
		}
		a.before.Store(&hold)
		done := make(chan error, 1)
		go func() {
			done <- newSched().runEmbedMigrationCycle(ctx, router(embedNextPoolRow("embed-a", a.url, 100)), migCfg(1, 0))
		}()
		select {
		case <-reached:
		case <-time.After(30 * time.Second):
			t.Fatal("the round never reached its endpoint")
		}
		if err := embedmigration.Transition(ctx, pool, first, embedmigration.StatusRunning, embedmigration.StatusAborted, embedmigration.WithAbortReason("test")); err != nil {
			t.Fatal(err)
		}
		if _, err := embedmigration.Purge(ctx, pool, 0); err != nil {
			t.Fatal(err)
		}
		next := seedMigrationRow(t, pool, "running")
		seedReference(t, pool, next, spaceVec(7))
		close(release)
		if err := <-done; err != nil {
			t.Fatalf("cycle: %v", err)
		}
		stored("by the aborted migration's round", 0)
		if st := readMigrationRow(t, pool, first); st.Migrated != 0 {
			t.Errorf("the aborted migration counts %d stored vectors, want 0", st.Migrated)
		}
	})
}
