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
// A mark is taken back (the row is in the chains again) when
//
//   - its hold has run out (LoopHold after the last proof),
//   - the row answered a call with 2xx without naming this instance (Clear;
//     an answer that names it is the proof, not a take-back),
//   - the row's fingerprint changed — its origin or its provider class,
//     whatever the reload that changed it: a corrected URL is in at once
//     (Holds compares the fingerprint the mark was taken under),
//   - the process restarts (the marks live in memory only).
//
// Reads are lock-free (one atomic load of a copy-on-write map): Holds runs
// for every row of every chain. Writes are rare — a proof, or a success of a
// marked row — and take a mutex, copy the map and drop expired marks.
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

// Clear takes row's mark back (a successful answer of the row). Free when
// the row carries no mark: one atomic load.
func (l *Loops) Clear(row string) {
	if m := l.cur.Load(); m == nil {
		return
	} else if _, ok := (*m)[row]; !ok {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	next := l.liveCopyLocked(time.Now())
	delete(next, row)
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
