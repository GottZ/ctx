//go:build integration

// Review finding M4 (harrier wave 1, round 3): the endpoint probe refuses one
// model under both names — which is exactly what a migration to the same
// weights under a new name gives, the way the register's refusals and
// operations.md recommend for other prefixes. create and confirm take
// same_weights: the operator declares that to_model is from_model's weights
// under other prefixes, and the probe then requires one model under both
// names (a cosine from 0.999 on); two models refuse. Without it the probe
// refuses one model as before.
//
//	go test -tags=integration ./internal/handler/ -run TestEmbedMigrationSameWeights -count=1 -v
package handler

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/GottZ/ctx/internal/testdb"
)

func TestEmbedMigrationSameWeights(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	ctx := context.Background()
	create := func(sameWeights bool) map[string]any {
		return map[string]any{"action": "embed-migration-create", "data": map[string]any{
			"from_model": emcFromModel, "to_model": emcToModel, "to_backend": emcBackendName, "same_weights": sameWeights}}
	}

	t.Run("same_weights_under_two_names_creates_and_confirms", func(t *testing.T) {
		pool := testdb.SetupTestDB(t)
		h := emcHandler(pool)
		emcSeedModels(t, pool)
		emcSeedBackendAt(t, pool, emcEmbedEndpoint(t, false).URL) // one model under every name
		emcNextIndexes(t, pool)
		m := mustSuccess(t, manageAdmin(t, h, create(true)))
		probe, _ := m["endpoint_probe"].(map[string]any)
		if probe["same_weights"] != true || probe["distinct"] != false {
			t.Errorf("create endpoint_probe = %v, want same_weights with one model", probe)
		}
		if _, err := pool.Exec(ctx, `UPDATE context_embed_migrations SET status = 'verifying', verify_started_at = now(),
			verify_report = '{"result":"green","completeness":{"result":"green","visibility_loss":0}}'::jsonb`); err != nil {
			t.Fatalf("stamp verifying: %v", err)
		}
		rec := manageAdmin(t, h, map[string]any{"action": "embed-migration-confirm"})
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "same_weights") {
			t.Fatalf("confirm without same_weights = %d %s, want 400 pointing at same_weights", rec.Code, rec.Body.String())
		}
		cm := mustSuccess(t, manageAdmin(t, h, map[string]any{"action": "embed-migration-confirm", "data": map[string]any{"same_weights": true}}))
		if cp, _ := cm["endpoint_probe"].(map[string]any); cp["same_weights"] != true {
			t.Errorf("confirm endpoint_probe = %v, want same_weights", cm["endpoint_probe"])
		}
	})

	t.Run("same_weights_on_two_models_refuses", func(t *testing.T) {
		pool := testdb.SetupTestDB(t)
		h := emcHandler(pool)
		emcSeedModels(t, pool)
		emcSeedBackend(t, pool) // routes by name: two models
		rec := manageAdmin(t, h, create(true))
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "same_weights") {
			t.Fatalf("create with same_weights on two models = %d %s, want 400", rec.Code, rec.Body.String())
		}
		var n int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM context_embed_migrations`).Scan(&n); err != nil || n != 0 {
			t.Errorf("migration rows = %d (%v), want none", n, err)
		}
	})
}
