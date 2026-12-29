//go:build integration

// PR #638 review (CodeRabbit, embed_migration_probe.go) and review finding M3
// (c): the endpoint probe tested to_backend only. Every enabled _global row
// with an embed role whose embed_next resolves to to_model supplies the
// migration's vectors — the head of the arm's chain is whichever has the
// highest priority and is not cooled down — and one that answers to_model's
// name with the old model's vector put old-space vectors under the new label
// unprobed. create, status and confirm now probe every such row, and create's
// insert and the confirm's swap hold the probes against the rows in the
// database under their lock on context_backends.
//
//	go test -tags=integration ./internal/handler/ -run TestEmbedMigrationProbesEveryRowThatSuppliesVectors -count=1 -v
package handler

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/embedmigration"
	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

// probeRowsSecondRow writes a second enabled _global embed row armed with
// emcToModel at host, priority above the target's.
func probeRowsSecondRow(t *testing.T, pool *pgxpool.Pool, name, host string) {
	t.Helper()
	ctx := context.Background()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := store.CreateBackend(ctx, tx, &backends.Backend{
		Name: name, Host: host, Protocol: backends.ProtocolOllama,
		ProviderClass: backends.ProviderGeneric, Trust: backends.TrustFull, Locality: backends.LocalityLocal,
		Roles: []string{backends.RoleEmbed}, Priority: 200,
		ModelMap: map[string]backends.ModelSpec{
			"default":    {Model: emcFromModel},
			"embed":      {Model: emcFromModel},
			"embed_next": {Model: emcToModel},
		},
		Enabled: true, Scope: backends.GlobalScope,
	}, nil); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
}

// Issue #650 point 1: the space reference comes from the row the probe tested.
// The pool is reloaded between the two, onto a row the database does not hold
// (a write that was taken back): the comparison under the insert's lock sees
// the database and the probe agree, and the reference would be another
// endpoint's.
func TestEmbedMigrationCreateTakesTheReferenceFromTheProbedRow(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	ctx := context.Background()
	pool := testdb.SetupTestDB(t)
	h := emcHandler(pool)
	emcSeedModels(t, pool)
	emcSeedBackendAt(t, pool, spaceEndpoint(t, 2))
	create := map[string]any{"action": "embed-migration-create",
		"data": map[string]any{"from_model": emcFromModel, "to_model": emcToModel, "to_backend": emcBackendName}}
	other := spaceEndpoint(t, 5)
	defer func() { createBeforeLockHook = nil }()
	createBeforeLockHook = func() {
		rows := h.backendPool.Snapshot()
		for i := range rows {
			rows[i].Host = other
		}
		h.backendPool.SeedSnapshotForTest(rows)
	}
	if rec := manageAdmin(t, h, create); rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "changed since the endpoint probe") {
		t.Fatalf("create with the pool moved after the probe = %d %s, want 400 naming the change", rec.Code, rec.Body.String())
	}
	createBeforeLockHook = nil
	mustSuccess(t, manageAdmin(t, h, create))
	var id string
	if err := pool.QueryRow(ctx, `SELECT id::text FROM context_embed_migrations`).Scan(&id); err != nil {
		t.Fatal(err)
	}
	ref, err := embedmigration.ReadReference(ctx, pool, id)
	if err != nil || ref.Text != embedmigration.ReferenceText {
		t.Fatalf("reference = %+v, %v; want the text of this release", ref, err)
	}
	want := make([]float32, 1024) // spaceEndpoint's vector for emcToModel
	for i := range want {
		want[i] = float32((i*2*7919)%13) - 6
	}
	if c := ref.Cosine(want); !embedmigration.SameSpace(c) {
		t.Errorf("cosine of the reference against to_backend's vector = %.5f, want one space", c)
	}
}

