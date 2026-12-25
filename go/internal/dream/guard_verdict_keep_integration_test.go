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

	"github.com/GottZ/ctx/internal/blocktype"
	"github.com/GottZ/ctx/internal/guard"
	"github.com/GottZ/ctx/internal/llm"
	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

// The LLM verdict and a person's keep (issue #481, and point 2 of #674): a
// block a person kept is judged again once its text changed — the pass used
// to skip every block with a guard_resolution for good, so it stayed
// needs_review — and no verdict archives it.
//
//	go test -tags=integration ./internal/dream/ -run TestGuardVerdictKeep -count=1 -v

// gvKeepChanged is gvSeed with N kept by a person and then written again with
// content: N's new vector is C's, and the guard batch of the mode llm flags N
// anew.
func gvKeepChanged(t *testing.T, pool *pgxpool.Pool, content string) {
	t.Helper()
	gvSeed(t, pool)
	gvKeep(t, pool, gvNew)
	gvKeepWrite(t, pool, content)
}

// gvKeepWrite writes N's content (and a title, when one is given) through
// the store, embeds it at C's vector and runs the guard batch.
func gvKeepWrite(t *testing.T, pool *pgxpool.Pool, content string, title ...string) {
	t.Helper()
	ctx := context.Background()
	data := store.UpdateBlockData{Content: &content}
	if len(title) > 0 {
		data.Title = &title[0]
	}
	if _, changed, err := store.UpdateBlock(ctx, pool, gvNew, data, []string{"private"}); err != nil || !changed {
		t.Fatalf("update: changed %v err %v", changed, err)
	}
	if err := store.StoreEmbedding(ctx, pool, gvNew, "test-embed", gvVec(0)); err != nil {
		t.Fatal(err)
	}
	gvR2Batch(t, pool)
	if n := gvRead(t, pool, gvNew); n.archived || n.status != "needs_review" || n.verdict != "" {
		t.Fatalf("N after the batch: %+v, want needs_review without a verdict", n)
	}
}

// gvReview is what the guard wrote about N for the person: the candidate and
// why the audit row of the pair says it was not archived.
func gvReview(t *testing.T, pool *pgxpool.Pool) (matched, notArchived string) {
	t.Helper()
	if err := pool.QueryRow(context.Background(), `SELECT COALESCE(b.metadata->>'guard_matched_id', ''),
			COALESCE((SELECT l.metadata->>'not_archived' FROM context_write_log l
			           WHERE l.block_id = b.id AND l.decision LIKE 'verdict_%' AND l.metadata ? 'not_archived'
			           ORDER BY l.created_at DESC LIMIT 1), '')
		  FROM context_blocks b WHERE b.id = $1::uuid`, gvNew).Scan(&matched, &notArchived); err != nil {
		t.Fatal(err)
	}
	return matched, notArchived
}

func TestGuardVerdictKeep_AnArchiveVerdictBecomesAReview(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	gvKeepChanged(t, pool, "Dieselbe Schwelle, dieselbe Messung.")
	calls, _ := gvSeam(t, gvLetter("A"))
	if stats, err := store.GetGuardStats(context.Background(), pool, []string{"private"}); err != nil || stats.VerdictWaiting != 1 {
		t.Fatalf("guard-stats before the pass: %+v %v, want one block waiting for its verdict", stats, err)
	}
	st := gvRun(t, pool)
	n := gvRead(t, pool, gvNew)
	if n.archived || n.status != "needs_review" || n.verdict != guard.VerdictSame || n.action != guard.VerdictActionNone {
		t.Fatalf("N judged same in both orders: %+v, want live, needs_review and the verdict on it (stats %+v, %d calls)", n, st, len(*calls))
	}
	if matched, why := gvReview(t, pool); matched != gvOld || why != "kept" {
		t.Errorf("review names %q, not_archived %q; want %s, kept", matched, why, gvOld)
	}
	// Judged once: the next pass and a retry leave it to the person.
	before := len(*calls)
	if st := gvRun(t, pool); st.Picked != 0 || len(*calls) != before {
		t.Errorf("the judged block was picked again: %+v", st)
	}
	if stats, err := store.GetGuardStats(context.Background(), pool, []string{"private"}); err != nil || stats.VerdictWaiting != 0 || stats.NeedsReview != 1 {
		t.Errorf("guard-stats after the pass: %+v %v, want the block in review and none waiting", stats, err)
	}
	if b, err := store.GuardResolve(context.Background(), pool, gvNew, store.GuardResolutionRetry, []string{"private"}); err != nil || b != nil {
		t.Errorf("retry took a block left to a person: %v %v", b, err)
	}
	// The next text is judged afresh, and a verdict that keeps N clears it.
	gvKeepWrite(t, pool, "Etwas ganz anderes.")
	gvSeam(t, gvLetter("F"))
	gvRun(t, pool)
	if n := gvRead(t, pool, gvNew); n.archived || n.status != "clean" || n.verdict != guard.VerdictDistinct {
		t.Errorf("N judged distinct on its next text: %+v, want clean", n)
	}
}

