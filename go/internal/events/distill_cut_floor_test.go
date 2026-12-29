package events

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/derived"
	"github.com/GottZ/ctx/internal/dispatch"
	"github.com/GottZ/ctx/internal/distillsource"
	"github.com/GottZ/ctx/internal/promptguard"
	"github.com/GottZ/ctx/internal/redact"
)

// Issue #733, points A and B: two rests of #729 in the distill prompt
// builder, from the review at its last head.

// dcRender is the production rendering of one chunk (block 1, chunk 1) with
// the test nonce, and markup what it adds around the text.
func dcRender() (render func(string) string, markup int) {
	attrs := []promptguard.Attr{{Name: "block", Value: "1"}, {Name: "chunk", Value: "1"}}
	render = func(p string) string { return promptguard.Wrap(dvNonce, distillWrapKind, p, attrs...) }
	return render, utf8.RuneCountInString(render(""))
}

// dcLongestCut is the cut by exhaustion: of every prefix of text that leaves
// at least one rune out, the longest whose rendering with the marker fits
// room, and false when its rendered text is below one quote. It assumes
// nothing about how the rendering grows.
func dcLongestCut(text string, room, markup int, render func(string) string) (string, bool) {
	r := []rune(text)
	best := -1
	for k := 0; k < len(r); k++ {
		if utf8.RuneCountInString(render(string(r[:k])+redact.Truncated)) <= room {
			best = k
		}
	}
	if best < 0 {
		return "", false
	}
	p := string(r[:best]) + redact.Truncated
	if utf8.RuneCountInString(render(p))-markup-utf8.RuneCountInString(redact.Truncated) < derived.MinQuoteRunes {
		return "", false
	}
	return p, true
}

// TestDistillCutKeepsTheLongestPrefixBesideTheMarker (#733 A): the review's
// example. 18 `<|` tokens (36 runes, 54 rendered) in a room of the markup
// plus 53. The longest cut that fits keeps 25 runes, 37 rendered, plus the
// 15-rune marker: 52. Before the fix the search ran over lengths that include
// the marker and stopped at the raw length, so it kept 20 runes (30 rendered,
// below the floor of 32) and the chunk was left out.
func TestDistillCutKeepsTheLongestPrefixBesideTheMarker(t *testing.T) {
	render, markup := dcRender()
	text := strings.Repeat("<|", 18)
	payload, wrapped, ok := distillCutToRoom(text, markup+53, markup, render)
	want := string([]rune(text)[:25]) + redact.Truncated
	if !ok || payload != want {
		t.Fatalf("cut = %q, %v; want %q, true", payload, ok, want)
	}
	if n := utf8.RuneCountInString(wrapped); n != markup+52 || wrapped != render(payload) {
		t.Errorf("the cut renders %d runes, want %d, and as render(payload)", n, markup+52)
	}
}

// TestDistillCutIsTheLongestThatFits (#733 A): over texts dense in each
// marker token, mixed, multi-byte and token-free, and over every room in
// which the whole text does not fit, distillCutToRoom returns the cut found by
// exhaustion. Falsifying implementations: a search bounded by the raw length
// in units that include the marker (the defect); a search that stops one
// prefix short; a floor on raw instead of rendered runes.
func TestDistillCutIsTheLongestThatFits(t *testing.T) {
	render, markup := dcRender()
	texts := map[string]string{
		"<| x18":            strings.Repeat("<|", 18),
		"<| x40":            strings.Repeat("<|", 40),
		"a<| x15":           strings.Repeat("a<|", 15),
		"ü<| x20":           strings.Repeat("ü<|", 20),
		"Human turns":       strings.Repeat("\n\nHuman: hi", 7),
		"Assistant turns":   strings.Repeat("\n\nAssistant: ok", 5),
		"opening delimiter": strings.Repeat("<"+promptguard.GuardTag, 4),
		"closing delimiter": strings.Repeat("</"+promptguard.GuardTag, 4),
		"prose":             dvItems(1, 90)[0].Text,
	}
	marker := utf8.RuneCountInString(redact.Truncated)
	for name, text := range texts {
		whole := utf8.RuneCountInString(render(text))
		// The caller cuts only a chunk whose whole rendering does not fit.
		for room := markup + marker + derived.MinQuoteRunes - 2; room < whole; room++ {
			want, wantOK := dcLongestCut(text, room, markup, render)
			got, wrapped, ok := distillCutToRoom(text, room, markup, render)
			if ok != wantOK || got != want {
				t.Errorf("%s, room markup+%d: cut %q, %v; the longest that fits is %q, %v",
					name, room-markup, got, ok, want, wantOK)
				continue
			}
			if ok && (wrapped != render(got) || utf8.RuneCountInString(wrapped) > room) {
				t.Errorf("%s, room markup+%d: rendering %d runes, not render(payload) within the room",
					name, room-markup, utf8.RuneCountInString(wrapped))
			}
		}
	}
}

