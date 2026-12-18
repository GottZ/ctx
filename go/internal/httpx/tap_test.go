package httpx

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
)

// fakeTap records what DoRetryOnce reports, as the call archive would.
type fakeTap struct {
	mu       sync.Mutex
	attempts []*fakeAttempt
	panicAt  string
}

type fakeAttempt struct {
	tap      *fakeTap
	wire     Wire
	path     string
	body     []byte
	failed   string
	status   int
	headers  [][2]string
	resp     bytes.Buffer
	read     int64
	complete bool
	done     bool
	sent     []SentRequest
	sentN    int // calls of Sent
	// sentAtResponse and sentAtFailed are sentN when Response or Failed came.
	sentAtResponse, sentAtFailed int
}

func (t *fakeTap) Begin(_ context.Context, wire Wire, path string, body []byte) TapAttempt {
	if t.panicAt == "begin" {
		panic("tap begin")
	}
	a := &fakeAttempt{tap: t, wire: wire, path: path, body: append([]byte(nil), body...)}
	t.mu.Lock()
	t.attempts = append(t.attempts, a)
	t.mu.Unlock()
	return a
}

func (a *fakeAttempt) Failed(kind string) { a.failed, a.sentAtFailed = kind, a.sentN }

func (a *fakeAttempt) Response(status int, headers [][2]string) io.Writer {
	if a.tap.panicAt == "response" {
		panic("tap response")
	}
	a.status, a.headers, a.sentAtResponse = status, headers, a.sentN
	return writerFunc(func(p []byte) (int, error) {
		if a.tap.panicAt == "write" {
			panic("tap write")
		}
		return a.resp.Write(p)
	})
}

func (a *fakeAttempt) Done(read int64, complete bool) {
	a.read, a.complete, a.done = read, complete, true
}

func (a *fakeAttempt) Sent(reqs []SentRequest) {
	a.sent = reqs
	a.sentN++
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }

func withTap(t *testing.T, tap Tap) {
	t.Helper()
	SetTap(tap)
	t.Cleanup(func() { SetTap(nil) })
}

// sglangAnswer is a synthetic answer in the shape SGLang gives a thinking
// decide call: reasoning_content, a visible letter, and logprobs.content with
// 20 alternatives per position, the trace's tokens closed by "</think>".
func sglangAnswer() []byte {
	type alt struct {
		Token   string  `json:"token"`
		Logprob float64 `json:"logprob"`
	}
	type pos struct {
		Token       string  `json:"token"`
		Logprob     float64 `json:"logprob"`
		TopLogprobs []alt   `json:"top_logprobs"`
	}
	var content []pos
	for i, tok := range []string{"Die", " Blöcke", " sind", " gleich", ".", "</think>", "\n\n", "A"} {
		p := pos{Token: tok, Logprob: -0.01 * float64(i)}
		for j := 0; j < 20; j++ {
			p.TopLogprobs = append(p.TopLogprobs, alt{Token: string(rune('A' + j)), Logprob: -float64(j)})
		}
		content = append(content, p)
	}
	b, _ := json.Marshal(map[string]any{
		"id": "synthetic", "object": "chat.completion", "model": "synthetic-model",
		"choices": []any{map[string]any{
			"index": 0, "finish_reason": "stop",
			"message":  map[string]any{"role": "assistant", "content": "A", "reasoning_content": "Die Blöcke sind gleich."},
			"logprobs": map[string]any{"content": content},
		}},
		"usage": map[string]any{"prompt_tokens": 100, "completion_tokens": 8},
	})
	return b
}

// TestTapByteEquality is acceptance 1 of #677 at the hook: the archived
// request is the body the backend received, the archived answer the bytes
// it sent, read the way chatOpenAI reads it (a JSON decoder over CapBody).
func TestTapByteEquality(t *testing.T) {
	answer := sglangAnswer()
	var received []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		received, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(answer)
	}))
	defer srv.Close()
	tap := &fakeTap{}
	withTap(t, tap)

	body := []byte(`{"model":"m","messages":[{"role":"user","content":"Urteil:"}],"logprobs":true,"top_logprobs":20}`)
	resp, err := DoRetryOnce(srv.Client(), newReq(t, context.Background(), srv.URL+"/v1/chat/completions", body), body, WireOpenAIChat)
	if err != nil {
		t.Fatal(err)
	}
	var decoded map[string]any
	if err := json.NewDecoder(CapBody(resp.Body, MaxResponseBytes)).Decode(&decoded); err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()

	if len(tap.attempts) != 1 {
		t.Fatalf("attempts = %d, want 1", len(tap.attempts))
	}
	a := tap.attempts[0]
	if a.wire != WireOpenAIChat || a.path != "/v1/chat/completions" {
		t.Errorf("wire %q path %q", a.wire, a.path)
	}
	if !bytes.Equal(a.body, received) {
		t.Errorf("archived request differs from the body the backend received")
	}
	if !bytes.Equal(a.resp.Bytes(), answer) {
		t.Errorf("archived answer (%d B) differs from the bytes sent (%d B)", a.resp.Len(), len(answer))
	}
	if !a.done || !a.complete || a.status != 200 {
		t.Errorf("done %v complete %v status %d, want true true 200", a.done, a.complete, a.status)
	}
}

