package backends

import (
	"context"
	"hash/fnv"
	"sort"
	"time"
)

// Equal-priority balance (balance.md): the pool says which rows of a chain
// are interchangeable and how each of them stands, the dispatcher chooses
// among them by free capacity (dispatch.AcquireAny), and every chain walker
// asks both at each step through Balanced.

// RouteMark is what Pool.Chain knew about a row's health when it built the
// chain: Cooled — the row is in a class cooldown and sorted behind every
// row that is not (as before); SitsOut — an attempt failed for the row's
// health without a cooldown long enough to cool it (a 500, a timeout, a
// failure whose cooldown already ran out), and within its group it takes no
// load until its sit-out window has passed (sitOutFor) or it succeeded; a
// request-specific failure after it (a bad request) changes neither.
// Without the sit-out a row that fails fast would always show free units
// and draw ever more requests onto itself.
//
// Busy marks a row whose peer answered busy (ReportFailure, ClassBusy) and
// whose hint — its Retry-After, busyHintFor — still runs: like a row that
// sits out it takes no load over its group's choice while a member is free
// of both, and it is a member again when none is. No failure: its streak,
// cooldown and order are untouched (design/04 §4.4, F-W10).
//
// Pooled marks a row that came out of Pool.Chain (or PinChain): only such
// rows share load. A chain built by hand — a config-derived tuple, a test
// chain — carries the zero mark and keeps its fixed order.
type RouteMark struct {
	Pooled  bool
	Cooled  bool
	SitsOut bool
	Busy    bool

	// pool is the pool whose chain the row came out of: what the embed
	// cache checks the row's connection identity against when it caches the
	// row's answer (Backend.FeedsEmbedCacheNow). nil outside a pool's chain.
	pool *Pool
}

// sitsOutAfter reports whether a failure of class c is one about the row's
// health: every failure except the request-specific bad request, the
// capacity signal busy, a loop of the request, a cancel of the caller's own
// and the row's missing key, whose cooldown is the whole of its window
// (Pool.keyCooldown).
func sitsOutAfter(c ErrClass) bool {
	switch c {
	case ClassOK, ClassBadRequest, ClassBusy, ClassLoop, ClassCanceled, ClassKeyUnresolved:
		return false
	}
	return true
}

// sitOutFor is the sit-out window after n consecutive failures: the cooldown
// of a transport failure (the house value for "the row looked broken"),
// doubled per further failure up to the back-off cap of ReportFailure — the
// same constants, no knob of its own.
func sitOutFor(n int) time.Duration {
	d := ClassTransport.Cooldown(0)
	for i := 1; i < n && d < failBackoffCap; i++ {
		d *= 2
	}
	return min(d, failBackoffCap)
}

// Balanced returns the rows a chain walker at step i may choose among: the
// members of the group of chain[i] among the rows from i on — same cooldown
// state, same priority, same scope and the same model under key (the role,
// for the re-embed migration "embed_next") — that usable admits, in chain
// order; and per member its stage for dispatch.Candidate. A member that
// sits out or carries a busy hint is left out while another member does
// neither (it stays in the chain for a later step, as a fallback); when
// every member does, all are members. Without an affinity key every stage is 0 (the dispatcher chooses
// by load); with one, the members are ranked by rendezvous hashing of the
// key and the row ID — stage 0 is the key's home, which stays the same for
// the key as long as the row stays a member, and a member that leaves moves
// only the keys homed on it.
//
// chain[i] must be usable; members is never empty then (chain[i] itself, or
// the members that do not sit out). The model rule is why the chain head
// stays meaningful: every member resolves the model the head resolves, so a
// cache key, a reported model and the migration guard read off the head
// hold for whichever member serves. The scope rule keeps the embed cache's
// _global-only rule (a tenant row never shares a group with a shared row).
func Balanced(chain []Backend, i int, key string, usable func(*Backend) bool, affinity string) (members, stages []int) {
	head := &chain[i]
	if !head.Route.Pooled {
		return []int{i}, []int{0}
	}
	model := head.ModelFor(key).Model
	var all, healthy []int
	for j := i; j < len(chain); j++ {
		b := &chain[j]
		if !b.Route.Pooled || b.Route.Cooled != head.Route.Cooled || b.Priority != head.Priority || b.Scope != head.Scope ||
			b.ModelFor(key).Model != model || !usable(b) {
			continue
		}
		all = append(all, j)
		if !b.Route.SitsOut && !b.Route.Busy {
			healthy = append(healthy, j)
		}
	}
	members = all
	if len(healthy) > 0 {
		members = healthy
	}
	stages = make([]int, len(members))
	if affinity == "" || len(members) < 2 {
		return members, stages
	}
	type ranked struct {
		k     int
		score uint64
	}
	rs := make([]ranked, len(members))
	for k, j := range members {
		h := fnv.New64a()
		_, _ = h.Write([]byte(affinity))
		_, _ = h.Write([]byte{0})
		_, _ = h.Write([]byte(chain[j].ID))
		rs[k] = ranked{k, h.Sum64()}
	}
	sort.Slice(rs, func(a, b int) bool { return rs[a].score > rs[b].score })
	for stage, r := range rs {
		stages[r.k] = stage
	}
	return members, stages
}

// MoveTo moves chain[from] to position to (to <= from) and shifts the rows
// in between back by one — the order of every other row stays. A walker
// moves the member the dispatcher admitted to its current step this way.
func MoveTo(chain []Backend, from, to int) {
	if from <= to {
		return
	}
	b := chain[from]
	copy(chain[to+1:from+1], chain[to:from])
	chain[to] = b
}

type affinityKey struct{}

// WithAffinity attaches a prompt-cache affinity key to ctx: the chain
// walkers below it home the request among equal rows by this key
// (Balanced) — a conversation, a session, a series of prompts with one
// prefix. The key is hashed, never sent anywhere; an empty key clears it.
func WithAffinity(ctx context.Context, key string) context.Context {
	return context.WithValue(ctx, affinityKey{}, key)
}

// AffinityFrom is the affinity key ctx carries, "" for none.
func AffinityFrom(ctx context.Context) string {
	k, _ := ctx.Value(affinityKey{}).(string)
	return k
}
