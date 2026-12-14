package chat

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/dispatch"
	"github.com/GottZ/ctx/internal/llm"
	"github.com/GottZ/ctx/internal/llmlog"
	"github.com/GottZ/ctx/internal/store"
	"github.com/jackc/pgx/v5/pgxpool"
)

// thinkingRow is a Qwen4 chat row: the live default (think false,
// enable_thinking false in extra_body) plus thinking levels and callers.
func thinkingRow(host string, callers map[string]string) backends.Backend {
	ctk := func(v map[string]any) map[string]any { return map[string]any{"chat_template_kwargs": v} }
	spec := &backends.ThinkingSpec{
		Levels: map[string]map[string]any{
			"off":  ctk(map[string]any{"enable_thinking": false}),
			"low":  ctk(map[string]any{"reasoning_effort": "low"}),
			"high": ctk(map[string]any{"reasoning_effort": "high"}),
		},
		Callers: callers,
	}
	return backends.Backend{
		ID: "spark2-chat", Name: "spark2-chat", Host: host, Protocol: backends.ProtocolOpenAI, ProviderClass: backends.ProviderLlamaCpp,
		Trust: backends.TrustFull, Roles: []string{"chat"}, Enabled: true,
		ModelMap:  map[string]backends.ModelSpec{"default": {Model: "Qwen4-35B-A3B-Spark", Params: map[string]any{"think": false}, Thinking: spec}},
		ExtraBody: map[string]any{"chat_template_kwargs": map[string]any{"enable_thinking": false}},
	}
}

func TestWebChatStageIsTheRowsWebChatCaller(t *testing.T) {
	e := streamEngine()
	for _, tc := range []struct {
		name    string
		callers map[string]string
		on      bool
	}{
		{"web-chat at low", map[string]string{"web-chat": "low"}, true},
		{"web-chat at off", map[string]string{"web-chat": "off"}, false},
		{"another caller only", map[string]string{"query-translate": "low"}, false},
		{"no callers", nil, false},
	} {
		if got := e.chatOptions(thinkingRow("http://x", tc.callers), 2048).ThinkingOn(); got != tc.on {
			t.Errorf("%s: ThinkingOn = %v, want %v", tc.name, got, tc.on)
		}
	}
	if e.chatOptions(streamBackend("b", "http://x"), 2048).ThinkingOn() {
		t.Error("a row without thinking thinks")
	}
}

// sseScript is an engine that answers the n-th stream request with
// streams[n] (the last one repeated) and records every body.
type sseScript struct {
	mu      sync.Mutex
	streams []string
	status  map[int]int // the n-th request answered with this status instead
	bodies  []map[string]any
}

