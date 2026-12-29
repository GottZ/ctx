package handler

// A request that only reads ends when its answer can no longer be written
// (answer_deadline.go). The write deadline is the test server's own
// WriteTimeout, shrunk; the statement under it is
// answer_deadline_integration_test.go.

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/GottZ/ctx/internal/auth"
)

const (
	// shortAnswer stands for ctxd's WriteTimeout of 120 s.
	shortAnswer = 150 * time.Millisecond
	// answerEndBound is how long after its deadline a bound read may take to
	// end; generous for a loaded runner.
	answerEndBound = 2 * time.Second
)

func shortAnswers(s *http.Server) { s.WriteTimeout = shortAnswer }

// getInBackground sends a GET and reports what the client got: the body, or
// the error of a connection the server closed without an answer.
func getInBackground(t *testing.T, url string) <-chan error {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	got := make(chan error, 1)
	go func() {
		resp, err := (&http.Transport{DisableKeepAlives: true}).RoundTrip(req)
		if err == nil {
			_, err = io.ReadAll(resp.Body)
			_ = resp.Body.Close()
		}
		got <- err
	}()
	return got
}

// TestReadEndsWithItsAnswer: the context of a route mounted with
// EndsWithAnswer ends at the write deadline, not before it, with the client
// still there; the failure stays a server fault that names the deadline, and
// the client has its closed connection then instead of at the read's end.
func TestReadEndsWithItsAnswer(t *testing.T) {
	logs := installRejectLogCapture(t)
	type end struct {
		after     time.Duration
		err       error
		cause     error
		clientOn  bool // net/http had not ended the request itself
		connWrite error
	}
	ended := make(chan end, 1)
	srv, done := abortServer(t, EndsWithAnswer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		<-r.Context().Done()
		e := end{after: time.Since(start), err: r.Context().Err(), cause: context.Cause(r.Context()), clientOn: loggedRequest(r.Context()).alive()}
		logRequestError(r.Context(), "probe: read error", "error", errors.Join(errors.New("read"), e.err))
		http.Error(w, "internal error", http.StatusInternalServerError)
		e.connWrite = http.NewResponseController(w).Flush()
		ended <- e
	})), shortAnswers)
	got := getInBackground(t, srv.URL)

	e := recvWithin(t, ended, "the read to end with its answer")
	if e.err != context.Canceled || e.cause != errAnswerDeadline { //nolint:errorlint // the sentinels themselves
		t.Errorf("the read ended with %v, cause %v; want context.Canceled for the answer's deadline", e.err, e.cause)
	}
	if e.after < shortAnswer-20*time.Millisecond { // the handler's clock starts a little after Logger's
		t.Errorf("the read ended after %v, before the write deadline of %v", e.after, shortAnswer)
	}
	if !e.clientOn {
		t.Error("the request had ended on its own: the test proves nothing about the deadline")
	}
	if e.connWrite == nil {
		t.Error("the answer was still writable when the read ended")
	}
	if err := recvWithin(t, got, "the client's connection to close"); err == nil {
		t.Error("the client got a whole answer past the write deadline")
	}
	waitDone(t, done)
	line := logs.withMsg("probe: read error")
	if len(line) != 1 || line[0].level != slog.LevelError || line[0].attrs["answer_deadline"] != true {
		t.Errorf("handler line = %+v, want one at ERROR with answer_deadline=true", line)
	}
	req := requestLogOf(t, logs)
	if got := statusOf(t, req); got != http.StatusInternalServerError || req.attrs["answer_deadline"] != true {
		t.Errorf("request line = %+v, want status 500 and answer_deadline=true: the server's own deadline, no client that left", req.attrs)
	}
}

// TestRouteWithoutTheMarkRunsPastItsAnswer: a route that writes is mounted
// without EndsWithAnswer and keeps its context.
func TestRouteWithoutTheMarkRunsPastItsAnswer(t *testing.T) {
	ended := make(chan error, 1)
	srv, done := abortServer(t, http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-time.After(3 * shortAnswer):
		}
		ended <- r.Context().Err()
	}), shortAnswers)
	getInBackground(t, srv.URL)
	if err := recvWithin(t, ended, "the handler"); err != nil {
		t.Errorf("a route without the mark was cut off: %v", err)
	}
	waitDone(t, done)
}

