package httpx

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/testtree"
)

// String lets the package's tests print a request with %q.
func (r SentRequest) String() string {
	return fmt.Sprintf("%s %s %q cut=%v answer=%+v", r.Method, r.Target, r.Header, r.HeadCut, r.Answer)
}

// heldAnswer serves answer and flushes it, then holds the end of the body
// until the test ends: the last chunk of an answer without a Content-Length
// comes in a write of its own, and no reader of one JSON value waits for it.
func heldAnswer(t *testing.T, answer string) *httptest.Server {
	t.Helper()
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, answer)
		w.(http.Flusher).Flush()
		<-release
	}))
	t.Cleanup(func() {
		close(release)
		srv.Close()
	})
	return srv
}

// TestDecodeAnswerMarksTheCopyWhole: an answer whose JSON value was read to
// its end is whole in the archive, although the server has not ended the
// body yet — also one that does not decode into the caller's type. An
// answer that breaks off, is no JSON or passes the cap is not.
func TestDecodeAnswerMarksTheCopyWhole(t *testing.T) {
	var typeErr *json.UnmarshalTypeError
	var syntax *json.SyntaxError
	for _, c := range []struct {
		name, answer string
		limit        int64
		whole        bool
		check        func(error) bool
	}{
		{"decoded", `{"n":1}` + "\n", 1 << 10, true, func(err error) bool { return err == nil }},
		{"of another type", `{"n":"x"}`, 1 << 10, true, func(err error) bool { return errors.As(err, &typeErr) }},
		{"no JSON", `<html></html>`, 1 << 10, false, func(err error) bool { return errors.As(err, &syntax) }},
		{"over the cap", `{"n":1,"pad":"` + strings.Repeat("x", 64) + `"}`, 16, false, func(err error) bool { return errors.Is(err, ErrResponseTooLarge) }},
	} {
		t.Run(c.name, func(t *testing.T) {
			tap := &fakeTap{}
			withTap(t, tap)
			resp := streamCall(t, heldAnswer(t, c.answer).URL)
			var v struct {
				N int `json:"n"`
			}
			err := DecodeAnswer(resp.Body, c.limit, &v)
			_ = resp.Body.Close()
			if !c.check(err) {
				t.Fatalf("DecodeAnswer: %v", err)
			}
			a := tap.attempts[0]
			if a.complete != c.whole {
				t.Errorf("complete %v, want %v", a.complete, c.whole)
			}
			if c.whole && a.resp.String() != c.answer {
				t.Errorf("the copy is %q, want %q", a.resp.String(), c.answer)
			}
		})
	}
	// An answer the server cuts off in its value is not whole.
	t.Run("cut", func(t *testing.T) {
		tap := &fakeTap{}
		withTap(t, tap)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, `{"n":`)
			w.(http.Flusher).Flush()
			panic(http.ErrAbortHandler)
		}))
		defer srv.Close()
		resp := streamCall(t, srv.URL)
		if err := DecodeAnswer(resp.Body, 1<<10, new(any)); err == nil {
			t.Fatal("a cut answer decoded")
		}
		_ = resp.Body.Close()
		if a := tap.attempts[0]; a.complete {
			t.Error("a cut answer is recorded whole")
		}
	})
	// The end of the body is an end, whatever came before it: an answer with
	// neither a length nor chunks that is cut off in its value ends as a whole
	// one does, with the close of its connection, and an answer that is no
	// JSON was read whole when the read that showed it brought its end along.
	for name, answer := range map[string]string{
		"cut, ended by the close": "HTTP/1.1 200 OK\r\nConnection: close\r\n\r\n{\"n\":",
		"no JSON, with a length":  "HTTP/1.1 200 OK\r\nContent-Length: 13\r\n\r\n<html></html>",
	} {
		t.Run(name, func(t *testing.T) {
			tap := &fakeTap{}
			withTap(t, tap)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				conn, _, err := http.NewResponseController(w).Hijack()
				if err != nil {
					t.Error(err)
					return
				}
				_, _ = io.WriteString(conn, answer)
				_ = conn.Close()
			}))
			defer srv.Close()
			resp := streamCall(t, srv.URL)
			if err := DecodeAnswer(resp.Body, 1<<10, new(any)); err == nil {
				t.Fatal("the answer decoded")
			}
			_ = resp.Body.Close()
			if a := tap.attempts[0]; !a.complete {
				t.Error("the body was read to its end and is not recorded whole")
			}
		})
	}
	// A body the archive does not copy is left as it is.
	AnswerRead(io.NopCloser(strings.NewReader("x")))
}

