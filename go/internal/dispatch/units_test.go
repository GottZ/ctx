package dispatch

import (
	"context"
	"errors"
	"testing"
)

// TestTryAcquireSpareLeavesUnitsFree pins the spare door of the batched
// embed arms (review of #657, round 2, finding 3): a further unit is admitted
// only while spare units of the target stay unheld after it — counted over
// every lease on the target, whoever holds it —, a refusal is the ordinary
// would-block, and a pass-through target counts nothing.
func TestTryAcquireSpareLeavesUnitsFree(t *testing.T) {
	d := New(nil, DefaultSettings())
	t.Cleanup(d.Close)
	const host = "http://gpu:4"
	o, _ := NormalizeOrigin(host)
	d.UpdatePolicy(Policy{Targets: map[string]TargetPolicy{o: {Slots: 4}}})
	ctx := context.Background()
	req := Request{Target: Target{Origin: host}, Class: ClassBackground, Role: "embed"}

	var held []*Lease
	defer func() {
		for _, l := range held {
			l.Release()
		}
	}()
	// Someone else holds one unit (a plain try, as any other caller).
	l, _, err := d.TryAcquire(ctx, req)
	if err != nil {
		t.Fatalf("foreign unit: %v", err)
	}
	held = append(held, l)
	// Two more leave one of four free; a third would take the last.
	for i := range 2 {
		l, _, err := d.TryAcquireSpare(ctx, req, 1)
		if err != nil {
			t.Fatalf("spare try %d: %v", i+1, err)
		}
		held = append(held, l)
	}
	if _, _, err := d.TryAcquireSpare(ctx, req, 1); !errors.Is(err, ErrWouldBlock) {
		t.Fatalf("spare try past the last free unit: %v, want ErrWouldBlock", err)
	}
	// The unit it left is there for a plain try.
	l, _, err = d.TryAcquire(ctx, req)
	if err != nil {
		t.Fatalf("the unit the spare door left: %v", err)
	}
	held = append(held, l)
	// spare 0 is TryAcquire.
	held[3].Release()
	if l, _, err := d.TryAcquireSpare(ctx, req, 0); err != nil {
		t.Fatalf("spare 0 on a free unit: %v", err)
	} else {
		held = append(held, l)
	}

	// A pass-through target counts no units.
	for i := range 5 {
		l, _, err := d.TryAcquireSpare(ctx, Request{Target: Target{Origin: "http://pass:1"}, Class: ClassBackground, Role: "embed"}, 1)
		if err != nil {
			t.Fatalf("pass-through spare try %d: %v", i+1, err)
		}
		held = append(held, l)
	}
}
