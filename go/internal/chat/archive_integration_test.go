//go:build integration

// The call archive of the web chat (#680 layer 2): every stream run of a
// turn is a call of the pipeline web-chat whose row names the session
// owner's scope and tenant, every block a tool result of the session shows
// with its scope, and inputs that render the messages on the wire again; a
// call that cannot name them writes no row.
//
//	go test -tags=integration ./internal/chat/ -run TestArchiveWebChat -count=1 -v
package chat_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/klauspost/compress/zstd"

	"github.com/GottZ/ctx/internal/auth"
	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/callarchive"
	"github.com/GottZ/ctx/internal/callarchive/record"
	"github.com/GottZ/ctx/internal/chat"
	"github.com/GottZ/ctx/internal/llmlog"
	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

// chatArch is a database, a tenant A that records (scopes wc-a1, wc-a2,
// wc-a3), a tenant B that does not (wc-b1), and an installed recorder.
type chatArch struct {
	pool *pgxpool.Pool
	rec  *record.Recorder
	pol  atomic.Pointer[record.Policy]
	a, b string
}

func newChatArch(t *testing.T) *chatArch {
	t.Helper()
	ctx := context.Background()
	f := &chatArch{pool: testdb.SetupTestDB(t)}
	tenant := func(slug string, scopes ...string) string {
		tn, err := store.CreateTenant(ctx, f.pool, slug, slug)
		if err != nil {
			t.Fatal(err)
		}
		for _, s := range scopes {
			if _, err := store.AssignTenantScope(ctx, f.pool, tn.ID, s, nil); err != nil {
				t.Fatal(err)
			}
		}
		return tn.ID
	}
	f.a = tenant("arch-wc-a", "wc-a1", "wc-a2", "wc-a3")
	f.b = tenant("arch-wc-b", "wc-b1")
	f.setPolicy(backends.SensCredentials)
	f.rec = record.New(record.Options{Pool: f.pool, Version: "test", Policy: func() record.Policy { return *f.pol.Load() }})
	record.Install(f.rec)
	// The switches ctxd installs (cmd/ctxd/callarchive.go).
	callarchive.SetEnabled(func() bool { return f.pol.Load().Record })
	callarchive.SetAdmits(func(pipeline, tenant, sensitivity string) bool {
		return f.pol.Load().Admits(pipeline, tenant, sensitivity)
	})
	t.Cleanup(func() {
		record.Install(nil)
		callarchive.SetEnabled(nil)
		callarchive.SetAdmits(nil)
	})
	return f
}

// setPolicy records web-chat for tenant A up to max.
func (f *chatArch) setPolicy(max backends.Sensitivity) {
	f.pol.Store(&record.Policy{Record: true, Tenants: map[string]bool{f.a: true}, Pipelines: map[string]bool{"web-chat": true},
		MaxSensitivity: string(max), MaxBytes: 1 << 30, PipelineShare: 1})
}

func (f *chatArch) settle(t *testing.T) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if err := f.rec.Settle(ctx); err != nil {
		t.Fatal(err)
	}
	if err := llmlog.Settle(ctx, f.pool); err != nil {
		t.Fatal(err)
	}
}

type chatRow struct {
	callID, wire, sensitivity string
	scopes, blockIDs          []string
	req, inputs               []byte
	complete                  bool
	status                    int
}

