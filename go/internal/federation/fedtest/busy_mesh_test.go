package fedtest

// Busy failover and loops between ctx instances (F-W10, F-W11; the proof the
// wave's brief asks for): three instances that carry each other as rows of
// equal priority — A→B→C→A, and A↔B —, every engine busy. Each request is
// handed on a finite number of times, run at most once, ends with 429 or 508,
// and afterwards no row of any instance is in a cooldown or counts a failure.
// Then the same mesh behind proxies that strip every Ctx- header: what still
// bounds the hand-on.
//
//	go test -short -race -count=20 -run 'TestBusyMesh' -v ./internal/federation/fedtest/

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/auth"
	"github.com/GottZ/ctx/internal/dispatch"
	"github.com/GottZ/ctx/internal/failover"
	"github.com/GottZ/ctx/internal/llm"
)

const busyClient = "client"

// busyMesh is three balanced instances A, B, C with one engine each and the
// rows A→B, B→C, C→A, B→A (transit as given), a client app consumer at every
// door. via maps a row "X->Y" to a proxy URL in front of Y ("" = direct).
type busyMesh struct {
	m       *Mesh
	a, b, c *Instance
	engines map[string]*Leaf
}

func newBusyMesh(t *testing.T, opt Options, transit bool, kind auth.ConsumerKind, via func(m *Mesh, from, to *Instance) string) busyMesh {
	t.Helper()
	failover.SetPolicySource(nil)
	m := New(t, opt)
	bm := busyMesh{m: m, a: m.BalancedInstance("A"), b: m.BalancedInstance("B"), c: m.BalancedInstance("C"), engines: map[string]*Leaf{}}
	for _, i := range []*Instance{bm.a, bm.b, bm.c} {
		l := m.Leaf(i.Name+"-engine", http.StatusOK)
		i.Engine(l)
		bm.engines[i.Name] = l
		i.Consumer(busyClient, auth.KindApp, "credentials")
	}
	for _, e := range [][2]*Instance{{bm.a, bm.b}, {bm.b, bm.c}, {bm.c, bm.a}, {bm.b, bm.a}} {
		e[0].CtxRowVia(e[1], transit, kind, via(m, e[0], e[1]))
	}
	return bm
}

func direct(*Mesh, *Instance, *Instance) string { return "" }

func (bm busyMesh) instances() []*Instance { return []*Instance{bm.a, bm.b, bm.c} }

func (bm busyMesh) engineHits() int64 {
	var n int64
	for _, l := range bm.engines {
		n += l.Hits()
	}
	return n
}

// fire sends n client requests at once, round robin over A, B, C.
func (bm busyMesh) fire(t *testing.T, n int, deadline time.Duration) []sendResult {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), deadline)
	defer cancel()
	out := make([]sendResult, n)
	var wg sync.WaitGroup
	for k := 0; k < n; k++ {
		wg.Add(1)
		go func(k int) {
			defer wg.Done()
			out[k] = bm.m.SendCtx(ctx, bm.instances()[k%3], busyClient)
		}(k)
	}
	wg.Wait()
	return out
}

// refusalsCarryRetryAfter: every 429 of the instances carries a Retry-After,
// and every peer-busy refusal the one the peers' answers named over the
// wire (ownDoorRetryAfter, carried through the walk by Onward.BusyError) —
// not the 5 s default of an answer without one. With wantPeerBusy at least
// one peer-busy refusal must have happened, or the check said nothing.
func refusalsCarryRetryAfter(t *testing.T, wantPeerBusy bool, is ...*Instance) {
	t.Helper()
	ref := refusalCounts(is...)
	t.Logf("429 answers of the instances by kind|Retry-After: %v", ref)
	peerBusy := 0
	for k, n := range ref {
		kind, ra, _ := strings.Cut(k, "|")
		switch {
		case ra == "":
			t.Errorf("%d %s answers without Retry-After", n, kind)
		case kind == refusalPeerBusy && ra != ownDoorRetryAfter:
			t.Errorf("%d peer-busy refusals with Retry-After %s, want %s — the peers' value over the wire", n, ra, ownDoorRetryAfter)
		}
		if kind == refusalPeerBusy {
			peerBusy += n
		}
	}
	if wantPeerBusy && peerBusy == 0 {
		t.Error("no peer-busy refusal anywhere: the walk's Retry-After went unchecked")
	}
}

