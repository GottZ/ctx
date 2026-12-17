package events

import (
	"context"
	"fmt"
	"sync"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/dispatch"
	"github.com/GottZ/ctx/internal/embedcache"
)

// tryAdmitter is the non-blocking admission surface the Q-I3 tx guard needs
// on top of the consumer-facing dispatch.Admitter (design/03 §4.4). The
// process-wide *dispatch.Dispatcher provides both doors; the interface stays
// local so dispatch.Admitter keeps its deliberately blocking-only shape.
type tryAdmitter interface {
	dispatch.Admitter
	TryAcquire(ctx context.Context, req dispatch.Request) (*dispatch.Lease, context.Context, error)
}

// txGuardAdmitter enforces Q-I3 for the span of ONE held row-lock tx
// (design/03 §4.4, D3-W5): the units of the round were acquired BEFORE
// BeginTx (lease-then-tx order, acquireBackfillUnits) on one target and are
// handed through on matching acquires, each unit once; EVERY other acquire
// under the tx — failover targets, a pick whose chain starts on a different
// origin than the peeked block's, or one more acquire than the round holds
// units — goes through non-blocking TryAcquire. The rule is MECHANICAL, not
// policy-conditional: a hot-reloaded target policy can never re-open a
// blocking acquire under the open tx (the TOCTOU window of the earlier
// policy-conditional rule), and under pass-through policy TryAcquire admits
// unconditionally, so nothing is lost. Single-goroutine use only —
// EmbedChain walks its chain sequentially, and a batch round's singles run
// one after the other (no mutex by design).
type txGuardAdmitter struct {
	try       tryAdmitter
	preOrigin string // normalized origin the pre-acquired units are valid for
	units     *batchUnits
}

// handOut returns the next unit not handed out yet when origin is the units'
// origin, nil otherwise.
func (a *txGuardAdmitter) handOut(origin string) (*dispatch.Lease, context.Context) {
	if a.units == nil || a.units.next >= len(a.units.leases) {
		return nil, nil
	}
	if o, err := dispatch.NormalizeOrigin(origin); err != nil || o != a.preOrigin {
		return nil, nil
	}
	l, rc := a.units.leases[a.units.next], a.units.runCtxs[a.units.next]
	a.units.next++
	return l, rc
}

// Acquire satisfies dispatch.Admitter for embedcache.EmbedChain: hand a
// pre-acquired unit through, each exactly once (origin-matched — a
// model-less first link means EmbedChain's first acquire is a LATER link on
// another origin), otherwise answer via the non-blocking door.
func (a *txGuardAdmitter) Acquire(ctx context.Context, req dispatch.Request) (*dispatch.Lease, context.Context, error) {
	if l, rc := a.handOut(req.Target.Origin); l != nil {
		return l, rc, nil
	}
	return a.try.TryAcquire(ctx, req)
}

// AcquireAny is Acquire for a step among the members of an equal-priority
// group (embedcache's acquireAt): a pre-acquired unit goes to the member on
// its origin, each exactly once; otherwise the dispatcher's non-blocking
// choice among the members answers — never a wait under the held tx (Q-I3).
func (a *txGuardAdmitter) AcquireAny(ctx context.Context, cands []dispatch.Candidate) (int, *dispatch.Lease, context.Context, error) {
	for k := range cands {
		if l, rc := a.handOut(cands[k].Request.Target.Origin); l != nil {
			return k, l, rc, nil
		}
	}
	return dispatch.TryAcquireAmong(ctx, a.try, cands)
}

var _ dispatch.AnyAdmitter = (*txGuardAdmitter)(nil)

// batchUnits are the slot units one round holds on one target, acquired
// before its transaction: the first by the blocking door among the members
// of the chain head's group, the others by the non-blocking door on the same
// target (acquireBackfillUnits). A batched wire call carries one text per
// unit (embedcache.EmbedBatchOn: the engine runs every text of a list as a
// sequence of its own, and an in-house lease is one sequence). The round
// releases them all when it ends (release, idempotent per lease); units the
// pick does not need are released before the wire (trim).
type batchUnits struct {
	origin  string // normalized origin of the units
	member  int    // chain index of the group member the dispatcher admitted
	leases  []*dispatch.Lease
	runCtxs []context.Context
	next    int // the next unit the guard hands to a single attempt
	// budget, budgeted: the units of the round counted in the process's
	// background share of the target (unitBudget), given back as the round
	// lets them go.
	budget   *unitBudget
	budgeted int
}

