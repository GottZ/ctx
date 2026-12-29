//go:build integration

package chat

// A web chat whose client leaves while the turn ends. The answer is whole by
// then and paid for, and it is stored all the same: over the request's context,
// which ends with the client, it was in neither form, not even as the partial a
// canceled stream leaves behind.
//
//	go test -tags=integration ./internal/chat/ -run TestAnswerIsStoredWithoutItsClient -count=1 -v

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/auth"
	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/dispatch"
	"github.com/GottZ/ctx/internal/llmlog"
	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

// goneSink is a client whose connection takes no event from its nth usage
// event on (0: every one). net/http ends the request's context with the first
// write that fails, before the write returns.
type goneSink struct {
	*eventSink
	nth   int
	leave context.CancelFunc
	seen  int
	gone  bool
}

func (s *goneSink) Event(typ string, data any) error {
	if typ == "usage" {
		s.seen++
	}
	if s.gone = s.gone || (s.nth > 0 && s.seen == s.nth); s.gone {
		s.leave()
		return errors.New("write: broken pipe")
	}
	return s.eventSink.Event(typ, data)
}

func TestAnswerIsStoredWithoutItsClient(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	pool := testdb.SetupTestDB(t)
	const (
		toolCall = `data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"c1","type":"function","function":{"name":"no_such_tool","arguments":"{}"}}]},"finish_reason":null}]}` + "\n\n" +
			`data: {"choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}` + "\n\n" +
			`data: {"choices":[],"usage":{"prompt_tokens":9,"completion_tokens":4}}` + "\n\ndata: [DONE]\n\n"
		answer = "The whole answer."
	)
	for _, tc := range []struct {
		name    string
		model   []string // the streams of the turn's model calls
		maxIter int
		call    int  // the model call the client leaves behind
		noticed bool // the server sees it at once; false: the usage event is the first write that fails
		roles   []string
	}{
		{"the answer, seen at once", []string{sseDelta(answer) + sseTail}, 6, 1, true, []string{"user", "assistant"}},
		{"the answer, seen at the usage event", []string{sseDelta(answer) + sseTail}, 6, 1, false, []string{"user", "assistant"}},
		{"the closing call, seen at once", []string{toolCall, sseDelta(answer) + sseTail}, 1, 2, true, []string{"user", "assistant", "tool", "assistant"}},
		{"the closing call, seen at the usage event", []string{toolCall, sseDelta(answer) + sseTail}, 1, 2, false, []string{"user", "assistant", "tool", "assistant"}},
		// No answer: stored, the call would stay in the session without a result.
		{"a step that calls a tool, seen at once", []string{toolCall}, 6, 1, true, []string{"user"}},
		{"a step that calls a tool, seen at the usage event", []string{toolCall}, 6, 1, false, []string{"user"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, leave := context.WithCancel(context.Background())
			defer leave()
			streams := make(chan string, len(tc.model))
			for _, s := range tc.model {
				streams <- s
			}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = w.Write([]byte(<-streams))
			}))
			defer srv.Close()

			sink := &goneSink{eventSink: newEventSink(), leave: leave}
			if !tc.noticed {
				sink.nth = tc.call
			}
			// The row of a model call is written between the end of its stream
			// and the store of what it gave.
			calls, orig := 0, recordEntry
			recordEntry = func(*pgxpool.Pool, llmlog.Entry) {
				if calls++; tc.noticed && calls == tc.call {
					leave()
				}
			}
			defer func() { recordEntry = orig }()

			d := dispatch.New(nil, dispatch.DefaultSettings())
			defer d.Close()
			eng := NewEngine(pool, staticProvider{chain: []backends.Backend{streamBackend("model", srv.URL)}},
				NewExecutor(pool, nil, 8000), Config{MaxIterations: tc.maxIter}, d)
			sess, err := store.CreateSession(context.Background(), pool, "private", []string{"private"}, "", "")
			if err != nil {
				t.Fatal(err)
			}
			if err := eng.RunTurn(ctx, &auth.AuthResult{ReadScopes: []string{"private"}}, sess, "q", backends.SensInternal, true, sink); err == nil && !tc.noticed {
				t.Error("the turn whose client left ended without an error")
			}
			if ctx.Err() == nil {
				t.Fatal("the client never left")
			}

			msgs, err := store.ListMessages(context.Background(), pool, sess.ID, 0, 0)
			if err != nil {
				t.Fatal(err)
			}
			var roles []string
			for _, m := range msgs {
				roles = append(roles, m.Role)
			}
			if len(roles) != len(tc.roles) {
				t.Fatalf("stored %v, want %v", roles, tc.roles)
			}
			last := msgs[len(msgs)-1]
			if last.Role != "assistant" {
				return
			}
			if last.Content != answer || last.Metadata["canceled"] != nil || last.CompletionTokens == nil || *last.CompletionTokens != 6 {
				t.Errorf("stored answer %q, tokens %v, metadata %v; want the whole one with its usage", last.Content, last.CompletionTokens, last.Metadata)
			}
		})
	}
}