// noRowPaused: no row of any instance in a cooldown, with a failure count or
// a self-loop mark — busy and loop answers leave no pause.
func (bm busyMesh) noRowPaused(t *testing.T) {
	t.Helper()
	for _, i := range bm.instances() {
		for _, s := range i.Pool.Status() {
			if s.EffectiveState != "active" || s.ConsecutiveFails != 0 || s.CooldownRemaining != 0 || s.SelfLoopRemaining != 0 {
				t.Errorf("%s row %s after the run: %+v — want no pause", i.Name, s.Name, s)
			}
		}
	}
}

// Every engine busy: 429 (with Retry-After) or 508, never another answer,
// nothing run, a bounded number of hand-ons, no pause anywhere — with
// transit (the rows may carry a request on: the cycle A→B→C→A forms) and
// without (egress local, the default of a ctx row).
func TestBusyMeshAllBusy(t *testing.T) {
	for _, transit := range []bool{true, false} {
		t.Run(fmt.Sprintf("transit=%v", transit), func(t *testing.T) {
			bm := newBusyMesh(t, Options{}, transit, auth.KindCtxPeer, direct)
			for _, i := range bm.instances() {
				i.Occupy(t)
			}
			const n = 30
			res := bm.fire(t, n, 30*time.Second)
			counts := map[int]int{}
			for k, r := range res {
				if r.err != nil {
					t.Fatalf("request %d did not end: %v", k, r.err)
				}
				counts[r.status]++
				if r.status == http.StatusTooManyRequests && r.retryAfter == "" {
					t.Errorf("request %d: 429 without Retry-After", k)
				}
				if r.status != http.StatusTooManyRequests && r.status != http.StatusLoopDetected {
					t.Errorf("request %d ended with %d, want 429 or 508", k, r.status)
				}
			}
			calls := bm.m.Calls() - bm.engineHits()
			t.Logf("transit %v: statuses %v, instance calls %d for %d requests (%.1f each), engine runs %d",
				transit, counts, calls, n, float64(calls)/n, bm.engineHits())
			if bm.engineHits() != 0 {
				t.Errorf("%d engine runs with every engine busy", bm.engineHits())
			}
			// Bound: a request enters one instance and is handed on at most
			// federation.max_depth times (3) — every instance forwards at
			// most one instance hop (TransitCap), and the fourth would be
			// refused by the loop guard (508) — so at most 1 + 3 calls each.
			if calls > 4*n {
				t.Errorf("%d instance calls for %d requests, want at most %d", calls, n, 4*n)
			}
			// Every 429 here is an instance's own door (the walk reaches
			// its own busy engine after the busy peers, and the
			// non-blocking door refuses): the peer-busy refusal's
			// Retry-After is TestBusyMeshRelayAllBusy's.
			refusalsCarryRetryAfter(t, false, bm.instances()...)
			bm.noRowPaused(t)
		})
	}
}

