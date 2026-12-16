//go:build integration

// Review finding M2 (harrier wave 1, round 3), the arm's side: a length
// refusal now goes on to the next row of the chain — for the query path and
// the backfill the next row is safe, it holds its own answer against the
// register. The migration arm does not take that way round: an endpoint that
// answers to_model's name with another model is a broken arming, and a block
// stored from a fallback row would hide it until the confirm. The arm pauses
// with the guard's message, as before; nothing is stored and no memo is
// written per block.
//
// Run: `go test -tags=integration ./internal/events/ -run TestEmbedMigrateLengthRefusalPausesBesideAFallback -count=1 -v`.
package events

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/config"
	"github.com/GottZ/ctx/internal/dispatch"
	"github.com/GottZ/ctx/internal/testdb"
)

func TestEmbedMigrateLengthRefusalPausesBesideAFallback(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	defer resetMigrationFixture(t, pool)
	migID := seedMigrationRow(t, pool, "running") // to_model registered with 1024 (seedMigrationModels)
	seedMigratableBlock(t, pool, "len-victim-beside-fallback", "content", "internal", time.Hour)
	answer := func(n int) *httptest.Server {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			vec := make([]float64, n)
			for i := range vec {
				vec[i] = float64((i % 2) * 2)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"embeddings": [][]float64{vec}})
		}))
		t.Cleanup(srv.Close)
		return srv
	}
	prof := backends.EmbedProfiles{migFromModel: {NativeDims: 1024, StoredDims: 1024}, migToModel: {NativeDims: 1024, StoredDims: 1024}}
	head := embedNextPoolRow("embed-a", answer(4096).URL, 100) // the 8B's length under the new name
	head.EmbedProfiles = prof
	fallback := embedNextPoolRow("embed-b", answer(1024).URL, 10) // a correct row of the new model
	fallback.EmbedProfiles = prof
	bpool := backends.NewPool(nil, nil)
	bpool.SeedSnapshotForTest([]backends.Backend{head, fallback})
	d := dispatch.New(nil, dispatch.DefaultSettings())
	t.Cleanup(d.Close)
	s := NewScheduler(pool, config.NewStore(&config.Config{}), bpool, StartupConfig{})
	if err := s.runEmbedMigrationCycle(ctx, backfillRouter(bpool, d), migCfg(8, 0)); err != nil {
		t.Fatalf("cycle: %v", err)
	}
	st := readMigrationRow(t, pool, migID)
	if st.Status != "paused" || st.LastErr == nil || !strings.Contains(*st.LastErr, "model guard") {
		t.Errorf("status %q, last_error %v — want paused by the model guard", st.Status, st.LastErr)
	}
	if n := countNextEmbedded(t, pool); n != 0 {
		t.Errorf("embedding_next rows = %d, want 0 — the arm stored the fallback's answer", n)
	}
	var memos int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM context_embed_failures`).Scan(&memos); err != nil || memos != 0 {
		t.Errorf("failure memos = %d (%v), want 0 — the endpoint is wrong, not the block", memos, err)
	}
}
