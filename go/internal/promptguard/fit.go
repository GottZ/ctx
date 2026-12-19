// fit.go — the budget pass over RENDERED items (#733, the rule of #722/#729):
// what a budget measures is what the prompt carries. A measure of the raw
// text misses everything the rendering adds to it: the CGJ Neutralize puts
// into each control token it breaks, the entities EscapeXML writes for every
// "&<>\"'" (six runes for one quote), and the markup around the item. The
// item rendered once is both the measure and the text, so the two cannot
// drift apart.
//
// Part of ctx by GottZ and Damien Moon — The memory your LLM pretends to have.
// Source: https://github.com/GottZ/ctx
package promptguard

import "unicode/utf8"

// MinCutRunes is the fewest runes of text, marker included, a cut item
// keeps: Assemble's floor, for the callers of Fit that have no floor of
// their own (Item.Floor = MinCutRunes - the marker's runes). A part cut
// shorter is a fragment the model would weigh as evidence it does not have.
const MinCutRunes = minPartRunes

// Item is one part of a prompt a budget pass may shorten or leave out.
type Item struct {
	// Ref identifies the item for the caller; reported in Report.DroppedRefs.
	Ref string
	// Shown is the text the item carries without a budget (at its own cap).
	Shown string
	// Source is the text a cut keeps a prefix of: the item's text before
	// its own cap, so that a cut that ends in Marker is the ONE cut the text
	// gets, never a second one through a marker the cap already wrote (#723).
	// "" means Shown.
	Source string
	// Render renders the item around a text. It is the one rendering of the
	// item: the prompt carries Render(text) and the pass measures it.
	Render func(text string) string
	// Marker is appended to a cut text ("" for a cut that shows none).
	Marker string
	// Floor is the fewest runes of Source a cut keeps before Marker; an item
	// that cannot keep that many is left out instead.
	Floor int
}

// Fitted is the pass's outcome for one item.
type Fitted struct {
	// Text is what the item is rendered with: Shown, Source whole, or the
	// cut. "" when the item is left out.
	Text string
	// Keep is the number of runes of Source the item keeps: before Marker
	// for a cut, all of them for Source whole; -1 for Shown.
	Keep int
	// Dropped reports that the item is left out.
	Dropped bool
}

// Fit fits a prompt into budget runes: fixed is what the prompt carries
// besides the items (system prompt, rule, question, the frame around the
// items), rendered and counted by the caller; each item counts as its
// rendering. Overflow is resolved from the LAST item, Assemble's order (the
// first item is the one every call site ranks highest): an item is cut to
// the longest prefix whose rendering fits the room the others leave it, or
// left out when even that keeps less than its Floor; the items in front of
// it stay as they are. The kept items are therefore always a prefix of
// items, the first of them at most cut, so an ordinal a caller renders into
// an item stays the item's position.
//
// A fixed part over the budget is ErrRuleOverBudget: nothing in it may be
// shortened, and a prompt without it is no smaller prompt.
//
// Report counts what the budget did, never what an item's own cap did: an
// item rendered as Shown is neither truncated nor dropped.
func Fit(fixed int, items []Item, budget int) ([]Fitted, Report) {
	rep := Report{Budget: budget}
	out := make([]Fitted, len(items))
	size := make([]int, len(items))
	total := fixed
	for i, it := range items {
		out[i] = Fitted{Text: it.Shown, Keep: -1}
		size[i] = utf8.RuneCountInString(it.Render(it.Shown))
		total += size[i]
	}
	if fixed > budget {
		rep.Err = ErrRuleOverBudget
		return out, rep
	}
	var dropped []string
	for i := len(items) - 1; i >= 0 && total > budget; i-- {
		room := size[i] - (total - budget)
		if text, keep, ok := CutToFit(items[i], room); ok {
			total += utf8.RuneCountInString(items[i].Render(text)) - size[i]
			out[i] = Fitted{Text: text, Keep: keep}
			if keep < utf8.RuneCountInString(items[i].source()) {
				rep.Truncated++
			}
			continue
		}
		total -= size[i]
		out[i] = Fitted{Dropped: true, Keep: -1}
		dropped = append(dropped, items[i].Ref)
	}
	// In input order, as Assemble reports them.
	for i := len(dropped) - 1; i >= 0; i-- {
		rep.DroppedRefs = append(rep.DroppedRefs, dropped[i])
	}
	rep.Dropped = len(dropped)
	rep.Runes = total
	return out, rep
}

// CutToFit returns the longest cut of the item, a prefix of its Source
// followed by its Marker, whose rendering fits room runes, and the length
// of that prefix; false when no cut that keeps Floor runes fits. Source
// whole comes first where it is not what Shown shows: a text a little
// longer than its own cap renders shorter whole than at the cap with its
// marker, and a text that fits whole is not cut (#723).
//
// The rendering grows with every rune the prefix keeps: by the rune itself
// (or the entity EscapeXML writes for it), plus a CGJ where it completes a
// control token Neutralize breaks. A token cannot run on into the marker
// ("[" completes none), so the search is a binary search. The prefix stops
// one rune short of Source: a caller cuts an item whose whole text does not
// fit. The search does not bound the prefix by the room: a rendering can be
// shorter than its text (ClampLine folds "\r\n" into one glyph).
func CutToFit(it Item, room int) (text string, keep int, ok bool) {
	src := it.source()
	runes := []rune(src)
	if src != it.Shown && utf8.RuneCountInString(it.Render(src)) <= room {
		return src, len(runes), true
	}
	cut := func(k int) (string, bool) {
		s := string(runes[:k]) + it.Marker
		return s, utf8.RuneCountInString(it.Render(s)) <= room
	}
	lo, hi := max(it.Floor, 0), len(runes)-1
	if hi < lo {
		return "", 0, false
	}
	if s, fits := cut(hi); fits {
		return s, hi, true
	}
	if _, fits := cut(lo); !fits {
		return "", 0, false
	}
	for hi-lo > 1 { // cut(lo) fits, cut(hi) does not
		mid := lo + (hi-lo)/2
		if _, fits := cut(mid); fits {
			lo = mid
		} else {
			hi = mid
		}
	}
	text, _ = cut(lo)
	return text, lo, true
}

// source is the text a cut keeps a prefix of.
func (it Item) source() string {
	if it.Source == "" {
		return it.Shown
	}
	return it.Source
}
