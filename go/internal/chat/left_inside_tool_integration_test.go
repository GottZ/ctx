//go:build integration

package chat_test

// A turn whose client leaves while a tool runs stores the model's tool call
// and no result for it, and that call stays in the session's history for good.
// OpenAI and the servers that keep its rules refuse a history in which a tool
// call has no answer, so every later turn of such a session ended in an error.
//
//	go test -tags=integration ./internal/chat/ -run TestChatGoesOnAfterATurnLeftInsideATool -count=1 -v

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/GottZ/ctx/internal/auth"
	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/chat"
	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

// strictToolHistory is the rule of the OpenAI chat completions API on tool
// calls: the messages right behind an assistant message with tool_calls are
// tool messages that answer each of its ids. It returns the API's error text,
// "" for a history the API takes.
func strictToolHistory(body map[string]any) string {
	msgs, _ := body["messages"].([]any)
	for i, raw := range msgs {
		m, _ := raw.(map[string]any)
		calls, _ := m["tool_calls"].([]any)
		var open []string
		for _, c := range calls {
			id, _ := c.(map[string]any)["id"].(string)
			if id == "" {
				return "Missing required parameter: 'messages[].tool_calls[].id'."
			}
			open = append(open, id)
		}
		for _, next := range msgs[i+1:] {
			n, _ := next.(map[string]any)
			if n["role"] != "tool" {
				break
			}
			id, _ := n["tool_call_id"].(string)
			open = slices.DeleteFunc(open, func(o string) bool { return o == id })
		}
		if len(calls) > 0 && len(open) > 0 {
			return "An assistant message with 'tool_calls' must be followed by tool messages responding to each 'tool_call_id'. " +
				"The following tool_call_ids did not have response messages: " + strings.Join(open, ", ")
		}
	}
	return ""
}

// leavingSink is a client that is gone from the first event named at on: its
// connection takes no further event, and the request context ends with it.
type leavingSink struct {
	collector
	at    string
	leave context.CancelFunc
	gone  bool
}

func (s *leavingSink) Event(typ string, data any) error {
	if s.gone = s.gone || typ == s.at; s.gone {
		s.leave()
		return errors.New("write: broken pipe")
	}
	return s.collector.Event(typ, data)
}

func TestChatGoesOnAfterATurnLeftInsideATool(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()

	// The model: a tool call, then an answer per turn, from a backend that
	// refuses a history it would refuse at OpenAI.
	var mu sync.Mutex
	var refused []string
	answers := []string{
		sseToolCall("call_1", "ctx_query", `{"query":"dream backoff"}`),
		sseContent("The dream backoff is exponential."),
		sseContent("You are welcome."),
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("request body: %v", err)
		}
		if msg := strictToolHistory(body); msg != "" {
			refused = append(refused, msg)
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"message": msg, "type": "invalid_request_error"}})
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(answers[0]))
		answers = answers[1:]
	}))
	defer srv.Close()

	exec := chat.NewExecutor(pool, &fakeQuery{result: chat.QueryResult{Confidence: "confident"}}, 8000)
	eng := chat.NewEngine(pool, trustProvider{chain: []backends.Backend{fullTrustBackend("strict", srv.URL)}}, exec, chat.Config{}, testAdmitter(t))
	sess := newSession(t, pool, "private", []string{"private"})
	caller := &auth.AuthResult{ReadScopes: []string{"private"}}

	left, leave := context.WithCancel(ctx)
	defer leave()
	gone := &leavingSink{at: "tool_call", leave: leave}
	if err := eng.RunTurn(left, caller, sess, "what is the dream backoff?", backends.SensInternal, true, gone); err == nil {
		t.Fatal("the turn whose client left ended without an error")
	}
	msgs, err := store.ListMessages(ctx, pool, sess.ID, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 2 || len(msgs[1].ToolCalls) == 0 {
		t.Fatalf("stored %d messages, want the question and a tool call without its result", len(msgs))
	}

	for _, question := range []string{"and now?", "thanks"} {
		col := &collector{}
		if err := eng.RunTurn(ctx, caller, sess, question, backends.SensInternal, true, col); err != nil {
			t.Fatalf("%q: %v", question, err)
		}
		if done := col.last("done"); done == nil || done["finish_reason"] != "stop" {
			t.Errorf("%q: done = %v, error = %v, want an answer", question, done, col.last("error"))
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if len(refused) > 0 {
		t.Errorf("the backend refused %d requests: %s", len(refused), refused[0])
	}
}
