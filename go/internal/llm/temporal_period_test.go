package llm

import (
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/backends"
)

// periodNow is a Wednesday; its last week is 2026-12-21 to 2026-12-27.
var periodNow = time.Date(2026, 12, 30, 9, 0, 0, 0, time.UTC)

// allAsked is a model that takes every time for what the question asks for.
func allAsked(TemporalDate) (Decision, error) {
	return Decision{Best: "A", Probs: map[string]float64{"A": 1}}, nil
}

// byPeriods is the reading of r the query path ranks by where the model takes
// its times for asked.
func byPeriods(t *testing.T, r *TemporalResult, question string, now time.Time) *TemporalResult {
	t.Helper()
	if err := r.judgePeriods(question, now, maxFTSDates, allAsked); err != nil {
		t.Fatal(err)
	}
	reading, _ := r.PeriodReading(maxFTSDates)
	return reading
}

// rulePeriods is byPeriods for a question the rules resolve.
func rulePeriods(t *testing.T, question string) *TemporalResult {
	t.Helper()
	return byPeriods(t, NormalizeTemporalRules(question, periodNow), question, periodNow)
}

// TestPeriodOfAQuestion holds, for every form of time the rules resolve, what
// a stage that reads the question's text alone gets, and the full-text terms:
// the reranker's question carries the resolved days, a question without a
// period stays as it was typed (issue #980).
func TestPeriodOfAQuestion(t *testing.T) {
	week := "2026-12-21 OR 2026-12-22 OR 2026-12-23 OR 2026-12-24 OR 2026-12-25 OR 2026-12-26 OR 2026-12-27"
	for _, c := range []struct{ question, period, fts string }{
		// Relative days, weeks, months.
		{"Was wurde gestern geändert?", "2026-12-29", "2026-12-29"},
		{"What was deployed the day before yesterday?", "2026-12-28", "2026-12-28"},
		{"Was wurde vor 3 Tagen geändert?", "2026-12-27", "2026-12-27"},
		{"Was wurde letzte Woche geändert?", "2026-12-21 – 2026-12-27", week},
		{"Was wurde vorletzte Woche geändert?", "2026-12-14 – 2026-12-20",
			"2026-12-14 OR 2026-12-15 OR 2026-12-16 OR 2026-12-17 OR 2026-12-18 OR 2026-12-19 OR 2026-12-20"},
		{"Was wurde diesen Monat geändert?", "2026-12-01 – 2026-12-31", "2026-12-01 OR 2026-12 OR 2026-12-31"},
		{"What changed last month?", "2026-11-01 – 2026-11-30", "2026-11-01 OR 2026-11 OR 2026-11-30"},
		{"Was wurde am Wochenende gemacht?", "2026-12-26 – 2026-12-27", "2026-12-26 OR 2026-12-27"},
		// Absolute days and windows.
		{"Was ging am 24.12.2026 live?", "2026-12-24", "2026-12-24"},
		{"Was lief von 24.12.2026 bis 26.12.2026?", "2026-12-24 – 2026-12-26", "2026-12-24 OR 2026-12-25 OR 2026-12-26"},
		{"Was war im März?", "2026-03-01 – 2026-03-31", "2026-03-01 OR 2026-03 OR 2026-03-31"},
		{"Was kam nach dem 24.12.2026?", "2026-12-25 –", "2026-12-25 OR 2026-12"},
		{"Was galt bis 24.12.2026?", "– 2026-12-24", "2026-12-24 OR 2026-12"},
		// The question writes the day itself.
		{"Was war am 2026-12-24?", "", "2026-12-24"},
	} {
		r := rulePeriods(t, c.question)
		if r == nil {
			t.Errorf("%q: the rules resolve nothing", c.question)
			continue
		}
		want := c.question
		if c.period != "" {
			want += " (" + c.period + ")"
		}
		if got := WithPeriods(c.question, r); got != want {
			t.Errorf("WithPeriods = %q, want %q", got, want)
		}
		if got := TemporalFTSTerms(r); got != c.fts {
			t.Errorf("%q: full-text terms %q, want %q", c.question, got, c.fts)
		}
	}
}

