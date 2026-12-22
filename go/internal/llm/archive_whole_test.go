package llm

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/httpx"
)

// wholeTap is an httpx.Tap that keeps each attempt's copy and what Done said
// of it.
type wholeTap struct {
	mu       sync.Mutex
	attempts []*wholeAttempt
}

type wholeAttempt struct {
	copied         bytes.Buffer
	done, complete bool
}

func (w *wholeTap) Begin(context.Context, httpx.Wire, string, []byte) httpx.TapAttempt {
	a := &wholeAttempt{}
	w.mu.Lock()
	w.attempts = append(w.attempts, a)
	w.mu.Unlock()
	return a
}

func (*wholeAttempt) Failed(string)                         {}
func (*wholeAttempt) Sent([]httpx.SentRequest)              {}
func (a *wholeAttempt) Response(int, [][2]string) io.Writer { return &a.copied }
func (a *wholeAttempt) Done(_ int64, complete bool)         { a.done, a.complete = true, complete }

// TestEveryAnswerReaderMarksItsCopyWhole: an answer without a Content-Length
// ends with a chunk of its own, which the server writes after the last data.
// Each reader of a chat answer stops at the end of the answer itself — the
// JSON value, the stream's end event, the provider's error event — and the
// archive's copy is whole then, whether or not the last chunk has come. The
// server here holds it back until the reader returned, so a reader that does
// not say so is red in every run (before, in the runs where the two writes
// came apart: about 3 in 100 on the loopback).
func TestEveryAnswerReaderMarksItsCopyWhole(t *testing.T) {
	const openAI = `{"choices":[{"message":{"role":"assistant","content":"A"},"finish_reason":"stop"}]}`
	const errEvent = "data: {\"error\":{\"code\":502,\"message\":\"upstream\"}}\n\n"
	stream := func(row backends.Backend) error {
		_, err := ChatStreamBackend(context.Background(), row, "m", []ChatMsg{{Role: "user", Content: "q"}}, nil, Options{NumPredict: 5, NumCtx: 100000}, 5*time.Second, nil)
		return err
	}
	relay := func(row backends.Backend) error {
		_, err := ChatRawStream(context.Background(), row, []byte(`{"stream":true}`), 5*time.Second, 0, func([]byte) error { return nil })
		return err
	}
	chat := func(row backends.Backend) error {
		_, err := Chat(context.Background(), row, "sys", "user", Options{NumPredict: 5, NumCtx: 100000}, 5*time.Second)
		return err
	}
	for _, c := range []struct {
		name     string
		protocol backends.Protocol
		answer   string
		call     func(backends.Backend) error
		wantErr  bool
	}{
		{"ollama chat", backends.ProtocolOllama, `{"message":{"role":"assistant","content":"A"},"done":true}`, chat, false},
		{"openai chat", backends.ProtocolOpenAI, openAI, chat, false},
		{"openai chat of another shape", backends.ProtocolOpenAI, `{"choices":"none"}`, chat, true},
		{"anthropic chat", backends.ProtocolAnthropic, anthropicRespOK, chat, false},
		{"openai stream, error event", backends.ProtocolOpenAI, errEvent, stream, true},
		{"relayed stream, error event", backends.ProtocolOpenAI, errEvent, relay, true},
		{"anthropic stream, error event", backends.ProtocolAnthropic,
			"event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"overloaded_error\",\"message\":\"m\"}}\n\n", stream, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			tap := &wholeTap{}
			httpx.SetTap(tap)
			t.Cleanup(func() { httpx.SetTap(nil) })
			release := make(chan struct{})
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = io.WriteString(w, c.answer)
				w.(http.Flusher).Flush()
				<-release
			}))
			defer srv.Close()
			defer close(release)
			row := backends.Backend{Name: "held", Host: srv.URL, Protocol: c.protocol, ProviderClass: backends.ProviderGeneric,
				ModelMap: map[string]backends.ModelSpec{"default": {Model: "m"}}}
			if err := c.call(row); (err != nil) != c.wantErr {
				t.Fatalf("err %v, want one: %v", err, c.wantErr)
			}
			tap.mu.Lock()
			defer tap.mu.Unlock()
			if len(tap.attempts) != 1 || !tap.attempts[0].done {
				t.Fatalf("%d attempts at the tap, want one that ended", len(tap.attempts))
			}
			a := tap.attempts[0]
			if a.copied.String() != c.answer {
				t.Fatalf("the copy is %q, want %q", a.copied.String(), c.answer)
			}
			if !a.complete {
				t.Error("the copy holds the whole answer and is recorded as not whole")
			}
		})
	}
}
