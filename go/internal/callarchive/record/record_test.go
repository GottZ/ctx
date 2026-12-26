package record

import (
	"bytes"
	"context"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/callarchive"
	"github.com/GottZ/ctx/internal/httpx"
	"github.com/GottZ/ctx/internal/testtree"
)

// TestArchiveHoldsNoRequestOrHeader is the AST census of #677 (ENTWURF §E2):
// no file of the call archive's packages names net/http's Request, Header
// or Response. The tap's signature gives the recorder the wire, the path,
// the body, the status, the response headers, the bytes read and the header
// fields each request wrote (httpx.SentRequest, #697) — as name/value pairs,
// never the request or an http.Header, so what the archive keeps is what
// went on the wire and nothing a later change of the request could add. A
// file that names one of them is red here.
func TestArchiveHoldsNoRequestOrHeader(t *testing.T) {
	root := filepath.Join("..") // internal/callarchive
	fset := token.NewFileSet()
	forbidden := map[string]bool{"Request": true, "Header": true, "Response": true}
	var hits []string
	files := 0
	err := testtree.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return err
		}
		f, perr := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
		if perr != nil {
			return perr
		}
		files++
		httpName := ""
		for _, imp := range f.Imports {
			if imp.Path.Value == `"net/http"` {
				httpName = "http"
				if imp.Name != nil {
					httpName = imp.Name.Name
				}
			}
		}
		if httpName == "" {
			return nil
		}
		ast.Inspect(f, func(n ast.Node) bool {
			sel, ok := n.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			if x, ok := sel.X.(*ast.Ident); ok && x.Name == httpName && forbidden[sel.Sel.Name] {
				hits = append(hits, fset.Position(sel.Pos()).String()+": http."+sel.Sel.Name)
			}
			return true
		})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if files < 3 {
		t.Fatalf("census read %d files — it lost its anchor", files)
	}
	if len(hits) > 0 {
		t.Errorf("the call archive names net/http types that carry request headers:\n\t%s", strings.Join(hits, "\n\t"))
	}
}

func testPolicy() Policy {
	return Policy{
		Record: true, Tenants: map[string]bool{"t-on": true},
		Pipelines:      map[string]bool{"guard-verdict": true},
		MaxSensitivity: "personal", MaxBytes: 1 << 30, PipelineShare: 1,
	}
}

// testCall is a call over scopes whose prompt shows a block (the anchor
// Begin requires, callarchive.Call.Anchored).
func testCall(scopes ...string) *callarchive.Call {
	c := callarchive.NewCall("guard-verdict")
	c.Scopes = scopes
	c.Sensitivity = "internal"
	c.BlockIDs = []string{"019f0000-0000-7000-8000-0000000000aa"}
	return c
}

