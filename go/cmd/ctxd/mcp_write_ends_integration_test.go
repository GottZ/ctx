//go:build integration

package main

// A store over /mcp ends where the same store over POST /api/store ends, on
// the production router: with its client while the write waits, not in the
// middle of its COMMIT, and at the bound of its afterwork once the write is
// committed.
//
//	go test -tags=integration ./cmd/ctxd/ -run TestMCPStoreEndsWhereItsRestTwinEnds -count=1 -v

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestMCPStoreEndsWhereItsRestTwinEnds(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	f := nulSweepRouter(t, nil)
	over := make(chan struct{}, 4)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() { over <- struct{}{} }()
		f.router.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	ctx := context.Background()

	// call sends the store of title over path; leave ends its client.
	call := func(t *testing.T, path, title string) (leave context.CancelFunc) {
		t.Helper()
		body := `{"category":"learnings","title":"` + title + `","content":"` + title + `"}`
		if path == "/mcp" {
			body = mcpCall("store", body)
		}
		cctx, cancel := context.WithCancel(ctx)
		req, err := http.NewRequestWithContext(cctx, "POST", srv.URL+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+f.keys["admin"])
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		go func() {
			if resp, err := (&http.Transport{DisableKeepAlives: true}).RoundTrip(req); err == nil {
				_ = resp.Body.Close()
			}
		}()
		return cancel
	}
	// state is the block of title and its bookings.
	state := func(t *testing.T, title string) (blocks, booked int) {
		t.Helper()
		if err := f.pool.QueryRow(ctx, `SELECT count(DISTINCT b.id)::int, count(l.id)::int FROM context_blocks b
			LEFT JOIN context_access_log l ON l.block_id = b.id AND l.action = 'write' WHERE b.title = $1`, title).Scan(&blocks, &booked); err != nil {
			t.Fatal(err)
		}
		return blocks, booked
	}

	t.Run("its client leaves while the write waits", func(t *testing.T) {
		for _, path := range []string{"/api/store", "/mcp"} {
			title := "mc4 left " + path
			pid, release := holdTable(t, f.pool, "context_blocks", "SHARE")
			leave := call(t, path, title)
			defer leave()
			if !waitParked(t, f.pool, pid, true, 10*time.Second) {
				t.Fatalf("%s: the write never reached its statement", path)
			}
			leave()
			if !waitParked(t, f.pool, pid, false, 3*time.Second) { // the lock is still held
				t.Errorf("%s: the write still waits 3 s after its client left", path)
				release()
			}
			<-over
			release()
			if blocks, booked := state(t, title); blocks != 0 || booked != 0 {
				t.Errorf("%s: %d blocks and %d bookings of a write that was given up", path, blocks, booked)
			}
		}
	})

	t.Run("its client leaves during its COMMIT", func(t *testing.T) {
		for _, ddl := range []string{
			`CREATE FUNCTION mc4_hold_commit() RETURNS trigger LANGUAGE plpgsql AS
			 $$ BEGIN PERFORM 1 FROM mc4_held; RETURN NULL; END $$`,
			`CREATE TABLE mc4_held ()`,
			`CREATE CONSTRAINT TRIGGER mc4_hold_commit AFTER INSERT ON context_blocks
			 DEFERRABLE INITIALLY DEFERRED FOR EACH ROW WHEN (NEW.title LIKE 'mc4 commit%') EXECUTE FUNCTION mc4_hold_commit()`,
		} {
			if _, err := f.pool.Exec(ctx, ddl); err != nil {
				t.Fatal(err)
			}
		}
		for _, path := range []string{"/api/store", "/mcp"} {
			title := "mc4 commit " + path
			pid, release := holdTable(t, f.pool, "mc4_held", "ACCESS EXCLUSIVE")
			leave := call(t, path, title)
			defer leave()
			if !waitParked(t, f.pool, pid, true, 10*time.Second) {
				t.Fatalf("%s: the write never reached its COMMIT", path)
			}
			leave()
			if waitParked(t, f.pool, pid, false, 300*time.Millisecond) {
				t.Errorf("%s: the COMMIT was cut off when its client left", path)
			}
			release()
			<-over
			blocks, booked := state(t, title)
			for deadline := time.Now().Add(5 * time.Second); booked == 0 && time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
				blocks, booked = state(t, title) // POST /api/store books behind its answer
			}
			if blocks != 1 || booked != 1 {
				t.Errorf("%s: %d blocks and %d bookings, want one of each", path, blocks, booked)
			}
		}
	})

	// Both at once behind one lock, since each waits for its whole bound.
	t.Run("its booking waits", func(t *testing.T) {
		pid, release := holdTable(t, f.pool, "context_access_log", "SHARE")
		defer release()
		waiting := func() (n int) {
			if err := f.pool.QueryRow(ctx, `SELECT count(*)::int FROM pg_stat_activity
				WHERE datname = current_database() AND $1::int = ANY(pg_blocking_pids(pid))`, pid).Scan(&n); err != nil {
				t.Fatal(err)
			}
			return n
		}
		start := time.Now()
		paths := []string{"/api/store", "/mcp"}
		for _, path := range paths {
			defer call(t, path, "mc4 booking "+path)()
		}
		until := func(what string, within time.Duration, reached func(n int) bool) time.Duration {
			for !reached(waiting()) {
				if time.Since(start) > within {
					t.Fatalf("not %s after %v", what, within)
				}
				time.Sleep(5 * time.Millisecond)
			}
			return time.Since(start)
		}
		came := until("one at its booking", 9*time.Second, func(n int) bool { return n > 0 })
		apart := until("both at their bookings", 9*time.Second, func(n int) bool { return n == 2 }) - came
		first := until("one booking given up", 15*time.Second, func(n int) bool { return n < 2 })
		last := until("both bookings given up", 15*time.Second, func(n int) bool { return n == 0 })
		t.Logf("the bookings were given up after %v and %v", first, last)
		if last-first > apart+2*time.Second {
			t.Errorf("the two bookings end %v apart", last-first)
		}
		for _, path := range paths {
			<-over
			if blocks, _ := state(t, "mc4 booking "+path); blocks != 1 {
				t.Errorf("%s: %d blocks, want the one that was committed before its booking", path, blocks)
			}
		}
	})
}