// rows are the archive rows of a session (their group), in call order.
func (f *chatArch) rows(t *testing.T, session string) []chatRow {
	t.Helper()
	rs, err := f.pool.Query(context.Background(), `SELECT call_id::text, wire, coalesce(sensitivity, ''), scopes,
	    coalesce(block_ids::text[], '{}'), request_z, inputs_z, response_complete, coalesce(status, 0)
	  FROM context_call_archive WHERE pipeline = 'web-chat' AND group_id = $1::uuid ORDER BY created_at, id`, session)
	if err != nil {
		t.Fatal(err)
	}
	defer rs.Close()
	dec, err := zstd.NewReader(nil)
	if err != nil {
		t.Fatal(err)
	}
	defer dec.Close()
	var out []chatRow
	for rs.Next() {
		var r chatRow
		var reqZ, inZ []byte
		if err := rs.Scan(&r.callID, &r.wire, &r.sensitivity, &r.scopes, &r.blockIDs, &reqZ, &inZ, &r.complete, &r.status); err != nil {
			t.Fatal(err)
		}
		if r.req, err = dec.DecodeAll(reqZ, nil); err != nil {
			t.Fatal(err)
		}
		if r.inputs, err = dec.DecodeAll(inZ, nil); err != nil {
			t.Fatal(err)
		}
		out = append(out, r)
	}
	if err := rs.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// llmlogCallIDs are metadata.call_id of the session's web-chat llmlog rows.
func (f *chatArch) llmlogCallIDs(t *testing.T, session string) []string {
	t.Helper()
	rs, err := f.pool.Query(context.Background(), `SELECT coalesce(metadata->>'call_id', '') FROM context_llm_log
	  WHERE pipeline = 'web-chat' AND metadata->>'session_id' = $1`, session)
	if err != nil {
		t.Fatal(err)
	}
	defer rs.Close()
	var out []string
	for rs.Next() {
		var id string
		if err := rs.Scan(&id); err != nil {
			t.Fatal(err)
		}
		out = append(out, id)
	}
	slices.Sort(out)
	return out
}

// engine is a chat engine over one fake backend that answers in turn.
func (f *chatArch) engine(t *testing.T, cfg chat.Config, answers ...string) (*chat.Engine, *fakeLLM) {
	t.Helper()
	llmSrv := &fakeLLM{}
	for _, a := range answers {
		llmSrv.responses = append(llmSrv.responses, fakeResp{sse: a})
	}
	srv := httptest.NewServer(llmSrv.handler())
	t.Cleanup(srv.Close)
	exec := chat.NewExecutor(f.pool, &fakeQuery{}, 8000)
	return chat.NewEngine(f.pool, trustProvider{chain: []backends.Backend{fullTrustBackend("wc", srv.URL)}}, exec, cfg, testAdmitter(t)), llmSrv
}

func runTurn(t *testing.T, eng *chat.Engine, sess *store.ChatSession, msg string) {
	t.Helper()
	col := &collector{}
	if err := eng.RunTurn(context.Background(), &auth.AuthResult{ReadScopes: sess.ReadScopes}, sess, msg, backends.SensInternal, true, col); err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	if done := col.last("done"); done == nil {
		t.Fatalf("the turn did not end with done: %v", col.events)
	}
}

// renderedIsWire checks that a row's inputs render the messages its request
// carried.
func renderedIsWire(t *testing.T, r chatRow) {
	t.Helper()
	var body struct {
		Messages json.RawMessage `json:"messages"`
	}
	if err := json.Unmarshal(r.req, &body); err != nil {
		t.Fatal(err)
	}
	rendered, err := chat.RenderArchivedMessagesForTest(r.inputs)
	if err != nil {
		t.Fatal(err)
	}
	again, err := json.Marshal(rendered)
	if err != nil {
		t.Fatal(err)
	}
	var want, got any
	if err := json.Unmarshal(body.Messages, &want); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(again, &got); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("the inputs do not render the messages on the wire:\n got %s\nwant %s", again, body.Messages)
	}
}

// TestArchiveWebChatTurns: two turns of a session whose owner's tenant
// records. Each stream run leaves one row of the session's group: its
// scopes are the owner's scope and the scopes of every block a tool result
// of the session shows — the history's and the turn's —, its blocks those
// blocks, its call id the one on the run's llmlog row, its inputs render the
// messages on the wire, and the stream is whole.
func TestArchiveWebChatTurns(t *testing.T) {
	f := newChatArch(t)
	a1 := seedBlock(t, f.pool, "wc-a1", "Backoff", "exponential backoff content", backends.SensInternal)
	a2 := seedBlock(t, f.pool, "wc-a2", "Retry", "the retry policy content", backends.SensInternal)
	eng, llmSrv := f.engine(t, chat.Config{},
		sseToolCall("c1", "ctx_get", `{"id":"`+a1+`"}`), sseContent("Backoff is exponential."),
		sseToolCall("c2", "ctx_get", `{"id":"`+a2+`"}`), sseContent("Retries follow the policy."))
	sess := newSession(t, f.pool, "wc-a1", []string{"wc-a1", "wc-a2"})
	runTurn(t, eng, sess, "what is the backoff?")
	runTurn(t, eng, sess, "and the retry?")
	if llmSrv.hitCount() != 4 {
		t.Fatalf("%d backend calls, want 4", llmSrv.hitCount())
	}
	f.settle(t)
	rows := f.rows(t, sess.ID)
	if len(rows) != 4 {
		t.Fatalf("%d rows, want 4 (two runs per turn)", len(rows))
	}
	want := []struct{ scopes, blocks []string }{
		{[]string{"wc-a1"}, nil},
		{[]string{"wc-a1"}, []string{a1}},
		{[]string{"wc-a1"}, []string{a1}},
		{[]string{"wc-a1", "wc-a2"}, callarchive.SortedSet(a1, a2)},
	}
	var ids []string
	for i, r := range rows {
		if r.wire != "openai-chat-stream" || r.status != 200 || !r.complete || r.sensitivity != string(backends.SensInternal) {
			t.Errorf("row %d: wire %q status %d complete %v sensitivity %q", i, r.wire, r.status, r.complete, r.sensitivity)
		}
		if !slices.Equal(r.scopes, want[i].scopes) || !slices.Equal(r.blockIDs, callarchive.SortedSet(want[i].blocks...)) {
			t.Errorf("row %d: scopes %v blocks %v, want %v %v", i, r.scopes, r.blockIDs, want[i].scopes, want[i].blocks)
		}
		renderedIsWire(t, r)
		ids = append(ids, r.callID)
	}
	slices.Sort(ids)
	if got := f.llmlogCallIDs(t, sess.ID); !slices.Equal(got, ids) {
		t.Errorf("llmlog call ids %v, archive call ids %v", got, ids)
	}
}

