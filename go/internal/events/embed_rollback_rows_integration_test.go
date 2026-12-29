//go:build integration

// Review findings M1 and N7 (harrier wave 1, round 3): the rollback mirrors
// the confirm's check of the embed rows. After the un-flip every enabled
// _global row with an embed role must resolve that role to from_model; a row
// that would stay on to_model — written after the confirm with to_model only
// through 'default', which the un-flip does not rewrite — would embed
// queries against the restored column and backfill new-space vectors into
// it. The rollback refuses and names it, and reads the rows again in its
// transaction under the confirm's lock on context_backends, so a row written
// between the preflight and the swap refuses as well.
//
// Run: `go test -tags=integration ./internal/events/ -run TestEmbedRollbackEmbedRows -count=1 -v`.
package events

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/testdb"
	"github.com/jackc/pgx/v5/pgxpool"
)

// confirmedMigration runs the standard confirm-ready world through the
// confirm and returns the migration id (status done).
func confirmedMigration(t *testing.T, pool *pgxpool.Pool) string {
	t.Helper()
	migID := seedConfirmReady(t, pool, 0)
	if _, err := ConfirmEmbedMigration(context.Background(), pool, backends.NewPool(pool, nil), migID); err != nil {
		t.Fatalf("confirm: %v", err)
	}
	return migID
}

// assertNotRolledBack: a refused rollback leaves the migration done and the
// columns swapped (embedding_old still the rollback anchor).
func assertNotRolledBack(t *testing.T, pool *pgxpool.Pool, migID string) {
	t.Helper()
	if st := readMigrationRow(t, pool, migID); st.Status != "done" {
		t.Errorf("status = %q, want done", st.Status)
	}
	if !columnExistsT(t, pool, "embedding_old") {
		t.Error("the refused rollback renamed the columns back")
	}
}

// rollbackAfterDisabling takes the refusal's way out — the named row
// disabled — and rolls back: the rollback then passes, and the columns are
// back for the next subtest.
func rollbackAfterDisabling(t *testing.T, pool *pgxpool.Pool, migID, row string) {
	t.Helper()
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `UPDATE context_backends SET enabled = false WHERE name = $1 AND scope = $2`, row, backends.GlobalScope); err != nil {
		t.Fatalf("disable %s: %v", row, err)
	}
	if _, err := RollbackEmbedMigration(ctx, pool, backends.NewPool(pool, nil), migID, "way out"); err != nil {
		t.Fatalf("rollback with %s disabled: %v", row, err)
	}
}

func TestEmbedRollbackEmbedRows(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	bothRoles := []string{backends.RoleEmbed, backends.RoleDreamEmbed}

	t.Run("a_row_on_to_model_through_default_refuses", func(t *testing.T) {
		defer resetCutoverFixture(t, pool)
		migID := confirmedMigration(t, pool)
		// After the cutover, a fallback row of the new model, the plain way.
		seedEmbedRoleRow(t, pool, "fallback-new", bothRoles, true,
			map[string]backends.ModelSpec{"default": {Model: migToModel}})
		_, err := RollbackEmbedMigration(ctx, pool, backends.NewPool(pool, nil), migID, "m1 probe")
		if !errors.Is(err, ErrRollbackEmbedRowOffModel) || !strings.Contains(err.Error(), "fallback-new") {
			t.Fatalf("rollback error = %v, want ErrRollbackEmbedRowOffModel naming fallback-new", err)
		}
		assertNotRolledBack(t, pool, migID)
		rollbackAfterDisabling(t, pool, migID, "fallback-new")
	})

	t.Run("a_disabled_row_on_to_model_does_not_refuse", func(t *testing.T) {
		defer resetCutoverFixture(t, pool)
		migID := confirmedMigration(t, pool)
		seedEmbedRoleRow(t, pool, "fallback-new-off", bothRoles, false,
			map[string]backends.ModelSpec{"default": {Model: migToModel}})
		if _, err := RollbackEmbedMigration(ctx, pool, backends.NewPool(pool, nil), migID, "m1 probe"); err != nil {
			t.Fatalf("rollback with a disabled row on to_model: %v", err)
		}
	})

	t.Run("an_explicit_row_on_to_model_is_unflipped", func(t *testing.T) {
		defer resetCutoverFixture(t, pool)
		migID := confirmedMigration(t, pool)
		seedEmbedRoleRow(t, pool, "fallback-new-explicit", bothRoles, true, map[string]backends.ModelSpec{
			"default": {Model: migToModel}, "embed": {Model: migToModel}, "dream-embed": {Model: migToModel},
		})
		// 'default' stays on to_model, but the row carries no role that
		// resolves through it: both roles have their explicit row, which the
		// un-flip writes back.
		res, err := RollbackEmbedMigration(ctx, pool, backends.NewPool(pool, nil), migID, "m1 probe")
		if err != nil {
			t.Fatalf("rollback with an explicitly armed row: %v", err)
		}
		if !strings.Contains(strings.Join(res.FlippedBackends, ","), "fallback-new-explicit") {
			t.Errorf("flipped = %v, want fallback-new-explicit among them", res.FlippedBackends)
		}
		for _, key := range []string{"embed", "dream-embed"} {
			if m := modelOfKey(t, pool, "fallback-new-explicit", key); m != migFromModel {
				t.Errorf("%s after the rollback = %q, want %q", key, m, migFromModel)
			}
		}
	})

	t.Run("a_row_written_between_preflight_and_swap_refuses", func(t *testing.T) {
		defer resetCutoverFixture(t, pool)
		defer func() { rollbackBeforeSwapHook = nil }()
		migID := confirmedMigration(t, pool)
		rollbackBeforeSwapHook = func() {
			seedEmbedRoleRow(t, pool, "late-fallback-new", []string{backends.RoleEmbed}, true,
				map[string]backends.ModelSpec{"default": {Model: migToModel}})
		}
		_, err := RollbackEmbedMigration(ctx, pool, backends.NewPool(pool, nil), migID, "n7 probe")
		if !errors.Is(err, ErrRollbackEmbedRowOffModel) || !strings.Contains(err.Error(), "late-fallback-new") {
			t.Fatalf("rollback error = %v, want ErrRollbackEmbedRowOffModel naming late-fallback-new (the re-check in the swap tx)", err)
		}
		assertNotRolledBack(t, pool, migID)
		rollbackBeforeSwapHook = nil
		rollbackAfterDisabling(t, pool, migID, "late-fallback-new")
	})
}

