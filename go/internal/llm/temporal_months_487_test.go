package llm

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// The bare month of issue #487: "was war im März", "im Mai", "in March". The
// wider sets are the holdout (TestRules_HoldoutOfBareMonths).

// noonOf is noon UTC of the day.
func noonOf(y int, m time.Month, d int) time.Time { return time.Date(y, m, d, 12, 0, 0, 0, time.UTC) }

// TestRules_ABareMonthByTheTenseOfItsClause: a month behind its preposition is
// the window of that month, the last one in the past, the next one ahead; a
// present the rules know looks ahead, a search without a verb back.
func TestRules_ABareMonthByTheTenseOfItsClause(t *testing.T) {
	past := func(m string) string {
		return map[string]string{"2": "2026-02-01..2026-02-28/range", "3": "2026-03-01..2026-03-31/range",
			"5": "2026-05-01..2026-05-31/range", "6": "2026-06-01..2026-06-30/range", "8": "2026-08-01..2026-08-31/range"}[m]
	}
	check517(t, now517, want517{
		"was war im März":                                 past("3"),
		"was geschah im Mai":                              past("5"),
		"What did we ship in February?":                   past("2"),
		"In May, what did we ship?":                       past("5"),
		"Was haben wir im März deployt?":                  past("3"),
		"Didn't we already rotate keys in May?":           past("5"),
		"Was latency high in August?":                     past("8"),
		"Was war im letzten Mai?":                         past("5"),
		"Which jobs may have failed in June?":             past("6"),
		"Was hat Frau Mai im Mai präsentiert?":            past("5"),
		"Was haben wir im Dezember released?":             "2025-12-01..2025-12-31/range",
		"What did we ship in August and September?":       "2026-08-01..2026-08-31/range 2026-09-01..2026-09-30/range",
		"In January, what will we migrate?":               "2027-01-01..2027-01-31/range",
		"Im Januar, was steht da an?":                     "2027-01-01..2027-01-31/range",
		"What will we migrate in January?":                "2027-01-01..2027-01-31/range",
		"Was steht im Oktober an?":                        "2027-10-01..2027-10-31/range",
		"Was wird im Oktober fällig und was war im März?": "2027-10-01..2027-10-31/range " + past("3"),
		// a present
		"Was gilt im März?":                       "2027-03-01..2027-03-31/range",
		"Was deployen wir im Januar?":             "2027-01-01..2027-01-31/range",
		"Wer hat im Dezember Bereitschaft?":       "2026-12-01..2026-12-31/range",
		"When is the audit in May?":               "2027-05-01..2027-05-31/range",
		"Who is on call in December?":             "2026-12-01..2026-12-31/range",
		"Müssen wir im Februar den Key tauschen?": "2027-02-01..2027-02-28/range",
		"Was ist für März geplant?":               "2027-03-01..2027-03-31/range",
		"What is due next April?":                 "2027-04-01..2027-04-30/range",
		// no verb, and a request for what the store holds
		"reviews im April":                       "2026-04-01..2026-04-30/range",
		"release notes in march":                 past("3"),
		"im März":                                past("3"),
		"Zeig mir alle Releases vom November":    "2026-11-01..2026-11-30/range",
		"Can you show me the incidents in June?": past("6"),
		// a relative clause and an embedded question
		"Ist der Fehler, der im Mai auftrat, behoben?": past("5"),
		"Wo ist der Vertrag, der im März endet?":       "2027-03-01..2027-03-31/range",
		"Can you tell me who broke the build in May?":  past("5"),
		"Was habe ich im Mai bei Reichelt bestellt?":   past("5"),
		"Wann fliege ich im Mai nach Rom?":             "2027-05-01..2027-05-31/range",
		"What needs to be paid in January?":            "2027-01-01..2027-01-31/range",
		"Notizen im Mai zu Postgres":                   past("5"),
	})
}

