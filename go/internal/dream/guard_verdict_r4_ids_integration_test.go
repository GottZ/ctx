//go:build integration

package dream

import (
	"context"
	"strings"
	"testing"

	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

// TestGuardVerdictR4_UpperCaseIDs (review of #641): an id in upper case is
// the same block — batch keep and retry resolve it instead of not_found.
func TestGuardVerdictR4_UpperCaseIDs(t *testing.T) {
	ctx := context.Background()
	scopes := []string{"private"}
	t.Run("keep", func(t *testing.T) {
		pool := testdb.SetupTestDB(t)
		gvSeed(t, pool)
		resolved, skipped, err := store.GuardResolveBatch(ctx, pool, []string{strings.ToUpper(gvNew)}, "keep", scopes)
		if err != nil || len(resolved) != 1 || len(skipped) != 0 {
			t.Fatalf("batch keep of an upper-case id: resolved %+v skipped %+v (%v)", resolved, skipped, err)
		}
	})
	t.Run("retry", func(t *testing.T) {
		pool := testdb.SetupTestDB(t)
		gvSeed(t, pool)
		if _, err := pool.Exec(ctx, `UPDATE context_blocks SET metadata = metadata || '{"guard_verdict_attempts": 16}' WHERE id = $1::uuid`, gvNew); err != nil {
			t.Fatal(err)
		}
		resolved, skipped, err := store.GuardResolveBatch(ctx, pool, []string{strings.ToUpper(gvNew)}, "retry", scopes)
		if err != nil || len(resolved) != 1 || len(skipped) != 0 {
			t.Fatalf("batch retry of an upper-case id: resolved %+v skipped %+v (%v)", resolved, skipped, err)
		}
		if b, err := store.GuardResolve(ctx, pool, strings.ToUpper(gvNew), "retry", scopes); err != nil || b == nil {
			t.Fatalf("single retry of an upper-case id: %v %v", b, err)
		}
	})
}

// TestGuardVerdictR4_AWrappedIDIsNoID (the form of #642): uuid.Parse takes
// any 38 characters for a braced id; "X<id>Y" must stay an invalid id, while
// the braced form names the block.
func TestGuardVerdictR4_AWrappedIDIsNoID(t *testing.T) {
	ctx := context.Background()
	pool := testdb.SetupTestDB(t)
	gvSeed(t, pool)
	wrapped := "X" + gvNew + "Y"
	resolved, skipped, err := store.GuardResolveBatch(ctx, pool, []string{wrapped}, "keep", []string{"private"})
	if err != nil || len(resolved) != 0 || len(skipped) != 1 || skipped[0].Reason != "invalid_id" {
		t.Fatalf("batch keep of %q: resolved %+v skipped %+v (%v) — want invalid_id", wrapped, resolved, skipped, err)
	}
	resolved, _, err = store.GuardResolveBatch(ctx, pool, []string{"{" + gvNew + "}"}, "keep", []string{"private"})
	if err != nil || len(resolved) != 1 {
		t.Fatalf("batch keep of the braced id: resolved %+v (%v) — want the block", resolved, err)
	}
}
