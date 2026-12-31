//go:build integration

// A request that only reads ends with the write deadline of its answer, a
// request that writes does not (handler/answer_deadline.go). The production
// router runs on a real http.Server; a lock parks each request in a statement
// past its deadline, and the test looks at what the database still runs.
//
// A read is cut off wherever its deadline finds it, on its way to the
// statement as well, and that way has no bound: the check of the key alone
// waits for a commit. A case about the statement therefore sets the deadline
// itself, once it has seen the statement wait (openServer). Where it does not
// matter how far the request got, the deadline is the server's WriteTimeout,
// which stands for ctxd's 120 s.
//
//	go test -tags=integration ./cmd/ctxd/ -run 'EndWithTheirAnswer|EndsWithItsAnswer|PastItsAnswer|WriteTimeout' -count=1 -v
package main

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/handler"
	"github.com/GottZ/ctx/internal/schemacontract"
	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

// getsPastTheirAnswer are the GET routes that are not mounted with
// handler.EndsWithAnswer, with the reason. A new GET route goes into this
// list or into readsByGet.
var getsPastTheirAnswer = map[string]string{
	"/health": "its checks run on contexts of their own, under 4 s",
	"/.well-known/oauth-authorization-server":   "no statement",
	"/.well-known/oauth-protected-resource":     "no statement",
	"/.well-known/oauth-protected-resource/mcp": "no statement",
	"/authorize":                "one handler with the POST that writes the code",
	"/auth/login/{provider}":    "writes the login state",
	"/auth/callback/{provider}": "writes the session",
	"/mcp":                      "bound per tool (handler/mcp_cancel.go)",
	"/api/events":               "a stream, it moves its own deadline",
	"/api/project/events":       "a stream, it moves its own deadline",
	"/api/img/{sig}":            "no statement",
}

// readsByGet are the GET routes mounted with handler.EndsWithAnswer, by name.
// Whoever adds one has read what it runs on the request's context, down into
// the store: nothing there writes, books or locks a row, and no failed read
// passes for a whole one, in a result kept for other requests or in front of a
// booking. The write deadline can cut it off at any of its statements. What
// must outlive the request runs on a context of its own: the record of the
// read (store.RecordBlockReads, the row of a graph read), a build others wait
// for (sharedbuild).
var readsByGet = []string{
	"/api/audit", "/api/chat/sessions", "/api/chat/sessions/{id}", "/api/contract",
	"/api/graph/all", "/api/graph/category-hues", "/api/graph/cluster", "/api/graph/ego", "/api/graph/overview",
	"/api/llmlog", "/api/llmlog/{id}",
	"/api/project", "/api/project/{id}", "/api/project/{id}/board", "/api/project/{id}/issues",
	"/api/project/{id}/issues/{block_id}", "/api/project/{id}/issues/{block_id}/comments", "/api/project/{id}/sync",
	"/api/secrets", "/api/session/keys", "/api/settings", "/api/settings/{key}", "/api/status",
	"/api/types", "/api/types/{name}", "/api/usage", "/api/usage/consumers", "/api/whoami",
}

// readsByPost are the POST routes that only read, under the same rule. No
// other route that is not a GET is mounted with handler.EndsWithAnswer.
var readsByPost = []string{"/api/blob/fetch", "/api/blob/search", "/api/pack/export", "/api/recent", "/api/search"}

