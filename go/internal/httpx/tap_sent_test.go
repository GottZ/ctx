package httpx

import (
	"bufio"
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/GottZ/ctx/internal/testrefused"
)

// The request headers of the call archive (issue #697): what the tap gets
// as an attempt's SentRequest list is what the backend received, byte for
// byte — the stand-in below reads its request heads off the TCP connection
// itself, so neither side's net/http parsing stands between the record and
// the bytes.

// rawHead is one request as the raw stand-in read it: the request line's
// method and target, and every header line in the order it came, split at
// the first ": " and kept byte for byte.
type rawHead struct {
	conn           int
	method, target string
	fields         [][2]string
}

// rawServer is an HTTP/1.1 stand-in on a bare TCP listener. answer decides
// per request what to write back; nil closes the connection without an
// answer (a transport error for the client). Connections are kept alive.
type rawServer struct {
	ln     net.Listener
	mu     sync.Mutex
	heads  []rawHead
	open   []net.Conn
	conns  atomic.Int32
	answer func(h rawHead) []byte
}

func newRawServer(t *testing.T, answer func(h rawHead) []byte) *rawServer {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s := &rawServer{ln: ln, answer: answer}
	var wg sync.WaitGroup
	t.Cleanup(func() {
		_ = ln.Close()
		s.mu.Lock()
		for _, c := range s.open {
			_ = c.Close() // a kept-alive connection waits for the next request
		}
		s.mu.Unlock()
		wg.Wait()
	})
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			n := int(s.conns.Add(1))
			s.mu.Lock()
			s.open = append(s.open, c)
			s.mu.Unlock()
			wg.Add(1)
			go func() {
				defer wg.Done()
				s.serve(c, n)
			}()
		}
	}()
	return s
}

func (s *rawServer) url() string { return "http://" + s.ln.Addr().String() }

func (s *rawServer) serve(c net.Conn, conn int) {
	defer func() { _ = c.Close() }()
	br := bufio.NewReader(c)
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			return
		}
		parts := strings.SplitN(strings.TrimSuffix(line, "\r\n"), " ", 3)
		if len(parts) != 3 {
			return
		}
		h := rawHead{conn: conn, method: parts[0], target: parts[1]}
		length := 0
		for {
			l, err := br.ReadString('\n')
			if err != nil {
				return
			}
			l = strings.TrimSuffix(l, "\r\n")
			if l == "" {
				break
			}
			name, value, ok := strings.Cut(l, ": ")
			if !ok {
				return
			}
			h.fields = append(h.fields, [2]string{name, value})
			if name == "Content-Length" {
				length, _ = strconv.Atoi(value)
			}
		}
		if _, err := io.CopyN(io.Discard, br, int64(length)); err != nil {
			return
		}
		s.mu.Lock()
		s.heads = append(s.heads, h)
		s.mu.Unlock()
		out := s.answer(h)
		if out == nil {
			return
		}
		if _, err := c.Write(out); err != nil {
			return
		}
	}
}

func (s *rawServer) received() []rawHead {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.heads)
}

const rawOK = "HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Length: 2\r\n\r\n{}"

func asSent(h rawHead) SentRequest {
	return SentRequest{Method: h.method, Target: h.target, Header: h.fields}
}

// wireRequest is a request in the shape of chatOpenAI's: a row's
// extra_headers, one of them set twice, the hop stamp, the core headers.
func wireRequest(t *testing.T, url string, body []byte) *http.Request {
	t.Helper()
	req := newReq(t, context.Background(), url, body)
	req.Header.Set("HTTP-Referer", "https://ctx.example")
	req.Header.Set("X-Title", "ctx archive test")
	req.Header.Add("X-Twice", "first")
	req.Header.Add("X-Twice", "second")
	req.Header.Set("Ctx-Hop", "v1.hop-token-for-the-test")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer sk-archive-request-header-0123")
	return req
}

func readAll(t *testing.T, resp *http.Response) {
	t.Helper()
	_, _ = io.ReadAll(resp.Body)
	_ = resp.Body.Close()
}

