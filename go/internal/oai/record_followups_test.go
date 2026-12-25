package oai_test

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/GottZ/ctx/internal/auth"
	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/llmlog"
	"github.com/GottZ/ctx/internal/modelalias"
	"github.com/GottZ/ctx/internal/oai"
)

// The follow-ups of the consumer recording (issue #574): what a request and
// its row do in the time the recording itself takes.

// countedConsumer is the recording consumer under an id of its own: the
// process's counts of it are this test's alone.
func countedConsumer(rig *chatRig) *auth.ConsumerAuth {
	ca := recordingConsumer(true)
	ca.ConsumerID = uuid.NewString()
	rig.ca.Store(ca)
	return ca
}

// recAlias is the alias id the request of recRoutes names, per route.
var recAlias = map[string]string{"chat": idChatPublic, "embeddings": idEmbOne, "rerank": idRerankPub}

// recFixture is the alias fixture of a route's rig.
var recFixture = map[string]func() []chatAlias{"chat": chatAliases, "embeddings": embedAliases, "rerank": rerankAliases}

// TestRecordingChecksTheRequestAgainAfterItsHold: a request that stops being
// served while its row is being written — the grant withdrawn, the alias
// removed, the model API switched off, the key revoked, the shutdown, a grant
// read that fails — is refused before its first attempt: no backend sees it,
// the meter's reservation goes back whole, and the row holds the refusal with
// the request. Chat, a stream, embeddings and rerank (issue #574, point 1).
func TestRecordingChecksTheRequestAgainAfterItsHold(t *testing.T) {
	routes := recRoutes
	stream := recRoutes[0]
	stream.name, stream.body = "stream", streamBody("pub")
	stream.rig = func(t *testing.T, store *recStore, opts ...rigOption) *chatRig {
		return recRoutes[0].rig(t, store, append(opts, withStreamSettings)...)
	}
	routes = append(append(routes[:0:0], routes...), stream)
	want := map[string]struct {
		status int
		code   string
	}{
		"grant_withdrawn": {http.StatusNotFound, oai.CodeModelNotFound},
		"alias_removed":   {http.StatusNotFound, oai.CodeModelNotFound},
		"gateway_off":     {http.StatusNotFound, oai.CodeNotFound},
		"grant_unread":    {http.StatusServiceUnavailable, oai.CodeInternalError},
		"revoked":         {http.StatusUnauthorized, oai.CodeInvalidAPIKey},
		"shutdown":        {http.StatusServiceUnavailable, oai.CodeInternalError},
	}
	for _, rt := range routes {
		base := rt.name
		if base == "stream" {
			base = "chat"
		}
		for mode, w := range want {
			t.Run(rt.name+"/"+mode, func(t *testing.T) {
				store := newRecStore(nil)
				gate := make(chan struct{})
				store.set(func(s *recStore) { s.openGate = gate })
				life, shutdown := context.WithCancel(context.Background())
				defer shutdown()
				rig := rt.rig(t, store, func(r *chatRig) { r.deps.Lifecycle = life })
				ca := recordingConsumer(true)
				ca.AllModels = false
				rig.ca.Store(ca)
				rig.setGrant(recAlias[base], true)
				rv := newRevoker()
				srv := serveHTTP(t, rv.wrap(rig.router))
				done := make(chan chatAnswer, 1)
				go func() { done <- postVia(t, srv, rt.path, rt.body) }()
				if !waitFor(5*time.Second, func() bool { return store.inOpen.Load() == 1 }) {
					t.Fatal("the hold did not start")
				}
				switch mode {
				case "grant_withdrawn":
					rig.setGrant(recAlias[base], false)
				case "alias_removed":
					var left []chatAlias
					for _, a := range recFixture[base]() {
						if a.id != recAlias[base] {
							left = append(left, a)
						}
					}
					rig.reg.reload(t, left)
				case "gateway_off":
					rig.setSettings(func(s *oai.Settings) { s.Enabled = false })
				case "grant_unread":
					err := errors.New("grants unreadable")
					rig.grantErr.Store(&err)
				case "revoked":
					rv.revoke()
				case "shutdown":
					shutdown()
				}
				close(gate)
				var a chatAnswer
				select {
				case a = <-done:
				case <-time.After(10 * time.Second):
					t.Fatal("no answer after the hold")
				}
				if code, _, _ := a.envelope(t); a.status != w.status || code != w.code {
					t.Errorf("client %d %q — want %d %q: %.200s", a.status, code, w.status, w.code, a.body)
				}
				if n := len(rig.rows.all()); n != 0 || rig.limiter.aborts.Load() != 1 || rig.limiter.settles.Load()+rig.limiter.keeps.Load() != 0 {
					t.Errorf("%d llmlog rows, reservation: %d aborted, %d settled, %d kept — want no wire call and the one reservation given back",
						n, rig.limiter.aborts.Load(), rig.limiter.settles.Load(), rig.limiter.keeps.Load())
				}
				r := store.only(t)
				if r.state != llmlog.RecordingDone || r.out.Status != w.status || r.out.Code != w.code || string(r.response) != string(a.body) || string(r.body) != rt.body {
					t.Errorf("row: state %q status %d code %q, the client's answer %v, the request whole %v — want done %d %q with both",
						r.state, r.out.Status, r.out.Code, string(r.response) == string(a.body), string(r.body) == rt.body, w.status, w.code)
				}
			})
		}
	}
}

// TestRecordingRevokedRefusalThatIsNotWrittenCounts: a held error answer
// whose key is revoked after its commit goes out as 401; when the row does
// not take that 401, it keeps the error the client did not get — and the
// request counts as unfinished and names its recording in the log, as every
// other superseding write that fails (issue #574, point 3).
func TestRecordingRevokedRefusalThatIsNotWrittenCounts(t *testing.T) {
	u := newUpstream(t, recChatAnswer)
	u.setRespond(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":{"message":"no","type":"invalid_request_error"}}`))
	})
	store := newRecStore(nil)
	rig := newChatRig(t, []backends.Backend{u.row("spark", backends.TrustFull, 10)}, 4, 1, withRecordings(store))
	ca := countedConsumer(rig)
	gate := make(chan struct{})
	store.set(func(s *recStore) { s.finishGate, s.finishTakes = gate, 1 })
	logs := chCaptureLog(t)
	rv := newRevoker()
	srv := serveHTTP(t, rv.wrap(rig.router))
	done := make(chan chatAnswer, 1)
	go func() { done <- postVia(t, srv, "/v1/chat/completions", chatBody("pub")) }()
	if !waitFor(5*time.Second, func() bool { return store.inFinish.Load() == 1 }) {
		t.Fatal("the held error's commit did not start")
	}
	rv.revoke()
	close(gate)
	a := <-done
	if a.status != http.StatusUnauthorized {
		t.Fatalf("client %d, want 401 (the test does not reach the superseding write)", a.status)
	}
	if !waitFor(5*time.Second, func() bool { return statsOf(ca.ConsumerID).InFlight == 0 }) {
		t.Fatal("the request did not end")
	}
	r := store.only(t)
	if r.out.Status != http.StatusBadRequest {
		t.Fatalf("row status %d, want the 400 the failed write left", r.out.Status)
	}
	if got := statsOf(ca.ConsumerID); got.Unfinished != 1 || got.Recorded != 1 {
		t.Errorf("counts %+v — want unfinished 1 (the row does not hold what the client got), recorded 1", got)
	}
	if !strings.Contains(logs.String(), r.req.ID) {
		t.Errorf("no log line names the recording %s", r.req.ID)
	}
}