// TestNoPeriodLeavesTheQuestionAlone: a question without a time, and one whose
// time is a phase of a cycle, reaches the reranker byte for byte, and the
// full-text terms are those of TemporalToFTSExpansion.
func TestNoPeriodLeavesTheQuestionAlone(t *testing.T) {
	for _, q := range []string{
		"Wie funktioniert der Reranker?", "Zeig Scopes", " two  spaces\tand a tab ", "",
		"What happened at night during the work?", "Was bedeutet Monatsanfang?", "Was läuft immer dienstags?",
		"Was läuft jedes Wochenende?", "Was war an Weihnachten?",
	} {
		r := rulePeriods(t, q)
		if got := WithPeriods(q, r); got != q {
			t.Errorf("WithPeriods(%q) = %q", q, got)
		}
		var edges string
		if r != nil {
			edges = TemporalToFTSExpansion(r.Dates)
		}
		if got := TemporalFTSTerms(r); got != edges {
			t.Errorf("%q: full-text terms %q, want %q", q, got, edges)
		}
	}
}

// TestPeriodOfTheFallback: the dates of the LLM fallback are a period like the
// rules' are. An entry without a start day is none, and neither is a day of the
// calendar the model took for a thing: it stays in Dates, where every other
// stage reads it as before.
func TestPeriodOfTheFallback(t *testing.T) {
	for _, c := range []struct {
		question string
		answer   []TemporalDate
		period   string
		edges    bool
	}{
		{"What changed last week?", []TemporalDate{spanOf("last week", "2026-12-14", "2026-12-20")}, "2026-12-14 – 2026-12-20", false},
		{"Was geschah im März 2025?", []TemporalDate{spanOf("März 2025", "2025-03-01", "2025-03-31")}, "2025-03-01 – 2025-03-31", true},
		{"What broke during the last run?", []TemporalDate{spanOf("last run", "2026-12-14", "2026-12-20")}, "", true},
		{"Was war beim letzten Umbau?", []TemporalDate{spanOf("letzten Umbau", "2026-12-14", "2026-12-20")}, "", true},
		{"Seit dem Umbau ist es laut", []TemporalDate{spanOf("seit dem Umbau", "", "2026-12-27")}, "", true},
		{"Wer war beim letzten Umbau am Montag dabei?", []TemporalDate{spanOf("letzten Umbau", "2026-12-14", "2026-12-20"), spanOf("Montag", "2026-12-21", "")}, "2026-12-21", true},
	} {
		got, err := normalizeOver(t, answeringRow(t, backends.ProtocolOpenAI, answerDates(t, c.answer...), "stop", 60), c.question)
		if err != nil || got == nil || !reflect.DeepEqual(got.Dates, c.answer) {
			t.Errorf("%q: %+v, %v", c.question, got, err)
			continue
		}
		got = byPeriods(t, got, c.question, parserDay)
		want := c.question
		if c.period != "" {
			want += " (" + c.period + ")"
		}
		if q := WithPeriods(c.question, got); q != want {
			t.Errorf("WithPeriods = %q, want %q", q, want)
		}
		if terms := TemporalFTSTerms(got); (terms == TemporalToFTSExpansion(got.Dates)) != c.edges {
			t.Errorf("%q: full-text terms %q", c.question, terms)
		}
	}
}