func (s *sseScript) serve(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var m map[string]any
		_ = json.Unmarshal(raw, &m)
		s.mu.Lock()
		n := len(s.bodies)
		s.bodies = append(s.bodies, m)
		stream := s.streams[min(n, len(s.streams)-1)]
		status := s.status[n]
		s.mu.Unlock()
		if status != 0 {
			w.WriteHeader(status)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, stream)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func sseFrame(delta, finish string) string {
	f := "null"
	if finish != "" {
		f = `"` + finish + `"`
	}
	return `data: {"choices":[{"index":0,"delta":` + delta + `,"finish_reason":` + f + `}]}` + "\n\n"
}

func sseEnd(completion int) string {
	return `data: {"choices":[],"usage":{"prompt_tokens":40,"completion_tokens":` + itoa(completion) + `}}` + "\n\ndata: [DONE]\n\n"
}

func itoa(n int) string { b, _ := json.Marshal(n); return string(b) }

// cutInThinking is a Qwen4 stream at low that ran into max_tokens while it
// thought: SGLang's reasoning_content and vLLM's reasoning, no content.
var cutInThinking = sseFrame(`{"role":"assistant","content":null,"reasoning_content":"I should search"}`, "") +
	sseFrame(`{"reasoning":" for the block"}`, "") + sseFrame(`{}`, "length") + sseEnd(2048)

func runThinkingStep(t *testing.T, srv *httptest.Server, closing bool) (streamOutcome, *eventSink) {
	t.Helper()
	d := dispatch.New(nil, dispatch.DefaultSettings())
	t.Cleanup(d.Close)
	sink := newEventSink()
	so := streamEngine().runStream(context.Background(), []backends.Backend{thinkingRow(srv.URL, map[string]string{"web-chat": "low"})},
		[]llm.ChatMsg{{Role: "user", Content: "what do I know about x?"}}, false, closing, 0, 1, "sess", "key-s", backends.SensPublic,
		interactiveStreamAdmission(t, d), sink)
	return so, sink
}

// TestRunStreamRerunsACutInTheThinkingWithoutThinking: a web-chat step at
// low whose answer was cut in the thinking is run once more on the same row
// without thinking (the row's off level and the reasoning-off object); the
// trace reached neither the client nor the answer, and the cut run's tokens
// are booked against the turn.
func TestRunStreamRerunsACutInTheThinkingWithoutThinking(t *testing.T) {
	script := &sseScript{streams: []string{cutInThinking, sseFrame(`{"role":"assistant","content":"the answer"}`, "") + sseFrame(`{}`, "stop") + sseEnd(3)}}
	so, sink := runThinkingStep(t, script.serve(t), false)
	if !so.served || so.result.Content != "the answer" || so.spent != 2048 {
		t.Fatalf("outcome served %v content %q spent %d err %v, want the rerun's answer and 2048 spent", so.served, so.result.Content, so.spent, so.err)
	}
	if len(script.bodies) != 2 {
		t.Fatalf("%d requests, want the step and one rerun", len(script.bodies))
	}
	first, second := script.bodies[0], script.bodies[1]
	if ctk, _ := first["chat_template_kwargs"].(map[string]any); ctk["reasoning_effort"] != "low" || len(ctk) != 1 {
		t.Errorf("step: chat_template_kwargs = %v, want the low level", first["chat_template_kwargs"])
	}
	if _, ok := first["reasoning"]; ok {
		t.Errorf("step at low sends reasoning = %v", first["reasoning"])
	}
	if ctk, _ := second["chat_template_kwargs"].(map[string]any); ctk["enable_thinking"] != false || len(ctk) != 1 {
		t.Errorf("rerun: chat_template_kwargs = %v, want the off level", second["chat_template_kwargs"])
	}
	if r, _ := second["reasoning"].(map[string]any); r["enabled"] != false {
		t.Errorf("rerun: reasoning = %v, want the reasoning-off object", second["reasoning"])
	}
	if got := strings.Join(sinkTexts(sink), ""); got != "the answer" {
		t.Fatalf("client deltas %q, want only the rerun's answer", got)
	}
}

func sinkTexts(s *eventSink) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for i, ev := range s.events {
		if ev == "delta" {
			out = append(out, s.data[i]["text"].(string))
		}
	}
	return out
}

// TestRunStreamEmptyAfterTheRerunIsAnError: a step that stays empty after
// the rerun without thinking ends with the error event empty_answer — no
// silent empty assistant message.
func TestRunStreamEmptyAfterTheRerunIsAnError(t *testing.T) {
	script := &sseScript{streams: []string{cutInThinking, sseFrame(`{"role":"assistant","content":""}`, "") + sseFrame(`{}`, "stop") + sseEnd(1)}}
	so, sink := runThinkingStep(t, script.serve(t), true)
	if so.served || !errors.Is(so.err, errEmptyAnswer) || so.spent != 2049 {
		t.Fatalf("outcome served %v err %v spent %d, want errEmptyAnswer and 2049 spent", so.served, so.err, so.spent)
	}
	if len(script.bodies) != 2 {
		t.Fatalf("%d requests, want two", len(script.bodies))
	}
	e := streamEngine()
	if err := e.finishUnserved(context.Background(), nil, so, backends.SensPublic, e.now(), 1, sink); err != nil {
		t.Fatal(err)
	}
	if ev := sink.last("error"); ev == nil || ev["code"] != "empty_answer" || ev["retryable"] != true {
		t.Fatalf("error event %v, want empty_answer, retryable", ev)
	}
}

