package chat

import (
	"context"
	"maps"
	"net/http"
	"testing"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/dispatch"
	"github.com/GottZ/ctx/internal/llm"
)

// runPinned runs one web-chat step over chain with budgetLeft of the turn's
// completion budget.
func runPinned(t *testing.T, budgetLeft int, chain ...backends.Backend) streamOutcome {
	t.Helper()
	d := dispatch.New(nil, dispatch.DefaultSettings())
	t.Cleanup(d.Close)
	return streamEngine().runStream(context.Background(), chain,
		[]llm.ChatMsg{{Role: "user", Content: "hi"}}, false, false, budgetLeft, 2, "sess", "key-s", backends.SensPublic,
		interactiveStreamAdmission(t, d), newEventSink())
}

// pin adds body fields to the row's extra_body, on a copy.
func pin(row backends.Backend, fields map[string]any) backends.Backend {
	row.ExtraBody = maps.Clone(row.ExtraBody)
	if row.ExtraBody == nil {
		row.ExtraBody = map[string]any{}
	}
	maps.Copy(row.ExtraBody, fields)
	return row
}

// answerStream is a plain answer of three tokens.
var answerStream = sseFrame(`{"role":"assistant","content":"answer"}`, "") + sseFrame(`{}`, "stop") + sseEnd(3)

// TestRunStreamPinnedCapStaysInTheBudget (issue #631): a row's extra_body is
// merged over the request the web chat built, so an output cap pinned there
// replaced the limit the turn's budget had left. What is left is the ceiling
// over it: 2048 of 2100 tokens spent in the thinking leave the rerun 52,
// whatever the row pins, under either name of the cap. A pin below it stays,
// and so does the row itself (the pool's snapshot).
func TestRunStreamPinnedCapStaysInTheBudget(t *testing.T) {
	for _, tc := range []struct {
		name  string
		pins  map[string]any
		first map[string]any // the step's caps, 2100 left
		rerun map[string]any // the rerun's, 52 left
	}{
		{"max_tokens above it", map[string]any{"max_tokens": float64(2048)},
			map[string]any{"max_tokens": float64(2048)}, map[string]any{"max_tokens": float64(52)}},
		{"a Go int, as a fixture's row holds it", map[string]any{"max_tokens": 2048},
			map[string]any{"max_tokens": float64(2048)}, map[string]any{"max_tokens": float64(52)}},
		{"max_tokens below it", map[string]any{"max_tokens": float64(40)},
			map[string]any{"max_tokens": float64(40)}, map[string]any{"max_tokens": float64(40)}},
		{"max_completion_tokens beside the limit", map[string]any{"max_completion_tokens": float64(2048)},
			map[string]any{"max_tokens": float64(2048), "max_completion_tokens": float64(2048)},
			map[string]any{"max_tokens": float64(52), "max_completion_tokens": float64(52)}},
		{"max_completion_tokens in place of it", map[string]any{"max_tokens": nil, "max_completion_tokens": float64(2048)},
			map[string]any{"max_tokens": nil, "max_completion_tokens": float64(2048)},
			map[string]any{"max_tokens": nil, "max_completion_tokens": float64(52)}},
		{"max_tokens taken out", map[string]any{"max_tokens": nil},
			map[string]any{"max_tokens": nil, "max_completion_tokens": float64(2100)},
			map[string]any{"max_tokens": nil, "max_completion_tokens": float64(52)}},
		{"minus one, llama.cpp's no limit", map[string]any{"max_tokens": float64(-1)},
			map[string]any{"max_tokens": float64(2100)}, map[string]any{"max_tokens": float64(52)}},
		{"no number", map[string]any{"max_tokens": "2048"},
			map[string]any{"max_tokens": float64(2100)}, map[string]any{"max_tokens": float64(52)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			script := &sseScript{streams: []string{cutInThinking, answerStream}}
			row := pin(thinkingRow(script.serve(t).URL, map[string]string{"web-chat": "low"}), tc.pins)
			stored := maps.Clone(row.ExtraBody)
			so := runPinned(t, 2100, row)
			if !so.served || len(script.bodies) != 2 {
				t.Fatalf("served %v err %v after %d requests, want the rerun's answer", so.served, so.err, len(script.bodies))
			}
			for i, want := range []map[string]any{tc.first, tc.rerun} {
				got := map[string]any{}
				for _, k := range []string{"max_tokens", "max_completion_tokens"} {
					if v, ok := script.bodies[i][k]; ok {
						got[k] = v
					}
				}
				if !maps.Equal(got, want) {
					t.Errorf("run %d sent the caps %v, want %v", i+1, got, want)
				}
			}
			for k, v := range tc.pins {
				if row.ExtraBody[k] != v || len(row.ExtraBody) != len(stored) {
					t.Errorf("the row's extra_body was written: %v, was %v", row.ExtraBody, stored)
				}
			}
		})
	}
}