// TestRoutesThatEndWithTheirAnswer: every GET route is named above, as bound
// to its answer or as not bound, and mounted the way it is named; of the
// others exactly the reading POSTs are bound.
func TestRoutesThatEndWithTheirAnswer(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	mark := reflect.ValueOf(handler.EndsWithAnswer).Pointer()
	var gets, posts []string
	seen := map[string]bool{}
	err := chi.Walk(darkLaunchRouter(t), func(method, route string, _ http.Handler, mws ...func(http.Handler) http.Handler) error {
		route = strings.ReplaceAll(route, "/*/", "/")
		if route == "/v1/*" || route == "/v2/*" || strings.HasPrefix(route, "/v1/") || strings.HasPrefix(route, "/v2/") {
			return nil // the model API sets its answers' deadlines itself
		}
		marked := false
		for _, mw := range mws {
			marked = marked || reflect.ValueOf(mw).Pointer() == mark
		}
		if method != http.MethodGet {
			if marked && route != "/mcp" {
				posts = append(posts, method+" "+route)
			}
			return nil
		}
		reason, named := getsPastTheirAnswer[route]
		seen[route] = true
		if marked {
			gets = append(gets, route)
		}
		switch {
		case marked && named:
			t.Errorf("GET %s is bound to its answer, and named as not bound: %s", route, reason)
		case marked && !slices.Contains(readsByGet, route):
			t.Errorf("GET %s is bound to its answer and not in readsByGet: does anything it runs on the request's context write, book or lock, or keep or book a read that was cut off? "+
				"If not, name it there; if so, mount it without handler.EndsWithAnswer and name the reason in getsPastTheirAnswer", route)
		case !marked && !named:
			t.Errorf("GET %s is not bound to its answer: mount it with handler.EndsWithAnswer or name the reason in getsPastTheirAnswer", route)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	for route := range getsPastTheirAnswer {
		if !seen[route] {
			t.Errorf("GET %s is named here and not mounted", route)
		}
	}
	for _, route := range readsByGet {
		if !slices.Contains(gets, route) {
			t.Errorf("GET %s is in readsByGet and not mounted with handler.EndsWithAnswer", route)
		}
	}
	sort.Strings(posts)
	var want []string
	for _, p := range readsByPost {
		want = append(want, "POST "+p)
	}
	if !reflect.DeepEqual(posts, want) {
		t.Errorf("bound routes that are no GET = %v, want %v", posts, want)
	}
	t.Logf("%d GET and %d POST routes end with their answer", len(gets), len(posts))
}

// answerWindow is how long an answer can be written: the WriteTimeout of a
// test's server, or the time a test gives an answer it holds (openAnswer).
const answerWindow = 400 * time.Millisecond

// holdTable locks table in mode on a connection of its own until release.
func holdTable(t *testing.T, pool *pgxpool.Pool, table, mode string) (pid int32, release func()) {
	t.Helper()
	ctx := context.Background()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	released := false
	release = func() {
		if !released {
			released = true
			_ = tx.Rollback(ctx)
		}
	}
	t.Cleanup(release)
	if _, err := tx.Exec(ctx, `LOCK TABLE `+table+` IN `+mode+` MODE`); err != nil {
		t.Fatalf("lock %s: %v", table, err)
	}
	if err := tx.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&pid); err != nil {
		t.Fatal(err)
	}
	return pid, release
}

// waitParked waits until a statement behind pid's lock is there (want) or
// gone, at most within.
func waitParked(t *testing.T, pool *pgxpool.Pool, pid int32, want bool, within time.Duration) bool {
	t.Helper()
	for deadline := time.Now().Add(within); ; time.Sleep(5 * time.Millisecond) {
		var n int
		if err := pool.QueryRow(context.Background(),
			`SELECT count(*)::int FROM pg_stat_activity WHERE datname = current_database() AND $1::int = ANY(pg_blocking_pids(pid))`, pid).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if (n > 0) == want {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
	}
}

// send makes one request with the admin key in the background and returns the
// client's result: nil for a whole answer.
func (f *nulSweepFixture) send(t *testing.T, base, method, path, body string) <-chan error {
	t.Helper()
	req, err := http.NewRequestWithContext(context.Background(), method, base+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+f.keys["admin"])
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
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

// answerServer serves the production router; over receives one value when a
// request's handler has returned.
func (f *nulSweepFixture) answerServer(t *testing.T) (base string, over <-chan struct{}) {
	t.Helper()
	done := make(chan struct{}, 16)
	return timeoutServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() { done <- struct{}{} }()
		f.router.ServeHTTP(w, r)
	})), done
}

// timeoutServer serves h with answerWindow as its WriteTimeout.
func timeoutServer(t *testing.T, h http.Handler) (base string) {
	t.Helper()
	srv := httptest.NewUnstartedServer(h)
	srv.Config.WriteTimeout = answerWindow
	srv.Start()
	t.Cleanup(srv.Close)
	return srv.URL
}

// keptDeadline serves next and fails the test when a request moves its write
// deadline ahead or lifts it. Logger sets the one that has passed once more
// when it ends a read; that moves nothing, and shows which one Logger followed:
// the WriteTimeout after the request came, and not one of its own. Only the
// middlewares in front of Logger lie between; 3 s are generous for them.
func keptDeadline(t *testing.T, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		came := time.Now()
		next.ServeHTTP(&keptWriter{ResponseWriter: w, set: func(at time.Time) {
			switch {
			case at.IsZero():
				t.Errorf("%s %s lifted its write deadline", r.Method, r.URL.Path)
			case time.Until(at) > 0:
				t.Errorf("%s %s moved its write deadline to %v from now", r.Method, r.URL.Path, time.Until(at).Round(time.Millisecond))
			case at.Sub(came) > answerWindow+3*time.Second:
				t.Errorf("%s %s was ended by a deadline %v after it came, the WriteTimeout is %v", r.Method, r.URL.Path, at.Sub(came).Round(time.Millisecond), answerWindow)
			}
		}}, r)
	})
}