// The shortcut archives a pair whose texts are equal without asking a model;
// it does not archive a kept block either.
func TestGuardVerdictKeep_TheShortcutBecomesAReview(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	gvSeed(t, pool)
	gvKeep(t, pool, gvNew)
	// C's text, the title but for one more space.
	gvKeepWrite(t, pool, "Die Schwelle liegt bei 0,98; gemessen am 1. Dezember.", "Messung  Guard")
	calls, _ := gvSeam(t, gvLetter("A"))
	gvRun(t, pool)
	n := gvRead(t, pool, gvNew)
	if len(*calls) != 0 {
		t.Fatalf("%d model calls, want the shortcut", len(*calls))
	}
	if n.archived || n.status != "needs_review" || n.verdict == "" || n.action != guard.VerdictActionNone {
		t.Fatalf("N equal to C by its text: %+v, want live and needs_review with the shortcut's verdict", n)
	}
	if matched, why := gvReview(t, pool); matched != gvOld || why != "kept" {
		t.Errorf("review names %q, not_archived %q; want %s, kept", matched, why, gvOld)
	}
}

// A type in flag mode is never archived; the verdict flags it
// possible_duplicate. A kept block of it stays needs_review.
func TestGuardVerdictKeep_AFlagModeTypeStaysInReview(t *testing.T) {
	for _, keep := range []bool{true, false} {
		pool := testdb.SetupTestDB(t)
		ctx := context.Background()
		gvSeed(t, pool)
		if keep {
			gvKeep(t, pool, gvNew)
		}
		if _, err := pool.Exec(ctx, `UPDATE context_blocks SET type_name = 'issue', category = 'issue' WHERE id = ANY($1::uuid[])`, []string{gvOld, gvNew}); err != nil {
			t.Fatal(err)
		}
		gvKeepWrite(t, pool, "Dieselbe Schwelle, dieselbe Messung.")
		gvSeam(t, gvLetter("A"))
		if _, err := RunGuardVerdicts(ctx, pool, newTestRouter(), blocktype.NewRegistry().Snapshot(), []string{"private"},
			GuardVerdictOptions{Batch: 10, Candidates: 3, EfSearch: 800}); err != nil {
			t.Fatal(err)
		}
		want := "possible_duplicate"
		if keep {
			want = "needs_review"
		}
		if n := gvRead(t, pool, gvNew); n.archived || n.status != want || n.verdict != guard.VerdictSame {
			t.Errorf("kept %v: %+v, want %s", keep, n, want)
		}
	}
}

// A kept block stays live after the barred archive, so an update the verdict
// found for another candidate still gets its link.
func TestGuardVerdictKeep_AReviewWritesTheOtherPairsLinks(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	gvSeed(t, pool)
	third := gvVec(0)
	third[1] = 0.2 // cosine 0.98 to N, behind C's 1
	gvInsert(t, pool, gvOther, "private", "Messung Dritte", "DRITTER Inhalt.", third, time.Date(2026, 12, 1, 13, 0, 0, 0, time.UTC))
	gvR2Batch(t, pool)
	gvKeep(t, pool, gvNew, gvOther)
	gvKeepWrite(t, pool, "Dieselbe Schwelle, dieselbe Messung.")
	gvR2Seam(t, func(_ int, user string) (*llm.ChatResponse, error) {
		if strings.Contains(user, "DRITTER Inhalt.") {
			return gvLetter("A"), nil // same as the third
		}
		return gvLetter("C"), nil // an update of C
	})
	gvRun(t, pool)
	if n := gvRead(t, pool, gvNew); n.archived || n.status != "needs_review" || n.verdict != guard.VerdictSame {
		t.Fatalf("N: %+v, want live and needs_review with the verdict same", n)
	}
	if matched, why := gvReview(t, pool); matched != gvOther || why != "kept" {
		t.Errorf("review names %q, not_archived %q; want %s, kept", matched, why, gvOther)
	}
	var links int
	if err := pool.QueryRow(ctx, `SELECT count(*)::int FROM context_dream_links WHERE source_block_id = $1::uuid AND target_block_id = $2::uuid AND pinned`,
		gvNew, gvOld).Scan(&links); err != nil || links != 1 {
		t.Errorf("%d links to the block N updates (%v), want 1", links, err)
	}
}

