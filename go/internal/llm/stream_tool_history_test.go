package llm

import (
	"encoding/json"
	"reflect"
	"testing"
)

func historyCall(id, name string) ToolCall {
	return ToolCall{ID: id, Type: "function", Function: ToolCallFunction{Name: name, Arguments: json.RawMessage(`{}`)}}
}

// TestStreamBodyAnswersEveryToolCall: OpenAI takes a history only when the
// tool messages right behind an assistant message answer each of its calls by
// id. The histories are those a session can hold: whole turns, and turns that
// were interrupted while their tools ran.
func TestStreamBodyAnswersEveryToolCall(t *testing.T) {
	user := func(text string) ChatMsg { return ChatMsg{Role: "user", Content: text} }
	calls := func(c ...ToolCall) ChatMsg { return ChatMsg{Role: "assistant", ToolCalls: c} }
	result := func(id, text string) ChatMsg { return ChatMsg{Role: "tool", Content: text, ToolCallID: id} }
	system := ChatMsg{Role: "system", Content: "s"}
	const none = orphanToolResult

	for _, tc := range []struct {
		name       string
		msgs, want []ChatMsg // want nil: as they are
	}{
		{"nothing to answer", []ChatMsg{system, user("q"), {Role: "assistant", Content: "a"}, user("q2")}, nil},
		{"every call answered", []ChatMsg{system, user("q"), calls(historyCall("A", "a"), historyCall("B", "b")),
			result("A", "ra"), result("B", "rb"), {Role: "assistant", Content: "a"}, user("q2")}, nil},
		{"answered in another order", []ChatMsg{user("q"), calls(historyCall("A", "a"), historyCall("B", "b")),
			result("B", "rb"), result("A", "ra"), user("q2")}, nil},
		{"interrupted before the first tool",
			[]ChatMsg{user("q"), calls(historyCall("A", "a")), user("q2")},
			[]ChatMsg{user("q"), calls(historyCall("A", "a")), result("A", none), user("q2")}},
		{"interrupted between two tools",
			[]ChatMsg{user("q"), calls(historyCall("A", "a"), historyCall("B", "b")), result("A", "ra"), user("q2")},
			[]ChatMsg{user("q"), calls(historyCall("A", "a"), historyCall("B", "b")), result("A", "ra"), result("B", none), user("q2")}},
		{"interrupted twice, the ids the same",
			[]ChatMsg{user("q"), calls(historyCall("A", "a")), user("q2"), calls(historyCall("A", "a")), user("q3")},
			[]ChatMsg{user("q"), calls(historyCall("A", "a")), result("A", none), user("q2"), calls(historyCall("A", "a")), result("A", none), user("q3")}},
		{"interrupted at the end",
			[]ChatMsg{user("q"), calls(historyCall("A", "a"))},
			[]ChatMsg{user("q"), calls(historyCall("A", "a")), result("A", none)}},
		{"calls without an id, answered",
			[]ChatMsg{user("q"), calls(historyCall("", "a"), historyCall("", "b")), result("", "ra"), result("", "rb"), user("q2")},
			[]ChatMsg{user("q"), calls(historyCall("ctxcall_1", "a"), historyCall("ctxcall_2", "b")), result("ctxcall_1", "ra"), result("ctxcall_2", "rb"), user("q2")}},
		{"calls without an id, interrupted between two tools, and answered later",
			[]ChatMsg{user("q"), calls(historyCall("", "a"), historyCall("", "b")), result("", "ra"), user("q2"), calls(historyCall("", "c")), result("", "rc"), user("q3")},
			[]ChatMsg{user("q"), calls(historyCall("ctxcall_1", "a"), historyCall("ctxcall_2", "b")), result("ctxcall_1", "ra"), result("ctxcall_2", none), user("q2"),
				calls(historyCall("ctxcall_3", "c")), result("ctxcall_3", "rc"), user("q3")}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			want := tc.want
			if want == nil {
				want = tc.msgs
			}
			before, err := json.Marshal(tc.msgs)
			if err != nil {
				t.Fatal(err)
			}
			body, err := buildStreamBody("m", tc.msgs, nil, Options{NumPredict: 8}, nil)
			if err != nil {
				t.Fatal(err)
			}
			var got struct {
				Messages []json.RawMessage `json:"messages"`
			}
			if err := json.Unmarshal(body, &got); err != nil {
				t.Fatal(err)
			}
			var wantMsgs []json.RawMessage
			for _, m := range want {
				raw, err := json.Marshal(m)
				if err != nil {
					t.Fatal(err)
				}
				wantMsgs = append(wantMsgs, raw)
			}
			if !reflect.DeepEqual(got.Messages, wantMsgs) {
				t.Errorf("messages\n got %s\nwant %s", got.Messages, wantMsgs)
			}
			// The next row of the chain gets the caller's messages, on
			// whichever wire: they stay as they were.
			if after, _ := json.Marshal(tc.msgs); string(after) != string(before) {
				t.Errorf("the caller's messages changed\n from %s\n   to %s", before, after)
			}
		})
	}
}
