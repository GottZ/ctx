package guard

import (
	"regexp"
	"strings"
)

// VerdictShortcut answers a pair without the model where the text proves
// that N adds nothing to C — every character of N, in its order, is in C —
// and only then (review H1/H2 of #635: a word-set test lost signs, symbols,
// emoji and CJK, and a content-only test lost what the title said):
//   - "same": the contents are equal after folding whitespace (runs of
//     whitespace become one space, ends trimmed; letter case stays), and so
//     are the titles;
//   - "contained": N has at least shortcutMinWords words, its folded content
//     occurs in C's folded content as one contiguous text, and its folded
//     title is C's or occurs in C's folded title or content.
//
// Both also need the same type and category: a pair across them is the
// model's. The caller passes full contents, and skips the shortcut for a pair
// joined by any link (VerdictPairLinked) — a declared relation is the
// model's to read. "" leaves the pair to the model.
func VerdictShortcut(n, c *VerdictBlock) string {
	if n == nil || c == nil || n.TypeName != c.TypeName || n.Category != c.Category {
		return ""
	}
	nt, ct := foldSpace(n.Title), foldSpace(c.Title)
	nc, cc := foldSpace(n.Content), foldSpace(c.Content)
	if nc == cc && nt == ct {
		return VerdictSame
	}
	if len(shortcutWordRE.FindAllString(n.Content, -1)) < shortcutMinWords || nc == "" {
		return ""
	}
	if !strings.Contains(cc, nc) {
		return ""
	}
	if nt != ct && !strings.Contains(ct, nt) && !strings.Contains(cc, nt) {
		return ""
	}
	return VerdictContained
}

// shortcutMinWords keeps short blocks out of the containment shortcut: a
// short note recurs in many longer ones without its point.
const shortcutMinWords = 20

var shortcutWordRE = regexp.MustCompile(`[\p{L}\p{N}_]+`)

// foldSpace folds runs of whitespace into one space and trims the ends;
// every other character stays as it is.
func foldSpace(s string) string { return strings.Join(strings.Fields(s), " ") }
