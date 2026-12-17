package backends

import (
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/dispatch"
	"github.com/GottZ/ctx/internal/failover"
	"github.com/GottZ/ctx/internal/httpx"
)

// Busy failover (design/04 §4.4 AfterBusy, E-04-12, wave F-W10): after a
// busy answer the rest of a walk keeps what failover.Policy allows — the
// peers always, the own engines for an urgent walk under local, the far rows
// under any —, the busy row's own group stays except its far rows, a busy
// answer is no failure of the row, and its Retry-After keeps load off it
// while an equal row is free.

func busyRow(id string, prio int, class, locality, model string) Backend {
	return Backend{ID: id, Name: id, Host: "http://" + id + ":1", Trust: TrustFull, Roles: []string{RoleChat}, Priority: prio,
		Enabled: true, Scope: GlobalScope, ProviderClass: class, Locality: locality,
		ModelMap: map[string]ModelSpec{"default": {Model: model}}, Route: RouteMark{Pooled: true}}
}

// Rows below the busy one's priority: what each policy keeps, for a person
// and for background work.
func TestAfterBusyKeepsWhatThePolicyAllows(t *testing.T) {
	chain := []Backend{
		busyRow("peer-a", 80, ProviderCtx, LocalityLAN, "m"),
		busyRow("own", 70, ProviderLlamaCpp, LocalityLocal, "m"),
		busyRow("peer-b", 60, ProviderCtx, LocalityExternal, "m"),
		busyRow("lan", 55, ProviderGeneric, LocalityLAN, "m"),
		busyRow("cloud", 50, ProviderOpenRouter, LocalityExternal, "m"),
		busyRow("odd", 40, ProviderGeneric, "somewhere", "m"),
	}
	for _, tc := range []struct {
		policy failover.Policy
		urgent bool
		want   []string
	}{
		{failover.PolicyCtx, true, []string{"peer-a", "peer-b"}},
		{failover.PolicyLocal, true, []string{"peer-a", "own", "peer-b", "lan"}},
		{failover.PolicyAny, true, []string{"peer-a", "own", "peer-b", "lan", "cloud", "odd"}},
		// Background work goes on to the peers only, whatever the policy.
		{failover.PolicyCtx, false, []string{"peer-a", "peer-b"}},
		{failover.PolicyLocal, false, []string{"peer-a", "peer-b"}},
		{failover.PolicyAny, false, []string{"peer-a", "peer-b"}},
	} {
		got := names(AfterBusy(chain, 0, RoleChat, tc.policy, tc.urgent))
		if !slices.Equal(got, tc.want) {
			t.Errorf("policy %s urgent %v: rest %v, want %v", tc.policy, tc.urgent, got, tc.want)
		}
	}
	if got := names(chain); len(got) != 6 || got[1] != "own" {
		t.Fatalf("AfterBusy wrote its input: %v", got)
	}
}

// The busy row's group (same priority, model and scope): its own engines and
// peers stay for every walk — they shared the load before the answer —, a
// cloud member only as the policy allows; another model at the same priority
// is no member and follows the policy.
func TestAfterBusyKeepsTheGroupButNoCloud(t *testing.T) {
	chain := []Backend{
		busyRow("peer", 80, ProviderCtx, LocalityLAN, "m"),
		busyRow("own", 80, ProviderLlamaCpp, LocalityLocal, "m"),
		busyRow("cloud", 80, ProviderOpenRouter, LocalityExternal, "m"),
		busyRow("own-other-model", 80, ProviderLlamaCpp, LocalityLocal, "x"),
		busyRow("own-lower", 70, ProviderLlamaCpp, LocalityLocal, "m"),
	}
	for _, tc := range []struct {
		policy failover.Policy
		urgent bool
		want   []string
	}{
		{failover.PolicyCtx, true, []string{"peer", "own"}},
		{failover.PolicyCtx, false, []string{"peer", "own"}},
		{failover.PolicyLocal, true, []string{"peer", "own", "own-other-model", "own-lower"}},
		{failover.PolicyAny, true, []string{"peer", "own", "cloud", "own-other-model", "own-lower"}},
		{failover.PolicyAny, false, []string{"peer", "own"}},
	} {
		got := names(AfterBusy(chain, 0, RoleChat, tc.policy, tc.urgent))
		if !slices.Equal(got, tc.want) {
			t.Errorf("policy %s urgent %v: rest %v, want %v", tc.policy, tc.urgent, got, tc.want)
		}
	}
}

func busyAnswer(retryAfter time.Duration) error {
	return &httpx.StatusError{Code: 429, Body: `{"error":{"type":"rate_limit_error","code":"server_busy","message":"m"}}`, RetryAfter: retryAfter}
}