// An instance without an engine of its own in front of A, B and C (an
// ingress, a router; rows D→A, D→B, D→C of equal priority, egress local):
// with every engine busy each request ends with D's peer-busy refusal —
// every row it may ask answered busy —, and its Retry-After is the one the
// peers' answers named over the wire, carried through the walk; no engine
// runs, no row of D is paused, the busy peers carry the busy hint.
func TestBusyMeshRelayAllBusy(t *testing.T) {
	bm := newBusyMesh(t, Options{}, false, auth.KindCtxPeer, direct)
	d := bm.m.BalancedInstance("D")
	d.Consumer(busyClient, auth.KindApp, "credentials")
	for _, to := range bm.instances() {
		d.CtxRowVia(to, false, auth.KindCtxPeer, "")
		to.Occupy(t)
	}
	const n = 12
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	res := make([]sendResult, n)
	var wg sync.WaitGroup
	for k := range res {
		wg.Add(1)
		go func(k int) {
			defer wg.Done()
			res[k] = bm.m.SendCtx(ctx, d, busyClient)
		}(k)
	}
	wg.Wait()
	for k, r := range res {
		if r.err != nil || r.status != http.StatusTooManyRequests || r.retryAfter != ownDoorRetryAfter {
			t.Errorf("request %d at D: status %d, Retry-After %q, err %v — want 429 with the peers' %s", k, r.status, r.retryAfter, r.err, ownDoorRetryAfter)
		}
	}
	refusalsCarryRetryAfter(t, true, d)
	if bm.engineHits() != 0 {
		t.Fatalf("%d engine runs with every engine busy", bm.engineHits())
	}
	busy := 0
	for _, s := range d.Pool.Status() {
		if s.EffectiveState != "active" || s.ConsecutiveFails != 0 || s.CooldownRemaining != 0 {
			t.Errorf("D row %s after the run: %+v — want no pause", s.Name, s)
		}
		if s.BusyRemaining > 0 {
			busy++
		}
	}
	if busy == 0 {
		t.Error("no row of D carries a busy hint after every peer answered busy")
	}
}

// One engine free (C's): every request that reaches it runs there exactly
// once — the runs equal the 200 answers —, the rest ends with 429 or 508.
func TestBusyMeshOneFreeEngineRunsOnce(t *testing.T) {
	bm := newBusyMesh(t, Options{}, true, auth.KindCtxPeer, direct)
	bm.a.Occupy(t)
	bm.b.Occupy(t)
	const n = 30
	res := bm.fire(t, n, 30*time.Second)
	ok := 0
	for k, r := range res {
		switch {
		case r.err != nil:
			t.Fatalf("request %d did not end: %v", k, r.err)
		case r.status == http.StatusOK:
			ok++
		case r.status != http.StatusTooManyRequests && r.status != http.StatusLoopDetected:
			t.Errorf("request %d ended with %d", k, r.status)
		}
	}
	t.Logf("served %d of %d, engine runs A %d B %d C %d", ok, n, bm.engines["A"].Hits(), bm.engines["B"].Hits(), bm.engines["C"].Hits())
	if got := bm.engineHits(); got != int64(ok) {
		t.Fatalf("%d engine runs for %d answers 200 — a request ran more than once or a run was lost", got, ok)
	}
	if bm.engines["A"].Hits() != 0 || bm.engines["B"].Hits() != 0 {
		t.Fatal("a busy engine ran a request")
	}
	if ok == 0 {
		t.Fatal("no request reached the free engine")
	}
	bm.noRowPaused(t)
}

// An instance's in-house walk (B's own pipeline, no ingress, no chain
// filter) with every engine busy: the peer-busy refusal — a rejection, a
// Retry-After — and no pause.
func TestBusyMeshOriginateAllBusy(t *testing.T) {
	bm := newBusyMesh(t, Options{}, true, auth.KindCtxPeer, direct)
	for _, i := range bm.instances() {
		i.Occupy(t)
	}
	var wg sync.WaitGroup
	errs := make([]error, 12)
	for k := range errs {
		wg.Add(1)
		go func(k int) {
			defer wg.Done()
			errs[k] = bm.m.Originate(context.Background(), bm.instances()[k%3], Origin{}).Err
		}(k)
	}
	wg.Wait()
	for k, err := range errs {
		// A refusal for capacity: the peer-busy refusal, or the group's own
		// busy engine at the non-blocking door after it (the mesh's walks
		// take the /v1 doors; an in-house walk of ctxd waits there).
		if !llm.IsAdmissionError(err) || (!dispatch.IsRejection(err) && !errors.Is(err, dispatch.ErrWouldBlock) && !errors.Is(err, errOverBudget)) {
			t.Errorf("originated walk %d: %v, want a refusal for capacity", k, err)
		}
	}
	if bm.engineHits() != 0 {
		t.Fatalf("%d engine runs with every engine busy", bm.engineHits())
	}
	bm.noRowPaused(t)
}

