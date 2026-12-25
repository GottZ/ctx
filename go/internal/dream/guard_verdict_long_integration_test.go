//go:build integration

package dream

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5/pgxpool"
	pgvec "github.com/pgvector/pgvector-go"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/blocktype"
	"github.com/GottZ/ctx/internal/guard"
	"github.com/GottZ/ctx/internal/httpx"
	"github.com/GottZ/ctx/internal/llm"
	"github.com/GottZ/ctx/internal/promptguard"
	"github.com/GottZ/ctx/internal/testdb"
)

// A block over 6 000 characters and the verdict (issue #674, point 1): it was
// judged on its first 6 000 characters and never archived, so long duplicates
// stayed for good. What the prompt can show, and so what the verdict can
// archive, is a question of the window the answering row declares.
//
//	go test -tags=integration ./internal/dream/ -run TestGuardVerdictLong -count=1 -v

// gvLongText is paras paragraphs of about 240 runes, each with values of its
// own; unit is the word of the paragraphs that a rewording changes.
func gvLongText(paras int, unit string) string {
	var b strings.Builder
	for i := range paras {
		fmt.Fprintf(&b, "%s %d: Lauf %d endete am 1. Dezember nach %d ms, die Schwelle lag bei 0,%d. ", unit, i+1, 7000+i, 100+7*i, 900+i)
		b.WriteString("Die Probe lief auf dem Testrechner ohne Last, das Ergebnis steht im Protokoll des Tages und wurde gegengelesen; Abweichungen traten nicht auf.\n\n")
	}
	return b.String()
}

// gvLongSeed writes C and the newer N with C's vector, flags N through the
// guard batch in llm mode and leaves only N to the pass.
func gvLongSeed(t *testing.T, pool *pgxpool.Pool, nContent, cContent string) {
	t.Helper()
	t0 := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	gvInsert(t, pool, gvOld, "private", "Messreihe Guard", cContent, gvVec(0), t0)
	gvInsert(t, pool, gvNew, "private", "Messreihe des Guards", nContent, gvVec(0), t0.Add(24*time.Hour))
	if _, err := guard.RunGuardBatch(context.Background(), pool, blocktype.NewRegistry().Snapshot(), 10,
		guard.Search{EfSearch: 800, ExactMaxCandidates: 400, LLMVerdict: true}); err != nil {
		t.Fatalf("guard batch: %v", err)
	}
	gvKeep(t, pool, gvOld)
}

// gvLongRow is a dream row that declares window tokens (0: none).
type gvLongRow struct {
	name   string
	window int
}

// gvLongRouter resolves rows in the order given.
func gvLongRouter(rows ...gvLongRow) *Router {
	p := backends.NewPool(nil, nil)
	var bs []backends.Backend
	for i, r := range rows {
		bs = append(bs, backends.Backend{ID: r.name + "-id", Name: r.name, Host: r.name, APIKey: "k",
			Trust: backends.TrustFull, Locality: "lan", Roles: []string{backends.RoleDream}, NumCtx: r.window,
			ModelMap: map[string]backends.ModelSpec{"default": {Model: "m"}}, Priority: 100 - i, Enabled: true})
	}
	p.SeedSnapshotForTest(bs)
	return &Router{Pool: p, Admit: testAdmit()}
}

type gvLongCall struct{ host, system, user string }

// gvUsage is a's answer with the prompt tokens an engine that read the whole
// prompt reports: one per three bytes, unless a names its own.
func gvUsage(a *llm.ChatResponse, sys, usr string) *llm.ChatResponse {
	if a == nil || a.PromptTokens != 0 {
		return a
	}
	out := *a
	out.PromptTokens = (len(sys) + len(usr)) / 3
	return &out
}

// gvLongSeam answers every call with answer(host) and records the calls.
func gvLongSeam(t *testing.T, answer func(host string) (*llm.ChatResponse, error)) *[]gvLongCall {
	t.Helper()
	calls := &[]gvLongCall{}
	mockChatJSON(t, func(_ context.Context, host, _, _ string, _ *bool, sys, usr string, _ llm.Options, _ time.Duration) (*llm.ChatResponse, error) {
		*calls = append(*calls, gvLongCall{host, sys, usr})
		a, err := answer(host)
		return gvUsage(a, sys, usr), err
	})
	return calls
}