// Onward: after busy the walk goes on over what the rule keeps; with nothing
// kept it runs out and ends with the peer-busy refusal — an admission error,
// a rejection, the smallest busy hint of the peers (here: their Retry-After).
func TestOnwardAfterBusy(t *testing.T) {
	failover.SetPolicySource(nil) // the default: ctx
	chain := []Backend{
		busyRow("peer-a", 80, ProviderCtx, LocalityLAN, "m"),
		busyRow("peer-b", 70, ProviderCtx, LocalityLAN, "m"),
		busyRow("own", 60, ProviderLlamaCpp, LocalityLocal, "m"),
	}
	on := NewOnward(RoleChat, dispatch.ClassInteractive)
	next, stop := on.After(chain, 0, Classify(busyAnswer(7*time.Second), ProviderCtx), busyAnswer(7*time.Second))
	if stop != nil || !slices.Equal(names(next), []string{"peer-a", "peer-b"}) {
		t.Fatalf("after the first busy peer: rest %v, stop %v — want [peer-a peer-b], go on", names(next), stop)
	}
	next, stop = on.After(next, 1, Classify(busyAnswer(3*time.Second), ProviderCtx), busyAnswer(3*time.Second))
	if stop != nil || len(next) != 2 {
		t.Fatalf("every peer busy, nothing kept: rest %v, stop %v — want the walk to run out (no rest, no stop)", names(next), stop)
	}
	stop = on.Exhausted(errors.New("walker's own error"))
	var ae *dispatch.AdmissionError
	var re *dispatch.RejectionError
	switch {
	case !errors.As(stop, &ae) || !errors.Is(stop, dispatch.ErrPeerBusy) || !dispatch.IsRejection(stop):
		t.Fatalf("stop %v: want an admission error, a rejection, ErrPeerBusy", stop)
	case !errors.As(stop, &re) || re.RetryAfter != 3*time.Second:
		t.Fatalf("stop %v: Retry-After %v, want the peers' smallest (3s)", stop, re)
	case ae.Backend != "peer-b":
		t.Fatalf("refusal names %q, want the last busy row peer-b", ae.Backend)
	}
	// A STOP class stays a STOP with its own error.
	fault := &httpx.StatusError{Code: 500}
	if _, stop := NewOnward(RoleChat, dispatch.ClassInteractive).After(chain, 0, ClassServerFault, fault); !errors.Is(stop, fault) {
		t.Fatalf("server fault: stop %v, want the error itself", stop)
	}
	// A walk that ran out after a busy answer is refused as busy, a gateway
	// failure among its answers or not; one without a busy answer keeps its
	// own error.
	on = NewOnward(RoleChat, dispatch.ClassBackground)
	_, _ = on.After(chain, 0, ClassBusy, busyAnswer(0))
	own := errors.New("walker's own error")
	if err := on.Exhausted(own); !errors.Is(err, dispatch.ErrPeerBusy) {
		t.Fatalf("busy then out of rows: %v, want the peer-busy refusal", err)
	}
	_, _ = on.After(chain, 1, ClassGateway, &httpx.StatusError{Code: 503})
	if err := on.Exhausted(own); !errors.Is(err, dispatch.ErrPeerBusy) {
		t.Fatalf("a gateway failure after the busy answer: %v, want the peer-busy refusal", err)
	}
	none := NewOnward(RoleChat, dispatch.ClassBackground)
	_, _ = none.After(chain, 0, ClassGateway, &httpx.StatusError{Code: 503})
	if err := none.Exhausted(own); !errors.Is(err, own) {
		t.Fatalf("no busy answer: %v, want the walker's own error", err)
	}
}

// The refusal's Retry-After is the busy hint the pool keeps for the peers
// (busyHintFor): when the first of them takes load again. A peer that named
// none counts with the 5 s the pool holds it out, one that named an hour
// with the 5-minute cap — the 429 always says when to come back (the review
// of F-W10, finding 9: without a Retry-After of the peers it said nothing).
func TestOnwardRefusalRetryAfterIsTheBusyHint(t *testing.T) {
	failover.SetPolicySource(nil)
	a, b := busyRow("peer-a", 80, ProviderCtx, LocalityLAN, "m"), busyRow("peer-b", 70, ProviderCtx, LocalityLAN, "m")
	for _, tc := range []struct {
		name   string
		ra, rb time.Duration
		want   time.Duration
	}{
		{"none named", 0, 0, busyHintDefault},
		{"one named 30 s, one none", 30 * time.Second, 0, busyHintDefault},
		{"both named", 30 * time.Second, 3 * time.Second, 3 * time.Second},
		{"an hour", time.Hour, time.Hour, busyHintCap},
	} {
		err := walkOutcomes(NewOnward(RoleChat, dispatch.ClassInteractive), []Backend{a, b},
			map[string]error{"peer-a": busyAnswer(tc.ra), "peer-b": busyAnswer(tc.rb)}, errors.New("own"))
		var re *dispatch.RejectionError
		if !errors.Is(err, dispatch.ErrPeerBusy) || !errors.As(err, &re) || re.RetryAfter != tc.want {
			got := time.Duration(-1)
			if re != nil {
				got = re.RetryAfter
			}
			t.Errorf("%s: %v (Retry-After %v), want the peer-busy refusal with %v", tc.name, err, got, tc.want)
		}
	}
}

