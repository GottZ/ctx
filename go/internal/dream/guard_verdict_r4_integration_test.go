//go:build integration

package dream

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/blocktype"
	"github.com/GottZ/ctx/internal/guard"
	"github.com/GottZ/ctx/internal/llm"
	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

// The follow-up of #641 (the four points its description left open, and the
// review of #641 itself): each test drives the verdict pass on the production
// path and fails on the state that was found.
//
//	go test -tags=integration ./internal/dream/ -run TestGuardVerdictR4 -count=1 -v

const (
	gvR4Third = "019f0000-0000-7000-8000-0000000000b1"
	gvR4Live  = "019f0000-0000-7000-8000-0000000000b2"
)

// gvR4ID is the id of the i-th extra block of a test.
func gvR4ID(i int) string { return fmt.Sprintf("019f0000-0000-7000-8000-0000000000c%d", i) }

// gvR4Guess writes a supersedes link source → target as a dream batch stores
// a guess whose raw confidence passes the query's gate (0.9) while the
// weighted one (0.5: both blocks of middling quality) stays below the
// reconcile's — the target keeps an empty superseded_by.
func gvR4Guess(t *testing.T, pool *pgxpool.Pool, source, target string) {
	t.Helper()
	if _, err := pool.Exec(context.Background(), `INSERT INTO context_dream_links
			(source_block_id, target_block_id, relationship, confidence, raw_confidence, scope, metadata)
		VALUES ($1::uuid, $2::uuid, 'supersedes', 0.5, 0.9, 'private', '{}')`, source, target); err != nil {
		t.Fatal(err)
	}
}

