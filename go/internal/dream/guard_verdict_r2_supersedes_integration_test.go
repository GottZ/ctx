//go:build integration

package dream

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	pgvec "github.com/pgvector/pgvector-go"

	"github.com/GottZ/ctx/internal/blocktype"
	"github.com/GottZ/ctx/internal/guard"
	"github.com/GottZ/ctx/internal/llm"
	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

// TestGuardVerdictR2_B4_ACorrectionIsNeverArchived: a block with an outgoing
// supersedes link is never archived — neither when the model calls it
// contained in a third block Z (the archive would restore the block it
// corrects), nor when the link appears while the model is asked, written by
// dream and, in the second form, confirmed by a person.
func TestGuardVerdictR2_B4_ACorrectionIsNeverArchived(t *testing.T) {
	t.Run("contained in a third block", func(t *testing.T) {
		pool := testdb.SetupTestDB(t)
		ctx := context.Background()
		set := blocktype.NewRegistry().Snapshot()
		t0 := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
		xv := gvVec(0)
		xv[0], xv[1] = 0.96, 0.28
		gvInsert(t, pool, gvOld, "private", "Serverstatus", "Alle Server grün.", xv, t0)
		gvInsert(t, pool, gvOther, "private", "Protokoll Störung", "Alle Server ausgefallen, siehe Ticket.", gvVec(0), t0.Add(time.Minute))
		nb, err := store.UpsertBlockSupersedes(ctx, pool, "learnings", "Serverstatus (Korrektur)", "Alle Server ausgefallen.", nil, nil, "private", true,
			store.SensitivityWrite{Value: "internal", Manual: true}, "knowledge", store.SupersedesDeclaration{TargetID: gvOld, Types: set})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, `UPDATE context_blocks SET embedding = $2 WHERE id = $1::uuid`, nb.ID, pgvec.NewVector(gvVec(0))); err != nil {
			t.Fatal(err)
		}
		gvR2Batch(t, pool)
		gvR2Keep(t, pool, gvOld, gvOther)
		gvR2Seam(t, func(int, string) (*llm.ChatResponse, error) { return gvLetter("B"), nil })
		st := gvRun(t, pool)
		var sup, life string
		if err := pool.QueryRow(ctx, `SELECT COALESCE(superseded_by::text, ''), lifecycle_state FROM context_blocks WHERE id = $1::uuid`, gvOld).Scan(&sup, &life); err != nil {
			t.Fatal(err)
		}
		n := gvRead(t, pool, nb.ID)
		if n.archived || sup != nb.ID || life != "snapshot" {
			t.Fatalf("correction N %+v (stats %+v); X.superseded_by %q, lifecycle %s — want N kept and X still replaced by N", n, st, sup, life)
		}
		if n.status != "clean" {
			t.Errorf("N's status %q, want clean (judged, kept)", n.status)
		}
	})
	for _, confirm := range []bool{false, true} {
		t.Run(fmt.Sprintf("link appears during the call, confirmed=%v", confirm), func(t *testing.T) {
			pool := testdb.SetupTestDB(t)
			ctx := context.Background()
			set := blocktype.NewRegistry().Snapshot()
			gvSeed(t, pool)
			gvR2Seam(t, func(i int, _ string) (*llm.ChatResponse, error) {
				if i == 1 {
					w, err := WriteLinks(ctx, pool, set, gvNew, "private", 1, []Link{{TargetID: gvOld, Relationship: "supersedes", Confidence: 0.95}})
					if w != 1 || err != nil {
						t.Errorf("WriteLinks: %d %v", w, err)
					}
					if confirm {
						if _, err := store.DreamLinkResolve(ctx, pool, gvNew, gvOld, "supersedes", "confirm", "geprüft", []string{"private"}); err != nil {
							t.Errorf("confirm: %v", err)
						}
					}
				}
				return gvLetter("A"), nil
			})
			st := gvRun(t, pool)
			if n := gvRead(t, pool, gvNew); n.archived {
				t.Fatalf("N archived against the block its supersedes link replaces: %+v (stats %+v)", n, st)
			}
		})
	}
}

// TestGuardVerdictR2_B8_NoDeadlockWithADreamBatch: a dream batch holds the new
// link row N→C and waits for C; the verdict of the same pair, writing its
// link, must not hold C against it.
func TestGuardVerdictR2_B8_NoDeadlockWithADreamBatch(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	set := blocktype.NewRegistry().Snapshot()
	gvSeed(t, pool)
	bl, err := guard.LoadVerdictBlocks(ctx, pool, []string{gvNew, gvOld})
	if err != nil {
		t.Fatal(err)
	}
	plan := guard.VerdictPlan{BlockID: gvNew, Block: bl[gvNew].State(), ContentHash: bl[gvNew].ContentHash, Archive: -1,
		Pairs: []guard.PairVerdict{{CandidateID: gvOld, Candidate: bl[gvOld].State(), Similarity: 1, Verdict: guard.VerdictUpdate,
			Action: guard.VerdictActionLink, Source: guard.VerdictSourceLLM, Detail: map[string]any{}}}}
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	if err := store.LockSupersedesGuesses(ctx, tx, "private"); err != nil {
		t.Fatal(err)
	}
	if err := store.ShareSupersedesScope(ctx, tx, "private"); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO context_dream_links (source_block_id, target_block_id, relationship, confidence, raw_confidence, scope)
		VALUES ($1::uuid, $2::uuid, 'supersedes', 0.95, 0.95, 'private')`, gvNew, gvOld); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { _, err := guard.ApplyVerdict(ctx, pool, set, plan); done <- err }()
	time.Sleep(1500 * time.Millisecond)
	_, derr := store.ReconcileSupersedesTargets(ctx, tx, []string{gvOld}, gvNew)
	var cerr error
	if derr == nil {
		cerr = tx.Commit(ctx)
	}
	verr := <-done
	for _, e := range []error{derr, cerr, verr} {
		if e != nil && strings.Contains(e.Error(), "40P01") {
			t.Fatalf("deadlock: dream reconcile %v, commit %v, verdict %v", derr, cerr, verr)
		}
	}
	if derr != nil || cerr != nil {
		t.Fatalf("dream batch: reconcile %v, commit %v", derr, cerr)
	}
}
