//go:build integration

// Harrier wave 1c, review finding M3 (c): the endpoint probe tells two models
// apart on one endpoint, it does not tell whether a row answers in the space
// of the vectors the migration already stored. A row moved, during the run,
// to an endpoint that routes by name but serves another model under
// to_model's name passed every probe at the confirm, and the swap made a
// column of two spaces serving. The confirm now also embeds a stored block on
// every row that supplies the migration's vectors, as the arm embeds it, and
// refuses a row whose vector is not the stored one's space.
//
//	go test -tags=integration ./internal/handler/ -run TestEmbedMigrationConfirmHoldsTheStoredSpace -count=1 -v
package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/embed"
	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

// spaceEndpoint routes by name: emcFromModel answers seed 1, emcToModel
// toSeed, any other name 404.
func spaceEndpoint(t *testing.T, toSeed int) string {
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
			seed = toSeed
		default:
			http.Error(w, `{"error":"model not found"}`, http.StatusNotFound)
			return
		}
		vec := make([]float64, 1024)
		for i := range vec {
			vec[i] = float64((i*seed*7919)%13) - 6
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"embeddings": [][]float64{vec}})
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

func TestEmbedMigrationConfirmHoldsTheStoredSpace(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	ctx := context.Background()
	pool := testdb.SetupTestDB(t)
	h := emcHandler(pool)
	emcSeedModels(t, pool)
	good := spaceEndpoint(t, 2)
	emcSeedBackendAt(t, pool, good)
	emcNextIndexes(t, pool)
	mustSuccess(t, manageAdmin(t, h, map[string]any{"action": "embed-migration-create",
		"data": map[string]any{"from_model": emcFromModel, "to_model": emcToModel, "to_backend": emcBackendName}}))

	// The arm's work, through the production write paths: one block, its old
	// vector, and the vector the row answered for it under to_model.
	b, err := store.UpsertBlock(ctx, pool, "learnings", "stored space", "a block the migration stored", nil, nil, "private", true, store.SensitivityWrite{}, "knowledge")
	if err != nil {
		t.Fatal(err)
	}
	old := make([]float32, 1024)
	old[0] = 1
	if err := store.StoreEmbedding(ctx, pool, b.ID, emcFromModel, old); err != nil {
		t.Fatal(err)
	}
	if err := h.backendPool.Reload(ctx); err != nil {
		t.Fatal(err)
	}
	var row backends.Backend
	for _, r := range h.backendPool.Snapshot() {
		if r.Name == emcBackendName {
			row = r
		}
	}
	row.Model = emcToModel
	next, _, err := embed.Embed(ctx, row, "stored space\n\na block the migration stored", embed.PrefixDocument)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.StoreEmbeddingNext(ctx, pool, b.ID, emcToModel, next); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE context_embed_migrations SET status = 'verifying', verify_started_at = now(), migrated_count = 1,
		verify_report = '{"result":"green","completeness":{"result":"green","visibility_loss":0}}'::jsonb`); err != nil {
		t.Fatal(err)
	}

	// The row moves to an endpoint that routes by name, with another model
	// under to_model's name.
	if _, err := pool.Exec(ctx, `UPDATE context_backends SET base_url = $1, updated_at = now() WHERE name = $2`, spaceEndpoint(t, 5), emcBackendName); err != nil {
		t.Fatal(err)
	}
	rec := manageAdmin(t, h, map[string]any{"action": "embed-migration-confirm"})
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "in another space") || !strings.Contains(rec.Body.String(), b.ID) {
		t.Fatalf("confirm with a row in another space than the stored vectors = %d %s, want 400 naming the block", rec.Code, rec.Body.String())
	}
	var status string
	if err := pool.QueryRow(ctx, `SELECT status FROM context_embed_migrations`).Scan(&status); err != nil || status != "verifying" {
		t.Errorf("status = %q (%v), want verifying", status, err)
	}

	// Back on the endpoint that stored the vectors: the confirm goes through
	// and shows the check.
	if _, err := pool.Exec(ctx, `UPDATE context_backends SET base_url = $1, updated_at = now() WHERE name = $2`, good, emcBackendName); err != nil {
		t.Fatal(err)
	}
	m := mustSuccess(t, manageAdmin(t, h, map[string]any{"action": "embed-migration-confirm"}))
	p, _ := m["endpoint_probe"].(map[string]any)
	if c, _ := p["stored_cosine"].(float64); c < 0.999 || p["stored_block"] != b.ID {
		t.Errorf("confirm endpoint_probe = %v, want the stored block at cosine 1", p)
	}
}
