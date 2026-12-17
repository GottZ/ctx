//go:build integration

package dream

import (
	"context"
	"testing"

	"github.com/GottZ/ctx/internal/blocktype"
	"github.com/GottZ/ctx/internal/guard"
	"github.com/GottZ/ctx/internal/testdb"
)

// From #642 (W4-NERF), second commit.

// TestGuardVerdictR4_TheLinkKeepsToTheTypesLinkClasses: the verdict's link is
// a topical dream link. A type whose dream.link_classes leave topical out
// gets none — as from dream itself — and the verdict stands on the block.
func TestGuardVerdictR4_TheLinkKeepsToTheTypesLinkClasses(t *testing.T) {
	for _, tc := range []struct {
		name    string
		classes []string
		linked  bool
	}{
		{"all classes", nil, true},
		{"topical among them", []string{"causal", "topical"}, true},
		{"causal only", []string{"causal"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pool := testdb.SetupTestDB(t)
			ctx := context.Background()
			gvSeed(t, pool)
			set, err := blocktype.NewSet([]blocktype.Policy{{
				Name: "knowledge", Scope: "_global", Builtin: true, IsDefault: true,
				Retrieval: blocktype.RetrievalPolicy{Kind: blocktype.RetrievalFullPass},
				Dream:     blocktype.DreamPolicy{Linkable: true, LinkClasses: tc.classes},
			}})
			if err != nil {
				t.Fatal(err)
			}
			bl, err := guard.LoadVerdictBlocks(ctx, pool, []string{gvNew, gvOld})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := guard.ApplyVerdict(ctx, pool, set, guard.VerdictPlan{BlockID: gvNew, Block: bl[gvNew].State(), ContentHash: bl[gvNew].ContentHash, Archive: -1,
				Pairs: []guard.PairVerdict{{CandidateID: gvOld, Candidate: bl[gvOld].State(), Similarity: 1, Verdict: guard.VerdictUpdate,
					Action: guard.VerdictActionLink, Source: guard.VerdictSourceLLM, Detail: map[string]any{"p": 0.99}}}}); err != nil {
				t.Fatal(err)
			}
			if l := gvR3Link(t, pool); l.found != tc.linked {
				t.Fatalf("link_classes %v: link %+v, want written=%v", tc.classes, l, tc.linked)
			}
			if n := gvRead(t, pool, gvNew); n.status != "clean" || n.verdict != "update" {
				t.Fatalf("N %+v, want kept with the verdict on it", n)
			}
		})
	}
}
