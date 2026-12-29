//go:build integration

package record_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/callarchive"
	"github.com/GottZ/ctx/internal/callarchive/record"
	"github.com/GottZ/ctx/internal/httpx"
)

// The request headers of the call archive (issue #697) at the writer: what a
// stand-in backend received is in the row, at the level archive.headers
// names when the row is written.
//
//	go test -tags=integration ./internal/callarchive/record/ -run 'TestRecordRequestHeaders|TestRecordHeaderLevel' -count=1 -v

const headerKey = "sk-archive-header-0123456789"

// receivedHead is one request as the stand-in's net/http read it: Host
// (which net/http moves out of the header map) and every other header.
type receivedHead struct {
	host   string
	header http.Header
}

// headerBackend answers every call and keeps the heads it received. release,
// when set, holds each answer until it is closed; arrived is signalled once
// per request before that.
type headerBackend struct {
	srv     *httptest.Server
	mu      sync.Mutex
	heads   []receivedHead
	arrived chan struct{}
	release chan struct{}
}

func newHeaderBackend(t *testing.T, hold bool) *headerBackend {
	t.Helper()
	b := &headerBackend{arrived: make(chan struct{}, 8)}
	if hold {
		b.release = make(chan struct{})
	}
	b.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		b.mu.Lock()
		b.heads = append(b.heads, receivedHead{host: r.Host, header: r.Header.Clone()})
		b.mu.Unlock()
		b.arrived <- struct{}{}
		if b.release != nil {
			<-b.release
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Add("Set-Cookie", "lb=one")
		w.Header().Add("Set-Cookie", "lb=two")
		_, _ = io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"A"}}]}`)
	}))
	t.Cleanup(b.srv.Close)
	return b
}

func (b *headerBackend) received() []receivedHead {
	b.mu.Lock()
	defer b.mu.Unlock()
	return slices.Clone(b.heads)
}

// headerCall makes one call of pipeline guard-verdict over scope with the
// headers a backend row with a key, extra_headers and a hop stamp sends;
// it returns the call's id. On the test's own goroutine: sendHeaderCall is
// for another one.
func headerCall(t *testing.T, client *http.Client, url, scope string) string {
	t.Helper()
	id, err := sendHeaderCall(t, client, url, scope)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// sendHeaderCall is headerCall that hands its error to the caller: t.Fatal
// ends the goroutine it runs on, and a test waiting for that goroutine's
// answer would wait for ever (#698 point 25).
func sendHeaderCall(t *testing.T, client *http.Client, url, scope string) (string, error) {
	t.Helper()
	c := callarchive.NewCall("guard-verdict")
	c.Scopes, c.Sensitivity = []string{scope}, "internal"
	anchor(t, c)
	body := []byte(`{"messages":[{"role":"user","content":"x"}]}`)
	req, err := http.NewRequestWithContext(callarchive.WithCall(context.Background(), c), http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("HTTP-Referer", "https://ctx.example")
	req.Header.Set("X-Title", "ctx")
	req.Header.Set("Ctx-Hop", "v1.token-of-the-hop")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+headerKey)
	req.Header.Set("X-Api-Key", headerKey)
	resp, err := httpx.DoRetryOnce(client, req, body, httpx.WireOpenAIChat)
	if err != nil {
		return "", err
	}
	_, _ = io.ReadAll(resp.Body)
	return c.ID, resp.Body.Close()
}

// headerRow is a row's header columns, decoded.
type headerRow struct {
	retry                bool
	errClass             *string
	level                *string
	request              []sentRow
	requestRaw           []byte
	response             map[string]*[]string
	responseRaw          []byte
	credential, withheld []string
	stored, compressed   int64
}

// sentRow is one request of request_headers, in the writer's field order.
type sentRow struct {
	Method  string       `json:"method"`
	Target  string       `json:"target"`
	Headers [][2]*string `json:"headers"`
}

func (f *fixture) headerRows(t *testing.T, callID string) []headerRow {
	t.Helper()
	rows, err := f.pool.Query(context.Background(), `SELECT retry, error_class, header_level, request_headers, headers,
	    credential_headers, headers_withheld, stored_bytes,
	    coalesce(octet_length(request_z), 0) + coalesce(octet_length(response_z), 0) + coalesce(octet_length(inputs_z), 0)
	  FROM context_call_archive WHERE call_id = $1::uuid ORDER BY created_at, retry`, callID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []headerRow
	for rows.Next() {
		var h headerRow
		if err := rows.Scan(&h.retry, &h.errClass, &h.level, &h.requestRaw, &h.responseRaw, &h.credential, &h.withheld, &h.stored, &h.compressed); err != nil {
			t.Fatal(err)
		}
		if h.requestRaw != nil {
			if err := json.Unmarshal(h.requestRaw, &h.request); err != nil {
				t.Fatal(err)
			}
		}
		if h.responseRaw != nil {
			if err := json.Unmarshal(h.responseRaw, &h.response); err != nil {
				t.Fatal(err)
			}
		}
		out = append(out, h)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// headerBytes is what the writer counts for the two header columns: their
// JSON text as encoding/json writes it (the column's jsonb text differs in
// its spacing and key order).
func (h headerRow) headerBytes(t *testing.T) int64 {
	t.Helper()
	var n int64
	if h.request != nil {
		b, err := json.Marshal(h.request)
		if err != nil {
			t.Fatal(err)
		}
		n += int64(len(b))
	}
	if h.response != nil {
		b, err := json.Marshal(h.response)
		if err != nil {
			t.Fatal(err)
		}
		n += int64(len(b))
	}
	return n
}

// fields is one request's header fields as name -> values (nil for a
// value left out), in their order per name.
func (s sentRow) fields() map[string][]*string {
	m := map[string][]*string{}
	for _, f := range s.Headers {
		m[*f[0]] = append(m[*f[0]], f[1])
	}
	return m
}

// sameAsReceived compares one recorded request with what the backend
// received: every header with every value, byte for byte, and nothing else.
// withheld names the headers whose value must be null instead.
func sameAsReceived(t *testing.T, what string, s sentRow, got receivedHead, withheld map[string]bool) {
	t.Helper()
	want := map[string][]string{"Host": {got.host}}
	for k, vs := range got.header {
		want[k] = vs
	}
	rec := s.fields()
	if len(rec) != len(want) {
		t.Errorf("%s: the row holds %d header names, the backend received %d:\n\t%v\n\t%v", what, len(rec), len(want), keys(rec), keys(want))
	}
	for name, vs := range want {
		r := rec[name]
		if len(r) != len(vs) {
			t.Errorf("%s: %s has %d values in the row, %d received", what, name, len(r), len(vs))
			continue
		}
		for i, v := range vs {
			switch {
			case withheld[name] && r[i] != nil:
				t.Errorf("%s: %s = %q in the row, want its value left out", what, name, *r[i])
			case !withheld[name] && (r[i] == nil || *r[i] != v):
				t.Errorf("%s: %s = %v in the row, %q received", what, name, r[i], v)
			}
		}
	}
}

func keys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

// TestRecordRequestHeadersAtEachLevel (#697): a stand-in backend reads its
// request heads. At all the row holds every header it received, byte for
// byte — the Authorization and x-api-key values, the row's extra headers and
// the hop stamp included — and the response's Set-Cookie with both values,
// and names the credential-carrying headers. At no-credentials every header
// is there with the values of the credential-carrying ones left out (null)
// and named; the key is in no column. At none there is no header, and the
// level is in the row. stored_bytes counts the headers' JSON text.
func TestRecordRequestHeadersAtEachLevel(t *testing.T) {
	f := newFixture(t, record.Options{})
	a := f.tenant(t, "arch-h", "arch-h1")
	f.setPolicy(func(p *record.Policy) { p.Tenants = map[string]bool{a: true} })
	b := newHeaderBackend(t, false)
	creds := []string{"Authorization", "Set-Cookie", "X-Api-Key"}
	for i, level := range []string{"all", "no-credentials", "none"} {
		f.setPolicy(func(p *record.Policy) { p.Headers = level })
		id := headerCall(t, http.DefaultClient, b.srv.URL+"/v1/chat/completions", "arch-h1")
		f.settle(t)
		rows := f.headerRows(t, id)
		if len(rows) != 1 {
			t.Fatalf("%s: %d rows, want 1", level, len(rows))
		}
		h := rows[0]
		got := b.received()[i]
		if h.level == nil || *h.level != level {
			t.Errorf("%s: header_level %q", level, deref(h.level))
		}
		if h.stored != h.compressed+h.headerBytes(t) {
			t.Errorf("%s: stored_bytes %d, want the compressed columns %d and the headers' JSON %d", level, h.stored, h.compressed, h.headerBytes(t))
		}
		switch level {
		case "all":
			if len(h.request) != 1 || h.request[0].Method != "POST" || h.request[0].Target != "/v1/chat/completions" {
				t.Fatalf("all: request_headers %s", h.requestRaw)
			}
			sameAsReceived(t, level, h.request[0], got, nil)
			if v := h.request[0].fields()["Authorization"]; len(v) != 1 || v[0] == nil || *v[0] != "Bearer "+headerKey {
				t.Errorf("all: Authorization %v, want the key as sent", v)
			}
			if sc := h.response["Set-Cookie"]; sc == nil || !slices.Equal(*sc, []string{"lb=one", "lb=two"}) {
				t.Errorf("all: Set-Cookie %v", sc)
			}
			if !slices.Equal(h.credential, creds) || h.withheld != nil {
				t.Errorf("all: credential_headers %v headers_withheld %v, want %v and none", h.credential, h.withheld, creds)
			}
		case "no-credentials":
			if len(h.request) != 1 {
				t.Fatalf("no-credentials: request_headers %s", h.requestRaw)
			}
			sameAsReceived(t, level, h.request[0], got, map[string]bool{"Authorization": true, "X-Api-Key": true})
			if sc, ok := h.response["Set-Cookie"]; !ok || sc != nil {
				t.Errorf("no-credentials: Set-Cookie %v, want the name with its value left out", sc)
			}
			if !slices.Equal(h.withheld, creds) || h.credential != nil {
				t.Errorf("no-credentials: headers_withheld %v credential_headers %v, want %v and none", h.withheld, h.credential, creds)
			}
			if bytes.Contains(h.requestRaw, []byte(headerKey)) || bytes.Contains(h.responseRaw, []byte("lb=")) {
				t.Error("no-credentials: a left-out value is in the row")
			}
		case "none":
			if h.requestRaw != nil || h.responseRaw != nil || h.credential != nil || h.withheld != nil {
				t.Errorf("none: request_headers %s headers %s credential %v withheld %v, want none", h.requestRaw, h.responseRaw, h.credential, h.withheld)
			}
		}
	}
}

// TestRecordHeaderLevelOfTheWrite (#697): the level is the one archive.headers
// names when the writer writes the row, not the one of the call's start —
// switched while the backend holds the answer, the row carries the new level
// and what it keeps.
func TestRecordHeaderLevelOfTheWrite(t *testing.T) {
	f := newFixture(t, record.Options{})
	a := f.tenant(t, "arch-l", "arch-l1")
	f.setPolicy(func(p *record.Policy) { p.Tenants = map[string]bool{a: true} })
	for _, c := range []struct{ from, to string }{{"all", "none"}, {"none", "all"}, {"all", "no-credentials"}} {
		b := newHeaderBackend(t, true)
		f.setPolicy(func(p *record.Policy) { p.Headers = c.from })
		type sent struct {
			id  string
			err error
		}
		done := make(chan sent, 1)
		go func() {
			id, err := sendHeaderCall(t, http.DefaultClient, b.srv.URL+"/v1/chat/completions", "arch-l1")
			done <- sent{id, err}
		}()
		select {
		case <-b.arrived:
		case s := <-done:
			t.Fatalf("the call ended before its answer: %v", s.err)
		case <-time.After(10 * time.Second):
			t.Fatal("the call did not reach the backend")
		}
		f.setPolicy(func(p *record.Policy) { p.Headers = c.to })
		close(b.release)
		call := <-done
		if call.err != nil {
			t.Fatal(call.err)
		}
		f.settle(t)
		rows := f.headerRows(t, call.id)
		if len(rows) != 1 {
			t.Fatalf("%s -> %s: %d rows, want 1", c.from, c.to, len(rows))
		}
		if rows[0].level == nil || *rows[0].level != c.to {
			t.Fatalf("%s -> %s: level %q, want the level of the write", c.from, c.to, deref(rows[0].level))
		}
		h := rows[0]
		switch c.to {
		case "none":
			if h.requestRaw != nil || h.responseRaw != nil {
				t.Errorf("%s -> none: headers kept", c.from)
			}
		case "all":
			if len(h.request) != 1 {
				t.Fatalf("%s -> all: request_headers %s", c.from, h.requestRaw)
			}
			sameAsReceived(t, c.from+" -> all", h.request[0], b.received()[0], nil)
		case "no-credentials":
			if len(h.request) != 1 || !slices.Contains(h.withheld, "Authorization") || bytes.Contains(h.requestRaw, []byte(headerKey)) {
				t.Errorf("%s -> no-credentials: withheld %v request %s", c.from, h.withheld, h.requestRaw)
			}
		}
	}
}

// TestRecordHeaderLevelOfAQueuedRow (#697): the level is read when the
// writer writes the row, not when the attempt ended. While the tenant's run
// gate is held both rows wait for it, the second at the latest in the queue;
// the level switched meanwhile is the level they are written at.
func TestRecordHeaderLevelOfAQueuedRow(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t, record.Options{Slots: 1})
	a := f.tenant(t, "arch-q", "arch-q1")
	f.setPolicy(func(p *record.Policy) { p.Tenants = map[string]bool{a: true}; p.Headers = "all" })
	b := newHeaderBackend(t, false)
	gate, err := f.pool.Begin(ctx) //nolint:forbidigo // test: the tenant's run gate held open on purpose
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = gate.Rollback(ctx) }()
	if _, err := gate.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext('ctx:run-tenant'), hashtext($1::uuid::text))`, a); err != nil {
		t.Fatal(err)
	}
	first := headerCall(t, http.DefaultClient, b.srv.URL+"/v1/chat/completions", "arch-q1")
	second := headerCall(t, http.DefaultClient, b.srv.URL+"/v1/chat/completions", "arch-q1")
	// Both attempts ended under all, and their rows wait.
	f.setPolicy(func(p *record.Policy) { p.Headers = "none" })
	// No row is being tried right now: each reads the settings again.
	waitFor(t, 10*time.Second, "both rows aside", func() bool { return record.ParkedForTest(f.rec) == 2 })
	if err := gate.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	f.settle(t)
	for i, id := range []string{first, second} {
		rows := f.headerRows(t, id)
		if len(rows) != 1 {
			t.Fatalf("call %d: %d rows, want 1", i+1, len(rows))
		}
		if deref(rows[0].level) != "none" || rows[0].requestRaw != nil || rows[0].responseRaw != nil {
			t.Errorf("row %d: level %q request_headers %s headers %s, want the level of the write (none) and no header",
				i+1, deref(rows[0].level), rows[0].requestRaw, rows[0].responseRaw)
		}
	}
}

