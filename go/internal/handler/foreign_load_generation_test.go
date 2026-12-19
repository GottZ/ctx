package handler

// The history generation of a probed target (#732, points 10 and 11): a
// round and a due rollup read write only into the state they were taken
// from. A kind change (a fresh state) and a row that leaves the origin (the
// hour boundary and a pending hour dropped) start a new generation; a round
// or a read of the old one that ends after the change writes nothing. The
// races are forced with hold points in the engine's GET and in the rollup
// read, never with sleeps: each test is red without the generation check
// whatever the scheduling.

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

// A round that sampled the counter before a row left the origin ends after
// the sync dropped the hour boundary: its sample must not become the
// boundary again. The row's calls between the sample and its leaving are in
// the engine's delta but no longer in the rollup keys.
func TestForeignLoadRoundFromBeforeARowLeftWritesNothing(t *testing.T) {
	r := newKindRig(t)
	two := []backends.Backend{r.row("engine-a", "q4_batch"), r.row("engine-b", "q4_batch")}
	one := two[:1]
	r.rollup["engine-a"] = 50 // engine-a's calls of hour 11; engine-b's left with its row

	r.round("10:00:03", two, true, 1000)
	// 11:00:01: a round over both rows samples 1100 and hangs in its GET.
	r.at("11:00:01")
	r.eng.set(true, 1100)
	release := r.holdGET(func() { r.kick(two) })
	// engine-b leaves the origin meanwhile: the tick syncs the target (the
	// hour boundary goes) and starts no round (one in flight).
	r.kick(one)
	release()
	r.settle()
	r.round("11:30:00", one, true, 1150)
	r.round("12:00:02", one, true, 1200) // 50 of engine-b before it left, 50 of engine-a
	got := r.round("12:00:10", one, true, 1200)
	if got.Hourly != nil || got.SuspectedHourly || r.readHours() != "" {
		t.Fatalf("hour 11 after a late round of the old rows: %s, reads %q — want no comparison (the late sample stood for the boundary)",
			kindHourly(got), r.readHours())
	}
	if n := r.logs.count("WARN status: foreign load hourly mismatch"); n != 0 {
		t.Fatalf("%d hourly mismatch WARNs, want 0", n)
	}
}

// A round in flight across a tick that keeps the history — nothing changed,
// a row joined the origin — and the round of the tick that drops it (its
// sample is taken after the row left) still write: their sample stands for
// the hour boundary, and the hour is compared.
func TestForeignLoadRoundOfTheCurrentHistoryWrites(t *testing.T) {
	cases := []struct {
		name          string
		start, during func(r *kindRig) []backends.Backend // the round's rows; the tick while its GET is held (nil: none)
		rollup        map[string]int64
		want          string
	}{
		{"a tick that changes nothing",
			func(r *kindRig) []backends.Backend { return []backends.Backend{r.row("engine-a", "q4_batch")} },
			func(r *kindRig) []backends.Backend { return []backends.Backend{r.row("engine-a", "q4_batch")} },
			map[string]int64{"engine-a": 100}, "11:00 engine=100 ctx=100 suspected=false"},
		{"a row that joins",
			func(r *kindRig) []backends.Backend { return []backends.Backend{r.row("engine-a", "q4_batch")} },
			func(r *kindRig) []backends.Backend {
				return []backends.Backend{r.row("engine-a", "q4_batch"), r.row("engine-b", "q4_batch")}
			},
			map[string]int64{"engine-a": 50, "engine-b": 50}, "11:00 engine=100 ctx=100 suspected=false"},
		{"the tick that drops the history",
			func(r *kindRig) []backends.Backend { return []backends.Backend{r.row("engine-a", "q4_batch")} },
			nil,
			map[string]int64{"engine-a": 100}, "11:00 engine=100 ctx=100 suspected=false"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := newKindRig(t)
			for k, v := range c.rollup {
				r.rollup[k] = v
			}
			rows := c.start(r)
			if c.during == nil {
				// Two rows before: the tick at 11:00:01 drops engine-old and
				// samples in its own round.
				r.round("10:00:03", append(rows, r.row("engine-old", "q4_batch")), true, 1000)
			} else {
				r.round("10:00:03", rows, true, 1000)
			}
			r.at("11:00:01")
			r.eng.set(true, 1100)
			if c.during == nil {
				r.kick(rows)
				r.settle()
			} else {
				release := r.holdGET(func() { r.kick(rows) })
				rows = c.during(r)
				r.kick(rows)
				release()
				r.settle()
			}
			r.round("11:30:00", rows, true, 1150)
			r.round("12:00:02", rows, true, 1200)
			if got := r.round("12:00:10", rows, true, 1200); kindHourly(got) != c.want {
				t.Fatalf("hour 11: %s, want %s (the round's sample stands for the boundary)", kindHourly(got), c.want)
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
	r.rollup["engine-chat"] = 5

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

// A due rollup read that fails after the state was replaced (a kind change)
// or its history dropped (a row left) does not mark the state: the state's
// own first failure logs the entering WARN, its recovery the INFO.
func TestForeignLoadReadFromAnOldGenerationMarksNothing(t *testing.T) {
	cases := []struct {
		name         string
		before, swap func(r *kindRig) []backends.Backend
		q4           bool
	}{
		{"a kind change",
			func(r *kindRig) []backends.Backend { return []backends.Backend{r.row("engine-chat", "sglang")} },
			func(r *kindRig) []backends.Backend { return []backends.Backend{r.row("engine-chat", "q4_batch")} }, true},
		{"a row leaving the origin",
			func(r *kindRig) []backends.Backend {
				return []backends.Backend{r.row("engine-chat", "sglang"), r.row("engine-old", "sglang")}
			},
			func(r *kindRig) []backends.Backend { return []backends.Backend{r.row("engine-chat", "sglang")} }, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := newKindRig(t)
			r.rollup["engine-chat"] = 5
			var hold, entered chan struct{}
			fail := false
			inner := r.d.hourlySum
			r.d.hourlySum = func(ctx context.Context, hour time.Time, keys []string) (int64, error) {
				r.mu.Lock()
				h, e, f := hold, entered, fail
				hold, entered = nil, nil
				r.mu.Unlock()
				if h != nil {
					close(e)
					<-h
				}
				if f {
					return 0, errors.New("rollup unavailable")
				}
				return inner(ctx, hour, keys)
			}
			before, after := c.before(r), c.swap(r)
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
			if n := r.logs.count("WARN status: foreign load hourly rollup read failed"); n != 0 {
				t.Fatalf("%d read-failure WARNs after a read of the old generation, want 0", n)
			}
			// The state's own hours: the first failure WARNs, the recovery logs.
			r.round("12:00:02", after, c.q4, 1000)
			r.round("13:00:02", after, c.q4, 1005)
			r.round("13:00:10", after, c.q4, 1005)
			if n := r.logs.count("WARN status: foreign load hourly rollup read failed"); n != 1 {
				t.Fatalf("%d read-failure WARNs after the state's own failed read, want 1", n)
			}
			r.mu.Lock()
			fail = false
			r.mu.Unlock()
			got := r.round("13:00:15", after, c.q4, 1005)
			if n := r.logs.count("INFO status: foreign load hourly rollup read recovered"); n != 1 || kindHourly(got) != "12:00 engine=5 ctx=5 suspected=false" {
				t.Fatalf("after the recovery: %d INFO lines, hour %s — want 1 and 12:00 engine=5 ctx=5", n, kindHourly(got))
			}
		})
	}
}
