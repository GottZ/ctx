package oai_test

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/GottZ/ctx/internal/auth"
	"github.com/GottZ/ctx/internal/oai"
)

// The room of a body that is read for its row alone (unreadAccount), between
// recording consumers: what one holds, stalled or not, cuts no body of another
// (follow-up of PR #813, B1).

// unreadRig is a recording stage before a handler that answers 404 without
// looking at the body, for the consumers a and b.
type unreadRig struct {
	srv   *httptest.Server
	store *recStore
	by    map[string]*auth.ConsumerAuth
	held  int64
}

// newUnreadRig builds one with bodies up to maxBody. No row is written before
// the returned gate is closed: the bodies stand beside each other until then.
func newUnreadRig(t *testing.T, maxBody int64) (u *unreadRig, gate chan struct{}) {
	t.Helper()
	gate = make(chan struct{})
	u = &unreadRig{store: newRecStore(nil), by: map[string]*auth.ConsumerAuth{}, held: oai.RecordingHeld()}
	u.store.insertGate = gate
	for _, name := range []string{"a", "b"} {
		u.by[name] = recordingConsumer(true)
		u.by[name].ConsumerID = uuid.NewString()
	}
	s := chatSettings()
	s.MaxRequestBytes = maxBody
	h := oai.NewRecordingStage(u.store,
		func(ctx context.Context) *auth.ConsumerAuth { return u.by[ctx.Value(consumerKey{}).(string)] },
		func() oai.Settings { return s }, func() time.Duration { return time.Minute }).
		Handler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { oai.NotFound(w, r) }))
	u.srv = serveHTTP(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), consumerKey{}, r.Header.Get("X-Consumer"))))
	}))
	return u, gate
}

// holds waits until the bodies hold n bytes.
func (u *unreadRig) holds(t *testing.T, n int64) {
	t.Helper()
	if !waitFor(10*time.Second, func() bool { return oai.RecordingHeld()-u.held == n }) {
		t.Fatalf("the bodies hold %d bytes, want %d", oai.RecordingHeld()-u.held, n)
	}
}

// send posts body n times at once as consumer b.
func (u *unreadRig) send(n int, body func() io.Reader) *sync.WaitGroup {
	var wg sync.WaitGroup
	for range n {
		wg.Go(func() {
			req, _ := http.NewRequest(http.MethodPost, u.srv.URL+"/v1/nowhere", body())
			req.Header.Set("X-Consumer", "b")
			if resp, err := u.srv.Client().Do(req); err == nil {
				_ = resp.Body.Close()
			}
		})
	}
	return &wg
}

// atTheirRows waits until n bodies have been read and wait for their row.
func (u *unreadRig) atTheirRows(t *testing.T, n int64) {
	t.Helper()
	if !waitFor(10*time.Second, func() bool { return u.store.inInsert.Load() == n }) {
		t.Errorf("%d bodies at their rows, want %d", u.store.inInsert.Load(), n)
	}
}

// whole checks that b's n rows hold bodies of size bytes, each complete.
func (u *unreadRig) whole(t *testing.T, n int, size int) {
	t.Helper()
	if !waitFor(10*time.Second, func() bool { return statsOf(u.by["b"].ConsumerID).InFlight == 0 }) {
		t.Fatal("the requests did not end")
	}
	u.store.mu.Lock()
	defer u.store.mu.Unlock()
	rows := 0
	for _, r := range u.store.rows {
		if r.req.ConsumerID != u.by["b"].ConsumerID {
			continue
		}
		rows++
		if len(r.body) != size || !r.req.Complete {
			t.Errorf("a row holds %d of %d bytes, complete %v", len(r.body), size, r.req.Complete)
		}
	}
	if rows != n {
		t.Errorf("%d rows, want %d", rows, n)
	}
}

// TestRecordingBodyIsNotCutByAnotherConsumer: two bodies at the cap that one
// consumer sends at once and nobody read — all it may hold — are whole in their
// rows beside another recording consumer: one that holds a byte, one that holds
// all it may, and one that takes that while they arrive.
func TestRecordingBodyIsNotCutByAnotherConsumer(t *testing.T) {
	const maxBody = 1 << 20
	full := func() io.Reader { return strings.NewReader(strings.Repeat("b", maxBody)) }
	stall := func(t *testing.T, u *unreadRig, n, size int) {
		for range n {
			stalledRequest(t, u.srv, "/v1/nowhere", "a", size, strings.Repeat("a", size-1))
		}
	}
	t.Run("beside_one_byte", func(t *testing.T) {
		u, gate := newUnreadRig(t, maxBody)
		stall(t, u, 1, 2)
		u.holds(t, 2)
		sent := u.send(2, full)
		u.atTheirRows(t, 2)
		close(gate)
		sent.Wait()
		u.whole(t, 2, maxBody)
	})
	t.Run("beside_all_it_may_hold", func(t *testing.T) {
		u, gate := newUnreadRig(t, maxBody)
		stall(t, u, 2, maxBody)
		u.holds(t, 2*maxBody)
		sent := u.send(2, full)
		u.atTheirRows(t, 2)
		close(gate)
		sent.Wait()
		u.whole(t, 2, maxBody)
	})
	t.Run("before_all_it_may_hold", func(t *testing.T) {
		u, gate := newUnreadRig(t, maxBody)
		var conns []io.Writer
		for range 2 {
			conns = append(conns, stalledRequest(t, u.srv, "/v1/nowhere", "b", maxBody, "b"))
		}
		const first = 512 // the buffer of a body's first bytes (readChunkMin)
		u.holds(t, 2*first)
		stall(t, u, 2, maxBody)
		u.holds(t, 2*first+2*maxBody)
		for _, c := range conns {
			_, _ = io.WriteString(c, strings.Repeat("b", maxBody-1))
		}
		u.atTheirRows(t, 2)
		close(gate)
		u.whole(t, 2, maxBody)
	})
}

// TestRecordingArrivedBodyCountsAsWhatItIs: a body counts against the other
// ones of its consumer with the size it can have only until it has arrived:
// small ones without a declared length whose rows wait hold up no other.
func TestRecordingArrivedBodyCountsAsWhatItIs(t *testing.T) {
	const maxBody, small = 1 << 20, "a small one"
	u, gate := newUnreadRig(t, maxBody)
	sent := u.send(3, func() io.Reader { return io.MultiReader(strings.NewReader(small)) }) // two of the full size are all it may hold
	u.atTheirRows(t, 3)
	close(gate)
	sent.Wait()
	u.whole(t, 3, len(small))
	u.holds(t, 0)
	if n := oai.UnreadTurns(u.by["b"].ConsumerID); n != 0 {
		t.Errorf("%d bytes booked against the consumer's next bodies after all have ended, want 0", n)
	}
}
