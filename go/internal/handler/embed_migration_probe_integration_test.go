//go:build integration

// Review finding H1b over /api/manage: create runs the endpoint probe before
// it writes the migration row and refuses a target that answers the new
// model's name with the old model's vector; create and status show the probe
// (with the warning when the endpoint answers a name nobody serves); confirm
// runs it again and refuses once the endpoint stopped telling the names apart.
//
//	go test -tags=integration ./internal/handler/ -run TestEmbedMigrationEndpointProbe -count=1 -v
package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/GottZ/ctx/internal/testdb"
)

// switchableEndpoint routes by name while routes is true; afterwards it answers
// every name with one vector. Unknown names: 404 while routing, unless
// answerUnknown — then a vector of their own.
func switchableEndpoint(t *testing.T, routes *atomic.Bool, answerUnknown bool) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Model string `json:"model"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		seed := 1
		if routes.Load() {
			switch req.Model {
			case emcFromModel:
				seed = 1
			case emcToModel:
				seed = 2
			default:
				if !answerUnknown {
					http.Error(w, `{"error":"model not found"}`, http.StatusNotFound)
					return
				}
				seed = 3
			}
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

func TestEmbedMigrationEndpointProbe(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	ctx := context.Background()
	create := map[string]any{"action": "embed-migration-create",
		"data": map[string]any{"from_model": emcFromModel, "to_model": emcToModel, "to_backend": emcBackendName}}

	t.Run("one_model_under_both_names_refuses_create", func(t *testing.T) {
		pool := testdb.SetupTestDB(t)
		h := emcHandler(pool)
		emcSeedModels(t, pool)
		emcSeedBackendAt(t, pool, emcEmbedEndpoint(t, false).URL)
		rec := manageAdmin(t, h, create)
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "does not route by model name") {
			t.Fatalf("create on a one-model endpoint = %d %s, want 400 naming the routing", rec.Code, rec.Body.String())
		}
		var n int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM context_embed_migrations`).Scan(&n); err != nil || n != 0 {
			t.Errorf("migration rows = %d (%v), want none", n, err)
		}
	})

	t.Run("a_routing_endpoint_creates_and_status_and_confirm_probe", func(t *testing.T) {
		pool := testdb.SetupTestDB(t)
		h := emcHandler(pool)
		emcSeedModels(t, pool)
		var routes atomic.Bool
		routes.Store(true)
		emcSeedBackendAt(t, pool, switchableEndpoint(t, &routes, true))
		emcNextIndexes(t, pool)

		m := mustSuccess(t, manageAdmin(t, h, create))
		probe, _ := m["endpoint_probe"].(map[string]any)
		if probe["distinct"] != true || probe["unknown_name_answered"] != true || !strings.Contains(probe["warning"].(string), "nobody serves") {
			t.Errorf("create endpoint_probe = %v, want distinct with the unknown-name warning", probe)
		}
		st := mustSuccess(t, manageAdmin(t, h, map[string]any{"action": "embed-migration-status", "data": map[string]any{"probe": true}}))
		mig, _ := st["migration"].(map[string]any)
		if sp, _ := mig["endpoint_probe"].(map[string]any); sp["distinct"] != true || sp["unknown_name_answered"] != true {
			t.Errorf("status endpoint_probe = %v (error %v)", mig["endpoint_probe"], mig["endpoint_probe_error"])
		}

		// The migration ran and was verified; then the endpoint stops routing.
		if _, err := pool.Exec(ctx, `UPDATE context_embed_migrations SET status = 'verifying', verify_started_at = now(),
			verify_report = '{"result":"green","completeness":{"result":"green","visibility_loss":0}}'::jsonb`); err != nil {
			t.Fatalf("stamp verifying: %v", err)
		}
		routes.Store(false)
		rec := manageAdmin(t, h, map[string]any{"action": "embed-migration-confirm"})
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "does not route by model name") {
			t.Fatalf("confirm on an endpoint that stopped routing = %d %s, want 400", rec.Code, rec.Body.String())
		}
		routes.Store(true)
		cm := mustSuccess(t, manageAdmin(t, h, map[string]any{"action": "embed-migration-confirm"}))
		if cp, _ := cm["endpoint_probe"].(map[string]any); cp["distinct"] != true {
			t.Errorf("confirm endpoint_probe = %v", cm["endpoint_probe"])
		}
	})
}
