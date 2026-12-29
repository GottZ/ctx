//go:build integration

// PR #638 review (CodeRabbit, embed_migration_probe.go) and review finding M3
// (c): the swap holds the endpoint probes against every row that can supply
// the migration's vectors, read under its lock on context_backends. The
// confirm compared the one row it had probed (to_backend) with the database;
// another armed row enabled between the probes and the lock supplied vectors
// nobody had probed and the swap went ahead.
//
// Run: `go test -tags=integration ./internal/events/ -run TestEmbedConfirmHoldsTheProbedRows -count=1 -v`.
package events

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/embedmigration"
	"github.com/GottZ/ctx/internal/testdb"
	"github.com/jackc/pgx/v5/pgxpool"
)

// probedRowsProbe is a passing probe of the row named name as the database
// holds it now — what the operator surface's probe would record.
func probedRowsProbe(t *testing.T, pool *pgxpool.Pool, name string) *embedmigration.EndpointProbe {
	t.Helper()
	rows, err := embedmigration.ReadVectorRows(context.Background(), pool, migToModel)
	if err != nil {
		t.Fatal(err)
	}
	for i := range rows {
		if rows[i].Name == name {
			c := 0.4
			return &embedmigration.EndpointProbe{Target: name, TargetModel: migToModel, Reference: name,
				ReferenceModel: embedmigration.ProbeReferenceModel(&rows[i], migFromModel), Cosine: &c, Distinct: true,
				TargetID: rows[i].ID, TargetHost: rows[i].Host, TargetProtocol: string(rows[i].Protocol)}
		}
	}
	t.Fatalf("no vector row %s", name)
	return nil
}

func TestEmbedConfirmHoldsTheProbedRows(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	newBPool := func() *backends.Pool { return backends.NewPool(pool, nil) }

	t.Run("an_armed_row_enabled_after_the_probe_refuses", func(t *testing.T) {
		defer resetCutoverFixture(t, pool)
		defer func() { confirmBeforeSwapHook = nil }()
		migID := seedConfirmReady(t, pool, 0)
		seedCutoverBackend(t, pool, "armed-off", flippableModelMap())
		if _, err := pool.Exec(ctx, `UPDATE context_backends SET enabled = false WHERE name = 'armed-off'`); err != nil {
			t.Fatal(err)
		}
		probes := []*embedmigration.EndpointProbe{probedRowsProbe(t, pool, cutoverBackendName)}
		confirmBeforeSwapHook = func() {
			if _, err := pool.Exec(ctx, `UPDATE context_backends SET enabled = true, updated_at = now() WHERE name = 'armed-off'`); err != nil {
				t.Error(err)
			}
		}
		_, err := ConfirmEmbedMigration(ctx, pool, newBPool(), migID,
			WithEndpointProbes(func(context.Context) ([]*embedmigration.EndpointProbe, error) { return probes, nil }))
		if !errors.Is(err, ErrConfirmTargetsChanged) || !strings.Contains(err.Error(), "armed-off was not probed") {
			t.Fatalf("confirm error = %v, want ErrConfirmTargetsChanged naming armed-off as unprobed", err)
		}
		if st := readMigrationRow(t, pool, migID); st.Status != "verifying" {
			t.Errorf("status = %q, want verifying", st.Status)
		}
		if columnExistsT(t, pool, "embedding_old") {
			t.Error("the refused confirm swapped the columns")
		}
	})

	t.Run("a_probed_row_moved_after_the_probe_refuses", func(t *testing.T) {
		defer resetCutoverFixture(t, pool)
		defer func() { confirmBeforeSwapHook = nil }()
		migID := seedConfirmReady(t, pool, 0)
		probes := []*embedmigration.EndpointProbe{probedRowsProbe(t, pool, cutoverBackendName)}
		confirmBeforeSwapHook = func() {
			if _, err := pool.Exec(ctx, `UPDATE context_backends SET base_url = 'http://127.0.0.2:11434' WHERE name = $1`, cutoverBackendName); err != nil {
				t.Error(err)
			}
		}
		_, err := ConfirmEmbedMigration(ctx, pool, newBPool(), migID,
			WithEndpointProbes(func(context.Context) ([]*embedmigration.EndpointProbe, error) { return probes, nil }))
		if !errors.Is(err, ErrConfirmTargetsChanged) || !strings.Contains(err.Error(), "base_url changed") {
			t.Fatalf("confirm error = %v, want ErrConfirmTargetsChanged naming the base_url", err)
		}
	})

	// Issue #650 point 1: the confirm waits for the rounds in flight before its
	// swap, and an instance of an older release counts what its round stored
	// while it waits.
	t.Run("vectors_beside_the_reference_counted_after_the_preflight_refuse", func(t *testing.T) {
		defer resetCutoverFixture(t, pool)
		defer func() { confirmBeforeSwapHook = nil }()
		migID := seedConfirmReady(t, pool, 0)
		confirmBeforeSwapHook = func() {
			if _, err := pool.Exec(ctx, `UPDATE context_embed_migrations SET migrated_count = migrated_count + 1`); err != nil {
				t.Error(err)
			}
		}
		if _, err := ConfirmEmbedMigration(ctx, pool, newBPool(), migID); !errors.Is(err, ErrConfirmUnreferenced) {
			t.Fatalf("confirm error = %v, want ErrConfirmUnreferenced", err)
		}
		if st := readMigrationRow(t, pool, migID); st.Status != "verifying" {
			t.Errorf("status = %q, want verifying", st.Status)
		}
	})

	// Issue #650 point 12: the comparison left the credential reference out;
	// a probed row whose reference changed before the swap lock passed as
	// unchanged, and an endpoint that answers another key with other vectors
	// served a space the confirm did not probe.
	t.Run("a_probed_rows_key_reference_changed_after_the_probe_refuses", func(t *testing.T) {
		defer resetCutoverFixture(t, pool)
		defer func() { confirmBeforeSwapHook = nil }()
		migID := seedConfirmReady(t, pool, 0)
		probes := []*embedmigration.EndpointProbe{probedRowsProbe(t, pool, cutoverBackendName)}
		confirmBeforeSwapHook = func() {
			if _, err := pool.Exec(ctx, `UPDATE context_backends SET api_key_ref = 'rotated-key' WHERE name = $1`, cutoverBackendName); err != nil {
				t.Error(err)
			}
		}
		_, err := ConfirmEmbedMigration(ctx, pool, newBPool(), migID,
			WithEndpointProbes(func(context.Context) ([]*embedmigration.EndpointProbe, error) { return probes, nil }))
		if !errors.Is(err, ErrConfirmTargetsChanged) || !strings.Contains(err.Error(), "key reference changed") {
			t.Fatalf("confirm error = %v, want ErrConfirmTargetsChanged naming the key reference", err)
		}
		if strings.Contains(err.Error(), "rotated-key") {
			t.Errorf("the refusal names the reference itself: %v", err)
		}
		if columnExistsT(t, pool, "embedding_old") {
			t.Error("the refused confirm swapped the columns")
		}
	})
}