// TestRunStreamThinkingToolCallKeepsTheTraceOut: a step at low that thinks
// and then calls a tool is one run (a tool call is an answer); its trace —
// under both field names — is in neither the content nor the client's
// events, so the assistant row RunTurn persists (content, tool_calls) holds
// none of it.
func TestRunStreamThinkingToolCallKeepsTheTraceOut(t *testing.T) {
	stream := sseFrame(`{"role":"assistant","content":null,"reasoning_content":"TRACE-A"}`, "") +
		sseFrame(`{"reasoning":"TRACE-B"}`, "") +
		sseFrame(`{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"ctx_query","arguments":""}}]}`, "") +
		sseFrame(`{"tool_calls":[{"index":0,"function":{"arguments":"{\"question\":\"x\"}"}}]}`, "") +
		sseFrame(`{}`, "tool_calls") + sseEnd(90)
	script := &sseScript{streams: []string{stream}}
	so, sink := runThinkingStep(t, script.serve(t), false)
	if !so.served || so.result.FinishReason != "tool_calls" || len(so.result.ToolCalls) != 1 || so.spent != 0 {
		t.Fatalf("outcome served %v finish %q calls %d spent %d err %v", so.served, so.result.FinishReason, len(so.result.ToolCalls), so.spent, so.err)
	}
	if so.result.Content != "" || so.partial != "" {
		t.Fatalf("content %q partial %q, want no text", so.result.Content, so.partial)
	}
	if got := string(so.result.ToolCalls[0].Function.Arguments); got != `{"question":"x"}` {
		t.Fatalf("arguments %s", got)
	}
	if len(script.bodies) != 1 {
		t.Fatalf("%d requests, want one", len(script.bodies))
	}
	for i, ev := range sink.events {
		if raw, _ := json.Marshal(sink.data[i]); strings.Contains(string(raw), "TRACE") {
			t.Fatalf("event %s carries the trace: %s", ev, raw)
		}
	}
}

// TestRunStreamThinkingAnswerIsTheContentOnly: thinking, then the answer —
// the client and the answer get the content alone.
func TestRunStreamThinkingAnswerIsTheContentOnly(t *testing.T) {
	stream := sseFrame(`{"role":"assistant","reasoning_content":"TRACE"}`, "") +
		sseFrame(`{"content":"Hallo"}`, "") + sseFrame(`{"content":" Welt"}`, "") + sseFrame(`{}`, "stop") + sseEnd(30)
	script := &sseScript{streams: []string{stream}}
	so, sink := runThinkingStep(t, script.serve(t), false)
	if !so.served || so.result.Content != "Hallo Welt" || strings.Join(sinkTexts(sink), "") != "Hallo Welt" || len(script.bodies) != 1 {
		t.Fatalf("served %v content %q deltas %v requests %d", so.served, so.result.Content, sinkTexts(sink), len(script.bodies))
	}
}

// TestRunStreamWithoutStageKeepsTodaysEmptyAnswer: a row without a
// web-chat stage is not rerun — today's behaviour: one request with the
// reasoning-off object, and today's reasoning fallback (the stream body's
// bytes are pinned by llm's TestStreamBodyThinking).
func TestRunStreamWithoutStageKeepsTodaysEmptyAnswer(t *testing.T) {
	script := &sseScript{streams: []string{cutInThinking}}
	srv := script.serve(t)
	d := dispatch.New(nil, dispatch.DefaultSettings())
	t.Cleanup(d.Close)
	so := streamEngine().runStream(context.Background(), []backends.Backend{thinkingRow(srv.URL, map[string]string{"query-translate": "low"})},
		[]llm.ChatMsg{{Role: "user", Content: "hi"}}, false, false, 0, 1, "sess", "key-s", backends.SensPublic,
		interactiveStreamAdmission(t, d), newEventSink())
	if !so.served || len(script.bodies) != 1 || so.spent != 0 {
		t.Fatalf("served %v requests %d spent %d, want one served request", so.served, len(script.bodies), so.spent)
	}
	// Today's fallback: vLLM's reasoning field stands in for the empty answer
	// of a call that did not ask to think.
	if so.result.Content != " for the block" {
		t.Fatalf("content %q, want today's reasoning fallback", so.result.Content)
	}
	if r, _ := script.bodies[0]["reasoning"].(map[string]any); r["enabled"] != false {
		t.Fatalf("reasoning = %v, want the reasoning-off object", script.bodies[0]["reasoning"])
	}
}

