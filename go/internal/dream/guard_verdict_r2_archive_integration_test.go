//go:build integration

package dream

import (
	"context"
	"testing"

	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

// TestGuardVerdictR2_B10_APersonsArchiveIsNoVerdictArchive: a block the
// verdict kept and a person then archived through guard-resolve is not one of
// the verdict's archives — not listed, not counted, not brought back by a
// batch keep over the list.
func TestGuardVerdictR2_B10_APersonsArchiveIsNoVerdictArchive(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	gvSeed(t, pool)
	gvSeam(t, gvLetter("F"))
	gvRun(t, pool)
	if _, err := store.GuardResolve(ctx, pool, gvNew, "archive", []string{"private"}); err != nil {
		t.Fatal(err)
	}
	scopes := []string{"private"}
	st, err := store.GetGuardStats(ctx, pool, scopes)
	if err != nil {
		t.Fatal(err)
	}
	for _, status := range []string{"archived_dup", "archived_verdict"} {
		l, err := store.GuardList(ctx, pool, scopes, "", status, nil, 50)
		if err != nil {
			t.Fatal(err)
		}
		if len(l) != 0 {
			t.Errorf("guard list %s shows a person's archive: %+v", status, l)
		}
	}
	if st.VerdictArchived != 0 {
		t.Errorf("verdict_archived = %d, want 0 (a person archived it)", st.VerdictArchived)
	}
	if _, _, err := store.GuardResolveBatch(ctx, pool, []string{gvNew}, "keep", scopes); err != nil {
		t.Fatal(err)
	}
	if n := gvRead(t, pool, gvNew); !n.archived {
		t.Fatalf("a batch keep brought back a person's archive: %+v", n)
	}
}
