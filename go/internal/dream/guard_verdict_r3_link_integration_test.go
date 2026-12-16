//go:build integration

package dream

import (
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/blocktype"
	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

type gvR3LinkState struct {
	found     bool
	rel       string
	pinned    bool
	origin    string
	lifecycle string
}

func gvR3Link(t *testing.T, pool *pgxpool.Pool) gvR3LinkState {
	t.Helper()
	var s gvR3LinkState
	if err := pool.QueryRow(context.Background(), `SELECT EXISTS (SELECT 1 FROM context_dream_links WHERE source_block_id = $1::uuid AND target_block_id = $2::uuid),
			COALESCE((SELECT relationship FROM context_dream_links WHERE source_block_id = $1::uuid AND target_block_id = $2::uuid), ''),
			COALESCE((SELECT pinned FROM context_dream_links WHERE source_block_id = $1::uuid AND target_block_id = $2::uuid), false),
			COALESCE((SELECT metadata->>'origin' FROM context_dream_links WHERE source_block_id = $1::uuid AND target_block_id = $2::uuid), ''),
			(SELECT lifecycle_state FROM context_blocks WHERE id = $2::uuid)`, gvNew, gvOld).
		Scan(&s.found, &s.rel, &s.pinned, &s.origin, &s.lifecycle); err != nil {
		t.Fatal(err)
	}
	return s
}

// TestGuardVerdictR3_C2_APersonsConfirmAndAWeakGuessKeepTheLink: the link an
// update or conflict verdict writes gives way to dream's supersedes guess
// only while it is the verdict's own and only for a guess as strong as the
// one that retires a block anywhere else. A person who confirmed the link
// made it theirs ("both hold, C stays valid"): dream does not rewrite it. A
// weak guess leaves the verdict's link as it is, pinned, so the next dream
// cycle without the pair does not sweep it away.
func TestGuardVerdictR3_C2_APersonsConfirmAndAWeakGuessKeepTheLink(t *testing.T) {
	ctx := context.Background()
	set := blocktype.NewRegistry().Snapshot()
	for _, letter := range []string{"C", "E"} {
		t.Run("confirmed by a person, verdict "+letter, func(t *testing.T) {
			pool := testdb.SetupTestDB(t)
			gvSeed(t, pool)
			gvSeam(t, gvLetter(letter))
			gvRun(t, pool)
			if r, err := store.DreamLinkResolve(ctx, pool, gvNew, gvOld, "topical", "confirm", "beide gelten, C bleibt gültig", []string{"private"}); err != nil || r == nil {
				t.Fatalf("confirm: %v %v", r, err)
			}
			if _, err := WriteLinks(ctx, pool, set, gvNew, "private", 1, []Link{{TargetID: gvOld, Relationship: "supersedes", Confidence: 0.95}}); err != nil {
				t.Fatal(err)
			}
			if l := gvR3Link(t, pool); l.rel != "topical" || !l.pinned || l.lifecycle != "knowledge" {
				t.Fatalf("a confirmed verdict link after dream's supersedes guess: %+v — want the person's topical link, C knowledge", l)
			}
		})
	}
	t.Run("weak guess, then a cycle without the pair", func(t *testing.T) {
		pool := testdb.SetupTestDB(t)
		gvSeed(t, pool)
		gvInsert(t, pool, gvOther, "private", "Drittes", "Drittes Thema", gvVec(3), time.Now())
		gvSeam(t, gvLetter("C"))
		gvRun(t, pool)
		if _, err := WriteLinks(ctx, pool, set, gvNew, "private", 1, []Link{{TargetID: gvOld, Relationship: "supersedes", Confidence: 0.3}}); err != nil {
			t.Fatal(err)
		}
		if l := gvR3Link(t, pool); l.rel != "topical" || !l.pinned || l.origin != "guard-verdict" || l.lifecycle != "knowledge" {
			t.Fatalf("after a weak supersedes guess: %+v — want the verdict's link unchanged", l)
		}
		if _, err := WriteLinks(ctx, pool, set, gvNew, "private", 1, []Link{{TargetID: gvOther, Relationship: "topical", Confidence: 0.9}}); err != nil {
			t.Fatal(err)
		}
		if l := gvR3Link(t, pool); !l.found {
			t.Fatalf("the verdict's link was swept by the next dream cycle without the pair")
		}
	})
	t.Run("strong guess still takes the verdict's link over", func(t *testing.T) {
		pool := testdb.SetupTestDB(t)
		gvSeed(t, pool)
		gvSeam(t, gvLetter("C"))
		gvRun(t, pool)
		if _, err := WriteLinks(ctx, pool, set, gvNew, "private", 1, []Link{{TargetID: gvOld, Relationship: "supersedes", Confidence: 0.95}}); err != nil {
			t.Fatal(err)
		}
		if l := gvR3Link(t, pool); l.rel != "supersedes" || l.pinned || l.lifecycle != "snapshot" {
			t.Fatalf("after a strong supersedes guess: %+v — want dream's supersedes, unpinned, C retired", l)
		}
	})
}
