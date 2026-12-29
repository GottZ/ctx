package events

import (
	"fmt"
	"strconv"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/GottZ/ctx/internal/distillsource"
	"github.com/GottZ/ctx/internal/promptguard"
	"github.com/GottZ/ctx/internal/redact"
)

// Issue #722, point 1: the budget pass of distillBuildPromptWith measured the
// raw chunk text, while Wrap renders it neutralised: one CGJ per marker token
// Neutralize breaks. A chunk carrying `<|` tokens rendered that many runes
// above its room, and the prompt above BudgetDistill.

// drChunkRooms are the rooms Assemble left the content parts, by item index.
func drChunkRooms(rep promptguard.Report) map[int]int {
	rooms := map[int]int{}
	for _, p := range rep.Parts {
		if p.Priority == promptguard.PriorityContent {
			i, _ := strconv.Atoi(p.Ref)
			rooms[i] = utf8.RuneCountInString(p.Payload)
		}
	}
	return rooms
}

// drCheckRendered holds a rendering to the budget: every shown chunk renders
// at most its room, and the prompt at most BudgetDistill. A cut chunk takes the
// longest cut that fits: one rune more of text adds one rune, two where it
// completes a marker token, so it leaves at most one rune of its room empty.
func drCheckRendered(t *testing.T, name string, items []distillsource.Item, system, user string, shown distillShown, rep promptguard.Report) {
	t.Helper()
	rooms := drChunkRooms(rep)
	for i, it := range items {
		text, ok := shown.text[distillChunkKey{block: strconv.Itoa(i + 1), chunk: it.Origin.ChunkIndex}]
		if !ok {
			continue
		}
		wrapped := utf8.RuneCountInString(promptguard.Wrap(dvNonce, distillWrapKind, text,
			promptguard.Attr{Name: "block", Value: strconv.Itoa(i + 1)},
			promptguard.Attr{Name: "chunk", Value: strconv.Itoa(it.Origin.ChunkIndex)}))
		room, ok := rooms[i]
		if !ok || wrapped > room {
			t.Errorf("%s: chunk %d renders %d runes into a room of %d", name, i, wrapped, room)
		}
		if strings.HasSuffix(text, redact.Truncated) && wrapped < room-1 {
			t.Errorf("%s: cut chunk %d renders %d runes into a room of %d, a longer cut fits", name, i, wrapped, room)
		}
	}
	if n := utf8.RuneCountInString(system) + utf8.RuneCountInString(user); n > promptguard.BudgetDistill {
		t.Errorf("%s: the rendered prompt has %d runes, %d over the budget of %d", name, n, n-promptguard.BudgetDistill, promptguard.BudgetDistill)
	}
}

// drWithTokens puts n `<|` tokens at the start of text, keeping its length.
func drWithTokens(text string, n int) string {
	return strings.Repeat("<|", n) + text[2*n:]
}

// drSpreadTokens puts n `<|` tokens evenly over text, keeping its length, so a
// cut also removes tokens.
func drSpreadTokens(text string, n int) string {
	b := []byte(text)
	step := len(b) / n
	for k := 0; k < n; k++ {
		b[k*step], b[k*step+1] = '<', '|'
	}
	return string(b)
}

// TestDistillBudgetChargesTheNeutralizedText: the stages the issue measured at
// the binding budget. Five chunks of 4 700 runes overflow BudgetDistill, so
// the budget pass cuts the last one; that chunk carries 5, 25, 235 or 1 175
// `<|` tokens, at its start (all kept by the cut) or spread over it (the cut
// removes some). Before the fix the prompt ended over the budget by the number
// of tokens left in the rendered chunk.
//
// Falsifying implementations: Assemble measuring the raw text (it.Text plus
// the markup) while Wrap renders it neutralised; a cut that steps down by the
// overshoot and so lands short of the longest cut that fits.
func TestDistillBudgetChargesTheNeutralizedText(t *testing.T) {
	for _, place := range []struct {
		name string
		put  func(string, int) string
	}{{"at the start", drWithTokens}, {"spread", drSpreadTokens}} {
		for _, tokens := range []int{5, 25, 235, 1175} {
			name := fmt.Sprintf("%d tokens %s", tokens, place.name)
			items := dvItems(5, 4700)
			items[4].Text = place.put(items[4].Text, tokens)
			system, user, shown, rep, err := distillBuildPromptWith(items, distillSystemPrompt, dvNonce, promptguard.BudgetDistill)
			if err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			if !rep.Cut() {
				t.Fatalf("%s: the budget pass cut nothing — the fixture measures nothing", name)
			}
			if _, ok := shown.text[distillChunkKey{block: "5", chunk: items[4].Origin.ChunkIndex}]; !ok {
				t.Fatalf("%s: the chunk with the tokens is not in the prompt — the fixture measures nothing", name)
			}
			drCheckRendered(t, name, items, system, user, shown, rep)
		}
	}
}

// TestDistillBudgetChargesTheNeutralizedTextOfAnUncutChunk: one chunk with 40
// `<|` tokens whose raw text fills BudgetDistill exactly, so the raw measure
// found nothing to cut. Before the fix the prompt rendered 40 runes over the
// budget without a cut.
func TestDistillBudgetChargesTheNeutralizedTextOfAnUncutChunk(t *testing.T) {
	it := dvItems(1, 100)[0]
	markup := utf8.RuneCountInString(promptguard.Wrap(dvNonce, distillWrapKind, "",
		promptguard.Attr{Name: "block", Value: "1"},
		promptguard.Attr{Name: "chunk", Value: strconv.Itoa(it.Origin.ChunkIndex)}))
	rule := utf8.RuneCountInString(distillSystemPrompt + promptguard.CanonicalRule())
	// The raw measure: the rule, one separator, the text and its markup.
	n := promptguard.BudgetDistill - rule - len("\n\n") - markup
	it.Text = drWithTokens(dvItems(1, n)[0].Text, 40)
	items := []distillsource.Item{it}
	system, user, shown, rep, err := distillBuildPromptWith(items, distillSystemPrompt, dvNonce, promptguard.BudgetDistill)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := shown.text[distillChunkKey{block: "1", chunk: it.Origin.ChunkIndex}]; !ok {
		t.Fatal("the chunk is not in the prompt")
	}
	drCheckRendered(t, "40 tokens, uncut by the raw measure", items, system, user, shown, rep)
}
