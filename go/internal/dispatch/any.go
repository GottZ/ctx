package dispatch

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"
)

// Several targets for one request (equal-priority balance): the backend
// chain hands the dispatcher the rows that may serve a request alike — same
// priority, same model, same scope, the pool decides which — and the
// dispatcher chooses the target, because only it knows the free units, the
// queues and how long the leases there take. The choice and the admission
// share one mutex section: concurrent callers never see the same free unit,
// so they cannot all run onto one target (no herd).
//
// The choice (chooseLocked):
//  1. A candidate with a unit free now (the predicate of Acquire's
//     immediate half, without its side effects): of the lowest stage that
//     has one, the candidate with the lowest relative load (held + weight) /
//     slots — on a target without slots (pass-through) the count of its
//     running leases. A tie goes to the target chosen least recently by
//     any choice of this dispatcher (ahead): the recency is the target's,
//     not the group's, so ties spread the calls over the targets — with
//     overlapping groups a group can pass over an idle member that other
//     groups chose more recently.
//  2. Otherwise the request waits where it is expected to wait least: among
//     the candidates that could admit it and whose queue has room for it
//     (queueableLocked, evaluated once per choice under one read of the
//     queue caps), of the lowest stage, the lowest (held + queued + weight)
//     / slots, times the mean lease duration of the class there when every
//     one of those candidates has one. An in-house waiter (interactive,
//     background) is admitted by whichever of its targets frees a unit
//     first (seatFreedLocked, foreignPickLocked) — in its class's rank
//     there, and a background waiter aged past background_aging_after
//     through the aging escape there as well; an external waiter keeps the
//     one target its wait budget was computed for.
//
// Several rows on one target are one target: in each step the row of the
// lowest stage among the rows that pass that step's filter stands for it
// (the first of them on a tie), the slots are the target's anyway
// (distinctTargets) — a row whose weight the target cannot take does not
// hide another row of the same target that it can.

// Candidate is one target of a request that more than one target may serve
// (the equal-priority rows of a backend chain): the request for that target
// and its stage. A lower stage is asked first — the pool puts the home
// target of a prompt-cache affinity on the lowest stage (a row that sits out
// after a failure is no candidate at all, backends.Balanced); within a stage
// the dispatcher chooses.
type Candidate struct {
	Request Request
	Stage   int
}

// ErrNoCandidate refuses an acquire among candidates without a candidate,
// or with candidates that are not one request (class, role, continuation,
// stream and wait budget must agree; a continuation has exactly one target)
// — a code bug, never a wait.
var ErrNoCandidate = errors.New("dispatch: acquire among candidates without one request")

// AnyAdmitter is the OPTIONAL door that chooses among several targets
// (blocking). Kept apart from Admitter like TryAdmitter, so the many fake
// admitters need not implement it; AcquireAmong falls back to Acquire on
// the first candidate for an admitter without it.
type AnyAdmitter interface {
	AcquireAny(ctx context.Context, cands []Candidate) (int, *Lease, context.Context, error)
}

// AnyTryAdmitter is the OPTIONAL non-blocking door that chooses among
// several targets; TryAcquireAmong falls back to TryAcquire on the first
// candidate for an admitter without it.
type AnyTryAdmitter interface {
	TryAcquireAny(ctx context.Context, cands []Candidate) (int, *Lease, context.Context, error)
}

// The dispatcher offers both doors.
var (
	_ AnyAdmitter    = (*Dispatcher)(nil)
	_ AnyTryAdmitter = (*Dispatcher)(nil)
)

// AcquireAny is Acquire over several candidates: it admits the request on
// the target chooseLocked picks, or waits — an in-house request on every
// candidate at once, admitted by the first that frees a unit. The returned
// index names the admitting candidate; on an error the candidate the
// refusal concerns (0 for a refusal at the door, -1 for ErrNoCandidate).
// Everything Acquire guarantees holds per admission: class order, the
// herald term, the caps (a waiter counts once, in the queue it waits in),
// preemption (only a request that has to wait opens one, on the target it
// waits on), the reap reference of the admitting candidate.
func (d *Dispatcher) AcquireAny(ctx context.Context, cands []Candidate) (int, *Lease, context.Context, error) {
	if err := oneRequest(cands); err != nil {
		return -1, nil, nil, err
	}
	return d.acquire(ctx, cands)
}

