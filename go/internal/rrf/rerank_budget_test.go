package rrf

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"unicode/utf8"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/promptguard"
)

// Issue #733 point 2: BudgetRerankJudge was held by a static product of the
// raw content cap and the document count; the prompt carries the content
// through GuardText inside a nonce block, under a header line with the guarded
// category and title nobody counted.

// judgeKinds are texts whose rendering grows by what the guard adds.
var judgeKinds = map[string]string{
	"prose":   "the quick brown fox jumps over the lazy dog ",
	"code":    `<div class="x">&nbsp;</div> `,
	"openers": "<|",
	"quote":   `"`,
}

func judgeText(unit string, runes int) string {
	r := []rune(strings.Repeat(unit, runes/utf8.RuneCountInString(unit)+1))
	return string(r[:runes])
}

func judgeWorstDocs(unit string, titleRunes int) []SearchResult {
	docs := make([]SearchResult, RerankMaxDocs)
	for i := range docs {
		docs[i] = SearchResult{ID: fmt.Sprintf("d%02d", i+1), Scope: "s", Title: judgeText(unit, titleRunes),
			Category: judgeText(unit, min(titleRunes, 100)), Content: judgeText(unit, 2000), RRFScore: 1 / float64(i+2)}
	}
	return docs
}

// TestRerankJudgePromptStaysInItsBudget: the judge prompt over 15 documents
// at the content cap renders within BudgetRerankJudge for every kind of
// text, with short titles and with titles at the write path's 500-byte cap,
// a one-word query and one of 4 000 runes. Base (origin/root d5503f55,
// one-word query, short titles): 8 567 runes of prose, 20 567 of ChatML
// openers, 38 567 of quotes; 116 536 with long titles and a long query.
//
// Falsifying implementation: the base's raw cap with no budget pass.
func TestRerankJudgePromptStaysInItsBudget(t *testing.T) {
	for kind, unit := range judgeKinds {
		for _, titleRunes := range []int{1, 500} {
			for _, query := range []string{"q", judgeText(judgeKinds["prose"], 4000)} {
				system, user := buildRerankJudgePromptWith("0123456789abcdef", query, judgeWorstDocs(unit, titleRunes), promptguard.BudgetRerankJudge)
				if n := utf8.RuneCountInString(system) + utf8.RuneCountInString(user); n > promptguard.BudgetRerankJudge {
					t.Errorf("%s, titles of %d runes, query of %d runes: the judge prompt renders %d runes against a budget of %d",
						kind, titleRunes, utf8.RuneCountInString(query), n, promptguard.BudgetRerankJudge)
				}
			}
		}
	}
}

// TestRerankJudgeBudgetSizesProse: the budget holds the prose worst case of
// all its caps without cutting anything: 15 documents at RerankContentLimit,
// every title at the write path's 500 bytes, every category at the column's
// 100 characters, and the query at the query handler's 10 KiB
// (handler/query.go refuses a longer one; it is the judge's only caller).
// 27 776 runes, 29 511 at the escape density of the live corpus's 90th
// percentile (promptguard/budget.go). Sized with one-rune titles and a query of 4 000
// before (14 039; review of #743), where 500-rune titles left two documents
// out beside a one-word query. It goes red the day a cap or the count grows
// without the budget.
func TestRerankJudgeBudgetSizesProse(t *testing.T) {
	const queryCap = 10 * 1024
	for _, unit := range []string{judgeKinds["prose"], "abcdefghij", strings.Repeat("a", 66) + `"`} {
		system, user, shown, rep := rerankJudgePrompt("0123456789abcdef", judgeText(unit, queryCap), judgeWorstDocs(unit, 500), promptguard.BudgetRerankJudge)
		if rep.Err != nil || rep.Cut() || shown != RerankMaxDocs {
			t.Errorf("prose %q at the caps: %d documents shown, report %+v; want all %d, nothing cut within %d",
				unit[:4], shown, rep, RerankMaxDocs, promptguard.BudgetRerankJudge)
		}
		t.Logf("prose %q at the caps renders %d of %d runes", unit[:4],
			utf8.RuneCountInString(system)+utf8.RuneCountInString(user), promptguard.BudgetRerankJudge)
	}
}

// judgeStub answers with one score per document its prompt shows, in
// descending order, and keeps the prompt.
type judgeStub struct {
	srv  *httptest.Server
	mu   sync.Mutex
	runs int
	docs int
}