// tryCounter sets X-Try to the number of its call below the tap's own
// transport: each physical request carries its own value.
type tryCounter struct {
	rt http.RoundTripper
	n  atomic.Int32
}

func (c *tryCounter) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("X-Try", strconv.Itoa(int(c.n.Add(1))))
	return c.rt.RoundTrip(r)
}

// TestRecordRequestHeadersOfTheRetry (#697): httpx's retry after a transport
// error is a second row, and each row holds the request of its own attempt —
// the second row the second request's headers.
func TestRecordRequestHeadersOfTheRetry(t *testing.T) {
	f := newFixture(t, record.Options{})
	a := f.tenant(t, "arch-r", "arch-r1")
	f.setPolicy(func(p *record.Policy) { p.Tenants = map[string]bool{a: true} })
	var hits atomic.Int32
	var mu sync.Mutex
	var heads []receivedHead
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		mu.Lock()
		heads = append(heads, receivedHead{host: r.Host, header: r.Header.Clone()})
		mu.Unlock()
		if hits.Add(1) == 1 {
			conn, _, _ := w.(http.Hijacker).Hijack()
			_ = conn.Close()
			return
		}
		_, _ = io.WriteString(w, `{}`)
	}))
	defer srv.Close()
	client := &http.Client{Transport: &tryCounter{rt: &http.Transport{DisableKeepAlives: true}}}
	id := headerCall(t, client, srv.URL+"/api/chat", "arch-r1")
	f.settle(t)
	rows := f.headerRows(t, id)
	if len(rows) != 2 || len(heads) != 2 {
		t.Fatalf("%d rows, %d requests received; want 2 and 2", len(rows), len(heads))
	}
	for i, h := range rows {
		if h.retry != (i == 1) || (i == 0) != (h.errClass != nil) {
			t.Errorf("row %d: retry %v error_class %v", i, h.retry, h.errClass)
		}
		if len(h.request) != 1 {
			t.Fatalf("row %d: request_headers %s", i, h.requestRaw)
		}
		sameAsReceived(t, "row "+strconv.Itoa(i), h.request[0], heads[i], nil)
		if v := h.request[0].fields()["X-Try"]; len(v) != 1 || *v[0] != strconv.Itoa(i+1) {
			t.Errorf("row %d: X-Try %v, want %d (the request of its attempt)", i, v, i+1)
		}
	}
}

