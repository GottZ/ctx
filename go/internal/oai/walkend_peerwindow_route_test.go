package oai_test

// A ctx instance's window answer names the window it was decided at, and
// the instance before it raises its floor to that window, never to the one
// declared for the ctx row (#732 point 5, review P746). Through the real
// routes: chat (with and without stream), embeddings and rerank, two and
// three instances in one process, a peer that names no window (an instance
// before this change) and a peer whose value is no window.

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/dispatch"
	"github.com/GottZ/ctx/internal/oai"
)

// overWindowOf is error.over_window of an answer (0: none).
func overWindowOf(t *testing.T, a chatAnswer) int {
	t.Helper()
	var e struct {
		Error struct {
			OverWindow *int `json:"over_window"`
		} `json:"error"`
	}
	if err := json.Unmarshal(a.body, &e); err != nil {
		t.Fatalf("answer %d is no envelope: %q", a.status, a.body)
	}
	if e.Error.OverWindow == nil {
		return 0
	}
	if *e.Error.OverWindow <= 0 {
		t.Fatalf("over_window %d sent: a window is positive", *e.Error.OverWindow)
	}
	return *e.Error.OverWindow
}

// asCtxRow turns row into the ctx row to an instance served at url under
// model, declared with window declared.
func asCtxRow(row backends.Backend, url, model string, declared int) backends.Backend {
	row.Host, row.Model, row.ProviderClass, row.Locality, row.NumCtx = url, model, backends.ProviderCtx, backends.LocalityLAN, declared
	return row
}

// serve mounts rig's router on an HTTP server for the test.
func serve(t *testing.T, rig *chatRig) string {
	t.Helper()
	srv := httptest.NewServer(rig.router)
	t.Cleanup(srv.Close)
	return srv.URL
}

// holdFull takes the one external unit of the target at origin on rig's
// dispatcher (a rig of two slots, one reserved) for the test: the walk's
// Next on that row is refused, as on a full engine.
func holdFull(t *testing.T, rig *chatRig, origin string) {
	t.Helper()
	ctx := context.WithValue(context.Background(), consumerKey{}, urgentApp())
	l, _, err := rig.disp.TryAcquire(ctx, dispatch.Request{Target: dispatch.Target{Origin: origin}, Class: dispatch.ClassExternal, Role: "chat", Weight: 1, DeadlineIn: time.Minute})
	if err != nil {
		t.Fatalf("hold %s: %v", origin, err)
	}
	t.Cleanup(l.Release)
}

// The window answer of a chat walk names its window in error.over_window: an
// engine's refusal at its window (context_length_exceeded, or
// upstream_rejected for a text the detector does not know), the check before
// the call; a refusal by a row of unknown window and an answer that is no
// window answer name none.
func TestChatWindowAnswerNamesItsWindow(t *testing.T) {
	for _, stream := range []string{"", `,"stream":true`} {
		for _, c := range []struct {
			name     string
			numCtx   int
			declared bool
			respond  func(w http.ResponseWriter)
			body     string
			status   int
			code     string
			window   int
		}{
			{"an engine's refusal", 1000, false, func(w http.ResponseWriter) { refuseContext(w, 1000) }, "", http.StatusBadRequest, oai.CodeContextLengthExceeded, 1000},
			{"an engine's refusal in other words", 1000, false, func(w http.ResponseWriter) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusBadRequest)
				_, _ = io.WriteString(w, `{"error":{"message":"prompt rejected"}}`)
			}, "", http.StatusBadRequest, oai.CodeUpstreamRejected, 1000},
			{"the check before the call", 1000, true, nil, "", http.StatusBadRequest, oai.CodeContextLengthExceeded, 1000},
			{"a row of unknown window", 0, false, func(w http.ResponseWriter) { refuseContext(w, 1000) }, "", http.StatusBadRequest, oai.CodeContextLengthExceeded, 0},
			{"a request the route refuses itself", 1000, false, nil, `{"model":"chat","messages":"x"` + stream + `}`, http.StatusBadRequest, oai.CodeInvalidType, 0},
			{"a row that fails", 1000, false, func(w http.ResponseWriter) { failWith(w, http.StatusServiceUnavailable, "3") }, "", http.StatusServiceUnavailable, oai.CodeUpstreamUnavailable, 0},
		} {
			u := newUpstream(t, answerSGLang)
			if c.respond != nil {
				u.setRespond(func(w http.ResponseWriter, _ *http.Request) { c.respond(w) })
			}
			r := newChatRig(t, []backends.Backend{floorRow(u, "engine", 10, c.numCtx, c.declared)}, 4, 1)
			body := c.body
			if body == "" {
				body = wordsBody("chat", 1500, stream)
			}
			a := r.post(t, body)
			code, _, _ := a.envelope(t)
			if a.status != c.status || code != c.code || overWindowOf(t, a) != c.window {
				t.Errorf("%s, stream=%q: %d %s, want %d %s with over_window %d", c.name, stream, a.status, a.body, c.status, c.code, c.window)
			}
		}
	}
}