// TryAcquireAny is TryAcquire over several candidates: the admission of
// the candidate chooseLocked picks when one has a unit free now, else
// ErrWouldBlock at once (an external one with the Retry-After of its own
// position on the target it would have waited on) — no waiter, no wait
// slot, no preempt.
func (d *Dispatcher) TryAcquireAny(ctx context.Context, cands []Candidate) (int, *Lease, context.Context, error) {
	if err := oneRequest(cands); err != nil {
		return -1, nil, nil, err
	}
	return d.tryAcquire(ctx, cands, 0)
}

// AcquireAmong is AcquireAny through any Admitter: the dispatcher's door
// when adm offers it, else Acquire on the first candidate (index 0) — what a
// fake admitter, or a wrapper without the door, did before.
func AcquireAmong(ctx context.Context, adm Admitter, cands []Candidate) (int, *Lease, context.Context, error) {
	if len(cands) == 0 {
		return -1, nil, nil, ErrNoCandidate
	}
	if a, ok := adm.(AnyAdmitter); ok && len(cands) > 1 {
		return a.AcquireAny(ctx, cands)
	}
	l, runCtx, err := adm.Acquire(ctx, cands[0].Request)
	return 0, l, runCtx, err
}

// TryAcquireAmong is TryAcquireAny through any TryAdmitter: the door when
// adm offers it, else TryAcquire on the first candidate (index 0).
func TryAcquireAmong(ctx context.Context, adm TryAdmitter, cands []Candidate) (int, *Lease, context.Context, error) {
	if len(cands) == 0 {
		return -1, nil, nil, ErrNoCandidate
	}
	if a, ok := adm.(AnyTryAdmitter); ok && len(cands) > 1 {
		return a.TryAcquireAny(ctx, cands)
	}
	l, runCtx, err := adm.TryAcquire(ctx, cands[0].Request)
	return 0, l, runCtx, err
}

// oneRequest checks that the candidates are one request on several targets.
func oneRequest(cands []Candidate) error {
	if len(cands) == 0 {
		return ErrNoCandidate
	}
	r0 := cands[0].Request
	if r0.Continuation && len(cands) > 1 {
		return fmt.Errorf("%w: a continuation has the one target of its attempt", ErrNoCandidate)
	}
	for i := 1; i < len(cands); i++ {
		r := cands[i].Request
		if r.Class != r0.Class || r.Role != r0.Role || r.Continuation != r0.Continuation ||
			r.Stream != r0.Stream || r.MaxWait != r0.MaxWait || !r.ServeBy.Equal(r0.ServeBy) {
			return fmt.Errorf("%w: candidate %d differs from the first in class, role, continuation, stream or wait budget", ErrNoCandidate, i)
		}
	}
	return nil
}

// altSeat is one other target an in-house waiter of several candidates may
// be admitted on: the target, the candidate's index and its request's reap
// reference and admission-anchored deadline (a row's timeout is its own).
type altSeat struct {
	st         *targetState
	idx        int
	reapRef    time.Time
	deadlineIn time.Duration
}

// choice is the outcome of chooseLocked: the chosen candidate and, per
// candidate, its target and its waiter (the alternatives of a waiter are
// built from them), and one candidate per distinct target (distinctTargets
// over every candidate: the seats of a waiter's other targets).
type choice struct {
	idx      int
	sts      []*targetState
	ws       []*waiter
	distinct []int
}

// newWaiterFor is the waiter of request r of candidate idx — every field
// Acquire sets except the run context, its cancel and the admission channel,
// which the door adds for the chosen one.
func newWaiterFor(ctx context.Context, r Request, idx int, class Class, p Principal, now time.Time) *waiter {
	return &waiter{
		class:      class,
		principal:  p,
		role:       r.Role,
		enqueued:   now,
		reapRef:    reapReference(r.Deadline, ctx),
		deadlineIn: r.DeadlineIn,
		weight:     requestWeight(class, r.Weight),
		cont:       r.Continuation && class.External(),
		stream:     r.Stream,
		chosen:     idx,
	}
}

