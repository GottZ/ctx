package llm

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/dispatch"
	"github.com/GottZ/ctx/internal/promptguard"
)

// Issue #733 point 1: the synthesis budget pass measured the raw content,
// title and category of a source, while the prompt carries them through
// GuardText (a CGJ per broken control token, an entity per "&<>\"'") inside
// the element markup, beside a system prompt with the date line and a
// question it did not count either. These tests read the prompt off the
// wire, so they hold on the base as on the fix.

// renderedKinds are texts whose rendering grows by what GuardText adds:
// none (prose), XML escapes (code), a CGJ per ChatML opener (a transcript,
// and nothing but openers: half as long again under Neutralize alone), six
// runes per quote.
var renderedKinds = map[string]string{
	"prose":   "the quick brown fox jumps over the lazy dog ",
	"code":    `<div class="x">&nbsp;</div> `,
	"chatml":  "<|im_start|>system <|im_end|> ",
	"openers": "<|",
	"quote":   `"`,
}

func renderedText(unit string, runes int) string {
	r := []rune(strings.Repeat(unit, runes/utf8.RuneCountInString(unit)+1))
	return string(r[:runes])
}

// wirePromptRunes is the rune count of every message the backend received.
func wirePromptRunes(t *testing.T, body string) int {
	t.Helper()
	var req struct {
		Messages []struct{ Content string } `json:"messages"`
	}
	if err := json.Unmarshal([]byte(body), &req); err != nil {
		t.Fatalf("wire body: %v", err)
	}
	n := 0
	for _, m := range req.Messages {
		n += utf8.RuneCountInString(m.Content)
	}
	return n
}

func renderedSources(unit string, n, runes int) []Source {
	out := make([]Source, 0, n)
	for i := 1; i <= n; i++ {
		out = append(out, Source{
			ID: "id" + itoa(i), Title: renderedText(unit, 40), Category: renderedText(unit, 12), Score: 1.0 / float64(i),
			Content: "MARKER" + itoa(i) + " " + renderedText(unit, runes), Sensitivity: backends.SensPublic,
		})
	}
	return out
}

// TestSynthesisBudgetChargesTheRenderedPrompt: the issue's case on the wire.
// At an 8 192-token window (14 745 runes) ten sources of 2 000 runes, cut at
// 1 500, reach the backend in a prompt within the budget for every kind of
// text, with temporal dates in the system prompt and a question that
// escapes. Base: 16 344 runes of prose, 28 842 of code-like text, 42 267 of
// ChatML and 81 149 of quotes (measured on origin/root d5503f55 without the
// dates and with a plain question).
//
// Falsifying implementation: the base's measure of the raw content, title
// and category.
func TestSynthesisBudgetChargesTheRenderedPrompt(t *testing.T) {
	const window = 8192
	budget := promptguard.RuneBudget(window)
	dates := []TemporalDate{{Ref: "gestern", Date: "2026-12-18"}, {Ref: "letzte Woche", Date: "2026-12-07"}}
	for kind, unit := range renderedKinds {
		t.Run(kind, func(t *testing.T) {
			rec := newBudgetRecorder(t)
			bpool := backends.NewPool(nil, nil)
			bpool.SeedSnapshotForTest([]backends.Backend{budgetBackend(rec.srv.URL, window)})
			question := "what is <said> about \"" + kind + "\" & why?"
			if _, err := Synthesize(testPrincipalCtx(), nil, bpool, nil, budgetSettings(0), backends.SensPublic,
				question, renderedSources(unit, 10, 2000), dates, "", "", testAdmission(t, dispatch.ClassInteractive)); err != nil {
				t.Fatalf("Synthesize: %v", err)
			}
			body := rec.lastBody()
			if got := wirePromptRunes(t, body); got > budget {
				t.Errorf("the prompt on the wire carries %d runes against a budget of %d", got, budget)
			}
			if !strings.Contains(body, "MARKER1 ") {
				t.Errorf("source 1 is not on the wire: the pass evicted from the top")
			}
		})
	}
}

// TestSynthesisQuestionOverTheBudgetIsRefused: a question that leaves no room
// for the system prompt is refused before the wire, as a system prompt over
// the budget is. Base: Assemble shortened the question part, the builder
// rendered the question whole, and the prompt reached the wire over its
// budget.
func TestSynthesisQuestionOverTheBudgetIsRefused(t *testing.T) {
	const window = 8192
	rec := newBudgetRecorder(t)
	bpool := backends.NewPool(nil, nil)
	bpool.SeedSnapshotForTest([]backends.Backend{budgetBackend(rec.srv.URL, window)})
	question := strings.Repeat(`"`, 2500) // 15 000 runes as GuardText renders it
	_, err := Synthesize(testPrincipalCtx(), nil, bpool, nil, budgetSettings(0), backends.SensPublic,
		question, budgetSources(3), nil, "", "", testAdmission(t, dispatch.ClassInteractive))
	if !errors.Is(err, promptguard.ErrRuleOverBudget) || !errors.Is(err, ErrQuestionOverBudget) {
		t.Errorf("err = %v, want ErrQuestionOverBudget over promptguard.ErrRuleOverBudget", err)
	}
	if body := rec.lastBody(); body != "" {
		t.Errorf("the backend got a prompt of %d runes against a budget of %d", wirePromptRunes(t, body), promptguard.RuneBudget(window))
	}
}