// TestPeriodDaysStayWithinTheirCap: the full text gets the days of the periods
// alone up to maxFTSDates of them, and the edges with their months beyond it.
func TestPeriodDaysStayWithinTheirCap(t *testing.T) {
	day := func(s string) *string { return &s }
	for _, c := range []struct {
		name  string
		dates []TemporalDate
		want  string
	}{
		{"seven days", []TemporalDate{{Date: "2026-12-28", End: day("2027-01-03")}},
			"2026-12-28 OR 2026-12-29 OR 2026-12-30 OR 2026-12-31 OR 2027-01-01 OR 2027-01-02 OR 2027-01-03"},
		{"eight days", []TemporalDate{{Date: "2026-12-20", End: day("2026-12-27")}}, "2026-12-20 OR 2026-12 OR 2026-12-27"},
		{"two days apart", []TemporalDate{{Date: "2026-12-20"}, {Date: "2026-11-03"}}, "2026-12-20 OR 2026-11-03"},
		{"a day inside the window", []TemporalDate{{Date: "2026-12-20", End: day("2026-12-22")}, {Date: "2026-12-21"}}, "2026-12-20 OR 2026-12-21 OR 2026-12-22"},
		{"two windows over the cap", []TemporalDate{{Date: "2026-12-01", End: day("2026-12-05")}, {Date: "2026-12-10", End: day("2026-12-14")}},
			"2026-12-01 OR 2026-12 OR 2026-12-05 OR 2026-12-10 OR 2026-12-14"},
		{"a day and an open window", []TemporalDate{{Date: "2026-12-20"}, {Date: "2026-11-03", Dir: DirFrom}}, "2026-12-20 OR 2026-12 OR 2026-11-03 OR 2026-11"},
		{"an end that is no day", []TemporalDate{{Date: "2026-12-20", End: day("offen")}}, "2026-12-20"},
		{"an end before the start", []TemporalDate{{Date: "2026-12-20", End: day("2026-12-18")}}, "2026-12-20"},
	} {
		if got := TemporalFTSTerms(&TemporalResult{Dates: c.dates, periods: c.dates}); got != c.want {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
	}
	if got := TemporalFTSTerms(nil); got != "" {
		t.Errorf("nil: %q", got)
	}
}

// TestAPeriodHoldsItsDays: a period holds its first and its last day and those
// between them, by the UTC day; an open one goes on.
func TestAPeriodHoldsItsDays(t *testing.T) {
	end := "2026-12-22"
	for name, c := range map[string]struct {
		d    TemporalDate
		held string
	}{
		"a day":               {TemporalDate{Date: "2026-12-20"}, "20"},
		"a window":            {TemporalDate{Date: "2026-12-20", End: &end}, "20 21 22"},
		"up to a day":         {TemporalDate{Date: "2026-12-20", Dir: DirUntil}, "18 19 20"},
		"from a day on":       {TemporalDate{Date: "2026-12-20", Dir: DirFrom}, "20 21 22 23"},
		"an end before it":    {TemporalDate{Date: "2026-12-23", End: &end}, "23"},
		"a window with a dir": {TemporalDate{Date: "2026-12-20", End: &end, Dir: "range"}, "20 21 22"},
	} {
		var held []string
		for day := 18; day <= 23; day++ {
			// The last moment of the UTC day, told by a clock an hour ahead.
			at := time.Date(2026, 12, day, 23, 59, 0, 0, time.UTC).In(time.FixedZone("", 3600))
			if c.d.Holds(at) {
				held = append(held, at.UTC().Format("02"))
			}
		}
		if got := strings.Join(held, " "); got != c.held {
			t.Errorf("%s: holds %q, want %q", name, got, c.held)
		}
	}
}

// TestWeekAndMonthBeforeLast: "vorletzte Woche" holds the "letzte Woche" the
// rule looked for and came back as last week; the model reads the English form
// as last week, too.
func TestWeekAndMonthBeforeLast(t *testing.T) {
	for q, want := range map[string]string{
		"Was war vorletzte Woche?":                "2026-12-14 – 2026-12-20",
		"in der vorletzten Woche":                 "2026-12-14 – 2026-12-20",
		"What changed the week before last?":      "2026-12-14 – 2026-12-20",
		"Was war letzte Woche?":                   "2026-12-21 – 2026-12-27",
		"in der letzten Woche":                    "2026-12-21 – 2026-12-27",
		"Was war vorletzten Monat?":               "2026-10-01 – 2026-10-31",
		"im vorletzten Monat":                     "2026-10-01 – 2026-10-31",
		"What did we do the month before last?":   "2026-10-01 – 2026-10-31",
		"Was war im letzten Monat?":               "2026-11-01 – 2026-11-30",
		"What did we do last month, before last.": "2026-11-01 – 2026-11-30",
	} {
		r := NormalizeTemporalRules(q, periodNow)
		if r == nil || len(r.Dates) != 1 || periodSpan(r.Dates[0]) != want {
			t.Errorf("%q: %+v, want %s", q, r, want)
		}
	}
	if r := NormalizeTemporalRules("Was war vorvorletzte Woche?", periodNow); r != nil {
		t.Errorf("a week the rules do not know: %+v, want the fallback", r)
	}
}

// TestBeforeLastWithAWordBehind: "last" can belong to the word behind it, and
// "the week before last Friday" is then no "week before last": the rules for
// that word read the question, or none does and the model is asked. Behind
// "last" the phrase ends with the question or with a mark that closes it. A
// mark glued to the next word, and a dash before one, can stand for both: the
// rule then decides nothing, and the question is read as it was before the rule.
func TestBeforeLastWithAWordBehind(t *testing.T) {
	now := time.Date(2026, 12, 16, 9, 0, 0, 0, time.UTC) // a Wednesday
	const week, month, none = "2026-11-30 – 2026-12-06", "2026-10-01 – 2026-10-31", ""
	for q, want := range map[string]string{
		// "last" belongs to the word behind it.
		"What broke the week before last Friday?":               "2026-12-11",
		"What did we change in the week before last Christmas?": "2025-12-25",
		"What did we ship in the week before last month?":       "2026-11-01 – 2026-11-30",
		"the month before last month":                           "2026-11-01 – 2026-11-30",
		"the month before last weekend":                         "2026-12-12 – 2026-12-13",
		"the week before last May":                              none,
		"the week before last week":                             none,
		"What did we ship in the month before last summer?":     none,
		"the month before last release, what broke?":            none,
		// So it does where a mark or a letter outside ASCII opens that word.
		"the week before last-minute fixes":          none,
		"the week before last\u2011minute fixes":     none, // a hyphen that breaks no line
		"the week before last.fm went down":          none,
		"the week before last .NET update":           none,
		"the week before last (failed) deploy":       none,
		"the week before last \"Friday deploy\"":     "2026-12-11",
		"the week before last **Friday**":            none,
		"the week before last Übergabe":              none,
		"the month before last Überprüfung":          none,
		"the week before last\nFriday was a holiday": "2026-12-11",
		"the week before last\u2009Friday":           "2026-12-11", // a thin space
		"the week before last 3":                     none,
		"the week before last.5":                     none,
		"the week before last_release":               none,
		"the week before last._release":              none,
		// A mark with a word glued to it, or a dash before a word: undecided.
		"the week before last/this Friday":            "2026-12-18",
		"the week before last(failed) deploy":         none,
		"the week before last\"Friday deploy\"":       none,
		"the week before last*Friday*":                none,
		"the week before last#release":                none,
		"the week before last&final release":          none,
		"the week before last@home":                   none,
		"the week before last–minute fixes":           none,
		"the week before last--minute fixes":          none,
		"the week before last - minute fixes":         none,
		"the week before last\u2212minute fixes":      none, // a minus sign
		"the week before last:Friday":                 none,
		"the week before last – Friday deploy":        "2026-12-11",
		"the week before last- minute fixes":          none,
		"the week before last— minute fixes":          none,
		"the week before last'big bang' deploy":       none,
		"the week before last'sprint' demo":           none,
		"the week before last...minute fixes":         none,
		"the week before last.\"Friday deploy\"":      none,
		"the week before last& final release":         none,
		"the week before last( failed) deploy":        none,
		"the month before last/this month":            "2026-12-01 – 2026-12-31",
		"the month before last - quarter numbers":     none,
		"the week before last,what did we deploy?":    none,
		"the week before last—what did we deploy?":    none,
		"the week before last – what did we deploy?":  none,
		"the week before last - what did we deploy?":  none,
		"the week before last -- what did we deploy?": none,
		"the month before last - what did we ship?":   none,
		// It does not where the phrase ends.
		"the week before last":                         week,
		"What did we do in the week before last ?":     week,
		"the week before last...":                      week,
		"the week before last, what did we deploy?":    week,
		"the week before last,\nwhat did we deploy?":   week,
		"the week before last , what did we deploy?":   week,
		"the week before last. Did Friday go well?":    week,
		"the week before last, not last Friday":        week,
		"the week before last... what did we deploy?":  week,
		"the week before last; not last Friday":        week,
		"the week before last: what did we deploy?":    week,
		"the week before last! What a mess":            week,
		"the week before last? Or last Friday?":        week,
		"the week before last… what did we deploy?":    week,
		"the week before last —":                       week,
		"What happened in \"the week before last\"?":   week,
		"the \"week before last.\"":                    week,
		"What did we do **the week before last**?":     week,
		"(the week before last) what did we deploy?":   week,
		"(the week before last) - what did we deploy?": week,
		"\"the week before last,\" he said":            week,
		"'the week before last' what did we deploy?":   week,
		"“the week before last” what did we deploy?":   week,
		"„the week before last“ what did we deploy?":   week,
		"**the week before last** what did we deploy?": week,
		"the week before last's deploys":               week,
		"the week before last’s deploys":               week,
		"is this the week before last's":               week,
		"the month before last.":                       month,
		"the month before last, what did we ship?":     month,
		"the month before last , what did we ship?":    month,
		"What changed in \"the month before last\"?":   month,
		"Was war in der vorletzten Woche vor der Tür?": week,
		"Was kam im vorletzten Monat dazu?":            month,
	} {
		got := none
		if r := NormalizeTemporalRules(q, now); r != nil {
			spans := make([]string, 0, len(r.Dates))
			for _, d := range r.Dates {
				spans = append(spans, periodSpan(d))
			}
			got = strings.Join(spans, ", ")
		}
		if got != want {
			t.Errorf("%q: %q, want %q", q, got, want)
		}
	}
}
