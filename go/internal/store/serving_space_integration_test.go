//go:build integration

// The source of a vector write (harrier W1d): the serving space check reads
// the model of the answering row as the caller's snapshot named it, the
// model its equivalence proof measured it against, and whether the row is a
// tenant's (store.EmbeddingSourceOf).
//
//	go test -tags=integration ./internal/store/ -run TestServingSpaceSource -count=1 -v
package store_test

import (
	"context"
	"errors"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

func TestServingSpaceSource_Integration(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	f := w1dFixture{t: t, pool: pool}
	const alias = "w1d-from-alias"

	row := func(scope, model string, proof map[string]any) *backends.Backend {
		b := &backends.Backend{
			Name: "w1d-row", Scope: scope, Roles: []string{backends.RoleEmbed},
			ModelMap: map[string]backends.ModelSpec{"default": {Model: model}, backends.RoleEmbed: {Model: model}},
		}
		if proof != nil {
			b.Metadata = map[string]any{"embed_equivalence_verified": true, "embed_equivalence_proof": proof}
		}
		return b
	}
	proofOf := func(model, ref string) map[string]any {
		return map[string]any{"model": model, "ref_model": ref, "reference": "w1d-local", "min_cosine": 0.998}
	}
	// source is the source of a _global row without a proof that embeds with
	// model.
	source := func(model string) store.EmbeddingSource {
		return store.EmbeddingSourceOf(row(backends.GlobalScope, model, nil), backends.RoleEmbed)
	}
	write := func(t *testing.T, b *backends.Backend) (string, error) {
		t.Helper()
		id := f.block("w1d source " + t.Name())
		err := store.StoreEmbeddingFrom(ctx, pool, id, store.EmbeddingSourceOf(b, backends.RoleEmbed), w1dVec())
		return f.label(id), err
	}

	// An alias with a proof that names it and the serving model writes under
	// its own name; the column's model is from_model until the confirm.
	t.Run("proven_alias_writes", func(t *testing.T) {
		f.reset()
		f.migration("verifying")
		got, err := write(t, row(backends.GlobalScope, alias, proofOf(alias, w1dFrom)))
		if err != nil || got != alias {
			t.Fatalf("proven alias of the serving model: label %q err %v, want %q written", got, err, alias)
		}
	})

	// After the confirm the proof names the model of before: the alias of
	// from_model is not to_model's space.
	t.Run("alias_of_the_old_model_after_the_confirm", func(t *testing.T) {
		f.reset()
		f.migration("done")
		got, err := write(t, row(backends.GlobalScope, alias, proofOf(alias, w1dFrom)))
		if !errors.Is(err, store.ErrServingSpaceMoved) || got != "" {
			t.Fatalf("alias proven for %q while the column holds %q: label %q err %v, want ErrServingSpaceMoved", w1dFrom, w1dTo, got, err)
		}
	})

	// A proof holds for the model it names: a row whose model is not the
	// proof's candidate gets nothing from it.
	t.Run("proof_of_another_model_is_ignored", func(t *testing.T) {
		f.reset()
		f.migration("verifying")
		got, err := write(t, row(backends.GlobalScope, alias, proofOf("w1d-some-other", w1dFrom)))
		if !errors.Is(err, store.ErrServingSpaceMoved) || got != "" {
			t.Fatalf("proof names another candidate: label %q err %v, want ErrServingSpaceMoved", got, err)
		}
		unverified := row(backends.GlobalScope, alias, proofOf(alias, w1dFrom))
		unverified.Metadata["embed_equivalence_verified"] = false
		got, err = write(t, unverified)
		if !errors.Is(err, store.ErrServingSpaceMoved) || got != "" {
			t.Fatalf("proof without the verified flag: label %q err %v, want ErrServingSpaceMoved", got, err)
		}
	})

	// A tenant's row is not checked (the swap does not rewrite it; the
	// operator confirmed its model for its tenant's blocks).
	t.Run("tenant_row_unchecked", func(t *testing.T) {
		f.reset()
		f.migration("done")
		got, err := write(t, row("w1d-tenant", w1dFrom, nil))
		if err != nil || got != w1dFrom {
			t.Fatalf("tenant row after the confirm: label %q err %v, want %q written", got, err, w1dFrom)
		}
	})

	// The text-bound write carries the same check, and keeps its own
	// condition: a block whose text changed is not written either way.
	t.Run("if_unchanged", func(t *testing.T) {
		f.reset()
		f.migration("done")
		id := f.block("w1d if unchanged")
		var title, content string
		if err := pool.QueryRow(ctx, `SELECT title, content FROM context_blocks WHERE id = $1::uuid`, id).Scan(&title, &content); err != nil {
			t.Fatal(err)
		}
		stored, err := store.StoreEmbeddingIfUnchanged(ctx, pool, id, title, content, source(w1dFrom), w1dVec())
		if !errors.Is(err, store.ErrServingSpaceMoved) || stored || f.label(id) != "" {
			t.Fatalf("stale model: stored=%v err=%v label %q, want ErrServingSpaceMoved", stored, err, f.label(id))
		}
		stored, err = store.StoreEmbeddingIfUnchanged(ctx, pool, id, title, "another text", source(w1dTo), w1dVec())
		if err != nil || stored {
			t.Fatalf("changed text: stored=%v err=%v, want not stored without an error", stored, err)
		}
		stored, err = store.StoreEmbeddingIfUnchanged(ctx, pool, id, title, content, source(w1dTo), w1dVec())
		if err != nil || !stored || f.label(id) != w1dTo {
			t.Fatalf("serving model: stored=%v err=%v label %q, want %q stored", stored, err, f.label(id), w1dTo)
		}
	})

	// The check needs one snapshot per statement: a transaction that keeps
	// one for its whole length could have read before a swap — or before the
	// first migration — that committed since. It is refused with and without
	// a migration (no writer of this tree opens one).
	t.Run("repeatable_read_is_refused", func(t *testing.T) {
		f.reset()
		id := f.block("w1d repeatable read")
		write := func() error {
			tx, err := pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead})
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = tx.Rollback(ctx) }()
			return store.StoreEmbedding(ctx, tx, id, w1dFrom, w1dVec())
		}
		if err := write(); err == nil {
			t.Fatal("without a migration a write in a REPEATABLE READ transaction passed the serving space check")
		}
		f.migration("verifying")
		if err := write(); err == nil {
			t.Fatal("with a migration a write in a REPEATABLE READ transaction passed the serving space check")
		}
		// The snapshot of before the first migration: taken while there was
		// none, the write comes after the migration committed (review N2).
		f.reset()
		id = f.block("w1d repeatable read, old snapshot")
		tx, err := pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback(ctx) }()
		var n int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM context_embed_migrations`).Scan(&n); err != nil || n != 0 {
			t.Fatalf("snapshot before the first migration: %d rows, err %v", n, err)
		}
		f.migration("done")
		if err := store.StoreEmbedding(ctx, tx, id, w1dFrom, w1dVec()); err == nil {
			t.Fatalf("a REPEATABLE READ snapshot of before the first migration wrote %q while the column holds %q", w1dFrom, w1dTo)
		}
	})
}
