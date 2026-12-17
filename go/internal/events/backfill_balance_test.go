package events

// Equal-priority balance in the Q-I3 pre-lease of the background arms
// (balance.md): the pre-lease goes to the free member of the first link's
// group, and the walk under the tx finds it on that member.

import (
	"context"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/dispatch"
	"github.com/GottZ/ctx/internal/embed"
	"github.com/GottZ/ctx/internal/embedcache"
)

func TestAcquireBackfillLeaseTakesTheFreeEqualRow(t *testing.T) {
	d := dispatch.New(nil, dispatch.DefaultSettings())
	t.Cleanup(d.Close)
	d.UpdatePolicy(dispatch.Policy{Targets: map[string]dispatch.TargetPolicy{
		"http://gpu-a:1": {Slots: 1}, "http://gpu-b:1": {Slots: 1},
	}})
	holder, _, err := d.Acquire(context.Background(), dispatch.Request{Target: dispatch.Target{Origin: "http://gpu-a:1"}, Class: dispatch.ClassBackground})
	if err != nil {
		t.Fatal(err)
	}
	defer holder.Release()
	a, b := modelBackend("a", "http://gpu-a:1"), modelBackend("b", "http://gpu-b:1")
	for _, r := range []*backends.Backend{&a, &b} {
		r.Priority = 50
		r.Route.Pooled = true
	}
	chain := []backends.Backend{a, b}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	guarded, release, err := acquireBackfillLease(ctx, embedcache.Admission{Admitter: d, Class: dispatch.ClassBackground}, chain, "embed")
	if err != nil {
		t.Fatalf("pre-lease waited on the busy row while its equal peer was free: %v", err)
	}
	defer release()
	g := guarded.Admitter.(*txGuardAdmitter)
	if g.preOrigin != "http://gpu-b:1" {
		t.Fatalf("pre-lease on %q, want the free gpu-b", g.preOrigin)
	}
	// Under the tx the walk asks its group again: the pre-lease is handed to
	// the member on its origin, without a second admission.
	k, l, _, err := dispatch.AcquireAmong(ctx, g, []dispatch.Candidate{
		{Request: dispatch.Request{Target: dispatch.Target{Origin: "http://gpu-a:1"}, Class: dispatch.ClassBackground}},
		{Request: dispatch.Request{Target: dispatch.Target{Origin: "http://gpu-b:1"}, Class: dispatch.ClassBackground}},
	})
	if err != nil || k != 1 || l == nil {
		t.Fatalf("AcquireAny under the guard = (%d, %v), want the pre-lease on candidate 1", k, err)
	}
	// The pre-lease is spent: a second step under the tx only tries.
	if _, _, _, err := dispatch.AcquireAmong(ctx, g, []dispatch.Candidate{
		{Request: dispatch.Request{Target: dispatch.Target{Origin: "http://gpu-a:1"}, Class: dispatch.ClassBackground}},
		{Request: dispatch.Request{Target: dispatch.Target{Origin: "http://gpu-b:1"}, Class: dispatch.ClassBackground}},
	}); err == nil {
		t.Fatal("a second step under the tx was admitted although both targets are full")
	}
	l.Release()
	_ = embed.PrefixDocument
}