// TestBeginAdmission: the checks on the call's path and their counters.
func TestBeginAdmission(t *testing.T) {
	pol := testPolicy()
	r := New(Options{Policy: func() Policy { return pol }})
	ctx := context.Background()
	if a := r.Begin(ctx, httpx.WireOpenAIChat, "/v1/chat/completions", []byte("{}")); a != nil {
		t.Error("a call without a call context was admitted")
	}
	c := testCall("s1")
	c.Sensitivity = "credentials"
	if a := r.Begin(callarchive.WithCall(ctx, c), httpx.WireOpenAIChat, "/", []byte("{}")); a != nil {
		t.Error("a credentials call was admitted under a personal ceiling")
	}
	c = testCall("s1")
	c.Sensitivity = ""
	if a := r.Begin(callarchive.WithCall(ctx, c), httpx.WireOpenAIChat, "/", []byte("{}")); a != nil {
		t.Error("a call without a sensitivity was admitted (it ranks as credentials)")
	}
	c = testCall("s1")
	c.Pipeline = "query-synthesize"
	if a := r.Begin(callarchive.WithCall(ctx, c), httpx.WireOpenAIChat, "/", []byte("{}")); a != nil {
		t.Error("a pipeline outside archive.pipelines was admitted")
	}
	if a := r.Begin(callarchive.WithCall(ctx, testCall()), httpx.WireOpenAIChat, "/", []byte("{}")); a != nil {
		t.Error("a call without scopes was admitted")
	}
	// #698 point 11: a call no block and no caller ties to its tenants.
	c = testCall("s1")
	c.BlockIDs = nil
	if a := r.Begin(callarchive.WithCall(ctx, c), httpx.WireOpenAIChat, "/", []byte("{}")); a != nil {
		t.Error("a call without blocks and without a caller's anchor was admitted")
	}
	c.HomeScope = "s1"
	if a := r.Begin(callarchive.WithCall(ctx, c), httpx.WireOpenAIChat, "/", []byte("{}")); a != nil {
		t.Error("a call whose home scope names no tenant was admitted")
	}
	c = testCall("s1")
	c.BlockIDs, c.HomeScope, c.HomeTenant = nil, "s1", "t-on"
	if a := r.Begin(callarchive.WithCall(ctx, c), httpx.WireOpenAIChat, "/", []byte("{}")); a == nil {
		t.Error("a call anchored by its caller's home scope and tenant was refused")
	}
	r.tenantOf.Store("s-off", tenantSeen{tenant: "t-off", at: time.Now()})
	r.tenantOf.Store("s-stale", tenantSeen{tenant: "t-off", at: time.Now().Add(-2 * tenantCacheTTL)})
	if a := r.Begin(callarchive.WithCall(ctx, testCall("s-stale")), httpx.WireOpenAIChat, "/", []byte("{}")); a == nil {
		t.Error("a stale cache entry kept a call out (the scope may have a new owner)")
	}
	if a := r.Begin(callarchive.WithCall(ctx, testCall("s1", "s-off")), httpx.WireOpenAIChat, "/", []byte("{}")); a != nil {
		t.Error("a call with a scope of a tenant known to be off was admitted")
	}
	if a := r.Begin(callarchive.WithCall(ctx, testCall("s1")), httpx.WireOpenAIChat, "/", []byte("{}")); a == nil {
		t.Error("an admissible call was refused")
	}
	s := r.Stats()
	if s.SkippedNoContext != 1 || s.SkippedSensitivity != 2 || s.SkippedUnlisted != 1 || s.SkippedTenant != 4 {
		t.Errorf("counters %+v", s)
	}
	pol.Record = false
	before := r.Stats()
	if a := r.Begin(callarchive.WithCall(ctx, testCall("s1")), httpx.WireOpenAIChat, "/", []byte("{}")); a != nil {
		t.Error("recording off admitted a call")
	}
	if !reflect.DeepEqual(r.Stats(), before) {
		t.Error("recording off counted something")
	}
}

// TestBeginAdmissionOfAConsumersCall (#680 layer 4): a call made for a /v1
// consumer is anchored by the consumer and admitted without a scope (the
// insert names its tenant's), unless the tenant the door read is not
// listed — then Begin refuses it, before anything is copied; a consumer's
// refusal at its call site counts as skipped_consumer.
func TestBeginAdmissionOfAConsumersCall(t *testing.T) {
	pol := testPolicy()
	r := New(Options{Policy: func() Policy { return pol }})
	ctx := context.Background()
	call := func(tenant, scope string) *callarchive.Call {
		c := testCall()
		c.BlockIDs = nil
		c.ForConsumer(callarchive.Consumer{ID: "c-1", Tenant: tenant, Scope: scope, Records: true})
		return c
	}
	if a := r.Begin(callarchive.WithCall(ctx, call("t-on", "")), httpx.WireOpenAIChatRaw, "/", []byte("{}")); a == nil {
		t.Error("a consumer's call without a tenant scope was refused")
	}
	if a := r.Begin(callarchive.WithCall(ctx, call("t-on", "s1")), httpx.WireOpenAIChatRaw, "/", []byte("{}")); a == nil {
		t.Error("a consumer's call with its tenant scope was refused")
	}
	if a := r.Begin(callarchive.WithCall(ctx, call("t-elsewhere", "")), httpx.WireOpenAIChatRaw, "/", []byte("{}")); a != nil {
		t.Error("a consumer's call of a tenant the archive does not list was admitted")
	}
	if a := r.Begin(callarchive.WithRefusal(ctx, callarchive.RefusedConsumer), httpx.WireOpenAIChatRaw, "/", []byte("{}")); a != nil {
		t.Error("a call its site refused for its consumer was admitted")
	}
	if s := r.Stats(); s.SkippedTenant != 1 || s.SkippedConsumer != 1 || s.SkippedNoContext != 0 {
		t.Errorf("counters %+v, want one skipped_tenant and one skipped_consumer", s)
	}
}

