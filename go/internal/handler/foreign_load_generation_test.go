package handler

// The history generation of a probed target (#732, points 10 and 11): a
// round and a due read of ctx's calls write only into the state they were
// taken from. A kind change is a fresh state and starts a new generation; a
// round or a read of the old one that ends after the change writes nothing.
// The races are forced with hold points in the engine's GET and in the read,
// never with sleeps: each test is red without the generation check whatever
// the scheduling.

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/backends"
)

// holdGET runs start (which must make the engine's next GET) and returns
// once that GET is in flight; the GET waits until release is called.
func (r *kindRig) holdGET(start func()) (release func()) {
	r.t.Helper()
	hold, entered := make(chan struct{}), make(chan struct{})
	r.eng.mu.Lock()
	r.eng.hold, r.eng.entered = hold, entered
	r.eng.mu.Unlock()
	start()
	<-entered
	return func() { close(hold) }
}

// A round in flight across a tick that keeps the history — nothing changed,
// a row joined the origin, a row left it — still writes: its sample stands
// for the hour boundary, and the hour is compared.
func TestForeignLoadRoundOfTheCurrentHistoryWrites(t *testing.T) {
	for _, c := range []struct {
		name          string
		start, during []string // the rows of the round; those of the tick while its GET is held
	}{
		{"a tick that changes nothing", []string{"engine-a"}, []string{"engine-a"}},
		{"a row that joins", []string{"engine-a"}, []string{"engine-a", "engine-b"}},
		{"a row that leaves", []string{"engine-a", "engine-b"}, []string{"engine-a"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newKindRig(t)
			rows := func(names []string) (out []backends.Backend) {
				for _, n := range names {
					out = append(out, r.row(n, "q4_batch"))
				}
				return out
			}
			r.calls = 100
			r.round("10:00:03", rows(c.start), true, 1000)
			r.at("11:00:01")
			r.eng.set(true, 1100)
			release := r.holdGET(func() { r.kick(rows(c.start)) })
			after := rows(c.during)
			r.kick(after)
			release()
			r.settle()
			r.round("11:30:00", after, true, 1150)
			r.round("12:00:02", after, true, 1200)
			if got := r.round("12:00:10", after, true, 1200); kindHourly(got) != "11:00 engine=100 ctx=100 suspected=false" {
				t.Fatalf("hour 11: %s, want 11:00 engine=100 ctx=100 (the round's sample stands for the boundary)", kindHourly(got))
			}
		})
	}
}

// A round of kind A in flight across A → B → A ends in a fresh state of the
// same kind: it is not that state's history either.
func TestForeignLoadRoundAcrossTwoKindChangesWritesNothing(t *testing.T) {
	r := newKindRig(t)
	sg := []backends.Backend{r.row("engine-chat", "sglang")}
	q4 := []backends.Backend{r.row("engine-chat", "q4_batch")}
	r.calls = 5

	r.round("10:00:03", sg, false, 100)
	r.at("11:00:01")
	r.eng.set(false, 150)
	release := r.holdGET(func() { r.kick(sg) })
	r.kick(q4) // the marker changes …
	r.kick(sg) // … and back: a fresh sglang state
	release()
	r.settle()
	// Another sglang engine stands behind the origin now; its counter
	// starts the fresh state's history.
	r.round("11:00:03", sg, false, 10000)
	r.round("12:00:02", sg, false, 10005)
	if got := r.round("12:00:10", sg, false, 10005); kindHourly(got) != "11:00 engine=5 ctx=5 suspected=false" {
		t.Fatalf("hour 11 of the fresh state: %s, want 11:00 engine=5 ctx=5 (the late round wrote nothing)", kindHourly(got))
	}
}

// A due read that fails after the state was replaced (a kind change) does not
// mark the state: the state's own first failure logs the entering WARN, its
// recovery the INFO.
func TestForeignLoadReadFromAnOldGenerationMarksNothing(t *testing.T) {
	r := newKindRig(t)
	r.calls = 5
	var hold, entered chan struct{}
	fail := false
	inner := r.d.hourlyCalls
	r.d.hourlyCalls = func(ctx context.Context, hour time.Time) (map[string]int64, error) {
		r.mu.Lock()
		h, e, f := hold, entered, fail
		hold, entered = nil, nil
		r.mu.Unlock()
		if h != nil {
			close(e)
			<-h
		}
		if f {
			return nil, errors.New("log unavailable")
		}
		return inner(ctx, hour)
	}
	before := []backends.Backend{r.row("engine-chat", "sglang")}
	after := []backends.Backend{r.row("engine-chat", "q4_batch")}
	r.round("10:00:03", before, false, 100)
	r.round("11:00:02", before, false, 200) // hour 10 pending
	// 11:00:10: the read of hour 10 is due; it hangs, then fails.
	r.mu.Lock()
	hold, entered, fail = make(chan struct{}), make(chan struct{}), true
	readHold, readEntered := hold, entered
	r.mu.Unlock()
	r.at("11:00:10")
	r.eng.set(false, 200)
	r.kick(before)
	<-readEntered
	r.kick(after) // the history starts over while the read runs
	close(readHold)
	r.settle()
	if n := r.logs.count("WARN status: foreign load hourly read failed"); n != 0 {
		t.Fatalf("%d read-failure WARNs after a read of the old generation, want 0", n)
	}
	// The state's own hours: the first failure WARNs, the recovery logs.
	r.round("12:00:02", after, true, 1000)
	r.round("13:00:02", after, true, 1005)
	r.round("13:00:10", after, true, 1005)
	if n := r.logs.count("WARN status: foreign load hourly read failed"); n != 1 {
		t.Fatalf("%d read-failure WARNs after the state's own failed read, want 1", n)
	}
	r.mu.Lock()
	fail = false
	r.mu.Unlock()
	got := r.round("13:00:15", after, true, 1005)
	if n := r.logs.count("INFO status: foreign load hourly read recovered"); n != 1 || kindHourly(got) != "12:00 engine=5 ctx=5 suspected=false" {
		t.Fatalf("after the recovery: %d INFO lines, hour %s — want 1 and 12:00 engine=5 ctx=5", n, kindHourly(got))
	}
}