// TestRecordRequestHeadersOfARedirect (#697): a same-origin redirect the pool
// client follows is one row; it holds both requests with what the backend
// received for each.
func TestRecordRequestHeadersOfARedirect(t *testing.T) {
	f := newFixture(t, record.Options{})
	a := f.tenant(t, "arch-d", "arch-d1")
	f.setPolicy(func(p *record.Policy) { p.Tenants = map[string]bool{a: true} })
	var mu sync.Mutex
	var heads []receivedHead
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		mu.Lock()
		heads = append(heads, receivedHead{host: r.Host, header: r.Header.Clone()})
		mu.Unlock()
		if r.URL.Path == "/v1/old" {
			http.Redirect(w, r, "/v1/new", http.StatusTemporaryRedirect)
			return
		}
		_, _ = io.WriteString(w, `{}`)
	}))
	defer srv.Close()
	id := headerCall(t, httpx.PooledClient(), srv.URL+"/v1/old", "arch-d1")
	f.settle(t)
	rows := f.headerRows(t, id)
	if len(rows) != 1 || len(rows[0].request) != 2 || len(heads) != 2 {
		t.Fatalf("%d rows; want one row with two requests (%d received)", len(rows), len(heads))
	}
	for i, target := range []string{"/v1/old", "/v1/new"} {
		s := rows[0].request[i]
		if s.Method != "POST" || s.Target != target {
			t.Errorf("request %d: %s %s, want POST %s", i, s.Method, s.Target, target)
		}
		sameAsReceived(t, "request "+strconv.Itoa(i), s, heads[i], nil)
	}
	if !strings.Contains(string(rows[0].requestRaw), headerKey) {
		t.Error("the key of the requests is not in the row at all")
	}
}

func deref(s *string) string {
	if s == nil {
		return "<NULL>"
	}
	return *s
}
