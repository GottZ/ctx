package handler

import (
	"sync"
	"sync/atomic"
	"testing"
)

// readsUnderWay beside a stand-in for the access log (rows): what the graph
// routes do, without their database.

func TestReadsUnderWayCountUntilTheirRow(t *testing.T) {
	const limit = 2
	var u readsUnderWay
	rows := 0
	check := func() (over func(), ok bool) {
		admit, over := u.check("graph/k")
		if ok = admit(rows, limit); !ok {
			over()
		}
		return over, ok
	}
	first, ok1 := check()
	second, ok2 := check()
	if _, ok := check(); !ok1 || !ok2 || ok {
		t.Fatalf("beside each other: %v %v %v, want two let through and the third refused", ok1, ok2, ok)
	}

	// The second is cut off in its read: no row, and its place is free again.
	second()
	second()
	third, ok := check()
	if !ok {
		t.Fatal("a read that left without a row still counts, or a refused one does")
	}
	// The first is booked: its row counts from here on, once.
	rows++
	first()
	if _, ok := check(); ok {
		t.Fatal("one row and one read under way: a third was let through")
	}

	// A read that writes its row behind the count of a check, and is over before
	// its verdict, is in neither of the two.
	third()
	last, ok := check()
	if !ok {
		t.Fatal("one row, none under way: refused")
	}
	admit, over := u.check("graph/k")
	counted := rows
	rows++
	last()
	if admit(counted, limit) {
		t.Error("a read that ended during the check was missed")
	}
	over()

	if admit, over := u.check("graph/other"); !admit(0, limit) {
		t.Error("another key's reads count")
	} else {
		over()
	}
	if len(u.keys) != 0 {
		t.Errorf("%d keys kept with no read under way", len(u.keys))
	}
}

// However the reads of many callers fall together, exactly limit of them are
// let through while no row leaves the window: none more, and the refused ones
// keep none of the places.
func TestReadsUnderWayLetExactlyTheLimitThrough(t *testing.T) {
	const limit, callers, each = 30, 16, 200
	var u readsUnderWay
	var rows, through atomic.Int64
	var wg sync.WaitGroup
	for range callers {
		wg.Go(func() {
			for range each {
				admit, over := u.check("graph/k")
				if admit(int(rows.Load()), limit) {
					through.Add(1)
					rows.Add(1)
				}
				over()
			}
		})
	}
	wg.Wait()
	if n := through.Load(); n != limit {
		t.Errorf("%d reads let through at a limit of %d", n, limit)
	}
	if len(u.keys) != 0 {
		t.Errorf("%d keys kept with no read under way", len(u.keys))
	}
}
