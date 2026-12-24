//go:build integration

package dream

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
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

// gvReplaces makes N the source of a supersedes link to id.
func gvReplaces(t *testing.T, pool *pgxpool.Pool, id string) {
	t.Helper()
	if _, err := pool.Exec(context.Background(), `INSERT INTO context_dream_links (source_block_id, target_block_id, relationship, confidence, raw_confidence, scope)
		VALUES ($1::uuid, $2::uuid, 'supersedes', 0.95, 0.95, 'private')`, gvNew, id); err != nil {
		t.Error(err)
	}
}

// TestGuardVerdictR2_ABarredArchiveJudgesTheOthers: the pass ends at the
// candidate whose verdict archives the block. Where that archive is barred the
// block stays, and it was written clean with no word on its other candidates:
// an update among them got no link. A block that replaces another one is known
// to stay and is judged against all of them; one whose archive falls after the
// others were left out is read again.
func TestGuardVerdictR2_ABarredArchiveJudgesTheOthers(t *testing.T) {
	const x = "019f0000-0000-7000-8000-0000000000a5" // no candidate of N
	for name, during := range map[string]string{
		"N replaces another block":               "",
		"N comes to replace one during the call": "link",
		"C is replaced during the call":          "pointer",
	} {
		t.Run(name, func(t *testing.T) {
			pool := testdb.SetupTestDB(t)
			ctx := context.Background()
			gvSeed(t, pool)
			third := gvVec(0)
			third[1] = 0.2 // cosine 0.98 to N, behind C's 1
			gvInsert(t, pool, gvOther, "private", "Messung Dritte", "DRITTER Inhalt.", third, time.Date(2026, 12, 1, 13, 0, 0, 0, time.UTC))
			gvInsert(t, pool, x, "private", "Etwas anderes", "Ein Text ohne Bezug.", gvVec(9), time.Date(2026, 12, 1, 11, 0, 0, 0, time.UTC))
			gvR2Batch(t, pool)
			gvKeep(t, pool, gvOther, x)
			replace := func() { gvReplaces(t, pool, x) }
			if during == "" {
				replace()
			}
			gvR2Seam(t, func(i int, user string) (*llm.ChatResponse, error) {
				if i == 1 && during == "link" {
					replace()
				}
				if i == 1 && during == "pointer" {
					if _, err := pool.Exec(ctx, `UPDATE context_blocks SET superseded_by = $2::uuid WHERE id = $1::uuid`, gvOld, x); err != nil {
						t.Error(err)
					}
				}
				if strings.Contains(user, "DRITTER Inhalt.") {
					return gvLetter("C"), nil // an update of the third
				}
				return gvLetter("A"), nil // the same as C, the nearest
			})
			if st := gvRun(t, pool); during == "pointer" {
				if n := gvRead(t, pool, gvNew); st.Stale != 1 || n.status != "needs_review" {
					t.Fatalf("%+v, N %+v; want N read again", st, n)
				}
				gvR2Due(t, pool, gvNew)
				gvRun(t, pool)
			}
			if n := gvRead(t, pool, gvNew); n.archived || n.status != "clean" {
				t.Errorf("N: %+v, want it live and clean", n)
			}
			var nearest, other string
			var links int
			audit := `COALESCE((SELECT decision || ' ' || COALESCE(metadata->>'not_archived', '') FROM context_write_log
				WHERE block_id = $1::uuid AND matched_block_id = %s::uuid AND starts_with(decision, 'verdict_')), '')`
			if err := pool.QueryRow(ctx, fmt.Sprintf(`SELECT `+audit+`, `+audit+`, (SELECT count(*)::int FROM context_dream_links
				WHERE source_block_id = $1::uuid AND target_block_id = $3::uuid AND pinned)`, "$2", "$3"), gvNew, gvOld, gvOther).Scan(&nearest, &other, &links); err != nil {
				t.Fatal(err)
			}
			if want := map[bool]string{true: "", false: "verdict_same supersedes"}[during == "pointer"]; nearest != want {
				t.Errorf("the nearest candidate's audit %q, want %q", nearest, want)
			}
			if other != "verdict_update " || links != 1 {
				t.Errorf("the less similar candidate: audit %q and %d links, want verdict_update and 1", other, links)
			}
		})
	}
}

// TestGuardVerdictR2_AnArchiveBarredAtTheWrite: a plan that left candidates out
// because the block would be archived is no verdict on a block that is not.
func TestGuardVerdictR2_AnArchiveBarredAtTheWrite(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	gvSeed(t, pool)
	bl, err := guard.LoadVerdictBlocks(ctx, pool, []string{gvNew, gvOld})
	if err != nil {
		t.Fatal(err)
	}
	gvReplaces(t, pool, gvOld)
	for _, unasked := range []bool{true, false} {
		archived, err := guard.ApplyVerdict(ctx, pool, blocktype.NewRegistry().Snapshot(), guard.VerdictPlan{
			BlockID: gvNew, Block: bl[gvNew].State(), ContentHash: bl[gvNew].ContentHash, Unasked: unasked,
			Pairs: []guard.PairVerdict{{CandidateID: gvOld, Candidate: bl[gvOld].State(), Similarity: 1, Verdict: guard.VerdictSame,
				Action: guard.VerdictActionArchive, Source: guard.VerdictSourceLLM, Detail: map[string]any{}}},
		})
		if archived || errors.Is(err, guard.ErrVerdictStale) != unasked || (err != nil && !unasked) {
			t.Errorf("candidates left out %t: archived %t, %v", unasked, archived, err)
		}
	}
}