// TestTheAnnouncedLengthIsTheEnd: a body can give its last announced byte
// without the end of file (net/http's HTTP/1 body gives both at once): the
// answer is whole and reported there, once, before anybody closes it.
func TestTheAnnouncedLengthIsTheEnd(t *testing.T) {
	a := &fakeAttempt{tap: &fakeTap{}}
	b := &tapBody{rc: io.NopCloser(strings.NewReader("abc")), w: &a.resp, at: a, want: 3}
	if n, err := b.Read(make([]byte, 2)); n != 2 || err != nil || a.done {
		t.Fatalf("the first two bytes: %d, %v, reported %v", n, err, a.done)
	}
	if n, err := b.Read(make([]byte, 2)); n != 1 || err != nil {
		t.Fatalf("the last byte: %d, %v; want no end of file with it", n, err)
	}
	if !a.done || !a.complete || a.read != 3 || a.resp.String() != "abc" {
		t.Errorf("after the last byte: reported %v, whole %v, %d B, copy %q", a.done, a.complete, a.read, a.resp.String())
	}
	a.done = false
	if _ = b.Close(); a.done {
		t.Error("the close reported the answer again")
	}
}

// TestTapSentKeepsTheRedirectsAnswer (#698 points 8 and 23): the request a
// redirect answered carries that answer, status and headers; the request
// the attempt's own answer belongs to carries none.
func TestTapSentKeepsTheRedirectsAnswer(t *testing.T) {
	srv := newRawServer(t, func(h rawHead) []byte {
		if h.target == "/v1/old" {
			return []byte("HTTP/1.1 307 Temporary Redirect\r\nLocation: /v1/new\r\nX-Hop: a\r\nX-Hop: b\r\nContent-Length: 0\r\n\r\n")
		}
		return []byte(rawOK)
	})
	tap := &fakeTap{}
	withTap(t, tap)
	body := []byte(`{"messages":[]}`)
	resp, err := DoRetryOnce(PooledClient(), wireRequest(t, srv.url()+"/v1/old", body), body, WireOpenAIChat)
	if err != nil {
		t.Fatal(err)
	}
	readAll(t, resp)
	sent := tap.attempts[0].sent
	if len(sent) != 2 {
		t.Fatalf("Sent holds %q, want two requests", sent)
	}
	want := [][2]string{{"Content-Length", "0"}, {"Location", "/v1/new"}, {"X-Hop", "a"}, {"X-Hop", "b"}}
	if a := sent[0].Answer; a == nil || a.Status != 307 || !slices.Equal(a.Header, want) {
		t.Errorf("the redirecting hop's answer is %+v, want 307 with %q", a, want)
	}
	if sent[1].Answer != nil {
		t.Errorf("the answering hop carries %+v: its answer is the attempt's own", sent[1].Answer)
	}
	for i, s := range sent {
		if s.HeadCut {
			t.Errorf("request %d: its head is marked cut", i)
		}
	}
}

// TestTapSentOfARedirectThatFails: the first request was answered with a
// redirect, the next one got no answer: the attempt fails, and its first
// request still says what it was answered with. A redirect the client
// refuses to follow (another origin) is the attempt's own answer.
func TestTapSentOfARedirectThatFails(t *testing.T) {
	srv := newRawServer(t, func(h rawHead) []byte {
		switch h.target {
		case "/v1/old":
			return []byte("HTTP/1.1 307 Temporary Redirect\r\nLocation: /v1/dead\r\nContent-Length: 0\r\n\r\n")
		case "/v1/away":
			return []byte("HTTP/1.1 307 Temporary Redirect\r\nLocation: http://other.invalid/v1\r\nContent-Length: 0\r\n\r\n")
		}
		return nil // read the request, close without an answer
	})
	tap := &fakeTap{}
	withTap(t, tap)
	body := []byte(`{}`)
	if resp, err := DoRetryOnce(PooledClient(), wireRequest(t, srv.url()+"/v1/old", body), body, WireOpenAIChat); err == nil {
		_ = resp.Body.Close()
		t.Fatal("a dead target answered")
	}
	for i, a := range tap.attempts {
		if a.failed == "" || len(a.sent) < 2 || a.sent[0].Answer == nil || a.sent[0].Answer.Status != 307 || a.sent[len(a.sent)-1].Answer != nil {
			t.Errorf("attempt %d: failed %q sent %q, want the 307 on its first request and no answer on its last", i, a.failed, a.sent)
		}
	}

	tap.attempts = nil
	resp, err := DoRetryOnce(PooledClient(), wireRequest(t, srv.url()+"/v1/away", body), body, WireOpenAIChat)
	if err != nil {
		t.Fatal(err)
	}
	readAll(t, resp)
	if a := tap.attempts[0]; a.status != 307 || len(a.sent) != 1 || a.sent[0].Answer != nil {
		t.Errorf("a refused redirect: status %d sent %q, want the 307 as the attempt's own answer alone", a.status, a.sent)
	}
}

