package llm

import (
	"encoding/json"
	"reflect"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/backends"
)

// parserDay is the day the parser's tests ask on, that of normalizeOver.
var parserDay = time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)

// answerDates is an answer of the temporal prompt that holds the entries.
func answerDates(t *testing.T, entries ...TemporalDate) string {
	t.Helper()
	b, err := json.Marshal(map[string]any{"dates": entries, "query": "the question again"})
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// cutBehindDates is an answer of answerDates that breaks off in the question
// behind the dates.
func cutBehindDates(answer string) string { return answer[:len(answer)-len(`again"}`)] }

// spanOf is the entry ref from date to end; without an end it is the day.
func spanOf(ref, date, end string) TemporalDate {
	d := TemporalDate{Ref: ref, Date: date, Dir: "past"}
	if end != "" {
		d.End = &end
	}
	return d
}

// TestNormalizeTemporalGivesAThingNoDate: "last" and "next" before a thing name
// no time, and the day the model looks up for them in an answer that is cut
// does not make the question a temporal one: it had no date before the dates of
// such an answer were read. A whole answer keeps its entries as they are. The
// answers are those of the model to these questions, moved to the Sunday the
// helper asks on.
func TestNormalizeTemporalGivesAThingNoDate(t *testing.T) {
	for _, tt := range []struct {
		question string
		answer   []TemporalDate
		want     string
	}{
		{question: "Beim letzten Umbau hat das niemand gemerkt, beim nächsten soll es anders laufen.",
			answer: []TemporalDate{spanOf("beim letzten Umbau", "2026-12-14", "2026-12-20"), spanOf("beim nächsten", "2026-12-28", "2027-01-03")}},
		{question: "During the last run nobody noticed, and the next attempt may go the same way.",
			answer: []TemporalDate{spanOf("last run", "2026-12-26", ""), spanOf("next attempt", "2026-12-28", "")}},
		{question: "Wer war beim letzten Umbau am Montag dabei?", want: "2026-12-21",
			answer: []TemporalDate{spanOf("beim letzten Umbau", "2026-12-14", "2026-12-20"), spanOf("Montag", "2026-12-21", "")}},
	} {
		t.Run(tt.question, func(t *testing.T) {
			whole := answerDates(t, tt.answer...)
			got, err := normalizeOver(t, answeringRow(t, backends.ProtocolOpenAI, whole, "stop", 60), tt.question)
			if err != nil || got == nil || !reflect.DeepEqual(got.Dates, tt.answer) || got.Cut {
				t.Errorf("whole: got %+v, err %v, want all of %+v", got, err, tt.answer)
			}
			got, err = normalizeOver(t, answeringRow(t, backends.ProtocolOpenAI, cutBehindDates(whole), "length", 300), tt.question)
			if err != nil {
				t.Fatal(err)
			}
			switch {
			case tt.want == "" && got != nil:
				t.Errorf("cut: the question counts as temporal: %+v", got.Dates)
			case tt.want != "" && (got == nil || len(got.Dates) != 1 || got.Dates[0].Date != tt.want || !got.Cut):
				t.Errorf("cut: got %+v, want %s alone", got, tt.want)
			}
		})
	}
}

// parsedAlone reports whether d, the only entry of an answer to question, stays
// in the whole answer and in one cut behind the dates.
func parsedAlone(t *testing.T, d TemporalDate, question string, now time.Time) (whole, cut bool) {
	t.Helper()
	answer := answerDates(t, d)
	var stays [2]bool
	for i, raw := range []string{answer, cutBehindDates(answer)} {
		got, err := parseTemporalResponse(raw, question, now)
		if err != nil {
			t.Fatal(err)
		}
		stays[i] = got != nil
	}
	return stays[0], stays[1]
}

// TestParseTemporalResponseKeepsATimeAndDropsAGuess: an entry of a cut answer
// is no time of the question when its ref points back or ahead, names no time,
// and its date is one the calendar lists; each of the three alone keeps it. A
// whole answer keeps them all.
func TestParseTemporalResponseKeepsATimeAndDropsAGuess(t *testing.T) {
	const (
		monday    = "2026-12-28"
		thursday  = "2026-06-11"
		wednesday = "2026-10-14"
	)
	for _, tt := range []struct {
		now  string
		drop bool
		d    []TemporalDate
	}{
		{now: monday, drop: true, d: []TemporalDate{
			spanOf("beim letzten Umbau", "2026-12-21", "2026-12-27"), spanOf("last run", "2026-12-21", "2026-12-27"), spanOf("last run", "2026-12-27", ""),
			spanOf("beim nächsten", "2027-01-04", "2027-01-10"), spanOf("next attempt", "2026-12-29", ""), spanOf("next attempt", "2026-12-29", "2026-12-29"),
			spanOf("letzte", "2026-12-21", ""), spanOf("Letzter", "2026-12-21", ""), spanOf("LAST RUN", "2026-12-27", ""),
			spanOf("vorigen Lauf", "2026-12-26", ""), spanOf("kommenden Release", "2027-01-04", "2027-01-10"), spanOf("previous attempt", "2026-12-27", ""),
			spanOf("the upcoming release", "2027-01-04", "2027-01-10"), spanOf("the last weekly digest", "2026-12-26", "2026-12-27"),
			// Words that end or begin like a time.
			spanOf("last outage", "2026-12-27", ""), spanOf("last stage", "2026-12-27", ""), spanOf("die letzte Etage", "2026-12-27", ""),
			spanOf("next maintenance", "2027-01-04", "2027-01-10"), spanOf("the last tagged release", "2026-12-27", ""), spanOf("last secondary", "2026-12-27", ""),
			// "die", "mit" and "der" are short for no weekday away from the word that points.
			spanOf("die letzte Runde", "2026-12-22", ""), spanOf("mit dem letzten Stand", "2026-12-23", ""), spanOf("der letzten Runde", "2026-12-24", ""),
			// The day confirms a short weekday, and here it is another one.
			spanOf("last mon", "2026-12-27", ""), spanOf("letzten Di.", "2026-12-23", ""),
			// Rules 3 and 4 of the prompt make one edge today.
			spanOf("until the next release", "2026-12-28", "2027-01-10"), spanOf("seit dem letzten Release", "2026-12-21", "2026-12-28"),
			// An end before the date is none.
			spanOf("last run", "2026-12-27", "2026-12-21"),
		}},
		{now: monday, d: []TemporalDate{
			// The date is none of the calendar's: another sentence names it.
			spanOf("die letzte große Wartung", "2025-03-01", "2025-03-10"), spanOf("letzte", "2025-03-01", ""), spanOf("beim letzten Umbau", "2026-12-20", ""),
			spanOf("beim letzten Umbau", "2026-12-20", "2026-12-28"), spanOf("until the next release", "2026-12-28", "2027-01-31"),
			spanOf("beim letzten Umbau", "2026-12-22", "2026-12-26"),
			// The ref does not point back or ahead.
			spanOf("vorhin", "2026-12-28", ""), spanOf("vor dem Umzug", "2026-12-21", ""), spanOf("Nikolaus", "2026-12-27", ""), spanOf("since", "2026-12-28", ""),
			spanOf("an Weinachten", "2026-12-25", ""), spanOf("yesterdya", "2026-12-27", ""), spanOf("", "2026-12-27", ""),
			// A number may be a time.
			spanOf("letzten 24 h", "2026-12-27", "2026-12-28"), spanOf("den letzten 15.", "2026-12-22", ""),
			// Times and their units, in both languages, their forms and compounds.
			spanOf("letzte Woche", "2026-12-21", "2026-12-27"), spanOf("last week's", "2026-12-21", "2026-12-27"), spanOf("in den letzten Wochen", "2026-12-21", "2026-12-28"),
			spanOf("nächste Arbeitswoche", "2027-01-04", "2027-01-10"), spanOf("letztes Wochenende", "2026-12-26", "2026-12-27"), spanOf("next weekend", "2027-01-02", "2027-01-03"),
			spanOf("letzten Tagen", "2026-12-21", "2026-12-28"), spanOf("die letzten Tage", "2026-12-21", "2026-12-28"), spanOf("the last few days", "2026-12-25", "2026-12-28"),
			spanOf("letzten Feiertag", "2026-12-26", ""), spanOf("die letzten Feiertage", "2026-12-21", "2026-12-27"), spanOf("des letzten Arbeitstages", "2026-12-24", ""), spanOf("next bank holiday", "2027-01-01", ""),
			spanOf("am letzten Arbeitstag", "2026-12-24", ""), spanOf("letzte Nacht", "2026-12-27", ""), spanOf("last night", "2026-12-27", ""),
			spanOf("last evening", "2026-12-27", ""), spanOf("last hour", "2026-12-28", ""), spanOf("letzte Stunde", "2026-12-28", ""),
			spanOf("letzten Freitag", "2026-12-25", ""), spanOf("last Friday's", "2026-12-25", ""), spanOf("next Friday", "2027-01-01", ""), spanOf("letzten Montagabend", "2026-12-21", ""),
			spanOf("letztes Monatsende", "2026-12-28", ""), spanOf("nächsten Monatswechsel", "2027-01-01", ""), spanOf("nächsten Jahreswechsel", "2026-12-31", "2027-01-01"),
			spanOf("kommenden Januar", "2027-01-01", ""), spanOf("next year", "2027-01-01", ""), spanOf("next quarter", "2027-01-01", ""), spanOf("last winter", "2026-12-21", ""),
			spanOf("letzte Weihnachten", "2026-12-25", ""), spanOf("last Christmas", "2026-12-25", ""), spanOf("nächstes Silvester", "2026-12-31", ""), spanOf("next New Year's Eve", "2026-12-31", ""),
			spanOf("letzten Umbau am Montag", "2026-12-21", ""), spanOf("letzten Umbau gestern", "2026-12-27", ""),
			spanOf("letzten Umbau am Mittwoch", "2026-12-23", ""), spanOf("letzten Wochenanfang", "2026-12-21", ""),
			// Short and misspelt, confirmed by the date.
			spanOf("letzten Di.", "2026-12-22", ""), spanOf("last Mon", "2026-12-21", ""), spanOf("last tues", "2026-12-22", ""), spanOf("letzten Dienstga", "2026-12-22", ""),
			spanOf("last Wensday", "2026-12-23", ""), spanOf("letzten Dienztag", "2026-12-22", ""), spanOf("last Mondsy", "2026-12-21", ""), spanOf("bis nächsten Do", "2026-12-28", "2026-12-31"),
			spanOf("letzte Wohce", "2026-12-21", "2026-12-27"), spanOf("letzte KW", "2026-12-21", "2026-12-27"), spanOf("last wk", "2026-12-21", "2026-12-27"),
			spanOf("letztes WE", "2026-12-26", "2026-12-27"),
		}},
		{now: thursday, d: []TemporalDate{
			spanOf("letzten Herbst", "2025-09-01", "2025-11-30"), spanOf("last winter", "2025-12-01", "2026-02-28"), spanOf("letzte Weihnachten", "2025-12-25", "2025-12-25"),
			spanOf("Ostern", "2026-04-05", ""), spanOf("Jahreswechsel", "2025-12-31", "2026-01-01"), spanOf("gesten", "2026-06-10", ""), spanOf("tonight", "2026-06-11", ""),
		}},
		{now: thursday, drop: true, d: []TemporalDate{spanOf("last", "2026-06-04", ""), spanOf("next", "2026-06-18", "")}},
		// A feast within a week of the day asked on, the rules' own and others.
		{now: "2026-04-08", d: []TemporalDate{spanOf("letzte Ostern", "2026-04-05", ""), spanOf("last Easter", "2026-04-05", "2026-04-05"), spanOf("last Good Friday", "2026-04-03", "")}},
		{now: "2026-11-30", d: []TemporalDate{spanOf("last Thanksgiving", "2026-11-26", ""), spanOf("letzten Advent", "2026-11-29", "")}},
		{now: "2026-08-31", d: []TemporalDate{spanOf("next fall", "2026-09-01", ""), spanOf("next autumn", "2026-09-01", "")}},
		{now: "2026-08-31", drop: true, d: []TemporalDate{spanOf("beim letzten Fall", "2026-08-30", "")}},
		{now: wednesday, d: []TemporalDate{
			spanOf("last xmas", "2025-12-25", ""), spanOf("Last Easter", "2025-04-20", ""), spanOf("Thanksgiving", "2026-11-26", ""), spanOf("last May", "2026-05-01", "2026-05-31"),
			spanOf("a fortnight ago", "2026-09-30", ""), spanOf("Mo früh", "2026-10-19", ""), spanOf("Übernächste Woche", "2026-10-26", "2026-11-01"),
		}},
	} {
		now, err := time.Parse("2006-01-02", tt.now)
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range tt.d {
			if whole, cut := parsedAlone(t, d, "q", now.Add(12*time.Hour)); !whole || cut == tt.drop {
				end := "none"
				if d.End != nil {
					end = *d.End
				}
				t.Errorf("on %s %q, %s (end %s): stays in a whole answer %v, in a cut one %v, want %v", tt.now, d.Ref, d.Date, end, whole, cut, !tt.drop)
			}
		}
	}
}

// TestParseTemporalResponseKeepsADayTheQuestionGives: the model may name the
// thing alone for a day the question gives elsewhere, in words the rules do not
// resolve. Such a word keeps the entry, wherever it stands; one that gives no
// day, or another one, does not. The day asked on is a Wednesday.
func TestParseTemporalResponseKeepsADayTheQuestionGives(t *testing.T) {
	now := time.Date(2026, 10, 14, 12, 0, 0, 0, time.UTC)
	friday, week := spanOf("last deploy", "2026-10-09", ""), spanOf("letzten Testlauf", "2026-10-05", "2026-10-11")
	for _, tt := range []struct {
		question string
		d        TemporalDate
		drop     bool
	}{
		{question: "The last deploy was on Fri. What changed with the last deploy?", d: friday},
		{question: "On Fri we shipped. What broke with the last deploy?", d: friday},
		{question: "The deploy was on friday\u2019s list. What changed with the last deploy?", d: friday},
		{question: "Der Umbau war am Freitagabend. Was ging beim letzten Umbau schief?", d: friday},
		{question: "Wir haben am 9. umgebaut. Was ging beim letzten Umbau schief?", d: friday},
		{question: "We shipped on the 9th. What broke with the last deploy?", d: friday},
		{question: "The last delivery came a week ago. What was missing in the last delivery?", d: spanOf("last delivery", "2026-10-07", "")},
		{question: "Der letzte Testlauf war vorige Woche. Welche Fehler gab es beim letzten Testlauf?", d: week},
		{question: "Vor zwei Tagen haben wir umgebaut. Was ging beim letzten Umbau schief?", d: spanOf("letzten Umbau", "2026-10-12", "")},

		{drop: true, question: "The last deploy was on Tue. What changed with the last deploy?", d: friday},
		{drop: true, question: "The job runs every Monday. What changed with the last deploy?", d: friday},
		{drop: true, question: "We fri the last deploy.", d: friday},
		{drop: true, question: "Fri is a word. What changed with the last deploy?", d: friday},
		{drop: true, question: "Der Freitag gehört uns. Was ging beim letzten Testlauf schief?", d: week},
		{drop: true, question: "The run takes three days. What changed with the last deploy?", d: friday},
		{drop: true, question: "It prints 9 lines. What changed with the last deploy?", d: friday},
		{drop: true, question: "Das Treffen am 7. Mai war kurz. Was ging beim letzten Umbau schief?", d: friday},
		{question: "Der Umbau war am dritten Tag. Was ging beim letzten Umbau schief?", d: friday},
		{drop: true, question: "Der Umzug war Mitte Mai 2026, seit 2025 geplant. Was ging beim letzten Umbau schief?", d: friday},
		{drop: true, question: "Im Mai und im letzten Monat war Ruhe. Was ging beim letzten Umbau schief?", d: friday},
		{drop: true, question: "Der Dienst steht. Was ging beim Dienst mit dem letzten Umbau schief?", d: spanOf("letzten Umbau", "2026-10-13", "")},
	} {
		if whole, cut := parsedAlone(t, tt.d, tt.question, now); !whole || cut == tt.drop {
			t.Errorf("%q, %s: stays in a whole answer %v, in a cut one %v, want %v", tt.question, tt.d.Date, whole, cut, !tt.drop)
		}
	}
}

// TestParseTemporalResponseLosesAnUnknownTimeOfACutAnswerOnly: a time behind
// "last" or "next" that the rules have no word for is one to the reader and not
// to the filter. A whole answer keeps it. A cut one loses it, a known limit:
// its question had no date before either.
func TestParseTemporalResponseLosesAnUnknownTimeOfACutAnswerOnly(t *testing.T) {
	for _, tt := range []struct {
		now  string
		lost bool
		d    []TemporalDate
	}{
		{now: "2026-12-28", lost: true, d: []TemporalDate{
			spanOf("in den letzten Std.", "2026-12-28", ""), spanOf("last couple of hrs", "2026-12-28", ""), spanOf("last few mins", "2026-12-28", ""),
			spanOf("last sunrise", "2026-12-28", ""), spanOf("in der letzten Morgendämmerung", "2026-12-28", ""), spanOf("an der letzten Wintersonnenwende", "2026-12-21", ""),
			spanOf("am nächsten Ersten", "2027-01-01", ""), spanOf("zum nächsten Ultimo", "2026-12-31", ""), spanOf("next Hogmanay", "2026-12-31", ""),
			spanOf("letzten Weihnachtsfest", "2026-12-25", ""), spanOf("letzte Adventszeit", "2026-12-21", "2026-12-27"),
			spanOf("letzten Ferien", "2026-12-21", "2026-12-27"), spanOf("last semester", "2026-12-21", ""),
		}},
		{now: "2026-08-10", lost: true, d: []TemporalDate{spanOf("am letzten Friedensfest", "2026-08-08", "")}},
		{now: "2026-12-28", d: []TemporalDate{
			spanOf("während des letzten Werktages", "2026-12-24", ""), spanOf("während des letzten Arbeitstages", "2026-12-24", ""), spanOf("die letzten Festtage", "2026-12-21", "2026-12-27"),
		}},
	} {
		now, err := time.Parse("2006-01-02", tt.now)
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range tt.d {
			if whole, cut := parsedAlone(t, d, "q", now.Add(12*time.Hour)); !whole || cut == tt.lost {
				t.Errorf("%q, %s: stays in a whole answer %v, in a cut one %v, want %v", d.Ref, d.Date, whole, cut, !tt.lost)
			}
		}
	}
}

// TestCalendarGuessesLeaveAnEntryWithoutAStart: "since the last upgrade" with
// the end alone, today, is no day looked up for the upgrade.
func TestCalendarGuessesLeaveAnEntryWithoutAStart(t *testing.T) {
	entry := spanOf("since the last upgrade", "", "2026-12-27")
	if left := withoutCalendarGuesses([]TemporalDate{entry}, "What changed since the last upgrade?", parserDay); len(left) != 1 {
		t.Errorf("dropped, left %+v", left)
	}
}

// TestCalendarGuessesFollowTheCalendar: on every day of a leap year, what the
// prompt's calendar lists for a word that points back or ahead is a guess
// beside a thing, and the day after its last one and the week before last are
// none.
func TestCalendarGuessesFollowTheCalendar(t *testing.T) {
	iso := func(d time.Time) string { return d.Format("2006-01-02") }
	for now := time.Date(2027, 12, 25, 0, 0, 0, 0, time.UTC); now.Year() < 2029; now = now.AddDate(0, 0, 1) {
		week := now.AddDate(0, 0, -(int(now.Weekday())+6)%7)
		guesses := []TemporalDate{
			spanOf("letzten Umbau", iso(week.AddDate(0, 0, -7)), iso(week.AddDate(0, 0, -1))),
			spanOf("nächsten Umbau", iso(week.AddDate(0, 0, 7)), iso(week.AddDate(0, 0, 13))),
			spanOf("letzten Umbau", iso(week.AddDate(0, 0, -2)), iso(week.AddDate(0, 0, -1))),
			spanOf("nächsten Umbau", iso(week.AddDate(0, 0, 12)), iso(week.AddDate(0, 0, 13))),
		}
		for n := -7; n <= 7; n++ {
			guesses = append(guesses, spanOf("letzten Umbau", iso(now.AddDate(0, 0, n)), ""))
		}
		if left := withoutCalendarGuesses(guesses, "Was war beim letzten Umbau?", now); len(left) != 0 {
			t.Fatalf("on %s stay %+v", iso(now), left)
		}
		times := []TemporalDate{
			spanOf("nächsten Umbau", iso(week.AddDate(0, 0, 21)), ""),
			spanOf("letzten Umbau", iso(week.AddDate(0, 0, -14)), iso(week.AddDate(0, 0, -8))),
		}
		if left := withoutCalendarGuesses(times, "Was war beim letzten Umbau?", now); len(left) != 2 {
			t.Fatalf("on %s stay %+v", iso(now), left)
		}
	}
}
