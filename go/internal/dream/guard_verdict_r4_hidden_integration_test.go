//go:build integration

package dream

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/blocktype"
	"github.com/GottZ/ctx/internal/guard"
	"github.com/GottZ/ctx/internal/llm"
	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

// Review of the C1–C6 wave (F1–F4): each test drives the verdict pass on the
// production path and fails on the state the review found.
//
//	go test -tags=integration ./internal/dream/ -run TestGuardVerdictR4 -count=1 -v

const gvR4D = "019f0000-0000-7000-8000-0000000000d1"

// The two ways a supersedes link D→C hides C on the query side
// (dream.SupersedesMap) while C carries no superseded_by.
var gvR4HideKinds = []string{"dream guess raw 0.9 weighted 0.675", "weak guess confirmed by a person"}

// gvR4Hide writes the link: a dream guess at raw 0.9 from a source of
// quality 0.75 (weighted 0.675, below the reconcile's 0.7), or a weak guess
// (0.5) a person confirmed (pinned).
func gvR4Hide(t *testing.T, pool *pgxpool.Pool, kind string) {
	t.Helper()
	ctx := context.Background()
	set := blocktype.NewRegistry().Snapshot()
	quality, conf := 0.75, 0.9
	if kind != gvR4HideKinds[0] {
		quality, conf = 1.0, 0.5
	}
	if _, err := WriteLinks(ctx, pool, set, gvR4D, "private", quality, []Link{{TargetID: gvOld, Relationship: "supersedes", Confidence: conf}}); err != nil {
		t.Fatal(err)
	}
	if kind != gvR4HideKinds[0] {
		if r, err := store.DreamLinkResolve(ctx, pool, gvR4D, gvOld, "supersedes", "confirm", "D ersetzt C", []string{"private"}); err != nil || r == nil {
			t.Fatalf("confirm: %v %v", r, err)
		}
	}
	m, _, err := SupersedesMap(ctx, pool, []string{gvOld})
	if err != nil {
		t.Fatal(err)
	}
	var unset bool
	if err := pool.QueryRow(ctx, `SELECT superseded_by IS NULL FROM context_blocks WHERE id = $1::uuid`, gvOld).Scan(&unset); err != nil {
		t.Fatal(err)
	}
	if len(m[gvOld]) == 0 || !unset {
		t.Fatalf("setup (%s): SupersedesMap(C) = %v, superseded_by unset %v — want C hidden by the link alone", kind, m[gvOld], unset)
	}
}

// TestGuardVerdictR4_F1_ALinkThatHidesCBarsTheArchive: C "port 8080", D
// "9090" replaces C through a link the query honours, C's superseded_by
// stays empty; N "8080" comes later and the model calls N and C the same.
// Whoever asks for the port sees D and not C; archived, N would be gone. C
// counts as superseded for the verdict by the same definition the query
// uses (store.SupersededSQL): no candidate when the link stands before the
// pass, an archive kept when it appears while the model is asked.
func TestGuardVerdictR4_F1_ALinkThatHidesCBarsTheArchive(t *testing.T) {
	t0 := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	for _, kind := range gvR4HideKinds {
		for _, during := range []bool{false, true} {
			name := kind + ", before the pass"
			if during {
				name = kind + ", during the call"
			}
			t.Run(name, func(t *testing.T) {
				pool := testdb.SetupTestDB(t)
				ctx := context.Background()
				gvInsert(t, pool, gvOld, "private", "Port des Dienstes", "Der Dienst lauscht auf Port 8080.", gvVec(0), t0)
				gvInsert(t, pool, gvR4D, "private", "Port des Dienstes geändert", "Der Dienst lauscht auf Port 9090.", gvVec(7), t0.Add(time.Hour))
				if !during {
					gvR4Hide(t, pool, kind)
				}
				gvInsert(t, pool, gvNew, "private", "Port zurückgestellt", "Port des Dienstes: 8080.", gvVec(0), t0.Add(48*time.Hour))
				gvR2Batch(t, pool)
				gvR2Keep(t, pool, gvOld, gvR4D)
				calls := gvR2Seam(t, func(i int, _ string) (*llm.ChatResponse, error) {
					if i == 1 && during {
						gvR4Hide(t, pool, kind)
					}
					return gvLetter("A"), nil
				})
				st := gvRun(t, pool)
				if n := gvRead(t, pool, gvNew); n.archived {
					t.Fatalf("N archived against C, which the query hides behind D: N %+v, stats %+v, %d calls", n, st, *calls)
				}
				if !during && *calls != 0 {
					t.Errorf("C, hidden behind D, was judged as a candidate: %d calls", *calls)
				}
				if during {
					var why string
					if err := pool.QueryRow(ctx, `SELECT COALESCE(string_agg(metadata->>'not_archived', ','), '') FROM context_write_log
						WHERE block_id = $1::uuid AND decision LIKE 'verdict_%'`, gvNew).Scan(&why); err != nil {
						t.Fatal(err)
					}
					if !strings.Contains(why, "candidate_superseded") {
						t.Errorf("write log not_archived = %q, want candidate_superseded", why)
					}
				}
			})
		}
	}
}

