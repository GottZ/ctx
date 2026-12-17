//go:build integration

// Review finding M3: the arm re-embeds every tenant's blocks with to_model,
// but a tenant's own embed row keeps embedding that tenant's queries and new
// blocks with its model. The confirm names enabled tenant embed rows on
// another model ("name@scope (role → model)") and refuses unless the operator
// confirms them (WithTenantEmbedRowsConfirmed); a disabled one, and one on
// to_model, do not refuse.
//
// Run: `go test -tags=integration ./internal/events/ -run TestEmbedCutoverTenantEmbedRows -count=1 -v`.
package events

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/testdb"
)

func TestEmbedCutoverTenantEmbedRows(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	newBPool := func() *backends.Pool { return backends.NewPool(pool, nil) }
	if _, err := pool.Exec(ctx, `INSERT INTO context_tenants (slug, display_name) VALUES ('m3-t', 'm3-t')`); err != nil {
		t.Fatal(err)
	}

	migID := seedConfirmReady(t, pool, 0)
	seedScopedEmbedRow(t, pool, "tenant-old", "m3-t", map[string]backends.ModelSpec{"default": {Model: migFromModel}})
	seedScopedEmbedRow(t, pool, "tenant-new", "m3-t", map[string]backends.ModelSpec{"default": {Model: migToModel}})
	seedScopedEmbedRow(t, pool, "tenant-off", "m3-t", map[string]backends.ModelSpec{"default": {Model: migFromModel}})
	if _, err := pool.Exec(ctx, `UPDATE context_backends SET enabled = false WHERE name = 'tenant-off'`); err != nil {
		t.Fatal(err)
	}

	_, err := ConfirmEmbedMigration(ctx, pool, newBPool(), migID)
	if !errors.Is(err, ErrConfirmTenantEmbedRows) || !strings.Contains(err.Error(), "tenant-old@m3-t") {
		t.Fatalf("confirm error = %v, want ErrConfirmTenantEmbedRows naming tenant-old@m3-t", err)
	}
	if strings.Contains(err.Error(), "tenant-new") || strings.Contains(err.Error(), "tenant-off") {
		t.Errorf("the refusal names a row on to_model or a disabled one: %v", err)
	}
	if st := readMigrationRow(t, pool, migID); st.Status != "verifying" {
		t.Errorf("status = %q, want verifying", st.Status)
	}
	res, err := ConfirmEmbedMigration(ctx, pool, newBPool(), migID, WithTenantEmbedRowsConfirmed())
	if err != nil {
		t.Fatalf("confirm with the tenant rows confirmed: %v", err)
	}
	if strings.Join(res.TenantEmbedRows, ",") != `tenant-old@m3-t (embed → "`+migFromModel+`")` {
		t.Errorf("result tenant rows = %q", res.TenantEmbedRows)
	}
}

// The tenant rows are read again under the swap's lock on context_backends,
// like the _global rows (harrier wave 1, follow-up of review finding M3): a
// tenant row enabled between the preflight and the swap mixed its tenant's
// space unseen, and the operator's confirmation covered the rows the
// preflight named, not a row written after it.
//
// Run: `go test -tags=integration ./internal/events/ -run TestEmbedCutoverTenantEmbedRowsUnderTheSwapLock -count=1 -v`.
func TestEmbedCutoverTenantEmbedRowsUnderTheSwapLock(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	newBPool := func() *backends.Pool { return backends.NewPool(pool, nil) }
	if _, err := pool.Exec(ctx, `INSERT INTO context_tenants (slug, display_name) VALUES ('m3-late', 'm3-late')`); err != nil {
		t.Fatal(err)
	}

	t.Run("a_tenant_row_written_after_the_preflight_refuses", func(t *testing.T) {
		defer resetCutoverFixture(t, pool)
		defer func() { confirmBeforeSwapHook = nil }()
		migID := seedConfirmReady(t, pool, 0)
		confirmBeforeSwapHook = func() {
			seedScopedEmbedRow(t, pool, "tenant-late", "m3-late", map[string]backends.ModelSpec{"default": {Model: migFromModel}})
		}
		_, err := ConfirmEmbedMigration(ctx, pool, newBPool(), migID)
		if !errors.Is(err, ErrConfirmTenantEmbedRows) || !strings.Contains(err.Error(), "tenant-late@m3-late") {
			t.Fatalf("confirm error = %v, want ErrConfirmTenantEmbedRows naming tenant-late@m3-late (the re-check under the swap lock)", err)
		}
		if st := readMigrationRow(t, pool, migID); st.Status != "verifying" {
			t.Errorf("status = %q, want verifying", st.Status)
		}
		if columnExistsT(t, pool, "embedding_old") {
			t.Error("the refused confirm swapped the columns")
		}
	})

	t.Run("a_confirmation_covers_the_rows_the_preflight_named", func(t *testing.T) {
		defer resetCutoverFixture(t, pool)
		defer func() { confirmBeforeSwapHook = nil }()
		migID := seedConfirmReady(t, pool, 0)
		seedScopedEmbedRow(t, pool, "tenant-early", "m3-late", map[string]backends.ModelSpec{"default": {Model: migFromModel}})
		confirmBeforeSwapHook = func() {
			seedScopedEmbedRow(t, pool, "tenant-late", "m3-late", map[string]backends.ModelSpec{"default": {Model: migFromModel}})
		}
		_, err := ConfirmEmbedMigration(ctx, pool, newBPool(), migID, WithTenantEmbedRowsConfirmed())
		if !errors.Is(err, ErrConfirmTargetsChanged) || !strings.Contains(err.Error(), "tenant-late@m3-late") {
			t.Fatalf("confirm error = %v, want ErrConfirmTargetsChanged naming tenant-late@m3-late", err)
		}
		if st := readMigrationRow(t, pool, migID); st.Status != "verifying" {
			t.Errorf("status = %q, want verifying", st.Status)
		}
		confirmBeforeSwapHook = nil
		res, err := ConfirmEmbedMigration(ctx, pool, newBPool(), migID, WithTenantEmbedRowsConfirmed())
		if err != nil {
			t.Fatalf("confirm again with both rows confirmed: %v", err)
		}
		if got := strings.Join(res.TenantEmbedRows, ","); !strings.Contains(got, "tenant-early@m3-late") || !strings.Contains(got, "tenant-late@m3-late") {
			t.Errorf("result tenant rows = %q, want both", got)
		}
	})
}