// count is the number of units the round holds.
func (u *batchUnits) count() int {
	if u == nil {
		return 0
	}
	return len(u.leases)
}

// trim releases the units past the first n — a pick that found fewer rows
// than the round took units for, or rows that need no wire call — so that
// they serve others at once instead of idling through the round.
func (u *batchUnits) trim(n int) {
	if u == nil || n >= len(u.leases) {
		return
	}
	for _, l := range u.leases[n:] {
		l.Release()
	}
	back := min(len(u.leases)-n, u.budgeted)
	u.budget.give(u.origin, back)
	u.budgeted -= back
	u.leases, u.runCtxs = u.leases[:n], u.runCtxs[:n]
	u.next = min(u.next, n)
}

// release ends every unit (Lease.Release is idempotent, B1) and gives the
// round's share back, once.
func (u *batchUnits) release() {
	if u == nil {
		return
	}
	for _, l := range u.leases {
		l.Release()
	}
	u.budget.give(u.origin, u.budgeted)
	u.budgeted = 0
}

// unitBudget is the share of each target's slots that the batched embed
// rounds of this process — the migration arm, the backfill arm, the dream
// loop's backfill — may hold together: all but one, at least one
// (max(1, slots − 1)). The one left is for interactive work: an embedding
// engine runs one request at full speed already (harrier on spark2: a single
// request in flight reached the throughput of four, harrier-server-messung
// §4), so a background round that took every unit would only make a query
// wait for the end of a list (measured with the stand-in of
// embed_arm_measure_integration_test.go: p95 0.6 s against 0.13 s). A
// pass-through target (no slots) is not counted. The dispatcher's own order
// (herald, classes, preemption) stays the first rule; this is the arms'
// restraint on top of it.
type unitBudget struct {
	mu      sync.Mutex
	held    map[string]int
	changed chan struct{} // closed and replaced whenever units are given back
}

// budgetCap is the background share of a target with slots slots; 0 = not
// counted (pass-through).
func budgetCap(slots int) int {
	if slots <= 0 {
		return 0
	}
	return max(1, slots-1)
}

