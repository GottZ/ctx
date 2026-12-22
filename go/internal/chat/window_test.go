package chat

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"unicode/utf8"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/dispatch"
	"github.com/GottZ/ctx/internal/llm"
	"github.com/GottZ/ctx/internal/llmlog"
	"github.com/GottZ/ctx/internal/promptguard"
)

// Issue #745: the messages of a run are held to the window of the row that
// gets them. Before, the tool results a turn gathered were in no budget.

func toolCallMsg(id string) llm.ChatMsg {
	return llm.ChatMsg{Role: "assistant", ToolCalls: []llm.ToolCall{{ID: id, Type: "function",
		Function: llm.ToolCallFunction{Name: "ctx_get", Arguments: json.RawMessage(`{"id":"x"}`)}}}}
}

// randomTurn is a prompt as RunTurn builds it: the system prompt, a history
// of whole turns, the turn's user message at own, and the turn's calls and
// results.
func randomTurn(rng *rand.Rand) (msgs []llm.ChatMsg, own int) {
	text := func(n int) string { return strings.Repeat("ä", 1+rng.Intn(n)) }
	msgs = []llm.ChatMsg{{Role: "system", Content: text(200)}}
	step := func() {
		id := fmt.Sprint("c", len(msgs))
		call := toolCallMsg(id)
		if rng.Intn(3) == 0 {
			call.ProviderBlocks = []json.RawMessage{json.RawMessage(`{"type":"thinking","thinking":"` + strings.Repeat("t", rng.Intn(300)) + `"}`)}
		}
		msgs = append(msgs, call, llm.ChatMsg{Role: "tool", ToolCallID: id, Content: text(3000)})
	}
	for range rng.Intn(4) {
		msgs = append(msgs, llm.ChatMsg{Role: "user", Content: text(400)})
		for range rng.Intn(3) {
			step()
		}
		msgs = append(msgs, llm.ChatMsg{Role: "assistant", Content: text(400)})
	}
	own = len(msgs)
	msgs = append(msgs, llm.ChatMsg{Role: "user", Content: text(400)})
	for range rng.Intn(5) {
		step()
	}
	if rng.Intn(3) == 0 && len(msgs) > own+1 {
		msgs = append(msgs, llm.ChatMsg{Role: "user", Content: "answer now"})
	}
	return msgs, own
}

func promptRunes(msgs []llm.ChatMsg) int {
	n := 0
	for _, m := range msgs {
		n += messageRunes(m)
	}
	return n
}

// TestFitWindowKeepsWhatATurnNeeds, over random turns and budgets: messages
// that fit come back as they are; cut ones fit the budget and keep the system
// prompt, the turn's own message and every message behind it in order, each
// tool result beside the call it answers; a result is cut from its end with
// the marker; the history starts at a user message; and a result of the turn
// is touched only when no history is left. Messages that cannot fit come back
// as short as they get, the turn alone with every result at its marker, with
// the report saying so.
func TestFitWindowKeepsWhatATurnNeeds(t *testing.T) {
	rng := rand.New(rand.NewSource(745))
	whole, cut, over, turnCut := 0, 0, 0, 0
	for range 5000 {
		msgs, own := randomTurn(rng)
		before := append([]llm.ChatMsg(nil), msgs...)
		total := promptRunes(msgs)
		budget := 1 + rng.Intn(total*5/4)
		out, rep := fitWindow(msgs, own, budget)
		if !reflect.DeepEqual(msgs, before) {
			t.Fatal("the pass changed its input")
		}
		if total <= budget {
			whole++
			if !reflect.DeepEqual(out, msgs) || rep.Cut() || rep.Err != nil {
				t.Fatalf("%d runes against %d: changed, or reported cut (%+v)", total, budget, rep)
			}
			continue
		}
		if rep.Err != nil {
			over++
			if n := promptRunes(out); n <= budget || n != rep.Runes || len(out) != len(msgs)-own+1 || out[1].Content != msgs[own].Content {
				t.Fatalf("%d runes in %d messages against %d (report %+v); want the turn alone, over the budget", n, len(out), budget, rep)
			}
			for i, m := range out {
				if m.Role == "tool" && m.Content != cutMarker && m.Content != msgs[own-1+i].Content {
					t.Fatalf("a result of %d runes in messages that do not fit", utf8.RuneCountInString(m.Content))
				}
			}
			continue
		}
		cut++
		if n := promptRunes(out); n > budget || n != rep.Runes {
			t.Fatalf("%d runes against %d, the report counts %d", n, budget, rep.Runes)
		}
		left := len(msgs) - len(out)
		if !rep.Cut() || !reflect.DeepEqual(out[0], msgs[0]) || left > own-1 {
			t.Fatalf("report %+v, %d messages left out of a history of %d", rep, left, own-1)
		}
		if out[1].Role != "user" {
			t.Fatalf("the history starts with a %s message", out[1].Role)
		}
		touchedTurn := false
		for i := 1; i < len(out); i++ {
			was := msgs[i+left]
			if out[i].ProviderBlocks != nil || out[i].Role != was.Role || out[i].ToolCallID != was.ToolCallID || len(out[i].ToolCalls) != len(was.ToolCalls) {
				t.Fatalf("message %d: %+v, was %+v", i, out[i], was)
			}
			if out[i].Content == was.Content {
				continue
			}
			if was.Role != "tool" || !strings.HasSuffix(out[i].Content, cutMarker) || !strings.HasPrefix(was.Content, strings.TrimSuffix(out[i].Content, cutMarker)) {
				t.Fatalf("message %d (%s) changed other than by a cut of its end", i, was.Role)
			}
			touchedTurn = touchedTurn || i+left > own
		}
		if touchedTurn {
			turnCut++
			if left != own-1 {
				t.Fatalf("a result of the turn is cut while %d messages of history are kept", own-1-left)
			}
		}
	}
	if whole == 0 || cut == 0 || over == 0 || turnCut == 0 {
		t.Errorf("%d whole, %d cut (%d in the turn), %d over: a case is not reached", whole, cut, turnCut, over)
	}
}