// TestReadFollowsAMovedDeadline: what a handler does to the write deadline of
// its connection moves the end of its read with it, in every direction, and
// still reaches the connection.
func TestReadFollowsAMovedDeadline(t *testing.T) {
	// waitEnd reports how long the context lived after start, or 0 when it
	// still lives after within.
	waitEnd := func(ctx context.Context, start time.Time, within time.Duration) time.Duration {
		select {
		case <-ctx.Done():
			return time.Since(start)
		case <-time.After(time.Until(start.Add(within))):
			return 0
		}
	}
	for _, tc := range []struct {
		name string
		run  func(t *testing.T, w http.ResponseWriter, r *http.Request)
		// answered: the client gets the answer the handler wrote.
		answered bool
	}{
		{"kept ahead by a stream, then let go", func(t *testing.T, w http.ResponseWriter, r *http.Request) {
			rc := http.NewResponseController(w)
			for range 6 { // three server deadlines
				if err := rc.SetWriteDeadline(time.Now().Add(shortAnswer)); err != nil {
					t.Errorf("move the deadline: %v", err)
				}
				time.Sleep(shortAnswer / 2)
				if err := r.Context().Err(); err != nil {
					t.Errorf("the read ended while its deadline was ahead: %v", err)
					return
				}
				_, _ = io.WriteString(w, " ")
				_ = rc.Flush()
			}
			last := time.Now()
			_ = rc.SetWriteDeadline(last.Add(shortAnswer))
			if got := waitEnd(r.Context(), last, answerEndBound); got < shortAnswer {
				t.Errorf("after the last move the read ended after %v, want the moved deadline of %v", got, shortAnswer)
			}
		}, false},
		{"lifted", func(t *testing.T, w http.ResponseWriter, r *http.Request) {
			if err := http.NewResponseController(w).SetWriteDeadline(time.Time{}); err != nil {
				t.Errorf("lift the deadline: %v", err)
			}
			if got := waitEnd(r.Context(), time.Now(), 3*shortAnswer); got != 0 {
				t.Errorf("the read of an answer without a deadline ended after %v", got)
			}
			_, _ = io.WriteString(w, "late")
		}, true},
		{"set again after it was lifted", func(t *testing.T, w http.ResponseWriter, r *http.Request) {
			rc := http.NewResponseController(w)
			_ = rc.SetWriteDeadline(time.Time{})
			start := time.Now()
			_ = rc.SetWriteDeadline(start.Add(shortAnswer / 2))
			if got := waitEnd(r.Context(), start, answerEndBound); got < shortAnswer/2 {
				t.Errorf("the read ended after %v, want the deadline of %v", got, shortAnswer/2)
			}
		}, false},
		{"already passed when the read begins", func(t *testing.T, w http.ResponseWriter, r *http.Request) {
			_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(-time.Second))
			ctx, unbind := withAnswerDeadline(context.WithoutCancel(r.Context()))
			defer unbind()
			if ctx.Err() == nil {
				t.Error("a read that began past its deadline has a live context")
			}
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, done := abortServer(t, EndsWithAnswer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				tc.run(t, w, r)
			})), shortAnswers)
			err := recvWithin(t, getInBackground(t, srv.URL), "the client")
			waitDone(t, done)
			if (err == nil) != tc.answered {
				t.Errorf("client: %v, want an answer: %v", err, tc.answered)
			}
		})
	}
}

// TestReadsUnbindFromTheirAnswer: the timer runs only while a read is bound,
// and one read's end leaves the others of the same answer (a JSON-RPC batch)
// bound.
func TestReadsUnbindFromTheirAnswer(t *testing.T) {
	rw := &responseWriter{ResponseWriter: httptest.NewRecorder(), reqCtx: context.Background()}
	rw.deadline.at = time.Now().Add(shortAnswer)
	ctx := context.WithValue(context.Background(), requestLogKey{}, rw)
	_, unbindA := withAnswerDeadline(ctx)
	b, unbindB := withAnswerDeadline(ctx)
	unbindA()
	recvWithin(t, b.Done(), "the second read to end with the answer")
	unbindB()

	c := func() context.Context {
		rw.deadline.at = time.Now().Add(shortAnswer)
		c, unbindC := withAnswerDeadline(ctx)
		unbindC()
		return c
	}()
	if cause := context.Cause(c); !errors.Is(cause, context.Canceled) {
		t.Errorf("an unbound read's cause is %v, want the plain cancellation", cause)
	}
	if rw.deadline.timer.Stop() {
		t.Error("the timer still runs with no read bound")
	}
}

