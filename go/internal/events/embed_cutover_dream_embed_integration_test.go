//go:build integration

// The cutover flips every embed role a target serves, not only `embed`
// (harrier wave 1). The background embed chain — the scheduler backfill, the
// dream keyword embeds — runs on the `dream-embed` role as soon as a row
// carries it (dream.Router.EmbedChain), and every embed row of the live pool
// carries both roles. A confirm that flips only `embed` leaves `dream-embed`
// on from_model: after the swap the backfill writes old-space vectors into the
// new serving column, labeled with the old model, and the one-time provenance
// sweep at the confirm does not see the ones that come after it.
//
//   - a target carrying dream-embed has its explicit 'dream-embed' row flipped
//     with 'embed' in the swap tx, and un-flipped by the rollback;
//   - a target carrying dream-embed WITHOUT an explicit 'dream-embed' row (it
//     resolves through 'default') is refused like the missing 'embed' row —
//     the confirm does not invent a row;
//   - an enabled _global embed row that is no flip target and resolves an
//     embed role to another model than to_model is refused, named; a disabled
//     one is not.
//
// Run: `go test -tags=integration ./internal/events/ -run TestEmbedCutoverEmbedRoles -count=1 -v`.
package events

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/store"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/testdb"
)

// seedEmbedRoleRow inserts a _global embed row with the given roles through
// the production CreateBackend path.
func seedEmbedRoleRow(t *testing.T, pool *pgxpool.Pool, name string, roles []string, enabled bool, modelMap map[string]backends.ModelSpec) {
	t.Helper()
	ctx := context.Background()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin tx: %v", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	b := &backends.Backend{
		Name: name, Host: "http://127.0.0.1:11434", Protocol: backends.ProtocolOllama,
		ProviderClass: backends.ProviderGeneric, Trust: backends.TrustFull,
		Locality: backends.LocalityLAN, Roles: roles,
		ModelMap: modelMap, Enabled: enabled, Scope: backends.GlobalScope,
	}
	if _, err := store.CreateBackend(ctx, tx, b, nil); err != nil {
		t.Fatalf("create backend %s: %v", name, err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("commit backend %s: %v", name, err)
	}
}

// modelOfKey reads the model one model_map key names on a row (string or
// object form).
func modelOfKey(t *testing.T, pool *pgxpool.Pool, name, key string) string {
	t.Helper()
	var m *string
	if err := pool.QueryRow(context.Background(),
		`SELECT CASE WHEN jsonb_typeof(model_map->$2) = 'object' THEN model_map->$2->>'model' ELSE model_map->>$2 END
		   FROM context_backends WHERE name = $1`, name, key).Scan(&m); err != nil {
		t.Fatalf("read model_map[%s] of %s: %v", key, name, err)
	}
	if m == nil {
		return ""
	}
	return *m
}

