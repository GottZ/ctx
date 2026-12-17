package llm

// Equal-priority balance on the chat walk (balance.md).

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/dispatch"
)

func slotDispatcher(t *testing.T, slots int, hosts ...string) *dispatch.Dispatcher {
	t.Helper()
	d := dispatch.New(nil, dispatch.DefaultSettings())
	t.Cleanup(d.Close)
	p := dispatch.Policy{Targets: map[string]dispatch.TargetPolicy{}}
	for _, h := range hosts {
		o, err := dispatch.NormalizeOrigin(h)
		if err != nil {
			t.Fatal(err)
		}
		p.Targets[o] = dispatch.TargetPolicy{Slots: slots}
	}
	d.UpdatePolicy(p)
	return d
}

func prioRow(name, host string, prio int) backends.Backend {
	b := admissionBackend(name, host)
	b.Priority = prio
	b.Route.Pooled = true // as Pool.Chain hands it out
	return b
}

// A held row does not hold the next request while its equal peer is free,
// and the walk leaves the caller's chain as it was.
func TestChatChainViaSpreadsOverEqualRows(t *testing.T) {
	d := slotDispatcher(t, 1, "http://row-a:1", "http://row-b:1")
	adm := Admission{Admitter: d, Class: dispatch.ClassBackground}
	chain := []backends.Backend{prioRow("a", "http://row-a:1", 80), prioRow("b", "http://row-b:1", 80)}

	release := make(chan struct{})
	var mu sync.Mutex
	served := map[string]int{}
	call := func(_ context.Context, b backends.Backend, _, _ string, _ Options, _ time.Duration) (*ChatResponse, error) {
		mu.Lock()
		served[b.Name]++
		mu.Unlock()
		return &ChatResponse{}, nil
	}
	hold := func(ctx context.Context, b backends.Backend, s, u string, o Options, to time.Duration) (*ChatResponse, error) {
		<-release
		return call(ctx, b, s, u, o, to)
	}
	first := make(chan error, 1)
	go func() {
		_, _, _, err := ChatChainVia(context.Background(), hold, chain, "chat", "s", "u", Options{}, time.Minute, nil, adm)
		first <- err
	}()
	waitHeld := func() bool {
		n := 0
		for _, ts := range d.Snapshot().Targets {
			n += ts.Held
		}
		return n == 1
	}
	deadline := time.Now().Add(3 * time.Second)
	for !waitHeld() {
		if time.Now().After(deadline) {
			t.Fatal("first request never admitted")
		}
		time.Sleep(2 * time.Millisecond)
	}
	ctx2, cancel2 := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel2()
	_, srv, _, err := ChatChainVia(ctx2, call, chain, "chat", "s", "u", Options{}, time.Minute, nil, adm)
	if err != nil {
		close(release)
		t.Fatalf("second request waited on the busy row while its peer was free: %v", err)
	}
	close(release)
	if err := <-first; err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if served["a"] != 1 || served["b"] != 1 {
		t.Fatalf("served = %v, want one each", served)
	}
	if srv == nil || chain[0].Name != "a" || chain[1].Name != "b" {
		t.Fatalf("served %v; caller chain %s,%s", srv, chain[0].Name, chain[1].Name)
	}
}

// Each candidate carries its own row's timeout as the deadline hint.
func TestChatChainViaCandidatesCarryTheirOwnTimeout(t *testing.T) {
	rec := newRecordingAnyAdmitter(t)
	adm := Admission{Admitter: rec, Class: dispatch.ClassBackground}
	a := prioRow("a", "http://row-a:1", 80)
	b := prioRow("b", "http://row-b:1", 80)
	a.Timeouts = map[string]int{"chat": 7}
	b.Timeouts = map[string]int{"chat": 9}
	call := func(context.Context, backends.Backend, string, string, Options, time.Duration) (*ChatResponse, error) {
		return &ChatResponse{}, nil
	}
	if _, _, _, err := ChatChainVia(context.Background(), call, []backends.Backend{a, b}, "chat", "s", "u", Options{}, time.Minute, nil, adm); err != nil {
		t.Fatal(err)
	}
	got := rec.anyCalls()
	if len(got) != 1 || len(got[0]) != 2 {
		t.Fatalf("AcquireAny calls = %v, want one over two candidates", got)
	}
	if got[0][0].Request.DeadlineIn != 7*time.Second || got[0][1].Request.DeadlineIn != 9*time.Second {
		t.Fatalf("deadlines = %v / %v, want 7s / 9s", got[0][0].Request.DeadlineIn, got[0][1].Request.DeadlineIn)
	}
}

// An affinity key homes a series on one row while it has room.
func TestChatChainViaAffinityKeepsTheHome(t *testing.T) {
	d := slotDispatcher(t, 4, "http://row-a:1", "http://row-b:1")
	adm := Admission{Admitter: d, Class: dispatch.ClassBackground}
	chain := []backends.Backend{prioRow("a", "http://row-a:1", 80), prioRow("b", "http://row-b:1", 80)}
	served := map[string]int{}
	call := func(_ context.Context, b backends.Backend, _, _ string, _ Options, _ time.Duration) (*ChatResponse, error) {
		served[b.Name]++
		return &ChatResponse{}, nil
	}
	ctx := backends.WithAffinity(context.Background(), "series-1")
	for i := 0; i < 10; i++ {
		if _, _, _, err := ChatChainVia(ctx, call, chain, "chat", "s", "u", Options{}, time.Minute, nil, adm); err != nil {
			t.Fatal(err)
		}
	}
	if len(served) != 1 {
		t.Fatalf("an affinity series was spread: %v", served)
	}
}

// recordingAnyAdmitter records the candidate lists of AcquireAny.
type recordingAnyAdmitter struct {
	d   *dispatch.Dispatcher
	mu  sync.Mutex
	any [][]dispatch.Candidate
}

func newRecordingAnyAdmitter(t *testing.T) *recordingAnyAdmitter {
	t.Helper()
	d := dispatch.New(nil, dispatch.DefaultSettings())
	t.Cleanup(d.Close)
	return &recordingAnyAdmitter{d: d}
}

func (r *recordingAnyAdmitter) Acquire(ctx context.Context, req dispatch.Request) (*dispatch.Lease, context.Context, error) {
	return r.d.Acquire(ctx, req)
}

func (r *recordingAnyAdmitter) AcquireAny(ctx context.Context, cands []dispatch.Candidate) (int, *dispatch.Lease, context.Context, error) {
	r.mu.Lock()
	r.any = append(r.any, append([]dispatch.Candidate(nil), cands...))
	r.mu.Unlock()
	return r.d.AcquireAny(ctx, cands)
}

func (r *recordingAnyAdmitter) anyCalls() [][]dispatch.Candidate {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([][]dispatch.Candidate(nil), r.any...)
}