// TestGuardVerdictR2_ABlockThatReplacesAnotherWaitsForEveryCandidate: such a
// block is judged against all its candidates, so one that cannot be asked holds
// it back as it holds every block that stays, and a type that is flagged and not
// archived is settled at its first candidate as before.
func TestGuardVerdictR2_ABlockThatReplacesAnotherWaitsForEveryCandidate(t *testing.T) {
	const x = "019f0000-0000-7000-8000-0000000000a5" // no candidate of N
	seed := func(t *testing.T, candidates func(*testing.T, *pgxpool.Pool)) *pgxpool.Pool {
		t.Helper()
		pool := testdb.SetupTestDB(t)
		candidates(t, pool)
		gvInsert(t, pool, x, "private", "Etwas anderes", "Ein Text ohne Bezug.", gvVec(9), time.Date(2026, 12, 1, 11, 0, 0, 0, time.UTC))
		gvReplaces(t, pool, x)
		return pool
	}
	waits := func(t *testing.T, pool *pgxpool.Pool, st GuardVerdictStats, calls, want int, reason guard.VerdictDeferReason) {
		t.Helper()
		if n, w := gvRead(t, pool, gvNew), gvR2Waiting(t, pool, gvNew); st.Deferred != 1 || calls != want || n.status != "needs_review" || n.verdict != "" || w.deferred != string(reason) {
			t.Errorf("%+v, %d calls, N %+v, its wait %+v; want it unjudged after %d calls, %s", st, calls, n, w, want, reason)
		}
	}

	// The text of one candidate settles no block that stays: the window of the
	// other one is looked at before a model is asked.
	t.Run("the same text beside a candidate no window holds", func(t *testing.T) {
		pool := seed(t, gvR5TwoCandidates)
		gvKeepWrite(t, pool, "Für qwen liegt die Schwelle bei 0,97, gemessen am 2. Dezember.", "Messung Guard  qwen")
		calls := gvLongSeam(t, gvSays("F"))
		waits(t, pool, gvLongRun(t, pool, windowRouter(8192)), len(*calls), 0, guard.VerdictDeferNoBackend)
		gvR2Due(t, pool, gvNew)
		if st := gvLongRun(t, pool, windowRouter(393216)); st.Kept != 1 || len(*calls) != 1 {
			t.Errorf("a window that holds both: %+v, %d calls; want N judged against the other candidate", st, len(*calls))
		}
		if n := gvRead(t, pool, gvNew); n.archived || n.status != "clean" {
			t.Errorf("N: %+v, want it live and clean", n)
		}
	})
	t.Run("the row is lost behind the archive verdict", func(t *testing.T) {
		pool := seed(t, gvR5LastCandidateLarge)
		r := windowRouter(393216)
		calls := gvLongSeam(t, func(string) (*llm.ChatResponse, error) {
			r.Pool.SeedSnapshotForTest(slices.Clone(windowRouter(8192).Pool.Snapshot()))
			return gvLetter("A"), nil
		})
		st := gvLongRun(t, pool, r)
		waits(t, pool, st, len(*calls), 2, guard.VerdictDeferNoBackend)
	})
	t.Run("the call behind the archive verdict fails", func(t *testing.T) {
		pool := seed(t, gvR5TwoCandidates)
		calls := gvR2Seam(t, func(i int, _ string) (*llm.ChatResponse, error) {
			if i > 2 {
				return nil, errors.New("connection reset by peer")
			}
			return gvLetter("A"), nil // both orders of the first pair
		})
		st := gvRun(t, pool)
		waits(t, pool, st, *calls, 3, guard.VerdictDeferBackend)
	})
	t.Run("a type that is flagged", func(t *testing.T) {
		pool := seed(t, gvR5TwoCandidates)
		if _, err := pool.Exec(context.Background(), `UPDATE context_blocks SET type_name = 'issue', category = 'issue' WHERE id = ANY($1::uuid[])`, []string{gvOld, gvOther, gvNew}); err != nil {
			t.Fatal(err)
		}
		gvKeepWrite(t, pool, "Für qwen liegt die Schwelle bei 0,97, gemessen am 2. Dezember.", "Messung Guard  qwen")
		calls := gvLongSeam(t, gvSays("C"))
		st := gvLongRun(t, pool, windowRouter(8192))
		if n := gvRead(t, pool, gvNew); len(*calls) != 0 || n.archived || n.status != "possible_duplicate" {
			t.Errorf("%+v, %d calls, N %+v; want it flagged without a call", st, len(*calls), n)
		}
	})
}