// TestRunStreamPinnedCapAfterAFailover: the ceiling follows the turn to the
// next row, on the anthropic wire too — there with the thinking reserve the
// wire adds to every limit of the web chat (medium: 8192). A row without a pin
// keeps its own lower limit (limits.chat_max_tokens).
func TestRunStreamPinnedCapAfterAFailover(t *testing.T) {
	pinned := func(n float64) map[string]any { return map[string]any{"max_tokens": n} }
	noPin := map[string]any{"metadata": map[string]any{"user_id": "u"}}
	for _, tc := range []struct {
		protocol backends.Protocol
		extra    map[string]any
		rowLimit int
		want     float64
	}{
		{backends.ProtocolOpenAI, pinned(2048), 0, 52},
		{backends.ProtocolOpenAI, noPin, 40, 40},
		{backends.ProtocolOllama, pinned(2048), 0, 52}, // its web-chat stream runs over /v1/chat/completions too
		{backends.ProtocolAnthropic, pinned(20000), 0, 52 + 8192},
		{backends.ProtocolAnthropic, pinned(4000), 0, 4000},
		{backends.ProtocolAnthropic, noPin, 40, 40 + 8192},
	} {
		a := &sseScript{streams: []string{cutInThinking}, status: map[int]int{1: http.StatusServiceUnavailable}}
		b := &sseScript{streams: []string{answerStream}}
		rowA := thinkingRow(a.serve(t).URL, map[string]string{"web-chat": "low"})
		rowB := streamBackend("B", b.serve(t).URL)
		rowB.Protocol = tc.protocol
		if tc.rowLimit > 0 {
			rowB.Limits = map[string]any{"chat_max_tokens": tc.rowLimit}
		}
		so := runPinned(t, 2100, rowA, pin(rowB, tc.extra))
		if so.spent != 2048 || len(b.bodies) != 1 {
			t.Fatalf("%s: spent %d, %d requests at B, want 2048 and one", tc.protocol, so.spent, len(b.bodies))
		}
		if got := b.bodies[0]["max_tokens"]; got != tc.want {
			t.Errorf("%s: extra_body %v, row limit %d: sent max_tokens %v, want %v", tc.protocol, tc.extra, tc.rowLimit, got, tc.want)
		}
		if v, ok := b.bodies[0]["max_completion_tokens"]; ok {
			t.Errorf("%s: extra_body %v: sent max_completion_tokens %v, which the row does not state", tc.protocol, tc.extra, v)
		}
	}
}

// TestRunStreamPinnedCapOutsideASpentBudget: a call before anything of the
// turn's budget is spent, and the closing call (no budget), send a row's
// pinned cap as written; a later iteration of the turn is held to what the
// iterations before it left.
func TestRunStreamPinnedCapOutsideASpentBudget(t *testing.T) {
	full := Config{}.withDefaults().CompletionBudget
	above := float64(2 * full)
	for _, tc := range []struct {
		name       string
		budgetLeft int
		pinned     float64
		want       float64
	}{
		{"nothing spent", full, above, above},
		{"the closing call", 0, above, above},
		{"one token spent", full - 1, above, float64(full - 1)},
		{"52 left by the iterations before", 52, 2048, 52},
	} {
		script := &sseScript{streams: []string{answerStream}}
		so := runPinned(t, tc.budgetLeft, pin(streamBackend("A", script.serve(t).URL), map[string]any{"max_tokens": tc.pinned}))
		if !so.served || len(script.bodies) != 1 {
			t.Fatalf("%s: served %v err %v after %d requests", tc.name, so.served, so.err, len(script.bodies))
		}
		if got := script.bodies[0]["max_tokens"]; got != tc.want {
			t.Errorf("%s: a pin of %v went out as max_tokens %v, want %v", tc.name, tc.pinned, got, tc.want)
		}
	}
}