func TestEmbedMigrationProbesEveryRowThatSuppliesVectors(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	ctx := context.Background()
	create := map[string]any{"action": "embed-migration-create",
		"data": map[string]any{"from_model": emcFromModel, "to_model": emcToModel, "to_backend": emcBackendName}}
	setup := func(t *testing.T) (*pgxpool.Pool, *ManageHandler) {
		t.Helper()
		pool := testdb.SetupTestDB(t)
		h := emcHandler(pool)
		emcSeedModels(t, pool)
		emcSeedBackend(t, pool) // to_backend: routes by name
		createFromSeedVectors(t, pool, emcFromModel, 2)
		return pool, h
	}
	migrations := func(t *testing.T, pool *pgxpool.Pool) int {
		t.Helper()
		var n int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM context_embed_migrations`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}

	t.Run("create_refuses_a_second_armed_row_on_one_model", func(t *testing.T) {
		pool, h := setup(t)
		probeRowsSecondRow(t, pool, "fallback-one-model", emcEmbedEndpoint(t, false).URL)
		rec := manageAdmin(t, h, create)
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "fallback-one-model") ||
			!strings.Contains(rec.Body.String(), "does not route by model name") {
			t.Fatalf("create beside an armed row on a one-model endpoint = %d %s, want 400 naming that row", rec.Code, rec.Body.String())
		}
		if n := migrations(t, pool); n != 0 {
			t.Errorf("migration rows = %d, want none", n)
		}
	})

	t.Run("create_lists_the_probe_of_every_row", func(t *testing.T) {
		pool, h := setup(t)
		probeRowsSecondRow(t, pool, "fallback-routes", emcEmbedEndpoint(t, true).URL)
		m := mustSuccess(t, manageAdmin(t, h, create))
		ps, _ := m["endpoint_probes"].([]any)
		var names []string
		for _, p := range ps {
			pm, _ := p.(map[string]any)
			names = append(names, pm["target_backend"].(string))
		}
		if strings.Join(names, ",") != emcBackendName+",fallback-routes" {
			t.Errorf("endpoint_probes = %v, want to_backend first, then fallback-routes", names)
		}
		if n := migrations(t, pool); n != 1 {
			t.Errorf("migration rows = %d, want 1", n)
		}
	})

	t.Run("a_row_armed_after_the_probe_refuses_create", func(t *testing.T) {
		pool, h := setup(t)
		host := emcEmbedEndpoint(t, true).URL
		defer func() { createBeforeLockHook = nil }()
		createBeforeLockHook = func() { probeRowsSecondRow(t, pool, "armed-late", host) }
		rec := manageAdmin(t, h, create)
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "armed-late was not probed") {
			t.Fatalf("create with a row armed after the probe = %d %s, want 400 naming armed-late as unprobed", rec.Code, rec.Body.String())
		}
		if n := migrations(t, pool); n != 0 {
			t.Errorf("migration rows = %d, want none", n)
		}
	})

	// Issue #650 point 6: create took a disabled to_backend — before the
	// probe or between the probe and the insert's lock. The arm's rows leave
	// it out, every other row waits for its first vectors, and the migration
	// paused after 20 cycles.
	t.Run("create_refuses_a_disabled_to_backend", func(t *testing.T) {
		pool, h := setup(t)
		if _, err := pool.Exec(ctx, `UPDATE context_backends SET enabled = false WHERE name = $1`, emcBackendName); err != nil {
			t.Fatal(err)
		}
		rec := manageAdmin(t, h, create)
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "to_backend is disabled") {
			t.Fatalf("create with a disabled to_backend = %d %s, want 400 naming it disabled", rec.Code, rec.Body.String())
		}
		if n := migrations(t, pool); n != 0 {
			t.Errorf("migration rows = %d, want none", n)
		}
	})

	t.Run("a_to_backend_disabled_after_the_probe_refuses_create", func(t *testing.T) {
		pool, h := setup(t)
		defer func() { createBeforeLockHook = nil }()
		createBeforeLockHook = func() {
			if _, err := pool.Exec(ctx, `UPDATE context_backends SET enabled = false, updated_at = now() WHERE name = $1`, emcBackendName); err != nil {
				t.Error(err)
			}
		}
		rec := manageAdmin(t, h, create)
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "to_backend is disabled") {
			t.Fatalf("create with to_backend disabled after the probe = %d %s, want 400 naming it disabled", rec.Code, rec.Body.String())
		}
		if n := migrations(t, pool); n != 0 {
			t.Errorf("migration rows = %d, want none", n)
		}
	})

	// Issue #650 point 12: the lock-held comparison left the credential
	// reference out; a row whose reference changed after the probe — an
	// endpoint that answers another key with other vectors — passed as the
	// row the probe tested.
	t.Run("a_key_reference_changed_after_the_probe_refuses_create", func(t *testing.T) {
		pool, h := setup(t)
		defer func() { createBeforeLockHook = nil }()
		createBeforeLockHook = func() {
			if _, err := pool.Exec(ctx, `UPDATE context_backends SET api_key_ref = 'rotated-key', updated_at = now() WHERE name = $1`, emcBackendName); err != nil {
				t.Error(err)
			}
		}
		rec := manageAdmin(t, h, create)
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), emcBackendName+": its key reference changed") {
			t.Fatalf("create with a key reference changed after the probe = %d %s, want 400 naming the changed reference", rec.Code, rec.Body.String())
		}
		if strings.Contains(rec.Body.String(), "rotated-key") {
			t.Errorf("the refusal names the reference itself: %s", rec.Body.String())
		}
		if n := migrations(t, pool); n != 0 {
			t.Errorf("migration rows = %d, want none", n)
		}
	})

	t.Run("confirm_refuses_a_row_armed_on_one_model_after_create", func(t *testing.T) {
		pool, h := setup(t)
		emcNextIndexes(t, pool)
		mustSuccess(t, manageAdmin(t, h, create))
		probeRowsSecondRow(t, pool, "fallback-one-model", emcEmbedEndpoint(t, false).URL)
		// The watermark before the seeded blocks: the completeness re-check
		// of the swap has nothing to count, the probe is what decides.
		if _, err := pool.Exec(ctx, `UPDATE context_embed_migrations SET status = 'verifying', verify_started_at = now() - interval '1 day',
			verify_report = '{"result":"green","completeness":{"result":"green","visibility_loss":0}}'::jsonb`); err != nil {
			t.Fatal(err)
		}
		rec := manageAdmin(t, h, map[string]any{"action": "embed-migration-confirm"})
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "fallback-one-model") {
			t.Fatalf("confirm with an armed row on a one-model endpoint = %d %s, want 400 naming it", rec.Code, rec.Body.String())
		}
		var status string
		if err := pool.QueryRow(ctx, `SELECT status FROM context_embed_migrations`).Scan(&status); err != nil || status != "verifying" {
			t.Errorf("status = %q (%v), want verifying", status, err)
		}
	})
}