// TestFitWindowCutsTheOldestResultFirst: the newest result of the turn is
// the last to be cut.
func TestFitWindowCutsTheOldestResultFirst(t *testing.T) {
	msgs := []llm.ChatMsg{{Role: "system", Content: "s"}, {Role: "user", Content: "u"},
		toolCallMsg("a"), {Role: "tool", ToolCallID: "a", Content: strings.Repeat("a", 1000)},
		toolCallMsg("b"), {Role: "tool", ToolCallID: "b", Content: strings.Repeat("b", 1000)}}
	out, rep := fitWindow(msgs, 1, promptRunes(msgs)-100)
	if rep.Truncated != 1 || !strings.HasSuffix(out[3].Content, cutMarker) || out[5].Content != msgs[5].Content {
		t.Errorf("report %+v, first result %d runes, second %d; want the first cut alone", rep,
			utf8.RuneCountInString(out[3].Content), utf8.RuneCountInString(out[5].Content))
	}
}

// TestFitWindowCutsTheHistorysResultsBeforeItDropsATurn: where cutting the
// tool results of the history makes the room, every message of it stays; past
// that the oldest turn goes, whole, and the newer one stays.
func TestFitWindowCutsTheHistorysResultsBeforeItDropsATurn(t *testing.T) {
	turn := func(id string) []llm.ChatMsg {
		return []llm.ChatMsg{{Role: "user", Content: "question " + id}, toolCallMsg(id),
			{Role: "tool", ToolCallID: id, Content: strings.Repeat(id, 1000)}, {Role: "assistant", Content: strings.Repeat("x", 300)}}
	}
	msgs := append([]llm.ChatMsg{{Role: "system", Content: "s"}}, append(turn("a"), turn("b")...)...)
	msgs = append(msgs, llm.ChatMsg{Role: "user", Content: "and now?"})
	own := len(msgs) - 1

	out, rep := fitWindow(msgs, own, promptRunes(msgs)-1500)
	if len(out) != len(msgs) || rep.Err != nil || !strings.HasSuffix(out[3].Content, cutMarker) || !strings.HasSuffix(out[7].Content, cutMarker) {
		t.Errorf("%d of %d messages (report %+v); want all of them, both results cut", len(out), len(msgs), rep)
	}
	out, rep = fitWindow(msgs, own, promptRunes(msgs)-2100)
	if len(out) != len(msgs)-4 || rep.Err != nil || out[1].Content != "question b" {
		t.Errorf("%d of %d messages, the first %q (report %+v); want the older turn left out alone", len(out), len(msgs), out[1].Content, rep)
	}
}

