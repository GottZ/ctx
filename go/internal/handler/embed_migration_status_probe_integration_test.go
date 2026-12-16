//go:build integration

// Review finding N5 (harrier wave 1, round 3): status ran the endpoint probe
// on every read of an active migration — three wire calls on the target
// endpoint, beside the arm and the live queries, with up to 60 s of wait on a
// busy endpoint. It now runs only when asked for (data.probe, CLI
// `status --probe`); create and confirm run it as before.
//
//	go test -tags=integration ./internal/handler/ -run TestEmbedMigrationStatusProbeOnRequest -count=1 -v
package handler

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/GottZ/ctx/internal/testdb"
)

func TestEmbedMigrationStatusProbeOnRequest(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	pool := testdb.SetupTestDB(t)
	h := emcHandler(pool)
	emcSeedModels(t, pool)
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		var req struct {
			Model string `json:"model"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		seed := map[string]int{emcFromModel: 1, emcToModel: 2}[req.Model]
		if seed == 0 {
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
	emcSeedBackendAt(t, pool, srv.URL)
	mustSuccess(t, manageAdmin(t, h, map[string]any{"action": "embed-migration-create",
		"data": map[string]any{"from_model": emcFromModel, "to_model": emcToModel, "to_backend": emcBackendName}}))

	before := calls.Load()
	st := mustSuccess(t, manageAdmin(t, h, map[string]any{"action": "embed-migration-status"}))
	mig, _ := st["migration"].(map[string]any)
	if n := calls.Load() - before; n != 0 || mig["endpoint_probe"] != nil {
		t.Errorf("status without probe: %d wire calls, endpoint_probe %v — want none", n, mig["endpoint_probe"])
	}
	st = mustSuccess(t, manageAdmin(t, h, map[string]any{"action": "embed-migration-status", "data": map[string]any{"probe": true}}))
	mig, _ = st["migration"].(map[string]any)
	if sp, _ := mig["endpoint_probe"].(map[string]any); sp["distinct"] != true {
		t.Errorf("status with probe: endpoint_probe %v (error %v), want the probe", mig["endpoint_probe"], mig["endpoint_probe_error"])
	}
}