// panicHeaders is a limiter whose reservations panic when the answer's
// headers are read — after a recorded answer's commit, before its first
// byte.
type panicHeaders struct{ inner oai.Limiter }

type panicReservation struct{ oai.LimitReservation }

func (panicReservation) Headers() http.Header { panic("headers panic after the commit") }

func (l panicHeaders) Admit(ctx context.Context, ca *auth.ConsumerAuth, a modelalias.Alias, e oai.Estimate) (oai.LimitReservation, *oai.LimitRefusal) {
	res, refusal := l.inner.Admit(ctx, ca, a, e)
	return panicReservation{res}, refusal
}

// TestRecordingPanicAfterTheAnswersCommit: a panic between the commit of a
// non-streamed answer and its first byte gives the client oai.Recover's 503 —
// and the row holds that 503, not the 200 and the answer the client never
// got. When the row does not take it, the request counts as unfinished and
// its log line names the recording. Chat, embeddings and rerank (issue #574,
// point 4).
func TestRecordingPanicAfterTheAnswersCommit(t *testing.T) {
	for _, rt := range recRoutes {
		for _, taken := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/taken_%v", rt.name, taken), func(t *testing.T) {
				store := newRecStore(nil)
				rig := rt.rig(t, store, withDeps(func(d *oai.Deps) { d.Limiter = panicHeaders{d.Limiter} }))
				ca := countedConsumer(rig)
				if !taken {
					store.set(func(s *recStore) { s.finishTakes = 1 })
				}
				logs := chCaptureLog(t)
				held := oai.RecordingHeld()
				a := postVia(t, serveHTTP(t, rig.router), rt.path, rt.body)
				if code, _, _ := a.envelope(t); a.status != http.StatusServiceUnavailable || code != oai.CodeInternalError {
					t.Fatalf("client %d %q, want the recovery's 503 internal_error", a.status, code)
				}
				r, got := store.only(t), statsOf(ca.ConsumerID)
				if oai.RecordingHeld() != held {
					t.Errorf("the account holds %d bytes more after the panic", oai.RecordingHeld()-held)
				}
				if !taken {
					if got.Unfinished != 1 || !strings.Contains(logs.String(), "stays open") || !strings.Contains(logs.String(), r.req.ID) {
						t.Errorf("counts %+v, log names the recording %v — want unfinished 1 and its line", got, strings.Contains(logs.String(), r.req.ID))
					}
					return
				}
				if r.state != llmlog.RecordingDone || r.out.Status != http.StatusServiceUnavailable || r.out.Code != oai.CodeInternalError || string(r.response) != string(a.body) {
					t.Errorf("row: state %q status %d code %q answer %.80q — want done 503 internal_error with the client's bytes", r.state, r.out.Status, r.out.Code, r.response)
				}
				if got.Unfinished != 0 || got.Recorded != 1 {
					t.Errorf("counts %+v — want recorded 1, unfinished 0", got)
				}
			})
		}
	}
}

// TestRecordingRefusedRequestGivesItsReservationBack: a refused request
// keeps of the in-flight budget it shares with every other consumer only its
// body while its row waits for room in the recording account, and nothing
// once the account holds that body — however long the database then takes. A
// refusal by the meter: the request had booked its answer's reserve by then.
// Chat, embeddings and rerank (issue #574, point 7).
func TestRecordingRefusedRequestGivesItsReservationBack(t *testing.T) {
	for _, rt := range recRoutes {
		t.Run(rt.name, func(t *testing.T) {
			store := newRecStore(nil)
			rig := rt.rig(t, store)
			countedConsumer(rig)
			rig.limiter.refuse = &oai.LimitRefusal{Code: oai.CodeRateLimitExceeded, Message: "slow down", ShouldRetry: true, RetryAfter: time.Second}
			gate := make(chan struct{})
			store.set(func(s *recStore) { s.insertGate = gate })
			fill := oai.FillRecordingAccount(oai.RecordingAccountLimit(*rig.settings.Load()))
			srv := serveHTTP(t, rig.router)
			done := make(chan chatAnswer, 1)
			go func() { done <- postVia(t, srv, rt.path, rt.body) }()
			if !waitFor(5*time.Second, func() bool { return oai.RecordingStats().WaitingStatements == 1 }) {
				fill()
				t.Fatal("the refused request's row did not wait for room")
			}
			if n := rig.budget.InUse(); n != int64(len(rt.body)) {
				t.Errorf("while the row waits for room the request books %d bytes of the in-flight budget, want its body's %d", n, len(rt.body))
			}
			fill()
			if !waitFor(5*time.Second, func() bool { return store.inInsert.Load() == 1 }) {
				t.Fatal("the row's statement did not start")
			}
			if n := rig.budget.InUse(); n != 0 {
				t.Errorf("while the database holds the row the request books %d bytes of the in-flight budget, want none", n)
			}
			close(gate)
			a := <-done
			if r := store.only(t); a.status != http.StatusTooManyRequests || r.out.Status != a.status || string(r.body) != rt.body || string(r.response) != string(a.body) {
				t.Errorf("client %d, row status %d, request whole %v — want 429 both, the row with both bodies", a.status, r.out.Status, string(r.body) == rt.body)
			}
			if n := rig.budget.InUse(); n != 0 {
				t.Errorf("the in-flight budget holds %d bytes after the request", n)
			}
		})
	}
}

// TestRecordingBodyCutShortWaitsInItsOwnSize: a body that ends before its
// declared length waits for its row in as much memory as was read, not in the
// buffer of the declared one — only what was read is booked by then (issue
// #574, point 7).
func TestRecordingBodyCutShortWaitsInItsOwnSize(t *testing.T) {
	u := newUpstream(t, recChatAnswer)
	store := newRecStore(nil)
	rig := newChatRig(t, []backends.Backend{u.row("spark", backends.TrustFull, 10)}, 4, 1, withRecordings(store))
	countedConsumer(rig)
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":`))
	req.ContentLength = 4 << 20
	rig.router.ServeHTTP(httptest.NewRecorder(), req)
	if r := store.only(t); string(r.body) != `{"model":` || cap(r.req.Body) > 1<<10 {
		t.Errorf("row body %q in a buffer of %d bytes — want the part that came, in its own size", r.body, cap(r.req.Body))
	}
}

