package events

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/derived"
	"github.com/GottZ/ctx/internal/dispatch"
	"github.com/GottZ/ctx/internal/distillsource"
	"github.com/GottZ/ctx/internal/promptguard"
	"github.com/GottZ/ctx/internal/prompts"
	"github.com/GottZ/ctx/internal/redact"
)

const dvNonce = "0123456789abcdef"

// distillBuildPrompt is the body's rendering with a fresh nonce — what a call
// whose rows pick no variant sends (distillOneCall renders it through
// distillBuildPromptWith with the call's nonce).
func distillBuildPrompt(items []distillsource.Item) (system, user string, shown distillShown, rep promptguard.Report, err error) {
	return distillBuildPromptWith(items, distillSystemPrompt, promptguard.NewNonce(), promptguard.BudgetDistill)
}

// dvItems are n chunks of distinct blocks, each runes long: five of 4 700
// runes overflow BudgetDistill, so the budget pass binds.
func dvItems(n, runes int) []distillsource.Item {
	items := make([]distillsource.Item, 0, n)
	for i := 0; i < n; i++ {
		var b strings.Builder
		for w := 0; b.Len() < runes; w++ {
			fmt.Fprintf(&b, "chunk%d word%d deploy migration result ", i, w)
		}
		text := b.String()[:runes]
		items = append(items, dxItem(fmt.Sprintf("019f5b5f-e51c-7a94-a374-91c1044900%02d", i), i, text))
	}
	return items
}

// TestDistillVariantIsTheMeasuredText: rendered with any nonce, the system
// prompt a row picking source-language gets is the measured D1 text (its
// nonce placeholders filled), and over a batch the budget does not bind the
// variant shares the body's user prompt and shown map.
func TestDistillVariantIsTheMeasuredText(t *testing.T) {
	want, err := os.ReadFile("testdata/prompt-variants/distill-d1-sprache-typen.txt")
	if err != nil {
		t.Fatal(err)
	}
	items := []distillsource.Item{dxItem(dxUUID1, 1, dxChunk), dxItem(dxUUID2, 1, dxChunk2)}
	system, user, shown, _, err := distillBuildPromptWith(items, distillSystemPrompt, dvNonce, promptguard.BudgetDistill)
	if err != nil {
		t.Fatal(err)
	}
	v, builds := distillVariantPrompts(items, dvNonce, user, shown.blockIDs, promptguard.BudgetDistill)
	got := strings.ReplaceAll(v.Systems["source-language"], dvNonce, "<NONCE16>")
	if got != string(want) {
		t.Errorf("source-language is not the measured text:\n got %q\nwant %q", got, want)
	}
	if system == v.Systems["source-language"] {
		t.Error("the body's system prompt is the variant's")
	}
	if len(v.Users) != 0 {
		t.Errorf("an unbound budget gave the variant its own user prompt")
	}
	if len(v.BlockIDs) != 0 {
		t.Errorf("an unbound budget gave the variant its own block ids: %v", v.BlockIDs)
	}
	if fmt.Sprint(builds["source-language"].shown.text) != fmt.Sprint(shown.text) {
		t.Error("an unbound budget gave the variant another shown map")
	}
	for _, r := range prompts.Variants(promptDistill.ID) {
		if _, ok := v.Systems[r.Variant]; !ok {
			t.Errorf("registered variant %q has no rendering", r.Variant)
		}
	}
	// The body's rendering is today's, byte for byte.
	plain, plainUser, _, _, err := distillBuildPrompt(items)
	if err != nil {
		t.Fatal(err)
	}
	n := dvNonceOf.FindStringSubmatch(plainUser)[1]
	if strings.ReplaceAll(plain, n, dvNonce) != system || strings.ReplaceAll(plainUser, n, dvNonce) != user {
		t.Error("distillBuildPromptWith with the body is not distillBuildPrompt")
	}
}

// TestDistillVariantGetsItsOwnBudgetPass: where the budget binds, the
// variant's longer system prompt takes room from the chunks — its own user
// prompt and shown map, and every chunk it keeps is one the body keeps.
func TestDistillVariantGetsItsOwnBudgetPass(t *testing.T) {
	items := dvItems(5, 4700)
	_, user, shown, rep, err := distillBuildPromptWith(items, distillSystemPrompt, dvNonce, promptguard.BudgetDistill)
	if err != nil {
		t.Fatal(err)
	}
	if !rep.Cut() {
		t.Fatal("the budget did not bind — the fixture measures nothing")
	}
	v, builds := distillVariantPrompts(items, dvNonce, user, shown.blockIDs, promptguard.BudgetDistill)
	vu, ok := v.Users["source-language"]
	if !ok || len([]rune(vu)) >= len([]rune(user)) {
		t.Fatal("the variant did not get its own, shorter user prompt")
	}
	if !builds["source-language"].rep.Cut() {
		t.Error("the variant's own budget verdict does not say it cut")
	}
	vs := builds["source-language"].shown
	for key, text := range vs.text {
		full, ok := shown.text[key]
		if !ok || len([]rune(text)) > len([]rune(full)) {
			t.Errorf("chunk %+v: the variant shows more than the body", key)
		}
	}
	for _, id := range vs.blockIDs {
		if !slices.Contains(shown.blockIDs, id) {
			t.Errorf("the variant carries block %s the body does not name", id)
		}
	}
}

