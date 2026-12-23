package events

import (
	"context"
	"log/slog"
	"time"

	"github.com/GottZ/ctx/internal/store"
)

// armPoll is the longest slice an arm waits before it reads its interval again,
// so a hot change applies within one slice, and how long one whose interval is
// off, or whose last run cannot be read, waits before it looks again. A var, not
// a const, so the tests shorten it.
var armPoll = time.Minute

// armTurns is the cadence of a background arm whose interval is long against the
// life of a process: the interval counts from the end of the arm's last run,
// whichever process ran it, not from the start of this one (issue #838). An
// installation deployed more often than the interval never reached such an arm
// before.
//
// The last run stands in context_arm_runs (migration 214). It is bookkeeping: an
// arm whose row cannot be read counts from the start of its process, and one
// whose row cannot be written runs all the same.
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
		seen := last.Turns
		if err != nil {
			seen = noTurn
		}
		if a.take(ctx, seen) {
			return ctx.Err() == nil
		}
		// Another instance took the turn: its run counts now.
	}
	return false
}

// last is the last run of the arm by its row, its journal and this process, the
// youngest of them; false = it never ran.
func (a *armTurns) last(ctx context.Context) (store.ArmRun, bool, error) {
	r, err := store.LastArmRun(ctx, a.s.pool, a.arm)
	if err != nil {
		return r, false, err
	}
	ran := r.Turns > 0
	younger := func(age time.Duration) {
		if !ran || age < r.Age {
			r.Age, ran = age, true
		}
	}
	if a.journal != nil {
		age, ok, err := a.journal(ctx)
		if err != nil {
			return r, false, err
		}
		if ok && (age >= 0 || !ran) {
			younger(age)
		}
	}
	if r.Age < 0 { // the database's clock was set back: the record says nothing
		r.Age = time.Since(a.own())
	}
	if !a.ended.IsZero() {
		younger(time.Since(a.ended)) // a row that cannot be written must not make the arm due at once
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

// noTurn is the count of an arm whose row says nothing: a run without a turn.
const noTurn = -1

// take takes the turn after the seen ones (noTurn: none) and reports whether the
// arm is to run: not when another instance took it.
func (a *armTurns) take(ctx context.Context, seen int64) bool {
	a.turn = 0
	if seen != noTurn {
		taken, err := store.TakeArmTurn(ctx, a.s.pool, a.arm, seen)
		switch {
		case err != nil:
			slog.Warn("scheduler: the turn of an arm cannot be written, it runs without", "arm", a.arm, "error", err)
		case !taken:
			return false
		default:
			a.turn = seen + 1
		}
	}
	if a.turn > 0 {
		a.round = uint64(seen)
	} else {
		a.round++
	}
	return true
}

// begin takes a turn whether the arm is due or not.
func (a *armTurns) begin(ctx context.Context) {
	last, err := store.LastArmRun(ctx, a.s.pool, a.arm)
	if err != nil || !a.take(ctx, last.Turns) {
		a.take(ctx, noTurn)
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