// TestRules_TheRunningMonthAndTheTurnOfTheYear: the running month counts in
// the past and ahead, "letzten" and "nächsten" name the month of the year
// beside it, and what the turn of the year leaves open is not read.
func TestRules_TheRunningMonthAndTheTurnOfTheYear(t *testing.T) {
	check517(t, noonOf(2026, time.December, 22), want517{
		"Was war im Dezember?":                          "2026-12-01..2026-12-31/range",
		"Was ist im Dezember noch geplant?":             "2026-12-01..2026-12-31/range",
		"Was war im letzten Dezember?":                  "2025-12-01..2025-12-31/range",
		"What happens next December?":                   "2027-12-01..2027-12-31/range",
		"Was war in diesem Dezember los?":               "2026-12-01..2026-12-31/range",
		"Was steht im Januar an?":                       "2027-01-01..2027-01-31/range",
		"Was haben wir im November und Dezember getan?": "2026-11-01..2026-11-30/range 2026-12-01..2026-12-31/range",
		"Was machen wir im Dezember und Januar?":        "2026-12-01..2026-12-31/range 2027-01-01..2027-01-31/range",
		// December and the January behind it lie in two years, in the past.
		"Was war im Dezember und Januar?": "nil",
	})
	// On the first day of a month nothing of it has been.
	check517(t, noonOf(2026, time.December, 1), want517{
		"Was war im Dezember los?":  "nil",
		"Was steht im Dezember an?": "2026-12-01..2026-12-31/range",
		"Was war im November los?":  "2026-11-01..2026-11-30/range",
	})
	check517(t, noonOf(2028, time.February, 29), want517{
		"Was war im Februar?":        "2028-02-01..2028-02-29/range",
		"What was due in February?":  "2028-02-01..2028-02-29/range",
		"Was machen wir im Februar?": "2028-02-01..2028-02-29/range",
	})
	// Asked in November: the two months of the year's end lie in two years,
	// and what is arranged for December is as likely the one right ahead.
	check517(t, now517, want517{
		"Was haben wir im November und Dezember getan?":    "nil",
		"Was haben wir im November und im Dezember getan?": "nil",
		"Did I cancel my appointment in December?":         "nil",
		// So is October, just over, for a present and a future that leave it
		// open, and not for a plan.
		"Welche Belege fehlen im Oktober noch?":           "nil",
		"I need to find incidents in October":             "nil",
		"Welche Server werden im Oktober erwähnt?":        "nil",
		"Was ist im Oktober geplant?":                     "2027-10-01..2027-10-31/range",
		"Who signed up for the party in December?":        "nil",
		"Hat der Kunde den Termin im Dezember bestätigt?": "nil",
		"What went wrong in December?":                    "2025-12-01..2025-12-31/range",
		"What did we learn from the outage in June?":      "2026-06-01..2026-06-30/range",
	})
}

// TestRules_AMonthNamedAnotherWayIsLeftAlone: a month with its year, a day or
// a place in it, at the end of a span or of an edge, as a name, a word, a
// title or a part of a compound, and a direction the form does not tell are
// left to the LLM fallback, as before.
func TestRules_AMonthNamedAnotherWayIsLeftAlone(t *testing.T) {
	want := want517{}
	for _, q := range []string{
		// another date
		"Was war im März 2024?", "What broke in June last year?", "Was war im März 24?", "Was war Ende März?", "Was war am 15. März?",
		"Was war am 3. im März?", "Was war in der ersten Woche im März?", "Was war im ersten Quartal und im Mai?", "Was war im August/September?",
		"What happened in mid-March?", "Was lief zwischen März und Mai?", "what happened in april to may", "compare deploys in april vs may",
		// an edge
		"Was hat sich seit dem Umbau im März geändert?", "What changed since we moved in March?", "Seit wir im März umgezogen sind, was fehlt?",
		"Which DB was used up to the switch in June?", "Was gilt vom Januar an?", "Was lief im Dezember bis zum Release?",
		// not the month
		"Which outages were not in March?", "Was passiert immer im Dezember?", "Was machen wir normalerweise im Dezember?",
		"May I restart the daemon?", "The state the job is in may change, how do I lock it?", "soldiers in march formation",
		"What is in April Jones's review?", "Wer war in April verliebt?", "Was sagt Frau März zum Vertrag?", "Was steht im Mai-Release?",
		"Wer hat den Film Im August in Osage County gesehen?", "Wo ist der Block „Ausfälle im Juni“?", "Which block is titled 'Incidents in June'?", "Who played in March of the Penguins?",
		// a month that may belong to a noun
		"Wird der im März gemeldete Fehler behoben?", "Will the outage in March be investigated?", "Wo ist das Protokoll vom Meeting im März?",
		"I need the notes from the meeting in April", "What can we learn from the outage in March?", "Was sagen Notizen im März über Postgres?", "Was kostet Strom im März?",
		"Is the outage in March documented?",
		// a direction the form does not tell
		"Why is latency high in March?", "Warum fällt im März ständig der Tunnel aus?", "Haben wir im August etwas zu Rerank?",
		"Was sollte ich im Januar erledigen?", "What did Anna say she would do in January?", "Wer hat beschlossen, im Januar umzuziehen?",
		"What's new in March?", "Welche Blöcke gibt es im Mai?", "What could have broken in March?",
		"Schedule the upgrade in March", "Endet der Vertrag im März?", "Wer hat beschlossen, im Januar zu migrieren?",
		"Who decided to migrate in March?", "Did Tom say he will come in February?", "Haben wir im März ein Release geplant?",
		"Welcher Server starb im März?", "Who quit in March?", "Was strichen wir im März?", "Wie ist der Stand im Dezember?", "Termine im Januar",
	} {
		want[q] = "nil"
	}
	check517(t, now517, want)
	// The other rules answer first.
	check517(t, now517, want517{
		"Was hat Anna gestern über den Ausfall im März gesagt?": "2026-11-21/past",
		"Was war am letzten Montag im März?":                    "2026-11-16/past",
	})
}