func gvLongRun(t *testing.T, pool *pgxpool.Pool, r *Router) GuardVerdictStats {
	t.Helper()
	st, err := RunGuardVerdicts(context.Background(), pool, r, blocktype.NewRegistry().Snapshot(),
		[]string{"private"}, GuardVerdictOptions{Batch: 10, Candidates: 3, EfSearch: 800})
	if err != nil {
		t.Fatalf("RunGuardVerdicts: %v", err)
	}
	return st
}

// gvLongAudit is what the pair's audit row says about the archive.
func gvLongAudit(t *testing.T, pool *pgxpool.Pool) (decision, notArchived string, nCut bool) {
	t.Helper()
	if err := pool.QueryRow(context.Background(), `SELECT decision, COALESCE(metadata->>'not_archived', ''), COALESCE((metadata->>'n_cut')::bool, false)
		  FROM context_write_log WHERE block_id = $1::uuid AND matched_block_id = $2::uuid AND starts_with(decision, 'verdict_')`, gvNew, gvOld).
		Scan(&decision, &notArchived, &nCut); err != nil {
		t.Fatal(err)
	}
	return decision, notArchived, nCut
}

func gvSays(letter string) func(string) (*llm.ChatResponse, error) {
	return func(string) (*llm.ChatResponse, error) { return gvLetter(letter), nil }
}

// gvCutPrompt reports whether a prompt shows a content cut.
func gvCutPrompt(user string) bool { return strings.Contains(user, "hier gekürzt") }

// A long N the model calls the same in both orders is archived on a row whose
// declared window holds the pair whole beside the answer, from one paragraph
// over the measured length to the largest blocks the store takes. The prompt
// shows both contents whole. Base: kept, unsure, at every length over 6 000.
func TestGuardVerdictLong_ArchivesWhereTheWindowHoldsThePair(t *testing.T) {
	for name, tc := range map[string]struct{ paras, window int }{
		"just over the measured length": {27, 32768},
		"the largest blocks":            {190, 131072},
	} {
		t.Run(name, func(t *testing.T) {
			pool := testdb.SetupTestDB(t)
			n, c := gvLongText(tc.paras, "Absatz"), gvLongText(tc.paras, "Abschnitt")
			if r := utf8.RuneCountInString(n); r <= guardVerdictContentCap || len(n) > 50*1024 {
				t.Fatalf("premise: N holds %d runes, want over the measured %d and within a block's 50 KB", r, guardVerdictContentCap)
			}
			gvLongSeed(t, pool, n, c)
			calls := gvLongSeam(t, gvSays("A"))
			gvLongRun(t, pool, gvLongRouter(gvLongRow{"large", tc.window}))
			if len(*calls) != 2 {
				t.Fatalf("%d calls, want 2 (N first, then C first)", len(*calls))
			}
			for i, call := range *calls {
				if gvCutPrompt(call.user) || !strings.Contains(call.user, "Absatz "+fmt.Sprint(tc.paras)+":") ||
					!strings.Contains(call.user, "Abschnitt "+fmt.Sprint(tc.paras)+":") {
					t.Errorf("call %d does not show both contents whole", i)
				}
			}
			if s := gvRead(t, pool, gvNew); !s.archived || s.status != "archived_verdict" || s.verdict != guard.VerdictSame {
				_, why, _ := gvLongAudit(t, pool)
				t.Errorf("N after 'same' in both orders: %+v (not_archived %q), want archived", s, why)
			}
		})
	}
}

