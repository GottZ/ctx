//go:build integration

// The swap window of the background backfill (harrier W1d): no vector of
// another model than the one the serving column holds may land in
// context_blocks.embedding — in any order of the backend choice, the swap of
// a confirm or a rollback, and the pool reload, on one instance and on two
// with pools of their own.
//
// Two instances share the database: A confirms (or rolls back) with its own
// pool; B loaded the rows before the swap and has not seen its NOTIFY yet.
// Before W1d B wrote the vector of the model its snapshot named into the
// swapped column after the one-shot sweep of A had run — same length, no
// error, a wrong neighbour for good. The pick of the background backfill
// holds its row until the commit, so a swap that starts after the pick waits
// for it and moves the vector with the column (pick_held_*).
//
//	go test -tags=integration ./internal/events/ -run TestEmbedSwapWindow -count=1 -v
package events

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/config"
	"github.com/GottZ/ctx/internal/dispatch"
	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

// swapWindowServer is an Ollama /api/embed endpoint that routes by model
// name: from_model and to_model each answer a vector of their own, any other
// name 404. onEmbed runs with the requested model before the answer.
type swapWindowServer struct {
	srv     *httptest.Server
	mu      sync.Mutex
	models  []string
	onEmbed func(model string)
}

func newSwapWindowServer(t *testing.T) *swapWindowServer {
	t.Helper()
	s := &swapWindowServer{}
	s.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Model string `json:"model"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		seed := 0
		switch req.Model {
		case migFromModel:
			seed = 1
		case migToModel:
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
		_ = json.NewEncoder(w).Encode(map[string]any{"embeddings": [][]float64{vec}, "prompt_eval_count": 3})
	}))
	t.Cleanup(s.srv.Close)
	return s
}

func (s *swapWindowServer) setHook(f func(model string)) {
	s.mu.Lock()
	s.onEmbed = f
	s.mu.Unlock()
}

func (s *swapWindowServer) take() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := s.models
	s.models = nil
	return out
}

// seedSwapWindowReady is seedConfirmReady with the flip target on host: a
// verifying migration with a green report, the _next indexes and one armed
// _global embed row.
func seedSwapWindowReady(t *testing.T, pool *pgxpool.Pool, host string) string {
	t.Helper()
	ctx := context.Background()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin tx: %v", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	b := &backends.Backend{
		Name: cutoverBackendName, Host: host, Protocol: backends.ProtocolOllama,
		ProviderClass: backends.ProviderGeneric, Trust: backends.TrustFull,
		Locality: backends.LocalityLocal, Roles: []string{backends.RoleEmbed},
		ModelMap: flippableModelMap(), Enabled: true, Scope: backends.GlobalScope,
	}
	if _, err := store.CreateBackend(ctx, tx, b, nil); err != nil {
		t.Fatalf("create backend: %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("commit backend: %v", err)
	}
	ensureNextIndexes(t, pool)
	migID := seedMigrationRow(t, pool, "verifying")
	stampGreenReport(t, pool, migID, 0)
	return migID
}

// loadedPool is an instance's backend pool, loaded from the database now.
func loadedPool(t *testing.T, pool *pgxpool.Pool) *backends.Pool {
	t.Helper()
	bp := backends.NewPool(pool, nil)
	if err := bp.Reload(context.Background()); err != nil {
		t.Fatalf("reload pool: %v", err)
	}
	return bp
}

// servingLabels counts the live serving vectors by their model label.
func servingLabels(t *testing.T, pool *pgxpool.Pool) map[string]int {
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

// onlyServing fails when the serving column holds a vector labeled with
// another model than want.
func onlyServing(t *testing.T, pool *pgxpool.Pool, want, when string) {
	t.Helper()
	for m, n := range servingLabels(t, pool) {
		if m != want {
			t.Fatalf("%s: the serving column holds %d vector(s) of %q, but its space is %q — a vector of another model landed in the swapped column (labels %v)",
				when, n, m, want, servingLabels(t, pool))
		}
	}
}

// waitSnapshotModel waits until the instance's snapshot resolves the embed
// role of the flip target to want — the reload after a refusal runs in the
// background — and returns what it names last.
func waitSnapshotModel(t *testing.T, bp *backends.Pool, want string) string {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		if m := snapshotModel(t, bp); m == want || time.Now().After(deadline) {
			return m
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// snapshotModel is the model the instance's snapshot resolves for the embed
// role of the flip target.
func snapshotModel(t *testing.T, bp *backends.Pool) string {
	t.Helper()
	for _, b := range bp.Snapshot() {
		if b.Name == cutoverBackendName {
			return b.ModelFor(backends.RoleEmbed).Model
		}
	}
	t.Fatalf("flip target %s not in the snapshot", cutoverBackendName)
	return ""
}

func TestEmbedSwapWindow_Integration(t *testing.T) {
	ctx := context.Background()
	// Each case on a database of its own: a confirm leaves the columns
	// swapped.
	world := func(t *testing.T) (*pgxpool.Pool, *Scheduler) {
		pool := testdb.SetupTestDB(t)
		return pool, NewScheduler(pool, config.NewStore(&config.Config{}), backends.NewPool(nil, nil), StartupConfig{})
	}
	es := newSwapWindowServer(t)
	d := dispatch.New(nil, dispatch.DefaultSettings())
	t.Cleanup(d.Close)
	cfg := headOfLineCfg()

	// Instance B: loaded the rows before the confirm, then A confirms; B's
	// next backfill chose its backend from the snapshot of before.
	t.Run("confirm_stale_instance", func(t *testing.T) {
		pool, s := world(t)
		migID := seedSwapWindowReady(t, pool, es.srv.URL)
		seedPendingBlock(t, pool, "w1d confirm stale", time.Hour)
		poolB := loadedPool(t, pool)
		if _, err := ConfirmEmbedMigration(ctx, pool, backends.NewPool(pool, nil), migID); err != nil {
			t.Fatalf("confirm by A: %v", err)
		}
		es.take()

		embedded, err := s.backfillOneEmbedding(ctx, backfillRouter(poolB, d), cfg, nil)
		onlyServing(t, pool, migToModel, "after B's backfill with the snapshot of before the confirm")
		if err != nil || embedded {
			t.Fatalf("B's stale backfill: embedded=%v err=%v, want the write refused without an error", embedded, err)
		}
		if got := es.take(); len(got) != 1 || got[0] != migFromModel {
			t.Fatalf("B embedded with %v, want one call with its stale %q", got, migFromModel)
		}
		if n := pendingCount(t, pool); n != 1 {
			t.Fatalf("pending blocks after the refusal = %d, want 1 (the block waits for the next cycle)", n)
		}
		if m := waitSnapshotModel(t, poolB, migToModel); m != migToModel {
			t.Fatalf("after the refusal B's snapshot names %q, want %q: the refusal reloads the pool", m, migToModel)
		}

		embedded, err = s.backfillOneEmbedding(ctx, backfillRouter(poolB, d), cfg, nil)
		if err != nil || !embedded {
			t.Fatalf("B's next backfill: embedded=%v err=%v, want the block embedded", embedded, err)
		}
		if got := es.take(); len(got) != 1 || got[0] != migToModel {
			t.Fatalf("B's next backfill embedded with %v, want %q", got, migToModel)
		}
		onlyServing(t, pool, migToModel, "after B's reloaded backfill")
		if n := servingLabels(t, pool)[migToModel]; n != 1 {
			t.Fatalf("serving vectors of %q = %d, want 1", migToModel, n)
		}
	})

	// Mirror: B reloaded after the confirm, then A rolls back.
	t.Run("rollback_stale_instance", func(t *testing.T) {
		pool, s := world(t)
		migID := seedSwapWindowReady(t, pool, es.srv.URL)
		seedPendingBlock(t, pool, "w1d rollback stale", time.Hour)
		if _, err := ConfirmEmbedMigration(ctx, pool, backends.NewPool(pool, nil), migID); err != nil {
			t.Fatalf("confirm by A: %v", err)
		}
		poolB := loadedPool(t, pool)
		if m := snapshotModel(t, poolB); m != migToModel {
			t.Fatalf("B after the confirm names %q, want %q", m, migToModel)
		}
		if _, err := RollbackEmbedMigration(ctx, pool, backends.NewPool(pool, nil), migID, "w1d swap window"); err != nil {
			t.Fatalf("rollback by A: %v", err)
		}
		es.take()

		embedded, err := s.backfillOneEmbedding(ctx, backfillRouter(poolB, d), cfg, nil)
		onlyServing(t, pool, migFromModel, "after B's backfill with the snapshot of before the rollback")
		if err != nil || embedded {
			t.Fatalf("B's stale backfill: embedded=%v err=%v, want the write refused without an error", embedded, err)
		}
		if m := waitSnapshotModel(t, poolB, migFromModel); m != migFromModel {
			t.Fatalf("after the refusal B's snapshot names %q, want %q", m, migFromModel)
		}
		embedded, err = s.backfillOneEmbedding(ctx, backfillRouter(poolB, d), cfg, nil)
		if err != nil || !embedded {
			t.Fatalf("B's next backfill: embedded=%v err=%v, want the block embedded", embedded, err)
		}
		onlyServing(t, pool, migFromModel, "after B's reloaded backfill")
		if n := servingLabels(t, pool)[migFromModel]; n != 1 {
			t.Fatalf("serving vectors of %q = %d, want 1", migFromModel, n)
		}
	})

	// One instance, the swap starts while the backfill holds its pick: the
	// swap waits for the commit, the vector is written for the column it
	// was chosen for and moves with it. No refusal, no deadlock. The block of
	// the confirm is one written after the watermark: since the swap holds
	// the arms' rounds back before its completeness re-check (issue #666),
	// the round's vector of a block from before the watermark is in that
	// re-check (pick_held_across_confirm_before_the_watermark below).
	for _, dir := range []string{"confirm", "rollback"} {
		t.Run("pick_held_across_"+dir, func(t *testing.T) {
			pool, s := world(t)
			defer es.setHook(nil)
			migID := seedSwapWindowReady(t, pool, es.srv.URL)
			oldModel, newModel := migFromModel, migToModel
			if dir == "rollback" {
				if _, err := ConfirmEmbedMigration(ctx, pool, backends.NewPool(pool, nil), migID); err != nil {
					t.Fatalf("confirm: %v", err)
				}
				oldModel, newModel = migToModel, migFromModel
			}
			age := time.Hour
			if dir == "confirm" {
				age = -time.Hour // written after the watermark
			}
			seedPendingBlock(t, pool, "w1d held "+dir, age)
			poolB := loadedPool(t, pool)
			swapErr := make(chan error, 1)
			var once sync.Once
			es.setHook(func(string) {
				once.Do(func() {
					go func() {
						var err error
						if dir == "confirm" {
							_, err = ConfirmEmbedMigration(context.Background(), pool, backends.NewPool(pool, nil), migID)
						} else {
							_, err = RollbackEmbedMigration(context.Background(), pool, backends.NewPool(pool, nil), migID, "w1d held pick")
						}
						swapErr <- err
					}()
					waitForLockWaiter(t, pool)
				})
			})
			embedded, err := s.backfillOneEmbedding(ctx, backfillRouter(poolB, d), cfg, nil)
			if err != nil || !embedded {
				t.Fatalf("backfill with the pick held: embedded=%v err=%v, want embedded (the swap waited for it)", embedded, err)
			}
			select {
			case err := <-swapErr:
				if err != nil {
					t.Fatalf("%s after the held pick: %v", dir, err)
				}
			case <-time.After(30 * time.Second):
				t.Fatalf("%s did not finish within 30 s", dir)
			}
			onlyServing(t, pool, newModel, "after the "+dir)
			// The vector was written for the column of oldModel and moved with
			// it: embedding_old after a confirm, embedding_next after a rollback.
			col, label := "embedding_old", "embed_model_old"
			if dir == "rollback" {
				col, label = "embedding_next", "embed_model_next"
			}
			var moved int
			if err := pool.QueryRow(ctx,
				`SELECT count(*) FROM context_blocks WHERE `+col+` IS NOT NULL AND `+label+` = $1`, oldModel).Scan(&moved); err != nil {
				t.Fatalf("read %s: %v", col, err)
			}
			if moved != 1 {
				t.Fatalf("%s holds %d vector(s) of %q, want the one the backfill wrote before the swap", col, moved, oldModel)
			}
		})
	}

	// The same with a block from before the watermark that had no vector
	// yet: the swap holds the arms' rounds back first (issue #666), so the
	// round commits the old model's vector before the completeness re-check,
	// which then finds that block without its new-space vector and refuses
	// the confirm (before, it ran ahead of the round's commit and the vector
	// moved to embedding_old, leaving the block without a serving vector).
	// Nothing is swapped; the arm migrates the block and the confirm is made
	// again.
	t.Run("pick_held_across_confirm_before_the_watermark", func(t *testing.T) {
		pool, s := world(t)
		defer es.setHook(nil)
		migID := seedSwapWindowReady(t, pool, es.srv.URL)
		seedPendingBlock(t, pool, "w1d held before the watermark", time.Hour)
		poolB := loadedPool(t, pool)
		swapErr := make(chan error, 1)
		var once sync.Once
		es.setHook(func(string) {
			once.Do(func() {
				go func() {
					_, err := ConfirmEmbedMigration(context.Background(), pool, backends.NewPool(pool, nil), migID)
					swapErr <- err
				}()
				waitForLockWaiter(t, pool)
			})
		})
		embedded, err := s.backfillOneEmbedding(ctx, backfillRouter(poolB, d), cfg, nil)
		if err != nil || !embedded {
			t.Fatalf("backfill with the pick held: embedded=%v err=%v, want embedded (the swap waited for it)", embedded, err)
		}
		select {
		case err := <-swapErr:
			if !errors.Is(err, ErrConfirmIncomplete) {
				t.Fatalf("confirm after the held pick of a block from before the watermark: %v; want ErrConfirmIncomplete", err)
			}
		case <-time.After(30 * time.Second):
			t.Fatal("confirm did not finish within 30 s")
		}
		if st := readMigrationRow(t, pool, migID); st.Status != "verifying" {
			t.Fatalf("status after the refused confirm = %s, want verifying", st.Status)
		}
		onlyServing(t, pool, migFromModel, "after the refused confirm")
		if columnExistsT(t, pool, "embedding_old") {
			t.Fatal("embedding_old exists after the refused confirm: the swap wrote something")
		}
	})
}