// TestGuardVerdictR4_F1_ALinkInFlightIsWaitedFor: a dream batch with a
// supersedes guess D→C is in flight (its guess lock held, the link row
// inserted, not committed) when the verdict writes an archive of N against
// C. The verdict waits for the batch and then sees C hidden: N is kept with
// the reason, not archived and not left stale.
func TestGuardVerdictR4_F1_ALinkInFlightIsWaitedFor(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	set := blocktype.NewRegistry().Snapshot()
	t0 := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	gvInsert(t, pool, gvOld, "private", "Port des Dienstes", "Der Dienst lauscht auf Port 8080.", gvVec(0), t0)
	gvInsert(t, pool, gvR4D, "private", "Port des Dienstes geändert", "Der Dienst lauscht auf Port 9090.", gvVec(7), t0.Add(time.Hour))
	gvInsert(t, pool, gvNew, "private", "Port zurückgestellt", "Port des Dienstes: 8080.", gvVec(0), t0.Add(48*time.Hour))
	gvR2Batch(t, pool)
	gvR2Keep(t, pool, gvOld, gvR4D)
	bl, err := guard.LoadVerdictBlocks(ctx, pool, []string{gvNew, gvOld})
	if err != nil {
		t.Fatal(err)
	}
	plan := guard.VerdictPlan{BlockID: gvNew, Block: bl[gvNew].State(), ContentHash: bl[gvNew].ContentHash, Archive: 0,
		Pairs: []guard.PairVerdict{{CandidateID: gvOld, Candidate: bl[gvOld].State(), Similarity: 1, Verdict: guard.VerdictSame,
			Action: guard.VerdictActionArchive, Source: guard.VerdictSourceLLM, Detail: map[string]any{}}}}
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
		VALUES ($1::uuid, $2::uuid, 'supersedes', 0.675, 0.9, 'private')`, gvR4D, gvOld); err != nil {
		t.Fatal(err)
	}
	type result struct {
		archived bool
		err      error
	}
	done := make(chan result, 1)
	go func() {
		a, err := guard.ApplyVerdict(ctx, pool, set, plan)
		done <- result{a, err}
	}()
	time.Sleep(1500 * time.Millisecond)
	select {
	case r := <-done:
		t.Fatalf("the verdict did not wait for the dream batch in flight: archived %v, err %v", r.archived, r.err)
	default:
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	r := <-done
	if r.err != nil || r.archived {
		t.Fatalf("after the dream batch committed: archived %v, err %v — want N kept against the hidden C", r.archived, r.err)
	}
	if n := gvRead(t, pool, gvNew); n.archived || n.status != "clean" {
		t.Fatalf("N: %+v, want kept and judged", n)
	}
}
