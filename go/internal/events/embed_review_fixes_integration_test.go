//go:build integration

// Review findings of harrier wave 1 on the migration mechanics:
//
//   - H1a in the arm: an endpoint that answers to_model's name with another
//     model (4096 components for a model registered with 1024) pauses the
//     migration with the guard's message; no embedding_next row, no memo
//     per block.
//   - N1: the flip and the un-flip address the operator's rows by id. A
//     tenant row named like the _global target, with an embed_next arming of
//     its own, neither blocks the confirm nor is written by it or by the
//     rollback.
//   - N5: a backend write between the preflight and the swap is seen in the
//     swap tx: an unarmed enabled _global embed row written in that window
//     refuses the confirm, which stays verifying and swaps nothing.
//
// Run: `go test -tags=integration ./internal/events/ -run TestEmbedReviewFixes -count=1 -v`.
package events

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/config"
	"github.com/GottZ/ctx/internal/dispatch"
	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
	"github.com/jackc/pgx/v5/pgxpool"
)

func seedScopedEmbedRow(t *testing.T, pool *pgxpool.Pool, name, scope string, modelMap map[string]backends.ModelSpec) {
	t.Helper()
	ctx := context.Background()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	b := &backends.Backend{
		Name: name, Host: "https://embed.example.org", Protocol: backends.ProtocolOpenAI,
		ProviderClass: backends.ProviderGeneric, Trust: backends.TrustFull,
		Locality: backends.LocalityExternal, Roles: []string{backends.RoleEmbed},
		ModelMap: modelMap, Enabled: true, Scope: scope,
	}
	if _, err := store.CreateBackend(ctx, tx, b, nil); err != nil {
		t.Fatalf("create backend %s@%s: %v", name, scope, err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("commit: %v", err)
	}
}

func scopedModelMap(t *testing.T, pool *pgxpool.Pool, name, scope string) string {
	t.Helper()
	var raw string
	if err := pool.QueryRow(context.Background(),
		`SELECT model_map::text FROM context_backends WHERE name = $1 AND scope = $2`, name, scope).Scan(&raw); err != nil {
		t.Fatalf("read model_map %s@%s: %v", name, scope, err)
	}
	return raw
}

func TestEmbedReviewFixes(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	newBPool := func() *backends.Pool { return backends.NewPool(pool, nil) }
	var tenantScope string
	if err := pool.QueryRow(ctx,
		`INSERT INTO context_tenants (slug, display_name) VALUES ('n1-t', 'n1-t') RETURNING slug`).Scan(&tenantScope); err != nil {
		t.Fatalf("seed tenant: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO context_tenant_scopes (tenant_id, scope) SELECT id, 'n1-t' FROM context_tenants WHERE slug = 'n1-t'`); err != nil {
		t.Fatalf("seed tenant scope: %v", err)
	}

	t.Run("arm_pauses_on_another_models_length", func(t *testing.T) {
		defer resetMigrationFixture(t, pool)
		migID := seedMigrationRow(t, pool, "running") // to_model registered with 1024 (seedMigrationModels)
		seedMigratableBlock(t, pool, "len-victim", "content", "internal", time.Hour)
		wire := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			wire++
			vec := make([]float64, 4096) // the 8B's length under the new name
			for i := range vec {
				vec[i] = float64((i % 2) * 2)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"embeddings": [][]float64{vec}})
		}))
		t.Cleanup(srv.Close)
		row := embedNextPoolRow("embed-a", srv.URL, 100)
		row.EmbedProfiles = backends.EmbedProfiles{migFromModel: {NativeDims: 1024, StoredDims: 1024}, migToModel: {NativeDims: 1024, StoredDims: 1024}}
		bpool := backends.NewPool(nil, nil)
		bpool.SeedSnapshotForTest([]backends.Backend{row})
		d := dispatch.New(nil, dispatch.DefaultSettings())
		t.Cleanup(d.Close)
		s := NewScheduler(pool, config.NewStore(&config.Config{}), bpool, StartupConfig{})
		if err := s.runEmbedMigrationCycle(ctx, backfillRouter(bpool, d), migCfg(8, 0)); err != nil {
			t.Fatalf("cycle: %v", err)
		}
		st := readMigrationRow(t, pool, migID)
		if st.Status != "paused" || st.LastErr == nil || !strings.Contains(*st.LastErr, "4096") {
			t.Errorf("status %q, last_error %v — want paused naming the 4096 components", st.Status, st.LastErr)
		}
		if n := countNextEmbedded(t, pool); n != 0 {
			t.Errorf("embedding_next rows = %d, want 0", n)
		}
		var memos int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM context_embed_failures`).Scan(&memos); err != nil || memos != 0 {
			t.Errorf("failure memos = %d (%v), want 0 — the endpoint is wrong, not the block", memos, err)
		}
	})

	t.Run("a_tenant_row_of_the_same_name_is_neither_blocker_nor_written", func(t *testing.T) {
		defer resetCutoverFixture(t, pool)
		migID := seedConfirmReady(t, pool, 0) // _global target embed-cutover-a
		tenantMap := map[string]backends.ModelSpec{"default": {Model: "tenant-model"}, "embed_next": {Model: "foreign-next"}}
		seedScopedEmbedRow(t, pool, cutoverBackendName, tenantScope, tenantMap)
		before := scopedModelMap(t, pool, cutoverBackendName, tenantScope)

		// The tenant row embeds another model: the confirm names it (M3,
		// TestEmbedCutoverTenantEmbedRows); confirmed here, the swap must
		// still leave it alone.
		res, err := ConfirmEmbedMigration(ctx, pool, newBPool(), migID, WithTenantEmbedRowsConfirmed())
		if err != nil {
			t.Fatalf("confirm with a same-named tenant row: %v", err)
		}
		if strings.Join(res.FlippedBackends, ",") != cutoverBackendName {
			t.Errorf("flipped = %v", res.FlippedBackends)
		}
		if after := scopedModelMap(t, pool, cutoverBackendName, tenantScope); after != before {
			t.Errorf("the confirm wrote the tenant row: %s → %s", before, after)
		}
		if _, err := RollbackEmbedMigration(ctx, pool, newBPool(), migID, "n1 probe"); err != nil {
			t.Fatalf("rollback: %v", err)
		}
		if after := scopedModelMap(t, pool, cutoverBackendName, tenantScope); after != before {
			t.Errorf("the rollback wrote the tenant row: %s → %s", before, after)
		}
	})

	t.Run("a_row_written_between_preflight_and_swap_refuses", func(t *testing.T) {
		defer resetCutoverFixture(t, pool)
		defer func() { confirmBeforeSwapHook = nil }()
		migID := seedConfirmReady(t, pool, 0)
		confirmBeforeSwapHook = func() {
			seedEmbedRoleRow(t, pool, "late-fallback", []string{backends.RoleEmbed}, true,
				map[string]backends.ModelSpec{"default": {Model: migFromModel}})
		}
		_, err := ConfirmEmbedMigration(ctx, pool, newBPool(), migID)
		if !errors.Is(err, ErrConfirmEmbedRowNotArmed) || !strings.Contains(err.Error(), "late-fallback") {
			t.Fatalf("confirm error = %v, want ErrConfirmEmbedRowNotArmed naming late-fallback (the re-check in the swap tx)", err)
		}
		if st := readMigrationRow(t, pool, migID); st.Status != "verifying" {
			t.Errorf("status = %q, want verifying", st.Status)
		}
		if columnExistsT(t, pool, "embedding_old") {
			t.Error("the refused confirm swapped the columns")
		}
	})
}
