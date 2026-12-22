package oai_test

import (
	"context"
	"fmt"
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

// The room of a body that is read for its row alone (takeUnread), between
// recording consumers: what one holds, stalled or not, cuts no body of another
// (follow-up of PR #813, B1).

// unreadRig is a recording stage before a handler that answers 404 without
// looking at the body, for the consumers a, b and c.
type unreadRig struct {
	srv     *httptest.Server
	store   *recStore
	by      map[string]*auth.ConsumerAuth
	budget  *oai.Budget
	maxBody int64
	held    int64
}

// newUnreadRig builds one with bodies up to maxBody; spills: a body without
// room in the account takes it in the in-flight budget.
func newUnreadRig(t *testing.T, maxBody int64, spills bool) *unreadRig {
	t.Helper()
	u := &unreadRig{store: newRecStore(nil), by: map[string]*auth.ConsumerAuth{}, budget: &oai.Budget{}, maxBody: maxBody, held: oai.RecordingHeld()}
	for _, name := range []string{"a", "b", "c"} {
		u.by[name] = recordingConsumer(true)
		u.by[name].ConsumerID = uuid.NewString()
	}
	s := chatSettings()
	s.MaxRequestBytes = maxBody
	s.InflightBudget = 64 * maxBody
	stage := oai.NewRecordingStage(u.store,
		func(ctx context.Context) *auth.ConsumerAuth { return u.by[ctx.Value(consumerKey{}).(string)] },
		func() oai.Settings { return s }, func() time.Duration { return time.Minute })
	if spills {
		stage.SpillsInto(u.budget)
	}
	h := stage.Handler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { oai.NotFound(w, r) }))
	u.srv = serveHTTP(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), consumerKey{}, r.Header.Get("X-Consumer"))))
	}))
	return u
}

// stall has consumer stall in n bodies, each the last byte short of size.
func (u *unreadRig) stall(t *testing.T, consumer string, n int, size int64) {
	t.Helper()
	id := u.by[consumer].ConsumerID
	for range n {
		before := oai.RecordingHeld() + u.budget.InUse()
		stalledRequest(t, u.srv, "/v1/nowhere", consumer, int(size), strings.Repeat("s", int(size-1)))
		if !waitFor(10*time.Second, func() bool { return oai.RecordingHeld()+u.budget.InUse() >= before+size-1 }) {
			t.Fatalf("%s: %+v, the stalled body did not take its room", consumer, statsOf(id))
		}
	}
}

// send posts n bodies of size bytes as consumer at once and waits for their
// answers.
func (u *unreadRig) send(consumer string, n int, size int64) *sync.WaitGroup {
	var wg sync.WaitGroup
	for range n {
		wg.Go(func() {
			req, _ := http.NewRequest(http.MethodPost, u.srv.URL+"/v1/nowhere", strings.NewReader(strings.Repeat("b", int(size))))
			req.Header.Set("X-Consumer", consumer)
			if resp, err := u.srv.Client().Do(req); err == nil {
				_, _ = io.Copy(io.Discard, resp.Body)
				_ = resp.Body.Close()
			}
		})
	}
	return &wg
}

// bodies are the lengths of consumer's rows and how many of them say whole.
func (u *unreadRig) bodies(consumer string) (lengths []int, whole int) {
	u.store.mu.Lock()
	defer u.store.mu.Unlock()
	for _, r := range u.store.rows {
		if r.req.ConsumerID == u.by[consumer].ConsumerID {
			lengths = append(lengths, len(r.body))
			if r.req.Complete {
				whole++
			}
		}
	}
	return lengths, whole
}