// room reports whether a round may take one more unit on origin.
func (b *unitBudget) room(origin string, slots int) bool {
	c := budgetCap(slots)
	if b == nil || c == 0 {
		return true
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.held[origin] < c
}

// take counts one unit on origin when the share has room for it.
func (b *unitBudget) take(origin string, slots int) bool {
	c := budgetCap(slots)
	if b == nil || c == 0 {
		return true
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.held == nil {
		b.held = map[string]int{}
	}
	if b.held[origin] >= c {
		return false
	}
	b.held[origin]++
	return true
}

// give returns n units on origin and wakes the rounds that wait for room.
func (b *unitBudget) give(origin string, n int) {
	if b == nil || n <= 0 {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.held[origin] -= n
	if b.held[origin] <= 0 {
		delete(b.held, origin)
	}
	if b.changed != nil {
		close(b.changed)
		b.changed = nil
	}
}

// waitRoom returns a channel closed at the next give.
func (b *unitBudget) waitRoom() <-chan struct{} {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.changed == nil {
		b.changed = make(chan struct{})
	}
	return b.changed
}

// acquireBackfillUnits performs the Q-I3 pre-tx admission for one backfill or
// migration round: it resolves the FIRST wire target EmbedChain will attempt
// on the given chain (the first link carrying a model for the role —
// model-less links are skipped without an acquire, embedcache.go; among the
// rows of that link's equal-priority group the one the dispatcher picks,
// balance.md) and BLOCKS on its background lease while NO transaction is
// open. Then, for a round that wants more than one block (want > 1), it takes
// further units on the SAME target through the non-blocking door — as many
// as are free now, at most want − 1 more and at most the process's share of
// the target (unitBudget: all slots but one, dispatch.SlotReporter); a
// pass-through target (no slots, or an admitter that does not tell them)
// counts no units, so the round takes none more there and sends one block per
// wire call, as before. Never a wait for a second unit: a round takes what
// the target has free and leaves the rest to the dispatcher's order.
//
// With a budget, a member whose share is full is no candidate for the first
// unit; when every member's share is full, the round waits — before any
// transaction — until a round of the process gives units back.
//
// Returned are the tx-guard admission handing the held units through, the
// units themselves (nil without an attemptable link) and the release func —
// release is idempotent and must be deferred by the caller: it settles the
// units on every path where a wire attempt never claims them (empty pick,
// mismatched in-tx chain, error before the wire). A chain without any
// attemptable link yields a guard without units (EmbedChain then exhausts the
// chain acquire-free; a TryAcquire-only walk stays covered).
func acquireBackfillUnits(ctx context.Context, adm embedcache.Admission, chain []backends.Backend, role string, want int, budget *unitBudget) (embedcache.Admission, *batchUnits, func(), error) {
	if adm.Admitter == nil {
		// Same loud zero-Admission doctrine as embedcache (MW5, I-D1) —
		// just surfaced before the tx instead of inside it.
		return embedcache.Admission{}, nil, nil, fmt.Errorf("events: backfill without dispatch admitter (I-D1)")
	}
	try, ok := adm.Admitter.(tryAdmitter)
	if !ok {
		// Fail loud: silently falling back to blocking Acquire would
		// reintroduce the S7 hazard the guard exists to prevent.
		return embedcache.Admission{}, nil, nil, fmt.Errorf("events: backfill admitter %T lacks TryAcquire — Q-I3 (lease before tx) cannot be enforced", adm.Admitter)
	}
	sr, _ := adm.Admitter.(dispatch.SlotReporter)
	slotsOf := func(host string) int {
		if sr == nil {
			return 0
		}
		return sr.SlotsOf(host)
	}

	guard := &txGuardAdmitter{try: try}
	release := func() {}
	usable := func(b *backends.Backend) bool { return b.ModelFor(role).Model != "" }
	for i := range chain {
		if !usable(&chain[i]) {
			continue
		}
		// The first link's group shares the load (balance.md): the
		// dispatcher picks the member, and the walk under the tx finds the
		// lease on that member's origin (AcquireAny above).
		members, stages := backends.Balanced(chain, i, role, usable, "")
		member, slots, lease, runCtx, err := admitFirstUnit(ctx, try, adm.Class, role, chain, members, stages, budget, slotsOf)
		if err != nil {
			// Admission errors are terminal, not attempts (doctrine §4.3).
			return embedcache.Admission{}, nil, nil, err
		}
		counted := 0
		if budget != nil && budgetCap(slots) > 0 {
			counted = 1
		}
		origin, nerr := dispatch.NormalizeOrigin(chain[member].Host)
		if nerr != nil {
			// Unnormalizable origin: the guard could never match it, so the
			// lease would leak as "pre" — settle it and let the walk go
			// through TryAcquire (the wire attempt will fail on its own).
			lease.Release()
			budget.give(originKey(chain[member].Host), counted)
			break
		}
		units := &batchUnits{origin: origin, member: member, leases: []*dispatch.Lease{lease}, runCtxs: []context.Context{runCtx},
			budget: budget, budgeted: counted}
		if want > 1 && slots > 0 {
			takeExtraUnits(ctx, try, adm.Class, role, chain[member].Host, units, want, slots)
		}
		guard.preOrigin, guard.units = origin, units
		release = units.release
		break
	}
	return embedcache.Admission{Admitter: guard, Class: adm.Class}, guard.units, release, nil
}

// admitFirstUnit admits a round's first unit by the blocking door among the
// members whose share of the process budget has room, and counts it in that
// share; when every share is full it waits — no transaction open — until a
// round of the process gives units back. It returns the admitted member, the
// slots of its target as read once for the take (review of part B, finding
// 7: two reads across a policy reload counted a unit that was never given
// back), and the lease.
func admitFirstUnit(ctx context.Context, try tryAdmitter, class dispatch.Class, role string, chain []backends.Backend,
	members, stages []int, budget *unitBudget, slotsOf func(string) int) (member, slots int, lease *dispatch.Lease, runCtx context.Context, err error) {
	for {
		// The wake channel is taken BEFORE the look at the shares: a give
		// between the look and the wait closes it (review of part B,
		// finding 1 — taken after the look, such a give woke nobody).
		var wake <-chan struct{}
		if budget != nil {
			wake = budget.waitRoom()
		}
		var open []int // indexes into members whose share has room
		for k, j := range members {
			if budget.room(originKey(chain[j].Host), slotsOf(chain[j].Host)) {
				open = append(open, k)
			}
		}
		if len(open) == 0 {
			if unitBudgetWaitHook != nil {
				unitBudgetWaitHook()
			}
			select {
			case <-wake:
				continue
			case <-ctx.Done():
				return 0, 0, nil, nil, ctx.Err()
			}
		}
		cands := make([]dispatch.Candidate, len(open))
		for n, k := range open {
			cands[n] = dispatch.Candidate{Stage: stages[k], Request: dispatch.Request{
				Target: dispatch.Target{Origin: chain[members[k]].Host}, // Acquire normalizes defensively (design/01 §4.3)
				Class:  class,
				Role:   role,
			}}
		}
		n, l, rc, err := dispatch.AcquireAmong(ctx, try, cands)
		if err != nil {
			return 0, 0, nil, nil, err
		}
		member = members[open[n]]
		slots = slotsOf(chain[member].Host)
		if !budget.take(originKey(chain[member].Host), slots) {
			// Another round of the process took the share's last unit
			// while this one waited: give the lease back and choose again.
			l.Release()
			continue
		}
		return member, slots, l, rc, nil
	}
}

// takeExtraUnits adds non-blocking units on host to units while the target
// has one free, up to want and the process's share of its slots (all slots
// without a budget). With the dispatcher's spare door (dispatch.
// SpareTryAdmitter) a further unit is taken only while one unit of the
// target stays free after it in the dispatcher's count — whoever holds the
// others: a /v1 lease, another background embed, an external weight (review
// of #657, round 2, finding 3; the process share alone counted only its own
// rounds). The dispatcher decides it under its mutex with the admission, so
// a race costs a unit, never takes the last one.
func takeExtraUnits(ctx context.Context, try tryAdmitter, class dispatch.Class, role, host string, units *batchUnits, want, slots int) {
	limit := min(want, slots)
	if units.budget != nil {
		limit = min(want, budgetCap(slots))
	}
	spare, _ := try.(dispatch.SpareTryAdmitter)
	for len(units.leases) < limit && units.budget.take(units.origin, slots) {
		req := dispatch.Request{Target: dispatch.Target{Origin: host}, Class: class, Role: role}
		var l *dispatch.Lease
		var rc context.Context
		var err error
		if spare != nil {
			l, rc, err = spare.TryAcquireSpare(ctx, req, 1)
		} else {
			l, rc, err = try.TryAcquire(ctx, req)
		}
		if err != nil {
			units.budget.give(units.origin, 1) // none free now: the round goes with what it holds
			return
		}
		units.leases = append(units.leases, l)
		units.runCtxs = append(units.runCtxs, rc)
		if units.budget != nil && budgetCap(slots) > 0 {
			units.budgeted++
		}
	}
}

// originKey is the process share's key of a target: its normalized origin,
// the raw host when it does not normalize (Acquire treats it the same way).
func originKey(host string) string {
	if o, err := dispatch.NormalizeOrigin(host); err == nil {
		return o
	}
	return host
}

// unitBudgetWaitHook, when set (tests), runs when a round finds no member
// with room in its share, right before it waits.
var unitBudgetWaitHook func()