// TestRecordingOutcomeWaitsAsLongAsAHold: a backlog that outlasts the bound
// of one statement but not the gateway's wait budget loses nothing: the row
// of a refused request and the outcome of an answered one wait for their
// turn as a hold does, and are written (issue #574, point 7).
func TestRecordingOutcomeWaitsAsLongAsAHold(t *testing.T) {
	const bound = 300 * time.Millisecond // a statement of the double takes microseconds
	defer oai.SetRecordStatementLimit(bound)()
	for _, tc := range []struct {
		name, body string
		status     int
	}{
		{"refused", `{"model":"pub"`, http.StatusBadRequest},
		{"answered", chatBody("pub"), http.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			u := newUpstream(t, recChatAnswer)
			store := newRecStore(nil)
			rig := newChatRig(t, []backends.Backend{u.row("spark", backends.TrustFull, 10)}, 4, 1, withRecordings(store))
			ca := countedConsumer(rig)
			limit := oai.RecordingAccountLimit(chatSettings())
			var fill func()
			full := make(chan struct{})
			if tc.status == http.StatusOK {
				// The account fills once the request is held and at the engine.
				u.setRespond(func(w http.ResponseWriter, _ *http.Request) {
					fill = oai.FillRecordingAccount(limit)
					close(full)
					w.Header().Set("Content-Type", "application/json")
					_, _ = io.WriteString(w, recChatAnswer)
				})
			} else {
				fill = oai.FillRecordingAccount(limit)
				close(full)
			}
			done := make(chan chatAnswer, 1)
			go func() { done <- rig.post(t, tc.body) }()
			<-full
			if !waitFor(5*time.Second, func() bool { return oai.RecordingStats().WaitingStatements == 1 }) {
				t.Fatal("the outcome did not wait for room")
			}
			time.Sleep(2 * bound) // the backlog outlasts the statement's bound
			fill()
			a := <-done
			r := store.only(t)
			if a.status != tc.status || r.state != llmlog.RecordingDone || r.out.Status != tc.status || string(r.response) != string(a.body) {
				t.Errorf("client %d, row %q status %d — want %d in both, the row with the client's answer", a.status, r.state, r.out.Status, tc.status)
			}
			if got := statsOf(ca.ConsumerID); got.Unrecordable != 0 || got.Unfinished != 0 || got.Recorded != 1 {
				t.Errorf("counts %+v — want recorded 1, nothing lost", got)
			}
		})
	}
}

