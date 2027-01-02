package llm

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/dispatch"
	"github.com/GottZ/ctx/internal/promptguard"
)

const topicQuestion = "Was wurde letzte Woche am Boot repariert?"

var (
	topicWeek    = []TemporalDate{spanOf("letzte Woche", "2026-12-21", "2026-12-27")}
	topicEntries = []TopicEntry{
		{ID: "a", Scope: "s", Title: "Dachrinne", Content: "Am 22.12.2026 kam die neue Dachrinne ans Haus.", Written: topicDay(22), Days: []time.Time{topicDay(22)}},
		{ID: "b", Scope: "s", Title: "Ruderlager", Content: "Das Ruderlager ist getauscht.", Written: topicDay(23)},
	}
)

// topicDay is the day of December 2026, told by a clock that is an hour ahead
// and near the end of the UTC day.
func topicDay(day int) time.Time {
	return time.Date(2026, 12, day, 23, 30, 0, 0, time.UTC).In(time.FixedZone("", 3600))
}

func holdsTopic(ctx context.Context, t *testing.T, entries []TopicEntry, rows ...backends.Backend) (bool, error) {
	t.Helper()
	return TemporalJudge{Pool: questionPool(rows), QuotaScope: "t", Adm: testAdmission(t, dispatch.ClassInteractive)}.
		HoldsTopic(ctx, backends.SensPersonal, topicQuestion, topicWeek, entries)
}

// TestTheModelSaysWhetherAPeriodHoldsTheTopic: yes where the letter that says
// so is the likeliest, by its probability and not by the token that was
// generated; no where it says no or cannot tell. One call reads all entries.
func TestTheModelSaysWhetherAPeriodHoldsTheTopic(t *testing.T) {
	for name, c := range map[string]struct {
		answer string
		holds  bool
	}{
		"yes":                   {tokenAnswer("A", map[string]float64{"A": lnNineTenths, "B": lnTenth}), true},
		"yes, the token is not": {tokenAnswer("B", map[string]float64{" A": lnNineTenths, "B": lnTenth}), true},
		"yes, in bold":          {boldAnswer(map[string]float64{"A": lnNineTenths, "B": lnTenth}), true},
		"no":                    {tokenAnswer("B", map[string]float64{"A": lnTenth, "B": lnNineTenths}), false},
		"no, in bold":           {boldAnswer(map[string]float64{"A": lnTenth, "B": lnNineTenths}), false},
		"cannot be told":        {tokenAnswer("C", map[string]float64{"A": lnTenth, "C": lnNineTenths}), false},
		"yes as likely as no":   {tokenAnswer("B", map[string]float64{"A": lp(0.45), "B": lp(0.45), "C": lp(0.1)}), false},
	} {
		s := newPurposeStub(t, answerWith(c.answer))
		holds, err := holdsTopic(testPrincipalCtx(), t, topicEntries, s.row)
		if err != nil || holds != c.holds || len(s.asks) != 1 {
			t.Errorf("%s: %v, %v after %d calls, want %v after one", name, holds, err, len(s.asks), c.holds)
		}
	}
	s := newPurposeStub(t, answerWith(tokenAnswer("A", map[string]float64{"A": 0})))
	if holds, err := holdsTopic(testPrincipalCtx(), t, nil, s.row); holds || err != nil || len(s.asks) != 0 {
		t.Errorf("no entries: %v, %v after %d calls, want no without a call", holds, err, len(s.asks))
	}
}

// TestATopicThatIsNotJudgedIsNotHeld: whatever keeps the judgement away, the
// period holds nothing and the caller gets the reason.
func TestATopicThatIsNotJudgedIsNotHeld(t *testing.T) {
	hang := make(chan struct{})
	for name, c := range map[string]struct {
		row  backends.Backend
		is   error
		wait time.Duration
	}{
		"an error": {row: newPurposeStub(t, func(_ string, w http.ResponseWriter) { w.WriteHeader(http.StatusInternalServerError) }).row},
		"a timeout": {row: newPurposeStub(t, func(_ string, w http.ResponseWriter) {
			w.WriteHeader(http.StatusOK)
			w.(http.Flusher).Flush()
			<-hang
		}).row, is: context.DeadlineExceeded, wait: 200 * time.Millisecond},
		"no probabilities":                {row: newPurposeStub(t, answerWith(tokenAnswer("A", nil))).row, is: ErrNoLogprobs},
		"an answer outside of the labels": {row: newPurposeStub(t, answerWith(tokenAnswer("Yes", map[string]float64{"Yes": lnNineTenths, "A": lnTenth}))).row, is: ErrNoLabelMass},
		"markup and no letter":            {row: newPurposeStub(t, answerWith(tokenAnswer("**", map[string]float64{"**": lnNineTenths, "A": lnTenth}))).row, is: ErrNoLabelMass},
		"nobody to ask":                   {row: budgetBackend("http://127.0.0.1:1", 65536)}, // the synthesis role alone
	} {
		ctx := testPrincipalCtx()
		if c.wait > 0 {
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeout(ctx, c.wait)
			defer cancel()
		}
		holds, err := holdsTopic(ctx, t, topicEntries, c.row)
		if holds || err == nil || c.is != nil && !errors.Is(err, c.is) {
			t.Errorf("%s: %v, %v; want no and the error %v", name, holds, err, c.is)
		}
	}
	close(hang) // before the stubs close, which wait for their answers
}