// windowServer answers one chat stream and keeps the messages it got; status
// other than 200 refuses.
func windowServer(t *testing.T, status int) (url string, got *[]llm.ChatMsg) {
	t.Helper()
	var msgs []llm.ChatMsg
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Messages []struct{ Role, Content string } `json:"messages"`
		}
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &body)
		msgs = nil
		for _, m := range body.Messages {
			msgs = append(msgs, llm.ChatMsg{Role: m.Role, Content: m.Content})
		}
		if status != http.StatusOK {
			w.WriteHeader(status)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"ok\"}}]}\n\n"+sseTail)
	}))
	t.Cleanup(srv.Close)
	return srv.URL, &msgs
}

// TestStreamFitsTheMessagesToEachRow: the row that holds the turn gets it
// whole; the smaller row behind it, asked after the first one failed, gets
// what its window holds beside the answer. The llmlog row of the cut run
// counts it. Base: both rows got the whole turn, the second one over its
// window.
func TestStreamFitsTheMessagesToEachRow(t *testing.T) {
	msgs := []llm.ChatMsg{{Role: "system", Content: "s"}, {Role: "user", Content: "what do the two blocks say?"},
		toolCallMsg("a"), {Role: "tool", ToolCallID: "a", Content: strings.Repeat("alpha ", 1500)},
		toolCallMsg("b"), {Role: "tool", ToolCallID: "b", Content: strings.Repeat("beta ", 1500)}}
	const window = 8192
	bigURL, big := windowServer(t, http.StatusServiceUnavailable)
	smallURL, small := windowServer(t, http.StatusOK)
	rowA, rowB := streamBackend("big", bigURL), streamBackend("small", smallURL)
	rowA.NumCtx, rowB.NumCtx = 393216, window

	var mu sync.Mutex
	var entries []llmlog.Entry
	orig := recordEntry
	recordEntry = func(_ *pgxpool.Pool, en llmlog.Entry) {
		mu.Lock()
		defer mu.Unlock()
		entries = append(entries, en)
	}
	t.Cleanup(func() { recordEntry = orig })
	e := streamEngine()
	d := dispatch.New(nil, dispatch.DefaultSettings())
	t.Cleanup(d.Close)
	so := e.runStream(context.Background(), []backends.Backend{rowA, rowB}, msgs, false, false, 0, 1, "s", "k",
		backends.SensInternal, interactiveStreamAdmission(t, d), newEventSink())
	if !so.served || so.backend.Name != "small" {
		t.Fatalf("served %v by %q (err %v), want the second row", so.served, so.backend.Name, so.err)
	}
	if n := promptRunes(*big); n != promptRunes(stripCalls(msgs)) {
		t.Errorf("the large row got %d runes of content, want the turn whole (%d)", n, promptRunes(stripCalls(msgs)))
	}
	limit := promptguard.RuneBudget(window - e.cfg.MaxTokens)
	if n := promptRunes(*small); n > limit || len(*small) != len(msgs) {
		t.Errorf("the small row got %d messages of %d runes, want %d within %d", len(*small), n, len(msgs), limit)
	}
	if got := (*small)[3].Content; !strings.HasSuffix(got, cutMarker) {
		t.Errorf("the older result is not cut (%d runes)", utf8.RuneCountInString(got))
	}
	if (*small)[5].Content != msgs[5].Content {
		t.Error("the newest result is cut although the older one made the room")
	}
	mu.Lock()
	defer mu.Unlock()
	if len(entries) != 2 || entries[0].Metadata["promptguard_dropped"] != nil || entries[1].Metadata["promptguard_dropped"] != 1 {
		t.Errorf("%d rows, want promptguard_dropped 1 on the cut run alone", len(entries))
	}
}