// A pair no row's declared window holds is judged on what the measured form
// shows, as before: N is cut, so the verdict can link or keep it and never
// archives it, and the audit says that N was cut. That holds for a pair below
// the verdict's ceiling too: every row is sent that much, but only a declared
// window says that the row reads it.
func TestGuardVerdictLong_NoWindowHoldsThePair(t *testing.T) {
	for name, tc := range map[string]struct{ paras, window int }{
		"none declared":                    {190, 0},
		"none declared, below the ceiling": {40, 0},
		"too small":                        {190, 32768},
		"too small, below the ceiling":     {40, 16384},
	} {
		t.Run(name, func(t *testing.T) {
			pool := testdb.SetupTestDB(t)
			gvLongSeed(t, pool, gvLongText(tc.paras, "Absatz"), gvLongText(tc.paras, "Abschnitt"))
			calls := gvLongSeam(t, gvSays("A"))
			gvLongRun(t, pool, gvLongRouter(gvLongRow{"row", tc.window}))
			if len(*calls) != 1 || !gvCutPrompt((*calls)[0].user) {
				t.Fatalf("%d calls, want one on a cut pair", len(*calls))
			}
			if size := utf8.RuneCountInString((*calls)[0].system) + utf8.RuneCountInString((*calls)[0].user); size > promptguard.BudgetGuardVerdict {
				t.Errorf("the cut pair renders %d runes, over the ceiling of %d", size, promptguard.BudgetGuardVerdict)
			}
			if s := gvRead(t, pool, gvNew); s.archived || s.status != "clean" || s.verdict != guard.VerdictUnsure {
				t.Errorf("N cut in the prompt: %+v, want kept, unsure", s)
			}
			if _, why, nCut := gvLongAudit(t, pool); why != "answer not in the measured form" || !nCut {
				t.Errorf("audit: not_archived %q, n_cut %v; want the form named and N cut", why, nCut)
			}
		})
	}
}

// An N within the measured length is asked about as measured, whatever C's
// length and the row's window: C is shown up to 6 000 characters, and the
// verdict archives N on the model's word alone.
func TestGuardVerdictLong_AShortNIsAskedAsMeasured(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	gvLongSeed(t, pool, "Lauf 7000 endete am 1. Dezember nach 100 ms, die Schwelle lag bei 0,900 (Messung 4711).", gvLongText(190, "Abschnitt"))
	calls := gvLongSeam(t, gvSays("B"))
	gvLongRun(t, pool, gvLongRouter(gvLongRow{"large", 131072}))
	if len(*calls) != 2 || !strings.Contains((*calls)[0].user, "[… gekürzt, Gesamtlänge") {
		t.Fatalf("%d calls, want two with C cut at the measured length", len(*calls))
	}
	if s := gvRead(t, pool, gvNew); !s.archived || s.verdict != guard.VerdictContained {
		t.Errorf("a short N the model calls contained: %+v, want archived", s)
	}
}

// gvJudgeLongAgainSQL is the statement docs/operations.md gives (row
// CTX_GUARD_VERDICT) for the long blocks judged on a cut text.
const gvJudgeLongAgainSQL = `UPDATE context_blocks SET metadata = metadata - 'guard_checked_at'
	WHERE NOT is_archived AND guard_status = 'clean' AND metadata ? 'guard_verdict' AND char_length(content) > 6000`

// A verdict is given once per text, so a long block judged on a cut one keeps
// it when a window is declared later. The operator's statement hands such
// blocks back: the batch flags N again and the pass archives it.
func TestGuardVerdictLong_JudgedAgainOnTheOperatorsWord(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	gvLongSeed(t, pool, gvLongText(190, "Absatz"), gvLongText(190, "Abschnitt"))
	calls := gvLongSeam(t, gvSays("A"))
	gvLongRun(t, pool, gvLongRouter(gvLongRow{"row", 0}))
	row := gvLongRouter(gvLongRow{"row", 131072})
	gvR2Batch(t, pool)
	if st := gvLongRun(t, pool, row); st.Picked != 0 || len(*calls) != 1 {
		t.Fatalf("a judged block was picked again by itself: %+v, %d calls", st, len(*calls))
	}
	if tag, err := pool.Exec(ctx, gvJudgeLongAgainSQL); err != nil || tag.RowsAffected() != 1 {
		t.Fatalf("handing back: %v %v, want N alone", tag, err)
	}
	gvR2Batch(t, pool)
	gvLongRun(t, pool, row)
	if s := gvRead(t, pool, gvNew); !s.archived || s.verdict != guard.VerdictSame {
		t.Errorf("N judged again on its whole text: %+v, want archived", s)
	}
}

func gvLongHosts(calls []gvLongCall) []string {
	var out []string
	for _, c := range calls {
		out = append(out, c.host)
	}
	return out
}