// TestAnswerStoreEndsOnceItsClientLeft: a store that waits, here for a lock on
// the messages, is given up answerGrace after the client left, so a turn nobody
// follows does not keep its connection, and the session its claim, behind a
// database that does not answer. While the client is there the store waits.
func TestAnswerStoreEndsOnceItsClientLeft(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	pool := testdb.SetupTestDB(t)
	grace, orig := answerGrace, recordEntry
	answerGrace = 200 * time.Millisecond
	t.Cleanup(func() { answerGrace, recordEntry = grace, orig })
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(sseDelta("answer") + sseTail))
	}))
	t.Cleanup(srv.Close)
	d := dispatch.New(nil, dispatch.DefaultSettings())
	t.Cleanup(d.Close)
	eng := NewEngine(pool, staticProvider{chain: []backends.Backend{streamBackend("model", srv.URL)}},
		NewExecutor(pool, nil, 8000), Config{}, d)

	for _, stays := range []bool{false, true} {
		t.Run(fmt.Sprintf("client there %v", stays), func(t *testing.T) {
			ctx, leave := context.WithCancel(context.Background())
			defer leave()
			sess, err := store.CreateSession(context.Background(), pool, "private", []string{"private"}, "", "")
			if err != nil {
				t.Fatal(err)
			}
			tx, err := pool.Begin(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			release := sync.OnceFunc(func() { _ = tx.Rollback(context.Background()) })
			defer release()
			// Between the end of the stream and the store: the insert waits,
			// the claim of the session does not.
			recordEntry = func(*pgxpool.Pool, llmlog.Entry) {
				if _, err := tx.Exec(context.Background(), `LOCK TABLE context_chat_messages IN SHARE MODE`); err != nil {
					t.Errorf("lock the messages: %v", err)
				}
				if !stays {
					leave()
				}
			}
			ended := make(chan error, 1)
			go func() {
				ended <- eng.RunTurn(ctx, &auth.AuthResult{ReadScopes: []string{"private"}}, sess, "q", backends.SensInternal, true, newEventSink())
			}()
			if stays {
				select {
				case err := <-ended:
					t.Fatalf("the store was given up with its client there: %v", err)
				case <-time.After(5 * answerGrace):
				}
				release()
				if err := <-ended; err != nil {
					t.Errorf("the turn whose store had to wait: %v", err)
				}
			} else {
				select {
				case err := <-ended: // with the lock still held
					if err == nil {
						t.Error("a turn whose answer was not stored ended without an error")
					}
				case <-time.After(15 * time.Second):
					t.Error("the store still waits 15 s after its client left")
					release()
					<-ended
				}
				release()
			}
			var answers int
			if err := pool.QueryRow(context.Background(), `SELECT count(*)::int FROM context_chat_messages WHERE session_id = $1 AND role = 'assistant'`, sess.ID).Scan(&answers); err != nil {
				t.Fatal(err)
			}
			if stored := answers == 1; stored != stays {
				t.Errorf("%d answers stored with the client there = %v", answers, stays)
			}
		})
	}
}