// TestRowsPerMinute: the per-caller limit.
func TestRowsPerMinute(t *testing.T) {
	pol := testPolicy()
	pol.RowsPerMinute = 3
	r := New(Options{Policy: func() Policy { return pol }})
	ctx := context.Background()
	n := 0
	for range 5 {
		if a := r.Begin(callarchive.WithCall(ctx, testCall("s1")), httpx.WireOpenAIChat, "/", []byte("{}")); a != nil {
			n++
		}
	}
	if n != 3 || r.Stats().SkippedBudget != 2 {
		t.Errorf("admitted %d, skipped_budget %d — want 3 and 2", n, r.Stats().SkippedBudget)
	}
}

// TestBudgetShare: admission never passes a pipeline's share nor the whole.
func TestBudgetShare(t *testing.T) {
	var b budget
	b.base, b.since, b.inflight = map[string]int64{}, map[string]int64{}, map[string]int64{}
	pol := Policy{MaxBytes: 1000, PipelineShare: 0.5}
	admitted := 0
	for range 20 {
		if b.admit("p", 120, pol) {
			admitted++
		}
	}
	if mine, _ := b.usage("p"); mine > 500 || admitted != 4 {
		t.Errorf("p holds %d after %d admissions, want at most the share 500 (4 rows)", mine, admitted)
	}
	if !b.admit("q", 400, pol) || b.admit("q", 200, pol) {
		t.Error("q: the second pipeline gets its own share, and not the whole budget")
	}
	b.refund("q", 400)
	b.commit("p", 120)
	if mine, total := b.usage("p"); mine != 480 || total != 480 {
		t.Errorf("after commit/refund: p %d total %d, want 480/480", mine, total)
	}
}