// The pass judges every candidate of a kept block (issue #674, point 5): it
// stopped at the first one whose verdict would archive the block, as it does
// for a block that is archived then, and an update among the less similar
// ones got no link. A later candidate costs one call: an answer that would
// archive changes nothing any more, so the second order is not asked for. A
// block nobody kept is archived at the first such candidate, as before.
func TestGuardVerdictKeep_JudgesTheLessSimilarCandidatesToo(t *testing.T) {
	const same, update, text = "A", "C", "Dieselbe Schwelle, dieselbe Messung."
	for name, c := range map[string]struct {
		keep           bool
		title, content string // the less similar candidate
		third          string // the model's verdict on it
		calls          int
		audit          string // its audit row: decision and not_archived
		links          int
	}{
		"an update behind it":      {true, "Messung Dritte", "DRITTER Inhalt.", update, 3, "verdict_update ", 1},
		"another same behind it":   {true, "Messung Dritte", "DRITTER Inhalt.", same, 3, "verdict_unsure kept", 0},
		"an equal text behind it":  {true, "Messung  Guard neu", text, "", 2, "verdict_same kept", 0},
		"a block that is archived": {false, "Messung Dritte", "DRITTER Inhalt.", update, 2, "", 0},
	} {
		t.Run(name, func(t *testing.T) {
			pool := testdb.SetupTestDB(t)
			ctx := context.Background()
			gvSeed(t, pool)
			third := gvVec(0)
			third[1] = 0.2 // cosine 0.98 to N, behind C's 1
			gvInsert(t, pool, gvOther, "private", c.title, c.content, third, time.Date(2026, 12, 1, 13, 0, 0, 0, time.UTC))
			gvR2Batch(t, pool)
			gvKeep(t, pool, gvOther)
			if c.keep {
				gvKeep(t, pool, gvNew)
			}
			gvKeepWrite(t, pool, text)
			calls := gvR2Seam(t, func(_ int, user string) (*llm.ChatResponse, error) {
				if strings.Contains(user, "DRITTER Inhalt.") {
					return gvLetter(c.third), nil
				}
				return gvLetter(same), nil // C, the nearest
			})
			gvRun(t, pool)
			if *calls != c.calls {
				t.Errorf("%d calls, want %d", *calls, c.calls)
			}
			n := gvRead(t, pool, gvNew)
			if n.archived == c.keep || n.verdict != guard.VerdictSame || (c.keep && n.status != "needs_review") {
				t.Errorf("N: %+v, want the verdict of C on it, archived %v", n, !c.keep)
			}
			if matched, _ := gvReview(t, pool); matched != gvOld {
				t.Errorf("N names %q, want the nearest candidate %s", matched, gvOld)
			}
			var audit string
			var links int
			if err := pool.QueryRow(ctx, `SELECT COALESCE((SELECT decision || ' ' || COALESCE(metadata->>'not_archived', '') FROM context_write_log
					WHERE block_id = $1::uuid AND matched_block_id = $2::uuid AND starts_with(decision, 'verdict_')), ''),
				(SELECT count(*)::int FROM context_dream_links WHERE source_block_id = $1::uuid AND target_block_id = $2::uuid AND pinned)`,
				gvNew, gvOther).Scan(&audit, &links); err != nil {
				t.Fatal(err)
			}
			if audit != c.audit || links != c.links {
				t.Errorf("the less similar candidate: audit %q and %d links, want %q and %d", audit, links, c.audit, c.links)
			}
		})
	}
}