// TestRules_InMayLeavesTheWeekdayAlone: the "may" behind the particle of a verb
// ("checked in") opens the main clause, and the weekday behind it keeps the
// day it had before the bare month was read. A question no other rule reads has
// the month.
func TestRules_InMayLeavesTheWeekdayAlone(t *testing.T) {
	check517(t, now517, want517{
		"The guests that we checked in may leave on Monday.": "2026-11-23/future",
		"The users who logged in may see it on Friday.":      "2026-11-27/future",
		"The guests that we checked in may leave.":           "nil",
		"Can you tell me who broke the build in May?":        "2026-05-01..2026-05-31/range",
		"which host is the one that broke in may":            "2026-05-01..2026-05-31/range",
		"What did we check in? May I see it?":                "nil",
	})
}

// TestRules_APartOfTheMonthIsNotTheMonth: a day or a week of the month, before
// it or behind it, and a season beside it.
func TestRules_APartOfTheMonthIsNotTheMonth(t *testing.T) {
	want := want517{}
	for _, q := range []string{
		"Was war im März am 15.?", "Was war im März, am 15.?", "Was war im März den 15.?", "Was war im März vom 3. bis 5.?",
		"What happened in March on the 15th?", "What happened in March, on the 15th?", "Was war am 15. im März?",
		"Was war im März am dritten Tag?", "What happened in March in the second week?", "Was war im März gegen Ende?",
		"What happened in March, at the beginning?", "spring in March", "What broke in fall and in March?",
	} {
		want[q] = "nil"
	}
	check517(t, now517, want)
	// A number that is no day, and a German "Fall".
	const march = "2026-03-01..2026-03-31/range"
	check517(t, now517, want517{
		"Was war im März mit Postgres 15?":    march,
		"Was war im März um 15 Uhr los?":      march,
		"What caused the 3 outages in March?": march,
		"Welcher Fall war im März offen?":     march,
		"Spring Boot Upgrade im März":         march,
	})
}

// TestRules_AStatementIsNoSearchWithoutAVerb: the present of a verb no list
// holds, told by its place, is not read; a search looks back.
func TestRules_AStatementIsNoSearchWithoutAVerb(t *testing.T) {
	want := want517{}
	for _, q := range []string{
		"The release ships in April", "Our contract runs out in April", "Contract runs out in April", "The servers move in April",
		"Das Zertifikat verlängert sich im April", "zertifikat verlängert sich im april", "Der Mietvertrag erlischt im April",
	} {
		want[q] = "nil"
	}
	for _, q := range []string{
		"Release notes in April", "Backup failures in April", "deploy failures in april", "kubernetes upgrade in april",
		"the postgres upgrade in april", "Fehler beim Backup im April", "Kosten gesamt im April", "Ausfälle mit Docker im April",
	} {
		want[q] = "2026-04-01..2026-04-30/range"
	}
	check517(t, now517, want)
}

// TestRules_ABareMonthWeighsLinearAndMonth: the weights of "letzten Monat".
func TestRules_ABareMonthWeighsLinearAndMonth(t *testing.T) {
	r := NormalizeTemporalRules("was war im März", now517)
	if r == nil || len(r.DimensionWeights) != 2 || r.DimensionWeights["linear"] != 0.5 || r.DimensionWeights["month"] != 0.5 {
		t.Fatalf("weights of a bare month: %+v, want linear 0.5 and month 0.5", r)
	}
	if ref := r.Dates[0].Ref; ref != "im märz" {
		t.Errorf("reference %q, want the phrase", ref)
	}
}

