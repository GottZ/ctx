package llm

import (
	"testing"
	"time"
)

// The follow-ups of issue #559 kept on issue #487: the questions its bot
// review named, with the reading each should have, beside the forms that must
// not move. The wider sets are the holdout (TestRules_HoldoutOfIssue487).

// TestRules_FollowUpsOfTheDayKeywordRules asks the eight questions of the
// issue on the Sunday they were read on.
func TestRules_FollowUpsOfTheDayKeywordRules(t *testing.T) {
	check517(t, now517, want517{
		// 1: a plural noun behind a determiner is no present.
		"The job ran on Monday and the release notes on Tuesday?": "2026-11-16/past 2026-11-17/past",
		"The job ran on Monday and the vendor comes on Tuesday.":  "2026-11-16/past 2026-11-24/future",
		// An object makes the form a verb, behind the date or as a clause too.
		"The build broke on Monday and the smoke tests on Tuesday?":             "2026-11-16/past 2026-11-17/past",
		"We merged it on Monday and the team tests it on Tuesday.":              "2026-11-16/past 2026-11-24/future",
		"On Monday the auditor checks what we changed on Friday?":               "2026-11-23/future 2026-11-20/past",
		"We merged it on Monday and the team reviews on Friday the open parts.": "2026-11-16/past 2026-11-27/future",
		"We merged it on Monday and the agent files the report on Tuesday.":     "2026-11-16/past 2026-11-24/future",
		"The build broke on Monday and the vendor checks again on Tuesday.":     "2026-11-16/past 2026-11-24/future",
		"The build broke on Monday and the client checks in on Tuesday.":        "2026-11-16/past 2026-11-24/future",
		"The contract ended on Monday and the vendor sends invoices on Friday.": "2026-11-16/past 2026-11-27/future",
		"The job ran on Monday and the client logs in on Tuesday.":              "2026-11-16/past 2026-11-24/future",
		"The job ran on Monday and the client logs out on Tuesday.":             "2026-11-16/past 2026-11-24/future",
		"The parser broke on Monday and the error logs on Tuesday?":             "2026-11-16/past 2026-11-17/past",
		// 2: the clause of the main verb begins behind a relative clause
		// without its pronoun, however short.
		"Will the server we repaired on Monday be restarted on Friday?": "2026-11-16/past 2026-11-27/future",
		"The bug we found will be fixed on Friday.":                     "2026-11-27/future",
		"Was the server we repaired on Monday restarted on Friday?":     "2026-11-16/past 2026-11-20/past",
		"Will the docs we wrote be published on Friday?":                "2026-11-27/future",
		// 3: every participle of a chain has the auxiliary of the first.
		"Will it be fixed and deployed and reviewed and merged on Monday?": "2026-11-23/future",
		"Was it fixed and deployed and reviewed and merged on Monday?":     "2026-11-16/past",
		"We fixed and deployed and reviewed and merged it on Monday.":      "2026-11-16/past",
		// 4: a weekday with a direction of its own is no name of the keyword's
		// day.
		"Compare yesterday with next Saturday":                    "2026-11-21/past 2026-11-28/future",
		"Was haben wir gestern für nächsten Samstag beschlossen?": "2026-11-21/past 2026-11-28/future",
		"Yesterday was Saturday, what happened?":                  "2026-11-21/past",
		"Was ist gestern, am Samstag, passiert?":                  "2026-11-21/past",
		"Letzten Montag lief alles, nächsten Montag auch?":        "2026-11-16/past 2026-11-23/future",
		"Was haben wir für nächsten Dienstag beschlossen?":        "2026-11-24/future",
		// Behind an article the direction counts among others: the keyword's day
		// stays one day, and a story goes on in the past.
		"Ist heute der letzte Sonntag im Monat?":                  "2026-11-22/today",
		"Is tomorrow the last Monday of the month?":               "2026-11-23/future",
		"We met on Monday and the next Friday we shipped, right?": "2026-11-16/past 2026-11-20/past",
		// 5: a window is no repetition of the day it starts on.
		"What broke last night, and what happened over the weekend?": "2026-11-21/past@23 2026-11-21..2026-11-22/past",
		"Was lief gestern Abend, also am Wochenende, schief?":        "2026-11-21/past@19",
		// 6: the day before yesterday keeps its day beside a part of the day.
		"What happened the day before yesterday evening?":     "2026-11-20/past@19",
		"What is planned for the day after tomorrow morning?": "2026-11-24/future@8",
		"What happened yesterday evening?":                    "2026-11-21/past@19",
		// 7: the keywords of a conjunction name their day.
		"Guten Morgen! Was steht heute an und wer übernimmt?":  "2026-11-22/today",
		"Wer hat heute den Morgenkaffee und die Kekse geholt?": "2026-11-22/today",
		"Was steht heute und morgen an?":                       "2026-11-22..2026-11-23/range",
		"Was steht heute am Morgen und am Abend an?":           "2026-11-22/today",
		"Was lief gestern/heute und warum?":                    "2026-11-21..2026-11-22/range",
		"Compare yesterday’s and today's deploys":              "2026-11-21..2026-11-22/range",
		// 8: a part of the day that heads its phrase.
		"Has the afternoon been busy?":              "2026-11-22/today@15",
		"How did the morning go for the team?":      "2026-11-22/today@8",
		"Why was the night so noisy?":               "2026-11-22/today@23",
		"Will the evening be quiet?":                "2026-11-22/today@19",
		"Was the evening quiet at the office?":      "2026-11-22/today@19",
		"How did the night shift go for the team?":  "nil",
		"Was the night shift at the plant busy?":    "nil",
		"Did the morning start time change?":        "nil",
		"Can the morning go-live be moved?":         "nil",
		"How do I enable the night quiet hours?":    "nil",
		"Is the evening free tier still available?": "nil",
	})
}