// What a kept block is put up for stands with the first candidate whose
// verdict would archive it: a later candidate that fails costs its own link,
// not the review and not the candidates after it. Its audit row says why.
func TestGuardVerdictKeep_ALaterCandidateThatFailsLeavesTheReview(t *testing.T) {
	const fourth = "019f0000-0000-7000-8000-0000000000a4"
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	gvSeed(t, pool)
	third, last := gvVec(0), gvVec(0)
	third[1], last[1] = 0.2, 0.25 // cosine 0.98 and 0.97 to N, behind C's 1
	t0 := time.Date(2026, 12, 1, 13, 0, 0, 0, time.UTC)
	gvInsert(t, pool, gvOther, "private", "Messung Dritte", "DRITTER Inhalt.", third, t0)
	gvInsert(t, pool, fourth, "private", "Messung Vierte", "VIERTER Inhalt.", last, t0)
	gvR2Batch(t, pool)
	gvKeep(t, pool, gvNew, gvOther, fourth)
	gvKeepWrite(t, pool, "Dieselbe Schwelle, dieselbe Messung.")
	calls := gvR2Seam(t, func(_ int, user string) (*llm.ChatResponse, error) {
		switch {
		case strings.Contains(user, "DRITTER Inhalt."):
			return nil, gvDown()
		case strings.Contains(user, "VIERTER Inhalt."):
			return gvLetter("C"), nil
		}
		return gvLetter("A"), nil
	})
	st := gvRun(t, pool)
	if n := gvRead(t, pool, gvNew); *calls != 4 || st.Deferred != 0 || n.archived || n.status != "needs_review" || n.verdict != guard.VerdictSame {
		t.Errorf("%d calls, %+v, N %+v; want the review of the first candidate written", *calls, st, n)
	}
	if matched, why := gvReview(t, pool); matched != gvOld || why != "kept" {
		t.Errorf("review names %q, not_archived %q; want %s, kept", matched, why, gvOld)
	}
	var failed string
	var links int
	if err := pool.QueryRow(ctx, `SELECT COALESCE((SELECT metadata->>'failed' FROM context_write_log
			WHERE block_id = $1::uuid AND matched_block_id = $2::uuid AND decision = 'verdict_unsure'), ''),
		(SELECT count(*)::int FROM context_dream_links WHERE source_block_id = $1::uuid AND target_block_id = $3::uuid AND pinned)`,
		gvNew, gvOther, fourth).Scan(&failed, &links); err != nil {
		t.Fatal(err)
	}
	if failed != string(guard.VerdictDeferBackend) || links != 1 {
		t.Errorf("the failed candidate's audit says %q, %d links to the one after it; want backend and 1", failed, links)
	}
}