// peerB mounts an instance B whose one row, its engine of window window,
// refuses every prompt: B's window answer names window. It returns the ctx
// row to B that the instance before carries, declared with window 200000.
func peerB(t *testing.T, window, prio int) backends.Backend {
	t.Helper()
	engB := newUpstream(t, answerSGLang)
	engB.setRespond(func(w http.ResponseWriter, _ *http.Request) { refuseContext(w, window) })
	b := newChatRig(t, []backends.Backend{floorRow(engB, "engine-b", 10, window, false)}, 4, 1)
	return asCtxRow(floorRow(engB, "b", prio, 0, false), serve(t, b), "chat", 200000)
}

// The cases of review P746 through two chat routes: A = [ctx row to B,
// declared 200000; A's engine, window 2000, full or answering 500; A's
// large row, window 1000000, which serves, where named]. B's engine refuses
// at its window wb, and B's answer names wb. With wb below A's engine, that
// engine may hold the prompt and is asked: full, the walk ends with 429;
// with a 500, there — the answer of A's chain without the ctx row. With wb
// at or above A's engine, it is passed over: the large row serves (F1) or
// the answer is the 400 naming wb (F2). Before, the window declared for the
// row passed the engine over in either case (a request lost where it could
// hold the prompt); on the head of the second form the engine was asked in
// either case (a 429 or 500 where B's evidence covers it).
func TestChatPeerRefusalCountsAtTheWindowItNames(t *testing.T) {
	for _, stream := range []string{"", `,"stream":true`} {
		for _, c := range []struct {
			name   string
			wb     int
			engine string // full or 500
			large  bool
			status int
			code   string
			window int
			engHit bool
			bigHit bool
		}{
			{"R4: B's window below A's full engine", 1000, "full", true, http.StatusTooManyRequests, oai.CodeServerBusy, 0, false, false},
			{"R4: B's window covers A's full engine", 4000, "full", true, http.StatusOK, "", 0, false, true},
			{"R5: B's window below A's engine that answers 500", 1000, "500", true, http.StatusInternalServerError, oai.CodeUpstreamError, 0, true, false},
			{"R5: B's window covers A's engine that answers 500", 4000, "500", true, http.StatusOK, "", 0, false, true},
			{"R1: B's window below A's full engine, nothing behind", 1000, "full", false, http.StatusTooManyRequests, oai.CodeServerBusy, 0, false, false},
			{"R1: B's window covers A's full engine, nothing behind", 4000, "full", false, http.StatusBadRequest, oai.CodeContextLengthExceeded, 4000, false, false},
			{"R3: B's window below A's engine that answers 500, nothing behind", 1000, "500", false, http.StatusInternalServerError, oai.CodeUpstreamError, 0, true, false},
			{"R3: B's window covers A's engine that answers 500, nothing behind", 4000, "500", false, http.StatusBadRequest, oai.CodeContextLengthExceeded, 4000, false, false},
		} {
			toB := peerB(t, c.wb, 30)
			engA, big := newUpstream(t, answerSGLang), newUpstream(t, answerSGLang)
			if stream != "" {
				big.setRespond(sseRespond(streamShapes[0].steps(), nil, nil))
			}
			if c.engine == "500" {
				engA.setRespond(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusInternalServerError) })
			}
			rows := []backends.Backend{toB, floorRow(engA, "engine-a", 20, 2000, false)}
			if c.large {
				rows = append(rows, floorRow(big, "big", 10, 1000000, false))
			}
			a := newChatRig(t, rows, 2, 1)
			if c.engine == "full" {
				holdFull(t, a, engA.srv.URL)
			}
			ans := a.post(t, wordsBody("chat", 3000, stream))
			code := ""
			if ans.status != http.StatusOK {
				code, _, _ = ans.envelope(t)
			}
			window := 0
			if ans.status == http.StatusBadRequest {
				window = overWindowOf(t, ans)
			}
			if ans.status != c.status || code != c.code || window != c.window ||
				(engA.hits.Load() > 0) != c.engHit || (big.hits.Load() > 0) != c.bigHit {
				t.Errorf("%s, stream=%q: %d %s over_window %d, engine-a hits %d, big hits %d; want %d %s over_window %d, engine-a hit %v, big hit %v (%.200s)",
					c.name, stream, ans.status, code, window, engA.hits.Load(), big.hits.Load(), c.status, c.code, c.window, c.engHit, c.bigHit, ans.body)
			}
		}
	}
}

