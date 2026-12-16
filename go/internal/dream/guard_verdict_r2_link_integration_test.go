//go:build integration

package dream

import (
	"context"
	"testing"

	"github.com/GottZ/ctx/internal/blocktype"
	"github.com/GottZ/ctx/internal/testdb"
)

// TestGuardVerdictR2_B7_DreamStillFindsTheUpdate: the link an update verdict
// writes does not keep dream from classifying the pair as supersedes later.
func TestGuardVerdictR2_B7_DreamStillFindsTheUpdate(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	set := blocktype.NewRegistry().Snapshot()
	gvSeed(t, pool)
	gvSeam(t, gvLetter("C"))
	gvRun(t, pool)
	if w, err := WriteLinks(ctx, pool, set, gvNew, "private", 1, []Link{{TargetID: gvOld, Relationship: "supersedes", Confidence: 0.95}}); w != 1 || err != nil {
		t.Fatalf("WriteLinks: %d %v", w, err)
	}
	var rel, life string
	var pinned bool
	if err := pool.QueryRow(ctx, `SELECT l.relationship, l.pinned, c.lifecycle_state FROM context_dream_links l
		JOIN context_blocks c ON c.id = l.target_block_id WHERE l.source_block_id = $1::uuid AND l.target_block_id = $2::uuid`, gvNew, gvOld).
		Scan(&rel, &pinned, &life); err != nil {
		t.Fatal(err)
	}
	if rel != "supersedes" || pinned {
		t.Fatalf("after an update verdict and dream's supersedes guess: link %s pinned=%v (C %s) — want dream's supersedes, unpinned", rel, pinned, life)
	}
}