type keptWriter struct {
	http.ResponseWriter
	set func(at time.Time)
}

func (w *keptWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *keptWriter) SetWriteDeadline(at time.Time) error {
	w.set(at)
	return http.NewResponseController(w.ResponseWriter).SetWriteDeadline(at)
}

// openAnswer is a request to openServer. Its answer has no write deadline
// until the test sets one.
type openAnswer struct {
	rc   *http.ResponseController // on Logger's writer, which moves the end of a bound read with the deadline
	over chan struct{}            // closed when the request's handler has returned
	got  <-chan error             // the client's result, as send returns it
}

// closeIn sets the write deadline of the answer to answerWindow from now and
// returns now.
func (a openAnswer) closeIn(t *testing.T) (set time.Time) {
	t.Helper()
	set = time.Now()
	if err := a.rc.SetWriteDeadline(set.Add(answerWindow)); err != nil {
		t.Fatalf("set the write deadline: %v", err)
	}
	return set
}

// openServer serves the production router without a WriteTimeout, every route
// with one middleware more, right behind Logger: it hands the request to the
// test. ask sends a request and returns once a statement of it waits behind
// pid's lock. A request that ends without one fails the test at once.
func (f *nulSweepFixture) openServer(t *testing.T) (ask func(t *testing.T, pid int32, method, path, body, what string) openAnswer) {
	t.Helper()
	came := make(chan openAnswer, 1)
	hand := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			a := openAnswer{rc: http.NewResponseController(w), over: make(chan struct{})}
			defer close(a.over)
			came <- a
			next.ServeHTTP(w, r)
		})
	}
	logger := reflect.ValueOf(handler.Logger).Pointer()
	router := chi.NewRouter()
	err := chi.Walk(f.router.(chi.Routes), func(method, route string, h http.Handler, mws ...func(http.Handler) http.Handler) error {
		i := slices.IndexFunc(mws, func(mw func(http.Handler) http.Handler) bool { return reflect.ValueOf(mw).Pointer() == logger })
		if i < 0 {
			return fmt.Errorf("%s %s is mounted without Logger", method, route)
		}
		router.With(slices.Insert(slices.Clone(mws), i+1, hand)...).Method(method, route, h)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(router)
	t.Cleanup(srv.Close)
	return func(t *testing.T, pid int32, method, path, body, what string) openAnswer {
		t.Helper()
		t.Cleanup(srv.CloseClientConnections) // a request that a failed case leaves has no deadline: it ends with its client
		got := f.send(t, srv.URL, method, path, body)
		select {
		case a := <-came:
			a.got = got
			testdb.WaitBlockedBy(t, f.pool, uint32(pid), a.over, what, "") //nolint:gosec // G115: a backend's pid
			return a
		case err := <-got: // answered in front of Logger, or before this select looked
			select {
			case <-came: // or the next case takes it for its own
			default:
			}
			t.Fatalf("%s %s: %s never waited behind the lock, the client got its answer (%v)", method, path, what, err)
			return openAnswer{}
		}
	}
}

func mcpCall(tool, args string) string {
	return `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"` + tool + `","arguments":` + args + `}}`
}

// boundRead is a request that only reads, with a table it reads.
type boundRead struct{ name, method, path, body, table string }

// boundReads are one request and more per kind of route: a POST and a GET that
// read, an action of /api/manage and of /api/blob/manage, a tool of /mcp. id is
// the block of answerBlock.
func boundReads(id string) []boundRead {
	const blocks, blobs = "context_blocks", "context_blobs"
	return []boundRead{
		{"search", "POST", "/api/search", `{"query":"q"}`, blocks},
		{"recent", "POST", "/api/recent", `{}`, blocks},
		{"blob search", "POST", "/api/blob/search", `{"query":"q"}`, blobs},
		{"types", "GET", "/api/types", "", "context_block_types"},
		{"projects", "GET", "/api/project", "", "context_projects"},
		{"settings", "GET", "/api/settings", "", "context_settings"},
		{"llmlog", "GET", "/api/llmlog", "", "context_llm_log"},
		{"chat sessions", "GET", "/api/chat/sessions", "", "context_chat_sessions"},
		{"graph all", "GET", "/api/graph/all", "", blocks},
		{"graph ego", "GET", "/api/graph/ego?block=" + id, "", blocks},
		{"graph overview", "GET", "/api/graph/overview", "", "graph_cluster_node"},
		{"graph overview, at its last read", "GET", "/api/graph/overview", "", "graph_overview_meta"},
		{"graph cluster", "GET", "/api/graph/cluster?cluster=" + id, "", "graph_cluster_topic"},
		{"graph cluster, at its last read", "GET", "/api/graph/cluster?cluster=" + id, "", "graph_overview_meta"},
		{"manage stats", "POST", "/api/manage", `{"action":"stats"}`, blocks},
		{"manage guard-list", "POST", "/api/manage", `{"action":"guard-list"}`, blocks},
		{"blob manage list", "POST", "/api/blob/manage", `{"action":"list"}`, blobs},
		{"mcp search", "POST", "/mcp", mcpCall("search", `{"query":"q"}`), blocks},
		{"mcp recent", "POST", "/mcp", mcpCall("recent", `{}`), blocks},
	}
}

// TestReadStatementEndsWithItsAnswer: the statement of a read is gone from
// pg_stat_activity once the write deadline has passed, with its lock still
// held and its client still there. A graph route that is cut off in its read
// has not read: it books no row.
func TestReadStatementEndsWithItsAnswer(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	f := nulSweepRouter(t, mapsOn)
	ask := f.openServer(t)
	for _, tc := range boundReads(f.answerBlock(t)) {
		t.Run(tc.name, func(t *testing.T) {
			pid, release := holdTable(t, f.pool, tc.table, "ACCESS EXCLUSIVE")
			defer release()
			a := ask(t, pid, tc.method, tc.path, tc.body, "the request")
			set := a.closeIn(t)
			if !waitParked(t, f.pool, pid, false, answerWindow+3*time.Second) {
				release()
				t.Errorf("the statement still ran %v after the write deadline was set to %v", time.Since(set).Round(time.Millisecond), answerWindow)
			} else if took := time.Since(set); took < answerWindow {
				t.Errorf("the statement ended after %v, before the write deadline of %v", took, answerWindow)
			} else {
				t.Logf("the statement is gone %v after the write deadline was set to %v", took.Round(time.Millisecond), answerWindow)
			}
			if err := <-a.got; err == nil {
				t.Error("the client got a whole answer past the write deadline")
			}
			<-a.over
		})
	}
	if n := f.graphBookings(t); n != 0 {
		t.Errorf("%d graph rows booked for reads that were cut off", n)
	}
}

// endsAtWriteTimeout sends r to a server whose WriteTimeout is answerWindow.
// end waits for the end of the request, at most until hang, and checks that it
// came at the WriteTimeout and not before it, without an answer.
func (f *nulSweepFixture) endsAtWriteTimeout(t *testing.T, hang context.Context, base string, r boundRead) (end func()) {
	t.Helper()
	start := time.Now()
	got := f.send(t, base, r.method, r.path, r.body)
	took := make(chan time.Duration, 1)
	var err error
	go func() {
		err = <-got
		took <- time.Since(start)
	}()
	return func() {
		t.Helper()
		select {
		case after := <-took:
			if after < answerWindow {
				t.Errorf("%s: the request ended after %v, before the WriteTimeout of %v", r.name, after, answerWindow)
			}
			if err == nil {
				t.Errorf("%s: the client got a whole answer past the WriteTimeout", r.name)
			}
		case <-hang.Done():
			t.Errorf("%s: the request still runs past the WriteTimeout of %v", r.name, answerWindow)
		}
	}
}

// TestReadEndsAtTheServersWriteTimeout: a read ends at the WriteTimeout of its
// server and not before it, and moves its deadline nowhere: every table of the
// reads is locked, and their clients still wait. How far a request got by
// then does not matter here, so all of them run at once.
func TestReadEndsAtTheServersWriteTimeout(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	f := nulSweepRouter(t, mapsOn)
	base := timeoutServer(t, keptDeadline(t, f.router))
	reads := boundReads(f.answerBlock(t))
	hang := testdb.HangGuard(t)

	var tables []string
	for _, r := range reads {
		tables = append(tables, r.table)
	}
	slices.Sort(tables)
	_, release := holdTable(t, f.pool, strings.Join(slices.Compact(tables), ", "), "ACCESS EXCLUSIVE")
	defer release()
	var ends []func()
	for _, r := range reads {
		ends = append(ends, f.endsAtWriteTimeout(t, hang, base, r))
	}
	for _, end := range ends {
		end()
	}
	release() // requests that still run may hold every connection of the pool
	if n := f.graphBookings(t); n != 0 {
		t.Errorf("%d graph rows booked for reads that were cut off", n)
	}
}

// TestContractRefreshEndsWithItsAnswer: a fresh check of the schema's contract
// that waits for a lock ends its request at the write deadline of the answer.
// The check is not the request's: it goes on, and stores its report once the
// lock is gone.
func TestContractRefreshEndsWithItsAnswer(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	f := nulSweepRouter(t, nil)
	ask := f.openServer(t)
	if _, err := schemacontract.RunCheckSingleFlight(context.Background(), f.pool); err != nil {
		t.Fatalf("a check that nothing holds: %v", err)
	}
	before, _ := schemacontract.LatestReport()
	if before.Status != schemacontract.StatusOK {
		t.Fatalf("the report before: %s %+v", before.Status, before.Drifts)
	}

	pid, release := holdTable(t, f.pool, "_migrations", "ACCESS EXCLUSIVE")
	a := ask(t, pid, "GET", "/api/contract?refresh=1", "", "the check")
	set := a.closeIn(t)
	select {
	case <-a.over:
		if took := time.Since(set); took < answerWindow {
			t.Errorf("the request ended after %v, before the write deadline of %v", took, answerWindow)
		}
	case <-time.After(answerWindow + 2*time.Second):
		t.Errorf("the request still waits %v after its write deadline was set to %v", time.Since(set).Round(time.Millisecond), answerWindow)
	}
	if !waitParked(t, f.pool, pid, true, 0) {
		t.Error("the check ended with the request")
	}
	if now, _ := schemacontract.LatestReport(); !now.CheckedAt.Equal(before.CheckedAt) {
		t.Errorf("a report was stored before the check was done: %s", now.Status)
	}
	release()
	if err := <-a.got; err == nil {
		t.Error("the client got a whole answer past the write deadline")
	}
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if now, _ := schemacontract.LatestReport(); !now.CheckedAt.Equal(before.CheckedAt) {
			if now.Status != schemacontract.StatusOK {
				t.Errorf("the check stored %s %+v, want ok", now.Status, now.Drifts)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the check stored no report once the lock was gone")
		}
	}

	// The same at the WriteTimeout of its server. Behind the check above and not
	// beside it: that one goes on for sharedbuild.Linger only once its last
	// caller has left, and the way of a second one to it has no bound.
	_, release = holdTable(t, f.pool, "_migrations", "ACCESS EXCLUSIVE")
	defer release()
	f.endsAtWriteTimeout(t, testdb.HangGuard(t), timeoutServer(t, keptDeadline(t, f.router)),
		boundRead{name: "a refresh", method: "GET", path: "/api/contract?refresh=1"})()
}

// mapsOn opens the two gates of the topic map's routes.
var mapsOn = map[string]string{"CTX_GRAPH_OVERVIEW_ENABLED": "true", "CTX_CLUSTER_ROUTE_ENABLED": "true"}

// answerBlock writes one block, a topic of the map that holds it, and returns
// the id of both: not over a route, whose work after the answer would park at
// the locks of these tests as well.
func (f *nulSweepFixture) answerBlock(t *testing.T) string {
	t.Helper()
	b, err := store.UpsertBlock(context.Background(), f.pool, "learnings", "mc3", "a block of the graph", nil, nil, "private", true,
		store.SensitivityWrite{Value: backends.SensPublic, Manual: true}, "knowledge")
	if err != nil {
		t.Fatal(err)
	}
	for _, sql := range []string{
		`INSERT INTO graph_cluster_topic (topic_id, scope, label, label_source, label_built_at, label_stale) VALUES ($1::uuid, 'private', 'mc3', 'fallback', now(), false)`,
		`INSERT INTO graph_cluster_node (cluster_id, scope, size, repr_block_id, repr_title, repr_quality, category_counts, topic_id)
		 VALUES ($1::uuid, 'private', 1, $1::uuid, 'mc3', 1, '{"learnings":1}'::jsonb, $1::uuid)`,
		`INSERT INTO graph_cluster_member (block_id, cluster_id, scope) VALUES ($1::uuid, $1::uuid, 'private')`,
	} {
		if _, err := f.pool.Exec(context.Background(), sql, b.ID); err != nil {
			t.Fatal(err)
		}
	}
	return b.ID
}

func (f *nulSweepFixture) graphBookings(t *testing.T) (n int) {
	t.Helper()
	if err := f.pool.QueryRow(context.Background(),
		`SELECT count(*)::int FROM context_access_log WHERE action LIKE 'graph%'`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// TestGraphReadIsBookedPastItsAnswer: a graph read whose answer runs out of
// time after its read, at its booking, books the one row of it.
func TestGraphReadIsBookedPastItsAnswer(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	f := nulSweepRouter(t, mapsOn)
	ask := f.openServer(t)
	id := f.answerBlock(t)
	for i, tc := range []struct{ name, path string }{
		{"all", "/api/graph/all"}, {"ego", "/api/graph/ego?block=" + id}, {"overview", "/api/graph/overview"}, {"cluster", "/api/graph/cluster?cluster=" + id},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// SHARE parks the booking and lets the rate limit count the rows.
			pid, release := holdTable(t, f.pool, "context_access_log", "SHARE")
			a := ask(t, pid, "GET", tc.path, "", "the booking of the read")
			a.closeIn(t)
			if waitParked(t, f.pool, pid, false, 3*answerWindow) {
				t.Error("the booking was cut off at the write deadline of the answer")
			}
			release()
			if err := <-a.got; err == nil {
				t.Error("the client got its answer: the booking did not run past the deadline, the test proves nothing")
			}
			<-a.over
			if n := f.graphBookings(t); n != i+1 {
				t.Errorf("%d graph rows after %d reads", n, i+1)
			}
		})
	}
}

// TestWriteRunsPastItsAnswer: a write parked past the write deadline of its
// answer goes on: the block is committed and its write is booked, as if the
// client had got its answer. (POST /api/store books on a goroutine of its own
// after the answer, so only the tool can be parked at its booking.)
func TestWriteRunsPastItsAnswer(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	f := nulSweepRouter(t, nil)
	base, over := f.answerServer(t)
	ctx := context.Background()
	for _, tc := range []struct{ name, path, body, title, table string }{
		{"POST /api/store, in its write", "/api/store", `{"category":"learnings","title":"mc2 a","content":"one"}`, "mc2 a", "context_blocks"},
		{"mcp store, in its write", "/mcp", mcpCall("store", `{"category":"learnings","title":"mc2 c","content":"three"}`), "mc2 c", "context_blocks"},
		{"mcp store, at its booking", "/mcp", mcpCall("store", `{"category":"learnings","title":"mc2 d","content":"four"}`), "mc2 d", "context_access_log"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// SHARE parks the write and lets the reads before it pass.
			pid, release := holdTable(t, f.pool, tc.table, "SHARE")
			got := f.send(t, base, "POST", tc.path, tc.body)
			testdb.WaitBlockedBy(t, f.pool, uint32(pid), over, "the write", "") //nolint:gosec // G115: a backend's pid
			if waitParked(t, f.pool, pid, false, 3*answerWindow) {
				t.Error("the write was cut off at the write deadline of its answer")
			}
			release()
			if err := <-got; err == nil {
				t.Error("the client got its answer: the write did not run past the deadline, the test proves nothing")
			}
			<-over
			var booked int
			for deadline := time.Now().Add(10 * time.Second); booked == 0 && time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
				if err := f.pool.QueryRow(ctx, `SELECT count(*)::int FROM context_access_log l JOIN context_blocks b ON b.id = l.block_id
					WHERE b.title = $1 AND l.action = 'write'`, tc.title).Scan(&booked); err != nil {
					t.Fatal(err)
				}
			}
			if booked != 1 {
				t.Errorf("%d bookings of the written block, want 1", booked)
			}
		})
	}
}
