package record

import (
	"sync"
	"time"
)

// The call archive orders a row against a scope purge on one clock, the
// database's (#716 round 3). A purge's as_of is the database's now(); a row
// whose call shows no block is taken by an unfiltered purge, or not written
// after it, when its created_at lies at or before that as_of. ctxd reads an
// attempt's start from its own clock, which may run ahead of or behind the
// database's (another host, several instances): ahead, the rows of the last
// seconds outlive an unfiltered purge; behind, the writer drops calls that
// began after it. So the writer puts a row's start on the database's clock
// before it compares or stores it, from the reading of the database's clock
// that its first statement makes anyway (no round trip of its own, and
// nothing on the call's path).

// clockReading is one reading of both clocks: db, the database's clock as a
// statement read it, and here, this process's clock (with its monotonic
// reading) read after the statement's answer arrived.
type clockReading struct {
	db, here time.Time
}

// dbClockWindow is how long one reading maps every start. The best reading
// of a window maps the next one.
const dbClockWindow = 10 * time.Second

// dbClock maps this process's clock onto the database's.
//
// When this process reads here, the database's clock stands at db or later:
// the answer arrived after the statement read it. For a start t read from
// this process's clock, db + (t − here) is therefore never later than the
// database's clock at t, and earlier by the reading's delay (the time from
// the statement's read to here). A row's start on the database's clock is
// thus never after its call's start, and an unfiltered purge takes every row
// of a call that began before its as_of; a call that began less than that
// delay after the as_of is dropped with them, the safe side. Both hold while
// the two clocks run at one rate and the database's is not stepped back: a
// rate difference moves a start by that difference times the span from the
// start to the reading (the attempt's run and queue time and up to two
// windows; microseconds to milliseconds on hosts that keep time by NTP), and
// a step back of the database's clock moves every cutoff on it, the blocks'
// as well.
//
// Every start this process maps within a window maps with one reading, cur,
// whatever order the writer's slots take the rows in: their created_at keep
// the order and the distances of their starts. Meanwhile the clock keeps the
// best reading of the window (next, the shortest delay); it maps the next
// window, so one slow answer does not pull the starts back by its delay. At
// a window's change the mapping moves by the difference of two readings'
// delays. A best reading older than a window (an idle writer) gives way to
// the reading at hand.
type dbClock struct {
	mu        sync.Mutex
	cur, next clockReading
	since     time.Time // the start of cur's window, on this process's clock
}

// mapsLaterThan reports whether a maps later than b for every start:
// a.db − b.db > a.here − b.here.
func (a clockReading) mapsLaterThan(b clockReading) bool {
	return a.db.Sub(b.db) > a.here.Sub(b.here)
}

// startOf takes rd into the clock and returns t, a start read from this
// process's clock, on the database's clock.
func (c *dbClock) startOf(rd clockReading, t time.Time) time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	switch {
	case c.cur.here.IsZero():
		c.cur, c.next, c.since = rd, rd, rd.here
	case rd.here.Sub(c.since) > dbClockWindow:
		c.cur = c.next
		if rd.here.Sub(c.next.here) > dbClockWindow || rd.mapsLaterThan(c.next) {
			c.cur = rd
		}
		c.next, c.since = rd, rd.here
	case rd.mapsLaterThan(c.next):
		c.next = rd
	}
	return c.cur.db.Add(t.Sub(c.cur.here))
}