func newJudgeStub(t *testing.T) *judgeStub {
	t.Helper()
	j := &judgeStub{}
	j.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		var req struct {
			Messages []struct{ Content string } `json:"messages"`
		}
		_ = json.Unmarshal(b, &req)
		runes, docs := 0, 0
		for _, m := range req.Messages {
			runes += utf8.RuneCountInString(m.Content)
			docs += strings.Count(m.Content, `kind="doc"`)
		}
		j.mu.Lock()
		j.runs, j.docs = runes, docs
		j.mu.Unlock()
		scores := make([]string, docs)
		for i := range scores {
			scores[i] = fmt.Sprint(10 - i%10)
		}
		content, _ := json.Marshal("[" + strings.Join(scores, ",") + "]")
		fmt.Fprintf(w, `{"message":{"role":"assistant","content":%s},"eval_count":1,"prompt_eval_count":1}`, content)
	}))
	t.Cleanup(j.srv.Close)
	return j
}

// TestRerankJudgeScoresWhatItsBudgetShows: on the wire the judge prompt over
// quote-dense documents stays within its budget, the judge scores exactly
// the documents it shows, and the documents the budget leaves out keep their
// place behind the scored ones, unscored like the documents past
// RerankMaxDocs. Base: 38 567 runes on the wire against 16 000.
func TestRerankJudgeScoresWhatItsBudgetShows(t *testing.T) {
	j := newJudgeStub(t)
	bpool := backends.NewPool(nil, nil)
	bpool.SeedSnapshotForTest([]backends.Backend{{
		ID: "judge", Name: "judge", Host: j.srv.URL, Protocol: backends.ProtocolOllama,
		Trust: backends.TrustFull, Enabled: true, Priority: 1,
		Roles:    []string{backends.RoleSynthesis},
		ModelMap: map[string]backends.ModelSpec{"default": {Model: "m"}},
	}})
	results := judgeWorstDocs(judgeKinds["quote"], 1)
	out, err := Rerank(context.Background(), nil, bpool, nil, "", backends.SensPublic, "q", results, "", 0, rerankTestAdmission(t))
	if err != nil {
		t.Fatalf("Rerank: %v", err)
	}
	j.mu.Lock()
	runes, docs := j.runs, j.docs
	j.mu.Unlock()
	if runes > promptguard.BudgetRerankJudge {
		t.Errorf("the judge prompt on the wire carries %d runes against a budget of %d", runes, promptguard.BudgetRerankJudge)
	}
	if docs == 0 || docs >= RerankMaxDocs {
		t.Fatalf("the judge was shown %d of %d documents; want the budget to leave some out", docs, RerankMaxDocs)
	}
	scored := 0
	for i, r := range out {
		if r.RerankScore != nil && *r.RerankScore > 0 {
			scored++
			if i >= docs {
				t.Errorf("a scored document ranks at %d, behind an unscored one", i+1)
			}
		}
	}
	if scored != docs {
		t.Errorf("%d documents carry a score, want the %d the judge was shown", scored, docs)
	}
}

// TestRerankJudgeQueryOverItsBudgetMakesNoCall: a query whose guarded line
// alone outgrows BudgetRerankJudge (the handler admits 10 KB, quotes render as
// six runes) makes no call; the judge fails open with an error, the results
// keep their order unscored. Base: the call went out with the prompt over its
// budget.
func TestRerankJudgeQueryOverItsBudgetMakesNoCall(t *testing.T) {
	j := newJudgeStub(t)
	bpool := backends.NewPool(nil, nil)
	bpool.SeedSnapshotForTest([]backends.Backend{{
		ID: "judge", Name: "judge", Host: j.srv.URL, Protocol: backends.ProtocolOllama,
		Trust: backends.TrustFull, Enabled: true, Priority: 1,
		Roles:    []string{backends.RoleSynthesis},
		ModelMap: map[string]backends.ModelSpec{"default": {Model: "m"}},
	}})
	results := judgeWorstDocs(judgeKinds["prose"], 1)
	out, err := Rerank(context.Background(), nil, bpool, nil, "", backends.SensPublic, strings.Repeat(`"`, 10*1024), results, "", 0, rerankTestAdmission(t))
	if err == nil {
		t.Error("no error for a query over the judge's budget")
	}
	j.mu.Lock()
	runes := j.runs
	j.mu.Unlock()
	if runes != 0 {
		t.Errorf("the judge got a prompt of %d runes, want no call", runes)
	}
	for i, r := range out {
		if r.ID != results[i].ID || r.RerankScore != nil {
			t.Fatalf("result %d is %s (score %v), want the input order unscored", i, r.ID, r.RerankScore)
		}
	}
}

