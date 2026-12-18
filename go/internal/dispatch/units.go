package dispatch

import "context"

// SlotReporter is the OPTIONAL view of how many slot units a target counts
// (Kept apart from Admitter like TryAdmitter and AnyAdmitter, so the many
// fake admitters need not implement it). A caller that holds several units
// for one request — the batched embed arms send one list of texts per wire
// call, and the engine runs each text as a sequence of its own — sizes its
// request by it: on a target that counts units, one in-house lease is one
// sequence (requestWeight), so a list of k texts holds k leases; on a
// pass-through target (0) ctx knows no capacity and sends one text per call.
type SlotReporter interface {
	SlotsOf(origin string) int
}

var _ SlotReporter = (*Dispatcher)(nil)

// SlotsOf is the slot count of the target origin under the current policy:
// its limits.slots, 0 when the target is pass-through (no slots declared) or
// the dispatcher admits everything (dispatch disabled). The origin is
// normalized as Acquire normalizes it. Lock-free: settings and policy are
// atomic snapshots.
func (d *Dispatcher) SlotsOf(origin string) int {
	return d.slotsLocked(canonicalOrigin(origin))
}

// SpareTryAdmitter is the OPTIONAL non-blocking door that leaves units of a
// target free (kept apart from Admitter like SlotReporter): a caller that
// holds several units for one request — the batched embed arms' lists — takes
// its further units through it, so that a unit stays free for interactive
// work whoever holds the others.
type SpareTryAdmitter interface {
	TryAcquireSpare(ctx context.Context, req Request, spare int) (*Lease, context.Context, error)
}

var _ SpareTryAdmitter = (*Dispatcher)(nil)

// TryAcquireSpare is TryAcquire that admits only when, after the admission,
// at least spare of the target's slot units stay unheld — counted over every
// lease on the target, of every class and every caller, and decided in the
// same mutex section as the admission, so no concurrent acquire can turn the
// count into one unit more. Otherwise ErrWouldBlock at once, as TryAcquire
// answers a busy target. A pass-through target (no slots, or dispatch
// disabled) counts no units: admitted as TryAcquire admits.
func (d *Dispatcher) TryAcquireSpare(ctx context.Context, req Request, spare int) (*Lease, context.Context, error) {
	_, l, runCtx, err := d.tryAcquire(ctx, []Candidate{{Request: req}}, spare)
	return l, runCtx, err
}

// leavesSpareLocked reports whether admitting w on st leaves spare slot
// units of st unheld (always for spare <= 0 and on a pass-through target).
// Caller holds d.mu.
func (d *Dispatcher) leavesSpareLocked(st *targetState, w *waiter, spare int) bool {
	if spare <= 0 {
		return true
	}
	slots := d.slotsLocked(st.origin)
	return slots <= 0 || st.held+w.weight+spare <= slots
}
