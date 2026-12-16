//go:build integration

// Review finding M3 (harrier wave 1, round 3): the endpoint probe compares the
// two names on the migration's target row itself — the endpoint the arm
// sends to_model's requests to, which serves the old model for the row's
// embed role too. It used to take the old name from the head of the embed
// chain, which may be another endpoint: one that refuses the old name (a
// "routing" verdict about the wrong server) or serves another quantization
// of the old model (a cosine below 0.999, "two models"), and either let a
// one-model target through.
//
//	go test -tags=integration ./internal/handler/ -run TestEmbedMigrationEndpointProbeComparesOnTheTarget -count=1 -v
package handler

import (
	"context"
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
	"github.com/jackc/pgx/v5/pgxpool"
)

// emcSeedOtherHead writes an enabled _global embed row of the old model with
// a higher priority than the target: the head of the embed chain.
func emcSeedOtherHead(t *testing.T, pool *pgxpool.Pool, host string) {
	t.Helper()
	ctx := context.Background()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	b := &backends.Backend{
		Name: "emc-other-head", Host: host, Protocol: backends.ProtocolOllama,
		ProviderClass: backends.ProviderGeneric, Trust: backends.TrustFull,
		Locality: backends.LocalityLocal, Roles: []string{backends.RoleEmbed},
		ModelMap: map[string]backends.ModelSpec{"default": {Model: emcFromModel}},
		Priority: 1000, Enabled: true, Scope: backends.GlobalScope,
	}
	if _, err := store.CreateBackend(ctx, tx, b, nil); err != nil {
		t.Fatalf("create backend: %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("commit: %v", err)
	}
}

func TestEmbedMigrationEndpointProbeComparesOnTheTarget(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	ctx := context.Background()
	create := map[string]any{"action": "embed-migration-create",
		"data": map[string]any{"from_model": emcFromModel, "to_model": emcToModel, "to_backend": emcBackendName}}
	oneModelVec := func(seed int, jitter float64) []float64 {
		vec := make([]float64, 1024)
		for i := range vec {
			vec[i] = float64((i*seed*7919)%13) - 6 + jitter*math.Cos(float64(i)*1.7)
		}
		return vec
	}
	head := func(answer func(w http.ResponseWriter)) string {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { answer(w) }))
		t.Cleanup(srv.Close)
		return srv.URL
	}

	for _, c := range []struct {
		name string
		head func(w http.ResponseWriter)
	}{
		{"head_refuses_the_old_name", func(w http.ResponseWriter) {
			http.Error(w, `{"error":"model not found"}`, http.StatusBadRequest)
		}},
		{"head_serves_another_quantization_of_the_old_model", func(w http.ResponseWriter) { // cosine 0.9978 to the target's vector
			_ = json.NewEncoder(w).Encode(map[string]any{"embeddings": [][]float64{oneModelVec(1, 0.35)}})
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			pool := testdb.SetupTestDB(t)
			h := emcHandler(pool)
			emcSeedModels(t, pool)
			emcSeedBackendAt(t, pool, emcEmbedEndpoint(t, false).URL) // the target: one model under every name
			emcSeedOtherHead(t, pool, head(c.head))
			rec := manageAdmin(t, h, create)
			if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "does not route by model name") {
				t.Fatalf("create with a one-model target behind another chain head = %d %s, want 400 naming the routing", rec.Code, rec.Body.String())
			}
			var n int
			if err := pool.QueryRow(ctx, `SELECT count(*) FROM context_embed_migrations`).Scan(&n); err != nil || n != 0 {
				t.Errorf("migration rows = %d (%v), want none", n, err)
			}
		})
	}
}
