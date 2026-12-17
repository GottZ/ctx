package llm

// Busy failover on the chat walk and the gateway walk (design/04 §4.4,
// E-04-12, wave F-W10): a ctx peer's busy answer moves the walk on to the
// rows the busy rule keeps, never into a cloud without
// federation.busy_failover=any, never past the peers for background work;
// with nothing left the walk ends with the peer-busy refusal — and a busy
// answer is no failure of its row.

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/dispatch"
	"github.com/GottZ/ctx/internal/failover"
	"github.com/GottZ/ctx/internal/httpx"
)

func busyPeerAnswer(retryAfter time.Duration) error {
	return &httpx.StatusError{Code: 429, Body: `{"error":{"type":"rate_limit_error","code":"server_busy","message":"The server is busy."}}`, RetryAfter: retryAfter}
}

func chatRow(name string, prio int, class, locality string) backends.Backend {
	return backends.Backend{ID: name, Name: name, Host: "http://" + name + ":1", Trust: backends.TrustFull, Enabled: true,
		Roles: []string{"chat"}, Priority: prio, Scope: backends.GlobalScope, ProviderClass: class, Locality: locality,
		ModelMap: map[string]backends.ModelSpec{"default": {Model: "m"}}}
}

func withPolicy(t *testing.T, p failover.Policy) {
	t.Helper()
	failover.SetPolicySource(func() failover.Policy { return p })
	t.Cleanup(func() { failover.SetPolicySource(nil) })
}

// The measured case of the base's review: two equal rows, a ctx peer that
// answers busy and an own engine. Every request is served (0 of 40 fail,
// against 20 of 40 when busy ended the request), and after the first busy
// answer the peer gets no new load until its Retry-After ran out.
func TestChatChainViaGoesOnAfterABusyPeer(t *testing.T) {
	pool := backends.NewPool(nil, nil)
	pool.SeedSnapshotForTest([]backends.Backend{
		chatRow("peer", 80, backends.ProviderCtx, backends.LocalityLAN),
		chatRow("own", 80, backends.ProviderLlamaCpp, backends.LocalityLocal),
	})
	d := slotDispatcher(t, 4, "http://peer:1", "http://own:1")
	adm := Admission{Admitter: d, Class: dispatch.ClassInteractive}
	var peerHits, ownHits atomic.Int32
	call := func(_ context.Context, b backends.Backend, _, _ string, _ Options, _ time.Duration) (*ChatResponse, error) {
		if b.Name == "peer" {
			peerHits.Add(1)
			return nil, busyPeerAnswer(30 * time.Second)
		}
		ownHits.Add(1)
		return &ChatResponse{}, nil
	}
	failed := 0
	for i := 0; i < 40; i++ {
		chain, err := pool.Chain("chat", backends.SensPublic, "")
		if err != nil {
			t.Fatal(err)
		}
		if _, _, _, err := ChatChainVia(context.Background(), call, chain, "chat", "s", "u", Options{}, time.Minute, PoolReporter(pool), adm); err != nil {
			failed++
		}
	}
	if failed != 0 {
		t.Fatalf("%d of 40 requests failed with a free equal row next to the busy peer", failed)
	}
	if peerHits.Load() > 1 {
		t.Fatalf("the busy peer got %d requests, want at most the one that found it busy (its Retry-After keeps load off it)", peerHits.Load())
	}
	for _, s := range pool.Status() {
		if s.ConsecutiveFails != 0 || s.EffectiveState != "active" {
			t.Fatalf("row %s after busy answers: %+v — busy is no failure", s.Name, s)
		}
	}
}

