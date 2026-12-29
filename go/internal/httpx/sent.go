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
	// HeadCut: the client returned before net/http had written the head in
	// full — a backend that answered before it read the request, or a
	// connection that died under the write —, so Header lacks the fields
	// after the last one it holds (#698 point 22). HTTP/1.1 only: over HTTP/2
	// every field is reported before the frame that carries them is written.
	HeadCut bool
	// Answer is what the backend answered this request with when that answer
	// is not the attempt's own: the redirect the client followed to the next
	// request (or refused to follow, for an attempt that failed on it). nil
	// for the request the attempt's answer belongs to, and for one without
	// an answer (#698 point 23).
	Answer *HopAnswer
}

// HopAnswer is the status and every header (responseHeaders) of a redirect
// the client followed. Its body is read by nobody: the client closes it.
type HopAnswer struct {
	Status int
	Header [][2]string
}

// sentLog collects the requests one attempt writes. The trace hooks run on
// the transport's own goroutines (HTTP/1.1's write loop, HTTP/2's stream
// writer), the request boundaries on the caller's: everything is under mu,
// and take ends the log when the client returned — a hook that fires after
// it (a backend that answers before it read the request, and a write loop
// that lags behind that answer) changes nothing that was handed on, and the
// entry it would have filled says so (SentRequest.HeadCut).
type sentLog struct {
	mu    sync.Mutex
	reqs  []*sentEntry
	taken bool
}

// sentEntry is one request of the log; whole once its head was written.
type sentEntry struct {
	SentRequest
	whole bool
}

// sentHop is one request the client hands to its transport: the first one,
// and each hop of a followed redirect. Each has a trace of its own, so a
// field the write loop reports late lands on the request it belongs to.
type sentHop struct {
	log *sentLog
	cur *sentEntry // the hop's last write, under log.mu
}

// begin opens the entry of one request the client hands to its transport.
func (l *sentLog) begin(method, target string) *sentHop {
	h := &sentHop{log: l, cur: &sentEntry{SentRequest: SentRequest{Method: method, Target: target}}}
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.taken {
		l.reqs = append(l.reqs, h.cur)
	}
	return h
}

// field appends one written header field. The first field of a request on
// the wire is always Host (HTTP/1.1) or :authority (HTTP/2): one that comes
// while the open entry already holds fields is the same request written
// again on another connection (the transport's own retry of a request on a
// reused connection that died), and gets an entry of its own.
func (h *sentHop) field(name string, values []string) {
	l := h.log
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.taken {
		return
	}
	if (name == "Host" || name == ":authority") && len(h.cur.Header) > 0 {
		h.cur = &sentEntry{SentRequest: SentRequest{Method: h.cur.Method, Target: h.cur.Target}}
		l.reqs = append(l.reqs, h.cur)
	}
	for _, v := range values {
		h.cur.Header = append(h.cur.Header, [2]string{name, v})
	}
}

// headWritten marks the hop's last write as written in full.
func (h *sentHop) headWritten() {
	h.log.mu.Lock()
	defer h.log.mu.Unlock()
	if !h.log.taken {
		h.cur.whole = true
	}
}

// answered keeps the redirect the hop's request was answered with.
func (h *sentHop) answered(status int, header [][2]string) {
	h.log.mu.Lock()
	defer h.log.mu.Unlock()
	if !h.log.taken {
		h.cur.Answer = &HopAnswer{Status: status, Header: header}
	}
}

// take ends the log and returns the requests that wrote at least one header
// field (a request whose connection never came wrote nothing), each HTTP/2
// list in its fixed order (SentRequest). answered: the client returned an
// answer, which is the last request's and the attempt's own.
func (l *sentLog) take(answered bool) []SentRequest {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.taken = true
	if n := len(l.reqs); answered && n > 0 {
		l.reqs[n-1].Answer = nil
	}
	var out []SentRequest
	for _, r := range l.reqs {
		if len(r.Header) == 0 {
			continue
		}
		if strings.HasPrefix(r.Header[0][0], ":") {
			sortHTTP2Fields(r.Header) // HTTP/2: the list is whole, whether or not its frame is
		} else {
			r.HeadCut = !r.whole
		}
		out = append(out, r.SentRequest)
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

// client returns a copy of c whose transport opens an entry for every
// request it is handed: the client calls it once per hop, so a followed
// redirect's request gets its method and target, its own header fields and
// the redirect's answer. The copy shares c's transport, its pools and its
// redirect rule.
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

// RoundTrip hands r on with the hop's trace in its context, composed with
// one the caller put there (httptrace.WithClientTrace).
func (t sentLogTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	h := t.log.begin(r.Method, r.URL.RequestURI())
	resp, err := t.rt.RoundTrip(r.WithContext(httptrace.WithClientTrace(r.Context(), &httptrace.ClientTrace{
		WroteHeaderField: h.field,
		WroteHeaders:     h.headWritten,
	})))
	if err == nil && resp.StatusCode/100 == 3 {
		h.answered(resp.StatusCode, responseHeaders(resp.Header))
	}
	return resp, err
}
