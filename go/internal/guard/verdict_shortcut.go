package guard

import "strings"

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