// Every peer busy: the peer-busy refusal with the smallest Retry-After,
// and nothing of the rest is tried that the policy does not allow —
// interactive under ctx and background under any stop at the peers, a
// person under local reaches the own engine, the cloud only under any.
func TestChatChainViaBusyRuleOverTheRest(t *testing.T) {
	chain := []backends.Backend{
		chatRow("peer-a", 80, backends.ProviderCtx, backends.LocalityLAN),
		chatRow("peer-b", 70, backends.ProviderCtx, backends.LocalityExternal),
		chatRow("own", 60, backends.ProviderLlamaCpp, backends.LocalityLocal),
		chatRow("cloud", 50, backends.ProviderOpenRouter, backends.LocalityExternal),
	}
	for i := range chain {
		chain[i].Route.Pooled = true
	}
	for _, tc := range []struct {
		name   string
		policy failover.Policy
		class  dispatch.Class
		served string // "" = the peer-busy refusal
		tried  []string
	}{
		{"interactive ctx", failover.PolicyCtx, dispatch.ClassInteractive, "", []string{"peer-a", "peer-b"}},
		{"interactive local", failover.PolicyLocal, dispatch.ClassInteractive, "own", []string{"peer-a", "peer-b", "own"}},
		{"background any", failover.PolicyAny, dispatch.ClassBackground, "", []string{"peer-a", "peer-b"}},
		{"interactive any", failover.PolicyAny, dispatch.ClassInteractive, "own", []string{"peer-a", "peer-b", "own"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			withPolicy(t, tc.policy)
			var mu sync.Mutex
			var tried []string
			reported := map[string]backends.ErrClass{}
			report := func(id string, c backends.ErrClass, _ time.Duration) {
				mu.Lock()
				reported[id] = c
				mu.Unlock()
			}
			call := func(_ context.Context, b backends.Backend, _, _ string, _ Options, _ time.Duration) (*ChatResponse, error) {
				mu.Lock()
				tried = append(tried, b.Name)
				mu.Unlock()
				switch b.Name {
				case "peer-a":
					return nil, busyPeerAnswer(9 * time.Second)
				case "peer-b":
					return nil, busyPeerAnswer(4 * time.Second)
				}
				return &ChatResponse{}, nil
			}
			adm := Admission{Admitter: passThrough(t), Class: tc.class}
			_, served, _, err := ChatChainVia(context.Background(), call, chain, "chat", "s", "u", Options{}, time.Minute, report, adm)
			if got := names(tried); got != names(tc.tried) {
				t.Fatalf("tried %v, want %v", tried, tc.tried)
			}
			if tc.served != "" {
				if err != nil || served == nil || served.Name != tc.served {
					t.Fatalf("served %v, err %v — want %s", served, err, tc.served)
				}
				return
			}
			var re *dispatch.RejectionError
			if !IsAdmissionError(err) || !errors.Is(err, dispatch.ErrPeerBusy) || !errors.As(err, &re) || re.RetryAfter != 4*time.Second {
				t.Fatalf("err %v: want the peer-busy refusal with the smallest Retry-After 4s", err)
			}
			for id, c := range reported {
				if c == backends.ClassBusy {
					continue // the busy hint (no failure, see TestBusyAnswerIsAHintNotAFailure)
				}
				t.Errorf("row %s reported %s", id, c)
			}
		})
	}
}

// The gateway walk: after a busy peer the next peer serves, through the
// non-blocking Next door; every peer busy ends with the refusal.
func TestWalkChainGoesOnAfterABusyPeer(t *testing.T) {
	withPolicy(t, failover.PolicyCtx)
	chain := []backends.Backend{
		chatRow("peer-a", 80, backends.ProviderCtx, backends.LocalityLAN),
		chatRow("peer-b", 70, backends.ProviderCtx, backends.LocalityLAN),
		chatRow("cloud", 50, backends.ProviderOpenRouter, backends.LocalityExternal),
	}
	adm := Admission{Admitter: passThrough(t), Class: dispatch.ClassBackground}
	rules := WalkRules{AllowedClasses: []dispatch.Class{dispatch.ClassBackground}}
	busy := map[string]bool{"peer-a": true}
	var tried []string
	attempt := func(_ context.Context, b *backends.Backend, _ *dispatch.Lease, _ time.Duration) (dispatch.Usage, bool, error) {
		tried = append(tried, b.Name)
		if busy[b.Name] {
			return dispatch.Usage{}, false, busyPeerAnswer(2 * time.Second)
		}
		return dispatch.Usage{}, false, nil
	}
	served, _, err := WalkChain(context.Background(), chain, "chat", stepAcquirer{adm}, nil, rules, attempt)
	if err != nil || served == nil || served.Name != "peer-b" {
		t.Fatalf("served %v, err %v, tried %v — want peer-b after the busy peer-a", served, err, tried)
	}
	busy["peer-b"] = true
	tried = nil
	_, _, err = WalkChain(context.Background(), chain, "chat", stepAcquirer{adm}, nil, rules, attempt)
	if !errors.Is(err, dispatch.ErrPeerBusy) || names(tried) != "peer-a,peer-b" {
		t.Fatalf("every peer busy: err %v, tried %v — want the refusal after peer-a, peer-b and no cloud", err, tried)
	}
}