// A pair one row holds goes to that row only: the smaller row in front of it
// is not sent the pair, and while the row that holds it is out of reach the
// block waits, instead of being judged for good on a cut text by the other.
// Base: the first row of the chain got the cut pair and N was kept.
func TestGuardVerdictLong_GoesToTheRowsThatHoldThePair(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	gvLongSeed(t, pool, gvLongText(190, "Absatz"), gvLongText(190, "Abschnitt"))
	router := gvLongRouter(gvLongRow{"small", 16384}, gvLongRow{"undeclared", 0}, gvLongRow{"large", 131072})

	down := gvLongSeam(t, func(string) (*llm.ChatResponse, error) { return nil, gvDown() })
	if st := gvLongRun(t, pool, router); st.Deferred != 1 {
		t.Errorf("pass with the large row down: %+v, want the block deferred", st)
	}
	if got := gvLongHosts(*down); !slices.Equal(got, []string{"large"}) {
		t.Errorf("rows asked: %v, want the large one alone", got)
	}
	if s := gvRead(t, pool, gvNew); s.archived || s.status != "needs_review" || s.verdict != "" || !s.retryAt {
		t.Fatalf("N with the large row down: %+v, want it waiting", s)
	}

	gvR2Due(t, pool, gvNew)
	up := gvLongSeam(t, gvSays("A"))
	gvLongRun(t, pool, router)
	if got := gvLongHosts(*up); !slices.Equal(got, []string{"large", "large"}) {
		t.Errorf("rows asked: %v, want the large one in both orders", got)
	}
	if s := gvRead(t, pool, gvNew); !s.archived {
		t.Errorf("N judged by the large row: %+v, want archived", s)
	}
}

// While the row that holds the pair is in an active disable profile (the
// eject switch) the block waits, without a call and uncounted; the smaller
// row would settle it on a cut text. Once the row is switched off for good
// the smaller row judges the cut pair.
func TestGuardVerdictLong_WaitsForAParkedRow(t *testing.T) {
	for _, off := range []bool{false, true} {
		t.Run(fmt.Sprintf("switched off %v", off), func(t *testing.T) {
			pool := testdb.SetupTestDB(t)
			gvLongSeed(t, pool, gvLongText(190, "Absatz"), gvLongText(190, "Abschnitt"))
			router := gvLongRouter(gvLongRow{"small", 16384}, gvLongRow{"large", 131072})
			rows := slices.Clone(router.Pool.Snapshot())
			rows[1].Enabled = !off
			router.Pool.SeedSnapshotDisabledByForTest(rows, map[string]string{"large-id": "eject"})
			calls := gvLongSeam(t, gvSays("F"))
			gvLongRun(t, pool, router)
			s := gvRead(t, pool, gvNew)
			if off {
				if got := gvLongHosts(*calls); !slices.Equal(got, []string{"small"}) || s.status != "clean" {
					t.Errorf("the large row switched off: rows asked %v, N %+v; want the small row's verdict", got, s)
				}
				return
			}
			if w := gvR2Waiting(t, pool, gvNew); len(*calls) != 0 || s.status != "needs_review" || w.deferred != string(guard.VerdictDeferNoBackend) || w.attempts != 0 {
				t.Errorf("the large row parked: %d calls, N %+v %+v; want it waiting, uncounted, no_backend", len(*calls), s, w)
			}
		})
	}
}

// A whole pair stays with the rows whose own window holds it, whatever the
// other rules of the windows say (#745): the operator's floor for a row that
// declares none lets that row into a call of the measured form, not into this
// one, and hundreds of tags, which that form may cut, are shown to the last.
func TestGuardVerdictLong_TagsAndTheFloorChangeNothingWhole(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	gvLongSeed(t, pool, gvLongText(100, "Absatz"), gvLongText(100, "Abschnitt"))
	tags := make([]string, 300)
	for i := range tags {
		tags[i] = fmt.Sprintf("schlagwort-%03d-der-messreihe", i)
	}
	if _, err := pool.Exec(context.Background(), `UPDATE context_blocks SET tags = $1 WHERE id = ANY($2::uuid[])`, tags, []string{gvNew, gvOld}); err != nil {
		t.Fatal(err)
	}
	router := gvLongRouter(gvLongRow{"undeclared", 0}, gvLongRow{"large", 131072})
	router.WindowFallback = 1 << 20
	calls := gvLongSeam(t, gvSays("A"))
	gvLongRun(t, pool, router)
	if got := gvLongHosts(*calls); !slices.Equal(got, []string{"large", "large"}) {
		t.Fatalf("rows asked: %v, want the declared one in both orders", got)
	}
	for i, call := range *calls {
		if strings.Contains(call.user, "gekürzt") || strings.Count(call.user, tags[len(tags)-1]) != 2 ||
			!strings.Contains(call.user, "Absatz 100:") || !strings.Contains(call.user, "Abschnitt 100:") {
			t.Errorf("call %d does not show both blocks whole with every tag", i)
		}
	}
	if s := gvRead(t, pool, gvNew); !s.archived {
		t.Errorf("N: %+v, want archived", s)
	}
}