// The candidate of the verdict comes from the second source alone (issue
// #783): N's scope is past the exact limit and C has no element in the graph.
// Both the batch and the pass find C by its title or its content, and the
// verdict same, the model's or the shortcut's, leaves a kept N to the person.
// Without the keep the same verdict archives N.
func TestGuardVerdictKeep_TheSecondSourcesCandidateBecomesAReview(t *testing.T) {
	ctx := context.Background()
	scopes := []string{"private"}
	set := blocktype.NewRegistry().Snapshot()
	search := guard.Search{EfSearch: 800, ExactMaxCandidates: 30, LLMVerdict: true}
	const title, content = "Messung Guard", "Die Schwelle liegt bei 0,98; gemessen am 1. Dezember."
	for name, c := range map[string]struct {
		title, content string // N's after the change
		shortcut       bool
	}{
		"the model":    {"MESSUNG GUARD", "Dieselbe Schwelle, dieselbe Messung.", false},
		"the shortcut": {"Messung  Guard", content, true},
	} {
		for _, keep := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s, kept=%v", name, keep), func(t *testing.T) {
				pool := testdb.SetupTestDB(t)
				batch := func(want int) {
					t.Helper()
					if n, err := guard.RunGuardBatch(ctx, pool, set, 100, search); err != nil || n != want {
						t.Fatalf("guard batch: %d blocks, %v; want %d", n, err, want)
					}
				}
				graphTakes := func(takes bool) {
					t.Helper()
					if _, err := pool.Exec(ctx, `UPDATE pg_index SET indisready = $1 WHERE indexrelid = 'idx_embedding_hnsw'::regclass`, takes); err != nil {
						t.Fatal(err)
					}
				}
				t0 := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
				far := search.ExactMaxCandidates + 10
				for i := range far {
					gvInsert(t, pool, fmt.Sprintf("019f0000-0000-7000-8000-%012d", i), "private", fmt.Sprintf("Füller %d", i), fmt.Sprintf("Füller %d", i), gvVec(100+i), t0)
				}
				batch(far)
				graphTakes(false)
				gvInsert(t, pool, gvOld, "private", title, content, gvVec(0), t0)
				batch(1)
				graphTakes(true)
				gvInsert(t, pool, gvNew, "private", "MESSUNG GUARD", "Neu: harrier braucht 0,995.", gvVec(0), t0.Add(24*time.Hour))
				batch(1)
				if n := gvRead(t, pool, gvNew); n.status != "needs_review" {
					t.Fatalf("fixture: %+v, want needs_review", n)
				}
				if keep {
					gvKeep(t, pool, gvNew)
				}
				if _, changed, err := store.UpdateBlock(ctx, pool, gvNew, store.UpdateBlockData{Title: &c.title, Content: &c.content}, scopes); err != nil || !changed {
					t.Fatalf("update: changed %v err %v", changed, err)
				}
				if err := store.StoreEmbedding(ctx, pool, gvNew, "test-embed", gvVec(0)); err != nil {
					t.Fatal(err)
				}
				batch(1)
				_, review := set.GuardThresholds("knowledge")
				for exactMax, want := range map[int]bool{0: false, search.ExactMaxCandidates: true} {
					found, err := guard.VerdictCandidates(ctx, pool, set, gvNew, 3, search.EfSearch, exactMax, review, nil)
					if err != nil {
						t.Fatal(err)
					}
					if has := slices.ContainsFunc(found, func(n guard.VerdictNeighbour) bool { return n.ID == gvOld }); has != want {
						t.Fatalf("fixture: C among the candidates %v with a budget of %d, want %v", has, exactMax, want)
					}
				}

				calls, _ := gvSeam(t, gvLetter("A"))
				if _, err := RunGuardVerdicts(ctx, pool, newTestRouter(), set, scopes, GuardVerdictOptions{
					Batch: 10, Candidates: 3, EfSearch: search.EfSearch, ExactMaxCandidates: search.ExactMaxCandidates}); err != nil {
					t.Fatal(err)
				}
				if (len(*calls) == 0) != c.shortcut {
					t.Errorf("%d model calls, the shortcut wanted: %v", len(*calls), c.shortcut)
				}
				n := gvRead(t, pool, gvNew)
				if !keep {
					if !n.archived || n.status != "archived_verdict" || n.verdict != guard.VerdictSame {
						t.Errorf("N without a keep: %+v, want archived by the verdict", n)
					}
					return
				}
				if n.archived || n.status != "needs_review" || n.verdict != guard.VerdictSame || n.action != guard.VerdictActionNone {
					t.Errorf("N kept: %+v, want live and needs_review with the verdict on it", n)
				}
				if matched, why := gvReview(t, pool); matched != gvOld || why != "kept" {
					t.Errorf("review names %q, not_archived %q; want %s, kept", matched, why, gvOld)
				}
			})
		}
	}
}

