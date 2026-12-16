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
