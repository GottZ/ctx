package httpx

import (
	"net/http"
	"net/http/httptrace"
	"slices"
	"strings"
	"sync"
)

// SentRequest is one physical request of an attempt as it went on the wire
// (the call archive, issue #697): its method, its request target (the path
// and query of the request line, URL.RequestURI) and every header field
// net/http wrote for it, as name/value pairs. The fields are what the caller
// set — a backend row's extra_headers, the key from api_key_ref, the hop
// stamp, the protocol headers of the wire — and what net/http writes itself:
// Host, User-Agent, Content-Length, Accept-Encoding, Connection, and on
// HTTP/2 the pseudo-header fields (:authority, :method, :path, :scheme).
//
// The names and values are those net/http handed to the wire
// (httptrace.ClientTrace.WroteHeaderField): on HTTP/1.1 the names as
// written, in the order written — net/http writes Host, User-Agent and the
// framing headers (Content-Length, Transfer-Encoding) first, then the
// request's own headers sorted by name, then what the transport adds itself
// (Accept-Encoding, Connection), so two equal requests write equal lists;
// on HTTP/2 the lower-case names of the HEADERS frame, the pseudo-header
// fields first in their order and the other fields sorted by name, since
// net/http writes those from a map in no fixed order. A header set more
// than once appears once per value, in the order of its values.
type SentRequest struct {
	Method string
	Target string
	Header [][2]string
}

// sentLog collects the requests one attempt writes. The trace hooks run on
// the transport's own goroutines (HTTP/1.1's write loop, HTTP/2's stream
// writer), the request boundaries on the caller's: everything is under mu,
// and take ends the log when the client returned — a hook that fires after
// it (a backend that answers before it read the request, and a write loop
// that lags behind that answer) changes nothing that was handed on.
type sentLog struct {
	mu    sync.Mutex
	reqs  []SentRequest
	taken bool
}

// begin opens the entry of one request the client hands to its transport:
// the first one, and each hop of a followed redirect.
func (l *sentLog) begin(method, target string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.taken {
		return
	}
	l.reqs = append(l.reqs, SentRequest{Method: method, Target: target})
}

// field appends one written header field. The first field of a request on
// the wire is always Host (HTTP/1.1) or :authority (HTTP/2): one that comes
// while the open entry already holds fields is the same request written
// again on another connection (the transport's own retry of a request on a
// reused connection that died), and gets an entry of its own.
func (l *sentLog) field(name string, values []string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.taken {
		return
	}
	if len(l.reqs) == 0 {
		l.reqs = append(l.reqs, SentRequest{})
	}
	cur := &l.reqs[len(l.reqs)-1]
	if (name == "Host" || name == ":authority") && len(cur.Header) > 0 {
		l.reqs = append(l.reqs, SentRequest{Method: cur.Method, Target: cur.Target})
		cur = &l.reqs[len(l.reqs)-1]
	}
	for _, v := range values {
		cur.Header = append(cur.Header, [2]string{name, v})
	}
}

// take ends the log and returns the requests that wrote at least one header
// field (a request whose connection never came wrote nothing), each HTTP/2
// list in its fixed order (SentRequest).
func (l *sentLog) take() []SentRequest {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.taken = true
	var out []SentRequest
	for _, r := range l.reqs {
		if len(r.Header) == 0 {
			continue
		}
		if strings.HasPrefix(r.Header[0][0], ":") {
			sortHTTP2Fields(r.Header)
		}
		out = append(out, r)
	}
	l.reqs = nil
	return out
}

// sortHTTP2Fields puts the pseudo-header fields first, in the order they
// were written, and the other fields after them sorted by name; the values
// of one name keep their order (a stable sort).
func sortHTTP2Fields(h [][2]string) {
	slices.SortStableFunc(h, func(a, b [2]string) int {
		pa, pb := strings.HasPrefix(a[0], ":"), strings.HasPrefix(b[0], ":")
		switch {
		case pa && pb:
			return 0
		case pa:
			return -1
		case pb:
			return 1
		}
		return strings.Compare(a[0], b[0])
	})
}

// request returns req carrying the log's trace in its context; the trace is
// composed with one the caller put there (httptrace.WithClientTrace).
func (l *sentLog) request(req *http.Request) *http.Request {
	return req.WithContext(httptrace.WithClientTrace(req.Context(), &httptrace.ClientTrace{
		WroteHeaderField: l.field,
	}))
}

// client returns a copy of c whose transport opens an entry for every
// request it is handed: the client calls it once per hop, so a followed
// redirect's request gets its method and target. The copy shares c's
// transport, its pools and its redirect rule.
func (l *sentLog) client(c *http.Client) *http.Client {
	cc := *c
	rt := c.Transport
	if rt == nil {
		rt = http.DefaultTransport
	}
	cc.Transport = sentLogTransport{rt: rt, log: l}
	return &cc
}

type sentLogTransport struct {
	rt  http.RoundTripper
	log *sentLog
}

func (t sentLogTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	t.log.begin(r.Method, r.URL.RequestURI())
	return t.rt.RoundTrip(r)
}