// A long pair whose whole form failed is asked cut when the row had the
// prompt and the block has failed before: a refused request, an answer cut at
// its cap, a timeout, a server fault, an answer without a letter. The block
// gets the verdict it got before, instead of using up its sixteen attempts on
// a prompt that fails each time. Where the second order fails, the first
// stands and nothing confirms it.
func TestGuardVerdictLong_AWholePairThatFailsIsAskedCut(t *testing.T) {
	for name, tc := range map[string]struct {
		reason string
		failed func() (*llm.ChatResponse, error)
	}{
		"refused": {"rejected", func() (*llm.ChatResponse, error) { return nil, &httpx.StatusError{Code: http.StatusBadRequest} }},
		"cut at the cap": {"cut", func() (*llm.ChatResponse, error) {
			r := gvLetter("A")
			r.FinishReason = "length"
			return r, nil
		}},
		"timeout":      {"backend", func() (*llm.ChatResponse, error) { return nil, context.DeadlineExceeded }},
		"server fault": {"backend", func() (*llm.ChatResponse, error) { return nil, gvDown() }},
		"no letter": {"no_letter", func() (*llm.ChatResponse, error) {
			return &llm.ChatResponse{Message: llm.Message{Content: "Ich denke, die Blöcke"}, Thought: true}, nil
		}},
	} {
		for _, order := range []string{"first", "second"} {
			t.Run(name+", "+order+" order", func(t *testing.T) {
				pool := testdb.SetupTestDB(t)
				gvLongSeed(t, pool, gvLongText(190, "Absatz"), gvLongText(190, "Abschnitt"))
				var forms []string
				mockChatJSON(t, func(_ context.Context, _, _, _ string, _ *bool, sys, usr string, _ llm.Options, _ time.Duration) (*llm.ChatResponse, error) {
					nFirst := strings.Index(usr, "NEUER BLOCK (N)") < strings.Index(usr, "KANDIDAT (C)")
					switch {
					case gvCutPrompt(usr):
						forms = append(forms, "cut")
						return gvLetter("D"), nil
					case nFirst == (order == "first"):
						forms = append(forms, "whole failed")
						return tc.failed()
					}
					forms = append(forms, "whole")
					return gvUsage(gvLetter("A"), sys, usr), nil
				})
				router := gvLongRouter(gvLongRow{"large", 131072})
				if st := gvLongRun(t, pool, router); st.Deferred != 1 || slices.Contains(forms, "cut") {
					t.Fatalf("the first failure: %+v, asked %v; want the block deferred like after any failure", st, forms)
				}
				gvR2Due(t, pool, gvNew)
				forms = nil
				gvLongRun(t, pool, router)
				want, verdict, why := []string{"whole failed", "cut"}, guard.VerdictOverlap, ""
				if order == "second" {
					want, verdict, why = []string{"whole", "whole failed"}, guard.VerdictUnsure, "no second order"
				}
				if !slices.Equal(forms, want) {
					t.Errorf("asked %v, want %v", forms, want)
				}
				if s := gvRead(t, pool, gvNew); s.archived || s.status != "clean" || s.verdict != verdict {
					t.Errorf("N: %+v, want kept, %s", s, verdict)
				}
				var audit string
				if err := pool.QueryRow(context.Background(), `SELECT COALESCE(metadata->>'whole_failed', '') FROM context_write_log
					WHERE block_id = $1::uuid AND starts_with(decision, 'verdict_')`, gvNew).Scan(&audit); err != nil {
					t.Fatal(err)
				}
				if _, got, _ := gvLongAudit(t, pool); audit != tc.reason || got != why {
					t.Errorf("audit: whole_failed %q, not_archived %q; want %q, %q", audit, got, tc.reason, why)
				}
			})
		}
	}
}