// serve answers every call with answer.
func serve(t *testing.T, answer []byte) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(answer)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func doCall(t *testing.T, ctx context.Context, url string, body []byte) []byte {
	t.Helper()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	resp, err := httpx.DoRetryOnce(http.DefaultClient, req, body, httpx.WireOpenAIChat)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	got, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

// TestFullQueueAndAccountLeaveTheCall: a full queue and a full memory
// account change nothing about the call — it gets the answer it gets
// without recording — and are counted (acceptance 6 of #677; the database
// side is in the integration test).
func TestFullQueueAndAccountLeaveTheCall(t *testing.T) {
	answer := bytes.Repeat([]byte(`{"choices":[]}`), 2000)
	srv := serve(t, answer)
	pol := testPolicy()
	body := []byte(`{"messages":[]}`)
	ctx := callarchive.WithCall(context.Background(), testCall("s1"))
	without := doCall(t, ctx, srv.URL, body)

	t.Run("queue", func(t *testing.T) {
		r := New(Options{Policy: func() Policy { return pol }, MaxQueue: 1, Slots: 1})
		// The one slot is taken and the queue holds its one row: the next
		// attempt finds no room.
		r.running = 1
		r.queue = []*row{{call: testCall("s1")}}
		Install(r)
		t.Cleanup(func() { Install(nil) })
		got := doCall(t, callarchive.WithCall(context.Background(), testCall("s1")), srv.URL, body)
		if !bytes.Equal(got, without) {
			t.Error("the answer differs from the one without recording")
		}
		if r.Stats().DroppedQueue != 1 {
			t.Errorf("dropped_queue %d, want 1", r.Stats().DroppedQueue)
		}
		if r.account.used.Load() != 0 {
			t.Errorf("the dropped row left %d B on the account", r.account.used.Load())
		}
	})
	t.Run("account_at_begin", func(t *testing.T) {
		r := New(Options{Policy: func() Policy { return pol }, AccountBytes: 4})
		Install(r)
		t.Cleanup(func() { Install(nil) })
		got := doCall(t, callarchive.WithCall(context.Background(), testCall("s1")), srv.URL, body)
		if !bytes.Equal(got, without) || r.Stats().TeeOffMemory != 1 {
			t.Errorf("equal %v tee_off_memory %d", bytes.Equal(got, without), r.Stats().TeeOffMemory)
		}
	})
	t.Run("account_mid_response", func(t *testing.T) {
		r := New(Options{Policy: func() Policy { return pol }, AccountBytes: 8192, MaxQueue: 1, Slots: 1})
		r.running = 1 // keep the row in the queue to look at it
		Install(r)
		t.Cleanup(func() { Install(nil) })
		got := doCall(t, callarchive.WithCall(context.Background(), testCall("s1")), srv.URL, body)
		if !bytes.Equal(got, without) || r.Stats().TeeOffMemory != 1 {
			t.Errorf("equal %v tee_off_memory %d", bytes.Equal(got, without), r.Stats().TeeOffMemory)
		}
		if len(r.queue) != 1 || r.queue[0].complete || r.queue[0].resp != nil || !r.queue[0].teeOff {
			t.Fatalf("queued row: %d rows; want one incomplete row without the response", len(r.queue))
		}
		q := r.queue[0]
		want := int64(len(body)) + pairBytes(q.headers)
		for _, rq := range q.sent {
			want += int64(len(rq.Method)+len(rq.Target)) + pairBytes(rq.Header)
		}
		if len(q.sent) != 1 || len(q.headers) == 0 {
			t.Fatalf("queued row: %d requests, %d response headers — want the request and the answer's headers", len(q.sent), len(q.headers))
		}
		if used := r.account.used.Load(); used != want {
			t.Errorf("account holds %d B, want the request's %d and the headers' %d", used, len(body), want-int64(len(body)))
		}
	})
}

func TestRequestKeyReplacesOnlyTheCallsNonces(t *testing.T) {
	a := []byte(`{"messages":[{"role":"system","content":"id=0123456789abcdef rule"},{"role":"user","content":"x id=fedcba9876543210"}],"max_tokens":1}`)
	b := []byte(`{"max_tokens":2,"messages":[{"role":"system","content":"id=1111111111111111 rule"},{"role":"user","content":"x id=fedcba9876543210"}]}`)
	ka := requestKey("openai-chat", "/v1/chat/completions", a, []string{"0123456789abcdef"})
	kb := requestKey("openai-chat", "/v1/chat/completions", b, []string{"1111111111111111"})
	if !bytes.Equal(ka, kb) {
		t.Error("two requests that differ only in the call's nonce and a sampling field have different keys")
	}
	c := []byte(`{"messages":[{"role":"system","content":"id=1111111111111111 rule"},{"role":"user","content":"x id=0000000000000000"}]}`)
	if kc := requestKey("openai-chat", "/v1/chat/completions", c, []string{"1111111111111111"}); bytes.Equal(ka, kc) {
		t.Error("a user's own id=<hex> was replaced like a nonce")
	}
	if requestKey("openai-chat", "/", []byte("not json"), nil) != nil {
		t.Error("a body that is not JSON has a key")
	}
}

// TestRequestKeyOfARerankNamesItsQueryAndDocuments (#680 layer 3): the key
// of a cross-encoder request is its query and its documents — two calls
// that score other documents, or the same ones for another query, have
// other keys; the model and return_documents are fields a player compares
// on their own.
func TestRequestKeyOfARerankNamesItsQueryAndDocuments(t *testing.T) {
	key := func(body string) []byte { return requestKey("rerank", "/v1/rerank", []byte(body), nil) }
	a := key(`{"model":"m","query":"q","documents":["a","b"],"return_documents":false}`)
	if b := key(`{"model":"n","query":"q","documents":["a","b"],"return_documents":true}`); !bytes.Equal(a, b) {
		t.Error("two requests that differ only in the model and return_documents have different keys")
	}
	if b := key(`{"model":"m","query":"q","documents":["a","c"],"return_documents":false}`); bytes.Equal(a, b) {
		t.Error("two requests over other documents have the same key")
	}
	if b := key(`{"model":"m","query":"r","documents":["a","b"],"return_documents":false}`); bytes.Equal(a, b) {
		t.Error("two requests for another query have the same key")
	}
	// An embedding's key is its input (unchanged by this layer).
	e := func(body string) []byte { return requestKey("openai-embed", "/v1/embeddings", []byte(body), nil) }
	if bytes.Equal(e(`{"model":"m","input":["a"]}`), e(`{"model":"m","input":["b"]}`)) {
		t.Error("two embeddings of other texts have the same key")
	}
}

func TestSettleWaitsForQueuedRows(t *testing.T) {
	r := New(Options{Policy: func() Policy { return testPolicy() }})
	r.pending.Add(1)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if err := r.Settle(ctx); err == nil {
		t.Error("Settle returned with a row pending")
	}
	r.pending.Add(-1)
	if err := r.Settle(context.Background()); err != nil {
		t.Error(err)
	}
}

// TestCloseFromAnotherGoroutine: a body closed by another goroutine while
// the caller still reads (a stream ended from outside) leaves one row that
// says it is incomplete, and no race (run with -race).
func TestCloseFromAnotherGoroutine(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fl, _ := w.(http.Flusher)
		for i := 0; ; i++ {
			if _, err := w.Write(bytes.Repeat([]byte("x"), 512)); err != nil {
				return
			}
			fl.Flush()
			select {
			case <-release:
				return
			case <-time.After(time.Millisecond):
			}
		}
	}))
	defer srv.Close()
	defer close(release)
	pol := testPolicy()
	r := New(Options{Policy: func() Policy { return pol }, MaxQueue: 4, Slots: 1})
	r.running = 1 // keep the row in the queue to look at it
	Install(r)
	t.Cleanup(func() { Install(nil) })
	body := []byte(`{}`)
	req, _ := http.NewRequestWithContext(callarchive.WithCall(context.Background(), testCall("s1")), http.MethodPost, srv.URL, bytes.NewReader(body))
	resp, err := httpx.DoRetryOnce(http.DefaultClient, req, body, httpx.WireOpenAIChatStream)
	if err != nil {
		t.Fatal(err)
	}
	readDone := make(chan struct{})
	go func() {
		defer close(readDone)
		buf := make([]byte, 256)
		for {
			if _, err := resp.Body.Read(buf); err != nil {
				return
			}
		}
	}()
	time.Sleep(20 * time.Millisecond)
	_ = resp.Body.Close()
	<-readDone
	_ = resp.Body.Close()
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.queue) != 1 || r.queue[0].complete {
		t.Fatalf("queue %d rows, want one incomplete row", len(r.queue))
	}
}

