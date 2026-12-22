//go:build integration

// Issue #574 over the PRODUCTION router (recViewWorld: buildRouter, the
// model-key door, a server-admin's /api/manage calls) and a real database —
// what a recording consumer's request and its row do when the consumer's
// rights change while the recording itself takes its time:
//
//   - the grant withdrawn while the request is being held: 404, no backend
//     call, the row with the request and the refusal;
//
//   - the consumer deleted while it is being held: 401, likewise;
//
//   - the consumer deleted while an error answer is being committed, and
//     the row does not take the 401 that replaces it: the request counts as
//     unfinished in GET /api/status;
//
//   - a body over gateway.max_request_bytes and a body sent to no route: the
//     row holds what the cap allows, over a real connection; the same body
//     with a key the door refuses leaves nothing;
//
//   - the recordings of a deleted consumer stay, for a server-admin only.
//
//     go test -tags=integration -p 1 -count=1 -run 'TestV1RecordingFollowUps|TestV1RecordedRequestsAtShutdown' -v ./cmd/ctxd/
package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/GottZ/ctx/internal/llmlog"
	"github.com/GottZ/ctx/internal/oai"
)

func TestV1RecordingFollowUps(t *testing.T) {
	ctx := context.Background()
	w := newRecViewWorld(t, localFullTrust)
	f := w.f
	var aliasID, tenantID string
	if err := f.seed.QueryRow(ctx, `SELECT id::text FROM context_model_aliases WHERE name = $1`, v1ChatAlias).Scan(&aliasID); err != nil {
		t.Fatal(err)
	}
	if err := f.seed.QueryRow(ctx, `SELECT tenant_id::text FROM context_model_consumers WHERE id = $1::uuid`, w.recID).Scan(&tenantID); err != nil {
		t.Fatal(err)
	}
	// consumer is a recording consumer of the tenant that holds one grant.
	consumer := func(t *testing.T, label string) (id, key string) {
		t.Helper()
		status, body, resp := w.adminCall(t, "model-consumer-create", map[string]any{"label": label, "tenant_id": tenantID,
			"models": []string{aliasID}, "record_bodies": true, "confirm_record_bodies": true})
		c, _ := resp["consumer"].(map[string]any)
		id, _ = c["id"].(string)
		key, _ = resp["api_key"].(string)
		if status != http.StatusOK || id == "" || key == "" {
			t.Fatalf("model-consumer-create %s: %d %s", label, status, body)
		}
		return id, key
	}
	admin := func(t *testing.T, action string, data map[string]any) {
		t.Helper()
		if status, body, _ := w.adminCall(t, action, data); status != http.StatusOK {
			t.Fatalf("%s %v: %d %s", action, data, status, body)
		}
	}
	// hold keeps the recordings table from taking a write until free.
	hold := func(t *testing.T) (tx pgx.Tx, free func()) {
		t.Helper()
		tx, err := f.seed.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = tx.Rollback(ctx) })
		if _, err := tx.Exec(ctx, `LOCK TABLE context_llm_recordings IN SHARE MODE`); err != nil {
			t.Fatal(err)
		}
		return tx, func() {
			if err := tx.Commit(ctx); err != nil {
				t.Errorf("release the table: %v", err)
			}
		}
	}
	// waits until a statement of the recording waits for that lock.
	waits := func(t *testing.T, statement string) {
		t.Helper()
		for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(5 * time.Millisecond) {
			var n int
			if err := f.seed.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity WHERE datname = current_database()
				AND wait_event_type = 'Lock' AND query LIKE $1`, statement+` context_llm_recordings%`).Scan(&n); err != nil {
				t.Fatal(err)
			}
			if n > 0 {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("no %s waits for the table", statement)
			}
		}
	}
	chat := string(recViewChat(recViewSecret + " during the hold"))
	send := func(key string) <-chan v1Answer {
		done := make(chan v1Answer, 1)
		go func() { done <- v1RecDo(f, key, http.MethodPost, "/v1/chat/completions", chat) }()
		return done
	}

	for _, tc := range []struct {
		name, action string
		change       map[string]any
		status       int
		code         string
	}{
		{"grant_withdrawn_during_the_hold", "model-consumer-update", map[string]any{"models": []string{}}, http.StatusNotFound, "model_not_found"},
		{"consumer_deleted_during_the_hold", "model-consumer-delete", map[string]any{}, http.StatusUnauthorized, "invalid_api_key"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id, key := consumer(t, tc.name)
			if a := v1RecDo(f, key, http.MethodPost, "/v1/chat/completions", chat); a.status != http.StatusOK {
				t.Fatalf("the consumer's request before the change: %d %s", a.status, a.body)
			}
			hits := w.e.v1Hits.Load()
			_, free := hold(t)
			done := send(key)
			waits(t, "INSERT INTO")
			tc.change["id"] = id
			admin(t, tc.action, tc.change)
			free()
			a := <-done
			if a.status != tc.status || v1RecCode(a) != tc.code {
				t.Errorf("client %d %q — want %d %q", a.status, v1RecCode(a), tc.status, tc.code)
			}
			if n := w.e.v1Hits.Load() - hits; n != 0 {
				t.Errorf("the backend got the request %d times after the change", n)
			}
			r := v1RecLast(t, f, id)
			if n := len(v1RecRows(t, f, id)); n != 2 || r.state != llmlog.RecordingDone || deref16(r.status) != tc.status || derefS(r.code) != tc.code ||
				string(r.body) != chat || string(r.response) != string(a.body) {
				t.Errorf("%d rows, the last %q status %d code %q, request whole %v, the client's answer %v — want 2, done %d %q with both", n,
					r.state, deref16(r.status), derefS(r.code), string(r.body) == chat, string(r.response) == string(a.body), tc.status, tc.code)
			}
		})
	}

	t.Run("revocation_the_row_does_not_take_counts", func(t *testing.T) {
		id, key := consumer(t, "unwritten-revocation")
		w.e.failV1.Store(http.StatusBadRequest)
		defer w.e.failV1.Store(0)
		engine := make(chan struct{})
		w.e.gateV1.Store(&engine)
		defer w.e.gateV1.Store(nil)
		hits := w.e.v1Hits.Load()
		done := send(key)
		for deadline := time.Now().Add(10 * time.Second); w.e.v1Hits.Load() == hits; time.Sleep(5 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatal("the backend never got the request")
			}
		}
		tx, free := hold(t)
		close(engine)
		waits(t, "UPDATE")
		admin(t, "model-consumer-delete", map[string]any{"id": id})
		// From here on a done row takes no other outcome.
		if _, err := tx.Exec(ctx, `CREATE FUNCTION zz_rec_done() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'done rows refused'; END $$`); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(ctx, `CREATE TRIGGER zz_rec_done BEFORE UPDATE ON context_llm_recordings FOR EACH ROW
			WHEN (OLD.state = 'done') EXECUTE FUNCTION zz_rec_done()`); err != nil {
			t.Fatal(err)
		}
		free()
		a := <-done
		if _, err := f.seed.Exec(ctx, `DROP TRIGGER zz_rec_done ON context_llm_recordings; DROP FUNCTION zz_rec_done()`); err != nil {
			t.Fatal(err)
		}
		if a.status != http.StatusUnauthorized || v1RecCode(a) != "invalid_api_key" {
			t.Fatalf("client %d %q, want 401 invalid_api_key", a.status, v1RecCode(a))
		}
		if r := v1RecLast(t, f, id); deref16(r.status) != http.StatusBadRequest {
			t.Fatalf("row status %d, want the 400 the refused write left (the test does not reach the superseding write)", deref16(r.status))
		}
		st, b, out := v1RecAPI(t, f, http.MethodGet, "/api/status", w.adminKey, nil)
		gw, _ := out["gateway"].(map[string]any)
		rec, _ := gw["recording"].(map[string]any)
		if st != http.StatusOK || rec == nil {
			t.Fatalf("status: %d %.200s", st, b)
		}
		if n, ok := rec["waiting_statements"].(float64); !ok || n != 0 {
			t.Errorf("waiting_statements %v, want 0 with nothing running", rec["waiting_statements"])
		}
		var unfinished any
		cons, _ := rec["consumers"].([]any)
		for _, c := range cons {
			if m, _ := c.(map[string]any); m["consumer_id"] == id {
				unfinished = m["unfinished"]
			}
		}
		if unfinished != float64(1) {
			t.Errorf("unfinished %v in GET /api/status — want 1: the row says 400, the client got 401", unfinished)
		}
		// The deleted consumer's recordings stay readable — for a
		// server-admin, nobody else.
		if st, b, _ := w.adminCall(t, "model-recording-get", map[string]any{"id": v1RecLast(t, f, id).id}); st != http.StatusOK || !bytes.Contains(b, []byte(recViewSecret)) {
			t.Errorf("a deleted consumer's recording for a server-admin: %d — want 200 with the request", st)
		}
		for _, c := range w.others {
			if st, b, _ := w.manage(ctx, c.set, "model-recording-get", map[string]any{"id": v1RecLast(t, f, id).id}); st == http.StatusOK || bytes.Contains(b, []byte(recViewSecret)) {
				t.Errorf("%s reads a deleted consumer's recording: %d", c.name, st)
			}
		}
	})

	t.Run("body_nobody_read", func(t *testing.T) {
		srv := httptest.NewTLSServer(f.router)
		defer srv.Close()
		const maxBody = 8 << 20 // gateway.max_request_bytes at its default
		big := bytes.Repeat([]byte("0123456789abcdef"), maxBody/16+64)
		post := func(path, key string, body []byte) (int, []byte) {
			req, _ := http.NewRequest(http.MethodPost, srv.URL+path, bytes.NewReader(body))
			req.Header.Set("Authorization", "Bearer "+key)
			resp, err := srv.Client().Do(req)
			if err != nil {
				t.Fatalf("%s: %v", path, err)
			}
			defer func() { _ = resp.Body.Close() }()
			b, _ := io.ReadAll(resp.Body)
			return resp.StatusCode, b
		}
		status, answer := post("/v1/chat/completions", w.recKey, big)
		r := v1RecLast(t, f, w.recID)
		var complete bool
		if err := f.seed.QueryRow(ctx, `SELECT request_complete FROM context_llm_recordings WHERE id = $1::uuid`, r.id).Scan(&complete); err != nil {
			t.Fatal(err)
		}
		if status != http.StatusRequestEntityTooLarge || deref16(r.status) != status || !bytes.Equal(r.response, answer) {
			t.Errorf("client %d, row %d — want 413 both, the row with the client's bytes", status, deref16(r.status))
		}
		if !bytes.Equal(r.body, big[:maxBody]) || complete || r.declared == nil || *r.declared != int64(len(big)) {
			t.Errorf("row: %d bytes (the body's first %v), complete %v, declared %v — want the first %d, not complete, %d declared",
				len(r.body), bytes.HasPrefix(big, r.body), complete, r.declared, maxBody, len(big))
		}
		if status, _ := post("/v1/nowhere", w.recKey, []byte(chat)); status != http.StatusNotFound || string(v1RecLast(t, f, w.recID).body) != chat {
			t.Errorf("a body sent to no route: %d, kept %v — want 404 and the whole body", status, string(v1RecLast(t, f, w.recID).body) == chat)
		}
		var before, after int
		count := `SELECT count(*) FROM context_llm_recordings`
		if err := f.seed.QueryRow(ctx, count).Scan(&before); err != nil {
			t.Fatal(err)
		}
		if status, _ := post("/v1/chat/completions", w.recKey+"x", big[:1000]); status != http.StatusUnauthorized {
			t.Errorf("a refused key: %d, want 401", status)
		}
		if err := f.seed.QueryRow(ctx, count).Scan(&after); err != nil {
			t.Fatal(err)
		}
		if after != before {
			t.Errorf("a request the door refused left %d rows", after-before)
		}
	})

	// The gateway hands the recording stage its in-flight budget: beside
	// another recording consumer that stalls in one byte, two bodies of the full
	// size stand at once and whole at their rows — neither is cut, neither waits
	// for the other (the check of PR #813, B1).
	t.Run("two_bodies_beside_another_consumer", func(t *testing.T) {
		var tenant string
		if err := f.seed.QueryRow(ctx, `SELECT tenant_id::text FROM context_model_consumers WHERE id = $1::uuid`, w.recID).Scan(&tenant); err != nil {
			t.Fatal(err)
		}
		status, answer, made := v1RecAPI(t, f, http.MethodPost, "/api/manage", w.adminKey, map[string]any{"action": "model-consumer-create", "data": map[string]any{
			"label": "recview-stalls", "tenant_id": tenant, "all_models": true, "record_bodies": true, "confirm_record_bodies": true}})
		stalls, _ := made["api_key"].(string)
		if status != http.StatusOK || stalls == "" {
			t.Fatalf("model-consumer-create: %d %s", status, answer)
		}
		srv := httptest.NewTLSServer(f.router)
		defer srv.Close()
		held := oai.RecordingHeld()
		conn := v1StalledRequest(t, srv, stalls, "/v1/nowhere", 2, "s")
		defer func() { _ = conn.Close() }()
		v1Reached(t, "the stalled body did not take its room", func() bool { return oai.RecordingHeld() == held+2 })
		tx, err := f.seed.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback(ctx) }()
		if _, err := tx.Exec(ctx, `LOCK TABLE context_llm_recordings IN SHARE MODE`); err != nil {
			t.Fatal(err)
		}
		const maxBody = 8 << 20
		var sent sync.WaitGroup
		for _, fill := range []string{"1", "2"} {
			sent.Go(func() {
				req, _ := http.NewRequest(http.MethodPost, srv.URL+"/v1/nowhere", strings.NewReader(strings.Repeat(fill, maxBody)))
				req.Header.Set("Authorization", "Bearer "+w.recKey)
				resp, err := srv.Client().Do(req)
				if err != nil {
					t.Error(err)
					return
				}
				_ = resp.Body.Close()
				if resp.StatusCode != http.StatusNotFound {
					t.Errorf("a body sent to no route: %d, want 404", resp.StatusCode)
				}
			})
		}
		v1Reached(t, "the two bodies are not at their rows together", func() bool { return recordingLocks(t, f) == 2 })
		if err := tx.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		sent.Wait()
		whole := 0
		for _, r := range v1RecRows(t, f, w.recID) {
			if len(r.body) == maxBody && (bytes.Count(r.body, []byte("1")) == maxBody || bytes.Count(r.body, []byte("2")) == maxBody) {
				whole++
			}
		}
		if whole != 2 {
			t.Errorf("%d of 2 bodies are whole in their rows", whole)
		}
	})

	// A body still arriving when the server's time for reading a request ends
	// is 408 for its client and its row, over TLS as at the daemon's listener
	// (the check of PR #813, N2).
	t.Run("body_that_arrives_too_slowly", func(t *testing.T) {
		srv := httptest.NewUnstartedServer(f.router)
		srv.Config = newHTTPServer("", f.router)
		srv.Config.ReadTimeout = 500 * time.Millisecond
		srv.StartTLS()
		defer srv.Close()
		const part = `{"model":"part of a slow chat`
		conn := v1StalledRequest(t, srv, w.recKey, "/v1/chat/completions", 4096, part)
		defer func() { _ = conn.Close() }()
		a := v1ReadAnswer(conn)
		if a.status != http.StatusRequestTimeout || v1RecCode(a) != oai.CodeRequestTimeout {
			t.Fatalf("client %d %.200s — want 408 %s", a.status, a.body, oai.CodeRequestTimeout)
		}
		v1Reached(t, "the request did not end", func() bool { return v1InFlight(w.recID) == 0 })
		r := v1RecLast(t, f, w.recID)
		if deref16(r.status) != a.status || derefS(r.code) != oai.CodeRequestTimeout || string(r.body) != part || !bytes.Equal(r.response, a.body) {
			t.Errorf("row status %d code %q body %q, the client's answer %v — want the client's 408 and the part that came",
				deref16(r.status), derefS(r.code), r.body, bytes.Equal(r.response, a.body))
		}
	})
}

