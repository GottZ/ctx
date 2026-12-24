package handler

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/GottZ/ctx/internal/auth"
	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/config"
)

// #195: a client that disconnects while the query tool runs ends the delegated
// /api/query. Before, go-sdk v1.8.0 handed the tool a context whose Done was
// masked, and the delegate ran to its end for an answer nobody received.

// mcpCancelBound is how long after the client's disconnect the delegate's
// context may still be live. On loopback the server sees the disconnect at
// once; the bound only absorbs scheduling under -race and load.
const mcpCancelBound = 2 * time.Second

// cancelWatchDelegate stands in for /api/query and reports what happens to the
// request context it is handed: it blocks until that context ends or the test
// releases it, and answers only in the second case.
type cancelWatchDelegate struct {
	started   chan struct{}
	canceled  chan struct{}
	release   chan struct{}
	startOnce sync.Once
	relOnce   sync.Once
}

func newCancelWatchDelegate() *cancelWatchDelegate {
	return &cancelWatchDelegate{
		started:  make(chan struct{}),
		canceled: make(chan struct{}),
		release:  make(chan struct{}),
	}
}

func (d *cancelWatchDelegate) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	_, _ = io.ReadAll(r.Body)
	d.startOnce.Do(func() { close(d.started) })
	select {
	case <-r.Context().Done():
		close(d.canceled)
	case <-d.release:
		_, _ = w.Write([]byte(slowQueryBody))
	}
}

func (d *cancelWatchDelegate) releaseNow() { d.relOnce.Do(func() { close(d.release) }) }

