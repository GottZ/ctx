package backends

import (
	"errors"
	"time"

	"github.com/GottZ/ctx/internal/dispatch"
	"github.com/GottZ/ctx/internal/failover"
	"github.com/GottZ/ctx/internal/httpx"
)

// The way a chain walk goes on after a failed attempt (design/04 §4.4
// "Walk-Regel für ClassBusy", wave F-W10): one rule for every walker —
// llm.ChatChainVia, llm.WalkChain, embedcache.EmbedChain and the web chat's
// stream walk ask Onward after each failed attempt instead of reading
// ErrClass.Next alone.

// reachOf is what row b is to the busy rule (failover.Reach): a ctx row is a
// peer, a local or LAN row this instance's own engine, everything else far.
func reachOf(b *Backend) failover.Reach {
	switch {
	case b.ProviderClass == ProviderCtx:
		return failover.ReachPeer
	case b.Locality == LocalityLocal || b.Locality == LocalityLAN:
		return failover.ReachOwn
	}
	return failover.ReachFar
}

// sameGroup reports whether b shares the balance group of head (Balanced):
// both from Pool.Chain, the same cooldown state, priority, scope and the same
// model under key.
func sameGroup(head, b *Backend, key string) bool {
	return head.Route.Pooled && b.Route.Pooled && b.Route.Cooled == head.Route.Cooled &&
		b.Priority == head.Priority && b.Scope == head.Scope && b.ModelFor(key).Model == head.ModelFor(key).Model
}

// AfterBusy is the rest of a walk after chain[i] answered busy: chain[:i+1]
// as it is, then the rows of chain[i+1:] the busy rule keeps under policy
// for a walk that is urgent or not (failover.Policy.Keeps; rows of the busy
// row's own group failover.Policy.GroupKeeps), in their order, in a new
// slice — the input is never written.
func AfterBusy(chain []Backend, i int, key string, policy failover.Policy, urgent bool) []Backend {
	out := make([]Backend, 0, len(chain))
	out = append(out, chain[:i+1]...)
	busy := &chain[i]
	for j := i + 1; j < len(chain); j++ {
		b := &chain[j]
		r := reachOf(b)
		if sameGroup(busy, b, key) {
			if policy.GroupKeeps(r, urgent) {
				out = append(out, *b)
			}
			continue
		}
		if policy.Keeps(r, urgent) {
			out = append(out, *b)
		}
	}
	return out
}

// Onward is what one walk learned from its failed attempts, for the rule of
// how it goes on. A walker makes one per walk (NewOnward) and asks After on
// every failed attempt that its own terminal rules (a canceled parent, a
// committed stream, a dispatcher abort) did not end first, and Exhausted
// when it ran out of rows.
type Onward struct {
	key    string
	urgent bool
	// busy names the last row that answered busy (nil: none did),
	// retryAfter is the smallest busy hint of the busy answers
	// (busyHintFor of each answer's Retry-After): when the first of the
	// busy rows takes load again.
	busy       *busyTarget
	retryAfter time.Duration
}

// busyTarget is the row a busy answer came from, as the refusal names it.
type busyTarget struct{ name, host string }

// NewOnward starts the rule for a walk resolving models under key (the
// role; the re-embed migration's "embed_next") in admission class class.
func NewOnward(key string, class dispatch.Class) *Onward {
	return &Onward{key: key, urgent: class.Urgent()}
}

// After decides how the walk goes on after the attempt on chain[i] failed
// with class c and error err: next is the chain to go on with (chain itself,
// or after a busy answer chain[:i+1] plus the rest the busy rule keeps —
// AfterBusy under failover.CurrentPolicy()), and stop != nil ends the walk
// with that error instead:
//
//   - a class with Next() (transport, gateway, rate limit, loop, …) goes on
//     over the whole rest;
//   - busy goes on over what AfterBusy keeps; with nothing kept the walk
//     runs out, and Exhausted ends it with the peer-busy refusal;
//   - every other class (server fault, timeout, canceled, quota) stops with err.
func (o *Onward) After(chain []Backend, i int, c ErrClass, err error) (next []Backend, stop error) {
	if c.Next() {
		return chain, nil
	}
	if c != ClassBusy {
		return chain, err
	}
	o.busy = &busyTarget{name: chain[i].Name, host: chain[i].Host}
	if h := busyHintFor(RetryAfterOf(err)); o.retryAfter == 0 || h < o.retryAfter {
		o.retryAfter = h
	}
	return AfterBusy(chain, i, o.key, failover.CurrentPolicy(), o.urgent), nil
}

// RetryAfterOf is the parsed Retry-After of a status answer (0 = none) —
// what a walker hands the pool with a failure (ReportFunc).
func RetryAfterOf(err error) time.Duration {
	var se *httpx.StatusError
	if errors.As(err, &se) {
		return se.RetryAfter
	}
	return 0
}

// Exhausted is the error a walk that ran out of rows ends with — also when a
// busy answer left nothing to go on to: the peer-busy refusal (BusyError)
// when at least one peer answered busy, whatever else failed and in which
// order — every row the walk could still use is either busy or failed, so
// the request may be served once a busy peer has room, and the answer says
// when (Retry-After); the failures of the other rows are reported to the
// pool and logged per attempt as before —, else walkErr, the walker's own
// error. One decision for every walker and every order: the web chat's
// saturation event, the next run of background work. The gateway walk
// (llm.WalkChain) decides its end over the rows of its chain instead and
// counts only the busy answers of rows that could still take the prompt
// (#732); its 429 is BusyError of those.
func (o *Onward) Exhausted(walkErr error) error {
	if o.busy != nil {
		return o.BusyError()
	}
	return walkErr
}

// BusyError is the refusal of a walk that met a busy peer and has no row
// left to go on to (Exhausted): an admission error of the walk (dispatch.AdmissionError, so every
// caller's handling of a refusal applies — 429 for a person, the next run
// for background work, no health report), its cause a RejectionError with
// dispatch.ErrPeerBusy and as Retry-After the smallest busy hint of the busy
// answers — the same hold the pool keeps them out of their groups' choice
// for (busyHintFor: the answer's Retry-After capped at busyHintCap,
// busyHintDefault without one), so a 429 always says when to come back —,
// its target the last busy row.
func (o *Onward) BusyError() error {
	ae := &dispatch.AdmissionError{Err: &dispatch.RejectionError{Err: dispatch.ErrPeerBusy, RetryAfter: o.retryAfter}}
	if o.busy != nil {
		ae.Backend, ae.Host = o.busy.name, o.busy.host
	}
	return ae
}

// busyHintDefault is how long a busy answer without Retry-After keeps new
// load off its row (RouteMark.Busy): the middle step of the Retry-After a ctx
// peer quantizes onto (dispatch.external_retry_after_steps 1, 2, 5, 10, 20,
// 30 s). A mechanism constant, no knob.
const busyHintDefault = 5 * time.Second

// busyHintCap bounds the hint like ClassRateLimit's cooldown: a Retry-After of
// an hour must not keep a peer out of its group's choice for an hour.
const busyHintCap = 5 * time.Minute

// busyHintFor is the busy hint of a busy answer with retryAfter.
func busyHintFor(retryAfter time.Duration) time.Duration {
	if retryAfter <= 0 {
		return busyHintDefault
	}
	return min(retryAfter, busyHintCap)
}