// The guard batch compares a block with the blocks of every scope of its
// tenant and can name one of another scope; a verdict's candidate is of the
// block's own scope. Where the verdict writes its candidate as the matched
// block, guard_is_cross_scope goes with it (review of PR #794): the block read
// as matched across scopes while it named a block of its own.
func TestGuardVerdictMatchIsOfTheOwnScope(t *testing.T) {
	const same, update = "A", "C"
	for name, c := range map[string]struct {
		letter   string
		keep     bool
		typeName string
		status   string
	}{
		"left to the person": {same, true, "knowledge", "needs_review"},
		"archived":           {same, false, "knowledge", "archived_verdict"},
		"flagged":            {same, false, "issue", "possible_duplicate"},
		"clean with a link":  {update, false, "knowledge", "clean"},
	} {
		t.Run(name, func(t *testing.T) {
			pool := testdb.SetupTestDB(t)
			ctx := context.Background()
			gvSeed(t, pool)
			// A twin of N in another scope of the tenant, nearer than C.
			n := gvVec(0)
			n[1] = 0.1
			gvInsert(t, pool, gvOther, "work", "Messung Guard Arbeit", "Ein Block der Arbeit.", n, time.Date(2026, 12, 1, 11, 0, 0, 0, time.UTC))
			if _, err := pool.Exec(ctx, `UPDATE context_blocks SET type_name = $1, category = CASE WHEN $1 = 'issue' THEN 'issue' ELSE category END`, c.typeName); err != nil {
				t.Fatal(err)
			}
			// The shipped issue type compares within its scope only; a registry
			// row can widen it.
			if _, err := pool.Exec(ctx, `UPDATE context_block_types SET config = jsonb_set(config, '{guard,candidates}', '"all"') WHERE name = 'issue'`); err != nil {
				t.Fatal(err)
			}
			reg := blocktype.NewRegistry()
			reg.Boot(ctx, pool)
			set := reg.Snapshot()
			batch := func() {
				t.Helper()
				if _, err := guard.RunGuardBatch(ctx, pool, set, 20, guard.Search{EfSearch: 800, ExactMaxCandidates: 400, LLMVerdict: true}); err != nil {
					t.Fatal(err)
				}
			}
			batch()
			if c.keep {
				gvKeep(t, pool, gvNew)
			}
			content := "Dieselbe Schwelle, dieselbe Messung."
			if _, changed, err := store.UpdateBlock(ctx, pool, gvNew, store.UpdateBlockData{Content: &content}, []string{"private"}); err != nil || !changed {
				t.Fatalf("update: changed %v err %v", changed, err)
			}
			if err := store.StoreEmbedding(ctx, pool, gvNew, "test-embed", n); err != nil {
				t.Fatal(err)
			}
			batch()
			match := func() (id string, cross bool) {
				t.Helper()
				if err := pool.QueryRow(ctx, `SELECT metadata->>'guard_matched_id', (metadata->>'guard_is_cross_scope')::boolean
					FROM context_blocks WHERE id = $1::uuid`, gvNew).Scan(&id, &cross); err != nil {
					t.Fatal(err)
				}
				return id, cross
			}
			if id, cross := match(); id != gvOther || !cross {
				t.Fatalf("fixture: the batch matched %s, cross scope %v; want %s of the other scope", id, cross, gvOther)
			}
			gvSeam(t, gvLetter(c.letter))
			if _, err := RunGuardVerdicts(ctx, pool, newTestRouter(), set, []string{"private"},
				GuardVerdictOptions{Batch: 10, Candidates: 3, EfSearch: 800}); err != nil {
				t.Fatal(err)
			}
			if s := gvRead(t, pool, gvNew); s.status != c.status || s.verdict == "" {
				t.Fatalf("N: %+v, want %s with a verdict", s, c.status)
			}
			if id, cross := match(); id != gvOld || cross {
				t.Errorf("after the verdict N names %s, cross scope %v; want %s of its own scope", id, cross, gvOld)
			}
		})
	}
}