// TestGuardVerdictR4_ALinkAloneMakesACandidateSuperseded: C says port 8080, D
// says 9090, and dream linked D supersedes C at a raw confidence the query
// hides C for, but at a weighted one below the reconcile's gate — C's
// superseded_by stays empty. N, written later, says 8080 again, and the model
// calls N and C the same. N is a return to the earlier state and must stand:
// such a C is no candidate, and one that gets the link while the model is
// asked bars the archive at the write.
func TestGuardVerdictR4_ALinkAloneMakesACandidateSuperseded(t *testing.T) {
	for _, during := range []bool{false, true} {
		t.Run(fmt.Sprintf("linked during the call=%v", during), func(t *testing.T) {
			pool := testdb.SetupTestDB(t)
			ctx := context.Background()
			t0 := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
			gvInsert(t, pool, gvOld, "private", "Port des Dienstes", "Der Dienst lauscht auf Port 8080.", gvVec(0), t0)
			gvInsert(t, pool, gvR4Third, "private", "Port des Dienstes geändert", "Der Dienst lauscht auf Port 9090.", gvVec(7), t0.Add(time.Hour))
			if !during {
				gvR4Guess(t, pool, gvR4Third, gvOld)
			}
			gvInsert(t, pool, gvNew, "private", "Port zurückgestellt", "Port des Dienstes: 8080.", gvVec(0), t0.Add(48*time.Hour))
			gvR2Batch(t, pool)
			gvR2Keep(t, pool, gvOld)
			calls := gvR2Seam(t, func(i int, _ string) (*llm.ChatResponse, error) {
				if i == 1 && during {
					gvR4Guess(t, pool, gvR4Third, gvOld)
				}
				return gvLetter("A"), nil
			})
			st := gvRun(t, pool)
			var column bool
			if err := pool.QueryRow(ctx, `SELECT superseded_by IS NOT NULL FROM context_blocks WHERE id = $1::uuid`, gvOld).Scan(&column); err != nil {
				t.Fatal(err)
			}
			if column {
				t.Fatalf("setup: C's superseded_by is set — the test is about a C the link alone replaces")
			}
			if n := gvRead(t, pool, gvNew); n.archived {
				t.Fatalf("N archived against a block a supersedes link replaces (stats %+v, %d calls): the return to 8080 is lost", st, *calls)
			}
			if !during && *calls != 0 {
				t.Errorf("a block replaced by a link was judged as a candidate: %d calls", *calls)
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

// TestGuardVerdictR4_SupersededBlocksInFrontLeaveTheLiveCandidate: six
// superseded blocks lie nearer to N than a live one above the review
// threshold. With three candidates the search read the six nearest, dropped
// them all and recorded N clean without a verdict on the live block; the pass
// never looks at a clean block again. The live block is judged.
func TestGuardVerdictR4_SupersededBlocksInFrontLeaveTheLiveCandidate(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	t0 := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	gvInsert(t, pool, gvR4Third, "private", "Stand heute", "Der Dienst lauscht auf Port 9090.", gvVec(7), t0)
	var old []string
	for i := 0; i < 6; i++ {
		id := gvR4ID(i)
		old = append(old, id)
		gvInsert(t, pool, id, "private", fmt.Sprintf("Port, Fassung %d", i), fmt.Sprintf("Fassung %d: der Dienst lauscht auf Port 8080.", i), gvVec(0), t0.Add(time.Duration(i)*time.Minute))
	}
	// A little off N's direction: nearer than the review threshold, farther
	// than the six.
	off := gvVec(0)
	off[1] = 0.05
	gvInsert(t, pool, gvR4Live, "private", "Port im Testnetz", "Im Testnetz lauscht der Dienst auf Port 8080.", off, t0.Add(time.Hour))
	gvInsert(t, pool, gvNew, "private", "Port zurückgestellt", "Port des Dienstes: 8080.", gvVec(0), t0.Add(48*time.Hour))
	gvR2Batch(t, pool)
	gvR2Keep(t, pool, append(old, gvR4Live, gvR4Third)...)
	if _, err := pool.Exec(ctx, `UPDATE context_blocks SET lifecycle_state = 'snapshot', superseded_by = $2::uuid WHERE id = ANY($1::uuid[])`, old, gvR4Third); err != nil {
		t.Fatal(err)
	}
	if n := gvRead(t, pool, gvNew); n.status != "needs_review" {
		t.Fatalf("setup: N %+v, want flagged", n)
	}
	calls := gvR2Seam(t, func(int, string) (*llm.ChatResponse, error) { return gvLetter("F"), nil })
	gvRun(t, pool)
	var judged []string
	rows, err := pool.Query(ctx, `SELECT matched_block_id::text FROM context_write_log WHERE block_id = $1::uuid AND decision LIKE 'verdict_%'`, gvNew)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			t.Fatal(err)
		}
		judged = append(judged, id)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if *calls != 1 || len(judged) != 1 || judged[0] != gvR4Live {
		t.Fatalf("%d calls, judged against %v — want one verdict, on the live block %s behind six superseded ones (N %+v)",
			*calls, judged, gvR4Live, gvRead(t, pool, gvNew))
	}
}

// TestGuardVerdictR4_ADeferredBlockGoesBehindTheUntried: a block the pass
// deferred without a count (no backend its sensitivity admits) kept zero
// attempts and with them its place at the head of the pick: due again, it was
// picked before every newer block, on every pass. A deferral of either kind
// sends a block behind the ones no pass has tried, and to the end of the
// deferred ones.
func TestGuardVerdictR4_ADeferredBlockGoesBehindTheUntried(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	set := blocktype.NewRegistry().Snapshot()
	gvSeed(t, pool)
	if _, err := pool.Exec(ctx, `UPDATE context_blocks SET sensitivity = 'credentials' WHERE id = $1::uuid`, gvNew); err != nil {
		t.Fatal(err)
	}
	p := backends.NewPool(nil, nil)
	p.SeedSnapshotForTest([]backends.Backend{{ID: "b", Name: "test-backend", Host: "http://x", APIKey: "k", Protocol: "openai",
		Trust: backends.TrustNoCredentials, Locality: "lan", Roles: []string{backends.RoleDream},
		ModelMap: map[string]backends.ModelSpec{"default": {Model: "m"}}, Priority: 100, Enabled: true}})
	if _, err := RunGuardVerdicts(ctx, pool, &Router{Pool: p, Admit: testAdmit()}, set, []string{"private"},
		GuardVerdictOptions{Batch: 10, Candidates: 3, EfSearch: 800}); err != nil {
		t.Fatal(err)
	}
	if w := gvR2Waiting(t, pool, gvNew); w.attempts != 0 || w.deferred != "no_backend" {
		t.Fatalf("setup: wait %+v, want deferred as no_backend without a count", w)
	}
	due := func(id string, ago time.Duration) {
		t.Helper()
		if _, err := pool.Exec(ctx, `UPDATE context_blocks SET metadata = metadata || jsonb_build_object('guard_verdict_retry_at',
			to_char((now() - $2::interval) AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS"Z"')) WHERE id = $1::uuid`, id, ago.String()); err != nil {
			t.Fatal(err)
		}
	}
	due(gvNew, time.Minute)
	// A block flagged after N that no pass has tried.
	gvInsert(t, pool, gvOther, "private", "Ganz neu", "Ein neuer Block.", gvVec(0), time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC))
	if _, err := pool.Exec(ctx, `UPDATE context_blocks SET guard_status = 'needs_review',
		metadata = jsonb_build_object('guard_status', 'needs_review', 'guard_checked_at', to_char(now() AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS"Z"'))
		WHERE id = $1::uuid`, gvOther); err != nil {
		t.Fatal(err)
	}
	pick := func(n int) []string {
		t.Helper()
		ids, err := guard.PickVerdictPending(ctx, pool, []string{"private"}, set.GuardCheckTypes(), n)
		if err != nil {
			t.Fatal(err)
		}
		return ids
	}
	if ids := pick(1); len(ids) != 1 || ids[0] != gvOther {
		t.Fatalf("pick of one = %v, want the untried block %s before the one deferred without a count", ids, gvOther)
	}
	// Among the deferred, the one due longest comes first, whatever its count.
	if _, err := pool.Exec(ctx, `UPDATE context_blocks SET metadata = metadata || '{"guard_verdict_deferred":"backend","guard_verdict_attempts":3}' WHERE id = $1::uuid`, gvOther); err != nil {
		t.Fatal(err)
	}
	due(gvOther, time.Hour)
	if ids := pick(2); len(ids) != 2 || ids[0] != gvOther || ids[1] != gvNew {
		t.Fatalf("pick of two = %v, want %s (due for an hour, three attempts) before %s (due for a minute, none)", ids, gvOther, gvNew)
	}
}

// TestGuardVerdictR4_OnlyAnAttemptThatReachedAModelCounts: a backend that
// refuses the key, does not know the model, or is not there has read no
// prompt. Seventeen such passes pause N and count nothing, so N is judged
// once the backend is repaired; a 500 — the server ran the request — counts.
func TestGuardVerdictR4_OnlyAnAttemptThatReachedAModelCounts(t *testing.T) {
	ctx := context.Background()
	set := blocktype.NewRegistry().Snapshot()
	opts := GuardVerdictOptions{Batch: 10, Candidates: 3, EfSearch: 800}
	status := func(code int) string {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(code) }))
		t.Cleanup(srv.Close)
		return srv.URL
	}
	gone := httptest.NewServer(nil)
	refused := gone.URL
	gone.Close()
	for _, tc := range []struct {
		name, url string
		counted   bool
	}{
		{"401", status(401), false},
		{"403", status(403), false},
		{"404", status(404), false},
		{"503", status(503), false},
		{"connection refused", refused, false},
		{"500", status(500), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pool := testdb.SetupTestDB(t)
			gvSeed(t, pool)
			for i := 0; i < 17; i++ {
				gvR2Due(t, pool, gvNew)
				// A router of its own per pass: no cooldown of the pass before.
				if _, err := RunGuardVerdicts(ctx, pool, gvR2HTTPRouter(tc.url), set, []string{"private"}, opts); err != nil {
					t.Fatal(err)
				}
			}
			w := gvR2Waiting(t, pool, gvNew)
			if tc.counted {
				if w.attempts != guard.VerdictAttemptsMax || w.deferred != "backend" {
					t.Fatalf("17 passes against a %s: wait %+v — want %d counted attempts, code backend", tc.name, w, guard.VerdictAttemptsMax)
				}
				return
			}
			if w.attempts != 0 || w.retry == "" || w.deferred != "no_backend" {
				t.Fatalf("17 passes against a %s: wait %+v — want paused as no_backend, no attempt counted", tc.name, w)
			}
			gvR2Due(t, pool, gvNew)
			calls := gvR2Seam(t, func(int, string) (*llm.ChatResponse, error) { return gvLetter("F"), nil })
			if st := gvRun(t, pool); st.Picked != 1 || *calls != 1 {
				t.Fatalf("with the backend repaired: %+v, %d calls — want N judged", st, *calls)
			}
		})
	}
}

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