// closingWriter records the last write deadline its connection was given.
type closingWriter struct {
	http.ResponseWriter
	at atomic.Pointer[time.Time]
}

func (w *closingWriter) SetWriteDeadline(t time.Time) error { w.at.Store(&t); return nil }

// TestAnswerIsClosedBeforeItsReadEnds: the connection's own deadline runs on
// a timer that may come later than Logger's, and what the handler answers for
// its cut-off read must not get out in between. So the connection has the
// passed deadline by the time the read ends.
func TestAnswerIsClosedBeforeItsReadEnds(t *testing.T) {
	conn := &closingWriter{ResponseWriter: httptest.NewRecorder()}
	rw := &responseWriter{ResponseWriter: conn, reqCtx: context.Background()}
	rw.deadline.at = time.Now().Add(time.Millisecond)
	ctx, unbind := withAnswerDeadline(context.WithValue(context.Background(), requestLogKey{}, rw))
	defer unbind()
	recvWithin(t, ctx.Done(), "the read to end with its answer")
	if at := conn.at.Load(); at == nil || at.After(time.Now()) {
		t.Errorf("the connection's write deadline when the read ended = %v, want one that has passed", at)
	}
}

// TestClientThatLeavesAfterTheDeadlineIsNoAbort: once the server's deadline
// has ended the read, a client that closes its connection before the handler
// returns did not end it, and the failure stays an ERROR.
func TestClientThatLeavesAfterTheDeadlineIsNoAbort(t *testing.T) {
	logs := installRejectLogCapture(t)
	reqCtx, leave := context.WithCancel(context.Background())
	rw := &responseWriter{ResponseWriter: httptest.NewRecorder(), reqCtx: reqCtx}
	rw.deadline.at = time.Now().Add(time.Millisecond)
	ctx, unbind := withAnswerDeadline(context.WithValue(reqCtx, requestLogKey{}, rw))
	defer unbind()
	recvWithin(t, ctx.Done(), "the read to end with its answer")
	leave()
	logRequestError(ctx, "probe: read error", "error", ctx.Err())
	line := logs.withMsg("probe: read error")
	if len(line) != 1 || line[0].level != slog.LevelError || line[0].attrs["answer_deadline"] != true {
		t.Errorf("handler line = %+v, want one at ERROR with answer_deadline=true", line)
	}
}

// TestLeftoverReadLeavesTheNextAnswerAlone: a read still bound when its
// handler returned (a goroutine left behind) does not close the answer of
// the next request on the same connection when its own deadline comes.
func TestLeftoverReadLeavesTheNextAnswerAlone(t *testing.T) {
	leftover := make(chan context.Context, 1)
	var late context.Context
	srv, _ := abortServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/one" {
			_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(shortAnswer))
			ctx, _ := withAnswerDeadline(context.WithoutCancel(r.Context()))
			late = context.WithoutCancel(r.Context())
			leftover <- ctx
			return
		}
		time.Sleep(2 * shortAnswer)
		_, _ = io.WriteString(w, "two")
	}), nil)
	client := &http.Client{Transport: &http.Transport{}} // keeps the connection
	for _, path := range []string{"/one", "/two"} {
		resp, err := client.Get(srv.URL + path)
		if err != nil {
			t.Fatalf("GET %s: %v", path, err)
		}
		if _, err := io.ReadAll(resp.Body); err != nil {
			t.Fatalf("GET %s: %v", path, err)
		}
		_ = resp.Body.Close()
	}
	if ctx := <-leftover; ctx.Err() == nil {
		t.Error("the read left behind still runs")
	}
	if ctx, unbind := withAnswerDeadline(late); ctx != late {
		unbind()
		t.Error("a read could be bound to an answer that is over")
	}
}