// walkOutcomes runs a walk over chain the way every walker asks Onward —
// After on each failed attempt (stop ends the walk), Exhausted when the rows
// run out — with outcome per row name, and returns the walk's error.
func walkOutcomes(on *Onward, chain []Backend, outcome map[string]error, own error) error {
	for i := 0; i < len(chain); i++ {
		err := outcome[chain[i].Name]
		next, stop := on.After(chain, i, Classify(err, chain[i].ProviderClass), err)
		if stop != nil {
			return stop
		}
		chain = next
	}
	return on.Exhausted(own)
}

// The end of a walk does not depend on the order of its answers (the review
// of F-W10, finding 11, and its second review, N1): a walk that met a busy
// peer ends with the peer-busy refusal — with a failure about a row's health
// or a loop among its answers, before or after the busy one —, a walk
// without a busy answer with the walker's own error.
func TestOnwardEndsTheSameInEitherOrder(t *testing.T) {
	failover.SetPolicySource(nil)
	a, b := busyRow("peer-a", 80, ProviderCtx, LocalityLAN, "m"), busyRow("peer-b", 70, ProviderCtx, LocalityLAN, "m")
	own := errors.New("walker's own error")
	gateway := &httpx.StatusError{Code: 503}
	loop := &httpx.StatusError{Code: 508, Body: `{"error":{"code":"federation_loop"}}`}
	for _, tc := range []struct {
		name      string
		first     error
		second    error
		wantOwn   bool
		wantStage string
	}{
		{"gateway, then busy", gateway, busyAnswer(time.Second), false, "refusal"},
		{"busy, then gateway", busyAnswer(time.Second), gateway, false, "refusal"},
		{"loop, then busy", loop, busyAnswer(time.Second), false, "refusal"},
		{"busy, then loop", busyAnswer(time.Second), loop, false, "refusal"},
		{"gateway, then loop", gateway, loop, true, "own"},
	} {
		err := walkOutcomes(NewOnward(RoleChat, dispatch.ClassInteractive), []Backend{a, b},
			map[string]error{"peer-a": tc.first, "peer-b": tc.second}, own)
		if tc.wantOwn != errors.Is(err, own) || tc.wantOwn == errors.Is(err, dispatch.ErrPeerBusy) {
			t.Errorf("%s: the walk ended with %v, want the %s", tc.name, err, tc.wantStage)
		}
	}
}

// A busy answer is no failure of the row: no counter, no cooldown, no
// sit-out — and its Retry-After keeps new load off the row while an equal
// row is free (RouteMark.Busy, Balanced), but never makes it unreachable.
func TestBusyAnswerIsAHintNotAFailure(t *testing.T) {
	p := seedPool([]Backend{busyRow("peer", 80, ProviderCtx, LocalityLAN, "m"), busyRow("own", 80, ProviderLlamaCpp, LocalityLocal, "m")})
	p.ReportFailure("peer", ClassBusy, 2*time.Second)
	for _, s := range p.Status() {
		if s.ConsecutiveFails != 0 || s.EffectiveState != "active" || s.LastErrorClass != "" {
			t.Fatalf("row %s after a busy answer: %+v — want no failure, no cooldown, no error class", s.Name, s)
		}
	}
	chain, err := p.Chain(RoleChat, SensPublic, "")
	if err != nil {
		t.Fatal(err)
	}
	peer := slices.IndexFunc(chain, func(b Backend) bool { return b.Name == "peer" })
	if chain[peer].Route.Cooled || chain[peer].Route.SitsOut || !chain[peer].Route.Busy {
		t.Fatalf("peer route %+v, want busy only", chain[peer].Route)
	}
	members, _ := Balanced(chain, 0, RoleChat, hasModel(RoleChat), "")
	if got := namesAt(chain, members); !slices.Equal(got, []string{"own"}) {
		t.Fatalf("group while the peer is busy = %v, want [own]", got)
	}
	// Both busy: both are members again — busy never makes a row unreachable.
	p.ReportFailure("own", ClassBusy, 2*time.Second)
	chain, _ = p.Chain(RoleChat, SensPublic, "")
	members, _ = Balanced(chain, 0, RoleChat, hasModel(RoleChat), "")
	if len(members) != 2 {
		t.Fatalf("group while both are busy = %v, want both", namesAt(chain, members))
	}
}

// The hint runs out with its Retry-After (capped like the rate-limit
// cooldown), and without one it holds busyHintDefault.
func TestBusyHintRunsOut(t *testing.T) {
	if d := busyHintFor(0); d != busyHintDefault {
		t.Fatalf("hint without Retry-After = %v, want %v", d, busyHintDefault)
	}
	if d := busyHintFor(time.Hour); d != 5*time.Minute {
		t.Fatalf("hint of a 1h Retry-After = %v, want the 5-minute cap", d)
	}
	p := seedPool([]Backend{busyRow("peer", 80, ProviderCtx, LocalityLAN, "m")})
	p.ReportFailure("peer", ClassBusy, time.Millisecond)
	time.Sleep(5 * time.Millisecond)
	chain, _ := p.Chain(RoleChat, SensPublic, "")
	if chain[0].Route.Busy {
		t.Fatal("the hint outlived its Retry-After")
	}
}