// mcpQueryCallFor renders the query tools/call for one protocol generation.
// 2026-07-28 carries its handshake per request (SEP-2575): the _meta triple in
// the params and the Mcp-* headers.
func mcpQueryCallFor(modern bool) (string, map[string]string) {
	if !modern {
		return mcpQueryCall, nil
	}
	const v2 = "2026-07-28"
	body := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"query","arguments":{"question":"q"},` +
		`"_meta":{"io.modelcontextprotocol/protocolVersion":"` + v2 + `",` +
		`"io.modelcontextprotocol/clientInfo":{"name":"cancel-test","version":"0"},` +
		`"io.modelcontextprotocol/clientCapabilities":{}}}}`
	return body, map[string]string{
		"Mcp-Protocol-Version": v2,
		"Mcp-Method":           "tools/call",
		"Mcp-Name":             "query",
	}
}

// The client disconnects mid-call; the delegate's context must end within
// mcpCancelBound, and the handler must return with it. Covered on the default
// protocol and on 2026-07-28, each before the keepalive's first tick (nothing
// is on the wire yet) and after keepalive bytes went out (the 200 is
// committed).
func TestMCPQueryClientDisconnectCancelsDelegate(t *testing.T) {
	for _, proto := range []struct {
		name   string
		modern bool
	}{{"default", false}, {"2026-07-28", true}} {
		for _, ticking := range []bool{false, true} {
			name := proto.name + "/before first tick"
			if ticking {
				name = proto.name + "/after keepalive bytes"
			}
			t.Run(name, func(t *testing.T) {
				runMCPDisconnectCase(t, proto.modern, ticking)
			})
		}
	}
}

func runMCPDisconnectCase(t *testing.T, modern, ticking bool) {
	if ticking {
		shrinkHeartbeat(t, 20*time.Millisecond, time.Second)
	}
	delegate := newCancelWatchDelegate()
	h := NewMCPHandler(MCPConfig{QueryHandler: delegate})
	handlerReturned := make(chan struct{})
	srv := httptest.NewServer(withTestAuth(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.ServeHTTP(w, r)
		close(handlerReturned)
	})))
	defer srv.Close()
	// Registered after srv.Close, so it runs first: a red run must not leave
	// the delegate (and with it srv.Close) blocked.
	defer delegate.releaseNow()

	body, hdr := mcpQueryCallFor(modern)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL, strings.NewReader(body))
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	// Before the first tick no header arrives, so the round trip only returns
	// with the disconnect: it runs on its own goroutine.
	type rt struct {
		resp *http.Response
		err  error
	}
	respCh := make(chan rt, 1)
	go func() {
		resp, err := http.DefaultTransport.RoundTrip(req)
		respCh <- rt{resp, err}
	}()

	select {
	case <-delegate.started:
	case <-time.After(5 * time.Second):
		t.Fatal("the query tool never reached the delegate")
	}
	if ticking {
		var got rt
		select {
		case got = <-respCh:
		case <-time.After(5 * time.Second):
			t.Fatal("no response headers: the keepalive never committed the 200")
		}
		if got.err != nil {
			t.Fatalf("POST: %v", got.err)
		}
		defer func() { _ = got.resp.Body.Close() }()
		buf := make([]byte, 2)
		if _, err := io.ReadFull(got.resp.Body, buf); err != nil || string(buf) != "  " {
			t.Fatalf("keepalive bytes: %q, %v", buf, err)
		}
	}

	disconnected := time.Now()
	cancel()

	select {
	case <-delegate.canceled:
		t.Logf("delegate context canceled %v after the disconnect", time.Since(disconnected))
	case <-time.After(mcpCancelBound):
		t.Fatalf("delegate context still live %v after the client disconnected", mcpCancelBound)
	}
	select {
	case <-handlerReturned:
	case <-time.After(mcpCancelBound):
		t.Fatalf("/mcp handler still running %v after the delegate's context ended", mcpCancelBound)
	}
}

// Without a disconnect nothing changes: the delegate's context stays live
// until it answers, and the answer reaches the client. A regression guard for
// the derivation itself (a context that ended at once, or with the tool's
// first keepalive tick, would fail here).
func TestMCPQueryNoDisconnectKeepsDelegate(t *testing.T) {
	shrinkHeartbeat(t, 20*time.Millisecond, time.Second)
	delegate := newCancelWatchDelegate()
	h := NewMCPHandler(MCPConfig{QueryHandler: delegate})
	srv := httptest.NewServer(withTestAuth(h))
	defer srv.Close()
	defer delegate.releaseNow()

	go func() {
		select {
		case <-delegate.started:
		case <-time.After(5 * time.Second):
			return // the POST failed before the tool ran; the test reports it
		}
		// Long enough for several keepalive ticks.
		time.Sleep(150 * time.Millisecond)
		delegate.releaseNow()
	}()
	resp := mcpPost(t, context.Background(), srv.URL, mcpQueryCall, nil)
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	select {
	case <-delegate.canceled:
		t.Fatal("delegate context ended although the client stayed")
	default:
	}
	if !strings.Contains(string(b), "made-it") {
		t.Fatalf("body = %q; want the answer made-it", b)
	}
}

// recvWithin waits for ch and fails the test when it does not come.
func recvWithin[T any](t *testing.T, ch <-chan T, what string) (v T) {
	t.Helper()
	select {
	case v = <-ch:
	case <-time.After(5 * time.Second):
		t.Fatalf("still waiting for %s after 5 s", what)
	}
	return v
}

// addMCPTool binds a tool by its annotation, on every protocol: the call of a
// tool with ReadOnlyHint ends when its client leaves, the call of a tool
// without it goes on.
func TestMCPToolEndsWithItsClientByItsHint(t *testing.T) {
	for _, tc := range []struct {
		name             string
		readOnly, modern bool
	}{
		{"read tool, default protocol", true, false},
		{"read tool, 2026-07-28", true, true},
		{"write tool, default protocol", false, false},
		{"write tool, 2026-07-28", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			started, release := make(chan struct{}), make(chan struct{})
			releaseNow := sync.OnceFunc(func() { close(release) })
			ended := make(chan error, 1) // ctx.Err() of the tool when it returned
			server := mcp.NewServer(&mcp.Implementation{Name: "probe", Version: "0"}, nil)
			// Named query, so the calls of mcpQueryCallFor reach it.
			addMCPTool(server, &mcp.Tool{Name: "query", Annotations: &mcp.ToolAnnotations{ReadOnlyHint: tc.readOnly}},
				func(ctx context.Context, _ *mcp.CallToolRequest, _ queryInput) (*mcp.CallToolResult, any, error) {
					close(started)
					select {
					case <-ctx.Done():
					case <-release:
					}
					ended <- ctx.Err()
					return &mcp.CallToolResult{}, nil, nil
				})
			h := withMCPRequestContext(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server },
				&mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true}))
			requestOver := make(chan struct{})
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				context.AfterFunc(r.Context(), func() { close(requestOver) })
				h.ServeHTTP(w, r)
			}))
			defer srv.Close()
			defer releaseNow() // before srv.Close, which waits for the call

			body, hdr := mcpQueryCallFor(tc.modern)
			leave := postInBackground(t, srv.URL, body, hdr)
			recvWithin(t, started, "the call of the tool")
			leave()
			recvWithin(t, requestOver, "the server to see the client leave")

			if tc.readOnly {
				if err := recvWithin(t, ended, "the read tool to end with its client"); err == nil {
					t.Error("the read tool returned on a live context")
				}
				return
			}
			select {
			case err := <-ended:
				t.Errorf("the write tool was cut off: %v", err)
			case <-time.After(100 * time.Millisecond):
				releaseNow()
				if err := recvWithin(t, ended, "the write tool"); err != nil {
					t.Errorf("the write tool ended on a dead context: %v", err)
				}
			}
		})
	}
}

// A notifications/cancelled ends the call of a tool with ReadOnlyHint and not
// that of a tool without it.
func TestMCPCancelNotificationEndsReadToolsOnly(t *testing.T) {
	ctx := context.Background()
	server := mcp.NewServer(&mcp.Implementation{Name: "probe", Version: "0"}, nil)
	started := make(chan struct{}, 2)
	ended := map[string]chan error{"read": make(chan error, 1), "write": make(chan error, 1)}
	release := make(chan struct{})
	for name := range ended {
		addMCPTool(server, &mcp.Tool{Name: name, Annotations: &mcp.ToolAnnotations{ReadOnlyHint: name == "read"}},
			func(ctx context.Context, _ *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, any, error) {
				started <- struct{}{}
				select {
				case <-ctx.Done():
				case <-release:
				}
				ended[name] <- ctx.Err()
				return &mcp.CallToolResult{}, nil, nil
			})
	}
	serverT, clientT := mcp.NewInMemoryTransports()
	ss, err := server.Connect(ctx, serverT, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ss.Close() }()
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "mc3", Version: "0"}, nil).Connect(ctx, clientT, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cs.Close() }()

	call := func(name string) (cancel context.CancelFunc) {
		cctx, cancel := context.WithCancel(ctx)
		go func() { _, _ = cs.CallTool(cctx, &mcp.CallToolParams{Name: name, Arguments: map[string]any{}}) }()
		recvWithin(t, started, "the call of "+name)
		return cancel
	}
	cancelWrite, cancelRead := call("write"), call("read")
	defer cancelRead()
	cancelWrite()
	time.Sleep(50 * time.Millisecond) // the cancel of the write is sent before the read's
	cancelRead()
	if err := recvWithin(t, ended["read"], "the read tool to end"); err == nil {
		t.Error("the read tool returned on a live context")
	}
	select {
	case err := <-ended["write"]:
		t.Errorf("the write tool was cut off: %v", err)
	default:
		close(release)
		if err := recvWithin(t, ended["write"], "the write tool"); err != nil {
			t.Errorf("the write tool ended on a dead context: %v", err)
		}
	}
}

// postInBackground sends one /mcp POST and returns what makes its client leave.
func postInBackground(t *testing.T, url, body string, hdr map[string]string) (leave func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	go func() {
		if resp, err := http.DefaultTransport.RoundTrip(req); err == nil {
			_ = resp.Body.Close()
		}
	}()
	return cancel
}

// The first read of a tenant's config after a change builds it for every
// caller that asks meanwhile (config.Store). The client of the search that
// started the build leaves; a caller that waits for the same build, a store
// of the same tenant say, still gets the tenant's value and not the base's.
func TestMCPReadToolLeavesTheConfigBuildToTheOthers(t *testing.T) {
	config.SetRequestScopeHook(RequestTenantScope)
	t.Cleanup(func() { config.SetRequestScopeHook(nil) })
	tenant := &config.Config{Pool: config.PoolConfig{DefaultBlockSensitivity: backends.SensPersonal}}
	started, release, cut := make(chan struct{}, 2), make(chan struct{}), make(chan struct{}, 2)
	cs := config.NewStore(&config.Config{Pool: config.PoolConfig{DefaultBlockSensitivity: backends.SensPublic}})
	cs.SetOverlay(func(ctx context.Context, _ *config.Config, _ string) (*config.Config, error) {
		started <- struct{}{}
		select {
		case <-ctx.Done():
			cut <- struct{}{}
			return nil, ctx.Err()
		case <-release:
			return tenant, nil
		}
	})
	ar := &auth.AuthResult{IsValid: true, HomeScope: "private", ReadScopes: []string{"private"}}
	other := context.WithValue(context.Background(), authResultKey, ar)
	h := NewMCPHandler(MCPConfig{Cfg: cs})
	requestOver, handlerReturned := make(chan struct{}), make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(handlerReturned)
		context.AfterFunc(r.Context(), func() { close(requestOver) })
		h.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), authResultKey, ar)))
	}))
	defer srv.Close()
	releaseNow := sync.OnceFunc(func() { close(release) })
	defer releaseNow() // before srv.Close, which waits for the call

	// A cursor beside a query: refused right after the config is read, so the
	// call needs no database.
	leave := postInBackground(t, srv.URL,
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"search","arguments":{"query":"q","after":{}}}}`, nil)
	recvWithin(t, started, "the search to read the tenant's config")
	joined := make(chan *config.Config, 1)
	go func() { joined <- cs.SnapshotForRequest(other) }()
	time.Sleep(50 * time.Millisecond) // let it join; one that comes later builds its own, and the test sees less
	leave()
	recvWithin(t, requestOver, "the server to see the client leave")
	select {
	case <-cut:
		t.Error("the build ended with the client of the search")
	case <-time.After(100 * time.Millisecond):
	}
	releaseNow()
	if got := recvWithin(t, joined, "the caller that joined the build").Pool.DefaultBlockSensitivity; got != backends.SensPersonal {
		t.Errorf("the caller that waited for the same build got default sensitivity %q, want the tenant's %q", got, backends.SensPersonal)
	}
	recvWithin(t, handlerReturned, "the search")
}

