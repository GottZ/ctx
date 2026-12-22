package chat

import (
	"encoding/json"
	"math/rand"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/llm"
	"github.com/GottZ/ctx/internal/store"
)

// The web chat's call archive (#680 layer 2) without a database: the tool
// results it reads its blocks from, and the inputs that render a call's
// messages again.

// TestToolResultBlocksReadsEveryForm: the block ids of each form a tool
// result takes — the listing rows of ctx_query, ctx_search and ctx_recent,
// the block of ctx_get, the target of a staged update, none for a staged
// store and an error — in the database's text form whatever the spelling
// (#741 point 9), and false for any other form or an id that is no uuid.
func TestToolResultBlocksReadsEveryForm(t *testing.T) {
	const a, b = "019f0000-0000-7000-8000-0000000000aa", "019f0000-0000-7000-8000-0000000000bb"
	ok := []struct {
		name, content string
		want          []string
	}{
		{"query", mustJSON(map[string]any{"count": 2, "confidence": "high", "blocks": []map[string]any{{"id": a, "content": "x"}, {"id": b}}}), []string{a, b}},
		{"empty listing", `{"count":0,"blocks":[]}`, nil},
		{"get", mustJSON(map[string]any{"id": a, "content": "x", "scope": "s"}), []string{a}},
		{"staged update", mustJSON(map[string]any{"staged": StagedWrite{Op: "update", TargetID: b, Title: "t"}, "note": "n"}), []string{b}},
		{"staged update, the id as the model wrote it", mustJSON(map[string]any{"staged": StagedWrite{Op: "update", TargetID: strings.ToUpper(b), Title: "t"}, "note": "n"}), []string{b}},
		{"other spellings of an id", `{"blocks":[{"id":"{` + a + `}"},{"id":"urn:uuid:` + b + `"}]}`, []string{a, b}},
		{"staged store", mustJSON(map[string]any{"staged": StagedWrite{Op: "store", Title: "t"}, "note": "n"}), nil},
		{"error", errOutcome("block not found").Content, nil},
		{"encode fallback", `{"error":"failed to encode tool result"}`, nil},
	}
	for _, c := range ok {
		got, known := toolResultBlocks(c.content)
		if !known || !slices.Equal(got, c.want) {
			t.Errorf("%s: %v %v, want %v", c.name, got, known, c.want)
		}
	}
	for _, bad := range []string{"plain text", `{"count":1}`, `{"blocks":[{"id":"not-a-uuid"}]}`, `{"id":7}`, `{"blocks":{"id":"` + a + `"}}`, `[]`} {
		if got, known := toolResultBlocks(bad); known {
			t.Errorf("%q read as known (%v)", bad, got)
		}
	}
}

// totalChars is the characters of msgs' contents, as the old buildHistory
// counted them.
func totalChars(msgs []llm.ChatMsg) int {
	n := 0
	for _, m := range msgs {
		n += len(m.Content)
	}
	return n
}

// oldBuildHistory is the engine's buildHistory as it was before
// historyWindow took its place.
func oldBuildHistory(budget int, msgs []store.ChatMessage) []llm.ChatMsg {
	wire := make([]llm.ChatMsg, len(msgs))
	for i, m := range msgs {
		wire[i] = toWire(m)
	}
	if budget <= 0 || totalChars(wire) <= budget {
		return wire
	}
	for i := 0; i < len(wire)-1; i++ {
		if wire[i].Role == "tool" {
			if r := []rune(wire[i].Content); len(r) > 400 {
				wire[i].Content = string(r[:400]) + "…"
			}
		}
	}
	for len(wire) > 1 && totalChars(wire) > budget {
		wire = wire[1:]
	}
	for len(wire) > 1 && wire[0].Role != "user" {
		wire = wire[1:]
	}
	return wire
}

func randomHistory(rng *rand.Rand) []store.ChatMessage {
	roles := []string{"user", "assistant", "tool"}
	n := 1 + rng.Intn(14)
	msgs := make([]store.ChatMessage, n)
	for i := range msgs {
		m := store.ChatMessage{Role: roles[rng.Intn(len(roles))], Content: strings.Repeat("ä", rng.Intn(900))}
		if m.Role == "tool" {
			m.ToolCallID = "c"
		}
		if m.Role == "assistant" && rng.Intn(2) == 0 {
			m.ToolCalls = []byte(`[{"id":"c","type":"function","function":{"name":"ctx_get","arguments":"{\"id\":\"x\"}"}}]`)
		}
		msgs[i] = m
	}
	return msgs
}