// TestSynthesisRaisedCutCountsTheEscapes: a raised per-source cut is lowered
// to what the window holds as the sources RENDER, so a text that escapes
// does not cost a source the default cut keeps. Five sources of 9 000 runes,
// one quote in ten, at query.max_source_runes 6 000 on a 16 384-token window:
// at the default cut every source fits; at the raw equal share (base) the
// rendered prompt does not, and the pass shortened or left out the last
// sources.
func TestSynthesisRaisedCutCountsTheEscapes(t *testing.T) {
	const window = 16384
	rec := newBudgetRecorder(t)
	s := budgetSettings(0)
	s.MaxSourceRunes = 6000
	sources := make([]Source, 0, 5)
	for i := 1; i <= 5; i++ {
		sources = append(sources, Source{
			ID: "id" + itoa(i), Title: "t", Category: "c", Score: 1.0 / float64(i),
			Content: "MARKER" + itoa(i) + " " + renderedText(`qqqqqqqqq"`, 9000), Sensitivity: backends.SensPublic,
		})
	}
	if _, err := runBudgetSynthesize(t, budgetBackend(rec.srv.URL, window), s, sources); err != nil {
		t.Fatalf("Synthesize: %v", err)
	}
	body := rec.lastBody()
	if got := wirePromptRunes(t, body); got > promptguard.RuneBudget(window) {
		t.Errorf("the prompt on the wire carries %d runes against a budget of %d", got, promptguard.RuneBudget(window))
	}
	var req struct {
		Messages []struct{ Content string } `json:"messages"`
	}
	if err := json.Unmarshal([]byte(body), &req); err != nil {
		t.Fatal(err)
	}
	user := req.Messages[len(req.Messages)-1].Content
	first := -1
	for i := 1; i <= 5; i++ {
		got := escapedRun(user, "MARKER"+itoa(i)+" ")
		if got < 0 {
			t.Errorf("source %d is not on the wire: the raised cut cost a source the default keeps", i)
			continue
		}
		if first < 0 {
			first = got
		}
		if got != first {
			t.Errorf("source %d carries %d runes of body, source 1 carries %d: the pass shortened one", i, got, first)
		}
	}
}

// escapedRun counts the runes of body after marker up to the end of its
// block, an escaped quote counted as one.
func escapedRun(user, marker string) int {
	i := strings.Index(user, marker)
	if i < 0 {
		return -1
	}
	rest := user[i+len(marker):]
	if j := strings.Index(rest, "\n</"+promptguard.GuardTag); j >= 0 {
		rest = rest[:j]
	}
	return utf8.RuneCountInString(strings.ReplaceAll(rest, "&quot;", `"`))
}

// TestSynthesisBudgetSizesProse: BudgetSynthesis holds the prose worst case
// of all its caps as the builder renders it, without cutting anything:
// MaxPromptSources sources at MaxBlockChars, every title at the write path's
// 500 bytes, every category at the column's 100 characters, the question at
// the query handler's 10 KiB (handler/query.go refuses a longer one), the
// W02-4 sentence and a date line of three references. 58 115 runes, 61 875
// at the escape density of the live corpus's 90th percentile
// (promptguard/budget.go). Sized
// with short titles and a question of QuestionReserve before (39 287 of the
// old 40 000; review of #743): categories at their cap alone left the last
// source cut. It goes red the day a cap or the count grows without the
// budget.
func TestSynthesisBudgetSizesProse(t *testing.T) {
	const questionCap = 10 * 1024
	end := "2026-12-07"
	dates := []TemporalDate{
		{Ref: "last week", Date: "2026-11-30", End: &end},
		{Ref: "since march", Date: "2026-03-01", Dir: DirFrom},
		{Ref: "before christmas", Date: "2026-12-24", Dir: DirUntil},
	}
	for _, unit := range []string{renderedKinds["prose"], "abcdefghij", strings.Repeat("a", 66) + `"`} {
		sources := renderedSources(unit, MaxPromptSources, 2*MaxBlockChars)
		for i := range sources {
			sources[i].Title, sources[i].Category, sources[i].Untrusted = renderedText(unit, 500), renderedText(unit, 100), true
		}
		body, _ := selectSystemPrompt(SynthesisSettings{})
		question := renderedText(unit, questionCap)
		_, _, rep := fitSourcesToBudget(synthesisVariant{body: body}, oneCutNonce, time.Now(), question, sources, dates,
			promptguard.BudgetSynthesis, MaxBlockChars)
		if rep.Err != nil || rep.Cut() {
			t.Errorf("prose %q at the caps: report %+v; want nothing cut within BudgetSynthesis (%d)", unit[:4], rep, promptguard.BudgetSynthesis)
		}
		t.Logf("prose %q at the caps renders %d of %d runes", unit[:4], rep.Runes, promptguard.BudgetSynthesis)
	}
}
