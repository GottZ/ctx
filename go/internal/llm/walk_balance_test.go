package llm

// Equal-priority balance on the gateway walk (balance.md): an Acquirer with
// the StepAcquirer doors lets the dispatcher pick among equal rows; without
// them the walk keeps its fixed order.

import (
	"context"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/dispatch"
)

// stepAcquirer is a gateway acquirer over llm.Admission with the step doors.
type stepAcquirer struct{ adm Admission }

func (s stepAcquirer) Class() dispatch.Class { return s.adm.Class }
func (s stepAcquirer) First(ctx context.Context, b *backends.Backend, role string, t time.Duration) (*dispatch.Lease, context.Context, error) {
	return s.adm.Acquire(ctx, b, role, t)
}
func (s stepAcquirer) Next(ctx context.Context, b *backends.Backend, role string, t time.Duration) (*dispatch.Lease, context.Context, error) {
	return s.adm.TryAcquire(ctx, b, role, t, AdmitOptions{})
}
func (s stepAcquirer) Continue(ctx context.Context, b *backends.Backend, role string, t time.Duration) (*dispatch.Lease, context.Context, error) {
	return s.adm.Continue(ctx, b, role, t, AdmitOptions{})
}
func (s stepAcquirer) FirstAt(ctx context.Context, chain []backends.Backend, i int, role string, usable func(*backends.Backend) bool, timeoutOf func(*backends.Backend) time.Duration) (*dispatch.Lease, context.Context, error) {
	return s.adm.AcquireWithAt(ctx, chain, i, role, usable, func(b *backends.Backend) (time.Duration, AdmitOptions) { return timeoutOf(b), AdmitOptions{} })
}
func (s stepAcquirer) NextAt(ctx context.Context, chain []backends.Backend, i int, role string, usable func(*backends.Backend) bool, timeoutOf func(*backends.Backend) time.Duration) (*dispatch.Lease, context.Context, error) {
	return s.adm.TryAcquireAt(ctx, chain, i, role, usable, func(b *backends.Backend) (time.Duration, AdmitOptions) { return timeoutOf(b), AdmitOptions{} })
}

func TestWalkChainStepAcquirerTakesTheFreeEqualRow(t *testing.T) {
	d := slotDispatcher(t, 1, "http://row-a:1", "http://row-b:1")
	adm := Admission{Admitter: d, Class: dispatch.ClassBackground}
	holder, _, err := d.Acquire(context.Background(), dispatch.Request{Target: dispatch.Target{Origin: "http://row-a:1"}, Class: dispatch.ClassBackground})
	if err != nil {
		t.Fatal(err)
	}
	defer holder.Release()
	chain := []backends.Backend{prioRow("a", "http://row-a:1", 80), prioRow("b", "http://row-b:1", 80)}
	rules := WalkRules{AllowedClasses: []dispatch.Class{dispatch.ClassBackground}}
	var wired []string
	attempt := func(_ context.Context, b *backends.Backend, _ *dispatch.Lease, _ time.Duration) (dispatch.Usage, bool, error) {
		wired = append(wired, b.Name)
		return dispatch.Usage{}, false, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	served, _, err := WalkChain(ctx, chain, "chat", stepAcquirer{adm}, nil, rules, attempt)
	if err != nil {
		t.Fatalf("walk waited on the busy row while its equal peer was free: %v", err)
	}
	if served.Name != "b" || len(wired) != 1 || wired[0] != "b" {
		t.Fatalf("served %s, wired %v", served.Name, wired)
	}
	if chain[0].Name != "a" {
		t.Fatal("the walk reordered the caller's chain")
	}
}