// Three instances, A → B → C (R6): C's engine refuses at its window wc and
// C names it; B's ctx row to C raises B's floor to wc and B, with no row
// left, names wc too; A's own engine (window 8000) is asked when wc lies
// below it and serves, and passed over when wc covers it — the 400 names
// the window C's engine refused at, two hops away.
func TestChatPeerWindowCrossesThreeInstances(t *testing.T) {
	for _, c := range []struct {
		wc     int
		status int
		window int
		engHit bool
	}{
		{1000, http.StatusOK, 0, true},
		{10000, http.StatusBadRequest, 10000, false},
	} {
		toC := peerB(t, c.wc, 20)
		b := newChatRig(t, []backends.Backend{toC}, 4, 1)
		toB := asCtxRow(toC, serve(t, b), "chat", 200000)
		toB.ID, toB.Name = "id-b2", "b2"
		engA := newUpstream(t, answerSGLang)
		a := newChatRig(t, []backends.Backend{toB, floorRow(engA, "engine-a", 10, 8000, false)}, 4, 1)
		ans := a.post(t, wordsBody("chat", 3000))
		window := 0
		if ans.status == http.StatusBadRequest {
			window = overWindowOf(t, ans)
		}
		if ans.status != c.status || window != c.window || (engA.hits.Load() > 0) != c.engHit {
			t.Errorf("C's window %d: A %d over_window %d, engine-a hits %d; want %d over_window %d, engine-a hit %v (%.200s)",
				c.wc, ans.status, window, engA.hits.Load(), c.status, c.window, c.engHit, ans.body)
		}
		if got := bAnswered(b); got != oai.CodeContextLengthExceeded {
			t.Errorf("C's window %d: B answered %q, want %q", c.wc, got, oai.CodeContextLengthExceeded)
		}
	}
}

// A peer that names no window — an instance before #732 point 5 — refuses
// like a row of unknown window: A's own smaller engine is asked and serves.
// A value that is no window counts as none. A window (the control) passes
// A's engine over.
func TestChatPeerWithoutAWindowRefusesLikeARowOfUnknownWindow(t *testing.T) {
	for _, c := range []struct {
		name   string
		over   string // the over_window member B's answer carries ("" none)
		status int
		engHit bool
	}{
		{"an instance before the change", "", http.StatusOK, true},
		{"zero", `,"over_window":0`, http.StatusOK, true},
		{"negative", `,"over_window":-4000`, http.StatusOK, true},
		{"null", `,"over_window":null`, http.StatusOK, true},
		{"a string", `,"over_window":"4000"`, http.StatusOK, true},
		{"a fraction", `,"over_window":4000.5`, http.StatusOK, true},
		{"over any row's window", `,"over_window":4294967296`, http.StatusOK, true},
		{"a window (control)", `,"over_window":4000`, http.StatusBadRequest, false},
	} {
		stub := newUpstream(t, answerSGLang)
		stub.setRespond(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("x-should-retry", "false")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = fmt.Fprintf(w, `{"error":{"message":"This model's maximum context length is 262144 tokens; reduce the length of the messages.","type":"invalid_request_error","param":null,"code":"context_length_exceeded"%s}}`, c.over)
		})
		toB := asCtxRow(floorRow(stub, "b", 30, 0, false), stub.srv.URL, "chat", 200000)
		engA := newUpstream(t, answerSGLang)
		a := newChatRig(t, []backends.Backend{toB, floorRow(engA, "engine-a", 20, 2000, false)}, 4, 1)
		ans := a.post(t, wordsBody("chat", 3000))
		if ans.status != c.status || (engA.hits.Load() > 0) != c.engHit {
			t.Errorf("%s: %d, engine-a hits %d; want %d, engine-a hit %v (%.200s)", c.name, ans.status, engA.hits.Load(), c.status, c.engHit, ans.body)
		}
	}
}