// TestWriterPanicLosesTheRowNotTheProcess: a panic in the writer (here in
// the policy source) is recovered — the row is counted as failed, the queue
// drains, Settle returns.
func TestWriterPanicLosesTheRowNotTheProcess(t *testing.T) {
	r := New(Options{Policy: func() Policy { panic("policy") }})
	r.enqueue(&row{call: testCall("s1"), req: []byte("{}")})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := r.Settle(ctx); err != nil {
		t.Fatal(err)
	}
	if s := r.Stats(); s.Failed != 1 || s.Recorded != 0 {
		t.Errorf("stats %+v, want 1 failed", s)
	}
}

// TestRowHeadersAtEachLevel (#697): the level of archive.headers applied to
// one attempt's headers. all keeps every header with its value and names the
// credential-carrying ones; no-credentials keeps every header in its place,
// null for the value of each credential-carrying one, and names them; none
// keeps nothing. An empty or unknown level reads as all, the default.
func TestRowHeadersAtEachLevel(t *testing.T) {
	sent := []httpx.SentRequest{
		{Method: "POST", Target: "/v1/old", Header: [][2]string{{"Host", "b:1"}, {"Authorization", "Bearer sk-1"}, {"X-Title", "ctx"}}},
		{Method: "POST", Target: "/v1/new", Header: [][2]string{{"Host", "b:1"}, {"Authorization", "Bearer sk-1"},
			{"Anthropic-Version", "2023-06-01"}, {"X-Api-Key", "sk-2"}, {"Ctx-Hop", "v1.tok"}, {"X-Upstream-Token", "t"}, {"Cookie", "a=1"}}},
	}
	resp := [][2]string{{"Content-Type", "application/json"}, {"Set-Cookie", "s=1"}, {"Set-Cookie", "t=2"}, {"Retry-After", "3"}}
	for _, c := range []struct {
		level, want          string
		credential, withheld []string
		request, response    string
	}{
		{"all", "all", []string{"Authorization", "Cookie", "Set-Cookie", "X-Api-Key", "X-Upstream-Token"}, nil,
			`[{"method":"POST","target":"/v1/old","headers":[["Host","b:1"],["Authorization","Bearer sk-1"],["X-Title","ctx"]]},` +
				`{"method":"POST","target":"/v1/new","headers":[["Host","b:1"],["Authorization","Bearer sk-1"],["Anthropic-Version","2023-06-01"],["X-Api-Key","sk-2"],["Ctx-Hop","v1.tok"],["X-Upstream-Token","t"],["Cookie","a=1"]]}]`,
			`{"Content-Type":["application/json"],"Retry-After":["3"],"Set-Cookie":["s=1","t=2"]}`},
		{"", "all", []string{"Authorization", "Cookie", "Set-Cookie", "X-Api-Key", "X-Upstream-Token"}, nil, "", ""},
		{"redacted", "all", []string{"Authorization", "Cookie", "Set-Cookie", "X-Api-Key", "X-Upstream-Token"}, nil, "", ""},
		{"no-credentials", "no-credentials", nil, []string{"Authorization", "Cookie", "Set-Cookie", "X-Api-Key", "X-Upstream-Token"},
			`[{"method":"POST","target":"/v1/old","headers":[["Host","b:1"],["Authorization",null],["X-Title","ctx"]]},` +
				`{"method":"POST","target":"/v1/new","headers":[["Host","b:1"],["Authorization",null],["Anthropic-Version","2023-06-01"],["X-Api-Key",null],["Ctx-Hop","v1.tok"],["X-Upstream-Token",null],["Cookie",null]]}]`,
			`{"Content-Type":["application/json"],"Retry-After":["3"],"Set-Cookie":null}`},
		{"none", "none", nil, nil, "", ""},
	} {
		h := rowHeaders(c.level, sent, resp)
		if h.level != c.want || !slices.Equal(h.credential, c.credential) || !slices.Equal(h.withheld, c.withheld) {
			t.Errorf("%q: level %q credential %v withheld %v, want %q %v %v", c.level, h.level, h.credential, h.withheld, c.want, c.credential, c.withheld)
		}
		if c.request != "" && string(h.request) != c.request {
			t.Errorf("%q: request_headers\n\t%s\nwant\n\t%s", c.level, h.request, c.request)
		}
		if c.response != "" && string(h.response) != c.response {
			t.Errorf("%q: headers %s, want %s", c.level, h.response, c.response)
		}
		if c.want == "none" && (h.request != nil || h.response != nil) {
			t.Errorf("none kept headers: %s %s", h.request, h.response)
		}
	}
	if h := rowHeaders("all", nil, nil); h.request != nil || h.response != nil || h.credential != nil {
		t.Errorf("an attempt without headers: %+v", h)
	}
}

