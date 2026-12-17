//go:build integration

// PR #638 review (CodeRabbit, backends_embed_space.go): create checked that
// from_model is registered and has to_model's stored dimensions, not that it
// is the model the vector column holds — and ServingModel takes the
// migration's from_model for exactly that, from the create on, through an
// abort, until the next migration: every backend write is judged by it. A
// migration X→C created over a column of A made the valid A row's next write
// fail (422) and let a row of X through. create now holds from_model against
// both witnesses: the labels of the stored vectors (one scan with the count
// of total_blocks) and, under the insert's lock on context_backends, the
// enabled _global embed rows (each embeds with from_model or carries an
// equivalence proof naming it).
//
//	go test -tags=integration ./internal/handler/ -run TestEmbedMigrationCreateHoldsFromModel -count=1 -v
package handler

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

// createFromSeedVectors stores n vectors labeled model through the production
// write path (store.UpsertBlock, store.StoreEmbedding).
func createFromSeedVectors(t *testing.T, pool *pgxpool.Pool, model string, n int) {
	t.Helper()
	ctx := context.Background()
	for i := 0; i < n; i++ {
		b, err := store.UpsertBlock(ctx, pool, "learnings", "column of "+model+" "+string(rune('a'+i)), "text", nil, nil, "private", true, store.SensitivityWrite{}, "knowledge")
		if err != nil {
			t.Fatal(err)
		}
		vec := make([]float32, 1024)
		vec[i%1024] = 1
		if err := store.StoreEmbedding(ctx, pool, b.ID, model, vec); err != nil {
			t.Fatal(err)
		}
	}
}

// createFromSeedRow writes an enabled _global embed row on model.
func createFromSeedRow(t *testing.T, pool *pgxpool.Pool, name, model string) {
	t.Helper()
	ctx := context.Background()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := store.CreateBackend(ctx, tx, &backends.Backend{
		Name: name, Host: "http://10.0.0.9:8081", Protocol: backends.ProtocolOpenAI,
		ProviderClass: backends.ProviderGeneric, Trust: backends.TrustFull, Locality: backends.LocalityLAN,
		Roles: []string{backends.RoleEmbed}, ModelMap: map[string]backends.ModelSpec{"default": {Model: model}},
		Enabled: true, Scope: backends.GlobalScope,
	}, nil); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestEmbedMigrationCreateHoldsFromModel(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	ctx := context.Background()
	const unrelated = "emc-unrelated"
	setup := func(t *testing.T) (*pgxpool.Pool, *ManageHandler) {
		t.Helper()
		pool := testdb.SetupTestDB(t)
		h := emcHandler(pool)
		emcSeedModels(t, pool)
		if _, err := pool.Exec(ctx, `INSERT INTO context_embed_models (model_key, family, native_dims, stored_dims)
			VALUES ($1, 'other', 1024, 1024)`, unrelated); err != nil {
			t.Fatal(err)
		}
		emcSeedBackend(t, pool) // serves emcFromModel, armed with emcToModel
		return pool, h
	}
	create := func(from string) map[string]any {
		return map[string]any{"action": "embed-migration-create",
			"data": map[string]any{"from_model": from, "to_model": emcToModel, "to_backend": emcBackendName}}
	}
	noMigration := func(t *testing.T, pool *pgxpool.Pool) {
		t.Helper()
		var n int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM context_embed_migrations`).Scan(&n); err != nil || n != 0 {
			t.Errorf("migration rows = %d (%v), want none", n, err)
		}
	}

	t.Run("a_from_model_the_column_does_not_hold_refuses", func(t *testing.T) {
		pool, h := setup(t)
		createFromSeedVectors(t, pool, emcFromModel, 3)
		rec := manageAdmin(t, h, create(unrelated))
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "do not name from_model") {
			t.Fatalf("create %s→%s over a column of %s = %d %s, want 400 naming the stored vectors", unrelated, emcToModel, emcFromModel, rec.Code, rec.Body.String())
		}
		noMigration(t, pool)
		mustSuccess(t, manageAdmin(t, h, create(emcFromModel)))
	})

	t.Run("without_vectors_the_rows_witness", func(t *testing.T) {
		pool, h := setup(t)
		rec := manageAdmin(t, h, create(unrelated))
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), emcBackendName) {
			t.Fatalf("create from %s while the rows embed with %s = %d %s, want 400 naming the row", unrelated, emcFromModel, rec.Code, rec.Body.String())
		}
		noMigration(t, pool)
	})

	t.Run("a_registered_foreign_label_refuses", func(t *testing.T) {
		pool, h := setup(t)
		createFromSeedVectors(t, pool, emcFromModel, 3)
		createFromSeedVectors(t, pool, emcToModel, 1)
		rec := manageAdmin(t, h, create(emcFromModel))
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), emcToModel) {
			t.Fatalf("create over a column that holds a vector of %s already = %d %s, want 400 naming it", emcToModel, rec.Code, rec.Body.String())
		}
		noMigration(t, pool)
	})

	t.Run("an_unregistered_alias_label_stays", func(t *testing.T) {
		pool, h := setup(t)
		createFromSeedVectors(t, pool, emcFromModel, 3)
		createFromSeedVectors(t, pool, "emc-alias-unregistered", 2)
		m := mustSuccess(t, manageAdmin(t, h, create(emcFromModel)))
		if m["id"] == nil {
			t.Fatalf("create = %v", m)
		}
		var total int64
		if err := pool.QueryRow(ctx, `SELECT total_blocks FROM context_embed_migrations`).Scan(&total); err != nil || total != 5 {
			t.Errorf("total_blocks = %d (%v), want 5 (every eligible block, whatever its label)", total, err)
		}
	})

	t.Run("a_row_written_before_the_lock_is_seen", func(t *testing.T) {
		pool, h := setup(t)
		createFromSeedVectors(t, pool, emcFromModel, 3)
		defer func() { createBeforeLockHook = nil }()
		createBeforeLockHook = func() { createFromSeedRow(t, pool, "late-row", unrelated) }
		rec := manageAdmin(t, h, create(emcFromModel))
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "late-row") {
			t.Fatalf("create with a row on another model written after the probe = %d %s, want 400 naming late-row", rec.Code, rec.Body.String())
		}
		noMigration(t, pool)
	})
}
