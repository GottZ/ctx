//go:build integration

package dream

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/blocktype"
	"github.com/GottZ/ctx/internal/guard"
	"github.com/GottZ/ctx/internal/httpx"
	"github.com/GottZ/ctx/internal/llm"
	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

// A pair whose prompt does not fit its budget is not asked (#733). The
// second review of #743 (head 5bf0744b): a block none of whose pairs could
// be asked is not judged, so it is not clean; it goes where the guard puts a
// review case when no model judges, needs_review for a person, and the pass
// leaves it there. Beside a judged pair an unasked one never names the
// block's verdict.
//
//	go test -tags=integration ./internal/dream/ -run TestGuardVerdictR5 -count=1 -v

// gvR5Unfit gives a candidate reference lines no prompt of the verdict can
// hold: an origin (metadata.source) of 20 000 ChatML openers. It was a tag of
// that length until #745; tags are cut now.
func gvR5Unfit(t *testing.T, pool *pgxpool.Pool, id string) {
	t.Helper()
	if _, err := pool.Exec(context.Background(), `UPDATE context_blocks SET metadata = jsonb_set(metadata, '{source}', to_jsonb($2::text)) WHERE id = $1::uuid`,
		id, budgetText(budgetKinds["openers"], 20000)); err != nil {
		t.Fatal(err)
	}
}

func gvR5CheckedAt(t *testing.T, pool *pgxpool.Pool, id string) string {
	t.Helper()
	var at string
	if err := pool.QueryRow(context.Background(), `SELECT COALESCE(metadata->>'guard_checked_at', '') FROM context_blocks WHERE id = $1::uuid`, id).Scan(&at); err != nil {
		t.Fatal(err)
	}
	return at
}