// TestHeadersThatDoNotFitLoseTheRow (#697): the headers of an attempt are
// booked against the memory account like its bodies; a row whose headers
// find no room is not written (tee_off_memory) and gives back what it
// booked — the recorder leaves no header out on its own.
func TestHeadersThatDoNotFitLoseTheRow(t *testing.T) {
	pol := testPolicy()
	body := []byte(`{"messages":[]}`)
	srv := serve(t, []byte(`{}`))
	for _, room := range []int64{int64(len(body)) + 8, int64(len(body)) + 64<<10} {
		r := New(Options{Policy: func() Policy { return pol }, AccountBytes: room, MaxQueue: 4, Slots: 1})
		r.running = 1 // keep a written row in the queue to look at it
		Install(r)
		got := doCall(t, callarchive.WithCall(context.Background(), testCall("s1")), srv.URL, body)
		Install(nil)
		if string(got) != "{}" {
			t.Fatalf("the call got %q", got)
		}
		fits := room > int64(len(body))+8
		if fits {
			if len(r.queue) != 1 || len(r.queue[0].sent) != 1 || r.Stats().TeeOffMemory != 0 {
				t.Errorf("room %d: queue %d tee_off_memory %d, want the row with its headers", room, len(r.queue), r.Stats().TeeOffMemory)
			}
			continue
		}
		if len(r.queue) != 0 || r.Stats().TeeOffMemory != 1 {
			t.Errorf("room %d: queue %d tee_off_memory %d, want no row and one loss", room, len(r.queue), r.Stats().TeeOffMemory)
		}
		if used := r.account.used.Load(); used != 0 {
			t.Errorf("room %d: the lost row left %d B on the account", room, used)
		}
	}
}