// TestRunStreamRerunFailsOverWhenNothingReachedTheClient: a rerun that the
// row refuses (503) still fails over to the next row — of the cut run the
// client saw white space at most —, the cut run's tokens stay spent, and the
// next row gets what the turn's budget has left.
func TestRunStreamRerunFailsOverWhenNothingReachedTheClient(t *testing.T) {
	whiteCut := sseFrame(`{"role":"assistant","content":"\n\n","reasoning_content":"I should search"}`, "") + sseFrame(`{}`, "length") + sseEnd(2048)
	for _, first := range []string{cutInThinking, whiteCut} {
		a := &sseScript{streams: []string{first}, status: map[int]int{1: http.StatusServiceUnavailable}}
		b := &sseScript{streams: []string{sseFrame(`{"role":"assistant","content":"from B"}`, "") + sseFrame(`{}`, "stop") + sseEnd(3)}}
		rowA := thinkingRow(a.serve(t).URL, map[string]string{"web-chat": "low"})
		rowB := streamBackend("B", b.serve(t).URL)
		d := dispatch.New(nil, dispatch.DefaultSettings())
		t.Cleanup(d.Close)
		so := streamEngine().runStream(context.Background(), []backends.Backend{rowA, rowB},
			[]llm.ChatMsg{{Role: "user", Content: "hi"}}, false, false, 2100, 1, "sess", "key-s", backends.SensPublic,
			interactiveStreamAdmission(t, d), newEventSink())
		if !so.served || so.backend.Name != "B" || so.result.Content != "from B" || len(a.bodies) != 2 || len(b.bodies) != 1 {
			t.Fatalf("served %v backend %s content %q err %v, A %d B %d requests", so.served, so.backend.Name, so.resultContent(), so.err, len(a.bodies), len(b.bodies))
		}
		if so.spent != 2048 || b.bodies[0]["max_tokens"] != float64(52) {
			t.Fatalf("spent %d, B max_tokens %v, want 2048 spent and B bounded to 52", so.spent, b.bodies[0]["max_tokens"])
		}
	}
}

func (so streamOutcome) resultContent() string {
	if so.result == nil {
		return ""
	}
	return so.result.Content
}

// TestRunStreamRerunKeepsATraceOnlyAnswerOut: a provider that ignores the
// rerun's reasoning-off request and answers in the reasoning field only
// gives no answer — the trace is never stored as one.
func TestRunStreamRerunKeepsATraceOnlyAnswerOut(t *testing.T) {
	traceOnly := sseFrame(`{"role":"assistant","reasoning":"SECRET-TRACE"}`, "") + sseFrame(`{}`, "stop") + sseEnd(5)
	script := &sseScript{streams: []string{cutInThinking, traceOnly}}
	so, sink := runThinkingStep(t, script.serve(t), false)
	if so.served || !errors.Is(so.err, errEmptyAnswer) || len(script.bodies) != 2 {
		t.Fatalf("served %v content %q err %v requests %d, want errEmptyAnswer after two", so.served, so.resultContent(), so.err, len(script.bodies))
	}
	if len(sinkTexts(sink)) != 0 {
		t.Fatalf("deltas %v", sinkTexts(sink))
	}
}

// TestRunStreamRerunStaysInTheBudget: the rerun gets what the turn's budget
// has left after the cut run; none left, no rerun.
func TestRunStreamRerunStaysInTheBudget(t *testing.T) {
	ok := sseFrame(`{"role":"assistant","content":"answer"}`, "") + sseFrame(`{}`, "stop") + sseEnd(3)
	for _, tc := range []struct {
		budget, requests int
		rerunMax         float64
	}{
		{2100, 2, 52},
		{2048, 1, 0},
	} {
		script := &sseScript{streams: []string{cutInThinking, ok}}
		srv := script.serve(t)
		d := dispatch.New(nil, dispatch.DefaultSettings())
		t.Cleanup(d.Close)
		so := streamEngine().runStream(context.Background(), []backends.Backend{thinkingRow(srv.URL, map[string]string{"web-chat": "low"})},
			[]llm.ChatMsg{{Role: "user", Content: "hi"}}, false, false, tc.budget, 1, "sess", "key-s", backends.SensPublic,
			interactiveStreamAdmission(t, d), newEventSink())
		if len(script.bodies) != tc.requests {
			t.Fatalf("budget %d: %d requests, want %d", tc.budget, len(script.bodies), tc.requests)
		}
		if tc.requests == 2 && (script.bodies[1]["max_tokens"] != tc.rerunMax || !so.served) {
			t.Fatalf("budget %d: rerun max_tokens %v served %v, want %v", tc.budget, script.bodies[1]["max_tokens"], so.served, tc.rerunMax)
		}
		if tc.requests == 1 && !errors.Is(so.err, errEmptyAnswer) {
			t.Fatalf("budget %d: err %v, want errEmptyAnswer", tc.budget, so.err)
		}
	}
}