// TestRecordingStreamKeepsItsErrorFrame: the error frame that ends a
// committed stream is part of the recorded answer — a backend's relayed text
// after a grace commit, and the gateway's own after lines —, byte for byte as
// the client got it (issue #574, point 8).
func TestRecordingStreamKeepsItsErrorFrame(t *testing.T) {
	defer oai.SetCommitDistance(20 * time.Millisecond)()
	t.Run("backend_text_after_the_grace_commit", func(t *testing.T) {
		u := newUpstream(t, "")
		u.setRespond(func(w http.ResponseWriter, _ *http.Request) {
			time.Sleep(400 * time.Millisecond) // the stream commits by its grace
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"message":"` + recRejection + `","type":"invalid_request_error"}}`))
		})
		store := newRecStore(nil)
		rig := newChatRig(t, []backends.Backend{u.row("spark", backends.TrustFull, 10)}, 4, 1, withStreamSettings,
			withWait(50*time.Millisecond), withStream(100*time.Millisecond, 15*time.Second, 30*time.Second), withRecordings(store))
		rig.setSettings(func(s *oai.Settings) { s.RelayUpstream4xxMessages = true })
		countedConsumer(rig)
		on := postStream(context.Background(), t, serveHTTP(t, rig.router), streamBody("pub"))
		if on.status != http.StatusOK || !strings.Contains(on.raw, "marker-571-rejected") {
			t.Fatalf("client %d %q — want the backend's text in an error frame (the test does not reach it)", on.status, on.raw)
		}
		checkFrames(t, store, on, oai.CodeUpstreamRejected)
	})
	t.Run("own_text_after_lines", func(t *testing.T) {
		hold := make(chan struct{})
		sh := streamShapes[0]
		steps := append([]sseStep{{data: sh.chunk("one", "")}, {hold: hold}}, sh.steps()...)
		u := newUpstream(t, "")
		u.setRespond(sseRespond(steps, nil, nil))
		store := newRecStore(nil)
		rig := newChatRig(t, []backends.Backend{u.row("spark", backends.TrustFull, 10)}, 4, 1, withStreamSettings, withRecordings(store))
		countedConsumer(rig)
		rv := newRevoker()
		srv := serveHTTP(t, rv.wrap(rig.router))
		resp, err := openStream(context.Background(), srv, streamBody("pub"))
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		first := make([]byte, 1)
		if _, err := io.ReadFull(resp.Body, first); err != nil {
			t.Fatal(err)
		}
		rv.revoke()
		rest, _ := io.ReadAll(resp.Body)
		close(hold)
		on := streamAnswer{status: resp.StatusCode, raw: string(first) + string(rest)}
		if !strings.Contains(on.raw, `"one"`) || !strings.Contains(on.raw, oai.CodeInvalidAPIKey) {
			t.Fatalf("client %q — want a line and then the revocation's frame", on.raw)
		}
		checkFrames(t, store, on, oai.CodeInvalidAPIKey)
	})
}

// checkFrames: the row holds every data line the client got, the error frame
// included, with the stream's 200 and the frame's code.
func checkFrames(t *testing.T, store *recStore, on streamAnswer, code string) {
	t.Helper()
	if !waitFor(5*time.Second, func() bool {
		store.mu.Lock()
		defer store.mu.Unlock()
		return store.finished == 1
	}) {
		t.Fatal("the stream's outcome was not written")
	}
	lines := strings.ReplaceAll(on.raw, ": keepalive\n\n", "")
	r := store.only(t)
	if string(r.response) != lines || r.out.Status != http.StatusOK || r.out.Code != code {
		t.Errorf("row status %d code %q answer\n %q\nwant 200 %q with the client's lines\n %q", r.out.Status, r.out.Code, r.response, code, lines)
	}
}

// unreadStage mounts the recording stage over store before a handler that
// refuses with 413 without looking at the body; wait is how long the stage
// waits for room.
func unreadStage(store *recStore, ca *auth.ConsumerAuth, maxBody int64, wait time.Duration) http.Handler {
	s := chatSettings()
	s.MaxRequestBytes = maxBody
	stage := oai.NewRecordingStage(store, func(context.Context) *auth.ConsumerAuth { return ca },
		func() oai.Settings { return s }, func() time.Duration { return wait })
	rt := chi.NewRouter()
	rt.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			next.ServeHTTP(w, r.WithContext(oai.WithAccessRecord(r.Context(), &oai.AccessRecord{})))
		})
	}, stage.Handler)
	rt.Handle("/*", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { oai.RefuseRequestTooLarge(w, r, maxBody) }))
	return rt
}

// TestRecordingKeepsABodyNobodyRead: a request refused before anything read
// its body — here with 413 — leaves its body in its row up to
// gateway.max_request_bytes, whole or not as request_complete says, the
// declared size beside it; what was read goes back to the account. A body
// that stops coming keeps the part that came (issue #574, point 11).
func TestRecordingKeepsABodyNobodyRead(t *testing.T) {
	const maxBody = 3 << 20 // past the largest chunk of a read (1 MiB)
	fill := func(n int) string { return strings.Repeat("0123456789abcdef", n/16+1)[:n] }
	for _, tc := range []struct {
		name     string
		n        int
		chunked  bool
		kept     int
		complete bool
	}{
		{"over_the_cap", maxBody + 4321, false, maxBody, false},
		{"over_the_cap_chunked", maxBody + 4321, true, maxBody, false},
		{"at_the_cap", maxBody, false, maxBody, true},
		{"small", 700, false, 700, true},
		{"small_chunked", 700, true, 700, true},
		{"none", 0, false, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := newRecStore(nil)
			ca := recordingConsumer(true)
			ca.ConsumerID = uuid.NewString()
			srv := serveHTTP(t, unreadStage(store, ca, maxBody, time.Minute))
			held, body := oai.RecordingHeld(), fill(tc.n)
			var rd io.Reader = strings.NewReader(body)
			if tc.chunked {
				rd = io.MultiReader(rd) // no length to declare
			}
			req, _ := http.NewRequest(http.MethodPost, srv.URL+"/v1/chat/completions", rd)
			resp, err := srv.Client().Do(req)
			if err != nil {
				t.Fatal(err)
			}
			answer, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if !waitFor(5*time.Second, func() bool { return statsOf(ca.ConsumerID).InFlight == 0 }) {
				t.Fatal("the request did not end")
			}
			r := store.only(t)
			declared := int64(tc.n)
			if tc.chunked {
				declared = -1
			}
			if resp.StatusCode != http.StatusRequestEntityTooLarge || r.out.Status != resp.StatusCode || string(r.response) != string(answer) {
				t.Errorf("client %d, row status %d — want 413 both, the row with the client's bytes", resp.StatusCode, r.out.Status)
			}
			if len(r.body) != tc.kept || string(r.body) != body[:tc.kept] || r.req.Complete != tc.complete || r.req.Declared != declared {
				t.Errorf("row: %d of %d bytes (byte-exact %v), complete %v, declared %d — want %d, complete %v, declared %d",
					len(r.body), tc.n, strings.HasPrefix(body, string(r.body)), r.req.Complete, r.req.Declared, tc.kept, tc.complete, declared)
			}
			if after := oai.RecordingHeld(); after != held {
				t.Errorf("the account holds %d bytes more after the request", after-held)
			}
		})
	}
	t.Run("cut_short", func(t *testing.T) {
		store := newRecStore(nil)
		held := oai.RecordingHeld()
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", io.MultiReader(strings.NewReader("the part that came"), brokenReader{}))
		req.ContentLength = maxBody + 1
		w := httptest.NewRecorder()
		unreadStage(store, recordingConsumer(true), maxBody, time.Minute).ServeHTTP(w, req)
		if r := store.only(t); string(r.body) != "the part that came" || r.req.Complete {
			t.Errorf("row body %q complete %v — want the part that came, not complete", r.body, r.req.Complete)
		}
		if after := oai.RecordingHeld(); after != held {
			t.Errorf("the account holds %d bytes more after the request", after-held)
		}
	})
	t.Run("waits_for_its_turn", func(t *testing.T) {
		store := newRecStore(nil)
		ca := knownConsumer(t, maxBody)
		release := oai.FillUnreadTurns(ca.ConsumerID, unreadTurns(maxBody))
		w := httptest.NewRecorder()
		done := make(chan struct{})
		go func() {
			defer close(done)
			req := httptest.NewRequest(http.MethodPost, "/v1/nowhere", strings.NewReader(fill(2<<20)))
			unreadStage(store, ca, maxBody, time.Minute).ServeHTTP(w, req)
		}()
		waited := waitFor(5*time.Second, func() bool { return oai.RecordingStats().WaitingStatements == 1 })
		release()
		<-done
		if r := store.only(t); !waited || len(r.body) != 2<<20 || !r.req.Complete {
			t.Errorf("waited %v, row %d bytes complete %v — want the whole body once the consumer's others had ended", waited, len(r.body), r.req.Complete)
		}
	})
	// The holds of other requests fill the recording's account: the row of a
	// body that was read does not wait for them.
	t.Run("beside_a_full_recording_account", func(t *testing.T) {
		s := chatSettings()
		s.MaxRequestBytes = maxBody
		defer oai.FillRecordingAccount(oai.RecordingAccountLimit(s))()
		defer oai.SetRecordStatementLimit(time.Second)()
		store := newRecStore(nil)
		req := httptest.NewRequest(http.MethodPost, "/v1/nowhere", strings.NewReader(fill(2<<20)))
		unreadStage(store, recordingConsumer(true), maxBody, time.Second).ServeHTTP(httptest.NewRecorder(), req)
		if n := len(store.rows); n != 1 || len(store.only(t).body) != 2<<20 {
			t.Errorf("%d rows — want one with the whole body", n)
		}
	})
	// The bodies of other consumers hold all the account but room: nothing
	// waits for them. A body takes what leaves as much free, the next one
	// still finds room, and what is cut says so.
	t.Run("does_not_wait_for_other_consumers", func(t *testing.T) {
		const room = 1 << 20
		defer oai.FillUnreadAccount(oai.UnreadAccountLimit(oai.Settings{MaxRequestBytes: maxBody}) - room)()
		held := oai.RecordingHeld()
		for _, tc := range []struct {
			name           string
			n, atLeast, to int
		}{{"small", 700, 700, 700}, {"large", 2 << 20, room / 4, room / 2}} {
			store := newRecStore(nil)
			ca := recordingConsumer(true)
			ca.ConsumerID = uuid.NewString()
			req := httptest.NewRequest(http.MethodPost, "/v1/nowhere", strings.NewReader(fill(tc.n)))
			start := time.Now()
			unreadStage(store, ca, maxBody, time.Minute).ServeHTTP(httptest.NewRecorder(), req)
			r := store.only(t)
			if took := time.Since(start); took > 30*time.Second || len(r.body) < tc.atLeast || len(r.body) > tc.to ||
				string(r.body) != fill(tc.n)[:len(r.body)] || r.req.Complete != (len(r.body) == tc.n) || r.req.Declared != int64(tc.n) {
				t.Errorf("%s: %d of %d bytes, complete %v, after %v — want %d to %d at once, complete only when whole", tc.name, len(r.body), tc.n, r.req.Complete, took, tc.atLeast, tc.to)
			}
			if after := oai.RecordingHeld(); after != held {
				t.Errorf("%s: the account holds %d bytes more after the request", tc.name, after-held)
			}
		}
	})
}

// knownConsumer is a recording consumer under an id of its own that has sent
// a request before.
func knownConsumer(t *testing.T, maxBody int64) *auth.ConsumerAuth {
	t.Helper()
	ca := recordingConsumer(true)
	ca.ConsumerID = uuid.NewString()
	unreadStage(newRecStore(nil), ca, maxBody, time.Minute).ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/v1/nowhere", nil))
	return ca
}

// unreadTurns is how much one consumer's bodies read for their row alone may
// be together at maxBody.
func unreadTurns(maxBody int64) int64 {
	return oai.UnreadTurnsLimit(oai.Settings{MaxRequestBytes: maxBody})
}

// TestRecordingUnreadBodiesWaitForEachOther: bodies of one consumer that
// nobody read and that arrive together wait for each other when together they
// are more than its part of the account — here there is room for one at a time
// — each whole up to the cap, none cut because the others of its consumer hold
// what it needs (issue #574, point 11).
func TestRecordingUnreadBodiesWaitForEachOther(t *testing.T) {
	const maxBody, n = 2 << 20, 12
	store := newRecStore(nil)
	ca := knownConsumer(t, maxBody)
	defer oai.FillUnreadTurns(ca.ConsumerID, unreadTurns(maxBody)-maxBody)()
	srv := serveHTTP(t, unreadStage(store, ca, maxBody, time.Minute))
	body := strings.Repeat("x", maxBody+1)
	held := oai.RecordingHeld()
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() {
			var rd io.Reader = strings.NewReader(body)
			if i%2 == 1 {
				rd = io.MultiReader(rd) // chunked
			}
			resp, err := srv.Client().Post(srv.URL+"/v1/chat/completions", "application/json", rd)
			if err != nil {
				return // the server closes a connection whose body it left unread; the row counts
			}
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
		})
	}
	wg.Wait()
	if !waitFor(time.Minute, func() bool { c := statsOf(ca.ConsumerID); return c.InFlight == 0 && c.Admitted == n+1 }) {
		t.Fatalf("counts %+v, want %d requests ended", statsOf(ca.ConsumerID), n)
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	for id, r := range store.rows {
		if len(r.body) != maxBody {
			t.Errorf("row %s holds %d bytes, want the %d of the cap", id, len(r.body), maxBody)
		}
	}
	if len(store.rows) != n || oai.RecordingHeld() != held {
		t.Errorf("%d rows, %d bytes still held — want %d and none", len(store.rows), oai.RecordingHeld()-held, n)
	}
}

// TestRecordingStalledBodyHoldsUpNoOtherRequest: clients that stop in the
// middle of a body nobody asked for keep what they sent until their wait ends,
// never the room another request's hold needs: a recorded chat is held and
// answered beside them (issue #574, point 11).
func TestRecordingStalledBodyHoldsUpNoOtherRequest(t *testing.T) {
	const maxBody = 8 << 20
	stalled := newRecStore(nil)
	ca := recordingConsumer(true)
	ca.ConsumerID = uuid.NewString()
	srv := serveHTTP(t, unreadStage(stalled, ca, maxBody, time.Hour))
	part, held := strings.Repeat("x", 7<<20), oai.RecordingHeld()
	for range 5 {
		conn, err := net.Dial("tcp", srv.Listener.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = conn.Close() }()
		go func() {
			_, _ = fmt.Fprintf(conn, "POST /v1/chat/completions HTTP/1.1\r\nHost: x\r\nContent-Length: %d\r\n\r\n%s", maxBody+1, part)
		}()
	}
	// Two are all the consumer may hold, three wait for their turn.
	full := func() bool {
		return oai.RecordingStats().WaitingStatements == 3 && oai.RecordingHeld()-held == 2*maxBody
	}
	if !waitFor(time.Minute, full) {
		t.Fatalf("%d bodies wait, %d bytes held — want 3 behind the two that stalled", oai.RecordingStats().WaitingStatements, oai.RecordingHeld()-held)
	}
	u := newUpstream(t, recChatAnswer)
	store := newRecStore(nil)
	rig := newChatRig(t, []backends.Backend{u.row("spark", backends.TrustFull, 10)}, 4, 1, withRecordings(store))
	countedConsumer(rig)
	start := time.Now()
	a := rig.post(t, `{"model":"pub","messages":[{"role":"user","content":"`+strings.Repeat("y", 1<<20)+`"}]}`)
	if r := store.only(t); a.status != http.StatusOK || r.out.Status != http.StatusOK {
		t.Errorf("a recorded chat beside stalled bodies: %d after %v, row %d — want 200 in both", a.status, time.Since(start), r.out.Status)
	}
	if !waitFor(time.Minute, full) {
		t.Error("the stalled bodies ended during the chat (the test does not hold what it set up)")
	}
}

// twoConsumers mounts the recording stage before a handler that refuses with
// 413 without looking at the body, for a consumer per request: the one the
// request's X-Consumer header names.
func twoConsumers(t *testing.T, store *recStore, maxBody int64, wait time.Duration, consumers map[string]*auth.ConsumerAuth) *httptest.Server {
	t.Helper()
	s := chatSettings()
	s.MaxRequestBytes = maxBody
	stage := oai.NewRecordingStage(store,
		func(ctx context.Context) *auth.ConsumerAuth {
			ca, _ := ctx.Value(consumerKey{}).(*auth.ConsumerAuth)
			return ca
		},
		func() oai.Settings { return s }, func() time.Duration { return wait })
	h := stage.Handler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { oai.RefuseRequestTooLarge(w, r, maxBody) }))
	return serveHTTP(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), consumerKey{}, consumers[r.Header.Get("X-Consumer")])))
	}))
}

// stalledRequest sends the head of a request with n declared bytes (below 0:
// chunked) and part of its body, and nothing more: the client stalls with the
// connection open until t ends.
func stalledRequest(t *testing.T, srv *httptest.Server, path, consumer string, n int, part string) net.Conn {
	t.Helper()
	conn, err := net.Dial("tcp", srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	length := fmt.Sprintf("Content-Length: %d", n)
	if n < 0 {
		length, part = "Transfer-Encoding: chunked", fmt.Sprintf("%x\r\n%s\r\n", len(part), part)
	}
	if _, err := fmt.Fprintf(conn, "POST %s HTTP/1.1\r\nHost: x\r\nX-Consumer: %s\r\nContent-Type: application/json\r\n%s\r\n\r\n%s", path, consumer, length, part); err != nil {
		t.Fatal(err)
	}
	return conn
}

// TestRecordingStalledBodyHoldsUpNoOtherConsumer: a client that stalls in a
// body past the cap holds up no other consumer. Another recording consumer's
// refusal — of a small body, of one at the cap — goes out while it stalls, its
// row with the whole body, also when the stalled ones hold all their consumer
// may; so does another small one of the same consumer beside one that stalls
// (issue #574, point 11; the check of PR #813 measured 20 s for the first).
func TestRecordingStalledBodyHoldsUpNoOtherConsumer(t *testing.T) {
	const maxBody = 8 << 20
	store := newRecStore(nil)
	a, b := recordingConsumer(true), recordingConsumer(true)
	a.ConsumerID, b.ConsumerID = uuid.NewString(), uuid.NewString()
	srv := twoConsumers(t, store, maxBody, 20*time.Second, map[string]*auth.ConsumerAuth{"a": a, "b": b})
	held := oai.RecordingHeld()
	for _, tc := range []struct {
		name, consumer string
		body           string
		stalled        int64 // requests of a that stall beside it
	}{
		{"another_consumer", "b", "twenty bytes of body", 1},
		{"another_consumer_at_the_cap", "b", strings.Repeat("x", maxBody), 1},
		{"the_same_consumer", "a", "twenty bytes too, a", 1},
		{"another_consumer_beside_a_full_one", "b", "twenty bytes again b", 2},
		{"another_consumer_at_the_cap_beside_a_full_one", "b", strings.Repeat("y", maxBody), 2},
	} {
		if tc.stalled > statsOf(a.ConsumerID).InFlight {
			stalledRequest(t, srv, "/v1/nowhere", "a", maxBody+1, strings.Repeat("a", maxBody-1))
		}
		t.Run(tc.name, func(t *testing.T) {
			if !waitFor(10*time.Second, func() bool { return oai.RecordingHeld()-held == tc.stalled*maxBody }) {
				t.Fatalf("%d bytes held — want %d stalled bodies", oai.RecordingHeld()-held, tc.stalled)
			}
			req, _ := http.NewRequest(http.MethodPost, srv.URL+"/v1/nowhere", strings.NewReader(tc.body))
			req.Header.Set("X-Consumer", tc.consumer)
			start := time.Now()
			resp, err := srv.Client().Do(req)
			if err != nil {
				t.Fatal(err)
			}
			_ = resp.Body.Close()
			took := time.Since(start)
			if statsOf(a.ConsumerID).InFlight != tc.stalled {
				t.Errorf("the refusal took %v, past the end of a stalled request — want it beside them", took)
			}
			store.mu.Lock()
			defer store.mu.Unlock()
			found := false
			for _, r := range store.rows {
				found = found || string(r.body) == tc.body && r.req.Complete
			}
			if resp.StatusCode != http.StatusRequestEntityTooLarge || !found {
				t.Errorf("client %d after %v, a row with the whole body %v — want 413 and the row", resp.StatusCode, took, found)
			}
		})
	}
}

// TestRecordingStalledBodyEndsWithItsWait: a body read for its row alone has
// the hold's wait (dispatch.external_max_wait) to arrive; one that stalls ends
// then with its refusal, and its row has what came (issue #574, point 11).
func TestRecordingStalledBodyEndsWithItsWait(t *testing.T) {
	defer oai.SetRecordStatementLimit(100 * time.Millisecond)()
	const maxBody = 8 << 20
	store := newRecStore(nil)
	a := recordingConsumer(true)
	a.ConsumerID = uuid.NewString()
	held := oai.RecordingHeld()
	srv := twoConsumers(t, store, maxBody, 300*time.Millisecond, map[string]*auth.ConsumerAuth{"a": a})
	conn := stalledRequest(t, srv, "/v1/nowhere", "a", maxBody+1, "the part that came")
	_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatalf("no answer to the stalled request: %v", err)
	}
	answer, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	r := store.only(t)
	if resp.StatusCode != http.StatusRequestEntityTooLarge || string(r.body) != "the part that came" || r.req.Complete || string(r.response) != string(answer) {
		t.Errorf("client %d, row body %q complete %v, the client's answer %v — want 413, the part, not complete",
			resp.StatusCode, r.body, r.req.Complete, string(r.response) == string(answer))
	}
	if after := oai.RecordingHeld(); after != held {
		t.Errorf("the account holds %d bytes more after the request", after-held)
	}
}

// TestRecordingBodyOnItsWayAtTheShutdown: a body that is still arriving when
// the daemon stops — read for its row alone after a refusal, or read by a
// route — does not take its request with the process: the read ends one
// statement's bound after the stop, the row holds what came with the answer
// the client gets, and the HTTP drain ends by itself (issue #574, point 11).
func TestRecordingBodyOnItsWayAtTheShutdown(t *testing.T) {
	defer oai.SetRecordStatementLimit(100 * time.Millisecond)()
	const part = `{"model":"pub","part":"that came`
	check := func(t *testing.T, srv *httptest.Server, store *recStore, consumer, path string, n int, stop func(), status int) {
		t.Helper()
		conn := stalledRequest(t, srv, path, "a", n, part)
		if !waitFor(5*time.Second, func() bool { return statsOf(consumer).InFlight == 1 }) {
			t.Fatal("the stalled request did not arrive")
		}
		stop()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		err := srv.Config.Shutdown(ctx)
		if c := statsOf(consumer); err != nil || c.InFlight != 0 || c.Recorded != 1 {
			t.Fatalf("after the drain (%v): %+v — want the request recorded and none in flight", err, c)
		}
		_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
		resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
		if err != nil {
			t.Fatalf("no answer: %v", err)
		}
		answer, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		r := store.only(t)
		if resp.StatusCode != status || r.out.Status != status || string(r.response) != string(answer) || string(r.body) != part || r.req.Complete {
			t.Errorf("client %d %q, row status %d body %q complete %v, the client's answer %v — want %d in both, the part, not complete",
				resp.StatusCode, answer, r.out.Status, r.body, r.req.Complete, string(r.response) == string(answer), status)
		}
	}
	for name, n := range map[string]int{"read_for_the_row": 4096, "read_for_the_row_chunked": -1} {
		t.Run(name, func(t *testing.T) {
			store := newRecStore(nil)
			ca := recordingConsumer(true)
			ca.ConsumerID = uuid.NewString()
			life, stop := context.WithCancel(context.Background())
			defer stop()
			stage := oai.NewRecordingStage(store, func(context.Context) *auth.ConsumerAuth { return ca },
				chatSettings, func() time.Duration { return time.Minute })
			stage.StopsWith(life)
			srv := serveHTTP(t, stage.Handler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { oai.NotFound(w, r) })))
			check(t, srv, store, ca.ConsumerID, "/v1/nowhere", n, stop, http.StatusNotFound)
		})
	}
	for _, rt := range recRoutes {
		t.Run(rt.name, func(t *testing.T) {
			store := newRecStore(nil)
			life, stop := context.WithCancel(context.Background())
			defer stop()
			rig := rt.rig(t, store, func(r *chatRig) { r.deps.Lifecycle = life })
			rig.recStage.StopsWith(life)
			ca := countedConsumer(rig)
			check(t, serveHTTP(t, rig.router), store, ca.ConsumerID, rt.path, 4096, stop, http.StatusServiceUnavailable)
		})
	}
}

// lateEOF is a request's body whose end reaches its reader only after pause:
// net/http has seen the end by then.
type lateEOF struct {
	io.ReadCloser
	pause time.Duration
}

func (b lateEOF) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if errors.Is(err, io.EOF) {
		time.Sleep(b.pause)
	}
	return n, err
}