// A kept block whose text changed is judged after the guard batch has checked
// that text (review of PR #794). It is needs_review already from the text
// before, so a pass that ran first took it: the verdict left it needs_review,
// the batch then checked it and dropped the verdict, and the next pass asked
// the model about the same text again. A block the batch does not check any
// more, here a canonical one, is not held back for a check that never comes.
func TestGuardVerdictKeep_TheBatchChecksTheTextFirst(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	gvKeepChanged(t, pool, "Dieselbe Schwelle, dieselbe Messung.")
	calls, _ := gvSeam(t, gvLetter("A"))
	gvRun(t, pool)
	perText := len(*calls)
	if n := gvRead(t, pool, gvNew); perText == 0 || n.status != "needs_review" || n.verdict != guard.VerdictSame {
		t.Fatalf("fixture: %+v after %d calls, want needs_review with the verdict", n, perText)
	}
	content := "Dieselbe Schwelle, noch einmal gemessen."
	if _, changed, err := store.UpdateBlock(ctx, pool, gvNew, store.UpdateBlockData{Content: &content}, []string{"private"}); err != nil || !changed {
		t.Fatalf("update: changed %v err %v", changed, err)
	}
	if err := store.StoreEmbedding(ctx, pool, gvNew, "test-embed", gvVec(0)); err != nil {
		t.Fatal(err)
	}

	if st := gvRun(t, pool); st.Picked != 0 || len(*calls) != perText {
		t.Errorf("the pass before the batch picked %d blocks and asked %d times, want neither", st.Picked, len(*calls)-perText)
	}
	if stats, err := store.GetGuardStats(ctx, pool, []string{"private"}); err != nil || stats.VerdictWaiting != 1 || stats.NeedsReview != 1 {
		t.Errorf("guard-stats before the batch: %+v %v, want the block in review and waiting for its verdict", stats, err)
	}
	gvR2Batch(t, pool)
	if st := gvRun(t, pool); st.Picked != 1 {
		t.Errorf("the pass after the batch picked %d blocks, want N", st.Picked)
	}
	gvR2Batch(t, pool)
	gvRun(t, pool)
	if n := gvRead(t, pool, gvNew); len(*calls) != 2*perText || n.archived || n.status != "needs_review" || n.verdict != guard.VerdictSame {
		t.Errorf("N: %+v after %d calls for its new text, want needs_review with the verdict after %d", n, len(*calls)-perText, perText)
	}

	if _, err := pool.Exec(ctx, `UPDATE context_blocks SET lifecycle_state = 'canonical' WHERE id = $1::uuid`, gvNew); err != nil {
		t.Fatal(err)
	}
	content = "Dieselbe Schwelle, zum dritten Mal gemessen."
	if _, changed, err := store.UpdateBlock(ctx, pool, gvNew, store.UpdateBlockData{Content: &content}, []string{"private"}); err != nil || !changed {
		t.Fatalf("update: changed %v err %v", changed, err)
	}
	if err := store.StoreEmbedding(ctx, pool, gvNew, "test-embed", gvVec(0)); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		gvR2Batch(t, pool)
		gvRun(t, pool)
	}
	if n := gvRead(t, pool, gvNew); len(*calls) != 3*perText || n.status != "needs_review" || n.verdict != guard.VerdictSame {
		t.Errorf("N as a canonical block: %+v after %d calls for its text, want the verdict after %d", n, len(*calls)-2*perText, perText)
	}
}

// A write that sends the text a person kept leaves the block as they left it
// (finding L1 of the check of PR #794): the guard batch does not take it, so
// it does not come up for review again, and no model is asked.
func TestGuardVerdictKeep_TheSameTextAsksNobody(t *testing.T) {
	ctx := context.Background()
	scopes := []string{"private"}
	update := func(d store.UpdateBlockData) func(*pgxpool.Pool) error {
		return func(pool *pgxpool.Pool) error {
			_, changed, err := store.UpdateBlock(ctx, pool, gvNew, d, scopes)
			if err == nil && changed {
				err = errors.New("the update reports a changed text")
			}
			return err
		}
	}
	same := "harrier"
	title, content := "Messung Guard neu", "Gemessen am 1. Dezember: Schwelle 0,98. Neu: harrier braucht 0,995."
	for name, write := range map[string]func(*pgxpool.Pool) error{
		"content":                 update(store.UpdateBlockData{Content: &content}),
		"title and content":       update(store.UpdateBlockData{Title: &title, Content: &content}),
		"content, metadata":       update(store.UpdateBlockData{Content: &content, Metadata: map[string]any{"a": 1}}),
		"content, metadata merge": update(store.UpdateBlockData{Content: &content, MetadataMerge: map[string]any{"a": 1}}),
		"an edit to itself":       update(store.UpdateBlockData{Edits: []store.ContentEdit{{Old: same, New: &same}}}),
		"an upsert": func(pool *pgxpool.Pool) error {
			_, err := store.UpsertBlock(ctx, pool, "learnings", title, content, []string{"a"}, map[string]any{"a": 1}, "private", true, store.SensitivityWrite{}, "")
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			pool := testdb.SetupTestDB(t)
			gvSeed(t, pool)
			gvKeep(t, pool, gvNew)
			before := gvRead(t, pool, gvNew)
			if err := write(pool); err != nil {
				t.Fatal(err)
			}
			gvR2Batch(t, pool)
			calls, _ := gvSeam(t, gvLetter("A"))
			st := gvRun(t, pool)
			if n := gvRead(t, pool, gvNew); n != before || st.Picked != 0 || len(*calls) != 0 {
				t.Errorf("N after the same text: %+v, %d picked, %d calls; want it as the person left it: %+v", n, st.Picked, len(*calls), before)
			}
		})
	}
}