// TestRunStreamRerunIsMarkedInTheLog: the rerun's llmlog row carries
// metadata.thinking_rerun; the cut run's does not.
func TestRunStreamRerunIsMarkedInTheLog(t *testing.T) {
	var mu sync.Mutex
	var entries []llmlog.Entry
	prev := recordEntry
	recordEntry = func(_ *pgxpool.Pool, e llmlog.Entry) {
		mu.Lock()
		entries = append(entries, e)
		mu.Unlock()
	}
	t.Cleanup(func() { recordEntry = prev })
	script := &sseScript{streams: []string{cutInThinking, sseFrame(`{"role":"assistant","content":"answer"}`, "") + sseFrame(`{}`, "stop") + sseEnd(3)}}
	runThinkingStep(t, script.serve(t), false)
	mu.Lock()
	defer mu.Unlock()
	if len(entries) != 2 || entries[0].Metadata["thinking_rerun"] != nil || entries[1].Metadata["thinking_rerun"] != true {
		t.Fatalf("entries %+v, want the second marked thinking_rerun", entries)
	}
}

// TestFinalCallRerunsACutInTheThinking: the closing call (finalCall) has no
// turn budget — its limit is tokenClamp's — so a closing answer cut in the
// thinking is rerun without thinking like any step (here the rerun is
// refused with 502, which keeps the probe free of a database: the turn ends
// with that error, not with empty_answer before a rerun).
func TestFinalCallRerunsACutInTheThinking(t *testing.T) {
	script := &sseScript{streams: []string{cutInThinking}, status: map[int]int{1: http.StatusBadGateway}}
	row := thinkingRow(script.serve(t).URL, map[string]string{"web-chat": "low"})
	e := &Engine{provider: staticProvider{chain: []backends.Backend{row}}, exec: NewExecutor(nil, nil, 0), cfg: Config{}.withDefaults(), now: time.Now}
	d := dispatch.New(nil, dispatch.DefaultSettings())
	t.Cleanup(d.Close)
	sink := newEventSink()
	if err := e.finalCall(context.Background(), &store.ChatSession{ID: "sess-fc", Scope: "private"},
		[]llm.ChatMsg{{Role: "user", Content: "hi"}}, false, backends.SensPublic, backends.SensPublic, backends.SensPublic,
		time.Now(), "key-s", "budget", interactiveStreamAdmission(t, d), sink); err != nil {
		t.Fatalf("finalCall: %v", err)
	}
	if len(script.bodies) != 2 {
		t.Fatalf("%d requests, want the closing call and its rerun without thinking (error event %v)", len(script.bodies), sink.last("error"))
	}
	if ctk, _ := script.bodies[1]["chat_template_kwargs"].(map[string]any); ctk["enable_thinking"] != false {
		t.Errorf("rerun: chat_template_kwargs = %v, want the off level", script.bodies[1]["chat_template_kwargs"])
	}
	if ev := sink.last("error"); ev == nil || ev["code"] == "empty_answer" {
		t.Errorf("error event %v, want the rerun's 502, not empty_answer", ev)
	}
}

// cutInAToolCall is a step at low that thought and was cut at the limit
// while it wrote a tool call: no text, one call with unfinished arguments,
// finish_reason length.
var cutInAToolCall = sseFrame(`{"role":"assistant","content":null,"reasoning_content":"long thought"}`, "") +
	sseFrame(`{"tool_calls":[{"index":0,"id":"c1","type":"function","function":{"name":"ctx_query","arguments":"{\"q\": \"wha"}}]}`, "") +
	sseFrame(`{}`, "length") + sseEnd(2048)