// TestTapSentIsTheWire: over HTTP/1.1 and TCP, the one request of an
// attempt reaches the tap as the backend received it — the method and
// target of the request line, every header line in its order with its name
// and value byte for byte: the Authorization value, the row's headers, a
// header set twice with both values, and what net/http writes itself (Host,
// User-Agent, Content-Length, Accept-Encoding). Two equal requests give
// equal lists. Sent comes once, before Response.
func TestTapSentIsTheWire(t *testing.T) {
	srv := newRawServer(t, func(rawHead) []byte { return []byte(rawOK) })
	tap := &fakeTap{}
	withTap(t, tap)
	c := PooledClient()
	for range 2 {
		body := []byte(`{"messages":[]}`)
		resp, err := DoRetryOnce(c, wireRequest(t, srv.url()+"/v1/chat/completions?x=1", body), body, WireOpenAIChat)
		if err != nil {
			t.Fatal(err)
		}
		readAll(t, resp)
	}
	got := srv.received()
	if len(got) != 2 || len(tap.attempts) != 2 {
		t.Fatalf("received %d requests, the tap %d attempts; want 2 and 2", len(got), len(tap.attempts))
	}
	for i, a := range tap.attempts {
		if a.sentN != 1 || len(a.sent) != 1 || a.sentAtResponse != 1 {
			t.Fatalf("attempt %d: Sent called %d times (%d before Response) with %d requests, want once before Response with 1", i, a.sentN, a.sentAtResponse, len(a.sent))
		}
		if want := asSent(got[i]); !sentEqual(a.sent[0], want) {
			t.Errorf("attempt %d: the tap got\n\t%q\nthe backend received\n\t%q", i, a.sent[0], want)
		}
	}
	names := map[string]bool{}
	for _, f := range got[0].fields {
		names[f[0]] = true
	}
	for _, n := range []string{"Host", "User-Agent", "Content-Length", "Accept-Encoding", "Authorization", "Ctx-Hop", "X-Title", "X-Twice"} {
		if !names[n] {
			t.Errorf("the backend did not receive %s — the test would prove less than it says (%q)", n, got[0].fields)
		}
	}
	if got[0].target != "/v1/chat/completions?x=1" {
		t.Errorf("target %q", got[0].target)
	}
	if !sentEqual(tap.attempts[0].sent[0], tap.attempts[1].sent[0]) {
		t.Error("two equal requests gave different lists")
	}
}

func sentEqual(a, b SentRequest) bool {
	return a.Method == b.Method && a.Target == b.Target && slices.Equal(a.Header, b.Header)
}