// TestRerankJudgePromptFitsTheLargestWindow (#745): the judge prompt is held
// to the largest window of the synthesis rows below the pipeline's ceiling,
// and goes to a row that holds it: a small row before a large one is left out
// and takes no document away; where every row is small, the documents the
// largest has no room for are left out. Base: 15 documents of prose went out
// at 8 567 runes to the first row, which holds 7 372.
func TestRerankJudgePromptFitsTheLargestWindow(t *testing.T) {
	const window = 4096
	small, large := newJudgeStub(t), newJudgeStub(t)
	row := func(id string, j *judgeStub, prio, w int) backends.Backend {
		return backends.Backend{ID: id, Name: id, Host: j.srv.URL, Protocol: backends.ProtocolOllama,
			Trust: backends.TrustFull, Enabled: true, Priority: prio, NumCtx: w, Roles: []string{backends.RoleSynthesis},
			ModelMap: map[string]backends.ModelSpec{"default": {Model: "m"}}}
	}
	judge := func(rows ...backends.Backend) {
		t.Helper()
		bpool := backends.NewPool(nil, nil)
		bpool.SeedSnapshotForTest(rows)
		if _, err := Rerank(context.Background(), nil, bpool, nil, "", backends.SensPublic, "q", judgeWorstDocs(judgeKinds["prose"], 1), "", 0, rerankTestAdmission(t)); err != nil {
			t.Fatalf("Rerank: %v", err)
		}
	}
	got := func(j *judgeStub) (runes, docs int) {
		j.mu.Lock()
		defer j.mu.Unlock()
		return j.runs, j.docs
	}
	judge(row("small", small, 2, window), row("large", large, 1, 393216))
	if runes, _ := got(small); runes != 0 {
		t.Errorf("the small row got %d runes, it holds %d", runes, promptguard.RuneBudget(window))
	}
	if _, docs := got(large); docs != RerankMaxDocs {
		t.Errorf("the large row was shown %d of %d documents", docs, RerankMaxDocs)
	}
	judge(row("small", small, 2, window), row("smaller", large, 3, 2048))
	runes, docs := got(small)
	if runes == 0 || runes > promptguard.RuneBudget(window) {
		t.Errorf("%d runes on the wire, the largest window holds %d", runes, promptguard.RuneBudget(window))
	}
	if docs == 0 || docs >= RerankMaxDocs {
		t.Errorf("%d of %d documents shown, want some left out", docs, RerankMaxDocs)
	}
}

// TestRerankPromptIsBuiltForARowThatCanBeAsked (#745): a large row below the
// documents' trust, or one that cools down, does not size the judge prompt:
// the small healthy row gets one it holds.
func TestRerankPromptIsBuiltForARowThatCanBeAsked(t *testing.T) {
	const window = 4096
	for name, mut := range map[string]func(p *backends.Pool, rows []backends.Backend){
		"below the trust": func(p *backends.Pool, rows []backends.Backend) {
			rows[0].Trust = backends.TrustPublic
			p.SeedSnapshotForTest(rows)
		},
		"in cooldown": func(p *backends.Pool, rows []backends.Backend) {
			p.ReportFailure(rows[0].ID, backends.ClassTransport, 0)
		},
	} {
		large, small := newJudgeStub(t), newJudgeStub(t)
		rows := make([]backends.Backend, 0, 2)
		for i, j := range []*judgeStub{large, small} {
			rows = append(rows, backends.Backend{ID: fmt.Sprint("row", i), Name: fmt.Sprint("row", i), Host: j.srv.URL, Protocol: backends.ProtocolOllama,
				Trust: backends.TrustFull, Enabled: true, Priority: 2 - i, NumCtx: []int{393216, window}[i], Roles: []string{backends.RoleSynthesis},
				ModelMap: map[string]backends.ModelSpec{"default": {Model: "m"}}})
		}
		bpool := backends.NewPool(nil, nil)
		bpool.SeedSnapshotForTest(rows)
		mut(bpool, rows)
		if _, err := Rerank(context.Background(), nil, bpool, nil, "", backends.SensPersonal, "q", judgeWorstDocs(judgeKinds["prose"], 1), "", 0, rerankTestAdmission(t)); err != nil {
			t.Errorf("%s: %v", name, err)
		}
		if large.runs != 0 || small.docs == 0 || small.runs > promptguard.RuneBudget(window) {
			t.Errorf("%s: large row %d runes, small row %d runes with %d documents; want the small one alone, within %d",
				name, large.runs, small.runs, small.docs, promptguard.RuneBudget(window))
		}
	}
}