// TestArchiveWebChatWritesNoRowItCannotAnchor: a call whose row would name
// fewer blocks or scopes than its prompt shows, or that no recording tenant
// answers for, writes no row — while the backend was called each time.
func TestArchiveWebChatWritesNoRowItCannotAnchor(t *testing.T) {
	f := newChatArch(t)
	ctx := context.Background()
	t.Run("an owner of a tenant that does not record", func(t *testing.T) {
		eng, llmSrv := f.engine(t, chat.Config{}, sseContent("hello"))
		sess := newSession(t, f.pool, "wc-b1", []string{"wc-b1"})
		before := f.rec.Stats()
		runTurn(t, eng, sess, "hi")
		f.settle(t)
		if n := len(f.rows(t, sess.ID)); n != 0 || llmSrv.hitCount() != 1 {
			t.Errorf("%d rows, %d backend calls; want none and one", n, llmSrv.hitCount())
		}
		// The archive does not admit the tenant's calls: the call reads
		// nothing for a context and gets none (no row reaches the recorder's
		// tenant check).
		after := f.rec.Stats()
		if after.SkippedNoContext != before.SkippedNoContext+1 || after.SkippedTenant != before.SkippedTenant {
			t.Errorf("skipped_no_context %d → %d, skipped_tenant %d → %d; want the call without a context",
				before.SkippedNoContext, after.SkippedNoContext, before.SkippedTenant, after.SkippedTenant)
		}
	})
	t.Run("an owner scope without a tenant", func(t *testing.T) {
		eng, llmSrv := f.engine(t, chat.Config{}, sseContent("hello"))
		sess := newSession(t, f.pool, "wc-none", []string{"wc-none"})
		runTurn(t, eng, sess, "hi")
		f.settle(t)
		if n := len(f.rows(t, sess.ID)); n != 0 || llmSrv.hitCount() != 1 {
			t.Errorf("%d rows, %d backend calls; want none and one", n, llmSrv.hitCount())
		}
	})
	t.Run("a tool result that does not name its blocks", func(t *testing.T) {
		eng, llmSrv := f.engine(t, chat.Config{}, sseContent("hello"))
		sess := newSession(t, f.pool, "wc-a1", []string{"wc-a1"})
		if _, _, err := store.AppendMessage(ctx, f.pool, sess.ID, store.NewMessage{Role: "user", Content: "earlier", Sensitivity: backends.SensInternal}); err != nil {
			t.Fatal(err)
		}
		if _, _, err := store.AppendMessage(ctx, f.pool, sess.ID, store.NewMessage{Role: "tool", Content: "a result in no form the executor writes",
			ToolCallID: "x", ToolName: "ctx_get", Sensitivity: backends.SensInternal}); err != nil {
			t.Fatal(err)
		}
		runTurn(t, eng, sess, "hi")
		f.settle(t)
		if n := len(f.rows(t, sess.ID)); n != 0 || llmSrv.hitCount() != 1 {
			t.Errorf("%d rows, %d backend calls; want none and one", n, llmSrv.hitCount())
		}
	})
	t.Run("a block of the history that is gone", func(t *testing.T) {
		a3 := seedBlock(t, f.pool, "wc-a3", "Gone", "a block the purge takes", backends.SensInternal)
		eng, llmSrv := f.engine(t, chat.Config{},
			sseToolCall("c1", "ctx_get", `{"id":"`+a3+`"}`), sseContent("read it"), sseContent("again"))
		sess := newSession(t, f.pool, "wc-a1", []string{"wc-a1", "wc-a3"})
		runTurn(t, eng, sess, "read the block")
		f.settle(t)
		if rows := f.rows(t, sess.ID); len(rows) != 2 || !slices.Equal(rows[1].blockIDs, []string{a3}) {
			t.Fatalf("%d rows before the purge, want 2, the second naming the block", len(rows))
		}
		dry, err := store.PurgeScope(ctx, f.pool, store.PurgeQuery{Scope: "wc-a3", AllTenants: true})
		if err != nil {
			t.Fatal(err)
		}
		n := dry.Counted.Blocks
		if _, err := store.PurgeScope(ctx, f.pool, store.PurgeQuery{Scope: "wc-a3", AllTenants: true, ConfirmBlocks: &n}); err != nil {
			t.Fatal(err)
		}
		if rows := f.rows(t, sess.ID); len(rows) != 1 || len(rows[0].blockIDs) != 0 {
			t.Fatalf("%d rows after the purge, want the one that shows no block", len(rows))
		}
		before := f.rec.Stats()
		runTurn(t, eng, sess, "once more")
		f.settle(t)
		if n := len(f.rows(t, sess.ID)); n != 1 || llmSrv.hitCount() != 3 {
			t.Errorf("%d rows, %d backend calls; want the one row from before and three calls", n, llmSrv.hitCount())
		}
		// The call site knows the block is gone: the call gets no call
		// context, and the writer is not left to find it.
		after := f.rec.Stats()
		if after.SkippedNoContext != before.SkippedNoContext+1 || after.SkippedGone != before.SkippedGone {
			t.Errorf("skipped_no_context %d → %d, skipped_gone %d → %d; want one call without a context and none gone at the writer",
				before.SkippedNoContext, after.SkippedNoContext, before.SkippedGone, after.SkippedGone)
		}
	})
	t.Run("an archived block of the history is still a block", func(t *testing.T) {
		a2 := seedBlock(t, f.pool, "wc-a2", "Archived later", "a block the guard archives", backends.SensInternal)
		eng, _ := f.engine(t, chat.Config{},
			sseToolCall("c1", "ctx_get", `{"id":"`+a2+`"}`), sseContent("read it"), sseContent("again"))
		sess := newSession(t, f.pool, "wc-a1", []string{"wc-a1", "wc-a2"})
		runTurn(t, eng, sess, "read the block")
		if _, err := store.DeleteBlock(ctx, f.pool, a2, []string{"wc-a2"}); err != nil {
			t.Fatal(err)
		}
		runTurn(t, eng, sess, "once more")
		f.settle(t)
		rows := f.rows(t, sess.ID)
		if len(rows) != 3 || !slices.Equal(rows[2].blockIDs, []string{a2}) || !slices.Equal(rows[2].scopes, []string{"wc-a1", "wc-a2"}) {
			t.Errorf("%d rows; want 3, the last naming the archived block and its scope", len(rows))
		}
	})
}