// A row that cannot be reached, or stays parked, does not hold a block for
// good: from half of a block's tries on the pair is asked cut when the row
// still does not take it. A row that is back by then gets the pair whole.
func TestGuardVerdictLong_ARowThatStaysAwayHoldsNoBlock(t *testing.T) {
	tries := func(t *testing.T, pool *pgxpool.Pool, n int) {
		t.Helper()
		if _, err := pool.Exec(context.Background(), `UPDATE context_blocks SET metadata = metadata || jsonb_build_object('guard_verdict_waits', $2::int) - 'guard_verdict_retry_at'
			WHERE id = $1::uuid`, gvNew, n); err != nil {
			t.Fatal(err)
		}
	}
	for name, tc := range map[string]struct {
		waits  int
		parked bool
		back   bool
		status string
		hosts  []string
	}{
		"not reached, before":  {guardVerdictWholeTries - 1, false, false, "needs_review", []string{"large"}},
		"not reached, then":    {guardVerdictWholeTries, false, false, "clean", []string{"large", "small"}},
		"parked, before":       {guardVerdictWholeTries - 1, true, false, "needs_review", nil},
		"parked, then":         {guardVerdictWholeTries, true, false, "clean", []string{"small"}},
		"back after long time": {guardVerdictWholeTries + 3, false, true, "archived_verdict", []string{"large", "large"}},
	} {
		t.Run(name, func(t *testing.T) {
			pool := testdb.SetupTestDB(t)
			gvLongSeed(t, pool, gvLongText(190, "Absatz"), gvLongText(190, "Abschnitt"))
			router := gvLongRouter(gvLongRow{"small", 16384}, gvLongRow{"large", 131072})
			if tc.parked {
				router.Pool.SeedSnapshotDisabledByForTest(slices.Clone(router.Pool.Snapshot()), map[string]string{"large-id": "eject"})
			}
			tries(t, pool, tc.waits)
			calls := gvLongSeam(t, func(host string) (*llm.ChatResponse, error) {
				if host == "large" && !tc.back {
					return nil, &httpx.StatusError{Code: http.StatusBadGateway}
				}
				return gvLetter("A"), nil
			})
			gvLongRun(t, pool, router)
			if got := gvLongHosts(*calls); !slices.Equal(got, tc.hosts) {
				t.Errorf("rows asked: %v, want %v", got, tc.hosts)
			}
			if s := gvRead(t, pool, gvNew); s.status != tc.status {
				t.Errorf("N: %+v, want %s", s, tc.status)
			}
		})
	}
}

// Waiting for a parked row is never an attempt, also when an earlier
// candidate of the block was asked in the same pass.
func TestGuardVerdictLong_AParkedRowCostsNoAttempt(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	gvLongSeed(t, pool, gvLongText(40, "Absatz"), gvLongText(190, "Abschnitt"))
	near := gvVec(0)
	near[1] = 0.05 // C is nearer, the short candidate comes second; both above the threshold
	gvInsert(t, pool, gvOther, "private", "Kurze Notiz", "KURZE Notiz.", gvVec(0), time.Date(2026, 12, 1, 13, 0, 0, 0, time.UTC))
	if _, err := pool.Exec(context.Background(), `UPDATE context_blocks SET embedding = $2 WHERE id = $1::uuid`, gvOld, pgvec.NewVector(near)); err != nil {
		t.Fatal(err)
	}
	router := gvLongRouter(gvLongRow{"small", 32768}, gvLongRow{"large", 131072})
	router.Pool.SeedSnapshotDisabledByForTest(slices.Clone(router.Pool.Snapshot()), map[string]string{"large-id": "eject"})
	calls := gvLongSeam(t, gvSays("F"))
	gvLongRun(t, pool, router)
	if w := gvR2Waiting(t, pool, gvNew); len(*calls) != 1 || w.attempts != 0 || w.deferred != string(guard.VerdictDeferNoBackend) {
		t.Errorf("%d calls, N %+v; want the short candidate asked and the block waiting uncounted", len(*calls), w)
	}
}

