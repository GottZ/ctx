package httpx

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"regexp"
	"sort"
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
// the headers of responseHeaderAllow (values checked and capped) and the
// bytes the caller reads — never the *http.Request or an http.Header, so
// Authorization, a row's extra_headers and the hop stamp cannot reach it
// (an AST census in the archive's package keeps net/http's Request and
// Header out of it).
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
	// Response: the backend answered. It returns the writer the bytes the
	// caller reads from the body are copied into, as the caller reads them;
	// nil copies nothing. A write must not block.
	Response(status int, headers [][2]string) io.Writer
	// Done: the caller closed the body after reading read bytes; complete
	// reports that it read the whole body (EOF, or the announced length).
	Done(read int64, complete bool)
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
// panic in it is recovered and turns recording off for the attempt.
func doTapped(c *http.Client, req *http.Request, body []byte, wire Wire) (*http.Response, error) {
	at := tapBegin(req.Context(), wire, req.URL.Path, body)
	resp, err := c.Do(req) //nolint:gosec // G704: URL from the F3 backend pool (context_backends), admin-gated and validated at write time; tenant rows reach only public hosts and are dialed through ssrfguard (the caller passes Clients.For(b.EgressGuarded()), GHSA 2026-10-31 §3).
	if at == nil {
		return resp, err
	}
	if err != nil {
		safeTap(func() { at.Failed(errKind(err)) })
		return resp, err
	}
	var w io.Writer
	safeTap(func() { w = at.Response(resp.StatusCode, allowedResponseHeaders(resp.Header)) })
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
// close. It reads nothing the caller does not read.
//
// Close may come from another goroutine than Read (a caller that ends a
// stream by closing its body): the counters are atomic, and the tap's own
// writer and Done keep their state under their own lock.
type tapBody struct {
	rc   io.ReadCloser
	w    io.Writer
	at   TapAttempt
	want int64
	read atomic.Int64
	eof  atomic.Bool
	done atomic.Bool
}

func (b *tapBody) Read(p []byte) (int, error) {
	n, err := b.rc.Read(p)
	if n > 0 {
		b.read.Add(int64(n))
		if b.w != nil {
			w := b.w
			safeTap(func() { _, _ = w.Write(p[:n]) })
		}
	}
	if errors.Is(err, io.EOF) {
		b.eof.Store(true)
	}
	return n, err
}

func (b *tapBody) Close() error {
	err := b.rc.Close()
	if b.done.CompareAndSwap(false, true) {
		read := b.read.Load()
		complete := b.eof.Load() || (b.want >= 0 && read == b.want)
		safeTap(func() { b.at.Done(read, complete) })
	}
	return err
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

// responseHeaderAllow are the response headers the archive may hold, each
// with the check its value must pass: the ones ctx itself reads from a model
// backend's answer (the content type, the retry hint of a 429/503, and the
// federation headers fedhop.Observe reads — the peer's instance id and the
// embedding space; not the loop token, which is a proof of the peer). A
// value that fails its check is left out.
var responseHeaderAllow = map[string]*regexp.Regexp{
	"Content-Type":    regexp.MustCompile(`^[\x20-\x7e]{1,128}$`),
	"Retry-After":     regexp.MustCompile(`^[0-9A-Za-z ,:]{1,64}$`),
	"Ctx-Instance":    regexp.MustCompile(`^[0-9a-fA-F-]{36}$`),
	"Ctx-Embed-Space": regexp.MustCompile(`^[0-9A-Za-z._:/@+-]{1,128}$`),
}

// allowedResponseHeaders is the allowlisted part of h, sorted by name: the
// first value of each allowed header that passes its check.
func allowedResponseHeaders(h http.Header) [][2]string {
	var out [][2]string
	for name, re := range responseHeaderAllow {
		v := h.Get(name)
		if v != "" && re.MatchString(v) {
			out = append(out, [2]string{name, v})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i][0] < out[j][0] })
	return out
}