// TestTapErrorBodyAsRead: for a 400 the archive holds exactly the 1 KiB the
// caller read (chatOpenAI's io.LimitReader), and says it is not the whole.
func TestTapErrorBodyAsRead(t *testing.T) {
	long := bytes.Repeat([]byte("x"), 5000)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write(long)
	}))
	defer srv.Close()
	tap := &fakeTap{}
	withTap(t, tap)
	body := []byte(`{}`)
	resp, err := DoRetryOnce(srv.Client(), newReq(t, context.Background(), srv.URL, body), body, WireOpenAIChat)
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
	_ = resp.Body.Close()
	a := tap.attempts[0]
	if a.status != 400 || a.resp.Len() != 1024 || !bytes.Equal(a.resp.Bytes(), got) {
		t.Errorf("status %d archived %d B (equal to read: %v), want 400 and the 1024 B read", a.status, a.resp.Len(), bytes.Equal(a.resp.Bytes(), got))
	}
	if a.complete {
		t.Error("an error body read in part is marked complete")
	}
}

// TestTapPassesEveryResponseHeader: every response header reaches the tap
// as it came — headers no list names, the key a backend echoes, a value
// with a tab, a header set twice with both values in their order — sorted
// by name, so two equal answers give equal lists. The request's headers
// come separately (Sent, tap_sent_test.go).
func TestTapPassesEveryResponseHeader(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Date", "Thu, 17 Dec 2026 12:00:00 GMT")
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Retry-After", "3")
		w.Header().Set("Ctx-Loop-Token", "secret-proof")
		w.Header().Add("Set-Cookie", "s=1")
		w.Header().Add("Set-Cookie", "t=2")
		w.Header().Set("X-Echo-Auth", r.Header.Get("Authorization"))
		w.Header().Set("Ctx-Embed-Space", "bad value\twith tab")
		_, _ = io.WriteString(w, "{}")
	}))
	defer srv.Close()
	tap := &fakeTap{}
	withTap(t, tap)
	for range 2 {
		body := []byte(`{}`)
		req := newReq(t, context.Background(), srv.URL, body)
		req.Header.Set("Authorization", "Bearer sk-archive-test-secret")
		resp, err := DoRetryOnce(srv.Client(), req, body, WireOpenAIChat)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.ReadAll(resp.Body)
		_ = resp.Body.Close()
	}
	want := [][2]string{
		{"Content-Length", "2"},
		{"Content-Type", "application/json"},
		{"Ctx-Embed-Space", "bad value\twith tab"},
		{"Ctx-Loop-Token", "secret-proof"},
		{"Date", "Thu, 17 Dec 2026 12:00:00 GMT"},
		{"Retry-After", "3"},
		{"Set-Cookie", "s=1"},
		{"Set-Cookie", "t=2"},
		{"X-Echo-Auth", "Bearer sk-archive-test-secret"},
	}
	if len(tap.attempts) != 2 {
		t.Fatalf("%d attempts, want 2", len(tap.attempts))
	}
	for i, a := range tap.attempts {
		if !slices.Equal(a.headers, want) {
			t.Errorf("attempt %d: headers %q, want %q", i, a.headers, want)
		}
	}
}

// TestTapNeverFailsTheCall: a tap that panics at any step leaves the call
// with the answer it gets without one.
func TestTapNeverFailsTheCall(t *testing.T) {
	answer := sglangAnswer()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(answer)
	}))
	defer srv.Close()
	for _, at := range []string{"begin", "response", "write"} {
		t.Run(at, func(t *testing.T) {
			withTap(t, &fakeTap{panicAt: at})
			body := []byte(`{}`)
			resp, err := DoRetryOnce(srv.Client(), newReq(t, context.Background(), srv.URL, body), body, WireOpenAIChat)
			if err != nil {
				t.Fatal(err)
			}
			got, err := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if err != nil || !bytes.Equal(got, answer) {
				t.Errorf("read %d B err %v, want the answer unchanged", len(got), err)
			}
		})
	}
}

// TestTapRetryIsTwoAttempts: httpx's retry after a transport error is a
// second attempt; the first reports the failure without its text.
func TestTapRetryIsTwoAttempts(t *testing.T) {
	var hits atomic.Int64
	srv := httptest.NewServer(resetNTimes(1, &hits))
	defer srv.Close()
	tap := &fakeTap{}
	withTap(t, tap)
	c := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}
	body := []byte(`{"x":1}`)
	resp, err := DoRetryOnce(c, newReq(t, context.Background(), srv.URL, body), body, WireOllamaChat)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if len(tap.attempts) != 2 {
		t.Fatalf("attempts = %d, want 2", len(tap.attempts))
	}
	if tap.attempts[0].failed == "" || tap.attempts[0].status != 0 {
		t.Errorf("first attempt failed=%q status=%d, want a kind and no status", tap.attempts[0].failed, tap.attempts[0].status)
	}
	if tap.attempts[1].status != 200 || tap.attempts[1].resp.String() != "ok" {
		t.Errorf("second attempt status %d body %q", tap.attempts[1].status, tap.attempts[1].resp.String())
	}
}
