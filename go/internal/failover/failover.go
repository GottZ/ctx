// Package failover holds the routing rules of a chain walk that do not need
// the rest of ctx: where a request may go on after a peer answered "busy"
// (Policy, Reach, Policy.Keeps) and which rows proved to lead back to this
// instance (Loops, loops.go). The chain walkers apply the first through
// backends.Onward, the backend pool keeps the second (Pool.MarkSelfLoop);
// the rules themselves know rows only by what the rule reads of them.
//
// It is a leaf on the standard library alone (.golangci.yml rule
// failover-leaf): no database, no blocks, no dream, no config. The router of
// an instance is meant to move into a repository of its own one day and come
// back as a dependency; what it decides and what it remembers lives here so
// that move takes this package along without pulling the server with it.
package failover

import (
	"strings"
	"sync/atomic"
)

// Policy is federation.busy_failover (design/04 §3.1, E-04-12): which rows an
// URGENT walk — a person waits: the in-house interactive class and the
// external class of the model API — may still try after a peer answered
// busy. Outside the busy row's own group (GroupKeeps) a background walk never
// goes further than Peer rows, whatever the policy says (Keeps).
type Policy uint8

// The policies, narrowest first. The zero value is the default.
const (
	// PolicyCtx: further ctx peers only (the default, E-04-12 (a)): a busy
	// peer is a scheduling answer, and a scheduling answer never moves a
	// request onto an engine or a cloud the chain ranked below it.
	PolicyCtx Policy = iota
	// PolicyLocal: ctx peers and this instance's own engines (local or LAN),
	// never an external row (E-04-12 (b)).
	PolicyLocal
	// PolicyAny: every row, an external and a paid one included (E-04-12 (c)).
	PolicyAny
)

// The setting's values.
const (
	PolicyNameCtx   = "ctx"
	PolicyNameLocal = "local"
	PolicyNameAny   = "any"
)

// String is the setting's value of p.
func (p Policy) String() string {
	switch p {
	case PolicyLocal:
		return PolicyNameLocal
	case PolicyAny:
		return PolicyNameAny
	}
	return PolicyNameCtx
}

// ParsePolicy reads a setting's value (case and surrounding space ignored;
// empty is the default ctx). ok is false for any other value — the caller
// refuses it (config V77); the Policy returned with it is the narrowest.
func ParsePolicy(s string) (Policy, bool) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "", PolicyNameCtx:
		return PolicyCtx, true
	case PolicyNameLocal:
		return PolicyLocal, true
	case PolicyNameAny:
		return PolicyAny, true
	}
	return PolicyCtx, false
}

// policySource is the hot setting's getter (boot: config store snapshot).
var policySource atomic.Pointer[func() Policy]

// SetPolicySource installs where CurrentPolicy reads the setting from — the
// boot passes a getter over the hot config snapshot, so a settings write
// holds from the next busy answer on. nil removes the source.
func SetPolicySource(f func() Policy) {
	if f == nil {
		policySource.Store(nil)
		return
	}
	policySource.Store(&f)
}

// CurrentPolicy is the policy of the next busy answer: the source's value,
// PolicyCtx without one (a test, a tool without settings) — the narrowest.
func CurrentPolicy() Policy {
	if f := policySource.Load(); f != nil {
		return (*f)()
	}
	return PolicyCtx
}

// Reach is what a row is to the busy rule.
type Reach uint8

// The reaches.
const (
	// ReachPeer is another admission owner: a ctx row (provider class ctx).
	// Its own door decides what it takes, so trying it costs this instance
	// nothing but the round trip, and it bills nobody.
	ReachPeer Reach = iota
	// ReachOwn is one of this instance's own engines: locality local or
	// LAN, not a ctx row.
	ReachOwn
	// ReachFar is every other row: external, a cloud, a locality the rule
	// does not know (fail-closed: unknown is far).
	ReachFar
)

// Keeps reports whether a row of reach r stays in the rest of a walk after a
// busy answer, under p, for a walk that is urgent (a person waits) or not.
// The rows of the busy row's own group (same priority, scope, model and
// state — the rows the operator declared interchangeable, which shared the
// load before the busy answer anyway) are the caller's: GroupKeeps.
//
//   - a Peer row always: asking another admission owner is what busy failover is;
//   - an Own row for an urgent walk under local or any;
//   - a Far row for an urgent walk under any only.
//
// A background walk keeps Peer rows only, under every policy.
func (p Policy) Keeps(r Reach, urgent bool) bool {
	switch r {
	case ReachPeer:
		return true
	case ReachOwn:
		return urgent && p >= PolicyLocal
	}
	return urgent && p == PolicyAny
}

// GroupKeeps is Keeps for a row of the busy row's own group: Peer and Own
// rows stay for every walk — they shared the load with the busy row before
// it answered, so going on to them moves nothing the operator ranked lower;
// a Far row of the group stays only as Keeps would keep it: no busy answer
// moves a request into a cloud without any.
func (p Policy) GroupKeeps(r Reach, urgent bool) bool {
	if r == ReachFar {
		return p.Keeps(r, urgent)
	}
	return true
}
