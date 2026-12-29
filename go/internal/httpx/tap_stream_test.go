package httpx

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// heldStream serves frames, then the stream's end event, and then holds the
// body open until the test ends: a server's end of the body comes in its own
// write after the last frame, and a reader that stops at the end event does
// not wait for it.
func heldStream(t *testing.T, frames ...string) (*httptest.Server, []byte) {
	t.Helper()
	release := make(chan struct{})
	var sent bytes.Buffer
	for _, f := range frames {
		sent.WriteString(f)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		for _, f := range frames {
			_, _ = io.WriteString(w, f)
			w.(http.Flusher).Flush()
		}
		<-release
	}))
	t.Cleanup(func() {
		close(release)
		srv.Close()
	})
	return srv, sent.Bytes()
}

func streamCall(t *testing.T, url string) *http.Response {
	t.Helper()
	body := []byte(`{"stream":true}`)
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	resp, err := DoRetryOnce(http.DefaultClient, req, body, WireOpenAIChatStream)
	if err != nil {
		t.Fatal(err)
	}
	return resp
}

// readToDone reads lines until the [DONE] event, as an SSE reader does.
func readToDone(t *testing.T, r io.Reader) {
	t.Helper()
	br := bufio.NewReader(r)
	for {
		line, err := br.ReadString('\n')
		if strings.TrimSpace(line) == "data: [DONE]" {
			return
		}
		if err != nil {
			t.Fatalf("stream ended before [DONE]: %v", err)
		}
	}
}

// TestStreamEndedMarksTheCopyWhole (#680 layer 2): a reader that read a
// stream to its end event and says so leaves a row whose copy is whole —
// although the server holds the body open behind the event and the reader
// never read an end of file — with every byte the server sent. Without the
// word the row says the copy is not whole, as for a reader that stopped
// early.
func TestStreamEndedMarksTheCopyWhole(t *testing.T) {
	frames := []string{"data: {\"a\":1}\n\n", ": comment\n\n", "data: {\"b\":2}\n\n", "data: [DONE]\n\n"}
	for _, ended := range []bool{true, false} {
		tap := &fakeTap{}
		withTap(t, tap)
		srv, sent := heldStream(t, frames...)
		resp := streamCall(t, srv.URL)
		readToDone(t, resp.Body)
		if ended {
			StreamEnded(resp.Body)
		}
		_ = resp.Body.Close()
		if len(tap.attempts) != 1 {
			t.Fatalf("%d attempts", len(tap.attempts))
		}
		a := tap.attempts[0]
		if !a.done || a.complete != ended {
			t.Errorf("ended %v: done %v complete %v, want complete %v", ended, a.done, a.complete, ended)
		}
		if !bytes.Equal(a.resp.Bytes(), sent) || a.read != int64(len(sent)) {
			t.Errorf("ended %v: copy %q (read %d), want the %d bytes sent", ended, a.resp.Bytes(), a.read, len(sent))
		}
	}
	// A body the archive does not copy is left as it is.
	StreamEnded(io.NopCloser(strings.NewReader("x")))
}

// TestCloseDuringARead (#680 layer 2, a break point between a read and its
// copy): a caller that closes the body from another goroutine while a read
// of it has returned from the connection and not been copied yet stopped
// reading there — the row holds exactly the bytes copied before the close,
// with that count, and the read still hands the caller its bytes: the
// stream itself is not touched. The body's lock is free at that point (a
// read that held it from before it waited on the connection would keep the
// close waiting for as long as the read waits); a held one fails the test
// here, before the close that would wait for it.
func TestCloseDuringARead(t *testing.T) {
	tap := &fakeTap{}
	withTap(t, tap)
	first, second := "data: {\"a\":1}\n\n", "data: {\"b\":2}\n\n"
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, first)
		w.(http.Flusher).Flush()
		<-release
		_, _ = io.WriteString(w, second)
		w.(http.Flusher).Flush()
	}))
	defer srv.Close()
	resp := streamCall(t, srv.URL)
	buf := make([]byte, 4096)
	n, err := resp.Body.Read(buf)
	if err != nil || string(buf[:n]) != first {
		t.Fatalf("first read %q, %v", buf[:n], err)
	}
	closed := make(chan struct{})
	body := resp.Body.(*tapBody)
	hook := func() {
		if !body.mu.TryLock() {
			t.Error("the read holds the body's lock before its copy: a close would wait for the read")
			return
		}
		body.mu.Unlock()
		go func() {
			_ = resp.Body.Close()
			close(closed)
		}()
		<-closed
	}
	tapReadHook.Store(&hook)
	defer tapReadHook.Store(nil)
	close(release)
	n, _ = resp.Body.Read(buf)
	if string(buf[:n]) != second {
		t.Errorf("the read after the close gave the caller %q, want %q", buf[:n], second)
	}
	a := tap.attempts[0]
	if !a.done || a.complete || a.read != int64(len(first)) || a.resp.String() != first {
		t.Errorf("done %v complete %v read %d copy %q, want the %d bytes copied before the close, not whole",
			a.done, a.complete, a.read, a.resp.String(), len(first))
	}
}

// TestCloseEndsAWaitingRead (#680 layer 2): a close from another goroutine
// ends a read that waits for bytes that do not come, and the row says what
// was read before. That holds because the close closes the connection before
// it takes the body's lock; whether the waiting read holds that lock does not
// show here (TestCloseDuringARead).
func TestCloseEndsAWaitingRead(t *testing.T) {
	tap := &fakeTap{}
	withTap(t, tap)
	srv, sent := heldStream(t, "data: {\"a\":1}\n\n")
	resp := streamCall(t, srv.URL)
	buf := make([]byte, 4096)
	if n, err := resp.Body.Read(buf); err != nil || n != len(sent) {
		t.Fatalf("first read %d, %v", n, err)
	}
	readErr := make(chan error, 1)
	go func() {
		_, err := resp.Body.Read(buf)
		readErr <- err
	}()
	_ = resp.Body.Close()
	if err := <-readErr; err == nil || errors.Is(err, io.EOF) {
		t.Errorf("the read after the close ended with %v, want an error", err)
	}
	a := tap.attempts[0]
	if !a.done || a.complete || a.read != int64(len(sent)) {
		t.Errorf("done %v complete %v read %d, want %d bytes, not whole", a.done, a.complete, a.read, len(sent))
	}
}