var dvNonceOf = regexp.MustCompile(`id=([0-9a-f]{16})`)

// dvEngine answers every chat call with answer and counts the calls per row.
type dvEngine struct {
	srv    *httptest.Server
	mu     sync.Mutex
	system []string
}

func newDVEngine(t *testing.T, status int, answer string) *dvEngine {
	t.Helper()
	e := &dvEngine{}
	e.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Messages []struct{ Content string } `json:"messages"`
		}
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &body)
		e.mu.Lock()
		if len(body.Messages) > 0 {
			e.system = append(e.system, body.Messages[0].Content)
		}
		e.mu.Unlock()
		if status != http.StatusOK {
			http.Error(w, "busy", status)
			return
		}
		out, _ := json.Marshal(map[string]any{
			"choices": []any{map[string]any{"message": map[string]any{"role": "assistant", "content": answer}, "finish_reason": "stop"}},
			"usage":   map[string]any{"prompt_tokens": 1, "completion_tokens": 1},
		})
		_, _ = w.Write(out)
	}))
	t.Cleanup(e.srv.Close)
	return e
}

func dvRow(name, host string, prio int, picks map[string]string) backends.Backend {
	return backends.Backend{
		ID: name, Name: name, Host: host, Protocol: backends.ProtocolOpenAI,
		Trust: backends.TrustFull, Locality: backends.LocalityLAN, Enabled: true, Priority: prio,
		Roles:    []string{backends.RoleDigest},
		ModelMap: map[string]backends.ModelSpec{"default": {Model: "m", Prompts: picks}},
	}
}

// TestDistillGateScreensWhatTheAnsweringRowWasShown: the gate reads the
// rendering the answering row got. A quote that stands in the body's cut of
// the last chunk but not in the variant's is verbatim for a body answer and
// no quote at all (G3) for a variant answer — so the switch to the variant's
// shown map is what keeps G3 honest.
func TestDistillGateScreensWhatTheAnsweringRowWasShown(t *testing.T) {
	items := dvItems(5, 4700)
	_, user, shown, _, err := distillBuildPromptWith(items, distillSystemPrompt, dvNonce, promptguard.BudgetDistill)
	if err != nil {
		t.Fatal(err)
	}
	_, builds := distillVariantPrompts(items, dvNonce, user, shown.blockIDs, promptguard.BudgetDistill)
	vs := builds["source-language"].shown
	// A 40-rune window of the last chunk the body shows and the variant cuts.
	var key distillChunkKey
	var quote string
	for k, full := range shown.text {
		cut := vs.text[k]
		r := []rune(full)
		for i := len(r) - 60; i > 0 && quote == ""; i-- {
			w := string(r[i : i+40])
			if !strings.Contains(w, "[") && strings.Contains(full, w) && !strings.Contains(cut, w) {
				key, quote = k, w
			}
		}
	}
	if quote == "" {
		t.Fatal("no window the body shows and the variant cuts — the fixture measures nothing")
	}
	answer, _ := json.Marshal(map[string]any{"insights": []any{map[string]any{
		"claim": quote, "quote": quote, "block": key.block, "chunk": key.chunk, "kind": "finding",
	}}})

	run := func(picks map[string]string) map[string]int {
		t.Helper()
		e := newDVEngine(t, http.StatusOK, string(answer))
		bpool := backends.NewPool(nil, nil)
		bpool.SeedSnapshotForTest([]backends.Backend{dvRow("row", e.srv.URL, 100, picks)})
		d := dispatch.New(nil, dispatch.DefaultSettings())
		t.Cleanup(d.Close)
		s := &Scheduler{backendPool: bpool, distillBreak: &distillBreaker{}, dispatcher: d}
		res := &distillExtractResult{rejects: map[string]int{}, g3: map[string]int{}}
		tick := distillTick{opts: distillCallOpts{numPredict: 1536, timeout: 5 * time.Second, breakerFailures: 3, breakerCooldown: time.Minute}}
		// The cut positions do not depend on the nonce (always 16 hex digits
		// in the markup), so the window found above holds for the call's own.
		s.distillOneCall(context.Background(), tick, items, promptguard.BudgetDistill, res, &distillRuneMeter{})
		if res.calls != 1 {
			t.Fatalf("calls = %d", res.calls)
		}
		return res.rejects
	}
	if body := run(nil); body["g3"] != 0 {
		t.Errorf("a body answer quoting the body's cut was refused at G3: %v", body)
	}
	if variant := run(map[string]string{promptDistill.ID: "source-language"}); variant["g3"] != 1 {
		t.Errorf("a variant answer quoting text its prompt never carried passed G3: %v", variant)
	}
}

