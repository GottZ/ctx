package httpx

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"sort"
	"sync"
	"sync/atomic"
)

// Wire names the kind of model call a DoRetryOnce caller makes: the wire
// protocol and the operation, as the call archive records it (issue #677,
// design ENTWURF §E2). Every caller of DoRetryOnce names its own; the
// compiler asks each new one.
type Wire string

// The wires of the ten DoRetryOnce callers (TestDoRetryOnceCallersNameAWire
// lists them).
const (
	WireOllamaChat        Wire = "ollama-chat"
	WireOpenAIChat        Wire = "openai-chat"
	WireOpenAIChatStream  Wire = "openai-chat-stream"
	WireOpenAIChatRaw     Wire = "openai-chat-raw"
	WireOpenAIChatRawStrm Wire = "openai-chat-raw-stream"
	WireAnthropic         Wire = "anthropic"
	WireAnthropicStream   Wire = "anthropic-stream"
	WireOllamaEmbed       Wire = "ollama-embed"
	WireOpenAIEmbed       Wire = "openai-embed"
	WireRerank            Wire = "rerank"
)

// Tap is what DoRetryOnce reports each physical attempt of a model call to
// (the call archive, issue #677). Its signature is narrow on purpose: it
// receives the wire, the URL path and the request body, then the status,
// every response header as it came (responseHeaders, as name/value pairs),
// the bytes the caller reads and the requests the attempt wrote with every
// header field as it went on the wire (SentRequest, issue #697: the
// Authorization, a row's extra_headers and the hop stamp included) — as
// name/value pairs, never the *http.Request or an http.Header (an AST census
// in the archive's package keeps net/http's Request and Header out of it).
type Tap interface {
	// Begin is called before an attempt goes out; nil records nothing.
	// body is the caller's request body: the tap reads it, and may keep it
	// after the call returned (its writer compresses it later), so neither
	// side writes to it or reuses its buffer.
	Begin(ctx context.Context, wire Wire, path string, body []byte) TapAttempt
}

// TapAttempt is one recorded attempt (Tap.Begin).
type TapAttempt interface {
	// Failed: the attempt got no response; kind names the transport error
	// without its text (errKind).
	Failed(kind string)
	// Response: the backend answered; headers are all of its response
	// headers (responseHeaders). It returns the writer the bytes the
	// caller reads from the body are copied into, as the caller reads them;
	// nil copies nothing. A write must not block.
	Response(status int, headers [][2]string) io.Writer
	// Done: the caller read read bytes and reads no more. complete reports
	// that it read the whole answer: the end of the body, the announced
	// length, or the end its reader found in the answer itself (StreamEnded,
	// AnswerRead); it comes at that end. Without one it comes with the close
	// of the body, and complete is false. Called once.
	Done(read int64, complete bool)
	// Sent: the requests the attempt wrote, in order (SentRequest) — one,
	// or one per hop of a followed redirect and per write the transport
	// repeated on another connection; none when nothing was written (a
	// dial that failed). Called once, right before Response or Failed: the
	// client returned, a request whose head was still being written then says
	// so (SentRequest.HeadCut), and the tap holds the headers before the
	// response copy starts.
	Sent(requests []SentRequest)
}

// tapHolder lets an atomic.Pointer carry an interface value.
type tapHolder struct{ t Tap }

var installedTap atomic.Pointer[tapHolder]

// SetTap installs the tap every DoRetryOnce reports to (nil removes it).
// ctxd installs the call archive's recorder once at boot.
func SetTap(t Tap) {
	if t == nil {
		installedTap.Store(nil)
		return
	}
	installedTap.Store(&tapHolder{t: t})
}

func currentTap() Tap {
	if h := installedTap.Load(); h != nil {
		return h.t
	}
	return nil
}

// doTapped is one physical attempt: c.Do with the tap around it. The tap
// can neither fail nor delay the call beyond its own non-blocking work: a
// panic in it is recovered and turns recording off for the attempt. An
// admitted attempt goes out with a sentLog: a client copy whose transport
// opens an entry for each request it is handed (a followed redirect's hop
// included), with a trace that collects every header field net/http writes
// for it.
func doTapped(c *http.Client, req *http.Request, body []byte, wire Wire) (*http.Response, error) {
	at := tapBegin(req.Context(), wire, req.URL.Path, body)
	var sent *sentLog
	if at != nil {
		sent = &sentLog{}
		c = sent.client(c)
	}
	resp, err := c.Do(req) //nolint:gosec // G704: URL from the F3 backend pool (context_backends), admin-gated and validated at write time; tenant rows reach only public hosts and are dialed through ssrfguard (the caller passes Clients.For(b.EgressGuarded()), GHSA 2026-10-31 §3).
	if at == nil {
		return resp, err
	}
	reqs := sent.take(err == nil)
	safeTap(func() { at.Sent(reqs) })
	if err != nil {
		safeTap(func() { at.Failed(errKind(err)) })
		return resp, err
	}
	var w io.Writer
	safeTap(func() { w = at.Response(resp.StatusCode, responseHeaders(resp.Header)) })
	resp.Body = &tapBody{rc: resp.Body, w: w, at: at, want: resp.ContentLength}
	return resp, nil
}

