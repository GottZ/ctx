//go:build integration

// Issue #227, store side: store.UpdateBlock turns the 23505 of
// uq_context_category_title_scope into *BlockIdentityTakenError and names the
// holder only within the caller's write scopes. The handler test
// (handler/update_identity_conflict_integration_test.go) covers the surfaces;
// this one pins the scope bound of the holder read, which no surface can reach
// because every surface refuses a move into a scope it may not write before the
// store runs.
//
// Run with:
//
//	go test -tags=integration ./internal/store/ -run TestUpdateBlockIdentityTaken -count=1 -v
package store_test

import (
	"context"
	"errors"
	"testing"

	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

func TestUpdateBlockIdentityTaken(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()

	upsert := func(t *testing.T, category, title, scope string) *store.Block {
		t.Helper()
		b, err := store.UpsertBlock(ctx, pool, category, title, "body of "+title, nil, nil, scope, true, store.SensitivityWrite{}, "")
		if err != nil {
			t.Fatalf("upsert %s/%s@%s: %v", category, title, scope, err)
		}
		return b
	}
	strptr := func(s string) *string { return &s }

	t.Run("holder in a write scope is named", func(t *testing.T) {
		// Two archived twins hold the same identity before the live holder
		// does (the index is partial, so archiving frees it): the holder read
		// has to name the active block, which is the only one `get` returns.
		for range 2 {
			twin := upsert(t, "i227-c", "same", "private")
			if _, err := store.DeleteBlock(ctx, pool, twin.ID, []string{"private"}); err != nil {
				t.Fatalf("archive twin: %v", err)
			}
		}
		holder := upsert(t, "i227-c", "same", "private")
		mover := upsert(t, "i227-b", "same", "private")
		_, _, err := store.UpdateBlock(ctx, pool, mover.ID, store.UpdateBlockData{Category: strptr("i227-c")}, []string{"private"})
		var taken *store.BlockIdentityTakenError
		if !errors.As(err, &taken) {
			t.Fatalf("err = %v, want *BlockIdentityTakenError", err)
		}
		if taken.ConflictID != holder.ID {
			t.Errorf("ConflictID = %q, want the holder %s", taken.ConflictID, holder.ID)
		}
	})

	t.Run("source row moved after the refusal names no holder of another identity", func(t *testing.T) {
		// The holder read runs after the rollback. Between the two, another
		// writer moves the source row from alpha to beta; the read must not
		// combine beta with the refused title and name beta's block, because
		// the collision was in alpha.
		alphaHolder := upsert(t, "i227-alpha", "taken", "private")
		betaHolder := upsert(t, "i227-beta", "taken", "private")
		src := upsert(t, "i227-alpha", "free", "private")
		data := store.UpdateBlockData{Title: strptr("taken")}
		_, _, err := store.UpdateBlock(ctx, pool, src.ID, data, []string{"private"})
		var taken *store.BlockIdentityTakenError
		if !errors.As(err, &taken) || taken.ConflictID != alphaHolder.ID {
			t.Fatalf("refused rename: err = %v, want *BlockIdentityTakenError naming %s", err, alphaHolder.ID)
		}
		if _, _, err := store.UpdateBlock(ctx, pool, src.ID, store.UpdateBlockData{Category: strptr("i227-beta")}, []string{"private"}); err != nil {
			t.Fatalf("concurrent move of the source row: %v", err)
		}
		got := store.BlockIdentityHolderForTest(ctx, pool, src.ID, data, []string{"private"}, store.RefusedKeyForTest(taken))
		if got == betaHolder.ID {
			t.Fatalf("holder read named %s, a block of the identity (i227-beta, taken) — the refused identity was (i227-alpha, taken)", got)
		}
		if got != "" && got != alphaHolder.ID {
			t.Fatalf("holder read named %s, want empty or the alpha holder %s", got, alphaHolder.ID)
		}
	})

	t.Run("a key of other columns names no holder", func(t *testing.T) {
		// The refused key and the identity of the block found list the same three
		// values, each in the order of its own index: scope private and category
		// elsewhere were refused, the block found has category private in scope
		// elsewhere.
		holder := upsert(t, "elsewhere", "elsewhere", "private")
		other := upsert(t, "private", "elsewhere", "elsewhere")
		src := upsert(t, "elsewhere", "free", "private")
		data := store.UpdateBlockData{Title: strptr("elsewhere")}
		_, _, err := store.UpdateBlock(ctx, pool, src.ID, data, []string{"private"})
		var taken *store.BlockIdentityTakenError
		if !errors.As(err, &taken) || taken.ConflictID != holder.ID {
			t.Fatalf("refused rename: err = %v, want *BlockIdentityTakenError naming %s", err, holder.ID)
		}
		if _, _, err := store.UpdateBlock(ctx, pool, src.ID, store.UpdateBlockData{Category: strptr("private"), Scope: strptr("elsewhere")}, []string{"private"}); err != nil {
			t.Fatalf("concurrent move of the source row: %v", err)
		}
		if got := store.BlockIdentityHolderForTest(ctx, pool, src.ID, data, []string{"private", "elsewhere"}, store.RefusedKeyForTest(taken)); got != "" {
			t.Fatalf("holder read named %s (the other block is %s), want none: the refused key is %q", got, other.ID, store.RefusedKeyForTest(taken))
		}
		// The index the identity had before migration 210 lists its columns in
		// another order, and its key names the holder as well.
		legacy := "Key (category, title, scope)=(private, elsewhere, elsewhere) already exists."
		if got := store.BlockIdentityHolderForTest(ctx, pool, src.ID, data, []string{"elsewhere"}, legacy); got != other.ID {
			t.Fatalf("holder read named %q for the key of the former index, want %s", got, other.ID)
		}
	})

	t.Run("holder outside the write scopes is not named", func(t *testing.T) {
		// The store does not gate the target scope of a move (the surfaces
		// do); the holder read must still not name a block of a scope the
		// caller cannot write.
		upsert(t, "i227-x", "foreign", "elsewhere")
		mover := upsert(t, "i227-x", "foreign", "private")
		_, _, err := store.UpdateBlock(ctx, pool, mover.ID, store.UpdateBlockData{Scope: strptr("elsewhere")}, []string{"private"})
		var taken *store.BlockIdentityTakenError
		if !errors.As(err, &taken) {
			t.Fatalf("err = %v, want *BlockIdentityTakenError", err)
		}
		if taken.ConflictID != "" {
			t.Errorf("ConflictID = %q, want empty: the holder lies outside the write scopes", taken.ConflictID)
		}
	})
}
