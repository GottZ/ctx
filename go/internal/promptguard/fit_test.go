package promptguard

import (
	"errors"
	"math/rand/v2"
	"strconv"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/GottZ/ctx/internal/redact"
)

// fitRender is a rendering of the kind every guarded builder has: markup
// around the text as GuardText renders it inside a nonce block.
func fitRender(ref string) func(string) string {
	return func(text string) string {
		return "<doc ref=\"" + ref + "\">\n" + Wrap("0123456789abcdef", "doc", GuardText(text)) + "\n</doc>\n"
	}
}

// fitAlphabet is the material the exhaustive tests draw from: every token
// Neutralize breaks and its fragments, every character EscapeXML writes an
// entity for, multi-byte runes and plain letters.
var fitAlphabet = []string{"<|", "<", "|", "\n\nHuman:", "\n\nAssistant:", "\n", "</untrusted_block", "<untrusted_block",
	"&", ">", `"`, "'", "ä", "→", "a", "b", " ", "[", "]"}

func fitRandomText(r *rand.Rand, pieces int) string {
	var sb strings.Builder
	for range pieces {
		sb.WriteString(fitAlphabet[r.IntN(len(fitAlphabet))])
	}
	return sb.String()
}

// TestCutToFitIsTheLongestThatFits compares CutToFit with the cut found by
// trying every prefix, over random texts of every kind of rune the guard
// rewrites and every room between the bare markup and the whole rendering.
func TestCutToFitIsTheLongestThatFits(t *testing.T) {
	r := rand.New(rand.NewPCG(733, 1))
	render := fitRender("1")
	for n := range 120 {
		text := fitRandomText(r, 1+r.IntN(30))
		runes := []rune(text)
		floor := r.IntN(4)
		it := Item{Ref: "1", Shown: text, Render: render, Marker: redact.Truncated, Floor: floor}
		whole := utf8.RuneCountInString(render(text))
		for room := utf8.RuneCountInString(render("")); room < whole; room++ {
			want := -1
			for k := len(runes) - 1; k >= floor; k-- {
				if utf8.RuneCountInString(render(string(runes[:k])+redact.Truncated)) <= room {
					want = k
					break
				}
			}
			got, keep, ok := CutToFit(it, room)
			switch {
			case want < 0 && ok:
				t.Fatalf("text %d %q room %d: cut %q, want none (no prefix of %d runes fits)", n, text, room, got, floor)
			case want >= 0 && !ok:
				t.Fatalf("text %d %q room %d: no cut, want %d runes", n, text, room, want)
			case ok && keep != want:
				t.Fatalf("text %d %q room %d: kept %d runes, want %d", n, text, room, keep, want)
			case ok && got != string(runes[:keep])+redact.Truncated:
				t.Fatalf("text %d %q room %d: cut %q is not the prefix and the marker", n, text, room, got)
			case ok && utf8.RuneCountInString(render(got)) > room:
				t.Fatalf("text %d %q room %d: the cut renders over the room", n, text, room)
			}
		}
	}
}

// TestCutToFitTakesTheSourceWholeFirst: where Shown is the text at its own
// cap with a marker, the text whole can be shorter than that; it fits a room
// Shown does not and is taken whole, not cut.
func TestCutToFitTakesTheSourceWholeFirst(t *testing.T) {
	render := fitRender("1")
	src := strings.Repeat("a", 105)
	shown := strings.Repeat("a", 100) + redact.Truncated // 115 runes, longer than src
	it := Item{Shown: shown, Source: src, Render: render, Marker: redact.Truncated, Floor: 10}
	room := utf8.RuneCountInString(render(src))
	got, keep, ok := CutToFit(it, room)
	if !ok || got != src || keep != 105 {
		t.Errorf("room for the whole text: got %q (keep %d, ok %v), want the text whole", got, keep, ok)
	}
	got, keep, ok = CutToFit(it, room-1)
	if !ok || keep != 104-utf8.RuneCountInString(redact.Truncated) || !strings.HasSuffix(got, redact.Truncated) {
		t.Errorf("one rune less: got %q (keep %d, ok %v), want a cut of the text", got, keep, ok)
	}
}