// A walk that met a busy peer and has no row left ends with the peer-busy
// refusal, whatever else failed on the way and in whichever order — on the
// chat walk and on the gateway walk alike (the second review of F-W10: with
// a gateway failure before the busy answer the walk ended with the busy
// answer as its own error, after it with the gateway's; the web chat showed
// "busy, not retryable" or "gateway").
func TestWalkersEndWithTheRefusalAfterABusyPeerWhateverElseFailed(t *testing.T) {
	withPolicy(t, failover.PolicyCtx)
	gateway := &httpx.StatusError{Code: 503}
	for _, order := range [][2]string{{"gateway", "busy"}, {"busy", "gateway"}} {
		chain := []backends.Backend{
			chatRow("peer-a", 80, backends.ProviderCtx, backends.LocalityLAN),
			chatRow("peer-b", 70, backends.ProviderCtx, backends.LocalityLAN),
		}
		answer := map[string]error{"peer-a": gateway, "peer-b": busyPeerAnswer(3 * time.Second)}
		if order[0] == "busy" {
			answer = map[string]error{"peer-a": busyPeerAnswer(3 * time.Second), "peer-b": gateway}
		}
		call := func(_ context.Context, b backends.Backend, _, _ string, _ Options, _ time.Duration) (*ChatResponse, error) {
			return nil, answer[b.Name]
		}
		adm := Admission{Admitter: slotDispatcher(t, 4, "http://peer-a:1", "http://peer-b:1"), Class: dispatch.ClassInteractive}
		_, _, _, err := ChatChainVia(context.Background(), call, chain, "chat", "s", "u", Options{}, time.Minute, nil, adm)
		var re *dispatch.RejectionError
		if !IsAdmissionError(err) || !errors.Is(err, dispatch.ErrPeerBusy) || !errors.As(err, &re) || re.RetryAfter != 3*time.Second {
			t.Errorf("chat walk, %s then %s: %v — want the peer-busy refusal with the peer's 3s", order[0], order[1], err)
		}
		attempt := func(_ context.Context, b *backends.Backend, _ *dispatch.Lease, _ time.Duration) (dispatch.Usage, bool, error) {
			return dispatch.Usage{}, false, answer[b.Name]
		}
		rules := WalkRules{AllowedClasses: []dispatch.Class{dispatch.ClassBackground}}
		_, _, err = WalkChain(context.Background(), chain, "chat", stepAcquirer{Admission{Admitter: passThrough(t), Class: dispatch.ClassBackground}}, nil, rules, attempt)
		if !IsAdmissionError(err) || !errors.Is(err, dispatch.ErrPeerBusy) {
			t.Errorf("gateway walk, %s then %s: %v — want the peer-busy refusal", order[0], order[1], err)
		}
	}
}

// passThrough is a dispatcher without a policy: every acquire is admitted at once.
func passThrough(t *testing.T) *dispatch.Dispatcher {
	t.Helper()
	d := dispatch.New(nil, dispatch.DefaultSettings())
	t.Cleanup(d.Close)
	return d
}

func names(s []string) string {
	out := ""
	for i, n := range s {
		if i > 0 {
			out += ","
		}
		out += n
	}
	return out
}