func TestEmbedCutoverEmbedRoles(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	newBPool := func() *backends.Pool { return backends.NewPool(pool, nil) }
	bothRoles := []string{backends.RoleEmbed, backends.RoleDreamEmbed}

	armed := func() map[string]backends.ModelSpec {
		return map[string]backends.ModelSpec{
			"default":     {Model: migFromModel},
			"embed":       {Model: migFromModel},
			"dream-embed": {Model: migFromModel},
			"embed_next":  {Model: migToModel},
		}
	}

	t.Run("dream_embed_flips_and_unflips_with_embed", func(t *testing.T) {
		defer resetCutoverFixture(t, pool)
		seedEmbedRoleRow(t, pool, "both-roles", bothRoles, true, armed())
		ensureNextIndexes(t, pool)
		migID := seedMigrationRow(t, pool, "verifying")
		stampGreenReport(t, pool, migID, 0)

		res, err := ConfirmEmbedMigration(ctx, pool, newBPool(), migID)
		if err != nil {
			t.Fatalf("confirm: %v", err)
		}
		if strings.Join(res.FlippedBackends, ",") != "both-roles" {
			t.Errorf("flipped = %v, want [both-roles]", res.FlippedBackends)
		}
		for _, k := range []string{"embed", "dream-embed"} {
			if got := modelOfKey(t, pool, "both-roles", k); got != migToModel {
				t.Errorf("after confirm model_map[%s] = %q, want %q — the background chain would keep embedding with the old model", k, got, migToModel)
			}
		}
		if got := modelOfKey(t, pool, "both-roles", "embed_next"); got != "" {
			t.Errorf("after confirm embed_next = %q, want removed", got)
		}

		if _, err := RollbackEmbedMigration(ctx, pool, newBPool(), migID, "dream-embed probe"); err != nil {
			t.Fatalf("rollback: %v", err)
		}
		for _, k := range []string{"embed", "dream-embed"} {
			if got := modelOfKey(t, pool, "both-roles", k); got != migFromModel {
				t.Errorf("after rollback model_map[%s] = %q, want %q", k, got, migFromModel)
			}
		}
		if got := modelOfKey(t, pool, "both-roles", "embed_next"); got != migToModel {
			t.Errorf("after rollback embed_next = %q, want re-armed %q", got, migToModel)
		}
	})

	t.Run("dream_embed_without_explicit_row_is_refused", func(t *testing.T) {
		defer resetCutoverFixture(t, pool)
		mm := armed()
		delete(mm, "dream-embed") // resolves through 'default' → from_model
		seedEmbedRoleRow(t, pool, "no-dream-row", bothRoles, true, mm)
		ensureNextIndexes(t, pool)
		migID := seedMigrationRow(t, pool, "verifying")
		stampGreenReport(t, pool, migID, 0)

		_, err := ConfirmEmbedMigration(ctx, pool, newBPool(), migID)
		if !errors.Is(err, ErrConfirmEmbedKeyNotFlippable) || !strings.Contains(err.Error(), "dream-embed") {
			t.Fatalf("confirm error = %v, want ErrConfirmEmbedKeyNotFlippable naming dream-embed", err)
		}
		if st := readMigrationRow(t, pool, migID); st.Status != "verifying" {
			t.Errorf("status = %q, want verifying", st.Status)
		}
		if columnExistsT(t, pool, "embedding_old") {
			t.Error("the refusal touched the catalog")
		}
	})

	t.Run("an_unarmed_enabled_embed_row_is_refused", func(t *testing.T) {
		defer resetCutoverFixture(t, pool)
		seedEmbedRoleRow(t, pool, "target", bothRoles, true, armed())
		// A fallback row serving the old model, not armed for the migration.
		seedEmbedRoleRow(t, pool, "old-fallback", bothRoles, true, map[string]backends.ModelSpec{
			"default": {Model: migFromModel},
		})
		// A disabled one of the same kind does not block.
		seedEmbedRoleRow(t, pool, "old-disabled", bothRoles, false, map[string]backends.ModelSpec{
			"default": {Model: migFromModel},
		})
		ensureNextIndexes(t, pool)
		migID := seedMigrationRow(t, pool, "verifying")
		stampGreenReport(t, pool, migID, 0)

		_, err := ConfirmEmbedMigration(ctx, pool, newBPool(), migID)
		if !errors.Is(err, ErrConfirmEmbedRowNotArmed) || !strings.Contains(err.Error(), "old-fallback") {
			t.Fatalf("confirm error = %v, want ErrConfirmEmbedRowNotArmed naming old-fallback", err)
		}
		if strings.Contains(err.Error(), "old-disabled") {
			t.Errorf("confirm error names the disabled row: %v", err)
		}
		if st := readMigrationRow(t, pool, migID); st.Status != "verifying" {
			t.Errorf("status = %q, want verifying", st.Status)
		}

		// Disabling the fallback row clears the way.
		if _, err := pool.Exec(ctx, `UPDATE context_backends SET enabled = false WHERE name = 'old-fallback'`); err != nil {
			t.Fatalf("disable fallback: %v", err)
		}
		if _, err := ConfirmEmbedMigration(ctx, pool, newBPool(), migID); err != nil {
			t.Fatalf("confirm after disabling the unarmed row: %v", err)
		}
	})
}