// TestGuardVerdictR5_NoPairAskedLeavesTheBlockToAPerson: N's only candidate
// cannot be shown beside it. The pass asks no model, writes the pair's audit
// (not_asked) and leaves N needs_review with the code no_room, its flag time
// unchanged; the next pass does not take it (no call, no loop), the review
// list and guard-stats show it as exhausted, and guard-resolve retry hands
// it back — once the candidate fits, it is judged. Base (5bf0744b): N was
// written clean and never shown again.
func TestGuardVerdictR5_NoPairAskedLeavesTheBlockToAPerson(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	scopes := []string{"private"}
	gvSeed(t, pool)
	gvR5Unfit(t, pool, gvOld)
	flagged := gvR5CheckedAt(t, pool, gvNew)
	calls := gvR2Seam(t, func(int, string) (*llm.ChatResponse, error) { return gvLetter("F"), nil })

	if st := gvRun(t, pool); st.Picked != 1 || *calls != 0 {
		t.Fatalf("first pass: %+v, %d calls; want N picked, no call", st, *calls)
	}
	if n := gvRead(t, pool, gvNew); n.archived || n.status != "needs_review" || n.verdict != "" {
		t.Fatalf("N after a pass that could ask about no pair: %+v; want needs_review, no verdict", n)
	}
	if w := gvR2Waiting(t, pool, gvNew); w.deferred != string(guard.VerdictDeferNoRoom) || w.retry != "" || w.attempts != 0 {
		t.Errorf("N's wait: %+v; want no_room, no pause, no attempt", w)
	}
	if at := gvR5CheckedAt(t, pool, gvNew); at != flagged {
		t.Errorf("guard_checked_at %q, want the batch's flag time %q", at, flagged)
	}
	var audit int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM context_write_log
		WHERE block_id = $1::uuid AND matched_block_id = $2::uuid AND decision = 'verdict_unsure' AND metadata ? 'not_asked'`,
		gvNew, gvOld).Scan(&audit); err != nil || audit != 1 {
		t.Errorf("audit rows of the unasked pair: %d (%v), want 1", audit, err)
	}

	gvR2Due(t, pool, gvNew)
	if st := gvRun(t, pool); st.Picked != 0 || *calls != 0 {
		t.Errorf("second pass: %+v, %d calls; want N left alone", st, *calls)
	}
	list, err := store.GuardList(ctx, pool, scopes, "", store.GuardListVerdictExhausted, nil, 50)
	if err != nil || len(list) != 1 || list[0].ID != gvNew {
		t.Errorf("guard list verdict_exhausted: %+v (%v); want N", list, err)
	}
	gs, err := store.GetGuardStats(ctx, pool, scopes)
	if err != nil || gs.VerdictExhausted != 1 || gs.VerdictWaiting != 0 {
		t.Errorf("guard stats: %+v (%v); want N exhausted, nothing waiting", gs, err)
	}

	// A person's retry hands N back; with the candidate unchanged it is
	// left to the person again, without a call.
	if b, err := store.GuardResolve(ctx, pool, gvNew, store.GuardResolutionRetry, scopes); err != nil || b == nil {
		t.Fatalf("guard-resolve retry: %v %v", b, err)
	}
	if st := gvRun(t, pool); st.Picked != 1 || *calls != 0 {
		t.Errorf("pass after the retry: %+v, %d calls; want N picked, no call", st, *calls)
	}
	if w := gvR2Waiting(t, pool, gvNew); w.deferred != string(guard.VerdictDeferNoRoom) {
		t.Errorf("after the retry: %+v; want no_room again", w)
	}
	// Once the candidate fits, a retry gets N judged.
	if _, err := pool.Exec(ctx, `UPDATE context_blocks SET metadata = metadata - 'source' WHERE id = $1::uuid`, gvOld); err != nil {
		t.Fatal(err)
	}
	if _, err := store.GuardResolve(ctx, pool, gvNew, store.GuardResolutionRetry, scopes); err != nil {
		t.Fatal(err)
	}
	if st := gvRun(t, pool); st.Picked != 1 || *calls != 1 {
		t.Errorf("pass with a candidate that fits: %+v, %d calls; want N judged", st, *calls)
	}
	if n := gvRead(t, pool, gvNew); n.status != "clean" || n.verdict != guard.VerdictDistinct {
		t.Errorf("N judged distinct: %+v; want clean, distinct", n)
	}
}

// TestGuardVerdictR5_ASmallWindowMakesTheBlockWait (#745): where the windows
// of the dream rows and not the pair are what leaves a block's pairs unasked,
// the block waits like one no backend may see (no_backend, uncounted, with a
// pause) and is judged once ONE row holds the pair, the small one beside it or
// not. It is not left to a person: a pool whose large row is out for an hour
// would hand every waiting block to one.
func TestGuardVerdictR5_ASmallWindowMakesTheBlockWait(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	gvSeed(t, pool)
	calls := gvR2Seam(t, func(int, string) (*llm.ChatResponse, error) { return gvLetter("F"), nil })
	run := func(windows ...int) GuardVerdictStats {
		t.Helper()
		st, err := RunGuardVerdicts(context.Background(), pool, windowRouter(windows...), blocktype.NewRegistry().Snapshot(),
			[]string{"private"}, GuardVerdictOptions{Batch: 10, Candidates: 3, EfSearch: 800})
		if err != nil {
			t.Fatal(err)
		}
		return st
	}
	if st := run(1024); st.Picked != 1 || st.Deferred != 1 || *calls != 0 {
		t.Fatalf("a window of 1 024 tokens: %+v, %d calls; want N deferred, no call", st, *calls)
	}
	if w := gvR2Waiting(t, pool, gvNew); w.deferred != string(guard.VerdictDeferNoBackend) || w.retry == "" || w.attempts != 0 {
		t.Errorf("N's wait: %+v; want no_backend with a pause, no attempt", w)
	}
	if list, err := store.GuardList(context.Background(), pool, []string{"private"}, "", store.GuardListVerdictExhausted, nil, 50); err != nil || len(list) != 0 {
		t.Errorf("guard list verdict_exhausted: %+v (%v); want none", list, err)
	}
	gvR2Due(t, pool, gvNew)
	if st := run(1024, 32768); st.Picked != 1 || *calls != 1 {
		t.Errorf("a window that holds the pair: %+v, %d calls; want N judged", st, *calls)
	}
	if n := gvRead(t, pool, gvNew); n.status != "clean" || n.verdict != guard.VerdictDistinct {
		t.Errorf("N judged distinct: %+v; want clean, distinct", n)
	}
}

// TestGuardVerdictR5_APairNoWindowHoldsIsLeftToAPerson (#745): a pair that
// has no prompt at the verdict's ceiling either is not waiting for a larger
// window. On a small row too the block goes to a person (no_room), as on a
// large one; read as the window's fault it would wait for ever.
func TestGuardVerdictR5_APairNoWindowHoldsIsLeftToAPerson(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	gvSeed(t, pool)
	gvR5Unfit(t, pool, gvOld)
	calls := gvR2Seam(t, func(int, string) (*llm.ChatResponse, error) { return gvLetter("F"), nil })
	st, err := RunGuardVerdicts(context.Background(), pool, windowRouter(8192), blocktype.NewRegistry().Snapshot(),
		[]string{"private"}, GuardVerdictOptions{Batch: 10, Candidates: 3, EfSearch: 800})
	if err != nil || st.Picked != 1 || st.Deferred != 0 || *calls != 0 {
		t.Fatalf("%+v (%v), %d calls; want N picked and kept, no call", st, err, *calls)
	}
	if w := gvR2Waiting(t, pool, gvNew); w.deferred != string(guard.VerdictDeferNoRoom) || w.retry != "" {
		t.Errorf("N's wait: %+v; want no_room, no pause", w)
	}
}

// gvR5TwoCandidates stores N, flagged by the batch, with two candidates in the
// order gvOld, gvOther: gvOther is the farther one, for two candidates at the
// same distance come in the order the index happens to return them. gvOld's
// origin line of 12 000 runes puts its pair under the verdict's ceiling and
// over a window of 8 192 tokens.
func gvR5TwoCandidates(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	t0 := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	other := gvVec(0)
	other[1] = 0.2 // cosine 0.98 to N, behind gvOld's 1
	gvInsert(t, pool, gvOld, "private", "Messung Guard", "Die Schwelle liegt bei 0,98; gemessen am 1. Dezember.", gvVec(0), t0)
	gvInsert(t, pool, gvOther, "private", "Messung Guard qwen", "Für qwen liegt die Schwelle bei 0,97, gemessen am 2. Dezember.", other, t0.Add(12*time.Hour))
	gvInsert(t, pool, gvNew, "private", "Messung Guard neu", "Gemessen am 1. Dezember: Schwelle 0,98. Neu: harrier braucht 0,995.", gvVec(0), t0.Add(24*time.Hour))
	if _, err := guard.RunGuardBatch(context.Background(), pool, blocktype.NewRegistry().Snapshot(), 10,
		guard.Search{EfSearch: 800, ExactMaxCandidates: 400, LLMVerdict: true}); err != nil {
		t.Fatalf("guard batch: %v", err)
	}
	gvR2Keep(t, pool, gvOld, gvOther)
	if _, err := pool.Exec(context.Background(), `UPDATE context_blocks SET metadata = jsonb_set(metadata, '{source}', to_jsonb($2::text)) WHERE id = $1::uuid`,
		gvOld, budgetText(budgetKinds["prose"], 12000)); err != nil {
		t.Fatal(err)
	}
}

// gvR5LastCandidateLarge is gvR5TwoCandidates with the long origin line at the
// second candidate: the first pair fits the small window.
func gvR5LastCandidateLarge(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	gvR5TwoCandidates(t, pool)
	if _, err := pool.Exec(context.Background(), `UPDATE context_blocks o SET metadata = o.metadata - 'source' || jsonb_strip_nulls(jsonb_build_object('source', c.metadata->'source'))
		FROM context_blocks c WHERE (o.id, c.id) IN (($1::uuid, $2::uuid), ($2::uuid, $1::uuid))`, gvOld, gvOther); err != nil {
		t.Fatal(err)
	}
}

// TestGuardVerdictR5_ACandidateWithoutAWindowHoldsTheBlock (#745): one of N's
// two candidates fits the window, the other only a larger one. N waits
// (no_backend, uncounted, no call: the retries would ask about the first one
// again and again), and once a row holds both, N is judged against both.
// Judged against the first alone N was clean for good, and the duplicate may
// be the other.
func TestGuardVerdictR5_ACandidateWithoutAWindowHoldsTheBlock(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	gvR5TwoCandidates(t, pool)
	calls := gvR2Seam(t, func(int, string) (*llm.ChatResponse, error) { return gvLetter("F"), nil })
	run := func(window int) GuardVerdictStats {
		t.Helper()
		st, err := RunGuardVerdicts(ctx, pool, windowRouter(window), blocktype.NewRegistry().Snapshot(),
			[]string{"private"}, GuardVerdictOptions{Batch: 10, Candidates: 3, EfSearch: 800})
		if err != nil {
			t.Fatal(err)
		}
		return st
	}
	if st := run(8192); st.Picked != 1 || st.Deferred != 1 || *calls != 0 {
		t.Errorf("a window that holds one of two pairs: %+v, %d calls; want N deferred, no call", st, *calls)
	}
	if n := gvRead(t, pool, gvNew); n.status != "needs_review" || n.verdict != "" {
		t.Errorf("N: %+v; want it unjudged", n)
	}
	if w := gvR2Waiting(t, pool, gvNew); w.deferred != string(guard.VerdictDeferNoBackend) || w.retry == "" || w.attempts != 0 {
		t.Errorf("N's wait: %+v; want no_backend with a pause, no attempt", w)
	}
	gvR2Due(t, pool, gvNew)
	if st := run(393216); st.Picked != 1 || st.Kept != 1 || *calls != 2 {
		t.Errorf("a window that holds both: %+v, %d calls; want N judged against both", st, *calls)
	}
	if n := gvRead(t, pool, gvNew); n.status != "clean" || n.verdict != guard.VerdictDistinct {
		t.Errorf("N judged distinct: %+v; want clean, distinct", n)
	}
}

// TestGuardVerdictR5_ACandidateTheWindowCutsHoldsTheBlock (#745): the window
// shows the candidate in part, and what it leaves out is the statement N
// repeats. N waits without a call, and a row that shows the candidate whole
// judges it. Asked about the part, the model says distinct, and N was clean
// for good.
func TestGuardVerdictR5_ACandidateTheWindowCutsHoldsTheBlock(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	const said = "Der Grenzwert der Pumpe liegt bei 47 Grad."
	c := strings.Repeat("Notiz zum Aufbau der Anlage, ohne Zahlen. ", 130) + said
	if n := utf8.RuneCountInString(c); n > guardVerdictContentCap {
		t.Fatalf("premise: C holds %d runes, within the measured length", n)
	}
	gvLongSeed(t, pool, said, c)
	calls := gvLongSeam(t, gvSays("F"))
	if st := gvLongRun(t, pool, windowRouter(4096)); st.Deferred != 1 || len(*calls) != 0 {
		t.Errorf("a window that shows C in part: %+v, %d calls; want N deferred, no call", st, len(*calls))
	}
	if w := gvR2Waiting(t, pool, gvNew); w.deferred != string(guard.VerdictDeferNoBackend) || w.attempts != 0 {
		t.Errorf("N's wait: %+v; want no_backend, no attempt", w)
	}
	gvR2Due(t, pool, gvNew)
	if st := gvLongRun(t, pool, windowRouter(393216)); st.Kept != 1 || len(*calls) != 1 || strings.Count((*calls)[0].user, said) != 2 {
		t.Errorf("a window that shows C whole: %+v, %d calls; want N judged on both blocks whole", st, len(*calls))
	}
}

// TestGuardVerdictR5_ARowLostBetweenTwoPairsHoldsTheBlock (#745): the row that
// holds both pairs goes away after the first one was judged on it. The second
// is not asked, and the block waits for the row without an attempt although a
// model answered: written on the first pair alone, N was clean for good.
func TestGuardVerdictR5_ARowLostBetweenTwoPairsHoldsTheBlock(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	gvR5LastCandidateLarge(t, pool)
	r := windowRouter(393216)
	calls := gvLongSeam(t, func(string) (*llm.ChatResponse, error) {
		r.Pool.SeedSnapshotForTest(slices.Clone(windowRouter(8192).Pool.Snapshot()))
		return gvLetter("F"), nil
	})
	if st := gvLongRun(t, pool, r); st.Deferred != 1 || len(*calls) != 1 {
		t.Errorf("%+v, %d calls; want N deferred after the first pair", st, len(*calls))
	}
	if w := gvR2Waiting(t, pool, gvNew); w.deferred != string(guard.VerdictDeferNoBackend) || w.retry == "" || w.attempts != 0 {
		t.Errorf("N's wait: %+v; want no_backend with a pause, no attempt", w)
	}
	if n := gvRead(t, pool, gvNew); n.status != "needs_review" || n.verdict != "" {
		t.Errorf("N: %+v; want it unjudged", n)
	}
}

// TestGuardVerdictR5_ARowWithoutAModelHoldsNoPair (#745): a row the walk
// passes over, for it has no model for the dream role, holds nothing. Counted
// as one that does, the pair would fail on every retry, and each retry would
// ask about the other candidate first and use the block up.
func TestGuardVerdictR5_ARowWithoutAModelHoldsNoPair(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	gvR5LastCandidateLarge(t, pool)
	r := windowRouter(393216, 8192)
	rows := slices.Clone(r.Pool.Snapshot())
	rows[0].ModelMap = nil
	r.Pool.SeedSnapshotForTest(rows)
	calls := gvLongSeam(t, gvSays("F"))
	if st := gvLongRun(t, pool, r); st.Deferred != 1 || len(*calls) != 0 {
		t.Errorf("%+v, %d calls; want N deferred, no call", st, len(*calls))
	}
	if w := gvR2Waiting(t, pool, gvNew); w.deferred != string(guard.VerdictDeferNoBackend) || w.attempts != 0 {
		t.Errorf("N's wait: %+v; want no_backend, no attempt", w)
	}
}

// TestGuardVerdictR5_WaitingForAWindowHasNoEnd (#745, beside #674): while the
// windows show less of a pair than the ceiling would, the block waits, each
// pass one wait and no attempt, no call and no verdict, past the tries after
// which a parked row is given up and past the attempts a block gets: written
// after some tries on what the window shows, it would be clean for good on a
// part. The wait for a parked row runs out inside it: the pair may be asked in
// the measured form then, and that form still needs a row that holds it. Once
// one does, the block is judged at once, and on the pair as the ceiling (or
// the parked row) shows it.
func TestGuardVerdictR5_WaitingForAWindowHasNoEnd(t *testing.T) {
	measured := budgetText(budgetKinds["code"], guardVerdictContentCap)
	for name, tc := range map[string]struct {
		seed   func(t *testing.T, pool *pgxpool.Pool)
		parked bool
		calls  int // of the pass that finds the large row
	}{
		"no room, one more candidate": {gvR5TwoCandidates, false, 2},
		"no room, no other candidate": {func(t *testing.T, pool *pgxpool.Pool) {
			gvSeed(t, pool)
			if _, err := pool.Exec(context.Background(), `UPDATE context_blocks SET metadata = jsonb_set(metadata, '{source}', to_jsonb($2::text)) WHERE id = $1::uuid`,
				gvOld, budgetText(budgetKinds["prose"], 12000)); err != nil {
				t.Fatal(err)
			}
		}, false, 1},
		"a part": {func(t *testing.T, pool *pgxpool.Pool) {
			gvLongSeed(t, pool, measured, measured+"\nC sagt noch etwas.")
		}, false, 1},
		"a part of a long N, its row parked": {func(t *testing.T, pool *pgxpool.Pool) {
			gvLongSeed(t, pool, gvLongText(60, "Absatz"), gvLongText(60, "Abschnitt"))
		}, true, 1},
	} {
		t.Run(name, func(t *testing.T) {
			pool := testdb.SetupTestDB(t)
			tc.seed(t, pool)
			small := windowRouter(8192)
			if tc.parked {
				small = windowRouter(393216, 8192)
				small.Pool.SeedSnapshotDisabledByForTest(slices.Clone(small.Pool.Snapshot()), map[string]string{"row-0": "eject"})
			}
			calls := gvLongSeam(t, gvSays("F"))
			for i := range guard.VerdictAttemptsMax + 2 {
				st := gvLongRun(t, pool, small)
				var waits int
				if err := pool.QueryRow(context.Background(), `SELECT COALESCE((metadata->>'guard_verdict_waits')::int, 0) FROM context_blocks WHERE id = $1::uuid`, gvNew).Scan(&waits); err != nil {
					t.Fatal(err)
				}
				w := gvR2Waiting(t, pool, gvNew)
				if st.Deferred != 1 || len(*calls) != 0 || waits != i+1 || w.attempts != 0 || w.deferred != string(guard.VerdictDeferNoBackend) {
					t.Fatalf("pass %d: %+v, %d calls, %d waits, %+v; want one wait more, no attempt, no call", i+1, st, len(*calls), waits, w)
				}
				gvR2Due(t, pool, gvNew)
			}
			if n := gvRead(t, pool, gvNew); n.status != "needs_review" || n.verdict != "" {
				t.Errorf("N after the waits: %+v; want it flagged and unjudged", n)
			}
			if st := gvLongRun(t, pool, windowRouter(393216, 8192)); st.Kept != 1 || len(*calls) != tc.calls {
				t.Errorf("a row that holds the pair: %+v, %d calls; want N judged with %d", st, len(*calls), tc.calls)
			}
			for _, call := range *calls {
				if call.host != "393216" || (tc.parked && gvCutPrompt(call.user)) {
					t.Errorf("a call to the row of %s, cut %v; want the large row, a long pair whole", call.host, gvCutPrompt(call.user))
				}
			}
			if n := gvRead(t, pool, gvNew); n.archived || n.status != "clean" {
				t.Errorf("N: %+v, want kept, clean", n)
			}
		})
	}
}

// TestGuardVerdictR5_AWindowWaitCostsNoTryOfTheWholeForm (#674, #745): the
// wait for a window is none of the tries a long pair gets on the row that
// shows it whole. N waited longer than those for a window; the row that then
// comes fails its first call, and N waits for that row as if it were new: not
// asked cut, which would settle it. The same where the row is parked.
func TestGuardVerdictR5_AWindowWaitCostsNoTryOfTheWholeForm(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	gvLongSeed(t, pool, gvLongText(60, "Absatz"), gvLongText(60, "Abschnitt"))
	small, both := gvLongRouter(gvLongRow{"small", 8192}), gvLongRouter(gvLongRow{"middle", 32768}, gvLongRow{"large", 131072})
	parked := gvLongRouter(gvLongRow{"middle", 32768}, gvLongRow{"large", 131072})
	parked.Pool.SeedSnapshotDisabledByForTest(slices.Clone(parked.Pool.Snapshot()), map[string]string{"large-id": "eject"})
	down := true
	calls := gvLongSeam(t, func(string) (*llm.ChatResponse, error) {
		if down {
			return nil, &httpx.StatusError{Code: http.StatusBadGateway}
		}
		return gvLetter("A"), nil
	})
	pass := func(r *Router) GuardVerdictStats {
		t.Helper()
		gvR2Due(t, pool, gvNew)
		return gvLongRun(t, pool, r)
	}
	for range guardVerdictWholeTries + 1 {
		if st := pass(small); st.Deferred != 1 || len(*calls) != 0 {
			t.Fatalf("premise: a wait for a window: %+v, %d calls", st, len(*calls))
		}
	}
	if st := pass(parked); st.Deferred != 1 || len(*calls) != 0 {
		t.Errorf("the large row parked: %+v, rows asked %v; want N to wait for it", st, gvLongHosts(*calls))
	}
	if st := pass(both); st.Deferred != 1 || !slices.Equal(gvLongHosts(*calls), []string{"large"}) {
		t.Errorf("the large row fails once: %+v, rows asked %v; want N to wait for it", st, gvLongHosts(*calls))
	}
	down = false
	if st := pass(both); st.Archived != 1 {
		t.Errorf("the large row is back: %+v; want N archived on the whole pair", st)
	}
	var left bool
	if err := pool.QueryRow(context.Background(), `SELECT metadata ?| array['guard_verdict_waits', 'guard_verdict_window_waits'] FROM context_blocks WHERE id = $1::uuid`, gvNew).Scan(&left); err != nil || left {
		t.Errorf("the written verdict leaves a count of the waits (%v)", err)
	}
}

// TestGuardVerdictR5_ANeighbourRaisesThePairOffTheLargeRow (#745): the
// sensitivity of a pair is that of everything its prompt shows. A neighbour
// that raises it off the large row leaves the small one, which does not hold
// the pair: N waits without a call, on every pass. Looked at before the
// neighbours were read, the large row counted, and each retry asked the model
// about the other candidate again.
func TestGuardVerdictR5_ANeighbourRaisesThePairOffTheLargeRow(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	const secret = "019f0000-0000-7000-8000-0000000000a9"
	gvInsert(t, pool, secret, "private", "Zugang", "Etwas ganz anderes.", gvVec(1), time.Date(2026, 12, 1, 11, 0, 0, 0, time.UTC))
	gvR5TwoCandidates(t, pool)
	if _, err := pool.Exec(ctx, `UPDATE context_blocks SET sensitivity = 'credentials' WHERE id = $1::uuid`, secret); err != nil {
		t.Fatal(err)
	}
	r := windowRouter(393216, 8192)
	rows := r.Pool.Snapshot()
	rows[0].Trust = backends.TrustNoCredentials
	r.Pool.SeedSnapshotForTest(rows)
	calls := gvR2Seam(t, func(int, string) (*llm.ChatResponse, error) { return gvLetter("F"), nil })
	for pass := range 2 {
		st, err := RunGuardVerdicts(ctx, pool, r, blocktype.NewRegistry().Snapshot(), []string{"private"},
			GuardVerdictOptions{Batch: 10, Candidates: 3, EfSearch: 800})
		if err != nil || st.Deferred != 1 || *calls != 0 {
			t.Errorf("pass %d: %+v (%v), %d calls; want N deferred without a call", pass+1, st, err, *calls)
		}
		gvR2Due(t, pool, gvNew)
	}
}

// TestGuardVerdictR5_IdenticalTextNeedsNoWindow (#745): beside a candidate no
// window holds, a candidate with N's own text (white space aside) still
// archives N, without a model.
func TestGuardVerdictR5_IdenticalTextNeedsNoWindow(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	gvR5TwoCandidates(t, pool)
	if _, err := pool.Exec(ctx, `UPDATE context_blocks o SET title = replace(n.title, ' ', '  '), content = n.content FROM context_blocks n
		WHERE o.id = $1::uuid AND n.id = $2::uuid`, gvOther, gvNew); err != nil {
		t.Fatal(err)
	}
	calls := gvR2Seam(t, func(int, string) (*llm.ChatResponse, error) { return gvLetter("F"), nil })
	st, err := RunGuardVerdicts(ctx, pool, windowRouter(8192), blocktype.NewRegistry().Snapshot(), []string{"private"},
		GuardVerdictOptions{Batch: 10, Candidates: 3, EfSearch: 800})
	if err != nil || st.Archived != 1 || *calls != 0 {
		t.Errorf("%+v (%v), %d calls; want N archived without a call", st, err, *calls)
	}
}

// TestGuardVerdictR5_AnUnaskedPairDoesNotNameTheVerdict: N has two
// candidates, one whose pair cannot be asked and one the model calls
// distinct. N is clean, and its verdict is the judged pair's: distinct,
// naming the judged candidate. The unasked pair stays in the audit. Base
// (5bf0744b): the unasked pair's unsure outranked distinct, and the block's
// verdict named the candidate no model had seen.
func TestGuardVerdictR5_AnUnaskedPairDoesNotNameTheVerdict(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	t0 := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	gvInsert(t, pool, gvOld, "private", "Messung Guard", "Die Schwelle liegt bei 0,98; gemessen am 1. Dezember.", gvVec(0), t0)
	gvInsert(t, pool, gvOther, "private", "Messung Guard qwen", "Für qwen liegt die Schwelle bei 0,97, gemessen am 2. Dezember.", gvVec(0), t0.Add(12*time.Hour))
	gvInsert(t, pool, gvNew, "private", "Messung Guard neu", "Gemessen am 1. Dezember: Schwelle 0,98. Neu: harrier braucht 0,995.", gvVec(0), t0.Add(24*time.Hour))
	if _, err := guard.RunGuardBatch(ctx, pool, blocktype.NewRegistry().Snapshot(), 10,
		guard.Search{EfSearch: 800, ExactMaxCandidates: 400, LLMVerdict: true}); err != nil {
		t.Fatalf("guard batch: %v", err)
	}
	gvR2Keep(t, pool, gvOld, gvOther)
	gvR5Unfit(t, pool, gvOld)
	calls := gvR2Seam(t, func(int, string) (*llm.ChatResponse, error) { return gvLetter("F"), nil })

	if st := gvRun(t, pool); st.Picked != 1 || *calls != 1 {
		t.Fatalf("pass: %+v, %d calls; want N picked, one call (the pair that fits)", st, *calls)
	}
	var status, verdict, candidate, source string
	if err := pool.QueryRow(ctx, `SELECT guard_status, COALESCE(metadata->'guard_verdict'->>'verdict', ''),
			COALESCE(metadata->'guard_verdict'->>'candidate', ''), COALESCE(metadata->'guard_verdict'->>'source', '')
		FROM context_blocks WHERE id = $1::uuid`, gvNew).Scan(&status, &verdict, &candidate, &source); err != nil {
		t.Fatal(err)
	}
	if status != "clean" || verdict != guard.VerdictDistinct || candidate != gvOther || source != guard.VerdictSourceLLM {
		t.Errorf("N: status %q, verdict %q, candidate %q, source %q; want clean, distinct, %s, llm", status, verdict, candidate, source, gvOther)
	}
	// The verdict rows only: the guard batch wrote an audit row for N too,
	// which can name the same matched block, and rows of equal keys come in
	// no fixed order (review of #743).
	rows, err := pool.Query(ctx, `SELECT matched_block_id::text, decision, metadata ? 'not_asked' FROM context_write_log
		WHERE block_id = $1::uuid AND starts_with(decision, 'verdict_') ORDER BY matched_block_id`, gvNew)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for rows.Next() {
		var m, d string
		var notAsked bool
		if err := rows.Scan(&m, &d, &notAsked); err != nil {
			t.Fatal(err)
		}
		if notAsked {
			d += "+not_asked"
		}
		got[m] = d
	}
	rows.Close()
	if got[gvOld] != "verdict_unsure+not_asked" || got[gvOther] != "verdict_distinct" {
		t.Errorf("audit rows %v; want the unasked pair unsure with not_asked, the judged one distinct", got)
	}
}
