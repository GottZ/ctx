//go:build integration

// F-W10 (design/04 §4.4, "Hintergrund-Arme behandeln es wie einen
// AdmissionError"): a backfill whose every ctx peer answered busy is
// deferred to the next run — no failure memo, no back-off for the block —
// like the Q-I3 defer of a busy follow-up target; its peers' rows stay
// without a failure.
//
//	go test -tags=integration ./internal/events/ -run TestBackfillPeerBusyDefers -count=1 -v
package events

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/config"
	"github.com/GottZ/ctx/internal/dispatch"
	"github.com/GottZ/ctx/internal/embed"
	"github.com/GottZ/ctx/internal/testdb"
)

func TestBackfillPeerBusyDefers(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	s := NewScheduler(pool, config.NewStore(&config.Config{}), backends.NewPool(nil, nil), StartupConfig{})
	seedPendingBlock(t, pool, "peer-busy", time.Hour)
	defer clearBlocks(t, pool)

	var busy atomic.Bool
	busy.Store(true)
	vec := make([]float64, embed.TargetDims)
	for i := range vec {
		vec[i] = float64((i % 2) * 2)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if busy.Load() {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Retry-After", "2")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"error":{"type":"rate_limit_error","code":"server_busy","message":"The server is busy."}}`))
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"embeddings": [][]float64{vec}, "prompt_eval_count": 3})
	}))
	t.Cleanup(srv.Close)
	row := embedPoolRow("peer", srv.URL, 100)
	row.ProviderClass = backends.ProviderCtx
	bpool := backends.NewPool(nil, nil)
	bpool.SeedSnapshotForTest([]backends.Backend{row})
	d := dispatch.New(nil, dispatch.DefaultSettings())
	t.Cleanup(d.Close)

	ok, err := s.backfillOneEmbedding(ctx, backfillRouter(bpool, d), qi3Cfg(), nil)
	if err != nil || ok {
		t.Fatalf("backfill with every peer busy = (%v, %v), want (false, nil): deferred", ok, err)
	}
	var memos int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM context_embed_failures`).Scan(&memos); err != nil {
		t.Fatal(err)
	}
	if memos != 0 {
		t.Fatalf("%d failure memo(s) after a busy peer, want 0 — busy is no failure of the block", memos)
	}
	if got := pendingCount(t, pool); got != 1 {
		t.Fatalf("pending = %d, want 1 (deferred, not lost)", got)
	}
	for _, st := range bpool.Status() {
		if st.ConsecutiveFails != 0 || st.EffectiveState != "active" {
			t.Fatalf("peer row after busy: %+v, want no failure", st)
		}
	}
	// The next run, with room at the peer, embeds the block.
	busy.Store(false)
	if ok, err := s.backfillOneEmbedding(ctx, backfillRouter(bpool, d), qi3Cfg(), nil); err != nil || !ok {
		t.Fatalf("next run = (%v, %v), want (true, nil)", ok, err)
	}
}
