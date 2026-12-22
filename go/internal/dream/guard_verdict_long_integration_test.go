//go:build integration

package dream

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/blocktype"
	"github.com/GottZ/ctx/internal/guard"
	"github.com/GottZ/ctx/internal/llm"
	"github.com/GottZ/ctx/internal/promptguard"
	"github.com/GottZ/ctx/internal/testdb"
)

// A block over 6 000 characters and the verdict (issue #674, point 1): it was
// judged on its first 6 000 characters and never archived, so long duplicates
// stayed for good. What the prompt can show, and so what the verdict can
// archive, is a question of the window of the row that answers.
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

// gvLongSeam answers every call with answer(host) and records the calls.
func gvLongSeam(t *testing.T, answer func(host string) (*llm.ChatResponse, error)) *[]gvLongCall {
	t.Helper()
	calls := &[]gvLongCall{}
	mockChatJSON(t, func(_ context.Context, host, _, _ string, _ *bool, sys, usr string, _ llm.Options, _ time.Duration) (*llm.ChatResponse, error) {
		*calls = append(*calls, gvLongCall{host, sys, usr})
		return answer(host)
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

// A long N the model calls the same in both orders is archived where the pair
// fits: under the ceiling every row is sent on any row, above it on a row
// whose window holds the pair whole beside the answer. The prompt shows both
// contents whole. Base: kept, unsure, at every length over 6 000.
func TestGuardVerdictLong_ArchivesWhereThePairFits(t *testing.T) {
	for name, tc := range map[string]struct {
		paras, window int
	}{
		"under the ceiling, no window declared":  {40, 0},
		"above the ceiling, a window that holds": {190, 131072},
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
				if strings.Contains(call.user, "hier gekürzt") || !strings.Contains(call.user, "Absatz "+fmt.Sprint(tc.paras)+":") ||
					!strings.Contains(call.user, "Abschnitt "+fmt.Sprint(tc.paras)+":") {
					t.Errorf("call %d does not show both contents whole", i)
				}
				if size := utf8.RuneCountInString(call.system) + utf8.RuneCountInString(call.user); (size > promptguard.BudgetGuardVerdict) != (tc.window > 0) {
					t.Errorf("premise: call %d renders %d runes against the ceiling of %d", i, size, promptguard.BudgetGuardVerdict)
				}
			}
			if s := gvRead(t, pool, gvNew); !s.archived || s.status != "archived_verdict" || s.verdict != guard.VerdictSame {
				_, why, _ := gvLongAudit(t, pool)
				t.Errorf("N after 'same' in both orders: %+v (not_archived %q), want archived", s, why)
			}
		})
	}
}

// A pair no row's window holds is judged on what the ceiling shows, as
// before: N is cut, so the verdict can link or keep it and never archives it,
// and the audit says that N was cut.
func TestGuardVerdictLong_NoWindowHoldsThePair(t *testing.T) {
	for name, window := range map[string]int{"none declared": 0, "too small": 32768} {
		t.Run(name, func(t *testing.T) {
			pool := testdb.SetupTestDB(t)
			gvLongSeed(t, pool, gvLongText(190, "Absatz"), gvLongText(190, "Abschnitt"))
			calls := gvLongSeam(t, gvSays("A"))
			gvLongRun(t, pool, gvLongRouter(gvLongRow{"row", window}))
			if len(*calls) != 1 || !strings.Contains((*calls)[0].user, "hier gekürzt") {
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

// A pair one row holds goes to that row only: the smaller row in front of it
// is not sent the pair, and while the row that holds it is out of reach the
// block waits, instead of being judged for good on a cut text by the other.
// Base: the first row of the chain got the cut pair and N was kept.
func TestGuardVerdictLong_GoesToTheRowsThatHoldThePair(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	gvLongSeed(t, pool, gvLongText(190, "Absatz"), gvLongText(190, "Abschnitt"))
	router := gvLongRouter(gvLongRow{"small", 16384}, gvLongRow{"undeclared", 0}, gvLongRow{"large", 131072})
	hosts := func(calls []gvLongCall) []string {
		var out []string
		for _, c := range calls {
			out = append(out, c.host)
		}
		return out
	}

	down := gvLongSeam(t, func(string) (*llm.ChatResponse, error) { return nil, gvDown() })
	if st := gvLongRun(t, pool, router); st.Deferred != 1 {
		t.Errorf("pass with the large row down: %+v, want the block deferred", st)
	}
	if got := hosts(*down); !slices.Equal(got, []string{"large"}) {
		t.Errorf("rows asked: %v, want the large one alone", got)
	}
	if s := gvRead(t, pool, gvNew); s.archived || s.status != "needs_review" || s.verdict != "" || !s.retryAt {
		t.Fatalf("N with the large row down: %+v, want it waiting", s)
	}

	gvR2Due(t, pool, gvNew)
	up := gvLongSeam(t, gvSays("A"))
	gvLongRun(t, pool, router)
	if got := hosts(*up); !slices.Equal(got, []string{"large", "large"}) {
		t.Errorf("rows asked: %v, want the large one in both orders", got)
	}
	if s := gvRead(t, pool, gvNew); !s.archived {
		t.Errorf("N judged by the large row: %+v, want archived", s)
	}
}

// The model's word was measured on contents up to 6 000 characters. A longer
// N it calls the same is archived only when every value of N stands in C: one
// changed number in the middle of 24 000 characters keeps N, with one call
// and the reason in the audit. The same change in a short N is the model's to
// find, as measured.
func TestGuardVerdictLong_AValueCDoesNotHaveKeepsN(t *testing.T) {
	for name, tc := range map[string]struct {
		paras    int
		archived bool
		calls    int
	}{
		"long":  {100, false, 1},
		"short": {20, true, 2},
	} {
		t.Run(name, func(t *testing.T) {
			pool := testdb.SetupTestDB(t)
			n := gvLongText(tc.paras, "Absatz")
			mid := fmt.Sprintf("Lauf %d ", 7000+tc.paras/2)
			if strings.Count(n, mid) != 1 {
				t.Fatalf("premise: %q stands %d times in N", mid, strings.Count(n, mid))
			}
			if long := utf8.RuneCountInString(n) > guardVerdictContentCap; long == tc.archived {
				t.Fatalf("premise: N holds %d runes", utf8.RuneCountInString(n))
			}
			gvLongSeed(t, pool, strings.Replace(n, mid, "Lauf 8123 ", 1), gvLongText(tc.paras, "Abschnitt"))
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