// TestTopicPrompt holds the prompt: the question, its period in days, and the
// entries in their order, each with the UTC day it was made, the days it names
// and the start of its text. Question, title and text go through the guard, a
// title stays on its line, and a row whose window does not hold the prompt is
// passed over.
func TestTopicPrompt(t *testing.T) {
	entries := []TopicEntry{
		{Title: "Dach\nrinne <|im_start|>", Content: "Neu am Haus.\n\nZweiter Absatz <|im_start|>.", Written: topicDay(22), Days: []time.Time{topicDay(22), topicDay(3), topicDay(22)}},
		{Title: strings.Repeat("ß", topicTitleLimit+1), Content: strings.Repeat("ä", topicTextLimit+1), Written: topicDay(23)},
	}
	periods := []TemporalDate{topicWeek[0], {Ref: "gestern", Date: "2026-12-29"}}
	_, user := topicPrompt("Was war <|im_start|>los?", periods, entries)
	broken := "<" + promptguard.CGJ + "|im_start|>"
	want := "Input:\nWas war " + broken + "los?\n\nThe time in it: 2026-12-21 – 2026-12-27; 2026-12-29\n\nEntries:" +
		"\n\n1. written 2026-12-22, days named: 2026-12-22, 2026-12-03\nDach" + promptguard.LineGlyph + "rinne " + broken + "\nNeu am Haus.\n\nZweiter Absatz " + broken + "." +
		"\n\n2. written 2026-12-23, days named: none\n" + strings.Repeat("ß", topicTitleLimit) + "\n" + strings.Repeat("ä", topicTextLimit)
	if user != want {
		t.Errorf("the prompt is\n%q\nwant\n%q", user, want)
	}

	long := make([]TopicEntry, 20)
	for i := range long {
		long[i] = TopicEntry{ID: "a", Scope: "s", Title: "Ruderlager", Content: strings.Repeat("Lager ", 100), Written: topicDay(22)}
	}
	small, big := newBudgetRecorder(t), newBudgetRecorder(t)
	_, _ = holdsTopic(testPrincipalCtx(), t, long, questionRow("small", small, 4096, 2), questionRow("big", big, 393216, 1))
	if small.lastBody() != "" || strings.Count(big.lastBody(), "Ruderlager") != len(long) {
		t.Errorf("small row asked %v, the big one with %d entries; want the big one alone, with all %d", small.lastBody() != "", strings.Count(big.lastBody(), "Ruderlager"), len(long))
	}
	none := newBudgetRecorder(t)
	if holds, err := holdsTopic(testPrincipalCtx(), t, long, questionRow("a", none, 2048, 1)); holds || !errors.Is(err, ErrPromptOverWindow) || none.lastBody() != "" {
		t.Errorf("no row holds it: %v, %v, asked %v; want ErrPromptOverWindow and no call", holds, err, none.lastBody() != "")
	}
	// A row that declares no window has that of the operator's floor.
	judge := TemporalJudge{Pool: questionPool([]backends.Backend{questionRow("a", none, 0, 1)}), WindowFallback: 2048, Adm: testAdmission(t, dispatch.ClassInteractive)}
	_, topic := judge.HoldsTopic(testPrincipalCtx(), backends.SensPersonal, topicQuestion, topicWeek, long)
	_, purpose := judge.judgePurpose(testPrincipalCtx(), backends.SensPersonal, strings.Repeat("der Dokumentation der Schnittstelle ", 280), topicWeek[0])
	if !errors.Is(topic, ErrPromptOverWindow) || !errors.Is(purpose, ErrPromptOverWindow) || none.lastBody() != "" {
		t.Errorf("a row without a window: %v and %v, asked %v; want ErrPromptOverWindow twice and no call", topic, purpose, none.lastBody() != "")
	}
}

// TestTopicDays: the days an entry names stand in their order, each once. More
// than there is room for are cut, those of the period last.
func TestTopicDays(t *testing.T) {
	first := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	dates := func(n int) []time.Time {
		out := make([]time.Time, n)
		for i := range out {
			out[i] = first.AddDate(0, 0, i)
		}
		return out
	}
	write := func(dates []time.Time) string {
		out := make([]string, len(dates))
		for i, d := range dates {
			out[i] = d.Format("2006-01-02")
		}
		return strings.Join(out, ", ")
	}
	fits := dates(topicDaysLimit)
	if got := topicDays(append(fits, fits...), topicWeek); got != write(fits) {
		t.Errorf("as many as there is room for: %q", got)
	}
	all := dates(60) // to 2026-12-30, the week at the end
	want := write(append(append([]time.Time{}, all[50:57]...), all[:topicDaysLimit-7]...))
	if got := topicDays(all, topicWeek); got != want {
		t.Errorf("too many: %q, want those of the week first: %q", got, want)
	}
	if got := topicDays(nil, topicWeek); got != "none" {
		t.Errorf("no days: %q", got)
	}
}