// TestArchiveWebChatInputsRenderACondensedHistory: a session past its
// history budget — the older tool results cut, the oldest messages left
// out — keeps inputs that render exactly the messages on the wire, and they
// say what the window did.
func TestArchiveWebChatInputsRenderACondensedHistory(t *testing.T) {
	f := newChatArch(t)
	var answers []string
	var blocks []string
	for i := range 4 {
		id := seedBlock(t, f.pool, "wc-a1", "Long "+strings.Repeat("x", i+1), strings.Repeat("long content ", 120), backends.SensInternal)
		blocks = append(blocks, id)
		answers = append(answers, sseToolCall("c1", "ctx_get", `{"id":"`+id+`"}`), sseContent("noted"))
	}
	eng, _ := f.engine(t, chat.Config{HistoryBudgetChars: 3000}, answers...)
	sess := newSession(t, f.pool, "wc-a1", []string{"wc-a1"})
	for i := range 4 {
		runTurn(t, eng, sess, "turn "+strings.Repeat("y", 1000+i))
	}
	f.settle(t)
	rows := f.rows(t, sess.ID)
	if len(rows) != 8 {
		t.Fatalf("%d rows, want 8", len(rows))
	}
	for _, r := range rows {
		renderedIsWire(t, r)
	}
	var in struct {
		Condensed bool `json:"condensed"`
		Dropped   int  `json:"dropped"`
	}
	last := rows[len(rows)-1]
	if err := json.Unmarshal(last.inputs, &in); err != nil {
		t.Fatal(err)
	}
	if !in.Condensed || in.Dropped == 0 {
		t.Errorf("the last call's inputs say condensed %v, dropped %d — the budget should have done both", in.Condensed, in.Dropped)
	}
	if !slices.Equal(last.blockIDs, callarchive.SortedSet(blocks...)) {
		t.Errorf("the last call names %v, want every block a tool result of the session showed (%v)", last.blockIDs, blocks)
	}
}