// TestHistoryWindowRendersAgain: over random histories and budgets the
// window is the one the engine's buildHistory gave before, and the kept messages with
// the condensing flag render it again (renderHistory).
func TestHistoryWindowRendersAgain(t *testing.T) {
	rng := rand.New(rand.NewSource(680))
	condensed, dropped := 0, 0
	for range 2000 {
		h := randomHistory(rng)
		e := &Engine{cfg: Config{HistoryBudgetChars: []int{0, 300, 1200, 4000, 60000}[rng.Intn(5)]}}
		wire, from, cut := e.historyWindow(h)
		if !reflect.DeepEqual(wire, oldBuildHistory(e.cfg.HistoryBudgetChars, h)) {
			t.Fatalf("the window differs from the old buildHistory's (budget %d, %d messages)", e.cfg.HistoryBudgetChars, len(h))
		}
		if again := renderHistory(h[from:], cut); !reflect.DeepEqual(again, wire) {
			t.Fatalf("the kept messages do not render the window again (from %d, condensed %v)", from, cut)
		}
		if cut {
			condensed++
		}
		if from > 0 {
			dropped++
		}
	}
	if condensed == 0 || dropped == 0 {
		t.Fatalf("the cases never condensed (%d) or never dropped (%d)", condensed, dropped)
	}
}

// TestSystemPromptIsTheOneBefore: systemPromptFor renders byte for byte what
// the engine's system prompt rendered before it took the clock as an input
// (golden files rendered by the builder before the change, from the same
// clock: 2026-12-19 23:30 UTC).
func TestSystemPromptIsTheOneBefore(t *testing.T) {
	clock := time.Date(2026, 12, 19, 23, 30, 0, 0, time.UTC)
	for _, c := range []struct {
		name, tz string
		staged   bool
	}{{"berlin-readonly", "Europe/Berlin", false}, {"utc-staged", "UTC", true}, {"bad-zone", "Nowhere/Else", false}} {
		want, err := os.ReadFile(filepath.Join("testdata", "archive-golden", "system-"+c.name+".txt"))
		if err != nil {
			t.Fatal(err)
		}
		if got := systemPromptFor(clock, c.tz, c.staged); got != string(want) {
			t.Errorf("%s:\n got %q\nwant %q", c.name, got, want)
		}
	}
}

// TestRenderMessagesIsTheTurnsMessages: the inputs of a call — the turn's
// clock, zone and tool access, the history window, the messages the turn
// appended (a tool call in the object form the stream parser gives, an
// anthropic answer's blocks, a tool result) — render the messages the
// harness sent, field for field.
func TestRenderMessagesIsTheTurnsMessages(t *testing.T) {
	clock := time.Date(2026, 12, 19, 8, 0, 0, 0, time.UTC)
	e := &Engine{cfg: Config{HistoryBudgetChars: 1100, Timezone: "Europe/Berlin"}}
	call := func(id string) []byte {
		return []byte(`[{"id":"` + id + `","type":"function","function":{"name":"ctx_get","arguments":"{\"id\":\"x\"}"}}]`)
	}
	history := []store.ChatMessage{
		{Role: "user", Content: strings.Repeat("a", 900)},
		{Role: "assistant", ToolCalls: call("c0")},
		{Role: "tool", Content: `{"error":"` + strings.Repeat("t", 800) + `"}`, ToolCallID: "c0"},
		{Role: "assistant", Content: "earlier answer"},
		{Role: "user", Content: "q2"},
		{Role: "assistant", ToolCalls: call("c1")},
		{Role: "tool", Content: `{"error":"` + strings.Repeat("u", 800) + `"}`, ToolCallID: "c1"},
		{Role: "assistant", Content: "a2"},
		{Role: "user", Content: "the question"},
	}
	window, from, cut := e.historyWindow(history)
	msgs := append([]llm.ChatMsg{{Role: "system", Content: systemPromptFor(clock, e.cfg.Timezone, false)}}, window...)
	msgs = append(msgs,
		llm.ChatMsg{Role: "assistant", Content: "looking", ToolCalls: []llm.ToolCall{{ID: "c1", Type: "function",
			Function: llm.ToolCallFunction{Name: "ctx_get", Arguments: json.RawMessage(`{"id":"019f0000-0000-7000-8000-0000000000aa"}`)}}},
			ProviderBlocks: []json.RawMessage{json.RawMessage(`{"type":"thinking","thinking":"t","signature":"s"}`)}},
		llm.ChatMsg{Role: "tool", Content: `{"error":"block not found"}`, ToolCallID: "c1"},
		llm.ChatMsg{Role: "user", Content: "Tool budget exhausted — answer now directly from the material gathered so far."},
	)
	ta := &turnArchive{history: history, histWire: len(window), base: chatInputs{
		Clock: clock, Timezone: e.cfg.Timezone, HistoryBudgetChars: e.cfg.HistoryBudgetChars, Condensed: cut, Dropped: from,
	}}
	base := ta.prepare(t.Context(), msgs)
	if base == nil {
		t.Fatal("no call base")
	}
	var in chatInputs
	if err := json.Unmarshal(base.inputs, &in); err != nil {
		t.Fatal(err)
	}
	if !in.Condensed || in.Dropped == 0 || len(in.History) != 5 {
		t.Fatalf("the case should condense a kept tool result and drop: condensed %v dropped %d kept %d", in.Condensed, in.Dropped, len(in.History))
	}
	if got := renderMessages(in); !reflect.DeepEqual(got, msgs) {
		g, _ := json.Marshal(got)
		w, _ := json.Marshal(msgs)
		t.Errorf("rendered\n%s\nsent\n%s", g, w)
	}
}
