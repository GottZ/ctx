package guard

import (
	"strings"
	"unicode"
)

// VerdictShortcut answers a pair without the model only where the text
// proves that N adds nothing to C: the contents are equal after folding
// whitespace (runs of whitespace become one space, ends trimmed; letter case
// stays), and so are the titles, in the same type and category. That is
// "same"; every other pair is the model's.
//
// A containment shortcut ("N's text occurs in C's") is gone (review B1 of
// #635, round 2): a text inside another one is not the same statement — "the
// limit is 10" occurs in "the limit is 100", "planned" in "unplanned", a
// title "Run 1" in "Run 12", and a claim in the sentence that calls it
// refuted. Word bounds alone fix the first three, not the last; the model
// reads all of them. On the held-out set the 14 contained pairs the shortcut
// took went to the model, which archived all 14 in both orders (28 calls
// more on 638 pairs).
//
// The caller passes full contents, and skips the shortcut for a pair joined
// by any link (VerdictPairLinked) — a declared relation is the model's to
// read. "" leaves the pair to the model.
func VerdictShortcut(n, c *VerdictBlock) string {
	if n == nil || c == nil || n.TypeName != c.TypeName || n.Category != c.Category {
		return ""
	}
	if foldSpace(n.Content) == foldSpace(c.Content) && foldSpace(n.Title) == foldSpace(c.Title) {
		return VerdictSame
	}
	return ""
}

// foldSpace folds runs of whitespace into one space and trims the ends;
// every other character stays as it is.
func foldSpace(s string) string { return strings.Join(strings.Fields(s), " ") }

// VerdictValuesMissing counts the values of N, title and content, that C does
// not carry: what an N longer than the measurement's needs besides the
// verdict before it is archived (dream.judgePair, issue #674). A value is a
// word with a digit in it — a number, a date, a version, a port, an id —
// without the quotes, brackets and sentence marks around it. It is compared
// as it is written: a sign, a unit or a comparison written onto it belongs to
// it ("-5" is not "5", ">5" not "5"), one that stands beside it does not
// ("30 s" and "30 min" carry the same "30"). C carries a value of N's content
// when its content holds that word at least as often — a changed number in a
// long text often occurs elsewhere in it — where C's title counts for a value
// N's title does not name too, and one of N's title when it holds it at all;
// never where it stands inside another word: "10" occurs in "100"
// (review B1 of #635).
//
// It is a check of the values and of nothing else. What carries no digit goes
// by the model alone: a sentence N adds, a "not", a name, an id of letters, a
// number written as a word; and so do two values that changed places, and
// brackets that make a number negative ("(5123)").
//
// It answers one side only. A value C lacks says that N holds something of
// its own, or writes it differently ("1.000" for "1000"), and N is kept: the
// error is a duplicate that stays. Counted over the 934 pairs of the
// measurement (GUARD-LLM.md): of the 227 with an N over 6 000 characters it
// finds a missing value in all 222 that must not be archived, and in all five
// that may be. What it lets through is a copy, a shortened copy and a
// reformatted one.
func VerdictValuesMissing(n, c *VerdictBlock) int {
	have, title := verdictValues(c.Content), verdictValues(c.Title)
	named := verdictValues(n.Title)
	missing := map[string]bool{}
	for v, times := range verdictValues(n.Content) {
		if named[v] == 0 {
			times -= title[v]
		}
		if have[v] < times {
			missing[v] = true
		}
	}
	for v := range named {
		if have[v] == 0 && title[v] == 0 {
			missing[v] = true
		}
	}
	return len(missing)
}

// verdictValueMarks are the characters taken off both ends of a word before
// it is compared: quotes, brackets, markup and sentence marks.
const verdictValueMarks = "\"'`„“”‚‘’«»()[]{}*_,;:.!?…|"

// trimValue takes the marks off both ends of a word, but not the point a
// number begins with: ".5123" is not "5123" (review of PR #824).
func trimValue(w string) string {
	w = strings.TrimRight(w, verdictValueMarks)
	v := strings.TrimLeft(w, verdictValueMarks)
	if i := len(w) - len(v); i > 0 && (w[i-1] == '.' || w[i-1] == ',') && v != "" && v[0] >= '0' && v[0] <= '9' {
		return w[i-1:]
	}
	return v
}

// verdictValues counts the values in text.
func verdictValues(text string) map[string]int {
	out := map[string]int{}
	for w := range strings.FieldsSeq(text) {
		if w = trimValue(w); strings.ContainsFunc(w, unicode.IsNumber) {
			out[w]++
		}
	}
	return out
}