// TestMCPToolEndsWithItsAnswerByItsHint: on /mcp the annotation decides for
// the deadline as for the client that leaves, on every protocol.
func TestMCPToolEndsWithItsAnswerByItsHint(t *testing.T) {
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
			ended := make(chan error, 1)
			server := mcp.NewServer(&mcp.Implementation{Name: "probe", Version: "0"}, nil)
			addMCPTool(server, &mcp.Tool{Name: "query", Annotations: &mcp.ToolAnnotations{ReadOnlyHint: tc.readOnly}},
				func(ctx context.Context, _ *mcp.CallToolRequest, _ queryInput) (*mcp.CallToolResult, any, error) {
					select {
					case <-ctx.Done():
					case <-time.After(3 * shortAnswer):
					}
					ended <- context.Cause(ctx)
					return &mcp.CallToolResult{}, nil, nil
				})
			h := withMCPRequestContext(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server },
				&mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true}))
			srv, done := abortServer(t, h, shortAnswers)
			body, hdr := mcpQueryCallFor(tc.modern)
			postInBackground(t, srv.URL, body, hdr)
			cause := recvWithin(t, ended, "the tool")
			if want := map[bool]error{true: errAnswerDeadline, false: nil}[tc.readOnly]; cause != want { //nolint:errorlint // the sentinel itself
				t.Errorf("the tool ended with cause %v, want %v", cause, want)
			}
			waitDone(t, done)
		})
	}
}

// TestMCPQueryKeepsItsReadsAlive: the keepalive of query keeps the answer's
// deadline ahead, so a query that takes four of the server's deadlines runs
// to its end on a live context and its answer arrives.
func TestMCPQueryKeepsItsReadsAlive(t *testing.T) {
	shrinkHeartbeat(t, shortAnswer/5, shortAnswer)
	ended := make(chan error, 1)
	h := NewMCPHandler(MCPConfig{QueryHandler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-time.After(4 * shortAnswer):
		}
		ended <- context.Cause(r.Context())
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "answer": "made-it", "sources": []any{}})
	})})
	srv, done := abortServer(t, withTestAuth(h), shortAnswers)
	resp := mcpPost(t, context.Background(), srv.URL, mcpQueryCall, nil)
	body, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if cause := recvWithin(t, ended, "the query"); cause != nil {
		t.Errorf("the query was cut off: %v", cause)
	}
	if err != nil || !strings.Contains(string(body), "made-it") {
		t.Errorf("answer = %q, %v; want made-it", body, err)
	}
	waitDone(t, done)
}

// TestMCPBatchKeepsAReadWithItsAnswer: a batch is one answer. The keepalive of
// its query moves the deadline for the search beside it as well.
func TestMCPBatchKeepsAReadWithItsAnswer(t *testing.T) {
	shrinkHeartbeat(t, shortAnswer/5, shortAnswer)
	queryDone, readEnded := make(chan struct{}), make(chan error, 1)
	server := mcp.NewServer(&mcp.Implementation{Name: "probe", Version: "0"}, nil)
	read := &mcp.ToolAnnotations{ReadOnlyHint: true}
	addMCPTool(server, &mcp.Tool{Name: "query", Annotations: read},
		func(ctx context.Context, _ *mcp.CallToolRequest, _ queryInput) (*mcp.CallToolResult, any, error) {
			defer close(queryDone)
			defer armMCPKeepalive(ctx)()
			time.Sleep(4 * shortAnswer)
			return &mcp.CallToolResult{}, nil, nil
		})
	addMCPTool(server, &mcp.Tool{Name: "search", Annotations: read},
		func(ctx context.Context, _ *mcp.CallToolRequest, _ queryInput) (*mcp.CallToolResult, any, error) {
			select {
			case <-ctx.Done():
			case <-queryDone:
			}
			readEnded <- context.Cause(ctx)
			return &mcp.CallToolResult{}, nil, nil
		})
	h := withMCPKeepalive(withMCPRequestContext(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server },
		&mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true})))
	srv, done := abortServer(t, h, shortAnswers)
	call := strings.Replace(strings.Replace(mcpQueryCall, `"id":1`, `"id":2`, 1), `"name":"query"`, `"name":"search"`, 1)
	resp := mcpPost(t, context.Background(), srv.URL, "["+mcpQueryCall+","+call+"]", map[string]string{"Mcp-Protocol-Version": "2025-03-26"})
	if body, err := io.ReadAll(resp.Body); err != nil || !strings.Contains(string(body), `"id":2`) {
		t.Errorf("answer = %q, %v; want the batch's", body, err)
	}
	_ = resp.Body.Close()
	if cause := recvWithin(t, readEnded, "the read of the batch"); cause != nil {
		t.Errorf("the read was cut off beside a query that kept the answer alive: %v", cause)
	}
	waitDone(t, done)
}

