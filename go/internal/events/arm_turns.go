package events

import (
	"context"
	"log/slog"
	"math"
	"time"

	"github.com/GottZ/ctx/internal/store"
)

// armPoll is the longest slice an arm waits before it reads its interval again,
// so a hot change applies within one slice, and how long one whose interval is
// off, or whose last run cannot be read, waits before it looks again. A var, not
// a const, so the tests shorten it.
var armPoll = time.Minute

// longAgo is the age of a last run whose time is not known: due whatever the
// interval is.
const longAgo = time.Duration(math.MaxInt64)

// armTurns is the cadence of a background arm whose interval is long against the
// life of a process: the interval counts from the end of the arm's last run,
// whichever process ran it, not from the start of this one (issue #838). An
// installation deployed more often than the interval never reached such an arm
// before.
//
// The last run stands in context_arm_runs (migration 214). It is bookkeeping: an
// arm whose row cannot be read counts from the start of its process, and one
// whose row cannot be written runs all the same. A row that lies in the future,
// after the database's clock was set back, does not say when the last run was:
// the arm is due, and its run writes the row anew.
//
//	for turns.next(ctx) {
//		// one run
//		turns.done(ctx)
//	}
//
// A run that ends with its process counts from its beginning. It is not repeated
// at the next start: a run that takes the process down with it would do so at
// every one.
type armTurns struct {
	s        *Scheduler
	arm      string               // the key of its row
	interval func() time.Duration // read at every look; <= 0 = the arm is off
	// firstDelay is how long after the start of the process an arm that never
	// ran waits for its first run, or the interval if that is shorter.
	firstDelay time.Duration
	// journal is another record of the arm's runs, nil if there is none: how
	// long ago the last one was, false when it has none. The younger one counts.
	journal func(context.Context) (time.Duration, bool, error)
	// yield waits, before a turn is taken, for what the run stands behind.
	yield func(context.Context)
	kick  <-chan struct{} // a run ahead of the interval; nil = never

	began time.Time // the start of this process's arm
	ended time.Time // the end of its last run here, zero before it
	turn  int64     // the turn under way, 0 when no row says so
	round uint64    // the position of the round over the tenants
}

// next waits until the arm is due and takes its turn. It reports false when ctx
// has ended.
func (a *armTurns) next(ctx context.Context) bool {
	for ctx.Err() == nil {
		iv := a.interval()
		if iv <= 0 {
			if !sleepUnlessDone(ctx, armPoll) {
				return false
			}
			continue
		}
		last, ran, err := a.last(ctx)
		if ctx.Err() != nil {
			return false
		}
		from := a.own()        // what the interval counts from
		var most time.Duration // the longest wait after it, 0 = the interval
		var due bool
		switch {
		case err != nil:
			slog.Warn("scheduler: the last run of an arm cannot be read, its interval counts from this process's last run or start",
				"arm", a.arm, "error", err)
			due = time.Since(from) >= iv
			most = time.Since(from) + armPoll // then it is read again
		case ran:
			from = time.Now().Add(-last.Age)
			due = last.Age >= iv
		default:
			due = time.Since(from) >= min(a.firstDelay, iv)
			most = a.firstDelay
		}
		kicked := false
		if !due {
			var ok bool
			if kicked, ok = waitHotInterval(ctx, from, a.interval, armPoll, most, a.kick); !ok {
				return false
			}
			if !kicked {
				continue
			}
			slog.Info("scheduler: " + a.arm + " kicked manually")
		}
		if a.yield != nil {
			a.yield(ctx)
			if ctx.Err() != nil {
				return false
			}
		}
		if kicked {
			a.begin(ctx)
			return ctx.Err() == nil
		}
		if err != nil {
			a.runWithoutTurn()
			return true
		}
		if a.take(ctx, last) {
			return ctx.Err() == nil
		}
		// Another instance took the turn, or its run has ended since: that run
		// counts now.
	}
	return false
}

