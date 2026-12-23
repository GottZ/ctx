//go:build integration

// Harrier wave 1b over /api/manage: status names the model API's embedding
// aliases on a role the cutover moves with their consumers' calls of the last
// 30 days, confirm refuses 400 while one is in use, and
// data.confirm_gateway_consumers lets it through.
//
//	go test -tags=integration ./internal/handler/ -run TestEmbedMigrationGatewayConsumers -count=1 -v
package handler

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/GottZ/ctx/internal/testdb"
)

func TestEmbedMigrationGatewayConsumers(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	h := emcHandler(pool)
	emcSeedModels(t, pool)
	emcSeedBackend(t, pool)
	emcNextIndexes(t, pool)

	var tenant, consumer, id string
	if err := pool.QueryRow(ctx, `INSERT INTO context_tenants (slug, display_name) VALUES ('gw-h', 'gw-h') RETURNING id::text`).Scan(&tenant); err != nil {
		t.Fatalf("seed tenant: %v", err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO context_model_consumers (tenant_id, label) VALUES ($1::uuid, 'peer-ctx') RETURNING id::text`, tenant).Scan(&consumer); err != nil {
		t.Fatalf("seed consumer: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO context_model_aliases (scope, name, kind, role) VALUES ('_global', 'embed', 'embedding', 'embed')`); err != nil {
		t.Fatalf("seed alias: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO context_llm_usage_hourly (bucket_start, consumer_id, pipeline, backend_name, model, model_alias, calls)
		 VALUES (date_trunc('hour', now()), $1::uuid, 'gateway-embeddings', 'b', 'm', 'embed', 9211)`, consumer); err != nil {
		t.Fatalf("seed usage: %v", err)
	}
	if err := pool.QueryRow(ctx,
		`INSERT INTO context_embed_migrations (from_model, to_model, to_backend, status, total_blocks, verify_started_at, verify_report, reference_text, reference_vector)
		 VALUES ($1, $2, $3, 'verifying', 0, now(), $4::jsonb, 'text', array_fill(1::real, ARRAY[1024])::vector) RETURNING id::text`,
		emcFromModel, emcToModel, emcBackendName,
		`{"result":"green","to_model":"`+emcToModel+`","completeness":{"result":"green","visibility_loss":0}}`,
	).Scan(&id); err != nil {
		t.Fatalf("seed verifying migration: %v", err)
	}

	st := mustSuccess(t, manageAdmin(t, h, map[string]any{"action": "embed-migration-status"}))
	mig, _ := st["migration"].(map[string]any)
	aliases, _ := mig["gateway_aliases"].([]any)
	if len(aliases) != 1 {
		t.Fatalf("status gateway_aliases = %v, want the one alias", mig["gateway_aliases"])
	}
	a := aliases[0].(map[string]any)
	cs, _ := a["consumers"].([]any)
	if a["alias"] != "embed" || a["calls_30d"] != float64(9211) || len(cs) != 1 ||
		cs[0].(map[string]any)["label"] != "peer-ctx" || cs[0].(map[string]any)["calls_30d"] != float64(9211) {
		t.Errorf("status gateway alias = %v, want embed with peer-ctx 9211", a)
	}

	rec := manageAdmin(t, h, map[string]any{"action": "embed-migration-confirm"})
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "peer-ctx 9211") {
		t.Fatalf("confirm with an active gateway alias = %d %s, want 400 naming peer-ctx 9211", rec.Code, rec.Body.String())
	}
	cm := mustSuccess(t, manageAdmin(t, h, map[string]any{
		"action": "embed-migration-confirm", "data": map[string]any{"confirm_gateway_consumers": true},
	}))
	if got, _ := cm["gateway_aliases"].([]any); len(got) != 1 {
		t.Errorf("confirm answer gateway_aliases = %v, want the alias", cm["gateway_aliases"])
	}
}