// TestDistillDenseShortChunkIsCutNotDropped (#733 A) through the builder: two
// chunks, the second 18 `<|` tokens, the first sized so that the budget pass
// leaves the second a room of its markup plus 53. It is in the prompt with 25
// runes of text, counted truncated, not dropped.
func TestDistillDenseShortChunkIsCutNotDropped(t *testing.T) {
	const space = 53
	items := dvItems(2, 1000)
	items[1].Text = strings.Repeat("<|", 18)
	attrs := func(i int) []promptguard.Attr {
		return []promptguard.Attr{{Name: "block", Value: strconv.Itoa(i + 1)}, {Name: "chunk", Value: strconv.Itoa(items[i].Origin.ChunkIndex)}}
	}
	m0 := utf8.RuneCountInString(promptguard.Wrap(dvNonce, distillWrapKind, "", attrs(0)...))
	m1 := utf8.RuneCountInString(promptguard.Wrap(dvNonce, distillWrapKind, "", attrs(1)...))
	rule := utf8.RuneCountInString(distillSystemPrompt + promptguard.CanonicalRule())
	items[0].Text = dvItems(1, promptguard.BudgetDistill-space-rule-2*len("\n\n")-m0-m1)[0].Text
	system, user, shown, rep, err := distillBuildPromptWith(items, distillSystemPrompt, dvNonce, promptguard.BudgetDistill)
	if err != nil {
		t.Fatal(err)
	}
	if room := drChunkRooms(rep)[1]; room != m1+space {
		t.Fatalf("the second chunk got a room of %d, want %d — the fixture measures nothing", room, m1+space)
	}
	text, ok := shown.text[distillChunkKey{block: "2", chunk: items[1].Origin.ChunkIndex}]
	want, _ := promptguard.Neutralize(string([]rune(items[1].Text)[:25]) + redact.Truncated)
	if !ok || text != want || rep.Dropped != 0 || rep.Truncated != 1 {
		t.Errorf("the chunk is in the prompt %v as %q; want %q; report %d dropped, %d truncated, want 0, 1",
			ok, text, want, rep.Dropped, rep.Truncated)
	}
	drCheckRendered(t, "dense short chunk", items, system, user, shown, rep)
}

// dcRunOneCall drives one distill call over items against an engine that
// answers with no insight and returns what the arm logged.
func dcRunOneCall(t *testing.T, items []distillsource.Item) string {
	t.Helper()
	logs := &lockedBuf{}
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	defer slog.SetDefault(prev)

	e := newDVEngine(t, http.StatusOK, `{"insights":[]}`)
	bpool := backends.NewPool(nil, nil)
	bpool.SeedSnapshotForTest([]backends.Backend{dvRow("row", e.srv.URL, 100, nil)})
	d := dispatch.New(nil, dispatch.DefaultSettings())
	t.Cleanup(d.Close)
	s := &Scheduler{backendPool: bpool, distillBreak: &distillBreaker{}, dispatcher: d}
	res := &distillExtractResult{rejects: map[string]int{}, g3: map[string]int{}}
	tick := distillTick{opts: distillCallOpts{numPredict: 1536, timeout: 5 * time.Second, breakerFailures: 3, breakerCooldown: time.Minute}}
	s.distillOneCall(context.Background(), tick, items, promptguard.BudgetDistill, res, &distillRuneMeter{})
	if res.calls != 1 {
		t.Fatalf("calls = %d, want 1", res.calls)
	}
	return logs.String()
}