// The embeddings route over two instances: B's engine refuses the input at
// its window wb and B's 400 names wb; A's own engine (window 2000) is asked
// when wb lies below it (it serves), passed over when wb covers it (A's 400
// names wb).
func TestEmbedPeerRefusalCountsAtTheWindowItNames(t *testing.T) {
	for _, c := range []struct {
		wb     int
		status int
		window int
		engHit bool
	}{
		{1000, http.StatusOK, 0, true},
		{4000, http.StatusBadRequest, 4000, false},
	} {
		engB := newEmbedEngine(t, 8)
		engB.setRespond(func(w http.ResponseWriter, _ *http.Request, _ int64, _ []string) bool { refuseContext(w, c.wb); return true })
		rb := engB.row("engine-b", backends.ProtocolOpenAI, 10)
		rb.NumCtx = c.wb
		b := newEmbedRig(t, []backends.Backend{rb}, 2, 1)
		direct := b.postEmbed(t, embedBody("emb", []string{"x"}))
		if direct.status != http.StatusBadRequest || overWindowOf(t, direct) != c.wb {
			t.Fatalf("B alone: %d %s, want 400 naming over_window %d", direct.status, direct.body, c.wb)
		}
		engA := newEmbedEngine(t, 8)
		toB := asCtxRow(engB.row("b", backends.ProtocolOpenAI, 20), serve(t, b), "emb", 200000)
		ra := engA.row("engine-a", backends.ProtocolOpenAI, 10)
		ra.NumCtx = 2000
		a := newEmbedRig(t, []backends.Backend{toB, ra}, 2, 1)
		ans := a.postEmbed(t, embedBody("emb", []string{"x"}))
		window := 0
		if ans.status == http.StatusBadRequest {
			window = overWindowOf(t, ans)
		}
		if ans.status != c.status || window != c.window || (engA.hits.Load() > 0) != c.engHit {
			t.Errorf("B's window %d: %d over_window %d, engine-a hits %d; want %d over_window %d, engine-a hit %v (%.200s)",
				c.wb, ans.status, window, engA.hits.Load(), c.status, c.window, c.engHit, ans.body)
		}
	}
}

// The rerank route over two instances, as the embeddings route.
func TestRerankPeerRefusalCountsAtTheWindowItNames(t *testing.T) {
	for _, c := range []struct {
		wb     int
		status int
		window int
		engHit bool
	}{
		{1000, http.StatusOK, 0, true},
		{4000, http.StatusBadRequest, 4000, false},
	} {
		engB := newRerankEngine(t)
		engB.setRespond(func(w http.ResponseWriter, _ *http.Request, _ int64, _ rerankCall) bool { refuseContext(w, c.wb); return true })
		rb := engB.row("engine-b", 10)
		rb.NumCtx = c.wb
		b := newRerankRig(t, []backends.Backend{rb}, 2, 1)
		direct := b.postRerank(t, "/v1/rerank", rerankBody("rr", "q", []string{"d1", "d2"}))
		if direct.status != http.StatusBadRequest || overWindowOf(t, direct) != c.wb {
			t.Fatalf("B alone: %d %s, want 400 naming over_window %d", direct.status, direct.body, c.wb)
		}
		engA := newRerankEngine(t)
		toB := asCtxRow(engB.row("b", 20), serve(t, b), "rr", 200000)
		ra := engA.row("engine-a", 10)
		ra.NumCtx = 2000
		a := newRerankRig(t, []backends.Backend{toB, ra}, 2, 1)
		ans := a.postRerank(t, "/v1/rerank", rerankBody("rr", "q", []string{"d1", "d2"}))
		window := 0
		if ans.status == http.StatusBadRequest {
			window = overWindowOf(t, ans)
		}
		if ans.status != c.status || window != c.window || (engA.hits.Load() > 0) != c.engHit {
			t.Errorf("B's window %d: %d over_window %d, engine-a hits %d; want %d over_window %d, engine-a hit %v (%.200s)",
				c.wb, ans.status, window, engA.hits.Load(), c.status, c.window, c.engHit, ans.body)
		}
	}
}