// TestRecordingCutReadEndsNoOtherRequest: a body that ends at the moment its
// wait does is whole, and the deadline that would have cut it — the
// connection's, whose context net/http ends with a read that fails — reaches
// no later request of the client: the connection closes with the answer.
func TestRecordingCutReadEndsNoOtherRequest(t *testing.T) {
	defer oai.SetRecordStatementLimit(50 * time.Millisecond)()
	store := newRecStore(nil)
	stage := oai.NewRecordingStage(store, func(context.Context) *auth.ConsumerAuth { return recordingConsumer(true) },
		chatSettings, func() time.Duration { return 50 * time.Millisecond })
	h := stage.Handler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { oai.NotFound(w, r) }))
	ended := make(chan error, 2)
	srv := serveHTTP(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ended <- r.Context().Err()
		r.Body = lateEOF{r.Body, 200 * time.Millisecond}
		h.ServeHTTP(w, r)
	}))
	for i := range 2 {
		a := postVia(t, srv, "/v1/nowhere", "a whole body")
		if err := <-ended; err != nil || a.status != http.StatusNotFound {
			t.Errorf("request %d: started with its context ended (%v), answer %d — want a live one and 404", i+1, err, a.status)
		}
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	for _, r := range store.rows {
		if string(r.body) != "a whole body" || !r.req.Complete {
			t.Errorf("row body %q complete %v — want the whole body", r.body, r.req.Complete)
		}
	}
}

