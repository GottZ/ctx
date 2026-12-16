package guard

import (
	"regexp"
	"strings"
)

// VerdictShortcut answers a pair without the model where the answer can be
// proven from the text alone, and only in the one direction where a wrong
// answer is impossible: N adds nothing to C.
//   - "same": the contents are equal after folding whitespace and case.
//   - "contained": N has at least shortcutMinWords words and every run of
//     five consecutive words of N occurs in C — nothing N says is missing
//     from C, in N's own words and order.
//
// Measured on the 934 read pairs (GUARD-LLM.md §1): 27 pairs taken, none of
// them one whose N holds something C lacks. "" leaves the pair to the model.
// Neither side may be cut: the caller passes the full contents.
func VerdictShortcut(nContent, cContent string) string {
	if foldSpace(nContent) == foldSpace(cContent) {
		return VerdictSame
	}
	nw, cw := shortcutWords(nContent), shortcutWords(cContent)
	if len(nw) < shortcutMinWords {
		return ""
	}
	have := make(map[string]struct{}, len(cw))
	for _, g := range wordGrams(cw) {
		have[g] = struct{}{}
	}
	for _, g := range wordGrams(nw) {
		if _, ok := have[g]; !ok {
			return ""
		}
	}
	return VerdictContained
}

// shortcutMinWords keeps short blocks out of the containment shortcut: five
// words of a short note recur in many longer ones without the note's point.
const shortcutMinWords = 20

// shortcutGram is the run length of the containment test.
const shortcutGram = 5

var shortcutWordRE = regexp.MustCompile(`[\p{L}\p{N}_]+`)

func foldSpace(s string) string { return strings.ToLower(strings.Join(strings.Fields(s), " ")) }

func shortcutWords(s string) []string { return shortcutWordRE.FindAllString(strings.ToLower(s), -1) }

func wordGrams(w []string) []string {
	if len(w) < shortcutGram {
		return nil
	}
	out := make([]string, 0, len(w)-shortcutGram+1)
	for i := 0; i+shortcutGram <= len(w); i++ {
		out = append(out, strings.Join(w[i:i+shortcutGram], "\x00"))
	}
	return out
}