// TestArchiveWebChatInputsRenderACallCutToTheWindow (#745): a turn whose
// tool results outgrow the row's window goes out cut, within the window; its
// inputs name the budget and render exactly the messages on the wire, and the
// row still names every block the turn's results showed. The stored messages
// stay whole. Base: the second and third call of the turn went out over the
// window.
func TestArchiveWebChatInputsRenderACallCutToTheWindow(t *testing.T) {
	const window = 8192
	f := newChatArch(t)
	var blocks, answers []string
	for i := range 2 {
		id := seedBlock(t, f.pool, "wc-a1", "Long "+strings.Repeat("x", i+1), strings.Repeat("long content ", 550), backends.SensInternal)
		blocks = append(blocks, id)
		answers = append(answers, sseToolCall("c1", "ctx_get", `{"id":"`+id+`"}`))
	}
	eng, _ := f.engine(t, chat.Config{WindowFallback: window}, append(answers, sseContent("both say the same"))...)
	sess := newSession(t, f.pool, "wc-a1", []string{"wc-a1"})
	runTurn(t, eng, sess, "what do the two blocks say?")
	f.settle(t)
	rows := f.rows(t, sess.ID)
	if len(rows) != 3 {
		t.Fatalf("%d rows, want 3", len(rows))
	}
	budgets := make([]int, len(rows))
	for i, r := range rows {
		renderedIsWire(t, r)
		var in struct {
			WindowBudget int `json:"window_budget"`
		}
		if err := json.Unmarshal(r.inputs, &in); err != nil {
			t.Fatal(err)
		}
		budgets[i] = in.WindowBudget
		var body struct {
			Messages []struct{ Content string } `json:"messages"`
		}
		if err := json.Unmarshal(r.req, &body); err != nil {
			t.Fatal(err)
		}
		runes := 0
		for _, m := range body.Messages {
			runes += len([]rune(m.Content))
		}
		if limit := (window - 2048) * 9 / 5; runes > limit {
			t.Errorf("call %d: %d runes of messages, the window holds %d beside the answer", i+1, runes, limit)
		}
	}
	if budgets[0] != 0 || budgets[2] == 0 {
		t.Errorf("window budgets in the inputs %v, want none on the first call and one on the last", budgets)
	}
	if last := rows[2]; !slices.Equal(last.blockIDs, callarchive.SortedSet(blocks...)) {
		t.Errorf("the last call names %v, want both blocks %v", last.blockIDs, blocks)
	}
	var shortest int
	if err := f.pool.QueryRow(context.Background(), `SELECT min(length(content)) FROM context_chat_messages WHERE session_id = $1::uuid AND role = 'tool'`, sess.ID).Scan(&shortest); err != nil {
		t.Fatal(err)
	}
	if shortest < 7000 {
		t.Errorf("a stored tool result has %d characters: the cut reached the session", shortest)
	}
}