// TestDistillWholeChunkBelowTheFloorIsCountedApart (#733 B): a chunk the
// budget pass kept whole whose rendered text is shorter than one quote is
// left out of the prompt, as before. No budget made it go, so it is not
// counted dropped and the prompt is not reported cut to budget; it is counted
// on its own and logged with that count. A chunk whose raw text is below the
// floor but whose rendering reaches it stays in and is not counted.
func TestDistillWholeChunkBelowTheFloorIsCountedApart(t *testing.T) {
	for _, c := range []struct {
		name    string
		text    string
		leftOut bool
	}{
		{"20 runes of prose", dvItems(1, 20)[0].Text, true},
		{"31 runes of prose", dvItems(1, derived.MinQuoteRunes-1)[0].Text, true},
		{"11 tokens, 22 runes rendered as 33", strings.Repeat("<|", 11), false},
	} {
		items := dvItems(2, 1000)
		items[1].Text = c.text
		_, _, shown, rep, err := distillBuildPromptWith(items, distillSystemPrompt, dvNonce, promptguard.BudgetDistill)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if rep.Cut() || rep.Dropped != 0 || len(rep.DroppedRefs) != 0 {
			t.Errorf("%s: report %d dropped %v, %d truncated; the budget binds nowhere, want nothing cut",
				c.name, rep.Dropped, rep.DroppedRefs, rep.Truncated)
		}
		if _, ok := shown.text[distillChunkKey{block: "2", chunk: items[1].Origin.ChunkIndex}]; ok == c.leftOut {
			t.Errorf("%s: the chunk is in the prompt %v, want %v", c.name, ok, !c.leftOut)
		}

		logs := dcRunOneCall(t, items)
		line := "distiller left out chunks shorter than one quote"
		switch {
		case c.leftOut && !strings.Contains(logs, line+" (distill.min_row_runes lets them in)\" chunks=1 "):
			t.Errorf("%s: no log line %q with chunks=1; the arm logged:\n%s", c.name, line, logs)
		case !c.leftOut && strings.Contains(logs, line):
			t.Errorf("%s: the chunk is in the prompt and still logged as left out:\n%s", c.name, logs)
		}
		if strings.Contains(logs, "cut to budget") {
			t.Errorf("%s: the arm reports a cut to budget the budget did not make:\n%s", c.name, logs)
		}
	}
}

