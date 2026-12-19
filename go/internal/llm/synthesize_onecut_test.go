package llm

import (
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/promptguard"
	"github.com/GottZ/ctx/internal/redact"
)

// Issue #723: a source cut to its per-source cap and then trimmed by the
// budget pass by 1 to 14 runes was cut twice — once by the pass (to its
// room, marker included) and once more by the builder (to the cap) — and
// rendered over its room with a broken double marker. These tests drive the
// pass and the builder as Synthesize does and read the source back off the
// rendered user prompt.

const oneCutNonce = "n723"

// oneCutAlphabet is the source text: a repeating alphabet, so a garbled tail
// shows which runes ended up where.
func oneCutAlphabet(runes int) string {
	const abc = "abcdefghijklmnopqrstuvwxyz"
	return strings.Repeat(abc, runes/len(abc)+1)[:runes]
}

// oneCutSources are two sources of the given length. The budget pass shortens
// the LAST content part first, so the second source takes the trim.
func oneCutSources(runes int) []Source {
	out := make([]Source, 0, 2)
	for i := 1; i <= 2; i++ {
		out = append(out, Source{
			ID: "id" + strconv.Itoa(i), Title: "t" + strconv.Itoa(i), Category: "c", Score: 1,
			Content: oneCutAlphabet(runes), Sensitivity: backends.SensPublic,
		})
	}
	return out
}

// renderedSource is the content of source ref as it stands in the rendered
// user prompt: the body of its untrusted_block.
func renderedSource(t *testing.T, user string, ref int) string {
	t.Helper()
	open := `kind="` + sourceMarkerKind + `" ref="` + strconv.Itoa(ref) + `">` + "\n"
	i := strings.Index(user, open)
	if i < 0 {
		t.Fatalf("source %d not in the rendered prompt", ref)
	}
	rest := user[i+len(open):]
	j := strings.Index(rest, "\n</"+promptguard.GuardTag)
	if j < 0 {
		t.Fatalf("source %d: no closing marker", ref)
	}
	return rest[:j]
}

// oneCutCapped is the source at its per-source cut, the form the budget pass
// measures: sourceCut runes of text and the marker (the content whole when it
// is no longer than the cut).
func oneCutCapped(content string, sourceCut int) string {
	if len(content) <= sourceCut {
		return content
	}
	return content[:sourceCut] + redact.Truncated
}

// oneCutRender runs the budget pass with a budget trim runes below what the
// sources render, renders the result and returns the second source as it is
// rendered, the room the pass left its content, and the pass's report. The
// alphabet renders rune for rune, so the room of the content is the room of
// the element less its markup: the content at its per-source cut, less trim.
func oneCutRender(t *testing.T, sourceCut, runes, trim int) (got string, room int, rep promptguard.Report) {
	t.Helper()
	sys, _ := selectSystemPrompt(budgetSettings(0))
	v := synthesisVariant{body: sys}
	now := time.Now()
	sources := oneCutSources(runes)
	// What the whole set renders: the budget a pass with nothing to cut gets.
	full := synthesisFixedRunes(v, oneCutNonce, now, "q", sources, nil)
	for i, src := range sources {
		full += utf8.RuneCountInString(synthesisSource(oneCutNonce, i, src, sourceContent(src.Content, sourceCut, noBudgetRoom)))
	}
	fitted, keeps, rep := fitSourcesToBudget(v, oneCutNonce, now, "q", sources, nil, full-trim, sourceCut)
	if rep.Err != nil {
		t.Fatalf("trim %d: budget pass: %v", trim, rep.Err)
	}
	if len(fitted) != 2 {
		t.Fatalf("trim %d: %d sources kept, want 2", trim, len(fitted))
	}
	sys2, user := buildPromptWith(v, oneCutNonce, now, "q", fitted, keeps, nil, sourceCut)
	if n := utf8.RuneCountInString(sys2) + utf8.RuneCountInString(user); n > full-trim {
		t.Errorf("trim %d: the prompt renders %d runes against a budget of %d", trim, n, full-trim)
	}
	return renderedSource(t, user, 2), utf8.RuneCountInString(oneCutCapped(sources[1].Content, sourceCut)) - trim, rep
}

