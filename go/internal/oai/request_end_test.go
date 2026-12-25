package oai_test

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/auth"
	"github.com/GottZ/ctx/internal/oai"
)

// How a request ends that stopped being served between two checks of its
// route, or while its body was still arriving: with the refusal of what ended
// it, never with nothing written, which net/http sends as an empty 200 and the
// recording holds without a status (follow-ups of PR #813, N1 and N2).

// everyRoute are the three non-streamed routes and the chat stream.
var everyRoute = func() []struct {
	name, path string
	rig        func(t *testing.T, store *recStore, opts ...rigOption) *chatRig
	body       string
	answered   func(b []byte) bool
} {
	stream := recRoutes[0]
	stream.name, stream.body = "stream", streamBody("pub")
	stream.rig = func(t *testing.T, store *recStore, opts ...rigOption) *chatRig {
		return recRoutes[0].rig(t, store, append(opts, withStreamSettings)...)
	}
	return append(recRoutes[:3:3], stream)
}()

// heardLate is a request's context whose end its children have not heard of:
// Err and context.Cause name it, Done is not closed. In context itself that
// window is the moment between the two (cancelCtx.cancel stores the error,
// then cancels its children); here it lasts as long as the request.
type heardLate struct {
	context.Context
	done chan struct{}
}

func (c heardLate) Done() <-chan struct{} { return c.done }

// grantHook answers the grant reads of a rig: n is the read's number.
type grantHook func(ctx context.Context, n int) bool

// serveWithGrants serves one request of the route everyRoute[i], whose grant
// reads grant answers, on ctx, and returns the client's answer and the number
// of those reads. rec: its consumer records into store.
func serveWithGrants(ctx context.Context, t *testing.T, i int, store *recStore, rec bool, grant grantHook, opts ...rigOption) (w *httptest.ResponseRecorder, reads int) {
	t.Helper()
	rt := everyRoute[i]
	rig := rt.rig(t, store, append(opts, func(r *chatRig) {
		r.deps.HasGrant = func(ctx context.Context, _, _ string) (bool, error) {
			reads++
			return grant(ctx, reads), nil
		}
	})...)
	ca := recordingConsumer(rec)
	ca.AllModels = false
	rig.ca.Store(ca)
	w = httptest.NewRecorder()
	rig.router.ServeHTTP(w, httptest.NewRequest(http.MethodPost, rt.path, strings.NewReader(rt.body)).WithContext(ctx))
	return w, reads
}

// checkEnd checks that the client got status and code, and the row the same.
func checkEnd(t *testing.T, store *recStore, rec bool, w *httptest.ResponseRecorder, status int, code string) {
	t.Helper()
	var env struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &env)
	if w.Code != status || env.Error.Code != code {
		t.Errorf("client %d %q — want %d %s", w.Code, w.Body, status, code)
	}
	if !rec {
		return
	}
	if r := store.only(t); r.out.Status != status || r.out.Code != code || string(r.response) != w.Body.String() {
		t.Errorf("row status %d code %q answer %q — want the client's %d %s", r.out.Status, r.out.Code, r.response, status, code)
	}
}

// TestRevocationTheRunHasNotHeardOf: a key revoked between two checks of a
// route — the request's own context names the revocation, the run below it has
// not heard of it — is the 401 of a revoked key on every route, recorded or
// not. The route took it for a client that left and wrote nothing.
func TestRevocationTheRunHasNotHeardOf(t *testing.T) {
	for i, rt := range everyRoute {
		for _, at := range []string{"at_the_entry", "while_the_grant_is_read"} {
			for _, rec := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/%s/recorded_%v", rt.name, at, rec), func(t *testing.T) {
					inner, cancel := context.WithCancelCause(context.Background())
					revoke := func() { cancel(auth.ErrCredentialRevoked) }
					defer revoke()
					if at == "at_the_entry" {
						revoke()
					}
					store := newRecStore(nil)
					w, _ := serveWithGrants(heardLate{inner, make(chan struct{})}, t, i, store, rec, func(context.Context, int) bool {
						revoke()
						return true
					})
					checkEnd(t, store, rec, w, http.StatusUnauthorized, oai.CodeInvalidAPIKey)
				})
			}
		}
	}
}