// After its grace commit B answers its window answer as the stream's error
// frame: the frame names the window as the status answer does, and A reads
// it from the error event of B's stream and passes its own engine (window
// 2000) over, naming the window in its own 400.
func TestChatStreamWindowAnswerAfterTheCommitNamesItsWindow(t *testing.T) {
	fastPhaseB(t, 100*time.Millisecond)
	engB := newUpstream(t, "")
	engB.setRespond(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-time.After(600 * time.Millisecond):
		case <-r.Context().Done():
			return
		}
		refuseContext(w, 4000)
	})
	b := newChatRig(t, []backends.Backend{floorRow(engB, "engine-b", 10, 4000, false)}, 4, 1, withStreamSettings,
		withWait(100*time.Millisecond), withStream(0, 100*time.Millisecond, 5*time.Second))
	srv := serveHTTP(t, b.router)
	direct := postStream(context.Background(), t, srv, streamBody("chat"))
	var frame string
	for _, e := range direct.events {
		if strings.Contains(e.data, `"error"`) {
			frame = e.data
		}
	}
	var env struct {
		Error struct {
			Code       string `json:"code"`
			OverWindow int    `json:"over_window"`
		} `json:"error"`
	}
	if direct.status != http.StatusOK || json.Unmarshal([]byte(frame), &env) != nil ||
		env.Error.Code != oai.CodeContextLengthExceeded || env.Error.OverWindow != 4000 {
		t.Fatalf("B: %d, error frame %q; want a committed stream whose error frame is context_length_exceeded naming over_window 4000 (%s)", direct.status, frame, direct.raw)
	}
	toB := asCtxRow(floorRow(engB, "b", 20, 0, false), srv.URL, "chat", 200000)
	engA := newUpstream(t, answerSGLang)
	a := newChatRig(t, []backends.Backend{toB, floorRow(engA, "engine-a", 10, 2000, false)}, 4, 1, withStreamSettings)
	ans := a.post(t, wordsBody("chat", 3000, `,"stream":true`))
	if ans.status != http.StatusBadRequest || overWindowOf(t, ans) != 4000 || engA.hits.Load() != 0 {
		t.Errorf("A: %d %s, engine-a hits %d; want 400 naming over_window 4000 and engine-a passed over", ans.status, ans.body, engA.hits.Load())
	}
}

// A window answer's envelope carries error.over_window (#732 point 5): with
// the extra member every code stays a valid ErrorResponse for the Go SDK and
// the vendored schema, with its x-should-retry.
func TestContractEnvelopeWithOverWindow(t *testing.T) {
	v := envelopeViolations(t, func(w http.ResponseWriter, code string, retry bool) {
		spec := specOf(code)
		oai.Write(w, oai.Error{Status: spec.Status, Type: spec.Type, Code: code, Message: "Contract probe.", ShouldRetry: retry, OverWindow: 4000})
	})
	for _, s := range v {
		t.Error(s)
	}
}

// A wire client keeps 1 KiB of an error body. B relays a long upstream text
// (gateway.relay_upstream_4xx_messages) whose envelope passes that: the
// window B names is the envelope's first member, and A still reads it from
// the cut body and passes its engine (window 2000) over (review of #746).
func TestChatPeerLongRelayedRefusalKeepsItsWindow(t *testing.T) {
	for _, n := range []int{20, 150} {
		engB := newUpstream(t, answerSGLang)
		text := "the request was rejected: " + strings.Repeat("<x> ", n)
		engB.setRespond(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = fmt.Fprintf(w, `{"error":{"message":%q}}`, text)
		})
		b := newChatRig(t, []backends.Backend{floorRow(engB, "engine-b", 10, 4000, false)}, 4, 1)
		b.setSettings(func(s *oai.Settings) { s.RelayUpstream4xxMessages = true })
		direct := b.post(t, wordsBody("chat", 3000))
		if code, _, _ := direct.envelope(t); direct.status != http.StatusBadRequest || code != oai.CodeUpstreamRejected || overWindowOf(t, direct) != 4000 {
			t.Fatalf("n=%d, B alone: %d %s, want 400 upstream_rejected naming over_window 4000", n, direct.status, direct.body)
		}
		if n == 150 && len(direct.body) <= 1024 {
			t.Fatalf("B's body %d bytes, want one past the 1 KiB a wire client keeps", len(direct.body))
		}
		toB := asCtxRow(floorRow(engB, "b", 30, 0, false), serve(t, b), "chat", 200000)
		engA := newUpstream(t, answerSGLang)
		a := newChatRig(t, []backends.Backend{toB, floorRow(engA, "engine-a", 20, 2000, false)}, 4, 1)
		ans := a.post(t, wordsBody("chat", 3000))
		window := 0
		if ans.status == http.StatusBadRequest {
			window = overWindowOf(t, ans)
		}
		if ans.status != http.StatusBadRequest || window != 4000 || engA.hits.Load() != 0 {
			t.Errorf("n=%d (B's body %d bytes): A %d over_window %d, engine-a hits %d; want 400 naming 4000 and engine-a passed over (%.200s)",
				n, len(direct.body), ans.status, window, engA.hits.Load(), ans.body)
		}
	}
}