// TestTapSentFollowsTheRedirect: a same-origin 307 the pool client follows
// is one attempt with two requests — the first path and the one that
// answered, each with the headers the backend received for it.
func TestTapSentFollowsTheRedirect(t *testing.T) {
	srv := newRawServer(t, func(h rawHead) []byte {
		if h.target == "/v1/old" {
			return []byte("HTTP/1.1 307 Temporary Redirect\r\nLocation: /v1/new\r\nContent-Length: 0\r\n\r\n")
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
	got := srv.received()
	if len(got) != 2 || got[1].target != "/v1/new" {
		t.Fatalf("the backend received %d requests (%v), want /v1/old then /v1/new", len(got), got)
	}
	if len(tap.attempts) != 1 {
		t.Fatalf("%d attempts, want 1 (a followed redirect is one attempt)", len(tap.attempts))
	}
	a := tap.attempts[0]
	if len(a.sent) != 2 {
		t.Fatalf("Sent holds %d requests, want 2: %q", len(a.sent), a.sent)
	}
	for i := range got {
		if want := asSent(got[i]); !sentEqual(a.sent[i], want) {
			t.Errorf("request %d: the tap got\n\t%q\nthe backend received\n\t%q", i, a.sent[i], want)
		}
	}
	if a.path != "/v1/old" || a.status != 200 {
		t.Errorf("path %q status %d", a.path, a.status)
	}
}

// tryCounter stands for whatever changes a header between two writes of a
// request: it sets X-Try to the number of its call, below the tap's own
// transport, so each physical request carries its own value.
type tryCounter struct {
	rt http.RoundTripper
	n  atomic.Int32
}

func (c *tryCounter) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("X-Try", strconv.Itoa(int(c.n.Add(1))))
	return c.rt.RoundTrip(r)
}

// TestTapSentOnTheRetry: DoRetryOnce's retry after a transport error is a
// second attempt, and each attempt holds the request it wrote — the first
// the request the backend dropped, the second the one it answered.
func TestTapSentOnTheRetry(t *testing.T) {
	srv := newRawServer(t, func(h rawHead) []byte {
		if h.conn == 1 {
			return nil // read the request, close without an answer
		}
		return []byte(rawOK)
	})
	tap := &fakeTap{}
	withTap(t, tap)
	c := &http.Client{Transport: &tryCounter{rt: &http.Transport{DisableKeepAlives: true}}}
	body := []byte(`{"x":1}`)
	resp, err := DoRetryOnce(c, wireRequest(t, srv.url()+"/api/chat", body), body, WireOllamaChat)
	if err != nil {
		t.Fatal(err)
	}
	readAll(t, resp)
	got := srv.received()
	if len(got) != 2 || len(tap.attempts) != 2 {
		t.Fatalf("received %d, attempts %d; want 2 and 2", len(got), len(tap.attempts))
	}
	for i, a := range tap.attempts {
		if len(a.sent) != 1 || !sentEqual(a.sent[0], asSent(got[i])) {
			t.Errorf("attempt %d: the tap got %q, the backend received %q", i, a.sent, got[i].fields)
		}
		if v := headerValue(a.sent, "X-Try"); v != strconv.Itoa(i+1) {
			t.Errorf("attempt %d: X-Try %q, want %d (the request of this attempt)", i, v, i+1)
		}
	}
	if tap.attempts[0].failed == "" || tap.attempts[0].sentN != 1 || tap.attempts[0].sentAtFailed != 1 {
		t.Errorf("first attempt: failed %q, Sent called %d times (%d before Failed)", tap.attempts[0].failed, tap.attempts[0].sentN, tap.attempts[0].sentAtFailed)
	}
}

func headerValue(reqs []SentRequest, name string) string {
	for _, r := range reqs {
		for _, f := range r.Header {
			if f[0] == name {
				return f[1]
			}
		}
	}
	return ""
}

// TestTapSentNothingWithoutAWrite: a dial that fails writes nothing — the
// attempt reports no request.
func TestTapSentNothingWithoutAWrite(t *testing.T) {
	tap := &fakeTap{}
	withTap(t, tap)
	body := []byte(`{}`)
	if _, err := DoRetryOnce(PooledClient(), newReq(t, context.Background(), testrefused.URL(t)+"/x", body), body, WireOpenAIChat); err == nil {
		t.Fatal("a closed port answered")
	}
	if len(tap.attempts) != 1 || tap.attempts[0].sentN != 1 || len(tap.attempts[0].sent) != 0 || tap.attempts[0].failed == "" {
		t.Fatalf("attempts %d, want one failed attempt with Sent called once and empty", len(tap.attempts))
	}
}

// TestSentLogSplitsARepeatedWrite: the transport's own retry of a request
// on another connection (a reused connection that died under it) writes
// the head again inside one hand-over to the transport; the log gives each
// write its own entry. The first field of a head is always Host (HTTP/1.1)
// or :authority (HTTP/2).
func TestSentLogSplitsARepeatedWrite(t *testing.T) {
	var l sentLog
	h := l.begin("POST", "/v1/chat/completions")
	for range 2 {
		h.field("Host", []string{"h:1"})
		h.field("User-Agent", []string{"Go-http-client/1.1"})
	}
	next := l.begin("POST", "/v1/next")
	next.field(":authority", []string{"h:1"})
	next.field(":method", []string{"POST"})
	next.field(":authority", []string{"h:1"})
	got := l.take(true)
	want := []SentRequest{
		{Method: "POST", Target: "/v1/chat/completions", Header: [][2]string{{"Host", "h:1"}, {"User-Agent", "Go-http-client/1.1"}}},
		{Method: "POST", Target: "/v1/chat/completions", Header: [][2]string{{"Host", "h:1"}, {"User-Agent", "Go-http-client/1.1"}}},
		{Method: "POST", Target: "/v1/next", Header: [][2]string{{":authority", "h:1"}, {":method", "POST"}}},
		{Method: "POST", Target: "/v1/next", Header: [][2]string{{":authority", "h:1"}}},
	}
	if len(got) != len(want) {
		t.Fatalf("%d entries %q, want %d", len(got), got, len(want))
	}
	for i := range want {
		if !sentEqual(got[i], want[i]) {
			t.Errorf("entry %d: %q, want %q", i, got[i], want[i])
		}
	}
	next.field("Late", []string{"x"})
	if again := l.take(true); len(again) != 0 {
		t.Errorf("a field after take reached a later take: %q", again)
	}
}

// TestTapSentOverHTTP2: over HTTP/2 (TLS, the pool clients negotiate it
// with a backend that offers it) the tap gets the HEADERS frame's fields:
// the pseudo-header fields first, then every other field the backend
// received with its value — sorted by name, because net/http writes them
// from a map in no fixed order, so two equal requests give equal lists.
func TestTapSentOverHTTP2(t *testing.T) {
	type got struct {
		proto, host, method, uri string
		header                   http.Header
	}
	var mu sync.Mutex
	var recv []got
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		mu.Lock()
		recv = append(recv, got{r.Proto, r.Host, r.Method, r.URL.RequestURI(), r.Header.Clone()})
		mu.Unlock()
		_, _ = io.WriteString(w, "{}")
	}))
	srv.EnableHTTP2 = true
	srv.StartTLS()
	defer srv.Close()
	tap := &fakeTap{}
	withTap(t, tap)
	for range 2 {
		body := []byte(`{"messages":[]}`)
		req := wireRequest(t, srv.URL+"/v1/chat/completions", body)
		for _, n := range []string{"Zeta", "Alpha", "Mu", "Beta", "Omega", "Kappa", "Gamma", "Delta", "Epsilon"} {
			req.Header.Set("X-"+n, strings.ToLower(n))
		}
		resp, err := DoRetryOnce(srv.Client(), req, body, WireAnthropic)
		if err != nil {
			t.Fatal(err)
		}
		readAll(t, resp)
	}
	if len(recv) != 2 || recv[0].proto != "HTTP/2.0" {
		t.Fatalf("received %d requests over %q, want 2 over HTTP/2.0", len(recv), recv[0].proto)
	}
	for i, a := range tap.attempts {
		if len(a.sent) != 1 {
			t.Fatalf("attempt %d: %d requests", i, len(a.sent))
		}
		s := a.sent[0]
		wantPseudo := [][2]string{{":authority", recv[i].host}, {":method", recv[i].method}, {":path", recv[i].uri}, {":scheme", "https"}}
		if len(s.Header) < 4 || !slices.Equal(s.Header[:4], wantPseudo) {
			t.Errorf("attempt %d: pseudo-header fields %q, want %q", i, s.Header[:min(4, len(s.Header))], wantPseudo)
		}
		rest := s.Header[4:]
		if !slices.IsSortedFunc(rest, func(x, y [2]string) int { return strings.Compare(x[0], y[0]) }) {
			t.Errorf("attempt %d: the fields after the pseudo-header fields are not sorted: %q", i, rest)
		}
		// Every field the backend received, with its values in order, and
		// nothing else.
		recvd := map[string][]string{}
		for k, vs := range recv[i].header {
			recvd[strings.ToLower(k)] = vs
		}
		sentm := map[string][]string{}
		for _, f := range rest {
			sentm[f[0]] = append(sentm[f[0]], f[1])
		}
		if len(sentm) != len(recvd) {
			t.Errorf("attempt %d: the tap got %d names, the backend received %d:\n\t%q\n\t%q", i, len(sentm), len(recvd), sentm, recvd)
		}
		for k, vs := range recvd {
			if !slices.Equal(sentm[k], vs) {
				t.Errorf("attempt %d: %s = %q in the tap, %q received", i, k, sentm[k], vs)
			}
		}
		if s.Method != "POST" || s.Target != "/v1/chat/completions" {
			t.Errorf("attempt %d: %s %s", i, s.Method, s.Target)
		}
	}
	if !sentEqual(tap.attempts[0].sent[0], tap.attempts[1].sent[0]) {
		t.Error("two equal requests over HTTP/2 gave different lists")
	}
}