// TestArchiveWebChatClosingCallKeepsTheTurn (#745): the closing call of a turn
// appends a user message of its own behind the question. On a small window the
// older turn goes, not the question and not the result the turn gathered.
func TestArchiveWebChatClosingCallKeepsTheTurn(t *testing.T) {
	f := newChatArch(t)
	id := seedBlock(t, f.pool, "wc-a1", "Long", strings.Repeat("long content ", 550), backends.SensInternal)
	eng, _ := f.engine(t, chat.Config{WindowFallback: 8600, MaxIterations: 1},
		sseContent("noted"), sseToolCall("c1", "ctx_get", `{"id":"`+id+`"}`), sseContent("it says so"))
	sess := newSession(t, f.pool, "wc-a1", []string{"wc-a1"})
	runTurn(t, eng, sess, "an older turn "+strings.Repeat("y", 6000))
	runTurn(t, eng, sess, "what does the block say?")
	f.settle(t)
	rows := f.rows(t, sess.ID)
	if len(rows) != 3 {
		t.Fatalf("%d rows, want 3", len(rows))
	}
	closing := rows[2]
	renderedIsWire(t, closing)
	wire := string(closing.req)
	if !strings.Contains(wire, "Tool budget exhausted") || strings.Contains(wire, "an older turn") {
		t.Errorf("premise: the closing call, without the older turn; it shows the older turn: %v", strings.Contains(wire, "an older turn"))
	}
	if !strings.Contains(wire, "what does the block say?") || !strings.Contains(wire, "long content") || strings.Contains(wire, "does not fit this model") {
		t.Errorf("the closing call lost the question or a part of the result the turn gathered")
	}
}

// TestArchiveWebChatNamesTheBlocksOfEveryReadTool: the results of ctx_query,
// ctx_search and ctx_recent, as the executor writes them, name their blocks
// to the archive: the closing run of a turn that called all three names
// every block they returned, with their scopes.
func TestArchiveWebChatNamesTheBlocksOfEveryReadTool(t *testing.T) {
	f := newChatArch(t)
	q1 := seedBlock(t, f.pool, "wc-a1", "Queried", "a block the query returns", backends.SensInternal)
	z1 := seedBlock(t, f.pool, "wc-a2", "Zebra notes", "zebra stripes", backends.SensInternal)
	z2 := seedBlock(t, f.pool, "wc-a2", "Other notes", "other content", backends.SensInternal)
	llmSrv := &fakeLLM{responses: []fakeResp{
		{sse: sseToolCall("c1", "ctx_query", `{"query":"queried"}`)},
		{sse: sseToolCall("c2", "ctx_search", `{"query":"zebra"}`)},
		{sse: sseToolCall("c3", "ctx_recent", `{"limit":10}`)},
		{sse: sseContent("all read")},
	}}
	srv := httptest.NewServer(llmSrv.handler())
	t.Cleanup(srv.Close)
	fq := &fakeQuery{result: chat.QueryResult{Confidence: "high", Blocks: []chat.QueryBlock{{ID: q1, Title: "Queried", Category: "test", Score: 0.9, Content: "a block the query returns"}}}}
	eng := chat.NewEngine(f.pool, trustProvider{chain: []backends.Backend{fullTrustBackend("wc", srv.URL)}}, chat.NewExecutor(f.pool, fq, 8000), chat.Config{}, testAdmitter(t))
	sess := newSession(t, f.pool, "wc-a1", []string{"wc-a1", "wc-a2"})
	runTurn(t, eng, sess, "read everything")
	f.settle(t)
	rows := f.rows(t, sess.ID)
	if len(rows) != 4 {
		t.Fatalf("%d rows, want 4", len(rows))
	}
	last := rows[3]
	if want := callarchive.SortedSet(q1, z1, z2); !slices.Equal(last.blockIDs, want) || !slices.Equal(last.scopes, []string{"wc-a1", "wc-a2"}) {
		t.Errorf("the closing run names %v over %v, want %v over [wc-a1 wc-a2]", last.blockIDs, last.scopes, want)
	}
	if !slices.Contains(rows[2].blockIDs, z1) {
		t.Errorf("the run after ctx_search names %v, want the zebra block among them", rows[2].blockIDs)
	}
	for _, r := range rows {
		renderedIsWire(t, r)
	}
}

// updateStage stages an update without storing it; its card names the target
// as the chat's stage runner does (handler.chatStageRunner): resolved by
// store.ResolveBlockID, which returns a full id as the model wrote it.
type updateStage struct {
	pool  *pgxpool.Pool
	scope string
}

func (s updateStage) StageWrite(context.Context, chat.StageLevel, string, string, string, []string, map[string]any) (*chat.StagedWrite, string, error) {
	return nil, "not part of this test", nil
}

func (s updateStage) StageUpdate(ctx context.Context, _ chat.StageLevel, id string, _, title, _ *string, _ []string, _ map[string]any) (*chat.StagedWrite, string, error) {
	resolved, _, err := store.ResolveBlockID(ctx, s.pool, id, []string{s.scope}, nil)
	if err != nil {
		return nil, "", err
	}
	return &chat.StagedWrite{Op: "update", Scope: s.scope, Title: *title, TargetID: resolved, TargetSensitivity: string(backends.SensInternal)}, "", nil
}

