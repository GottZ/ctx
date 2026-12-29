//go:build integration

package chat_test

import (
	"context"
	"fmt"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/GottZ/ctx/internal/auth"
	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/chat"
	"github.com/GottZ/ctx/internal/testdb"
)

// TestQueryToolTakesTheLevelOfItsConversation (issue #750): the model writes
// ctx_query's question from the conversation it was sent, so the question has
// the level that model call was routed at: the request's, and from the call
// after a credentials block was read on credentials, in this turn and in every
// later one of the session. A question written beside the read of that block,
// in one answer, was written without it.
//
//	go test -tags=integration ./internal/chat/ -run TestQueryToolTakesTheLevelOfItsConversation -count=1 -v
func TestQueryToolTakesTheLevelOfItsConversation(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	secret := seedBlock(t, pool, "private", "Creds block", "the content", backends.SensCredentials)

	call := func(i int, name, args string) string {
		return fmt.Sprintf(`{"index":%d,"id":"c%d","type":"function","function":{"name":%q,"arguments":%s}}`, i, i, name, jstr(args))
	}
	question := `{"query":"dream backoff"}`
	three := strings.Join([]string{call(0, "ctx_query", question), call(1, "ctx_get", fmt.Sprintf(`{"id":%q}`, secret)), call(2, "ctx_query", question)}, ",")
	model := &fakeLLM{responses: []fakeResp{
		{sse: frame(`{"choices":[{"index":0,"delta":{"tool_calls":[`+three+`]},"finish_reason":null}]}`) +
			frame(`{"choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`) + "data: [DONE]\n\n"},
		{sse: sseToolCall("c4", "ctx_query", question)},
		{sse: sseContent("The backoff is exponential.")},
		{sse: sseToolCall("c5", "ctx_query", question)}, // the second turn
		{sse: sseContent("Still exponential.")},
	}}
	srv := httptest.NewServer(model.handler())
	defer srv.Close()

	query := &fakeQuery{result: chat.QueryResult{Confidence: "confident"}}
	eng := chat.NewEngine(pool, trustProvider{chain: []backends.Backend{fullTrustBackend("b", srv.URL)}},
		chat.NewExecutor(pool, query, 8000), chat.Config{}, testAdmitter(t))
	sess := newSession(t, pool, "private", []string{"private"})
	for _, text := range []string{"what is the backoff?", "and now?"} {
		col := &collector{}
		if err := eng.RunTurn(ctx, &auth.AuthResult{ReadScopes: []string{"private"}}, sess, text, backends.SensInternal, true, col); err != nil {
			t.Fatal(err)
		}
		if done := col.last("done"); done == nil || done["finish_reason"] != "stop" {
			t.Fatalf("%q: done = %v, error = %v", text, done, col.last("error"))
		}
	}
	want := []backends.Sensitivity{backends.SensInternal, backends.SensInternal, backends.SensCredentials, backends.SensCredentials}
	if !slices.Equal(query.gotLevels, want) {
		t.Errorf("levels of the questions = %v, want %v", query.gotLevels, want)
	}
}
