//go:build integration

package dream

import (
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/blocktype"
	"github.com/GottZ/ctx/internal/llm"
	"github.com/GottZ/ctx/internal/testdb"
)

// From #642 (W4-NERF): the verdict's takeover of a dream guess.

// TestGuardVerdictR4_TheVerdictTakesOverADreamGuess: the pair already has a
// link when the verdict finds an update. A dream guess below the graph's
// gates kept the verdict's link from being written — the pair showed no link,
// and the next dream cycle without the pair swept the guess away. The verdict
// takes a guess over; a person's link and a supersedes guess stay.
func TestGuardVerdictR4_TheVerdictTakesOverADreamGuess(t *testing.T) {
	ctx := context.Background()
	set := blocktype.NewRegistry().Snapshot()
	link := func(t *testing.T, pool *pgxpool.Pool, rel string, raw float64, pinned bool, meta string) {
		t.Helper()
		if _, err := pool.Exec(ctx, `INSERT INTO context_dream_links
				(source_block_id, target_block_id, relationship, confidence, raw_confidence, scope, metadata, pinned)
			VALUES ($1::uuid, $2::uuid, $3, $4::real, $4::real, 'private', $5::jsonb, $6)`, gvNew, gvOld, rel, raw, meta, pinned); err != nil {
			t.Fatal(err)
		}
	}
	t.Run("a weak guess becomes the verdict's link and outlives the next cycle", func(t *testing.T) {
		pool := testdb.SetupTestDB(t)
		gvSeed(t, pool)
		gvInsert(t, pool, gvOther, "private", "Drittes", "Drittes Thema", gvVec(3), time.Now())
		link(t, pool, "topical", 0.3, false, `{}`)
		gvSeam(t, gvLetter("C"))
		gvRun(t, pool)
		if l := gvR3Link(t, pool); l.rel != "topical" || !l.pinned || l.origin != "guard-verdict" {
			t.Fatalf("after an update verdict on a pair with a weak dream guess: %+v — want the verdict's pinned link", l)
		}
		var raw float64
		if err := pool.QueryRow(ctx, `SELECT raw_confidence FROM context_dream_links WHERE source_block_id = $1::uuid AND target_block_id = $2::uuid`, gvNew, gvOld).Scan(&raw); err != nil {
			t.Fatal(err)
		}
		if raw < 0.9 {
			t.Errorf("raw_confidence %v, want the verdict's probability", raw)
		}
		if _, err := WriteLinks(ctx, pool, set, gvNew, "private", 1, []Link{{TargetID: gvOther, Relationship: "topical", Confidence: 0.9}}); err != nil {
			t.Fatal(err)
		}
		if l := gvR3Link(t, pool); !l.found {
			t.Fatalf("the link was swept by the next dream cycle without the pair")
		}
	})
	t.Run("a person's link stays as it is", func(t *testing.T) {
		pool := testdb.SetupTestDB(t)
		gvSeed(t, pool)
		link(t, pool, "causal", 0.4, true, `{"rationale":"von Hand"}`)
		gvSeam(t, gvLetter("C"))
		gvRun(t, pool)
		if l := gvR3Link(t, pool); l.rel != "causal" || !l.pinned || l.origin != "" {
			t.Fatalf("a pinned link after an update verdict: %+v — want it unchanged", l)
		}
		if n := gvRead(t, pool, gvNew); n.status != "clean" || n.verdict != "update" {
			t.Fatalf("N %+v, want kept with the verdict on it", n)
		}
	})
	t.Run("a supersedes guess written during the call stays", func(t *testing.T) {
		pool := testdb.SetupTestDB(t)
		gvSeed(t, pool)
		gvR2Seam(t, func(i int, _ string) (*llm.ChatResponse, error) {
			if i == 1 {
				link(t, pool, "supersedes", 0.9, false, `{}`)
			}
			return gvLetter("C"), nil
		})
		gvRun(t, pool)
		if l := gvR3Link(t, pool); l.rel != "supersedes" || l.pinned {
			t.Fatalf("a supersedes guess after an update verdict: %+v — want it unchanged", l)
		}
	})
}
