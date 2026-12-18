package failover

import (
	"sync"
	"sync/atomic"
	"time"
)

// LoopHold is how long a row stays out of the chains after it proved to lead
// back to this instance (Loops.Mark): ten minutes, the back-off cap of the
// pool's failure cooldowns — no knob of its own. After it the row is tried
// again; a row that still leads back proves it with one more refused round
// trip on the other side (an authentication and a 508, no model call) and
// is out for the next ten minutes.
const LoopHold = 10 * time.Minute

// Loops remembers the rows that proved to lead back to this instance
// (design/04 §4.5 "Self-Loop", wave F-W11): a 508 that echoes one of this
// instance's own hop tokens, or an answer that names this instance's own id
// in Ctx-Instance. Only the server that answers on a row can produce either
// proof for it: a proof is read only from an answer, for the row that answer
// came on, and no answer header of a later hop reaches this instance (the
// walkers and the model API pass on none). A hop token is no secret of one
// hop — the Ctx-Hop chain travels on to every later hop, and every token
// this instance ever minted stays its own — so a server further down a path
// may hold one; it can still put it into its own answer only. A foreign
// server can take its own row out of the chains, never another one.
//
// A mark is taken under the fingerprint of the row's configuration the
// proving call was made with (its origin and its provider class), and only
// that configuration can take it back. It is taken back (the row is in the
// chains again) when
//
//   - its hold has run out (LoopHold after the last proof),
//   - the row answered a call made under the mark's fingerprint with 2xx
//     without naming this instance (Clear; an answer that names it is the
//     proof, not a take-back) — the late success of a call made before a
//     change of the row takes back nothing,
//   - the row's fingerprint changed — its origin or its provider class: the
//     configuration change drops the mark (Retain), so a corrected URL is in
//     at once, and a row that moves away and back within the hold comes back
//     without its old mark (Holds still compares the fingerprint, for a
//     snapshot no Retain saw),
//   - the process restarts (the marks live in memory only).
//
// Reads are lock-free (one atomic load of a copy-on-write map): Holds runs
// for every row of every chain. Writes are rare — a proof, a success of a
// marked row, a configuration change while a mark runs — and take a mutex,
// copy the map and drop expired marks.
type Loops struct {
	mu  sync.Mutex
	cur atomic.Pointer[map[string]loopMark]
}

type loopMark struct {
	fingerprint string
	until       time.Time
}

// Mark records that row (under fingerprint) proved at now to lead back to
// this instance: out until now + LoopHold. An empty row id is ignored.
func (l *Loops) Mark(row, fingerprint string, now time.Time) {
	if row == "" {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	next := l.liveCopyLocked(now)
	next[row] = loopMark{fingerprint: fingerprint, until: now.Add(LoopHold)}
	l.cur.Store(&next)
}

// Clear takes row's mark back (a successful answer of the row) when the
// mark was taken under fingerprint — the configuration the serving call was
// made with; a mark of another configuration stays. Free when the row
// carries no mark: one atomic load.
func (l *Loops) Clear(row, fingerprint string) {
	if m := l.cur.Load(); m == nil {
		return
	} else if e, ok := (*m)[row]; !ok || e.fingerprint != fingerprint {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	next := l.liveCopyLocked(time.Now())
	if e, ok := next[row]; ok && e.fingerprint == fingerprint {
		delete(next, row)
	}
	l.cur.Store(&next)
}

// Retain drops the mark of every row whose configuration changed: current
// names the fingerprint each row has now (ok false: the row is gone), and a
// mark survives only under the fingerprint it was taken under. The caller
// runs it at every change of the rows (the backend pool after each reload),
// so a row that moves away and back within the hold is not excluded again
// without a new proof. Free when no mark is stored: one atomic load.
func (l *Loops) Retain(current func(row string) (fingerprint string, ok bool)) {
	if m := l.cur.Load(); m == nil || len(*m) == 0 {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	next := l.liveCopyLocked(time.Now())
	for row, e := range next {
		if fp, ok := current(row); !ok || fp != e.fingerprint {
			delete(next, row)
		}
	}
	l.cur.Store(&next)
}

// Holds reports whether row, under fingerprint, is out at now, and for how
// much longer.
func (l *Loops) Holds(row, fingerprint string, now time.Time) (time.Duration, bool) {
	m := l.cur.Load()
	if m == nil {
		return 0, false
	}
	e, ok := (*m)[row]
	if !ok || e.fingerprint != fingerprint || !now.Before(e.until) {
		return 0, false
	}
	return e.until.Sub(now), true
}

// liveCopyLocked is a copy of the marks still running at now.
func (l *Loops) liveCopyLocked(now time.Time) map[string]loopMark {
	next := map[string]loopMark{}
	if m := l.cur.Load(); m != nil {
		for k, v := range *m {
			if now.Before(v.until) {
				next[k] = v
			}
		}
	}
	return next
}

// Marked reports whether row carries a mark at all (running or not, any
// fingerprint) — the lock-free pre-check before the fingerprint is built.
func (l *Loops) Marked(row string) bool {
	m := l.cur.Load()
	if m == nil {
		return false
	}
	_, ok := (*m)[row]
	return ok
}
