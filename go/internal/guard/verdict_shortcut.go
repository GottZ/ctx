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
// word with a digit in it — a number, a date, a version, a port, an id, a
// measurement with its unit — without the quotes, brackets and sentence marks
// around it; signs, units and comparisons stay ("-5" is not "5", ">5" not
// "5"). It counts as carried only where C holds the same word, never where it
// stands inside another one: "10" occurs in "100" (review B1 of #635).
//
// It answers one side only. A value C lacks says that N holds something of
// its own, or writes it differently ("1.000" for "1000"), and N is kept: the
// error is a duplicate that stays. No value missing says nothing about the
// words, which are the model's to read. Counted over the 934 pairs of the
// measurement (GUARD-LLM.md): of the 222 with an N over 6 000 characters that
// must not be archived it finds a missing value in 220, and in all five that
// may be; a copy, a shortened copy and a reformatted one miss none.
func VerdictValuesMissing(n, c *VerdictBlock) int {
	have := verdictValues(c)
	missing := 0
	for v := range verdictValues(n) {
		if !have[v] {
			missing++
		}
	}
	return missing
}

// verdictValueMarks are the characters taken off both ends of a word before
// it is compared: quotes, brackets, markup and sentence marks. A sign, a unit
// or a comparison belongs to the value and stays.
const verdictValueMarks = "\"'`„“”‚‘’«»()[]{}*_,;:.!?…|"

// verdictValues is the set of the values in b's title and content.
func verdictValues(b *VerdictBlock) map[string]bool {
	out := map[string]bool{}
	for _, text := range []string{b.Title, b.Content} {
		for w := range strings.FieldsSeq(text) {
			if w = strings.Trim(w, verdictValueMarks); strings.ContainsFunc(w, unicode.IsNumber) {
				out[w] = true
			}
		}
	}
	return out
}
