//go:build integration

// The swap window of the query path's inline backfill (harrier W1d):
// backfillPending chooses its backend from the pool snapshot, embeds over the
// wire without holding the block, and writes afterwards. A confirm or a
// rollback that commits in between — on this instance or on another one — must
// not leave the vector of the model the snapshot named in the swapped column.
// Before W1d it did: same length, no error, after the sweep had already run.
//
//	go test -tags=integration ./internal/handler/ -run TestBackfillPending_SwapWindow -count=1 -v
package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/blocktype"
	"github.com/GottZ/ctx/internal/config"
	"github.com/GottZ/ctx/internal/events"
	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

// swapEmbedServer routes by model name like emcEmbedEndpoint (each of
// emcFromModel and emcToModel its own vector, any other name 404) and runs
// onEmbed with the model before it answers.
type swapEmbedServer struct {
	mu      sync.Mutex
	models  []string
	onEmbed func(model string)
}

func (s *swapEmbedServer) start(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Model string `json:"model"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		seed := 0
		switch req.Model {
		case emcFromModel:
			seed = 1
		case emcToModel:
			seed = 2
		default:
			http.Error(w, `{"error":"model not found"}`, http.StatusNotFound)
			return
		}
		s.mu.Lock()
		s.models = append(s.models, req.Model)
		hook := s.onEmbed
		s.mu.Unlock()
		if hook != nil {
			hook(req.Model)
		}
		vec := make([]float64, 1024)
		for i := range vec {
			vec[i] = float64((i*seed*7919)%13) - 6
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"embeddings": [][]float64{vec}})
	}))
	t.Cleanup(srv.Close)
	return srv
}

func (s *swapEmbedServer) setHook(f func(model string)) {
	s.mu.Lock()
	s.onEmbed = f
	s.mu.Unlock()
}

func (s *swapEmbedServer) take() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := s.models
	s.models = nil
	return out
}

// swapLabels counts the live serving vectors by their model label.
func swapLabels(t *testing.T, pool *pgxpool.Pool) map[string]int {
	t.Helper()
	rows, err := pool.Query(context.Background(),
		`SELECT coalesce(embed_model, '<none>'), count(*) FROM context_blocks
		  WHERE embedding IS NOT NULL AND NOT is_archived GROUP BY 1`)
	if err != nil {
		t.Fatalf("serving labels: %v", err)
	}
	defer rows.Close()
	out := map[string]int{}
	for rows.Next() {
		var m string
		var n int
		if err := rows.Scan(&m, &n); err != nil {
			t.Fatalf("serving labels: %v", err)
		}
		out[m] = n
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("serving labels: %v", err)
	}
	return out
}

func swapOnlyServing(t *testing.T, pool *pgxpool.Pool, want, when string) {
	t.Helper()
	for m, n := range swapLabels(t, pool) {
		if m != want {
			t.Fatalf("%s: the serving column holds %d vector(s) of %q, but its space is %q — a vector of another model landed in the swapped column (labels %v)",
				when, n, m, want, swapLabels(t, pool))
		}
	}
}

func swapSnapshotModel(t *testing.T, bp *backends.Pool) string {
	t.Helper()
	for _, b := range bp.Snapshot() {
		if b.Name == emcBackendName {
			return b.ModelFor(backends.RoleEmbed).Model
		}
	}
	t.Fatalf("%s not in the snapshot", emcBackendName)
	return ""
}

func TestBackfillPending_SwapWindow(t *testing.T) {
	ctx := context.Background()
	// Each case on a database of its own (reset): a confirm leaves the
	// columns swapped.
	var pool *pgxpool.Pool
	const scope = "private"
	cfg := &config.Config{EmbedBackfill: config.EmbedBackfillConfig{
		SyncCap: 1, MaxTokens: 1_000_000, BackoffBase: time.Minute, BackoffCap: time.Hour,
	}}
	es := &swapEmbedServer{}
	srv := es.start(t)

	reset := func(t *testing.T) {
		t.Helper()
		pool = testdb.SetupTestDB(t)
	}
	// ready seeds a verifying migration with a green report, its _next
	// indexes, the armed embed row on the stub and one pending block.
	ready := func(t *testing.T, title string) (migID, blockID string) {
		t.Helper()
		emcSeedModels(t, pool)
		emcSeedBackendAt(t, pool, srv.URL)
		emcNextIndexes(t, pool)
		if err := pool.QueryRow(ctx,
			`INSERT INTO context_embed_migrations (from_model, to_model, to_backend, status,
			        total_blocks, verify_started_at, verify_report, reference_text, reference_vector)
			 VALUES ($1, $2, $3, 'verifying', 0, now(), $4::jsonb, 'text', array_fill(1::real, ARRAY[1024])::vector) RETURNING id::text`,
			emcFromModel, emcToModel, emcBackendName,
			`{"result":"green","to_model":"`+emcToModel+`","completeness":{"result":"green","visibility_loss":0}}`,
		).Scan(&migID); err != nil {
			t.Fatalf("seed verifying migration: %v", err)
		}
		b, err := store.UpsertBlock(ctx, pool, "learnings", title, "the text of "+title, nil, nil, scope, true, store.SensitivityWrite{}, "knowledge")
		if err != nil {
			t.Fatalf("seed block: %v", err)
		}
		return migID, b.ID
	}
	loaded := func(t *testing.T) *backends.Pool {
		t.Helper()
		bp := backends.NewPool(pool, nil)
		if err := bp.Reload(ctx); err != nil {
			t.Fatalf("reload: %v", err)
		}
		return bp
	}
	handlerOn := func(bp *backends.Pool) *QueryHandler {
		st := &countingStore{}
		st.cfg.Store(snapshotTestConfig())
		return NewQueryHandler(pool, st, bp, nil, blocktype.NewRegistry(), snapshotTestAdmitter(t))
	}
	confirm := func(bp *backends.Pool, id string) error {
		_, err := events.ConfirmEmbedMigration(context.Background(), pool, bp, id)
		return err
	}
	rollback := func(bp *backends.Pool, id string) error {
		_, err := events.RollbackEmbedMigration(context.Background(), pool, bp, id, "w1d swap window")
		return err
	}
	// refusedThenServed: the pass whose write was refused embedded nothing and
	// left the block pending without a memo; the instance's pool names the
	// serving model now, and the next pass embeds the block with it.
	refusedThenServed := func(t *testing.T, h *QueryHandler, bp *backends.Pool, blockID, serving string, n int) {
		t.Helper()
		if n != 0 {
			t.Fatalf("the pass reported %d block(s) embedded, want 0 (its write was refused)", n)
		}
		var memos int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM context_embed_failures WHERE block_id = $1::uuid`, blockID).Scan(&memos); err != nil {
			t.Fatal(err)
		}
		if memos != 0 {
			t.Fatalf("the refused block carries %d memo(s), want none: the refusal is not the block's fault", memos)
		}
		deadline := time.Now().Add(10 * time.Second) // the reload after a refusal runs in the background
		for swapSnapshotModel(t, bp) != serving && time.Now().Before(deadline) {
			time.Sleep(10 * time.Millisecond)
		}
		if m := swapSnapshotModel(t, bp); m != serving {
			t.Fatalf("after the refusal the instance's snapshot names %q, want %q", m, serving)
		}
		es.take()
		if n := h.backfillPending(ctx, nil, []string{scope}, h.embedAdmission(), cfg); n != 1 {
			t.Fatalf("the next pass embedded %d block(s), want 1", n)
		}
		if got := es.take(); len(got) != 1 || got[0] != serving {
			t.Fatalf("the next pass embedded with %v, want %q", got, serving)
		}
		swapOnlyServing(t, pool, serving, "after the next pass")
	}

	// One instance: the confirm runs on the handler's own pool while the
	// pass waits for its vector (choice before the swap, write after it).
	t.Run("confirm_during_the_embed", func(t *testing.T) {
		reset(t)
		defer es.setHook(nil)
		migID, blockID := ready(t, "w1d confirm during")
		bp := loaded(t)
		h := handlerOn(bp)
		var once sync.Once
		es.setHook(func(string) {
			once.Do(func() {
				if err := confirm(bp, migID); err != nil {
					t.Errorf("confirm during the embed: %v", err)
				}
			})
		})
		n := h.backfillPending(ctx, nil, []string{scope}, h.embedAdmission(), cfg)
		es.setHook(nil)
		swapOnlyServing(t, pool, emcToModel, "after a pass whose embed straddled the confirm")
		refusedThenServed(t, h, bp, blockID, emcToModel, n)
	})

	t.Run("rollback_during_the_embed", func(t *testing.T) {
		reset(t)
		defer es.setHook(nil)
		migID, blockID := ready(t, "w1d rollback during")
		if err := confirm(backends.NewPool(pool, nil), migID); err != nil {
			t.Fatalf("confirm: %v", err)
		}
		bp := loaded(t)
		h := handlerOn(bp)
		var once sync.Once
		es.setHook(func(string) {
			once.Do(func() {
				if err := rollback(bp, migID); err != nil {
					t.Errorf("rollback during the embed: %v", err)
				}
			})
		})
		n := h.backfillPending(ctx, nil, []string{scope}, h.embedAdmission(), cfg)
		es.setHook(nil)
		swapOnlyServing(t, pool, emcFromModel, "after a pass whose embed straddled the rollback")
		refusedThenServed(t, h, bp, blockID, emcFromModel, n)
	})

	// Two instances: A confirms with its own pool; B loaded the rows before
	// and has not seen the NOTIFY when its next request backfills.
	t.Run("confirm_on_another_instance", func(t *testing.T) {
		reset(t)
		migID, blockID := ready(t, "w1d confirm elsewhere")
		bpB := loaded(t)
		h := handlerOn(bpB)
		if err := confirm(backends.NewPool(pool, nil), migID); err != nil {
			t.Fatalf("confirm by A: %v", err)
		}
		n := h.backfillPending(ctx, nil, []string{scope}, h.embedAdmission(), cfg)
		swapOnlyServing(t, pool, emcToModel, "after B's pass with the snapshot of before the confirm")
		refusedThenServed(t, h, bpB, blockID, emcToModel, n)
	})
}