// checkOneCut holds the rendered source to its room: no more runes than the
// room, exactly one marker, whole and last, and the text before it a prefix
// of the source. Exactly: a source longer than its room renders its first
// room-15 runes and the marker, one cut that fills the room; a source that
// fits its room renders whole.
func checkOneCut(t *testing.T, label, got, raw string, room int) {
	t.Helper()
	if n := utf8.RuneCountInString(got); n > room {
		t.Errorf("%s: the source renders %d runes against a room of %d (tail %q)", label, n, room, oneCutTail(got))
	}
	if len(raw) <= room {
		if got != raw {
			t.Errorf("%s: a source of %d runes in a room of %d renders %q, want it whole", label, len(raw), room, oneCutTail(got))
		}
		return
	}
	if n := strings.Count(got, "[..."); n != 1 {
		t.Errorf("%s: %d marker openings in the rendered source, want 1 (tail %q)", label, n, oneCutTail(got))
	}
	text, ok := strings.CutSuffix(got, redact.Truncated)
	if !ok {
		t.Errorf("%s: the rendered source does not end in the whole marker (tail %q)", label, oneCutTail(got))
		return
	}
	if want := raw[:room-utf8.RuneCountInString(redact.Truncated)]; text != want {
		t.Errorf("%s: %d runes of text before the marker (tail %q), want the source's first %d", label, len(text), oneCutTail(got), len(want))
	}
}

func oneCutTail(s string) string {
	r := []rune(s)
	return string(r[max(0, len(r)-25):])
}

// TestSynthesisSourceTrimmedByTheBudgetIsCutOnce: the three forms the issue
// saw, at trims of 1, 5 and 14 runes. At a cut of 218 runes (10 past a whole
// alphabet) the double cut rendered exactly the issue's tails:
// "abcdefghi[[... truncated]", "abcde[... [... truncated]" and
// " truncated[... truncated]", each `trim` runes over its room.
//
// Falsifying implementation: the builder cutting the budget pass's result
// again at the per-source cap (util.TruncateRunesWithSuffix over a text that
// already ends in the marker).
func TestSynthesisSourceTrimmedByTheBudgetIsCutOnce(t *testing.T) {
	const sourceCut = 218
	for _, tc := range []struct {
		trim   int
		broken string // the tail the double cut rendered
	}{
		{1, "abcdefghi[[... truncated]"},
		{5, "abcde[... [... truncated]"},
		{14, " truncated[... truncated]"},
	} {
		got, room, _ := oneCutRender(t, sourceCut, sourceCut+500, tc.trim)
		if strings.HasSuffix(got, tc.broken) {
			t.Errorf("trim %d: the source ends in the broken double marker %q", tc.trim, tc.broken)
		}
		checkOneCut(t, "trim "+strconv.Itoa(tc.trim), got, oneCutAlphabet(sourceCut+500), room)
	}
}

// TestSynthesisSourceCutOnceOverTheTrimWindow is the property over the whole
// window the issue names (a trim of 1 to 14 runes, a room between the cut and
// the cut plus the marker) and its edges, for a source far longer than the
// cut and for every source length between the cut and the cut plus the
// marker (measured at the cut plus the marker, so also trimmed into the
// window): no rendered source over its room, exactly one marker, whole and
// last, and the one cut filling the room; a source whose text fits its room
// renders whole.
func TestSynthesisSourceCutOnceOverTheTrimWindow(t *testing.T) {
	marker := utf8.RuneCountInString(redact.Truncated)
	for _, sourceCut := range []int{100, 218, MaxBlockChars} {
		lengths := []int{sourceCut + 500}
		for n := sourceCut + 1; n < sourceCut+marker; n++ {
			lengths = append(lengths, n)
		}
		for _, runes := range lengths {
			for trim := 1; trim <= 20; trim++ {
				got, room, _ := oneCutRender(t, sourceCut, runes, trim)
				checkOneCut(t, "cut "+strconv.Itoa(sourceCut)+", source "+strconv.Itoa(runes)+", trim "+strconv.Itoa(trim),
					got, oneCutAlphabet(runes), room)
			}
		}
	}
}

// TestSynthesisBudgetCountsOnlyTheSourceItShortened: the budget pass's
// truncation count (metadata.promptguard_dropped) counts the sources whose
// content the pass cut, not the ones the per-source cap shortened. Here the
// pass trims the second source; the first is only at its cap. A source whose
// whole text fits the room it is left renders uncut and is not counted.
//
// Falsifying implementation: counting every source whose content is longer
// than its room — the first source, 718 runes at a 233-rune room, counted
// too.
func TestSynthesisBudgetCountsOnlyTheSourceItShortened(t *testing.T) {
	if _, _, rep := oneCutRender(t, 218, 718, 5); rep.Truncated != 1 || rep.Dropped != 0 {
		t.Errorf("report: %d truncated, %d dropped; want 1 truncated (the trimmed source), 0 dropped", rep.Truncated, rep.Dropped)
	}
	// 220 runes at a cut of 218 measure 233; a trim of 5 leaves 228, which
	// holds the whole text.
	if got, _, rep := oneCutRender(t, 218, 220, 5); rep.Truncated != 0 || got != oneCutAlphabet(220) {
		t.Errorf("report: %d truncated for a source rendered whole (%q); want 0", rep.Truncated, oneCutTail(got))
	}
}
