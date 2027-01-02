package record

import (
	"context"
	"testing"
	"time"
)

// TestADeletionHasItsNumberBeforeItWakesTheLoop (#698): who overtakes a count of the loop has
// woken the next run, so the loop leaves it to that run to put the status right. A deletion that
// woke the loop first could overtake the counts of the very run it woke, and no other would come.
// Without its number the deletion cannot go on here. So a wake that comes is one before the
// number, and nothing that is right can turn this red.
func TestADeletionHasItsNumberBeforeItWakesTheLoop(t *testing.T) {
	const (
		soon = 200 * time.Millisecond // a wrong order that takes longer is missed
		hang = 10 * time.Second       // for the steps of one goroutine that nothing holds
	)
	r := New(Options{CopyOrders: func(context.Context) (CopiedOrders, error) { return CopiedOrders{}, nil }})
	Install(r)
	t.Cleanup(func() { Install(nil) })
	r.jmu.Lock() // which a number takes
	go OrdersGiven(context.Background())
	select {
	case <-r.ordersGiven:
		r.jmu.Unlock()
		t.Fatal("the loop is woken, and the deletion has no number yet")
	case <-time.After(soon):
	}
	r.jmu.Unlock()
	select {
	case <-r.ordersGiven:
	case <-time.After(hang):
		t.Fatal("the deletion has not woken the loop")
	}
	if n := OrderCountsAskedForTest(r); n != 1 {
		t.Errorf("%d numbers for one deletion", n)
	}
}