// last is the last run of the arm by its row, its journal and this process, the
// youngest of them; false = it never ran. A record in the future says that the
// arm ran and not when: it counts for nothing beside another record, and alone
// it makes the arm due. To count from the start of the process instead would
// keep an arm from its turn until the clock comes to that record, wherever the
// starts are closer together than its interval is long.
func (a *armTurns) last(ctx context.Context) (store.ArmRun, bool, error) {
	r, err := store.LastArmRun(ctx, a.s.pool, a.arm)
	if err != nil {
		return r, false, err
	}
	ran := r.Turns > 0
	var ahead time.Duration // how far in the future a record lies that would count
	unknown := func(age time.Duration) { r.Age, ran, ahead = longAgo, true, -age }
	younger := func(age time.Duration) {
		if !ran || age < r.Age {
			r.Age, ran = age, true
		}
	}
	if r.Age < 0 {
		unknown(r.Age)
	}
	if a.journal != nil {
		age, ok, err := a.journal(ctx)
		switch {
		case err != nil:
			return r, false, err
		case ok && age >= 0:
			younger(age)
		case ok && !ran:
			unknown(age)
		}
	}
	if !a.ended.IsZero() {
		younger(time.Since(a.ended)) // a row that cannot be written must not make the arm due at once
	}
	if ahead > 0 {
		slog.Warn("scheduler: the record of an arm's last run lies in the future, it does not count",
			"arm", a.arm, "ahead", ahead, "due_at_once", r.Age == longAgo)
	}
	return r, ran, nil
}

// own is what the interval counts from by this process alone.
func (a *armTurns) own() time.Time {
	if a.ended.IsZero() {
		return a.began
	}
	return a.ended
}

// take takes the turn after the seen run and reports whether the arm is to run:
// not when another instance moved the row.
func (a *armTurns) take(ctx context.Context, seen store.ArmRun) bool {
	taken, err := store.TakeArmTurn(ctx, a.s.pool, a.arm, seen)
	switch {
	case err != nil:
		slog.Warn("scheduler: the turn of an arm cannot be written, it runs without", "arm", a.arm, "error", err)
		a.runWithoutTurn()
	case !taken:
		return false
	default:
		a.turn, a.round = seen.Turns+1, uint64(seen.Turns)
	}
	return true
}

// runWithoutTurn is a run the row knows nothing of.
func (a *armTurns) runWithoutTurn() {
	a.turn = 0
	a.round++
}

// begin takes a turn whether the arm is due or not.
func (a *armTurns) begin(ctx context.Context) {
	last, err := store.LastArmRun(ctx, a.s.pool, a.arm)
	if err != nil || !a.take(ctx, last) {
		a.runWithoutTurn()
	}
}

// done ends the turn: the interval counts from here.
func (a *armTurns) done(ctx context.Context) {
	a.ended = time.Now()
	if a.turn == 0 || ctx.Err() != nil {
		return
	}
	if err := store.EndArmTurn(ctx, a.s.pool, a.arm, a.turn); err != nil && ctx.Err() == nil {
		slog.Warn("scheduler: the end of an arm's run is not noted, its interval counts from the beginning of the run", "arm", a.arm, "error", err)
	}
}

// waitHotInterval waits until interval() has passed since start, re-reading
// interval() at least every slice, so a hot change applies within one slice.
// maxWait (> 0) bounds the total wait, and wake (nil = never) ends it: woken. A
// non-positive interval ends the wait at once. ok is false when ctx ended.
func waitHotInterval(ctx context.Context, start time.Time, interval func() time.Duration, slice, maxWait time.Duration, wake <-chan struct{}) (woken, ok bool) {
	for {
		iv := interval()
		if iv <= 0 {
			return false, true
		}
		if maxWait > 0 && iv > maxWait {
			iv = maxWait
		}
		left := time.Until(start.Add(iv))
		if left <= 0 {
			return false, true
		}
		select {
		case <-ctx.Done():
			return false, false
		case <-wake:
			return true, true
		case <-time.After(min(left, slice)):
		}
	}
}
