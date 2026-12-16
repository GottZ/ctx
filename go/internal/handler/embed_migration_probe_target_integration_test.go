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

// Review finding N3 (round 3): the probe looks the target up by the
// migration's to_backend and reads its embed_next arming. A row renamed after
// create, or one whose arming moved to another row, used to give a probe of
// the old model against itself ("answers the new model's name with the old
// model's vector") or "not a _global row" — a confirm that stays refused
// with a text that does not say why. The probe now reads the explicit
// embed_next row, reloads once when it is missing, and refuses with what to
// do.
func TestEmbedMigrationEndpointProbeTargetGone(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	ctx := context.Background()
	create := map[string]any{"action": "embed-migration-create",
		"data": map[string]any{"from_model": emcFromModel, "to_model": emcToModel, "to_backend": emcBackendName}}
	verifying := func(t *testing.T, pool *pgxpool.Pool) {
		t.Helper()
		if _, err := pool.Exec(ctx, `UPDATE context_embed_migrations SET status = 'verifying', verify_started_at = now(),
			verify_report = '{"result":"green","completeness":{"result":"green","visibility_loss":0}}'::jsonb`); err != nil {
			t.Fatalf("stamp verifying: %v", err)
		}
	}
	// updateTarget writes the target row through store.UpdateBackend and
	// reloads the handler's pool, as the listener's NOTIFY would.
	updateTarget := func(t *testing.T, pool *pgxpool.Pool, h *ManageHandler, change func(b *backends.Backend)) {
		t.Helper()
		if err := h.backendPool.Reload(ctx); err != nil {
			t.Fatalf("reload: %v", err)
		}
		var b *backends.Backend
		for _, row := range h.backendPool.Snapshot() {
			if row.Name == emcBackendName {
				b = &row
			}
		}
		if b == nil {
			t.Fatal("target row not in the pool")
		}
		change(b)
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatalf("begin: %v", err)
		}
		defer func() { _ = tx.Rollback(ctx) }()
		if ok, err := store.UpdateBackend(ctx, tx, b, nil, nil); err != nil || !ok {
			t.Fatalf("update target: %v (found %v)", err, ok)
		}
		if err := tx.Commit(ctx); err != nil {
			t.Fatalf("commit: %v", err)
		}
		if err := h.backendPool.Reload(ctx); err != nil {
			t.Fatalf("reload: %v", err)
		}
	}

	t.Run("to_backend_renamed", func(t *testing.T) {
		pool := testdb.SetupTestDB(t)
		h := emcHandler(pool)
		emcSeedModels(t, pool)
		emcSeedBackend(t, pool)
		emcNextIndexes(t, pool)
		mustSuccess(t, manageAdmin(t, h, create))
		verifying(t, pool)
		updateTarget(t, pool, h, func(b *backends.Backend) { b.Name = "emc-renamed" })
		rec := manageAdmin(t, h, map[string]any{"action": "embed-migration-confirm"})
		body := rec.Body.String()
		if rec.Code != http.StatusBadRequest || !strings.Contains(body, "rename") || !strings.Contains(body, "abort") {
			t.Fatalf("confirm after renaming to_backend = %d %s, want 400 naming the way out (rename back or abort)", rec.Code, body)
		}
	})

	t.Run("to_backend_disarmed_and_another_row_armed", func(t *testing.T) {
		pool := testdb.SetupTestDB(t)
		h := emcHandler(pool)
		emcSeedModels(t, pool)
		endpoint := emcEmbedEndpoint(t, true).URL
		emcSeedBackendAt(t, pool, endpoint)
		emcNextIndexes(t, pool)
		mustSuccess(t, manageAdmin(t, h, create))
		verifying(t, pool)
		// The arming moves to another row of the same endpoint; to_backend
		// is disarmed and disabled (else the confirm's unarmed-row check
		// refuses first).
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatalf("begin: %v", err)
		}
		second := &backends.Backend{
			Name: "emc-second", Host: endpoint, Protocol: backends.ProtocolOllama,
			ProviderClass: backends.ProviderGeneric, Trust: backends.TrustFull,
			Locality: backends.LocalityLocal, Roles: []string{backends.RoleEmbed},
			ModelMap: map[string]backends.ModelSpec{
				"default": {Model: emcFromModel}, "embed": {Model: emcFromModel}, "embed_next": {Model: emcToModel},
			},
			Enabled: true, Scope: backends.GlobalScope,
		}
		if _, err := store.CreateBackend(ctx, tx, second, nil); err != nil {
			t.Fatalf("create second: %v", err)
		}
		if err := tx.Commit(ctx); err != nil {
			t.Fatalf("commit: %v", err)
		}
		updateTarget(t, pool, h, func(b *backends.Backend) {
			b.Enabled = false
			b.ModelMap = map[string]backends.ModelSpec{"default": {Model: emcFromModel}, "embed": {Model: emcFromModel}}
		})
		rec := manageAdmin(t, h, map[string]any{"action": "embed-migration-confirm"})
		body := rec.Body.String()
		if rec.Code != http.StatusBadRequest || !strings.Contains(body, "embed_next") || !strings.Contains(body, "abort") {
			t.Fatalf("confirm with to_backend disarmed = %d %s, want 400 saying to_backend carries no embed_next and naming the way out", rec.Code, body)
		}
		if strings.Contains(body, "does not route by model name") {
			t.Errorf("confirm refused as a one-model endpoint (the old model probed against itself): %s", body)
		}
	})
}