// chooseLocked picks the candidate a request is admitted on or waits on
// (see the head of this file). One candidate is chosen without a look.
func (d *Dispatcher) chooseLocked(ctx context.Context, cands []Candidate, class Class, p Principal, now time.Time) choice {
	n := len(cands)
	ch := choice{sts: make([]*targetState, n), ws: make([]*waiter, n)}
	for i := range cands {
		r := cands[i].Request
		ch.sts[i] = d.targetLocked(canonicalOrigin(r.Target.Origin))
		ch.ws[i] = newWaiterFor(ctx, r, i, class, p, now)
	}
	if n == 1 {
		ch.distinct = []int{0}
		return ch
	}
	ch.distinct = distinctTargets(cands, ch.sts, nil)

	// 1. A unit free now: per target the lowest-stage row that has one.
	best, bestLoad := -1, 0.0
	for _, i := range distinctTargets(cands, ch.sts, func(i int) bool { return d.freeNowLocked(ch.sts[i], ch.ws[i]) }) {
		load := d.relativeLoadLocked(ch.sts[i], ch.ws[i])
		if ch.ahead(cands, i, best, load, bestLoad) {
			best, bestLoad = i, load
		}
	}
	if best < 0 {
		// 2. The shortest expected wait.
		best = d.waitChoiceLocked(cands, ch, class)
	}
	if best < 0 {
		// No candidate could admit it or queue it (an external request no
		// target offers, every in-house queue at its cap): the first
		// candidate gives the refusal Acquire gives.
		ch.idx = 0
		return ch
	}
	ch.idx = best
	ch.sts[best].lastChosen = d.choices
	d.choices++
	return ch
}

// waitChoiceLocked is step 2 of the choice (no candidate has a unit free
// now): of the candidates that could admit the request and whose queue has
// room for it (queueableLocked), the one of the lowest stage with the
// shortest expected wait; -1 when there is none. The wait is timed when
// every one of those candidates has a mean lease duration of the class: a
// candidate the choice skips does not turn the timing off for the others.
// The set is evaluated once, under one read of the queue caps, and the
// timing and the pick both read it: the caps are hot settings (an atomic
// swap, not under the dispatcher mutex), and a cap raised between two
// evaluations let a target without samples into the pick after the timing
// was decided without it — its wait read as zero.
func (d *Dispatcher) waitChoiceLocked(cands []Candidate, ch choice, class Class) int {
	set := d.currentSettings()
	queueable := distinctTargets(cands, ch.sts, func(i int) bool { return d.queueableLocked(ch.sts[i], ch.ws[i], set) })
	timed := true
	for _, i := range queueable {
		if ch.sts[i].leaseRing(class).mean() <= 0 {
			timed = false
		}
	}
	best, bestWait := -1, 0.0
	for _, i := range queueable {
		wait := d.expectedWaitLocked(ch.sts[i], ch.ws[i], timed)
		if ch.ahead(cands, i, best, wait, bestWait) {
			best, bestWait = i, wait
		}
	}
	return best
}

// ahead reports whether candidate i goes before the best so far (best < 0:
// none yet): the lower stage, then the lower value v (the relative load, or
// the expected wait), then the target chosen less recently (lastChosen). The
// tie-break lives on the targets, not on the group, and so does its
// promise: of tied targets the one that waited longest since any choice of
// this dispatcher took it goes first, so idle ties spread the calls over the
// targets as evenly as the groups' calls allow (disjoint groups each go
// round their own targets). A group is not promised to go round its own members: with
// overlapping groups [A,B] and [B,C] the calls [B,C], [B,C], [A,B] repeated
// take C, B, A every time — each target a third of the calls, B never for
// [A,B]. Recency per group would take the shared B for half of the calls
// (A a sixth, C a third), the uneven spread the tie-break is there to
// avoid. Its state is one stamp per target, whatever the number of groups.
func (ch *choice) ahead(cands []Candidate, i, best int, v, bestV float64) bool {
	switch {
	case best < 0:
		return true
	case cands[i].Stage != cands[best].Stage:
		return cands[i].Stage < cands[best].Stage
	case v != bestV:
		return v < bestV
	}
	return ch.sts[i].lastChosen < ch.sts[best].lastChosen
}

// distinctTargets is one candidate per target among the candidates that pass
// ok (nil: every one), in the order those targets first appear: of a
// target's rows that pass, the one of the lowest stage (the first of them on
// a tie) — with an affinity key the key's home row when it sits on that
// target and passes, so a free home keeps the request on its row. The filter
// comes first: rows on one target may differ in weight (a request's weight
// is per row), and a row the target cannot take must not stand for a target
// another of its rows can use.
func distinctTargets(cands []Candidate, sts []*targetState, ok func(i int) bool) []int {
	var out []int
	for i := range cands {
		if ok != nil && !ok(i) {
			continue
		}
		k := slices.IndexFunc(out, func(j int) bool { return sts[j] == sts[i] })
		switch {
		case k < 0:
			out = append(out, i)
		case cands[i].Stage < cands[out[k]].Stage:
			out[k] = i
		}
	}
	return out
}