// TestFitCutsFromTheLast: the pass leaves the first items as they are, cuts
// the last one it needs to and leaves out the ones after it; the prompt
// renders within the budget, the counters say what the budget did, and the
// kept items are a prefix.
func TestFitCutsFromTheLast(t *testing.T) {
	var items []Item
	for i := range 5 {
		ref := strconv.Itoa(i + 1)
		items = append(items, Item{Ref: ref, Shown: strings.Repeat(`a"<|`, 100), Render: fitRender(ref), Marker: redact.Truncated, Floor: 20})
	}
	size := utf8.RuneCountInString(fitRender("1")(items[0].Shown))
	const fixed = 500
	for _, budget := range []int{fixed + 5*size, fixed + 5*size - 1, fixed + 3*size + size/2, fixed + 2*size + 30, fixed + size, fixed + 10} {
		out, rep := Fit(fixed, items, budget)
		if rep.Err != nil {
			t.Fatalf("budget %d: %v", budget, rep.Err)
		}
		total, kept, cut := fixed, 0, 0
		for i, f := range out {
			if f.Dropped {
				for _, g := range out[i:] {
					if !g.Dropped {
						t.Fatalf("budget %d: item %d is kept after a dropped one", budget, i+1)
					}
				}
				break
			}
			kept++
			if f.Keep >= 0 {
				cut++
				if i != kept-1 || (i+1 < len(out) && !out[i+1].Dropped) {
					t.Errorf("budget %d: item %d is cut but not the last one kept", budget, i+1)
				}
			} else if f.Text != items[i].Shown {
				t.Errorf("budget %d: item %d is changed without a cut", budget, i+1)
			}
			total += utf8.RuneCountInString(items[i].Render(f.Text))
		}
		if total > budget || rep.Runes != total {
			t.Errorf("budget %d: the prompt renders %d runes (reported %d)", budget, total, rep.Runes)
		}
		if rep.Truncated != cut || rep.Dropped != len(items)-kept || len(rep.DroppedRefs) != rep.Dropped {
			t.Errorf("budget %d: report %+v, want %d truncated and %d dropped", budget, rep, cut, len(items)-kept)
		}
		for j, ref := range rep.DroppedRefs {
			if want := strconv.Itoa(kept + j + 1); ref != want {
				t.Errorf("budget %d: dropped refs %v, want them in input order from %d", budget, rep.DroppedRefs, kept+1)
				break
			}
		}
	}
	if _, rep := Fit(fixed, items, fixed+5*size); rep.Cut() {
		t.Errorf("a budget that holds every item: report %+v, want nothing cut", rep)
	}
}

// TestFitFixedOverTheBudget: what may not be shortened over the budget is an
// error, never a prompt without it.
func TestFitFixedOverTheBudget(t *testing.T) {
	items := []Item{{Ref: "1", Shown: "text", Render: fitRender("1")}}
	if _, rep := Fit(101, items, 100); !errors.Is(rep.Err, ErrRuleOverBudget) {
		t.Errorf("err = %v, want ErrRuleOverBudget", rep.Err)
	}
}

// TestCutToFitWhenTheRenderingIsShorterThanTheText: a rendering can be
// shorter than its text (ClampLine folds "\r\n" into one glyph); the cut is
// still the longest prefix that fits, not one bounded by the room.
func TestCutToFitWhenTheRenderingIsShorterThanTheText(t *testing.T) {
	text := strings.Repeat("\r\n", 100) + "abc"
	runes := []rune(text)
	render := func(s string) string { return "- " + ClampLine(s) + "\n" }
	it := Item{Shown: text, Render: render, Marker: redact.Truncated, Floor: 1}
	for _, room := range []int{30, 60, 90} {
		want := -1
		for k := len(runes) - 1; k >= 1; k-- {
			if utf8.RuneCountInString(render(string(runes[:k])+redact.Truncated)) <= room {
				want = k
				break
			}
		}
		if _, keep, ok := CutToFit(it, room); !ok || keep != want {
			t.Errorf("room %d: kept %d runes (ok %v), want %d", room, keep, ok, want)
		}
	}
}