// A block a person kept, written again with a candidate's own text, goes to
// that person at once, also beside a candidate no row's window holds (#745):
// that one could add a link at most and is recorded as not asked. Waiting for
// a window would keep the review from the person for as long as no row has one.
func TestGuardVerdictKeep_IdenticalTextReachesItsPersonWithoutAWindow(t *testing.T) {
	for name, c := range map[string]struct {
		seed                 func(*testing.T, *pgxpool.Pool)
		same, content, title string
	}{
		"the identical one first": {gvR5LastCandidateLarge, gvOld, "Die Schwelle liegt bei 0,98; gemessen am 1. Dezember.", "Messung  Guard"},
		"the identical one last":  {gvR5TwoCandidates, gvOther, "Für qwen liegt die Schwelle bei 0,97, gemessen am 2. Dezember.", "Messung Guard  qwen"},
	} {
		t.Run(name, func(t *testing.T) {
			pool := testdb.SetupTestDB(t)
			c.seed(t, pool)
			gvKeep(t, pool, gvNew)
			gvKeepWrite(t, pool, c.content, c.title)
			calls := gvLongSeam(t, gvSays("F"))
			if st := gvLongRun(t, pool, windowRouter(8192)); st.Kept != 1 || len(*calls) != 0 {
				t.Errorf("%+v, %d calls; want N settled without a call", st, len(*calls))
			}
			if n := gvRead(t, pool, gvNew); n.archived || n.status != "needs_review" || n.verdict == "" || n.action != guard.VerdictActionNone {
				t.Errorf("N: %+v, want live and needs_review with the shortcut's verdict", n)
			}
			if matched, why := gvReview(t, pool); matched != c.same || why != "kept" {
				t.Errorf("review names %q, not_archived %q; want %s, kept", matched, why, c.same)
			}
		})
	}
}

// The candidate a kept block's review stands for is replaced while the model
// is asked about another one: no review is left, and the block is read again
// rather than written clean beside the candidate no row's window holds.
func TestGuardVerdictKeep_AReviewLostToAReplacementReadsTheBlockAgain(t *testing.T) {
	const third = "019f0000-0000-7000-8000-0000000000a4"
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	gvR5TwoCandidates(t, pool)
	gvInsert(t, pool, third, "private", "Messung Guard bge", "Für bge liegt die Schwelle bei 0,96.", gvVec(0), time.Date(2026, 12, 1, 11, 0, 0, 0, time.UTC))
	gvR2Batch(t, pool)
	gvKeep(t, pool, gvNew, third)
	gvKeepWrite(t, pool, "Für qwen liegt die Schwelle bei 0,97, gemessen am 2. Dezember.", "Messung Guard  qwen")
	calls := gvLongSeam(t, func(string) (*llm.ChatResponse, error) {
		if _, err := pool.Exec(ctx, `UPDATE context_blocks SET superseded_by = $2::uuid WHERE id = $1::uuid`, gvOther, third); err != nil {
			t.Error(err)
		}
		return gvLetter("F"), nil
	})
	if st := gvLongRun(t, pool, windowRouter(8192)); st.Stale != 1 || len(*calls) != 1 {
		t.Errorf("%+v, %d calls; want N read again after one call", st, len(*calls))
	}
	if n := gvRead(t, pool, gvNew); n.archived || n.status != "needs_review" || n.verdict != "" {
		t.Errorf("N: %+v, want it flagged and unjudged", n)
	}
	gvR2Due(t, pool, gvNew)
	if st := gvLongRun(t, pool, windowRouter(8192)); st.Deferred != 1 || len(*calls) != 1 {
		t.Errorf("the pass after it: %+v, %d calls; want N to wait for a window", st, len(*calls))
	}
}
