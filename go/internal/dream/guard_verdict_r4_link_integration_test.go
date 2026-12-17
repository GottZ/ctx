//go:build integration

package dream

import (
	"context"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/blocktype"
	"github.com/GottZ/ctx/internal/testdb"
)

// TestGuardVerdictR4_F4_TheVerdictPinsAWeakDreamLink: dream wrote a weak
// topical link N→C first; the verdict then says update. The verdict pins the
// row and marks it as its own, so the next dream cycle without the pair does
// not sweep the only link away.
func TestGuardVerdictR4_F4_TheVerdictPinsAWeakDreamLink(t *testing.T) {
	ctx := context.Background()
	set := blocktype.NewRegistry().Snapshot()
	{
		pool := testdb.SetupTestDB(t)
		gvSeed(t, pool)
		gvInsert(t, pool, gvOther, "private", "Drittes", "Drittes Thema", gvVec(3), time.Now())
		if _, err := WriteLinks(ctx, pool, set, gvNew, "private", 1, []Link{{TargetID: gvOld, Relationship: "topical", Confidence: 0.3}}); err != nil {
			t.Fatal(err)
		}
		gvSeam(t, gvLetter("C"))
		gvRun(t, pool)
		if l := gvR3Link(t, pool); !l.pinned || l.origin != "guard-verdict" {
			t.Fatalf("after the update verdict: %+v — want the row pinned as the verdict's", l)
		}
		if _, err := WriteLinks(ctx, pool, set, gvNew, "private", 1, []Link{{TargetID: gvOther, Relationship: "topical", Confidence: 0.9}}); err != nil {
			t.Fatal(err)
		}
		if l := gvR3Link(t, pool); !l.found {
			t.Fatalf("the next dream cycle without the pair swept the verdict's link")
		}
	}
}
