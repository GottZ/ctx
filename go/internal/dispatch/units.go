package dispatch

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