// TestEndPastTheRunsDeadline: a run that passed its deadline keeps that cause,
// whatever ends the request after it — a revoked key, a grant withdrawn. The
// client gets the refusal of what ended the request: at the grant read of the
// entry, at the check after the hold of a recorded request, and at the one
// before a non-streamed answer goes out, where nothing was written. A stream
// has no such deadline.
func TestEndPastTheRunsDeadline(t *testing.T) {
	for i, rt := range everyRoute[:3] {
		for _, tc := range []struct {
			name string
			rec  bool
			// at is the grant read the deadline passes in: 1 is the entry's, then
			// the check after the hold (a recorded request's only) and the check
			// before the answer. granted: what that read answers.
			at      int
			granted bool
			status  int
			code    string
		}{
			{"revoked", false, 1, true, http.StatusUnauthorized, oai.CodeInvalidAPIKey},
			{"revoked_recorded", true, 1, true, http.StatusUnauthorized, oai.CodeInvalidAPIKey},
			{"withdrawn_before_the_answer", false, 2, false, http.StatusNotFound, oai.CodeModelNotFound},
			{"withdrawn_before_the_answer_recorded", true, 3, false, http.StatusNotFound, oai.CodeModelNotFound},
			{"withdrawn_after_the_hold", true, 2, false, http.StatusNotFound, oai.CodeModelNotFound},
		} {
			t.Run(rt.name+"/"+tc.name, func(t *testing.T) {
				// The deadline passes in that read, not before it: a run too slow
				// to get there gets a longer one. It stays below the grant read's own.
				for deadline := 200 * time.Millisecond; deadline < oai.GrantReadDeadline; deadline *= 2 {
					ctx, cancel := context.WithCancelCause(context.Background())
					store := newRecStore(nil)
					w, reads := serveWithGrants(ctx, t, i, store, tc.rec, func(ctx context.Context, n int) bool {
						if n < tc.at {
							return true
						}
						<-ctx.Done()
						if tc.granted {
							cancel(auth.ErrCredentialRevoked)
						}
						return tc.granted
					}, func(r *chatRig) { r.setSettings(func(s *oai.Settings) { s.RequestDeadline = deadline }) })
					cancel(nil)
					if reads < tc.at {
						continue
					}
					checkEnd(t, store, tc.rec, w, tc.status, tc.code)
					return
				}
				t.Fatalf("the request did not get to its grant read %d in time", tc.at)
			})
		}
	}
}

// TestBodyThatArrivesTooSlowly: a client that is still sending its body when
// the server's time for reading a request ends (http.Server.ReadTimeout) is
// there, and gets 408 request_timeout on a connection that closes, recorded or
// not — also one that has sent all of a chunked body but the end of it; the row
// has what came. net/http ends the request's context for such a read as for a
// client that left, and the route wrote nothing.
func TestBodyThatArrivesTooSlowly(t *testing.T) {
	for _, rt := range everyRoute {
		half := rt.body[:len(rt.body)/2]
		for _, body := range []struct {
			name      string
			n         int // declared; -1: chunked
			came, end string
		}{{"declared", len(rt.body), half, ""}, {"chunked", -1, half, ""}, {"chunked_all_but_its_end", -1, rt.body, "0\r\n"}} {
			for _, rec := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/%s/recorded_%v", rt.name, body.name, rec), func(t *testing.T) {
					store := newRecStore(nil)
					rig := rt.rig(t, store)
					ca := countedConsumer(rig)
					ca.RecordBodies = rec
					// The time counts from the connection: a client held up before
					// its head arrives gets no answer, and then a longer time.
					var resp *http.Response
					err := errors.New("not asked")
					for timeout := 200 * time.Millisecond; err != nil && timeout < 5*time.Second; timeout *= 2 {
						resp, err = askSlowly(t, rig.router, timeout, rt.path, body.n, body.came, body.end)
					}
					if err != nil {
						t.Fatalf("no answer: %v", err)
					}
					answer, _ := io.ReadAll(resp.Body)
					_ = resp.Body.Close()
					if resp.StatusCode != http.StatusRequestTimeout || !strings.Contains(string(answer), `"code":"request_timeout"`) ||
						resp.Header.Get("X-Should-Retry") != "true" || !resp.Close {
						t.Errorf("client %d %q, x-should-retry %q, the connection closes %v — want 408 request_timeout, true, true",
							resp.StatusCode, answer, resp.Header.Get("X-Should-Retry"), resp.Close)
					}
					if !rec {
						return
					}
					if !waitFor(5*time.Second, func() bool { return statsOf(ca.ConsumerID).InFlight == 0 }) {
						t.Fatal("the request did not end")
					}
					if r := store.only(t); r.out.Status != http.StatusRequestTimeout || r.out.Code != oai.CodeRequestTimeout ||
						string(r.response) != string(answer) || string(r.body) != body.came || r.req.Complete {
						t.Errorf("row status %d code %q answer %q body %q complete %v — want the client's 408 and what came",
							r.out.Status, r.out.Code, r.response, r.body, r.req.Complete)
					}
				})
			}
		}
	}
}

// askSlowly sends a request whose body stops after came and end to h, served
// with timeout for reading a request, and reads the head of the answer.
func askSlowly(t *testing.T, h http.Handler, timeout time.Duration, path string, n int, came, end string) (*http.Response, error) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &httptest.Server{Listener: ln, Config: &http.Server{Handler: h, ReadTimeout: timeout}}
	t.Cleanup(func() { _ = srv.Config.Close() })
	go func() { _ = srv.Config.Serve(ln) }()
	conn := stalledRequest(t, srv, path, "", n, came)
	_, _ = io.WriteString(conn, end)
	_ = conn.SetReadDeadline(time.Now().Add(20 * time.Second))
	return http.ReadResponse(bufio.NewReader(conn), nil)
}