// revokedBody revokes the running requests at its first read, which fails
// with err.
type revokedBody struct {
	rv  *revoker
	err error
}

func (b revokedBody) Read([]byte) (int, error) {
	b.rv.revoke()
	return 0, b.err
}

// TestBodyReadThatFailsAfterARevocation: a key revoked while its client still
// sends the body gets its 401 when that read fails — the client gone, the
// time for reading the request over —, recorded or not: not an answer nobody
// wrote, which net/http sends as an empty 200, and not the 408 of a key that
// still serves.
func TestBodyReadThatFailsAfterARevocation(t *testing.T) {
	for _, rt := range recRoutes {
		for i, fails := range []error{io.ErrUnexpectedEOF, io.ErrUnexpectedEOF, os.ErrDeadlineExceeded, os.ErrDeadlineExceeded} {
			on := i%2 == 1
			t.Run(fmt.Sprintf("%s/recorded_%v/late_%v", rt.name, on, i > 1), func(t *testing.T) {
				store := newRecStore(nil)
				rig := rt.rig(t, store)
				rig.ca.Store(recordingConsumer(on))
				rv := newRevoker()
				w := httptest.NewRecorder()
				rv.wrap(rig.router).ServeHTTP(w, httptest.NewRequest(http.MethodPost, rt.path, revokedBody{rv, fails}))
				if w.Code != http.StatusUnauthorized || !strings.Contains(w.Body.String(), oai.CodeInvalidAPIKey) {
					t.Errorf("client %d %q — want 401 %s", w.Code, w.Body, oai.CodeInvalidAPIKey)
				}
				if on {
					if r := store.only(t); r.out.Status != http.StatusUnauthorized || r.out.Code != oai.CodeInvalidAPIKey {
						t.Errorf("row status %d code %q — want the 401", r.out.Status, r.out.Code)
					}
				}
			})
		}
	}
}