// Where the usage of the second order's answer does not bear out that it was
// read whole, the first is not confirmed: N is kept and the audit says why.
func TestGuardVerdictLong_ASecondOrderNotReadWholeConfirmsNothing(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	gvLongSeed(t, pool, gvLongText(190, "Absatz"), gvLongText(190, "Abschnitt"))
	n := 0
	calls := gvLongSeam(t, func(string) (*llm.ChatResponse, error) {
		a := gvLetter("A")
		if n++; n == 2 {
			a.PromptTokens = 2000
		}
		return a, nil
	})
	gvLongRun(t, pool, gvLongRouter(gvLongRow{"large", 131072}))
	if s := gvRead(t, pool, gvNew); len(*calls) != 2 || s.archived || s.verdict != guard.VerdictUnsure {
		t.Errorf("%d calls, N %+v; want two and N kept", len(*calls), s)
	}
	var doubt string
	if err := pool.QueryRow(context.Background(), `SELECT COALESCE(metadata->>'whole_unproven', '') FROM context_write_log
		WHERE block_id = $1::uuid AND decision = 'verdict_unsure'`, gvNew).Scan(&doubt); err != nil || doubt != "too_few_tokens" {
		t.Errorf("whole_unproven %q (%v), want too_few_tokens", doubt, err)
	}
}

// The model's word was measured on contents up to 6 000 characters. A longer
// N it calls the same is archived only when every value of N stands in C: a
// changed number in the middle keeps N, also where C holds the new number
// elsewhere, and so does a value N adds, with one call and the reason in the
// audit. The same change in a short N is the model's to find, as measured.
func TestGuardVerdictLong_AValueCDoesNotHaveKeepsN(t *testing.T) {
	for name, tc := range map[string]struct {
		paras    int
		from, to string // %d: a number of the middle paragraph
		archived bool
		calls    int
	}{
		"changed":                  {100, "Lauf %d ", "Lauf 8123 ", false, 1},
		"changed to one C has too": {100, "Lauf %d ", "Lauf 7001 ", false, 1},
		"added":                    {100, "Lauf %d ", "Lauf %[1]d (Nachtrag 8123) ", false, 1},
		"just over the length":     {27, "Lauf %d ", "Lauf 8123 ", false, 1},
		"short":                    {20, "Lauf %d ", "Lauf 8123 ", true, 2},
	} {
		t.Run(name, func(t *testing.T) {
			pool := testdb.SetupTestDB(t)
			n := gvLongText(tc.paras, "Absatz")
			from := fmt.Sprintf(tc.from, 7000+tc.paras/2)
			to := tc.to
			if strings.Contains(to, "%") {
				to = fmt.Sprintf(to, 7000+tc.paras/2)
			}
			if strings.Count(n, from) != 1 {
				t.Fatalf("premise: %q stands %d times in N", from, strings.Count(n, from))
			}
			n = strings.Replace(n, from, to, 1)
			if long := utf8.RuneCountInString(n) > guardVerdictContentCap; long == tc.archived {
				t.Fatalf("premise: N holds %d runes", utf8.RuneCountInString(n))
			}
			gvLongSeed(t, pool, n, gvLongText(tc.paras, "Abschnitt"))
			calls := gvLongSeam(t, gvSays("A"))
			gvLongRun(t, pool, gvLongRouter(gvLongRow{"large", 131072}))
			if len(*calls) != tc.calls {
				t.Errorf("%d calls, want %d", len(*calls), tc.calls)
			}
			if s := gvRead(t, pool, gvNew); s.archived != tc.archived {
				t.Errorf("N with a value C does not have: %+v, want archived %v", s, tc.archived)
			}
			if tc.archived {
				return
			}
			var missing int
			if err := pool.QueryRow(context.Background(), `SELECT COALESCE((metadata->>'values_missing')::int, 0) FROM context_write_log
				WHERE block_id = $1::uuid AND decision = 'verdict_unsure'`, gvNew).Scan(&missing); err != nil {
				t.Fatal(err)
			}
			if _, why, nCut := gvLongAudit(t, pool); why != "values" || missing != 1 || nCut {
				t.Errorf("audit: not_archived %q, values_missing %d, n_cut %v; want values, 1, whole", why, missing, nCut)
			}
		})
	}
}
