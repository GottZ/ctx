//go:build integration

// PR #638 review (CodeRabbit, backends_embed_space.go): the refusal of an
// enabled _global embed row on another model than the vector column holds
// is decided inside the write's transaction, under a lock that conflicts
// with the one the confirm and the rollback take on context_backends. It
// used to be decided before the transaction: a confirm committed in between
// let a row of the old model in after the swap — the backfill then stores
// its vectors in the new space.
//
//	go test -tags=integration ./internal/handler/ -run TestBackendEmbedSpaceInTheWriteTx -count=1 -v
package handler

import (
	"context"
	"net/http"
	"testing"

	"github.com/GottZ/ctx/internal/events"
	"github.com/GottZ/ctx/internal/testdb"
)

func TestBackendEmbedSpaceInTheWriteTx(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	ctx := context.Background()
	pool := testdb.SetupTestDB(t)
	h := emcHandler(pool)
	emcSeedModels(t, pool)
	emcSeedBackend(t, pool)
	emcNextIndexes(t, pool)
	m := mustSuccess(t, manageAdmin(t, h, map[string]any{"action": "embed-migration-create",
		"data": map[string]any{"from_model": emcFromModel, "to_model": emcToModel, "to_backend": emcBackendName}}))
	migID, _ := m["id"].(string)
	if _, err := pool.Exec(ctx, `UPDATE context_embed_migrations SET status = 'verifying', verify_started_at = now(),
		verify_report = '{"result":"green","completeness":{"result":"green","visibility_loss":0}}'::jsonb`); err != nil {
		t.Fatalf("stamp verifying: %v", err)
	}
	// The gates read the column's model while the migration is verifying
	// (from_model); the confirm commits before the write's transaction.
	defer func() { backendWriteBeforeTxHook = nil }()
	backendWriteBeforeTxHook = func() {
		if _, err := events.ConfirmEmbedMigration(ctx, pool, h.backendPool, migID); err != nil {
			t.Errorf("confirm in the window: %v", err)
		}
	}
	rec := manageAdminNoKey(t, h, map[string]any{"action": "backend-create", "data": map[string]any{
		"name": "late-old-model", "base_url": "http://10.0.0.7:8081", "protocol": "openai", "locality": "lan",
		"roles": []string{"embed"}, "model_map": map[string]any{"default": emcFromModel}}})
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("create of an old-model row across a confirm = %d %s, want 422 (decided in the write's transaction)", rec.Code, rec.Body.String())
	}
	var n int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM context_backends WHERE name = 'late-old-model'`).Scan(&n); err != nil || n != 0 {
		t.Errorf("rows named late-old-model = %d (%v), want none", n, err)
	}
}