// TestRequestHeadersThatDoNotFitLoseTheRow (#697): the request headers are
// booked when httpx hands them over (Sent, before Response). Headers that
// find no room lose the row — never a row written without them — counted
// once; the account gets back what the attempt booked. With room, the row
// keeps them, and a response copy that stops later leaves the row with its
// headers and response_complete = false, counted once.
func TestRequestHeadersThatDoNotFitLoseTheRow(t *testing.T) {
	pol := testPolicy()
	body := []byte(`{"messages":[]}`)
	sent := []httpx.SentRequest{{Method: "POST", Target: "/v1/chat/completions", Header: [][2]string{
		{"Host", "backend:8000"}, {"User-Agent", "Go-http-client/1.1"}, {"Authorization", "Bearer " + strings.Repeat("k", 200)}}}}
	var sentBytes int64
	for _, rq := range sent {
		sentBytes += int64(len(rq.Method)+len(rq.Target)) + pairBytes(rq.Header)
	}
	resp := [][2]string{{"Content-Type", "application/json"}}
	for _, c := range []struct {
		name      string
		room      int64
		writes    int // bytes of answer copied after the headers
		queued    bool
		teeOff    int64
		withSent  bool
		completes bool
	}{
		{"no room for the request headers", int64(len(body)) + sentBytes - 1, 0, false, 1, false, false},
		{"room for all", int64(len(body)) + sentBytes + pairBytes(resp) + 8192, 100, true, 0, true, true},
		{"the copy stops after the headers", int64(len(body)) + sentBytes + pairBytes(resp) + 100, 100, true, 1, true, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := New(Options{Policy: func() Policy { return pol }, AccountBytes: c.room, MaxQueue: 4, Slots: 1})
			r.running = 1 // keep a queued row in the queue to look at it
			at := r.Begin(callarchive.WithCall(context.Background(), testCall("s1")), httpx.WireOpenAIChat, "/v1/chat/completions", body)
			if at == nil {
				t.Fatal("not admitted")
			}
			at.Sent(sent)
			w := at.Response(200, resp)
			if c.writes > 0 {
				_, _ = w.Write(bytes.Repeat([]byte("x"), c.writes))
			}
			at.Done(int64(c.writes), true)
			if got := len(r.queue) == 1; got != c.queued {
				t.Fatalf("queued %v, want %v", got, c.queued)
			}
			if s := r.Stats(); s.TeeOffMemory != c.teeOff {
				t.Errorf("tee_off_memory %d, want %d", s.TeeOffMemory, c.teeOff)
			}
			if !c.queued {
				if used := r.account.used.Load(); used != 0 {
					t.Errorf("the lost row left %d B on the account", used)
				}
				return
			}
			q := r.queue[0]
			if (len(q.sent) == 1) != c.withSent || len(q.headers) != 1 || q.complete != c.completes {
				t.Errorf("row: %d requests, %d response headers, complete %v; want the headers and complete %v", len(q.sent), len(q.headers), q.complete, c.completes)
			}
		})
	}
}

// TestRowHeadersNameListsAreCanonical (#697): HTTP/2 writes the names in
// lower case; request_headers keeps them as written, the two name lists
// hold the canonical names.
func TestRowHeadersNameListsAreCanonical(t *testing.T) {
	sent := []httpx.SentRequest{{Method: "POST", Target: "/v1/messages", Header: [][2]string{
		{":authority", "api.example"}, {":method", "POST"}, {"authorization", "Bearer a"}, {"x-api-key", "k"}, {"x-title", "ctx"}}}}
	h := rowHeaders("all", sent, nil)
	if !slices.Equal(h.credential, []string{"Authorization", "X-Api-Key"}) || !strings.Contains(string(h.request), `["authorization","Bearer a"]`) {
		t.Errorf("all: credential_headers %v request_headers %s", h.credential, h.request)
	}
	h = rowHeaders("no-credentials", sent, nil)
	if !slices.Equal(h.withheld, []string{"Authorization", "X-Api-Key"}) || !strings.Contains(string(h.request), `["x-api-key",null]`) {
		t.Errorf("no-credentials: headers_withheld %v request_headers %s", h.withheld, h.request)
	}
}