// readsActions are the actions of /api/manage that end with their answer, by
// name. Whoever marks another says here that no shape of its request writes,
// books, locks or calls a model on the request's context: a cut leaves
// nothing half done. call-archive-report holds a lock, shared, for its one read
// transaction, and a cut ends both.
var readsActions = []string{
	"api-key-list", "backend-list", "block-grant-list", "blocks-audit-status", "blocks-classify-status",
	"blocks-dates-status", "call-archive-report", "disable-profile-list", "dream-review", "dream-stats", "embed-migration-failures",
	"embed-migration-models", "forge-conflict-list", "forge-sync-status", "get", "guard-list", "guard-stats",
	"issue-get", "issue-list", "list-categories", "list-meta", "mcp-client-list", "model-alias-list",
	"model-alias-preview", "model-consumer-get", "model-consumer-list", "model-key-history",
	"model-recording-consumers", "model-recording-list", "oauth-identity-list", "oauth-provider-list",
	"scope-list", "scope-overview", "stats", "tenant-get", "tenant-grant-list", "tenant-list", "tenant-quota-get",
	"tenant-usage-get", "type-get", "type-list",
}

func TestManageActionsThatEndWithTheirAnswer(t *testing.T) {
	var got []string
	for name, action := range manageActions {
		if action.reads {
			got = append(got, name)
		}
	}
	slices.Sort(got)
	if !slices.Equal(got, readsActions) {
		t.Errorf("actions marked reads = %v, want %v: does the new one write, book or lock on the request's context?", got, readsActions)
	}
}

// TestBlobActionsThatEndWithTheirAnswer is the same list for
// /api/blob/manage, under the same rule.
func TestBlobActionsThatEndWithTheirAnswer(t *testing.T) {
	var got []string
	for name, action := range blobActions {
		if action.reads {
			got = append(got, name)
		}
	}
	slices.Sort(got)
	if want := []string{"get", "list", "stats"}; !slices.Equal(got, want) {
		t.Errorf("blob actions marked reads = %v, want %v: does the new one write, book or lock on the request's context?", got, want)
	}
}

// TestManageBindsByTheRowsMark: the dispatcher hands a marked row a context
// that ends with the answer, and any other row the request's own.
func TestManageBindsByTheRowsMark(t *testing.T) {
	for _, reads := range []bool{true, false} {
		var once sync.Once
		ended := make(chan error, 1)
		probe := func(_ *ManageHandler, _ http.ResponseWriter, r *http.Request, _ *auth.AuthResult, _ manageRequest) {
			select {
			case <-r.Context().Done():
			case <-time.After(3 * shortAnswer):
			}
			once.Do(func() { ended <- context.Cause(r.Context()) })
		}
		h := &ManageHandler{}
		srv, done := abortServer(t, withTestAuth(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			h.handleManage(w, r, map[string]manageAction{"probe": {tier: tierOpen, reads: reads, handle: probe}})
		})), shortAnswers)
		postInBackground(t, srv.URL, `{"action":"probe"}`, nil)
		cause := recvWithin(t, ended, "the action")
		if want := map[bool]error{true: errAnswerDeadline, false: nil}[reads]; cause != want { //nolint:errorlint // the sentinel itself
			t.Errorf("reads=%v: the action ended with cause %v, want %v", reads, cause, want)
		}
		waitDone(t, done)
	}
}
