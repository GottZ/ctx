//go:build integration

// The equivalence proof of an external embed row across a confirm and a
// rollback (harrier W1d). The swap rewrites the row's embed roles (to_model,
// back to from_model — not to an alias the row had) and keeps its metadata:
// the proof of the earlier model string stays on the row. Read bound to the
// model it measured, it no longer lifts the external-embed block for a model
// it does not name; a row that served from_model before gets its proof back
// with the rollback.
//
//	go test -tags=integration ./internal/events/ -run TestEmbedExternalProofAcrossTheSwap -count=1 -v
package events

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

func TestEmbedExternalProofAcrossTheSwap(t *testing.T) {
	ctx := context.Background()
	const alias = "test-embed-alias"
	seedExternal := func(t *testing.T, pool *pgxpool.Pool, name, model string) {
		t.Helper()
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback(ctx) }()
		b := &backends.Backend{
			Name: name, Host: "https://" + name + ".example.com", Protocol: backends.ProtocolOpenAI,
			ProviderClass: backends.ProviderGeneric, Trust: backends.TrustFull,
			Locality: backends.LocalityExternal, Roles: []string{backends.RoleEmbed, backends.RoleDreamEmbed},
			ModelMap: map[string]backends.ModelSpec{
				"default": {Model: model}, backends.RoleEmbed: {Model: model}, backends.RoleDreamEmbed: {Model: model},
				"embed_next": {Model: migToModel},
			},
			Metadata: map[string]any{"embed_equivalence_verified": true, "embed_equivalence_proof": map[string]any{
				"model": model, "ref_model": migFromModel, "reference": cutoverBackendName, "min_cosine": 0.998,
			}},
			Limits:  map[string]any{"slots": float64(2)},
			Enabled: true, Scope: backends.GlobalScope,
		}
		if _, err := store.CreateBackend(ctx, tx, b, nil); err != nil {
			t.Fatalf("create %s: %v", name, err)
		}
		if err := tx.Commit(ctx); err != nil {
			t.Fatal(err)
		}
	}
	// gate is the external-embed block of the row as it reads now.
	gate := func(t *testing.T, pool *pgxpool.Pool, name string) []backends.FieldError {
		t.Helper()
		for _, b := range loadedPool(t, pool).Snapshot() {
			if b.Name == name {
				_, errs := backends.ValidateBackend(&b)
				var out []backends.FieldError
				for _, e := range errs {
					if e.Field == "roles" {
						out = append(out, e)
					}
				}
				return out
			}
		}
		t.Fatalf("%s not loaded", name)
		return nil
	}

	pool := testdb.SetupTestDB(t)
	migID := seedSwapWindowReady(t, pool, "http://127.0.0.1:11434")
	seedExternal(t, pool, "ext-alias", alias)
	seedExternal(t, pool, "ext-from", migFromModel)
	for _, name := range []string{"ext-alias", "ext-from"} {
		if errs := gate(t, pool, name); len(errs) > 0 {
			t.Fatalf("%s before the confirm: %v, want its proof to hold", name, errs)
		}
	}

	if _, err := ConfirmEmbedMigration(ctx, pool, backends.NewPool(pool, nil), migID); err != nil {
		t.Fatalf("confirm: %v", err)
	}
	for _, name := range []string{"ext-alias", "ext-from"} {
		if m := modelOfKey(t, pool, name, backends.RoleEmbed); m != migToModel {
			t.Fatalf("%s after the confirm embeds with %q, want the flip to %q", name, m, migToModel)
		}
		if errs := gate(t, pool, name); len(errs) == 0 {
			t.Errorf("%s after the confirm: the proof measured for another model still lifts the external-embed block for %q", name, migToModel)
		}
	}

	if _, err := RollbackEmbedMigration(ctx, pool, backends.NewPool(pool, nil), migID, "w1d external proof"); err != nil {
		t.Fatalf("rollback: %v", err)
	}
	if m := modelOfKey(t, pool, "ext-alias", backends.RoleEmbed); m != migFromModel {
		t.Fatalf("ext-alias after the rollback embeds with %q, want %q (the un-flip writes from_model, not the alias)", m, migFromModel)
	}
	if errs := gate(t, pool, "ext-alias"); len(errs) == 0 {
		t.Errorf("ext-alias after the rollback: the proof of %q lifts the external-embed block for %q, which nobody measured at that endpoint", alias, migFromModel)
	}
	if errs := gate(t, pool, "ext-from"); len(errs) > 0 {
		t.Errorf("ext-from after the rollback: %v, want its proof to hold again (the row serves the model it was measured for)", errs)
	}
}