// A row of A that leads back to A itself: its first call meets A's loop
// guard (508 echoing A's token), the row leaves A's chains (self-loop mark),
// and the next request does not take it again.
func TestBusyMeshSelfRowLeavesTheChain(t *testing.T) {
	m := New(t, Options{})
	a := m.BalancedInstance("A")
	eng := m.Leaf("A-engine", http.StatusOK)
	a.Engine(eng)
	a.CtxRowVia(a, true, auth.KindCtxPeer, "")
	a.Occupy(t) // the engine busy: the group's choice takes the self row first
	before := a.Hits()
	r := m.Originate(context.Background(), a, Origin{})
	if a.Hits() != before+1 {
		t.Fatalf("first walk: %d calls to A, want the one call over the self row", a.Hits()-before)
	}
	var st []string
	for _, s := range a.Pool.Status() {
		if s.SelfLoopRemaining > 0 {
			st = append(st, s.Name)
		}
	}
	if len(st) != 1 || st[0] != "ctx:A->A" {
		t.Fatalf("self-loop marks %v after a 508 with A's own token (walk %v), want [ctx:A->A]", st, r.Err)
	}
	before = a.Hits()
	_ = m.Originate(context.Background(), a, Origin{})
	if a.Hits() != before {
		t.Fatalf("second walk called A over the marked self row (%d calls)", a.Hits()-before)
	}
}

