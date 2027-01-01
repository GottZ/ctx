package llm

import (
	"strings"
	"time"
)

// periodDates are the dates of r that can be a time a question asks for: a day
// or a window a block can lie in. now is the day r was resolved on. Left out
// are
//   - a phase of a cycle ("nachts", "Monatsanfang", "immer dienstags"): the
//     weights hold no linear share, and the day beside them only carries the
//     phase. A weekend has such weights and is a window of two days all the
//     same, unless the question asks for every one (Recurs),
//   - a day the model most likely took from the prompt's calendar for a thing
//     ("beim letzten Umbau" as last week, calendarGuesses), and
//   - an entry without a start day ("seit dem Umbau").
//
// Whether the question asks for them is judged behind it (JudgePeriods). The
// dates themselves stay in r for the stages that read them before.
func (r *TemporalResult) periodDates(question string, now time.Time) []TemporalDate {
	if r.Recurs || len(r.Dates) == 0 {
		return nil
	}
	phase := r.DimensionWeights != nil && r.DimensionWeights["linear"] <= 0
	guesses := calendarGuesses(r.Dates, question, now)
	var dates []TemporalDate
	for i, d := range r.Dates {
		if !guesses[i] && isDay(d.Date) && (!phase || d.End != nil) {
			dates = append(dates, d)
		}
	}
	return dates
}

// Periods are the times r ranks its question by: those of a PeriodReading, none
// for the result it was made from and for a nil r.
func (r *TemporalResult) Periods() []TemporalDate {
	if r == nil {
		return nil
	}
	return r.periods
}

// WithPeriods returns question with the periods of r behind it, for a stage
// that judges a block by the question's text alone and cannot know which days
// "letzte Woche" means: "… letzte Woche … (2026-12-21 – 2026-12-27)". The form
// is the ISO days the blocks write and holds no word of a language; an open
// window ends in its dash. A question without a period comes back as it is,
// byte for byte, and one that already writes a period does not get it twice.
func WithPeriods(question string, r *TemporalResult) string {
	var spans []string
	for _, d := range r.Periods() {
		if s := periodSpan(d); !strings.Contains(question, s) {
			spans = append(spans, s)
		}
	}
	if len(spans) == 0 {
		return question
	}
	return question + " (" + strings.Join(spans, "; ") + ")"
}

// periodSpan writes the period d: its day, or the first and the last day of
// its window.
func periodSpan(d TemporalDate) string {
	switch {
	case d.lastDay() > d.Date:
		return d.Date + " – " + *d.End
	case d.End == nil && d.Dir == DirFrom:
		return d.Date + " –"
	case d.End == nil && d.Dir == DirUntil:
		return "– " + d.Date
	}
	return d.Date
}

// lastDay is the last day of the closed period d: its End, or its Date where
// End is none, no day or before it.
func (d TemporalDate) lastDay() string {
	if d.End != nil && isDay(*d.End) && *d.End > d.Date {
		return *d.End
	}
	return d.Date
}

// Holds reports whether the day of t (UTC, as the dates of a block's content are
// kept) lies in the period d.
func (d TemporalDate) Holds(t time.Time) bool {
	day := t.UTC().Format("2006-01-02")
	switch {
	case d.End == nil && d.Dir == DirUntil:
		return day <= d.Date
	case d.End == nil && d.Dir == DirFrom:
		return day >= d.Date
	}
	return d.Date <= day && day <= d.lastDay()
}

// TemporalFTSTerms is the full-text expansion of r (websearch_to_tsquery OR
// string). Periods that together hold no more than maxFTSDates days are
// written day by day and without their month: the month matches every block of
// it, each of them ranks as high as a block of the days asked for, and the arm
// (100 blocks) fills with the rest of the month. Everything else (a longer or
// an open window, a phase, a guess) keeps the edges and the month of
// TemporalToFTSExpansion. The terms do not get more: at most maxFTSDates.
func TemporalFTSTerms(r *TemporalResult) string {
	if r == nil {
		return ""
	}
	if days := periodDays(r); days != nil {
		return strings.Join(days, " OR ")
	}
	return TemporalToFTSExpansion(r.Dates)
}

// periodDays lists the days of r's dates in order, or nil where one of them is
// no closed period or where they are more than maxFTSDates.
func periodDays(r *TemporalResult) []string {
	periods := r.Periods()
	if len(periods) != len(r.Dates) {
		return nil
	}
	seen := make(map[string]bool)
	var days []string
	for _, d := range periods {
		if d.End == nil && (d.Dir == DirFrom || d.Dir == DirUntil) {
			return nil
		}
		last := d.lastDay()
		first, _ := time.Parse("2006-01-02", d.Date)
		for day := first; ; day = day.AddDate(0, 0, 1) {
			s := day.Format("2006-01-02")
			if s > last {
				break
			}
			if seen[s] {
				continue
			}
			if len(days) == maxFTSDates {
				return nil
			}
			seen[s] = true
			days = append(days, s)
		}
	}
	return days
}