// TestDistillChunkBelowTheFloorTakesNoBudget (#733 B): a chunk shorter than
// one quote by itself is counted apart whether the budget binds or not, and
// it takes no room from the budget. Two chunks; the first sized so that the
// group is 5 runes over BudgetDistill with the 20-rune second chunk and fits
// without it. The second is counted below the floor, the first is shown whole,
// and nothing is reported cut. A chunk the budget shortened below one quote
// stays a budget drop, not one below the floor.
//
// Falsifying implementations: the floor decided after the budget pass, where
// Assemble evicts or shortens the short chunk and it counts dropped; a below
// floor count that also takes the budget's drops.
func TestDistillChunkBelowTheFloorTakesNoBudget(t *testing.T) {
	items := dvItems(2, 1000)
	items[1].Text = dvItems(1, 20)[0].Text
	attrs := func(i int) []promptguard.Attr {
		return []promptguard.Attr{{Name: "block", Value: strconv.Itoa(i + 1)}, {Name: "chunk", Value: strconv.Itoa(items[i].Origin.ChunkIndex)}}
	}
	m0 := utf8.RuneCountInString(promptguard.Wrap(dvNonce, distillWrapKind, "", attrs(0)...))
	m1 := utf8.RuneCountInString(promptguard.Wrap(dvNonce, distillWrapKind, "", attrs(1)...))
	rule := utf8.RuneCountInString(distillSystemPrompt + promptguard.CanonicalRule())
	items[0].Text = dvItems(1, promptguard.BudgetDistill+5-rule-2*len("\n\n")-m0-m1-20)[0].Text
	system, user, shown, rep, err := distillBuildPromptWith(items, distillSystemPrompt, dvNonce, promptguard.BudgetDistill)
	if err != nil {
		t.Fatal(err)
	}
	first := shown.text[distillChunkKey{block: "1", chunk: items[0].Origin.ChunkIndex}]
	_, second := shown.text[distillChunkKey{block: "2", chunk: items[1].Origin.ChunkIndex}]
	if rep.Cut() || shown.belowFloor != 1 || first != items[0].Text || second {
		t.Errorf("report %d dropped %v, %d truncated, %d below the floor, first chunk whole %v, second shown %v; want nothing cut, 1 below the floor, the first whole, the second left out",
			rep.Dropped, rep.DroppedRefs, rep.Truncated, shown.belowFloor, first == items[0].Text, second)
	}
	drCheckRendered(t, "group over the budget by its short chunk", items, system, user, shown, rep)
	// The variant's longer system prompt makes the budget bind on the first
	// chunk; the short one is still counted below the floor, not dropped.
	_, builds := distillVariantPrompts(items, dvNonce, user, shown.blockIDs, promptguard.BudgetDistill)
	if vb, ok := builds["source-language"]; !ok || vb.rep.Dropped != 0 || vb.shown.belowFloor != 1 {
		t.Errorf("variant (built %v): %d dropped %v, %d below the floor; want 0, 1",
			ok, vb.rep.Dropped, vb.rep.DroppedRefs, vb.shown.belowFloor)
	}

	// The budget leaves the second chunk (1 000 runes) a room of its markup
	// plus 20 (no quote's room at all) or plus 40 (no quote beside the
	// marker): both are budget drops.
	for _, space := range []int{20, 40} {
		items = dvItems(2, 1000)
		items[0].Text = dvItems(1, promptguard.BudgetDistill-space-rule-2*len("\n\n")-m0-m1)[0].Text
		_, _, shown, rep, err = distillBuildPromptWith(items, distillSystemPrompt, dvNonce, promptguard.BudgetDistill)
		if err != nil {
			t.Fatal(err)
		}
		if room := drChunkRooms(rep)[1]; room != m1+space {
			t.Fatalf("space %d: the second chunk got a room of %d, want %d — the fixture measures nothing", space, room, m1+space)
		}
		if rep.Dropped != 1 || shown.belowFloor != 0 {
			t.Errorf("space %d: a chunk the budget shortened below one quote: %d dropped, %d below the floor; want 1, 0",
				space, rep.Dropped, shown.belowFloor)
		}
	}
}

// TestDistillNoChunkLeftNamesWhatLeftThemOut (#733 B): a group whose every
// chunk is shorter than one quote builds no prompt, and the error says so
// instead of blaming the budget, which cut nothing.
func TestDistillNoChunkLeftNamesWhatLeftThemOut(t *testing.T) {
	items := dvItems(2, 20)
	_, _, _, rep, err := distillBuildPromptWith(items, distillSystemPrompt, dvNonce, promptguard.BudgetDistill)
	if err == nil {
		t.Fatal("a group of chunks shorter than one quote built a prompt")
	}
	want := fmt.Sprintf("0 dropped by the prompt budget, %d shorter than one quote", len(items))
	if !strings.Contains(err.Error(), want) || rep.Cut() {
		t.Errorf("error %q, report cut %v; want it to name %q and no cut", err, rep.Cut(), want)
	}
}