// Behind proxies that strip every Ctx- header the loop guard sees no chain.
// What still bounds the hand-on: (1) a ctx-peer request without Ctx-Path is
// served as Ctx-Egress: local (PeerIngress step 6) — the receiver hands it
// on nowhere; (2) for an app key (transit) nothing in the headers — a slot
// cap on the ctx rows (`slots`, a duty for a ctx row with a background role)
// ends the circle at the first instance it passes twice; (3) without one,
// only the outermost attempt timeout (the disconnect cascade) ends it.
//
// The two bounded cases hold each request's end as well as its hops (#655,
// point 8): every request ends — no transport error, no client deadline —
// with the refusal for capacity of the busy mesh (429 with a Retry-After)
// after at most the bound of proxied calls, and the first one, on a mesh
// without busy hints, after at least one (its entry's group takes the free
// ctx row before the busy engine; a later request may be refused at its
// entry while a busy answer of the first still holds its rows). A request
// refused before any proxy saw it, or one that died on the way, no longer
// passes as a short one.
func TestBusyMeshHeaderStrippingProxy(t *testing.T) {
	// run sends one request at a time to A, B and C: each request's answer,
	// the proxied calls it caused on its own, and the longest it took.
	run := func(t *testing.T, kind auth.ConsumerKind, ctxSlots int, opt Options) ([]sendResult, []int64, time.Duration) {
		t.Helper()
		var proxyHits []func() int64
		via := func(m *Mesh, _, to *Instance) string {
			u, h := m.StripProxy(t, to)
			proxyHits = append(proxyHits, h.Load)
			return u
		}
		bm := newBusyMesh(t, opt, true, kind, via)
		for _, i := range bm.instances() {
			i.Occupy(t)
			if ctxSlots > 0 {
				for _, r := range i.rowsOf() {
					i.SetSlots(t, r.Host, ctxSlots)
				}
			}
		}
		proxied := func() int64 {
			var n int64
			for _, h := range proxyHits {
				n += h()
			}
			return n
		}
		var res []sendResult
		var hops []int64
		var longest time.Duration
		for k := 0; k < 3; k++ {
			ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
			start, before := time.Now(), proxied()
			res = append(res, bm.m.SendCtx(ctx, bm.instances()[k], busyClient))
			longest = max(longest, time.Since(start))
			hops = append(hops, proxied()-before)
			cancel()
		}
		return res, hops, longest
	}
	// refusedAfterHops: every request ended with 429 and a Retry-After after
	// at most most proxied calls of its own, the first after at least one.
	refusedAfterHops := func(t *testing.T, res []sendResult, hops []int64, most int64) {
		t.Helper()
		for k, r := range res {
			switch {
			case r.err != nil:
				t.Errorf("request %d did not end: %v", k, r.err)
			case r.status != http.StatusTooManyRequests || r.retryAfter == "":
				t.Errorf("request %d ended with %d (Retry-After %q), want the refusal for capacity: 429 with a Retry-After", k, r.status, r.retryAfter)
			}
			if hops[k] > most {
				t.Errorf("request %d caused %d proxied calls, want at most %d", k, hops[k], most)
			}
		}
		if hops[0] < 1 {
			t.Error("the first request caused no proxied call: on a mesh without busy hints it never left its entry")
		}
	}
	t.Run("peer keys: pathless peer is egress local", func(t *testing.T) {
		res, hops, _ := run(t, auth.KindCtxPeer, 0, Options{})
		t.Logf("peer keys behind stripping proxies: proxied hops per request %v, answers %+v", hops, res)
		// At most one per ctx row of the entry: the receiver serves a
		// pathless peer egress local and hands it on nowhere.
		refusedAfterHops(t, res, hops, 3)
	})
	t.Run("app keys with slots on the ctx rows", func(t *testing.T) {
		res, hops, _ := run(t, auth.KindApp, 1, Options{})
		t.Logf("app keys, slots 1 on every ctx row: proxied hops per request %v, answers %+v", hops, res)
		// Each instance passes a request on over a row whose one slot it
		// holds; the circle ends at the first instance it reaches twice —
		// at most the 4 rows of the mesh.
		refusedAfterHops(t, res, hops, 4)
	})
	t.Run("app keys without a cap: only the attempt timeout", func(t *testing.T) {
		// Nothing in the headers bounds the circle: the count of proxied
		// calls is how many fit into the entry's attempt timeout (measured
		// 2 370–3 368 for 3 requests, against 2 860–3 924 with busy as a
		// stop; an independent run 1 564–3 099 against 1 334–3 122 — no
		// measurable widening by busy failover). What the test holds is
		// the bound itself: every request ends within the timeouts of its
		// entry walk — the first, which starts the circle, with the
		// timeout of its attempt (a STOP: the mesh's 503; /v1 answers
		// upstream_timeout), the later ones refused for capacity (429)
		// while the circle's busy answers still mark the rows.
		const attempt = time.Second
		res, hops, longest := run(t, auth.KindApp, 0, Options{AttemptTimeout: attempt})
		t.Logf("app keys, no cap, attempt timeout 1s: proxied hops per request %v in at most %v each, answers %+v", hops, longest, res)
		for k, r := range res {
			switch {
			case r.err != nil:
				t.Fatalf("request %d did not end: %v", k, r.err)
			case r.status != http.StatusTooManyRequests && r.status != http.StatusLoopDetected && r.status != http.StatusServiceUnavailable:
				t.Errorf("request %d ended with %d, want 429, 508 or the timeout's 503", k, r.status)
			}
		}
		// The entry walk has at most its three rows (engine, two ctx rows),
		// each attempt bounded by the attempt timeout; slack for -race.
		if bound := 3*attempt + 5*time.Second; longest > bound {
			t.Errorf("a request took %v, want at most %v: the attempt timeout did not end the circle", longest, bound)
		}
	})
}