// lateBody is a request's body whose read runs past the time for reading the
// request as the daemon stops: net/http has ended the request's context for it
// before the stop is seen.
type lateBody struct{ timeout, stop func() }

func (b lateBody) Read([]byte) (int, error) {
	b.timeout()
	b.stop()
	return 0, os.ErrDeadlineExceeded
}

// TestBodyReadThatIsLateAsTheDaemonStops: a body read that ends at its
// deadline in the moment the daemon stops gets the shutdown's 503, whichever
// of the two the run heard of first: the client is there.
func TestBodyReadThatIsLateAsTheDaemonStops(t *testing.T) {
	for _, rt := range recRoutes {
		t.Run(rt.name, func(t *testing.T) {
			store := newRecStore(nil)
			life, stop := context.WithCancel(context.Background())
			defer stop()
			rig := rt.rig(t, store, func(r *chatRig) { r.deps.Lifecycle = life })
			rig.ca.Store(recordingConsumer(true))
			ctx, timeout := context.WithCancel(context.Background())
			defer timeout()
			w := httptest.NewRecorder()
			rig.router.ServeHTTP(w, httptest.NewRequest(http.MethodPost, rt.path, lateBody{timeout, stop}).WithContext(ctx))
			if r := store.only(t); w.Code != http.StatusServiceUnavailable || !strings.Contains(w.Body.String(), "shutting down") || r.out.Status != w.Code {
				t.Errorf("client %d %q, row status %d — want the shutdown's 503 in both", w.Code, w.Body, r.out.Status)
			}
		})
	}
}

// TestRecordingAnswerOutlivesItsWriteDeadline: a held answer whose row took
// longer than the write deadline the route had set still reaches the client:
// the row names it, so the client gets it — the same envelope, over a real
// connection (issue #574, point 7: outcomes wait longer than they did).
func TestRecordingAnswerOutlivesItsWriteDeadline(t *testing.T) {
	store := newRecStore(nil)
	gate := make(chan struct{})
	store.set(func(s *recStore) { s.insertGate = gate })
	stage := oai.NewRecordingStage(store, func(context.Context) *auth.ConsumerAuth { return recordingConsumer(true) },
		func() oai.Settings { return chatSettings() }, func() time.Duration { return time.Minute })
	const deadline = 150 * time.Millisecond
	srv := serveHTTP(t, stage.Handler(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(deadline))
		oai.WriteCode(w, oai.CodeUpstreamRejected, "held past its deadline", false)
	})))
	time.AfterFunc(3*deadline, func() { close(gate) })
	a := postVia(t, srv, "/v1/chat/completions", "{}")
	r := store.only(t)
	if a.status != http.StatusBadRequest || r.out.Status != a.status || string(r.response) != string(a.body) {
		t.Errorf("client %d %q, row %d %q — want the 400 in both", a.status, a.body, r.out.Status, r.response)
	}
}

