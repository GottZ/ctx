//go:build integration

package main

// query.rate_limit_read counts the graph reads of a key that are under way:
// their rows are written at their end only, and by those alone any number of
// reads at the same time would pass.
//
//	go test -tags=integration ./cmd/ctxd/ -run TestGraphReadsUnderWayCountForTheReadRate -count=1 -v

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestGraphReadsUnderWayCountForTheReadRate(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	f := nulSweepRouter(t, map[string]string{"CTX_GRAPH_OVERVIEW_ENABLED": "true", "CTX_CLUSTER_ROUTE_ENABLED": "true",
		"CTX_CLUSTER_EGO_ANNOTATE": "true", "CTX_RATE_LIMIT_READ": "1"})
	leaving := make(chan struct{}, 1) // the handler of a request whose client left has returned
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.router.ServeHTTP(w, r)
		if r.Context().Err() != nil {
			leaving <- struct{}{}
		}
	}))
	t.Cleanup(srv.Close)
	id := f.answerBlock(t)

	// get starts one read; its status comes on the channel, 0 for none.
	get := func(ctx context.Context, path string) <-chan int {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+f.keys["admin"])
		status := make(chan int, 1)
		go func() {
			resp, err := (&http.Transport{DisableKeepAlives: true}).RoundTrip(req)
			if err != nil {
				status <- 0
				return
			}
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
			status <- resp.StatusCode
		}()
		return status
	}
	ctx := context.Background()
	for _, tc := range []struct{ name, path, table string }{
		{"all", "/api/graph/all", "context_blocks"},
		{"ego", "/api/graph/ego?block=" + id, "context_blocks"},
		{"overview", "/api/graph/overview", "graph_cluster_node"},
		{"cluster", "/api/graph/cluster?cluster=" + id, "graph_cluster_topic"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := f.pool.Exec(ctx, `DELETE FROM context_access_log`); err != nil {
				t.Fatal(err)
			}
			pid, release := holdTable(t, f.pool, tc.table, "ACCESS EXCLUSIVE")
			parked := func(ctx context.Context) <-chan int {
				t.Helper()
				status := get(ctx, tc.path)
				if !waitParked(t, f.pool, pid, true, 10*time.Second) {
					t.Fatal("the read never reached its statement")
				}
				return status
			}
			// A read that is cut off gives its place back.
			lctx, leave := context.WithCancel(ctx)
			left := parked(lctx)
			leave()
			<-left
			select {
			case <-leaving:
			case <-time.After(5 * time.Second):
				t.Fatal("the read did not end with its client")
			}
			if !waitParked(t, f.pool, pid, false, 5*time.Second) { // or the next one is taken for it
				t.Fatal("the statement did not end with its read")
			}
			first := parked(ctx)
			select {
			case got := <-get(ctx, tc.path):
				if got != http.StatusTooManyRequests {
					t.Errorf("a second read beside the first answered %d, want 429 at a limit of 1", got)
				}
			case <-time.After(3 * time.Second):
				t.Error("a second read waits beside the first, want 429 at a limit of 1")
			}
			if n := f.graphBookings(t); n != 0 {
				t.Errorf("%d graph rows with no read done", n)
			}
			release()
			if got := <-first; got != http.StatusOK {
				t.Errorf("the first read answered %d", got)
			}
			if n := f.graphBookings(t); n != 1 {
				t.Errorf("%d graph rows after one read", n)
			}
			if got := <-get(ctx, tc.path); got != http.StatusTooManyRequests {
				t.Errorf("a read after the first answered %d, want 429: its row counts", got)
			}
		})
	}
	// Behind its row a read of all or ego still names the topics of its nodes.
	// It does not count for that time: the row does.
	for _, path := range []string{"/api/graph/all", "/api/graph/ego?block=" + id} {
		t.Run("booked, not answered: "+path[:len("/api/graph/all")], func(t *testing.T) {
			if _, err := f.pool.Exec(ctx, `DELETE FROM context_access_log`); err != nil {
				t.Fatal(err)
			}
			pid, release := holdTable(t, f.pool, "graph_cluster_topic", "ACCESS EXCLUSIVE")
			first := get(ctx, path)
			if !waitParked(t, f.pool, pid, true, 10*time.Second) {
				t.Fatal("the read never reached the topics")
			}
			if n := f.graphBookings(t); n != 1 {
				t.Fatalf("%d graph rows at the topics, want 1", n)
			}
			// The row leaves the window: now nothing counts.
			if _, err := f.pool.Exec(ctx, `DELETE FROM context_access_log`); err != nil {
				t.Fatal(err)
			}
			second := get(ctx, path)
			select {
			case got := <-second:
				t.Errorf("a read beside one that is booked answered %d, want it let through", got)
				second = nil
			case <-time.After(300 * time.Millisecond): // at the topics as well
			}
			release()
			<-first
			if second != nil {
				if got := <-second; got != http.StatusOK {
					t.Errorf("the second read answered %d", got)
				}
			}
		})
	}
}