// The tools whose calls end with their client, by name. A tool that gains
// ReadOnlyHint is bound from then on, so whoever adds one says here that a
// cancel at any of its statements leaves nothing half done, and gives it a
// case in TestMCPReadToolEndsWithItsClient (query has its own above).
func TestMCPToolsThatEndWithTheirClient(t *testing.T) {
	reads, _ := mcpToolsByHint(t, MCPConfig{})
	if want := []string{"blob_fetch", "get", "guard_list", "query", "recent", "search"}; !slices.Equal(reads, want) {
		t.Errorf("tools with ReadOnlyHint = %v, want %v: does the new one write, book or lock on the call's context?", reads, want)
	}
}

// mcpToolsByHint lists the server's tools, sorted, by ReadOnlyHint.
func mcpToolsByHint(t *testing.T, cfg MCPConfig) (reads, writes []string) {
	t.Helper()
	ctx := context.Background()
	serverT, clientT := mcp.NewInMemoryTransports()
	ss, err := newMCPServer(cfg).Connect(ctx, serverT, nil)
	if err != nil {
		t.Fatalf("server connect: %v", err)
	}
	defer func() { _ = ss.Close() }()
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "mc1", Version: "0"}, nil).Connect(ctx, clientT, nil)
	if err != nil {
		t.Fatalf("client connect: %v", err)
	}
	defer func() { _ = cs.Close() }()
	for tool, err := range cs.Tools(ctx, nil) {
		if err != nil {
			t.Fatalf("tools/list: %v", err)
		}
		if tool.Annotations != nil && tool.Annotations.ReadOnlyHint {
			reads = append(reads, tool.Name)
		} else {
			writes = append(writes, tool.Name)
		}
	}
	slices.Sort(reads)
	slices.Sort(writes)
	return reads, writes
}