// TestRollbackLooksForAnActiveMigrationInItsSwap: a migration created between the
// preflight and the swap, which waits for the embed arms' rounds in between, refuses
// the rollback: the swap drops the columns the new migration writes.
func TestRollbackLooksForAnActiveMigrationInItsSwap(t *testing.T) {
	ctx := context.Background()
	pool := testdb.SetupTestDB(t)
	migID := seedConfirmReady(t, pool, 0)
	if _, err := ConfirmEmbedMigration(ctx, pool, backends.NewPool(pool, nil), migID); err != nil {
		t.Fatalf("confirm: %v", err)
	}
	defer func() { rollbackBeforeSwapHook = nil }()
	rollbackBeforeSwapHook = func() {
		if _, err := pool.Exec(ctx, `INSERT INTO context_embed_migrations (from_model, to_model, to_backend)
			SELECT to_model, from_model, to_backend FROM context_embed_migrations WHERE id = $1::uuid`, migID); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := RollbackEmbedMigration(ctx, pool, backends.NewPool(pool, nil), migID, "test"); !errors.Is(err, ErrRollbackActiveMigration) {
		t.Fatalf("rollback beside a migration created since its preflight: %v, want ErrRollbackActiveMigration", err)
	}
	assertNotRolledBack(t, pool, migID)
}

// TestRollbackReadsTheAnchorAgainInItsSwap: an index of the anchor built
// again on the serving column between the preflight and the swap, which waits
// for the embed arms' rounds in between, refuses the rollback before the swap
// writes anything.
func TestRollbackReadsTheAnchorAgainInItsSwap(t *testing.T) {
	ctx := context.Background()
	pool := testdb.SetupTestDB(t)
	migID := seedConfirmReady(t, pool, 0)
	if _, err := ConfirmEmbedMigration(ctx, pool, backends.NewPool(pool, nil), migID); err != nil {
		t.Fatalf("confirm: %v", err)
	}
	defer func() { rollbackBeforeSwapHook = nil }()
	rollbackBeforeSwapHook = func() {
		for _, sql := range []string{`DROP INDEX idx_embedding_pending_old`,
			`CREATE INDEX idx_embedding_pending_old ON context_blocks (created_at) WHERE embedding IS NULL AND NOT is_archived`} {
			if _, err := pool.Exec(ctx, sql); err != nil {
				t.Errorf("%s: %v", sql, err)
			}
		}
	}
	_, err := RollbackEmbedMigration(ctx, pool, backends.NewPool(pool, nil), migID, "anchor probe")
	if !errors.Is(err, ErrRollbackAnchorChanged) || !strings.Contains(err.Error(), "idx_embedding_pending_old") {
		t.Fatalf("rollback error = %v, want ErrRollbackAnchorChanged naming idx_embedding_pending_old", err)
	}
	assertNotRolledBack(t, pool, migID)
}
