package llm

// The gateway walk resolves a row's timeout once per step: the value the
// admission was asked with is the value the wire attempt gets (WalkRules:
// both consumers the same; review of #646, T8). A /v1 time-remaining cap
// resolved a second time after a queue wait handed the wire a shorter one
// than the lease hint.

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/dispatch"
)

func TestWalkChainGivesTheWireTheTimeoutTheAdmissionGot(t *testing.T) {
	for _, step := range []bool{true, false} {
		var mu sync.Mutex
		left := 60 * time.Second
		var first time.Duration
		rules := WalkRules{
			AllowedClasses: []dispatch.Class{dispatch.ClassBackground},
			// Each resolution sees less time left, like the /v1 cap.
			Timeout: func(*backends.Backend) time.Duration {
				mu.Lock()
				defer mu.Unlock()
				left -= time.Second
				if first == 0 {
					first = left
				}
				return left
			},
		}
		row := chatRow("a", 80, backends.ProviderLlamaCpp, backends.LocalityLocal)
		row.Route.Pooled = true
		adm := Admission{Admitter: passThrough(t), Class: dispatch.ClassBackground}
		var acq Acquirer = stepAcquirer{adm}
		if !step {
			acq = plainAcquirer{adm}
		}
		var wire time.Duration
		attempt := func(_ context.Context, _ *backends.Backend, _ *dispatch.Lease, timeout time.Duration) (dispatch.Usage, bool, error) {
			wire = timeout
			return dispatch.Usage{}, false, nil
		}
		if _, _, err := WalkChain(context.Background(), []backends.Backend{row}, "chat", acq, nil, rules, attempt); err != nil {
			t.Fatal(err)
		}
		if wire != first {
			t.Errorf("step doors %v: the wire got %v, the admission %v — want one resolution for both", step, wire, first)
		}
	}
}

// plainAcquirer is an Acquirer without the step doors (acquireFor's path).
type plainAcquirer struct{ adm Admission }

func (p plainAcquirer) Class() dispatch.Class { return p.adm.Class }
func (p plainAcquirer) First(ctx context.Context, b *backends.Backend, role string, t time.Duration) (*dispatch.Lease, context.Context, error) {
	return p.adm.Acquire(ctx, b, role, t)
}
func (p plainAcquirer) Next(ctx context.Context, b *backends.Backend, role string, t time.Duration) (*dispatch.Lease, context.Context, error) {
	return p.adm.TryAcquire(ctx, b, role, t, AdmitOptions{})
}
func (p plainAcquirer) Continue(ctx context.Context, b *backends.Backend, role string, t time.Duration) (*dispatch.Lease, context.Context, error) {
	return p.adm.Continue(ctx, b, role, t, AdmitOptions{})
}