// TestQuotedWords: the words between two quotation marks, no apostrophe
// inside a word and no mark without a second one. (clauseTokens leaves the
// typographic marks on the words.)
func TestQuotedWords(t *testing.T) {
	for q, want := range map[string]string{
		`Wo ist "Im März" und was war im Mai?`: "im märz",
		`Wo ist „Rückblick im März“?`:          "„rückblick im märz“",
		`Which block is 'Incidents in June'?`:  "incidents in june",
		`What's in the team's log in June?`:    "",
		`Der 3.5" Schacht im März`:             "",
		`»Mai« oder “June” im Juli`:            "»mai« “june”",
		`"`:                                    "",
		`'`:                                    "",
	} {
		c := clauseTokens(q)
		var got []string
		for i, in := range quotedWords(strings.ToLower(q), c.offs) {
			if in {
				got = append(got, c.words[i])
			}
		}
		if s := strings.Join(got, " "); s != want {
			t.Errorf("%q: quoted %q, want %q", q, s, want)
		}
	}
}

// TestRules_AMonthInAQuestionLowercasingLengthens: the offsets of the words
// are those of the lowercased question, also where lowercasing changes its
// length; the last two questions only must not panic.
func TestRules_AMonthInAQuestionLowercasingLengthens(t *testing.T) {
	for _, q := range []string{"İİİ Was war im März?", "ȺȺȺ „im Juni“ Was war im März", "İ im", "im März-İ"} {
		r := NormalizeTemporalRules(q, now517)
		if strings.Contains(q, "Was war") && fmt517(r) != "2026-03-01..2026-03-31/range" {
			t.Errorf("%q: got %s", q, fmt517(r))
		}
	}
}

// TestRules_HoldoutOfBareMonths is the gate of the holdout of the bare month
// (testdata/temporal_months_487): questions written with their expectations
// and hashed before the rule existed, every question of the earlier corpora
// that names a month and that no rule answered, and the questions of two fresh
// reviewers (r1-blind and r2-blind written before the change was read,
// r1-targeted and r2-targeted after).
// No question right at 8d9bbe5c may be wrong now, and each file keeps its
// number of right ones. A question the rule does not read where it should is a
// question left to the LLM fallback, as before; one it reads wrong moves the
// window by a year, and there is none among those no rule answered at 8d9bbe5c.
func TestRules_HoldoutOfBareMonths(t *testing.T) {
	checkHoldout(t, "temporal_months_487", "8d9bbe5c", map[string]int{
		"a-de-past": 27, "b-de-ahead": 20, "c-en-past": 22, "d-en-ahead": 15, "e-verbless": 21, "f-direction": 20,
		"g-running-and-turn": 19, "h-two-months": 17, "i-no-month": 30, "j-not-bare": 27, "k-noun-in-the-present": 16,
		"l-requests": 15, "m-other-prepositions": 13, "z-earlier-corpora": 283, "r1-blind": 342, "r1-targeted": 188,
		"r2-blind": 321, "r2-targeted": 57,
	})
	files, err := filepath.Glob("testdata/temporal_months_487/*.tsv")
	if err != nil {
		t.Fatal(err)
	}
	for _, file := range files {
		raw, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		for _, line := range strings.Split(string(raw), "\n") {
			col := strings.Split(line, "\t")
			if len(col) != 6 || col[5] != "NIL" {
				continue
			}
			day, err := time.Parse("2006-01-02", col[1])
			if err != nil {
				t.Fatalf("%s %s: %v", file, col[0], err)
			}
			if now := canon532(NormalizeTemporalRules(col[3], day.Add(12*time.Hour))); now != "NIL" && !holdout532Right(col[4], now) {
				t.Errorf("%s %s %q: read wrong: %s, expected %s", file, col[0], col[3], now, col[4])
			}
		}
	}
}

// TestRules_CostIsLinearInTheBareMonths holds the forms of a bare month to
// the bounds of the older rules.
func TestRules_CostIsLinearInTheBareMonths(t *testing.T) {
	shapes := []costShape{}
	for name, unit := range map[string]string{
		"months": "im März und ", "clauses": "was war im März, ", "sentences": "Was war im März? ", "present": "was gilt im März, ",
		"future": "will the outage in June ", "future-there": "will there be the outage in June ", "wird": "wird der Umzug im Juni ",
		"noun-phrases": "the outage in June about us ", "homographs": "Jobs in June may have ", "compounds": "im Mai-Release ",
		"quotes": "„im März“ 'in June' ", "edges": "seit dem Umbau ", "infinitives": "beschlossen, im Januar zu migrieren, ",
		"commas": "im Mai, Juni, Juli, ", "relative": "der Fehler, der im Mai auftrat, ",
		"statements": "the release ships in April and ", "may-joined": "who broke the build in May ",
	} {
		shapes = append(shapes, costShape{name, func(n int) string { return wholeUnits(unit, n) + "im Mai" }})
	}
	slices.SortFunc(shapes, func(a, b costShape) int { return strings.Compare(a.name, b.name) })
	checkLinearCost(t, shapes)
}