// TestStreamCutsATurnOnlyWhereNoRowBehindHoldsIt: a small row at the head of
// the chain keeps its place and gets a turn its budget does not hold whole
// while a healthy row behind it does: an engine that takes it answers on all
// of it (prose is shorter in tokens than the budget counts), one that refuses
// sends the walk on to the row that holds it. With no such row, or one that
// cools down or sits out, the small row answers on what it can hold. Cut
// whatever stood behind it, the small row answered on a part of the
// conversation and the large one was never asked.
func TestStreamCutsATurnOnlyWhereNoRowBehindHoldsIt(t *testing.T) {
	msgs := []llm.ChatMsg{{Role: "system", Content: "s"}, {Role: "user", Content: "what does the block say?"},
		toolCallMsg("a"), {Role: "tool", ToolCallID: "a", Content: strings.Repeat("alpha ", 3000)}}
	whole := promptRunes(stripCalls(msgs))
	for _, tc := range []struct {
		name  string
		small int // the small row's status
		equal bool
		route backends.RouteMark // the large row's
		want  string
		cut   bool // of what the small row got
	}{
		{"the small row's engine takes it", http.StatusOK, false, backends.RouteMark{}, "small", false},
		{"the small row's engine refuses it", http.StatusBadRequest, false, backends.RouteMark{}, "large", false},
		{"of equal priority, refused", http.StatusBadRequest, true, backends.RouteMark{}, "large", false},
		{"the large row cools down", http.StatusOK, false, backends.RouteMark{Cooled: true}, "small", true},
		{"the large row sits out", http.StatusOK, false, backends.RouteMark{SitsOut: true}, "small", true},
	} {
		smallURL, small := windowServer(t, tc.small)
		largeURL, large := windowServer(t, http.StatusOK)
		a, b := streamBackend("small", smallURL), streamBackend("large", largeURL)
		a.ID, b.ID, a.NumCtx, b.NumCtx, a.Priority, b.Priority, b.Route = "a", "b", 8192, 393216, 2, 1, tc.route
		if tc.equal {
			b.Priority = a.Priority
		}
		e := streamEngine()
		d := dispatch.New(nil, dispatch.DefaultSettings())
		so := e.runStream(context.Background(), []backends.Backend{a, b}, msgs, false, false, 0, 1, "s", "k",
			backends.SensInternal, interactiveStreamAdmission(t, d), newEventSink())
		d.Close()
		if !so.served || so.backend.Name != tc.want {
			t.Fatalf("%s: served %v by %q (err %v), want %s", tc.name, so.served, so.backend.Name, so.err, tc.want)
		}
		if n := promptRunes(*small); (n < whole) != tc.cut || n == 0 {
			t.Errorf("%s: the small row got %d of %d runes, want cut: %v", tc.name, n, whole, tc.cut)
		}
		if n := promptRunes(*large); tc.want == "large" && n != whole {
			t.Errorf("%s: the large row got %d of %d runes", tc.name, n, whole)
		}
	}
}

// stripCalls leaves the contents alone, as windowServer reads them.
func stripCalls(msgs []llm.ChatMsg) []llm.ChatMsg {
	out := make([]llm.ChatMsg, len(msgs))
	for i, m := range msgs {
		out[i] = llm.ChatMsg{Role: m.Role, Content: m.Content}
	}
	return out
}

// TestWindowBudgetCountsTheAnswerAndTheTools: the answer's bound and the tool
// definitions share the window with the messages; the answer reserves half of
// it at most; a row without a window counts with the operator's fallback, and
// without one has no budget.
func TestWindowBudgetCountsTheAnswerAndTheTools(t *testing.T) {
	e := streamEngine()
	row := func(w int, extra map[string]any) *backends.Backend {
		return &backends.Backend{NumCtx: w, Protocol: backends.ProtocolOpenAI, ExtraBody: extra}
	}
	defs, _ := json.Marshal(toolDefs)
	for _, tc := range []struct {
		name     string
		row      *backends.Backend
		fallback int
		tools    []llm.ToolDef
		want     int
	}{
		{"window less the answer", row(8192, nil), 0, nil, promptguard.RuneBudget(8192 - 2048)},
		{"less the tools", row(8192, nil), 0, toolDefs, promptguard.RuneBudget(8192-2048) - utf8.RuneCount(defs)},
		{"a cap the row pins", row(32768, map[string]any{"max_tokens": 8192}), 0, nil, promptguard.RuneBudget(32768 - 8192)},
		{"half the window at most", row(2048, nil), 0, nil, promptguard.RuneBudget(1024)},
		{"no window", row(0, nil), 0, nil, 0},
		{"no window, fallback", row(0, nil), 8192, nil, promptguard.RuneBudget(8192 - 2048)},
	} {
		e.cfg.WindowFallback = tc.fallback
		if got := e.windowBudget(tc.row, llm.Options{NumPredict: 2048}, tc.tools); got != tc.want {
			t.Errorf("%s: budget %d, want %d", tc.name, got, tc.want)
		}
	}
}