// TestRecordingWaitsEndWithTheDaemon: once the daemon stops, a row that waits
// for its turn waits no longer than one statement may run — written or given
// up, counted and logged inside the shutdown's drain, not cut off with the
// process (issue #574, point 7).
func TestRecordingWaitsEndWithTheDaemon(t *testing.T) {
	defer oai.SetRecordStatementLimit(100 * time.Millisecond)()
	u := newUpstream(t, recChatAnswer)
	store := newRecStore(nil)
	rig := newChatRig(t, []backends.Backend{u.row("spark", backends.TrustFull, 10)}, 4, 1, withRecordings(store), // MaxWait 20 s
		func(r *chatRig) {
			life, stop := context.WithCancel(context.Background())
			t.Cleanup(stop)
			r.recStage.StopsWith(life)
			r.stopDaemon = stop
		})
	ca := countedConsumer(rig)
	defer oai.FillRecordingAccount(oai.RecordingAccountLimit(chatSettings()))()
	logs := chCaptureLog(t)
	done := make(chan chatAnswer, 1)
	go func() { done <- rig.post(t, `{"model":"pub"`) }()
	if !waitFor(5*time.Second, func() bool { return oai.RecordingStats().WaitingStatements == 1 }) {
		t.Fatal("the row did not wait for room")
	}
	rig.stopDaemon()
	select {
	case a := <-done:
		if a.status != http.StatusBadRequest {
			t.Errorf("client %d, want its refusal", a.status)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the row still waits for the hold's 20 s after the daemon stopped")
	}
	if got := statsOf(ca.ConsumerID); got.Unrecordable != 1 || !strings.Contains(logs.String(), "could not be recorded") {
		t.Errorf("counts %+v — want unrecordable 1 and its log line", got)
	}
}

type brokenReader struct{}

func (brokenReader) Read([]byte) (int, error) { return 0, io.ErrUnexpectedEOF }

// slowStore is a recording store whose every statement takes d, or as long
// as its caller lets it when that is shorter (a database that is stuck).
type slowStore struct {
	*recStore
	d time.Duration
}

func (s slowStore) wait(ctx context.Context) error {
	select {
	case <-time.After(s.d):
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s slowStore) Open(ctx context.Context, q llmlog.RecordedRequest) error {
	if err := s.wait(ctx); err != nil {
		return err
	}
	return s.recStore.Open(ctx, q)
}

func (s slowStore) Finish(ctx context.Context, id string, o llmlog.RecordedOutcome) error {
	if err := s.wait(ctx); err != nil {
		return err
	}
	return s.recStore.Finish(ctx, id, o)
}

func (s slowStore) Insert(ctx context.Context, q llmlog.RecordedRequest, o llmlog.RecordedOutcome) error {
	if err := s.wait(ctx); err != nil {
		return err
	}
	return s.recStore.Insert(ctx, q, o)
}

// refuseConsumer refuses every request of the consumer id and admits the
// others.
type refuseConsumer struct {
	oai.Limiter
	id string
}

func (l refuseConsumer) Admit(ctx context.Context, ca *auth.ConsumerAuth, a modelalias.Alias, e oai.Estimate) (oai.LimitReservation, *oai.LimitRefusal) {
	if ca.ConsumerID == l.id {
		return nil, &oai.LimitRefusal{Code: oai.CodeRateLimitExceeded, Message: "slow down", ShouldRetry: true, RetryAfter: time.Second}
	}
	return l.Limiter.Admit(ctx, ca, a, e)
}

// TestRecordingBackpressureProbe (opt-in, CTX_RECORD_PROBE=1) measures what
// the refused requests of a recording consumer do to another consumer while
// the database takes the recording's rows slowly or not at all (issue #574,
// point 7): the other consumer's answers, the peak of the in-flight budget,
// how long the refusals took and what happened to their rows. The budget is
// the default 512 MiB; "unrecorded" is the same load of a consumer that does
// not record.
func TestRecordingBackpressureProbe(t *testing.T) {
	if os.Getenv("CTX_RECORD_PROBE") != "1" {
		t.Skip("opt-in probe (CTX_RECORD_PROBE=1)")
	}
	for _, sc := range []struct {
		name      string
		records   bool
		statement time.Duration
		body      int
		every     time.Duration
	}{
		{"unrecorded_small", false, 0, 14 << 10, 20 * time.Millisecond},
		{"stuck_small", true, time.Hour, 14 << 10, 20 * time.Millisecond},
		{"slow_small", true, 200 * time.Millisecond, 14 << 10, 20 * time.Millisecond},
		{"unrecorded_large", false, 0, 3 << 19, 200 * time.Millisecond},
		{"stuck_large", true, time.Hour, 3 << 19, 200 * time.Millisecond},
		{"slow_large", true, 400 * time.Millisecond, 3 << 19, 200 * time.Millisecond},
	} {
		t.Run(sc.name, func(t *testing.T) {
			u := newUpstream(t, recChatAnswer)
			store := newRecStore(nil)
			recorder, other := recordingConsumer(sc.records), urgentApp()
			recorder.ConsumerID = uuid.NewString()
			rig := newChatRig(t, []backends.Backend{u.row("spark", backends.TrustFull, 10)}, 16, 1, withoutCensus,
				withDeps(func(d *oai.Deps) { d.Limiter = refuseConsumer{d.Limiter, recorder.ConsumerID} }), withRecordings(slowStore{store, sc.statement}))
			rig.setSettings(func(s *oai.Settings) { s.InflightBudget = 512 << 20 })
			rig.ca.Store(nil) // each request brings its consumer
			send := func(ca *auth.ConsumerAuth, body string) (int, time.Duration) {
				req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
				w := httptest.NewRecorder()
				start := time.Now()
				rig.router.ServeHTTP(w, req.WithContext(context.WithValue(req.Context(), consumerKey{}, ca)))
				return w.Code, time.Since(start)
			}
			const run = 12 * time.Second
			refused := `{"model":"pub","messages":[{"role":"user","content":"` + strings.Repeat("x", sc.body) + `"}]}`
			var mu sync.Mutex
			theirs, others, slowest := map[int]int{}, map[int]int{}, time.Duration(0)
			var peak atomic.Int64
			var wg sync.WaitGroup
			steady := func(ca *auth.ConsumerAuth, every time.Duration, body string, codes map[int]int, long *time.Duration) {
				for end := time.Now().Add(run); time.Now().Before(end); time.Sleep(every) {
					wg.Go(func() {
						code, took := send(ca, body)
						mu.Lock()
						codes[code]++
						if long != nil {
							*long = max(*long, took)
						}
						mu.Unlock()
					})
					peak.Store(max(peak.Load(), rig.budget.InUse()))
				}
			}
			wg.Go(func() { steady(other, 100*time.Millisecond, chatBody("pub"), others, nil) })
			steady(recorder, sc.every, refused, theirs, &slowest)
			waiting := oai.RecordingStats().WaitingStatements
			wg.Wait()
			got := statsOf(recorder.ConsumerID)
			t.Logf("PROBE %-16s other consumer %v; recording consumer %v, rows %d, lost %d, slowest refusal %.1f s; in-flight peak %.0f MiB, %d statements waiting at the end",
				sc.name, others, theirs, got.Recorded, got.Unrecordable, slowest.Seconds(), float64(peak.Load())/(1<<20), waiting)
		})
	}
}