// dvDroppingItems are five chunks over which the budget binds so that the
// variant's own pass (its longer system prompt) drops a whole block the
// body's pass keeps: four long chunks and a short last one, the long ones
// grown until the cut takes the last block entirely. dropped is that block.
// The cut positions do not depend on the nonce (always 16 hex digits).
func dvDroppingItems(t *testing.T) (items []distillsource.Item, dropped string) {
	t.Helper()
	for runes := 4500; runes <= 6500; runes += 5 {
		cand := dvItems(5, runes)
		var b strings.Builder
		for w := 0; b.Len() < 400; w++ {
			fmt.Fprintf(&b, "chunk4 word%d deploy migration result ", w)
		}
		cand[4] = dxItem(cand[4].Origin.BlockID, 4, b.String()[:400])
		_, user, shown, _, err := distillBuildPromptWith(cand, distillSystemPrompt, dvNonce, promptguard.BudgetDistill)
		if err != nil {
			continue
		}
		_, builds := distillVariantPrompts(cand, dvNonce, user, shown.blockIDs, promptguard.BudgetDistill)
		vb, ok := builds["source-language"]
		if !ok {
			continue
		}
		for _, id := range shown.blockIDs {
			if !slices.Contains(vb.shown.blockIDs, id) {
				return cand, id
			}
		}
	}
	t.Fatal("no batch over which the variant's pass drops a whole block — the fixture measures nothing")
	return nil, ""
}

// TestDistillVariantCarriesTheBlockIDsOfItsPass: a variant whose budget pass
// drops a whole block the body's keeps carries its own block ids — the row
// that is sent it names what its prompt carried, not the dropped block
// (llm walkBlockIDs reads them).
func TestDistillVariantCarriesTheBlockIDsOfItsPass(t *testing.T) {
	items, dropped := dvDroppingItems(t)
	_, user, shown, _, err := distillBuildPromptWith(items, distillSystemPrompt, dvNonce, promptguard.BudgetDistill)
	if err != nil {
		t.Fatal(err)
	}
	v, builds := distillVariantPrompts(items, dvNonce, user, shown.blockIDs, promptguard.BudgetDistill)
	ids, ok := v.BlockIDs["source-language"]
	if !ok || slices.Contains(ids, dropped) || !slices.Equal(ids, builds["source-language"].shown.blockIDs) {
		t.Errorf("variant block ids %v (set %v), want its pass's %v without %s", ids, ok, builds["source-language"].shown.blockIDs, dropped)
	}
	if !slices.Contains(shown.blockIDs, dropped) {
		t.Errorf("the body's ids %v lost %s", shown.blockIDs, dropped)
	}
}