// TestArchiveWebChatStagedUpdateInAnotherSpelling is #741 point 9: a model
// that writes the id of a staged ctx_update in upper case costs neither the
// turn's next call nor the session's later ones their rows. The rows name
// the block and its scope.
func TestArchiveWebChatStagedUpdateInAnotherSpelling(t *testing.T) {
	f := newChatArch(t)
	id := seedBlock(t, f.pool, "wc-a2", "Card", "the block the card changes", backends.SensInternal)
	llmSrv := &fakeLLM{responses: []fakeResp{
		{sse: sseToolCall("c1", "ctx_update", `{"id":"`+strings.ToUpper(id)+`","title":"New title"}`)},
		{sse: sseContent("staged")},
		{sse: sseContent("you are welcome")},
	}}
	srv := httptest.NewServer(llmSrv.handler())
	t.Cleanup(srv.Close)
	exec := chat.NewExecutor(f.pool, &fakeQuery{}, 8000).WithStage(updateStage{pool: f.pool, scope: "wc-a2"})
	eng := chat.NewEngine(f.pool, trustProvider{chain: []backends.Backend{fullTrustBackend("wc", srv.URL)}}, exec, chat.Config{}, testAdmitter(t))
	sess := newSession(t, f.pool, "wc-a1", []string{"wc-a1", "wc-a2"})
	runTurn(t, eng, sess, "rename the card")
	runTurn(t, eng, sess, "thanks")
	f.settle(t)
	rows := f.rows(t, sess.ID)
	if len(rows) != 3 || llmSrv.hitCount() != 3 {
		t.Fatalf("%d rows of %d backend calls, want a row for each of three", len(rows), llmSrv.hitCount())
	}
	for i, r := range rows[1:] {
		if !slices.Equal(r.blockIDs, []string{id}) || !slices.Equal(r.scopes, []string{"wc-a1", "wc-a2"}) {
			t.Errorf("row %d after the staged update names %v over %v, want [%s] over [wc-a1 wc-a2]", i+1, r.blockIDs, r.scopes, id)
		}
	}
}

// TestArchiveWebChatGetInAnotherSpelling: a model that writes the id of a
// ctx_get in upper case gets the block at the block's own level. The level
// was looked up by the id as the model wrote it, found none and read as
// credentials: the session stayed there, and an archive that records up to
// personal lost every row of it from the next call on.
func TestArchiveWebChatGetInAnotherSpelling(t *testing.T) {
	f := newChatArch(t)
	f.setPolicy(backends.SensPersonal)
	id := seedBlock(t, f.pool, "wc-a2", "Card", "the block the model reads", backends.SensInternal)
	llmSrv := &fakeLLM{responses: []fakeResp{
		{sse: sseToolCall("c1", "ctx_get", `{"id":"`+strings.ToUpper(id)+`"}`)},
		{sse: sseContent("read it")},
		{sse: sseContent("you are welcome")},
	}}
	srv := httptest.NewServer(llmSrv.handler())
	t.Cleanup(srv.Close)
	eng := chat.NewEngine(f.pool, trustProvider{chain: []backends.Backend{fullTrustBackend("wc", srv.URL)}},
		chat.NewExecutor(f.pool, &fakeQuery{}, 8000), chat.Config{}, testAdmitter(t))
	sess := newSession(t, f.pool, "wc-a1", []string{"wc-a1", "wc-a2"})
	runTurn(t, eng, sess, "read the card")
	runTurn(t, eng, sess, "thanks")
	f.settle(t)
	rows := f.rows(t, sess.ID)
	if len(rows) != 3 || llmSrv.hitCount() != 3 {
		t.Fatalf("%d rows of %d backend calls, want a row for each of three (stats %+v)", len(rows), llmSrv.hitCount(), f.rec.Stats())
	}
	for i, r := range rows {
		if r.sensitivity != string(backends.SensInternal) {
			t.Errorf("row %d is at %q, want the block's internal", i, r.sensitivity)
		}
	}
	for i, r := range rows[1:] {
		if !slices.Equal(r.blockIDs, []string{id}) {
			t.Errorf("row %d names %v, want the block it shows", i+1, r.blockIDs)
		}
	}
}