// TestRules_WindowEdgesOfIssue487: "since the" is "seit dem" and "until the"
// before a day date "bis zum", a date in quotation marks is the edge it is
// without them, and a month without its year that is running ends this month,
// not the next year's.
func TestRules_WindowEdgesOfIssue487(t *testing.T) {
	check517(t, now517, want517{
		"What changed since the 15.03.2024?":          "2024-03-15..2026-11-22/range",
		"What held until the 15.03.2024?":             "2024-03-15/until",
		"Was hat sich seit „15.03.2024“ geändert?":    "2024-03-15..2026-11-22/range",
		"What changed since \"2024-03-15\"?":          "2024-03-15..2026-11-22/range",
		"Was galt bis »15.03.2024«?":                  "2024-03-15/until",
		"What changed since the release?":             "nil",
		"What happened on the 15.03.2024?":            "2024-03-15/past",
		"What changed since (2024-03-15)?":            "2024-03-15..2026-11-22/range",
		"What broke since the Friday deploy?":         "2026-11-20..2026-11-22/range",
		"What did we do until the Friday release?":    "2026-11-20/past",
		"Was muss bis November fertig sein?":          "2026-11-22..2026-11-30/range",
		"Was muss bis Ende November fertig sein?":     "2026-11-22..2026-11-30/range",
		"Was muss bis Anfang November fertig sein?":   "2026-11-22..2027-11-01/range",
		"Was muss bis Oktober fertig sein?":           "2026-11-22..2027-10-31/range",
		"Was muss bis nächsten November fertig sein?": "2026-11-22..2027-11-30/range",
		"Was galt bis November 2026?":                 "2026-11-30/until",
	})
	// "Ende Februar" before a leap year: the last day of the running month.
	check517(t, time.Date(2027, 2, 10, 12, 0, 0, 0, time.UTC), want517{
		"Was muss bis Ende Februar fertig sein?": "2027-02-10..2027-02-28/range",
	})
}

// TestRules_HoldoutOfIssue487 is the gate of the holdout of the follow-ups
// (testdata/temporal_classes_487), written with its expectations and hashed
// before the first rule changed, and of the questions of a fresh reviewer
// (r1-review).
func TestRules_HoldoutOfIssue487(t *testing.T) {
	checkHoldout(t, "temporal_classes_487", "ba090aaa", map[string]int{
		"g1-plural": 27, "g2-reduced-relative": 22, "g3-participle-chain": 15, "g4-weekday-beside-keyword": 17,
		"g5-window-beside-day": 8, "g6-day-before-yesterday-part": 11, "g7-second-keyword": 16,
		"g8-part-heads-its-phrase": 24, "g9-window-edges": 18,
		"r1-review": 228,
	})
}

// TestRules_CostIsLinearInTheShapesOfIssue487 holds the forms of the
// follow-ups to the bounds of the older ones.
func TestRules_CostIsLinearInTheShapesOfIssue487(t *testing.T) {
	checkLinearCost(t, []costShape{
		{"participle-chain", func(n int) string {
			return "will it be " + wholeUnits("fixed and deployed and tagged or merged and ", n)
		}},
		{"finite-chain", func(n int) string { return "they " + wholeUnits("fixed and deployed and ", n) }},
		{"reduced-relative-main", func(n int) string {
			return wholeUnits("the server we repaired on Monday will be restarted on Friday ", n)
		}},
		{"plural-heads", func(n int) string {
			return wholeUnits("the job ran on Monday and the release notes on Tuesday and ", n)
		}},
		{"object-verbs", func(n int) string { return "it ran and the team " + wholeUnits("reviews on the ", n) }},
		{"directed-weekdays", func(n int) string { return wholeUnits("yesterday with next Saturday and last Saturday ", n) }},
		{"keywords-in-words", func(n int) string { return wholeUnits("gestern/heute und morgen-Report ", n) }},
		{"day-parts", func(n int) string {
			return wholeUnits("was the evening quiet at the office, how did the morning go for us, ", n)
		}},
		{"the-day-before", func(n int) string { return wholeUnits("the day before yesterday evening ", n) }},
	})
}