// TestRunStreamRerunsACutInsideAToolCall: a cut at the limit with no text
// is no answer even when the cut left a tool call unfinished — RunTurn
// would store an empty assistant message and send done (finish_reason
// length is no tool_calls). The step that thought is rerun without
// thinking; a rerun cut the same way ends with empty_answer.
func TestRunStreamRerunsACutInsideAToolCall(t *testing.T) {
	answer := sseFrame(`{"role":"assistant","content":"the answer"}`, "") + sseFrame(`{}`, "stop") + sseEnd(3)
	script := &sseScript{streams: []string{cutInAToolCall, answer}}
	so, _ := runThinkingStep(t, script.serve(t), false)
	if !so.served || so.result.Content != "the answer" || len(script.bodies) != 2 || so.spent != 2048 {
		t.Fatalf("served %v content %q err %v requests %d spent %d, want the rerun's answer", so.served, so.resultContent(), so.err, len(script.bodies), so.spent)
	}
	rerunCut := sseFrame(`{"role":"assistant","content":"  "}`, "") +
		sseFrame(`{"tool_calls":[{"index":0,"id":"c2","type":"function","function":{"name":"ctx_query","arguments":"{\"q"}}]}`, "") +
		sseFrame(`{}`, "length") + sseEnd(2048)
	script = &sseScript{streams: []string{cutInThinking, rerunCut}}
	so, _ = runThinkingStep(t, script.serve(t), false)
	if so.served || !errors.Is(so.err, errEmptyAnswer) || len(script.bodies) != 2 {
		t.Fatalf("served %v err %v requests %d, want errEmptyAnswer after the rerun", so.served, so.err, len(script.bodies))
	}
	// Without a stage a cut keeps today's path (no rerun, served as before).
	script = &sseScript{streams: []string{cutInAToolCall}}
	d := dispatch.New(nil, dispatch.DefaultSettings())
	t.Cleanup(d.Close)
	so = streamEngine().runStream(context.Background(), []backends.Backend{thinkingRow(script.serve(t).URL, nil)},
		[]llm.ChatMsg{{Role: "user", Content: "hi"}}, false, false, 0, 1, "sess", "key-s", backends.SensPublic,
		interactiveStreamAdmission(t, d), newEventSink())
	if !so.served || len(script.bodies) != 1 {
		t.Fatalf("no stage: served %v err %v requests %d, want today's single served run", so.served, so.err, len(script.bodies))
	}
}

// TestRunStreamRefreshesTheClaimBeforeTheRerun: the rerun is a second run
// of one step, each able to wait in the dispatcher queue (up to 900 s) and
// run up to llm_timeout; the turn's claim (busy_until, busy_ttl) is extended
// before the rerun's acquire, as RunTurn extends it between iterations.
func TestRunStreamRefreshesTheClaimBeforeTheRerun(t *testing.T) {
	script := &sseScript{streams: []string{cutInThinking, sseFrame(`{"role":"assistant","content":"the answer"}`, "") + sseFrame(`{}`, "stop") + sseEnd(3)}}
	type call struct {
		id          string
		ttl         time.Duration
		requestsYet int
	}
	var calls []call
	prev := refreshTurn
	refreshTurn = func(_ context.Context, _ *pgxpool.Pool, id string, ttl time.Duration) error {
		script.mu.Lock()
		defer script.mu.Unlock()
		calls = append(calls, call{id, ttl, len(script.bodies)})
		return nil
	}
	t.Cleanup(func() { refreshTurn = prev })
	so, _ := runThinkingStep(t, script.serve(t), false)
	if !so.served || len(script.bodies) != 2 {
		t.Fatalf("served %v err %v requests %d", so.served, so.err, len(script.bodies))
	}
	if want := (call{"sess", streamEngine().cfg.BusyTTL, 1}); len(calls) != 1 || calls[0] != want {
		t.Fatalf("claim refreshes %+v, want one %+v between the cut run and the rerun", calls, want)
	}
}