// TestArchiveWebChatFailoverRuns: a run that fails over before its first
// byte is two calls of the session: the first row's attempt is the failed
// backend's place in the walk with its status and the error body the reader
// read, the second the next row's, each with its own call id on its own
// llmlog row.
func TestArchiveWebChatFailoverRuns(t *testing.T) {
	f := newChatArch(t)
	down := &fakeLLM{responses: []fakeResp{{status: http.StatusServiceUnavailable}}}
	up := &fakeLLM{responses: []fakeResp{{sse: sseContent("served by the second backend")}}}
	srvA := httptest.NewServer(down.handler())
	t.Cleanup(srvA.Close)
	srvB := httptest.NewServer(up.handler())
	t.Cleanup(srvB.Close)
	eng := chat.NewEngine(f.pool, trustProvider{chain: []backends.Backend{fullTrustBackend("down", srvA.URL), fullTrustBackend("up", srvB.URL)}},
		chat.NewExecutor(f.pool, &fakeQuery{}, 8000), chat.Config{}, testAdmitter(t))
	sess := newSession(t, f.pool, "wc-a1", []string{"wc-a1"})
	runTurn(t, eng, sess, "hi")
	f.settle(t)
	rs, err := f.pool.Query(context.Background(), `SELECT call_id::text, attempt, coalesce(backend_name, ''), coalesce(status, 0), response_complete
	  FROM context_call_archive WHERE group_id = $1::uuid ORDER BY created_at, id`, sess.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer rs.Close()
	type run struct {
		callID, backend string
		attempt, status int
		complete        bool
	}
	var runs []run
	for rs.Next() {
		var r run
		if err := rs.Scan(&r.callID, &r.attempt, &r.backend, &r.status, &r.complete); err != nil {
			t.Fatal(err)
		}
		runs = append(runs, r)
	}
	if len(runs) != 2 {
		t.Fatalf("%d rows, want 2", len(runs))
	}
	if runs[0].attempt != 0 || runs[0].backend != "down" || runs[0].status != http.StatusServiceUnavailable || !runs[0].complete {
		t.Errorf("first row %+v, want attempt 0 on down with 503 and its short error body whole", runs[0])
	}
	if runs[1].attempt != 1 || runs[1].backend != "up" || runs[1].status != http.StatusOK || !runs[1].complete {
		t.Errorf("second row %+v, want attempt 1 on up with 200, whole", runs[1])
	}
	ids := []string{runs[0].callID, runs[1].callID}
	slices.Sort(ids)
	if runs[0].callID == runs[1].callID || !slices.Equal(f.llmlogCallIDs(t, sess.ID), ids) {
		t.Errorf("call ids %v, llmlog %v: want one per run, each on its llmlog row", ids, f.llmlogCallIDs(t, sess.ID))
	}
}

// TestArchiveWebChatSensitivity: a run's row has the sensitivity its turn's
// chain resolved at — the request's and the session's high-water mark, which
// a tool result raises — and archive.max_sensitivity holds: under a ceiling
// of personal the runs before a credentials block's tool result write rows
// (internal, then personal after a personal block's), the run after it none.
func TestArchiveWebChatSensitivity(t *testing.T) {
	f := newChatArch(t)
	f.setPolicy(backends.SensPersonal)
	p1 := seedBlock(t, f.pool, "wc-a1", "Personal", "a personal block", backends.SensPersonal)
	c1 := seedBlock(t, f.pool, "wc-a1", "Credentials", "a block with access data", backends.SensCredentials)
	eng, llmSrv := f.engine(t, chat.Config{},
		sseToolCall("c1", "ctx_get", `{"id":"`+p1+`"}`), sseContent("noted"),
		sseToolCall("c2", "ctx_get", `{"id":"`+c1+`"}`), sseContent("noted too"))
	sess := newSession(t, f.pool, "wc-a1", []string{"wc-a1"})
	runTurn(t, eng, sess, "read the personal one")
	runTurn(t, eng, sess, "read the other one")
	f.settle(t)
	if llmSrv.hitCount() != 4 {
		t.Fatalf("%d backend calls, want 4", llmSrv.hitCount())
	}
	rows := f.rows(t, sess.ID)
	var got []string
	for _, r := range rows {
		got = append(got, r.sensitivity)
	}
	if want := []string{"internal", "personal", "personal"}; !slices.Equal(got, want) {
		t.Errorf("rows at %v, want %v (the run after the credentials result writes none)", got, want)
	}
}