// v1StalledRequest sends the head of a request with n declared bytes and part
// of its body over TLS, and nothing more.
func v1StalledRequest(t *testing.T, srv *httptest.Server, key, path string, n int, part string) net.Conn {
	t.Helper()
	conn, err := tls.Dial("tcp", srv.Listener.Addr().String(), srv.Client().Transport.(*http.Transport).TLSClientConfig)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = fmt.Fprintf(conn, "POST %s HTTP/1.1\r\nHost: example.com\r\nAuthorization: Bearer %s\r\nContent-Length: %d\r\n\r\n%s", path, key, n, part)
	return conn
}

// v1ReadAnswer reads the answer to the one request sent on conn; a failure is
// its body, without a status.
func v1ReadAnswer(conn net.Conn) v1Answer {
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		return v1Answer{body: []byte(err.Error())}
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	return v1Answer{status: resp.StatusCode, header: resp.Header, body: b}
}

// v1Reached waits for ok, at most ten seconds; what says what did not happen.
func v1Reached(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); !ok(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal(what)
		}
	}
}

// TestV1RecordedRequestsAtShutdown: a recording consumer's requests that run
// when the daemon is told to stop — one at its backend, one whose row is
// still being written, two whose body is still arriving (on the chat route and
// on an unknown path) — end inside the daemon's shutdown sequence with the
// shutdown's 503 (the unknown path with its 404), and every row holds what
// came of the request and that answer: nothing stays open, nothing is lost
// (issue #574, not checked in #573). The signal itself is main's
// NotifyContext; here its context ends.
func TestV1RecordedRequestsAtShutdown(t *testing.T) {
	ctx := context.Background()
	w := newRecViewWorld(t, localFullTrust)
	f := w.f
	engine := make(chan struct{})
	w.e.gateV1.Store(&engine)
	defer close(engine)
	srv := httptest.NewUnstartedServer(f.router) // TLS: the door refuses a key in clear text
	srv.Config = newHTTPServer("", f.router)
	srv.StartTLS()
	defer srv.Close()
	send := func(body string) <-chan v1Answer {
		done := make(chan v1Answer, 1)
		go func() {
			req, _ := http.NewRequest(http.MethodPost, srv.URL+"/v1/chat/completions", strings.NewReader(body))
			req.Header.Set("Authorization", "Bearer "+w.recKey)
			resp, err := srv.Client().Do(req)
			if err != nil {
				done <- v1Answer{body: []byte(err.Error())}
				return
			}
			defer func() { _ = resp.Body.Close() }()
			b, _ := io.ReadAll(resp.Body)
			done <- v1Answer{status: resp.StatusCode, header: resp.Header, body: b}
		}()
		return done
	}
	atBackend, atHold := string(recViewChat("at the backend")), string(recViewChat("at its hold"))
	first := send(atBackend)
	v1Reached(t, "the first request never reached the backend", func() bool { return w.e.v1Hits.Load() == 1 })
	tx, err := f.seed.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `LOCK TABLE context_llm_recordings IN SHARE MODE`); err != nil {
		t.Fatal(err)
	}
	second := send(atHold)
	v1Reached(t, "the second request's row does not wait", func() bool { return recordingLocks(t, f) > 0 })
	onItsWay, nowhere := `{"model":"part of a chat`, `part of a body for nobody`
	stalled := func(path, part string) <-chan v1Answer {
		conn := v1StalledRequest(t, srv, w.recKey, path, 4096, part)
		t.Cleanup(func() { _ = conn.Close() })
		done := make(chan v1Answer, 1)
		go func() { done <- v1ReadAnswer(conn) }()
		return done
	}
	third, fourth := stalled("/v1/chat/completions", onItsWay), stalled("/v1/nowhere", nowhere)
	v1Reached(t, "the requests with a stalled body did not arrive", func() bool { return v1InFlight(w.recID) == 4 })

	f.stop()
	time.AfterFunc(300*time.Millisecond, func() { _ = tx.Commit(ctx) }) // the database answers again while the daemon drains
	shutdownSequence(srv.Config, noWait{}, f.pool, func() {}, func() {}, func() {})
	if n := v1InFlight(w.recID); n != 0 {
		t.Errorf("%d requests still run after the shutdown sequence", n)
	}
	for body, done := range map[string]<-chan v1Answer{atBackend: first, atHold: second, onItsWay: third, nowhere: fourth} {
		a := <-done
		status, code := http.StatusServiceUnavailable, oai.CodeInternalError
		if body == nowhere {
			status, code = http.StatusNotFound, oai.CodeNotFound
		}
		if a.status != status || v1RecCode(a) != code {
			t.Errorf("client %d %q (%.120s) — want %d %q", a.status, v1RecCode(a), a.body, status, code)
		}
		found := false
		for _, r := range v1RecRows(t, f, w.recID) {
			if string(r.body) != body {
				continue
			}
			found = true
			if r.state != llmlog.RecordingDone || deref16(r.status) != a.status || body != nowhere && derefS(r.code) != code || !bytes.Equal(r.response, a.body) {
				t.Errorf("row %q status %d code %q, the client's answer %v — want done %d %q with it", r.state, deref16(r.status), derefS(r.code), bytes.Equal(r.response, a.body), status, code)
			}
		}
		if !found {
			t.Errorf("no row holds the request %.60s", body)
		}
	}
}

// v1InFlight is how many of the consumer's requests this process still runs.
func v1InFlight(consumer string) int64 {
	for _, c := range oai.RecordingStats().Consumers {
		if c.ConsumerID == consumer {
			return c.InFlight
		}
	}
	return 0
}

// recordingLocks counts the statements that wait for the recordings table.
func recordingLocks(t *testing.T, f *v1ChatFixture) (n int) {
	t.Helper()
	if err := f.seed.QueryRow(context.Background(), `SELECT count(*) FROM pg_stat_activity WHERE datname = current_database()
		AND wait_event_type = 'Lock' AND query LIKE '%context_llm_recordings%'`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}