// TestGuardVerdictR4_AnIDInCapitalsIsTheSameBlock: guard-resolve looked the
// rows it read up under the caller's spelling of the id, the database answers
// in lower case — an id sent in capitals was not_found, in the retry and in
// the batch.
func TestGuardVerdictR4_AnIDInCapitalsIsTheSameBlock(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	scopes := []string{"private"}
	gvSeed(t, pool)
	exhaust := func() {
		t.Helper()
		if _, err := pool.Exec(ctx, `UPDATE context_blocks SET metadata = metadata || '{"guard_verdict_attempts":16,"guard_verdict_deferred":"backend"}' WHERE id = $1::uuid`, gvNew); err != nil {
			t.Fatal(err)
		}
	}
	upper := strings.ToUpper(gvNew)
	exhaust()
	b, err := store.GuardResolve(ctx, pool, upper, "retry", scopes)
	if err != nil || b == nil || b.ID != gvNew {
		t.Fatalf("single-id retry of %s: %v %v — want the block", upper, b, err)
	}
	if w := gvR2Waiting(t, pool, gvNew); w.attempts != 0 || w.deferred != "" {
		t.Errorf("after the retry: %+v, want a fresh count", w)
	}
	exhaust()
	resolved, skipped, err := store.GuardResolveBatch(ctx, pool, []string{upper, gvNew, "kaputt"}, "retry", scopes)
	if err != nil || len(resolved) != 1 || resolved[0].ID != gvNew || len(skipped) != 1 || skipped[0].ID != "kaputt" || skipped[0].Reason != "invalid_id" {
		t.Fatalf("batch retry of two spellings and a broken id: resolved %+v skipped %+v (%v) — want the block once, the broken id skipped as sent", resolved, skipped, err)
	}
	// An id inside two other characters is no spelling of it (uuid.Parse
	// reads any 38 characters as a braced id): it names no block.
	exhaust()
	wrapped := "X" + gvNew + "Y"
	resolved, skipped, err = store.GuardResolveBatch(ctx, pool, []string{wrapped, "{" + gvNew[:35] + "}"}, "retry", scopes)
	if err != nil || len(resolved) != 0 || len(skipped) != 2 || skipped[0].ID != wrapped || skipped[0].Reason != "invalid_id" || skipped[1].Reason != "invalid_id" {
		t.Fatalf("batch retry of a wrapped id: resolved %+v skipped %+v (%v) — want both skipped as invalid_id, as sent", resolved, skipped, err)
	}
	if w := gvR2Waiting(t, pool, gvNew); w.attempts != 16 {
		t.Fatalf("a wrapped id reached the block: %+v", w)
	}
	resolved, skipped, err = store.GuardResolveBatch(ctx, pool, []string{"{" + upper + "}"}, "retry", scopes)
	if err != nil || len(resolved) != 1 || len(skipped) != 0 {
		t.Fatalf("batch retry of a braced id: resolved %+v skipped %+v (%v) — want the block", resolved, skipped, err)
	}
	resolved, skipped, err = store.GuardResolveBatch(ctx, pool, []string{upper}, "keep", scopes)
	if err != nil || len(resolved) != 1 || len(skipped) != 0 {
		t.Fatalf("batch keep of %s: resolved %+v skipped %+v (%v) — want it resolved", upper, resolved, skipped, err)
	}
}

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