// freeNowLocked is admitNowLocked's decision without its side effects: the
// external refusals (not offered, heavier than the capacity) are no
// candidates, pass-through admits an in-house request, otherwise the rank
// scan's eligibleNow of the request's kind.
func (d *Dispatcher) freeNowLocked(st *targetState, w *waiter) bool {
	slots := d.slotsLocked(st.origin)
	if w.class.External() {
		if !d.waitableLocked(st, w) {
			return false
		}
	} else if slots <= 0 {
		return true
	}
	switch {
	case w.cont:
		return d.continuationEligibleNowLocked(st, w.class, w.weight, slots)
	case w.class.External():
		return d.externalEligibleNowLocked(st, w, slots)
	default:
		return d.eligibleNowLocked(st, w.class, w.weight, slots)
	}
}

// waitableLocked reports whether the target could admit the request at all:
// always in-house; an external request only on a target that offers the
// external class with a capacity its weight fits.
func (d *Dispatcher) waitableLocked(st *targetState, w *waiter) bool {
	if !w.class.External() {
		return true
	}
	capacity := d.externalWeightCap(st.origin)
	return capacity > 0 && w.weight >= 1 && w.weight <= capacity
}

// queueRoomLocked reports whether an in-house waiter would pass the caps of
// set — the settings the wait choice read once — on the queue it would wait
// in (enqueueLocked's checks without the push), so the wait choice does not
// pick a target whose cap, as the choice read it, refuses the waiter while
// another candidate has room. A cap lowered between the choice and the push
// still refuses (enqueueLocked reads the settings again). The external
// classes keep their one target and their own ladder (always true here).
func (d *Dispatcher) queueRoomLocked(st *targetState, w *waiter, set Settings) bool {
	if d.queueRoomHook != nil {
		d.queueRoomHook()
	}
	switch w.class {
	case ClassInteractive:
		return capLadder(st.interactive, w, set.InteractiveQueuePerPrincipal, set.InteractiveQueuePerTenant, set.InteractiveQueueMax) == nil
	case ClassBackground:
		return set.BackgroundQueueMax <= 0 || st.background.len() < set.BackgroundQueueMax
	}
	return true
}

// queueableLocked is the filter of the wait choice: the target could admit
// the request (waitableLocked) and its queue has room for it under set
// (queueRoomLocked).
func (d *Dispatcher) queueableLocked(st *targetState, w *waiter, set Settings) bool {
	return d.waitableLocked(st, w) && d.queueRoomLocked(st, w, set)
}

// relativeLoadLocked is the load of a target with a free unit as the
// admission would leave it: (held + weight) / slots, on a target without
// slots its running leases plus the request.
func (d *Dispatcher) relativeLoadLocked(st *targetState, w *waiter) float64 {
	if slots := d.slotsLocked(st.origin); slots > 0 {
		return float64(st.held+w.weight) / float64(slots)
	}
	return float64(len(st.inflight) + w.weight)
}

// expectedWaitLocked is the wait a request would expect on a full target:
// (held + queued + weight) per slot unit, times the mean lease duration of
// the class there when timed.
func (d *Dispatcher) expectedWaitLocked(st *targetState, w *waiter, timed bool) float64 {
	units := d.slotsLocked(st.origin)
	if units <= 0 {
		units = 1
		if c := d.externalWeightCap(st.origin); w.class.External() && c > 0 && c < ExternalWeightUnbounded {
			units = c
		}
	}
	queued := st.interactive.total + st.background.len() + st.external.total + st.externalBulk.total
	wait := float64(st.held+queued+w.weight) / float64(units)
	if timed {
		wait *= float64(st.leaseRing(w.class).mean())
	}
	return wait
}

// joinAltsLocked makes a queued in-house waiter of several candidates
// admissible by the other distinct targets of its choice: each holds it in
// its foreign set until the waiter is admitted or dropped (leaveAltsLocked).
// External waiters wait on their one target (their wait budget and the
// prediction are that target's).
func (d *Dispatcher) joinAltsLocked(ch choice, home *targetState, w *waiter) {
	if len(ch.distinct) < 2 || w.class.External() || w.admitted {
		return
	}
	for _, i := range ch.distinct {
		st := ch.sts[i]
		if st == home {
			continue
		}
		w.alts = append(w.alts, altSeat{st: st, idx: i, reapRef: ch.ws[i].reapRef, deadlineIn: ch.ws[i].deadlineIn})
		st.foreign[w] = struct{}{}
	}
	if len(w.alts) > 0 {
		w.home = home
	}
}

