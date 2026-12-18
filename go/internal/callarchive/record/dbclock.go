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

// dbClockWindow bounds how long one reading maps starts. Within it the
// reading that maps latest is kept; then the next reading replaces it, so a
// drift of the two clocks moves a start by at most the window times their
// rate difference (microseconds on hosts that keep time by NTP).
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
// delay after the as_of is dropped with them, the safe side.
//
// Of the readings within dbClockWindow the one that maps latest (the
// shortest delay) is kept: the rows of one process keep the order of their
// starts, and one slow answer does not pull a row's start back by its delay.
type dbClock struct {
	mu   sync.Mutex
	best clockReading
}

// startOf takes rd into the clock and returns t, a start read from this
// process's clock, on the database's clock.
func (c *dbClock) startOf(rd clockReading, t time.Time) time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	b := c.best
	// rd maps later than b for every t when db − b.db > here − b.here.
	if b.here.IsZero() || rd.here.Sub(b.here) > dbClockWindow || rd.db.Sub(b.db) > rd.here.Sub(b.here) {
		c.best = rd
	}
	return c.best.db.Add(t.Sub(c.best.here))
}