// PR #638 review: the old name of the probe is the model the target serves
// under the embed role it carries. A target with only dream-embed used to be
// probed under ModelFor(embed), which falls back to 'default' — the new model
// here — and a routing endpoint was refused as one model under both names.
func TestEmbedMigrationEndpointProbeDreamEmbedTarget(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	ctx := context.Background()
	pool := testdb.SetupTestDB(t)
	h := emcHandler(pool)
	emcSeedModels(t, pool)
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	b := &backends.Backend{
		Name: emcBackendName, Host: emcEmbedEndpoint(t, true).URL, Protocol: backends.ProtocolOllama,
		ProviderClass: backends.ProviderGeneric, Trust: backends.TrustFull,
		Locality: backends.LocalityLocal, Roles: []string{backends.RoleDreamEmbed},
		ModelMap: map[string]backends.ModelSpec{
			"dream-embed": {Model: emcFromModel}, "default": {Model: emcToModel}, "embed_next": {Model: emcToModel},
		},
		Enabled: true, Scope: backends.GlobalScope,
	}
	if _, err := store.CreateBackend(ctx, tx, b, nil); err != nil {
		t.Fatalf("create backend: %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("commit: %v", err)
	}
	m := mustSuccess(t, manageAdmin(t, h, map[string]any{"action": "embed-migration-create",
		"data": map[string]any{"from_model": emcFromModel, "to_model": emcToModel, "to_backend": emcBackendName}}))
	if p, _ := m["endpoint_probe"].(map[string]any); p["reference_model"] != emcFromModel || p["distinct"] != true {
		t.Errorf("endpoint_probe = %v, want the dream-embed model %q as the old name and two models", p, emcFromModel)
	}
}

// PR #638 review (CodeRabbit, embed_migration_probe.go:42): the confirm
// swaps only if the row the probe tested is still the one in the database —
// base_url, protocol and the two model names, compared under the swap's lock.
// A host change on another instance, its NOTIFY not seen here, left the
// probe on the old host of the pool snapshot, and the swap committed for a
// host nobody had probed.
func TestEmbedMigrationConfirmProbedRowUnchanged(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	ctx := context.Background()
	pool := testdb.SetupTestDB(t)
	h := emcHandler(pool)
	emcSeedModels(t, pool)
	emcSeedBackend(t, pool) // routes by name
	emcNextIndexes(t, pool)
	mustSuccess(t, manageAdmin(t, h, map[string]any{"action": "embed-migration-create",
		"data": map[string]any{"from_model": emcFromModel, "to_model": emcToModel, "to_backend": emcBackendName}}))
	if _, err := pool.Exec(ctx, `UPDATE context_embed_migrations SET status = 'verifying', verify_started_at = now(),
		verify_report = '{"result":"green","completeness":{"result":"green","visibility_loss":0}}'::jsonb`); err != nil {
		t.Fatalf("stamp verifying: %v", err)
	}
	// Another instance moves the row to a one-model endpoint; this instance's
	// pool has not reloaded.
	if _, err := pool.Exec(ctx, `UPDATE context_backends SET base_url = $1, updated_at = now() WHERE name = $2`,
		emcEmbedEndpoint(t, false).URL, emcBackendName); err != nil {
		t.Fatal(err)
	}
	// The probes reload the pool before they run (harrier wave 1c): the
	// confirm probes the host the database names, the one-model endpoint,
	// and refuses there; a write between the probes and the swap's lock is
	// held by the comparison under the lock (events
	// TestEmbedConfirmHoldsTheProbedRows).
	rec := manageAdmin(t, h, map[string]any{"action": "embed-migration-confirm"})
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "does not route by model name") {
		t.Fatalf("confirm after an unseen host change = %d %s, want 400 (the new host probed)", rec.Code, rec.Body.String())
	}
	var status string
	if err := pool.QueryRow(ctx, `SELECT status FROM context_embed_migrations`).Scan(&status); err != nil || status != "verifying" {
		t.Errorf("status = %q (%v), want verifying", status, err)
	}
}