// leaveAltsLocked takes a waiter out of the foreign sets of its other
// targets — on every admission (handoffLocked) and every drop.
func (d *Dispatcher) leaveAltsLocked(w *waiter) {
	for _, a := range w.alts {
		delete(a.st.foreign, w)
	}
	w.alts = nil
}

// foreignPickLocked is the oldest in-house waiter of class c queued on
// another target that st may admit now (a newcomer of c would be admitted:
// eligibleNowLocked — free unit, herald term, no higher-ranked head waiting,
// no own waiter of c ahead), nil when there is none. The wake scan asks it
// for each in-house class right after st's own queue of that class, so a
// foreign waiter keeps its class rank against st's own lower classes (an
// aged background head of st never overtakes a foreign interactive waiter).
//
// Background also takes the aging escape (aging.go) here, as st's own head
// would: when only the herald term refuses it, the oldest foreign
// background waiter is admitted once it has aged past
// background_aging_after (foreignEscapeOpenLocked, then agedOnLocked for
// the waiter and st's coupling invariant), counted as an aged admission on
// st (agedAdmitLocked). Without that a background waiter of several targets
// could wait on its full home target while another of its targets idled
// under sustained interactive demand.
func (d *Dispatcher) foreignPickLocked(st *targetState, c Class, slots int) *waiter {
	if len(st.foreign) == 0 || c.External() {
		return nil
	}
	eligible := slots <= 0 || d.eligibleNowLocked(st, c, 1, slots)
	if !eligible && !d.foreignEscapeOpenLocked(st, c, slots) {
		return nil
	}
	pick := st.oldestForeign(c)
	if pick == nil || eligible {
		return pick
	}
	// No own-queue term here: the wake asks st's own background queue
	// first, and an own head older than pick has aged first and took the
	// unit by its own escape under the same terms.
	now := time.Now()
	if !d.agedOnLocked(st, pick.enqueued, now) {
		return nil
	}
	d.agedAdmitLocked(st, pick, now)
	return pick
}

// foreignEscapeOpenLocked reports whether st could admit a foreign
// background waiter through the aging escape if one has aged: the escape is
// armed, the herald term is what refuses (demand > 0), and the terms st's
// own head escapes under hold — a unit free and not reserved for a waiting
// external head (backgroundEscapesLocked), no higher-ranked head waiting
// (rankClearLocked). O(1) while the escape is off.
func (d *Dispatcher) foreignEscapeOpenLocked(st *targetState, c Class, slots int) bool {
	return c == ClassBackground && d.currentSettings().BackgroundAgingAfter > 0 && d.demand.Load() > 0 &&
		st.held+1 <= slots && !d.externalReservedLocked(st, 1, slots) && d.rankClearLocked(st, c, slots)
}

// oldestForeign is the oldest waiter of class c in st's foreign set, nil
// when there is none.
func (st *targetState) oldestForeign(c Class) *waiter {
	var pick *waiter
	for w := range st.foreign {
		if w.class == c && (pick == nil || w.enqueued.Before(pick.enqueued)) {
			pick = w
		}
	}
	return pick
}

// seatLocked admits the foreign waiter w on st: out of its home queue, with
// this candidate's index, reap reference and deadline, then the handoff
// (which leaves every other target's foreign set).
func (d *Dispatcher) seatLocked(st *targetState, w *waiter, slotHeld bool) {
	var seat altSeat
	for _, a := range w.alts {
		if a.st == st {
			seat = a
		}
	}
	switch w.class {
	case ClassInteractive:
		w.home.interactive.remove(w)
	case ClassBackground:
		w.home.background.remove(w)
	}
	w.chosen, w.reapRef, w.deadlineIn = seat.idx, seat.reapRef, seat.deadlineIn
	d.handoffLocked(st, w, slotHeld)
}

// seatFreedLocked hands the units st's own queues left free to the in-house
// waiters of several candidates queued on another target (oldest first, in
// class rank order): each is taken out of its home queue and admitted here
// with this candidate's reap reference and deadline. With slots (> 0) a
// waiter is admitted only where a newcomer of its class would be now
// (eligibleNowLocked: free unit, herald term, no higher-ranked head
// waiting); without slots (pass-through) every one is.
func (d *Dispatcher) seatFreedLocked(st *targetState, slots int) {
	for len(st.foreign) > 0 {
		var pick *waiter
		for _, c := range d.currentSettings().RankOrder {
			if pick = d.foreignPickLocked(st, c, slots); pick != nil {
				break
			}
		}
		if pick == nil {
			return
		}
		d.seatLocked(st, pick, slots > 0)
	}
}