// TestRecordingBodyIsNotCutByAnotherConsumer: bodies at the cap that nobody
// read are whole in their rows whatever other recording consumers hold — one
// byte beside two of them at once, all one consumer may hold, all two may, and
// what arrives after they began —, and their answers do not wait for the
// stalled clients. Without the in-flight budget, or with none left in it, a
// consumer's second body waits for its own first one instead of being cut.
func TestRecordingBodyIsNotCutByAnotherConsumer(t *testing.T) {
	const maxBody = 1 << 20
	for _, tc := range []struct {
		name   string
		spills bool
		full   bool // the in-flight budget has no room
		stall  func(t *testing.T, u *unreadRig)
		n      int
	}{
		{"two_beside_one_byte", false, false, func(t *testing.T, u *unreadRig) { u.stall(t, "a", 1, 2) }, 2},
		{"two_beside_one_byte_spilling", true, false, func(t *testing.T, u *unreadRig) { u.stall(t, "a", 1, 2) }, 2},
		{"two_beside_one_byte_and_a_full_budget", true, true, func(t *testing.T, u *unreadRig) { u.stall(t, "a", 1, 2) }, 2},
		{"two_beside_a_full_consumer", false, false, func(t *testing.T, u *unreadRig) { u.stall(t, "a", 2, maxBody) }, 2},
		{"four_beside_two_full_consumers", true, false, func(t *testing.T, u *unreadRig) {
			u.stall(t, "a", 2, maxBody)
			u.stall(t, "c", 2, maxBody)
		}, 4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			u := newUnreadRig(t, maxBody, tc.spills)
			if tc.full {
				res := u.budget.NewReservation(64 * maxBody)
				if !res.Grow(64*maxBody - 1) {
					t.Fatal("the budget did not take its fill")
				}
				defer res.Release()
			}
			tc.stall(t, u)
			// No row is written before every body has its room or waits for it:
			// they stand beside each other.
			gate := make(chan struct{})
			u.store.set(func(s *recStore) { s.insertGate = gate })
			sent := u.send("b", tc.n, maxBody)
			if !waitFor(10*time.Second, func() bool {
				return u.store.inInsert.Load()+oai.RecordingStats().WaitingStatements == int64(tc.n)
			}) {
				t.Errorf("%d rows being written, %d waiting — want %d", u.store.inInsert.Load(), oai.RecordingStats().WaitingStatements, tc.n)
			}
			start := time.Now()
			close(gate)
			sent.Wait()
			if took := time.Since(start); took > 20*time.Second {
				t.Errorf("the answers took %v: they waited for a stalled client", took)
			}
			lengths, whole := u.bodies("b")
			if len(lengths) != tc.n || whole != tc.n {
				t.Errorf("%d rows, %d whole, bodies %v — want %d, each with the %d bytes sent", len(lengths), whole, lengths, tc.n, maxBody)
			}
		})
	}
	// Two bodies that are under way when another consumer fills its part.
	t.Run("what_begins_later", func(t *testing.T) {
		u := newUnreadRig(t, maxBody, false)
		gate := make(chan struct{})
		u.store.set(func(s *recStore) { s.insertGate = gate })
		var conns []io.Writer
		for range 2 {
			conns = append(conns, stalledRequest(t, u.srv, "/v1/nowhere", "b", maxBody, "b"))
		}
		if !waitFor(10*time.Second, func() bool { return statsOf(u.by["b"].ConsumerID).InFlight == 2 && oai.RecordingHeld() > u.held }) {
			t.Fatal("the bodies did not begin")
		}
		time.Sleep(50 * time.Millisecond) // both past their booking
		u.stall(t, "a", 1, maxBody)
		for _, c := range conns {
			_, _ = io.WriteString(c, strings.Repeat("b", maxBody-1))
		}
		if !waitFor(10*time.Second, func() bool { return u.store.inInsert.Load() == 2 }) {
			t.Error("the bodies did not arrive")
		}
		close(gate)
		if !waitFor(20*time.Second, func() bool { return statsOf(u.by["b"].ConsumerID).InFlight == 0 }) {
			t.Fatal("the bodies did not end")
		}
		if lengths, whole := u.bodies("b"); whole != 2 {
			t.Errorf("bodies %v, %d whole — want both", lengths, whole)
		}
	})
}

// TestRecordingUnreadRoomGoesBack: a body books the size it can have and gives
// back what it did not need as soon as it has arrived, while its row still
// waits: small bodies without a declared length hold up no other body of their
// consumer. A body in the in-flight budget gives all of it back with its row.
func TestRecordingUnreadRoomGoesBack(t *testing.T) {
	const maxBody = 1 << 20
	u := newUnreadRig(t, maxBody, true)
	gate := make(chan struct{})
	u.store.set(func(s *recStore) { s.insertGate = gate })
	var wg sync.WaitGroup
	for range 3 { // two of the full size are all one consumer may hold
		wg.Go(func() {
			req, _ := http.NewRequest(http.MethodPost, u.srv.URL+"/v1/nowhere", io.MultiReader(strings.NewReader("a small one"))) // chunked
			req.Header.Set("X-Consumer", "b")
			if resp, err := u.srv.Client().Do(req); err == nil {
				_ = resp.Body.Close()
			}
		})
	}
	atTheirRows := waitFor(10*time.Second, func() bool { return u.store.inInsert.Load() == 3 })
	if held := oai.RecordingHeld() - u.held; !atTheirRows || held > 3*1024 {
		t.Errorf("%d of 3 rows being written, %d bytes held for %d — want all three at once, and what came", u.store.inInsert.Load(), held, 3*len("a small one"))
	}
	close(gate)
	wg.Wait()
	u.stall(t, "a", 2, maxBody)
	u.stall(t, "c", 1, maxBody)
	gate = make(chan struct{})
	u.store.set(func(s *recStore) { s.insertGate = gate })
	sent := u.send("b", 1, maxBody)
	if !waitFor(10*time.Second, func() bool { return u.budget.InUse() == maxBody && u.store.inInsert.Load() == 1 }) {
		t.Errorf("%d bytes of the in-flight budget in use — want the %d of the body that found no room", u.budget.InUse(), maxBody)
	}
	close(gate)
	sent.Wait()
	if !waitFor(10*time.Second, func() bool { return statsOf(u.by["b"].ConsumerID).InFlight == 0 && u.budget.InUse() == 0 }) {
		t.Errorf("%d bytes of the in-flight budget still in use, counts %+v", u.budget.InUse(), statsOf(u.by["b"].ConsumerID))
	}
	if got := fmt.Sprint(oai.RecordingHeld() - u.held); got != fmt.Sprint(3*maxBody) {
		t.Errorf("%s bytes held — want those of the three stalled bodies", got)
	}
}
