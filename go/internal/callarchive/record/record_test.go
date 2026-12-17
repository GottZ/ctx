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
	"strings"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/callarchive"
	"github.com/GottZ/ctx/internal/httpx"
)

// TestArchiveHoldsNoRequestOrHeader is the AST census of #677 (ENTWURF §E2):
// no file of the call archive's packages names net/http's Request, Header
// or Response. The tap's signature gives the recorder the wire, the path,
// the body, the status, the allowlisted headers and the bytes read — never
// the request, whose headers carry Authorization, a row's extra_headers and
// the hop stamp. A file that names one of them is red here.
func TestArchiveHoldsNoRequestOrHeader(t *testing.T) {
	root := filepath.Join("..") // internal/callarchive
	fset := token.NewFileSet()
	forbidden := map[string]bool{"Request": true, "Header": true, "Response": true}
	var hits []string
	files := 0
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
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

func testCall(scopes ...string) *callarchive.Call {
	c := callarchive.NewCall("guard-verdict")
	c.Scopes = scopes
	c.Sensitivity = "internal"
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
	if s.SkippedNoContext != 1 || s.SkippedSensitivity != 2 || s.SkippedUnlisted != 1 || s.SkippedTenant != 2 {
		t.Errorf("counters %+v", s)
	}
	pol.Record = false
	before := r.Stats()
	if a := r.Begin(callarchive.WithCall(ctx, testCall("s1")), httpx.WireOpenAIChat, "/", []byte("{}")); a != nil {
		t.Error("recording off admitted a call")
	}
	if r.Stats() != before {
		t.Error("recording off counted something")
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
		if used := r.account.used.Load(); used != int64(len(body)) {
			t.Errorf("account holds %d B, want only the request's %d", used, len(body))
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

func TestBlankNeverWritesTheCallersBody(t *testing.T) {
	body := []byte(`{"echo":"Bearer sk-secret-abcdef"}`)
	orig := append([]byte(nil), body...)
	out := blank(body, []string{"sk-secret-abcdef", "short"})
	if !bytes.Equal(body, orig) {
		t.Error("blank wrote into the caller's body")
	}
	if bytes.Contains(out, []byte("sk-secret-abcdef")) || !bytes.Contains(out, []byte("[redacted]")) {
		t.Errorf("blank: %s", out)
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
// the key source) is recovered — the row is counted as failed, the queue
// drains, Settle returns.
func TestWriterPanicLosesTheRowNotTheProcess(t *testing.T) {
	pol := testPolicy()
	r := New(Options{Policy: func() Policy { return pol }, Keys: func() []string { panic("keys") }})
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

// TestBlankForms (#677, review F4): the forms of an echoed key that are
// blanked — byte for byte, any ASCII letter case, slashes JSON-escaped —
// and the ones that are not, stated: a key under minKeyLen, an encoded form.
func TestBlankForms(t *testing.T) {
	const key = "sk-Live/Key0123456789"
	keys := []string{key, "short7x"}
	for name, in := range map[string]string{
		"as is":        `{"error":"bad key sk-Live/Key0123456789"}`,
		"upper case":   `{"error":"BAD KEY SK-LIVE/KEY0123456789"}`,
		"lower case":   `{"error":"bad key sk-live/key0123456789"}`,
		"json escaped": `{"error":"bad key sk-Live\/Key0123456789"}`,
		"twice":        `sk-Live/Key0123456789 and sk-live/key0123456789`,
	} {
		out := blank([]byte(in), keys)
		if bytes.Contains(lowerASCII(out), []byte("live/key0123456789")) || bytes.Contains(lowerASCII(out), []byte(`live\/key0123456789`)) ||
			!bytes.Contains(out, []byte("[redacted]")) {
			t.Errorf("%s: %s", name, out)
		}
	}
	if out := blank([]byte("echo short7x"), keys); !bytes.Contains(out, []byte("short7x")) {
		t.Error("a key under minKeyLen was blanked — the doc says it never is")
	}
	if got := blankString("/v1/sk-Live/Key0123456789/chat", keys); strings.Contains(got, "Key0123456789") {
		t.Errorf("path: %s", got)
	}
	mixed := []byte("Ünïcödé before sk-LIVE/key0123456789 after")
	if out := blank(mixed, keys); !bytes.HasPrefix(out, []byte("Ünïcödé before [redacted] after")) {
		t.Errorf("non-ASCII around the key: %s", out)
	}
}
