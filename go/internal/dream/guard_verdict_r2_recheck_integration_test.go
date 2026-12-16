//go:build integration

package dream

import (
	"context"
	"testing"
	"time"

	pgvec "github.com/pgvector/pgvector-go"

	"github.com/GottZ/ctx/internal/blocktype"
	"github.com/GottZ/ctx/internal/guard"
	"github.com/GottZ/ctx/internal/llm"
	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

// TestGuardVerdictR2_B3_OldVerdictGoesWithTheRecheck: a verdict names its
// candidate C. C moves to another scope, N is retitled and checked again by
// the batch, which matches D. A reader of N's scope only must not see the old
// verdict naming C.
func TestGuardVerdictR2_B3_OldVerdictGoesWithTheRecheck(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	set := blocktype.NewRegistry().Snapshot()
	gvSeed(t, pool)
	gvSeam(t, gvLetter("E"))
	gvRun(t, pool)
	if n := gvRead(t, pool, gvNew); n.verdict != guard.VerdictConflict {
		t.Fatalf("setup: N %+v, want a conflict verdict", n)
	}
	sc := "work"
	if _, _, err := store.UpdateBlock(ctx, pool, gvOld, store.UpdateBlockData{Scope: &sc}, []string{"private", "work"}); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE context_blocks SET embedding = $2 WHERE id = $1::uuid`, gvOld, pgvec.NewVector(gvVec(5))); err != nil {
		t.Fatal(err)
	}
	gvInsert(t, pool, gvOther, "private", "Naher Block D", "Anderer Inhalt", gvVec(0), time.Now())
	gvR2Keep(t, pool, gvOther)
	ti := "Messung Guard neu, umbenannt"
	if _, _, err := store.UpdateBlock(ctx, pool, gvNew, store.UpdateBlockData{Title: &ti}, []string{"private"}); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE context_blocks SET embedding = $2, embedding_stale = false WHERE id = $1::uuid`, gvNew, pgvec.NewVector(gvVec(0))); err != nil {
		t.Fatal(err)
	}
	gvR2Batch(t, pool)
	b, err := store.GetBlock(ctx, pool, set, gvNew, []string{"private"}, nil)
	if err != nil || b == nil {
		t.Fatal(err)
	}
	if gv, has := b.Metadata["guard_verdict"]; has {
		t.Fatalf("after the re-check (matched %v) N still carries the old verdict %v", b.Metadata["guard_matched_id"], gv)
	}
}

// TestGuardVerdictR2_B9_NewContentStartsAfresh: a block that failed often and
// waits a long pause is judged soon after its content changes — the counter,
// the pause and the reason go with the old content.
func TestGuardVerdictR2_B9_NewContentStartsAfresh(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	gvSeed(t, pool)
	if _, err := pool.Exec(ctx, `UPDATE context_blocks SET metadata = metadata || '{"guard_verdict_attempts": 9}' WHERE id = $1::uuid`, gvNew); err != nil {
		t.Fatal(err)
	}
	if err := guard.DeferVerdict(ctx, pool, gvNew, 15*time.Minute, "backend", true); err != nil {
		t.Fatal(err)
	}
	c := "Völlig neuer Inhalt, der sofort geprüft werden könnte."
	if _, _, err := store.UpdateBlock(ctx, pool, gvNew, store.UpdateBlockData{Content: &c}, []string{"private"}); err != nil {
		t.Fatal(err)
	}
	if w := gvR2Waiting(t, pool, gvNew); w.attempts != 0 || w.retry != "" || w.deferred != "" {
		t.Errorf("after the content write: %+v — want no counter, pause or reason", w)
	}
	if _, err := pool.Exec(ctx, `UPDATE context_blocks SET embedding = $2, embedding_stale = false WHERE id = $1::uuid`, gvNew, pgvec.NewVector(gvVec(0))); err != nil {
		t.Fatal(err)
	}
	gvR2Batch(t, pool)
	calls := gvR2Seam(t, func(int, string) (*llm.ChatResponse, error) { return gvLetter("F"), nil })
	if st := gvRun(t, pool); st.Picked != 1 || *calls != 1 {
		t.Fatalf("after the content change and the re-check: %+v, %d calls — want the new content judged now", st, *calls)
	}
}