func tapBegin(ctx context.Context, wire Wire, path string, body []byte) (at TapAttempt) {
	t := currentTap()
	if t == nil {
		return nil
	}
	safeTap(func() { at = t.Begin(ctx, wire, path, body) }) //nolint:forbidigo // Tap.Begin starts a recorded attempt, not a transaction.
	return at
}

// safeTap runs f and swallows a panic: recording never fails a call.
func safeTap(f func()) {
	defer func() {
		if p := recover(); p != nil {
			slog.Error("httpx: call archive tap panicked; the call goes on without it", "panic", p)
		}
	}()
	f()
}

// tapBody copies what the caller reads into the tap's writer and reports the
// end: where the caller had read the whole answer, or the close before that.
// It reads nothing the caller does not read.
//
// Close may come from another goroutine than Read (a caller that ends a
// stream by closing its body). The close is where the caller stopped
// reading: a read and its copy are one step under the body's lock, and Close
// reports, under the same lock, exactly the bytes copied before it — the
// bytes of a read that returns after the close (the caller had stopped) are
// neither counted nor copied. The lock is never held while the read itself
// waits on the connection, so a Close that ends a stuck read is never kept
// waiting by it.
type tapBody struct {
	rc   io.ReadCloser
	w    io.Writer
	at   TapAttempt
	want int64

	mu   sync.Mutex
	read int64
	done bool // reported (Done): nothing after it is counted or copied
}

// report tells the tap that the caller has read what it reads of the answer,
// once: whole, or the bytes the server announced. Under b.mu.
func (b *tapBody) report(whole bool) {
	if b.done {
		return
	}
	b.done = true
	read, complete := b.read, whole || b.read == b.want
	safeTap(func() { b.at.Done(read, complete) })
}

// tapReadHook is a test seam between a read of the body and its copy (none
// in production).
var tapReadHook atomic.Pointer[func()]

func (b *tapBody) Read(p []byte) (int, error) {
	n, err := b.rc.Read(p)
	if h := tapReadHook.Load(); h != nil {
		(*h)()
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.done {
		return n, err
	}
	if n > 0 {
		b.read += int64(n)
		if b.w != nil {
			w := b.w
			safeTap(func() { _, _ = w.Write(p[:n]) })
		}
	}
	if errors.Is(err, io.EOF) || b.read == b.want {
		b.report(true)
	}
	return n, err
}

func (b *tapBody) Close() error {
	err := b.rc.Close()
	b.mu.Lock()
	defer b.mu.Unlock()
	b.report(false)
	return err
}

// StreamEnded tells the call archive's copy of body that its caller read a
// stream to the event that ends it (an SSE stream's [DONE], the Messages
// API's message_stop, or its end of file after the stop reason): the copy
// holds the whole stream although the caller stopped reading there, without
// waiting for the end of the body behind it. A server sends that end in its
// own write after the last frame, so whether a read reached it before the
// caller stopped depends on the timing of the two writes; without this
// call such a row would say response_complete = false at random. The
// bytes behind the end event that the caller did not read are not in the
// copy. A body the archive does not copy is left as it is.
func StreamEnded(body io.Reader) { answerEnded(body) }

// AnswerRead is StreamEnded for an answer that is one JSON value: its caller
// read the value to its end (DecodeAnswer, embed's raw answer) and stops
// there. The copy holds the answer up to the end of the value, and the bytes
// behind it only as far as the last read brought them along. body is the
// response's body, not a reader around it (CapBody). A caller that reads to
// the end of the body has nothing to say.
func AnswerRead(body io.Reader) { answerEnded(body) }

func answerEnded(body io.Reader) {
	if b, ok := body.(*tapBody); ok {
		b.mu.Lock()
		b.report(true)
		b.mu.Unlock()
	}
}

// errKind names a transport error for the archive without its text (the
// text of a broken response can quote the request): the transient kinds of
// transientKind, a cancel, a deadline, else "transport".
func errKind(err error) string {
	switch {
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case IsTransientNetErr(err):
		return transientKind(err)
	}
	return "transport"
}

// responseHeaders is every header of the answer as it came, for the archive:
// the names as net/http keeps them (canonical), sorted, each with all its
// values in the order they came — two equal answers give equal lists.
// Nothing is left out and no value is checked or cut.
func responseHeaders(h http.Header) [][2]string {
	names := make([]string, 0, len(h))
	for name := range h {
		names = append(names, name)
	}
	sort.Strings(names)
	var out [][2]string
	for _, name := range names {
		for _, v := range h[name] {
			out = append(out, [2]string{name, v})
		}
	}
	return out
}