// TestTapSentMarksACutHead (#698 point 22): a backend that answers before
// the request head is written in full leaves a list that lacks the later
// fields, and the list says so. The connection hands the answer over with
// the first write, whose bytes end inside the head, and holds that write
// until the client has returned.
func TestTapSentMarksACutHead(t *testing.T) {
	tap := &fakeTap{}
	withTap(t, tap)
	release := make(chan struct{})
	c := &http.Client{Transport: &http.Transport{DialContext: func(context.Context, string, string) (net.Conn, error) {
		near, far := net.Pipe()
		return &answerFirstConn{Conn: near, far: far, release: release}, nil
	}}}
	body := []byte(`{}`)
	req := wireRequest(t, "http://backend.invalid/v1/chat/completions", body)
	// More than the transport's 4 KiB write buffer: the head goes out in
	// several writes, and the fields after the first one are not traced yet.
	for i := range 64 {
		req.Header.Set(fmt.Sprintf("X-Field-%02d", i), strings.Repeat("v", 200))
	}
	resp, err := DoRetryOnce(c, req, body, WireOpenAIChat)
	if err != nil {
		t.Fatal(err)
	}
	sent := tap.attempts[0].sent
	close(release)
	readAll(t, resp)
	if len(sent) != 1 || !sent[0].HeadCut {
		t.Fatalf("Sent holds %d requests, cut %v: want one with its head marked cut", len(sent), len(sent) == 1 && sent[0].HeadCut)
	}
	if n := len(sent[0].Header); n == 0 || n >= 64 {
		t.Errorf("the list holds %d fields, want a part of them", n)
	}
}

// answerFirstConn answers with the client's first write and lets no write
// return before release.
type answerFirstConn struct {
	net.Conn
	far     net.Conn
	release chan struct{}
	wrote   bool
}

func (c *answerFirstConn) Write(p []byte) (int, error) {
	if !c.wrote {
		c.wrote = true
		go func() { _, _ = c.far.Write([]byte(rawOK)) }()
	}
	<-c.release
	return len(p), nil
}

func (c *answerFirstConn) SetDeadline(time.Time) error { return nil }

// TestTapSentGivesALateFieldToItsRequest: a header field the write loop
// reports after the client went on to the redirect's target stays with the
// request it was written for.
func TestTapSentGivesALateFieldToItsRequest(t *testing.T) {
	var l sentLog
	first := l.begin("POST", "/old")
	first.field("Host", []string{"h:1"})
	first.answered(307, nil)
	second := l.begin("POST", "/new")
	second.field("Host", []string{"h:1"})
	second.headWritten()
	first.field("Late", []string{"x"})
	first.headWritten()
	h2 := l.begin("POST", "/over-http2") // answered before its frame was written: its list is whole all the same
	h2.field(":authority", []string{"h:1"})
	got := l.take(true)
	want := []SentRequest{
		{Method: "POST", Target: "/old", Header: [][2]string{{"Host", "h:1"}, {"Late", "x"}}, Answer: &HopAnswer{Status: 307}},
		{Method: "POST", Target: "/new", Header: [][2]string{{"Host", "h:1"}}},
		{Method: "POST", Target: "/over-http2", Header: [][2]string{{":authority", "h:1"}}},
	}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("got\n\t%v\nwant\n\t%v", got, want)
	}
}

// TestAnswersAreDecodedThroughDecodeAnswer: a file that makes a model call
// (DoRetryOnce) has no JSON decoder of its own: such a reader stops at the
// end of the value without saying so, and its rows say response_complete =
// false whenever the last chunk comes late. A reader in a file that makes no
// call itself is not seen.
func TestAnswersAreDecodedThroughDecodeAnswer(t *testing.T) {
	root := moduleRoot(t)
	callers := 0
	err := testtree.WalkDir(filepath.Join(root, "internal"), func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return err
		}
		src, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if !strings.Contains(string(src), "httpx.DoRetryOnce(httpClients") && !strings.Contains(string(src), "httpx.DoRetryOnce(client") {
			return nil
		}
		callers++
		if strings.Contains(string(src), "json.NewDecoder(") {
			t.Errorf("%s has a JSON decoder beside its model call: read an answer with httpx.DecodeAnswer", path)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if callers < 5 {
		t.Errorf("%d files call DoRetryOnce, want at least the five known ones", callers)
	}
}