// TestDistillCutChunkStaysInItsRoom: a chunk the budget pass shortened is
// rendered no longer than the room Assemble left it, truncation marker
// included, so the rendered prompt stays at or below BudgetDistill — for the
// body and for a variant with a longer system prompt (#633).
func TestDistillCutChunkStaysInItsRoom(t *testing.T) {
	items := dvItems(5, 4700)
	system, user, shown, rep, err := distillBuildPromptWith(items, distillSystemPrompt, dvNonce, promptguard.BudgetDistill)
	if err != nil {
		t.Fatal(err)
	}
	v, builds := distillVariantPrompts(items, dvNonce, user, shown.blockIDs, promptguard.BudgetDistill)
	vb, ok := builds["source-language"]
	if !ok || v.Users["source-language"] == "" {
		t.Fatal("the source-language variant has no rendering of its own")
	}
	for _, c := range []struct {
		name         string
		system, user string
		shown        distillShown
		rep          promptguard.Report
	}{
		{"body", system, user, shown, rep},
		{"source-language", v.Systems["source-language"], v.Users["source-language"], vb.shown, vb.rep},
	} {
		if !c.rep.Cut() || c.rep.Truncated == 0 {
			t.Fatalf("%s: the budget pass shortened no chunk — the fixture measures nothing", c.name)
		}
		cut := 0
		for i, it := range items {
			text, ok := c.shown.text[distillChunkKey{block: strconv.Itoa(i + 1), chunk: it.Origin.ChunkIndex}]
			if !ok || !strings.HasSuffix(text, redact.Truncated) {
				continue
			}
			cut++
			room := 0
			for _, p := range c.rep.Parts {
				if p.Priority == promptguard.PriorityContent && p.Ref == strconv.Itoa(i) {
					room = utf8.RuneCountInString(p.Payload)
				}
			}
			wrapped := utf8.RuneCountInString(promptguard.Wrap(dvNonce, distillWrapKind, text,
				promptguard.Attr{Name: "block", Value: strconv.Itoa(i + 1)},
				promptguard.Attr{Name: "chunk", Value: strconv.Itoa(it.Origin.ChunkIndex)}))
			if wrapped > room {
				t.Errorf("%s: cut chunk %d renders %d runes into a room of %d", c.name, i, wrapped, room)
			}
		}
		if cut == 0 {
			t.Fatalf("%s: no shown chunk carries the truncation marker", c.name)
		}
		if n := utf8.RuneCountInString(c.system) + utf8.RuneCountInString(c.user); n > promptguard.BudgetDistill {
			t.Errorf("%s: the rendered prompt has %d runes, budget %d", c.name, n, promptguard.BudgetDistill)
		}
	}

	// #722, point 2: a chunk that will be cut needs room for one admissible
	// quote BESIDE the marker. Two chunks; the budget pass leaves the second
	// a room of its markup plus `space` runes. For space 32 to 46 a cut chunk
	// would keep 17 to 31 runes of text, too short for any quote (G2), so it
	// is left out and counted dropped; from 47 on it is rendered with at least
	// one quote's text and counted truncated. A chunk of `space` runes that
	// fits whole stays in: its floor is one quote, without the marker.
	for space := derived.MinQuoteRunes; space <= derived.MinQuoteRunes+utf8.RuneCountInString(redact.Truncated); space++ {
		items := dvItems(2, 1000)
		attrs := func(i int) []promptguard.Attr {
			return []promptguard.Attr{{Name: "block", Value: strconv.Itoa(i + 1)}, {Name: "chunk", Value: strconv.Itoa(items[i].Origin.ChunkIndex)}}
		}
		m0 := utf8.RuneCountInString(promptguard.Wrap(dvNonce, distillWrapKind, "", attrs(0)...))
		m1 := utf8.RuneCountInString(promptguard.Wrap(dvNonce, distillWrapKind, "", attrs(1)...))
		rule := utf8.RuneCountInString(distillSystemPrompt + promptguard.CanonicalRule())
		// Assemble takes over = total - budget from the last part, leaving it
		// m1 + space: the first chunk's length sets that.
		items[0].Text = dvItems(1, promptguard.BudgetDistill-space-rule-2*len("\n\n")-m0-m1)[0].Text
		_, _, shown, rep, err := distillBuildPromptWith(items, distillSystemPrompt, dvNonce, promptguard.BudgetDistill)
		if err != nil {
			t.Fatalf("space %d: %v", space, err)
		}
		if room := drChunkRooms(rep)[1]; room != m1+space {
			t.Fatalf("space %d: the second chunk got a room of %d, want %d — the fixture measures nothing", space, room, m1+space)
		}
		text, ok := shown.text[distillChunkKey{block: "2", chunk: items[1].Origin.ChunkIndex}]
		kept := utf8.RuneCountInString(strings.TrimSuffix(text, redact.Truncated))
		switch {
		case space < derived.MinQuoteRunes+utf8.RuneCountInString(redact.Truncated) && (ok || rep.Dropped != 1 || rep.Truncated != 0):
			t.Errorf("space %d: the cut chunk is rendered %v with %d runes of text beside the marker, below one quote (%d); report %d dropped, %d truncated, want 1, 0",
				space, ok, kept, derived.MinQuoteRunes, rep.Dropped, rep.Truncated)
		case space == derived.MinQuoteRunes+utf8.RuneCountInString(redact.Truncated) && (!ok || kept != derived.MinQuoteRunes || rep.Dropped != 0 || rep.Truncated != 1):
			t.Errorf("space %d: the cut chunk is in the prompt %v with %d runes of text, want it with %d; report %d dropped, %d truncated, want 0, 1",
				space, ok, kept, derived.MinQuoteRunes, rep.Dropped, rep.Truncated)
		}

		whole := dvItems(1, space)
		_, _, shown, _, err = distillBuildPromptWith(whole, distillSystemPrompt, dvNonce, promptguard.BudgetDistill)
		if err != nil {
			t.Fatalf("space %d, whole: %v", space, err)
		}
		if got := shown.text[distillChunkKey{block: "1", chunk: whole[0].Origin.ChunkIndex}]; got != whole[0].Text {
			t.Errorf("space %d: a chunk of %d runes that fits whole is rendered as %q, want it whole", space, space, got)
		}
	}
}
