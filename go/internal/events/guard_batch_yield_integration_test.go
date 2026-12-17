//go:build integration

// Issue #673, point 3: the guard batch had the same look as the verdict pass.
// On its tick it read the interactive demand once and, when a request was in
// the house, returned until the next tick a minute later — on an instance
// whose queries come back to back, every tick met one, and new blocks were
// never checked (no flag, so no verdict either). A batch turned away by
// demand now comes back after guardYieldWait until it meets a gap, still on
// the scheduler's own loop; a batch that ran, or that deferred its blocks for
// a lock (#555), waits for the next tick as before.
//
//	go test -tags=integration ./internal/events/ -run 'TestGuardBatchFindsAGap' -count=1 -v
package events

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/dispatch"
)

// TestGuardBatchFindsAGapInStandingDemand runs the scheduler's loop (Run)
// with a two-second guard tick beside interactive demand that stands all the
// time but for 600 ms windows between the ticks (0.8 s to 1.4 s after each
// tick would fire). A batch that looks only at its tick never runs; one that
// comes back while demand turns it away runs inside a window.
func TestGuardBatchFindsAGapInStandingDemand(t *testing.T) {
	prevInterval, prevRetry := guardInterval, guardYieldWait
	t.Cleanup(func() { guardInterval, guardYieldWait = prevInterval, prevRetry })
	guardInterval = 2 * time.Second
	guardYieldWait = 100 * time.Millisecond

	f := newGuardDeferralFixture(t)
	d := dispatch.New(nil, dispatch.DefaultSettings())
	t.Cleanup(d.Close)
	f.s.SetDispatcher(d)
	f.s.NotifyBlockWrite(f.review[1])

	var (
		mu   sync.Mutex
		gaps [][2]time.Time
	)
	done := d.InteractiveArrived()
	start := time.Now()
	stopLoop := startLoop(t, context.Background(), f.s.Run)
	stopDemand := make(chan struct{})
	demandDone := make(chan struct{})
	go func() {
		defer close(demandDone)
		defer func() { done() }()
		for k := 1; k <= 3; k++ {
			open := start.Add(time.Duration(k)*guardInterval + 800*time.Millisecond)
			shut := open.Add(600 * time.Millisecond)
			select {
			case <-stopDemand:
				return
			case <-time.After(time.Until(open)):
			}
			from := time.Now()
			done()
			select {
			case <-stopDemand:
				mu.Lock()
				gaps = append(gaps, [2]time.Time{from, time.Now()})
				mu.Unlock()
				return
			case <-time.After(time.Until(shut)):
			}
			done = d.InteractiveArrived()
			mu.Lock()
			gaps = append(gaps, [2]time.Time{from, time.Now()})
			mu.Unlock()
		}
	}()

	var ran time.Time
	for deadline := start.Add(3*guardInterval + 500*time.Millisecond); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if g, _, _ := f.s.LastArmRuns(); !g.IsZero() {
			ran = g
			break
		}
	}
	// The stamp comes before the batch: let it finish before the loop stops.
	for deadline := time.Now().Add(10 * time.Second); !ran.IsZero() && f.undecided(t) > 0 && time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
	}
	close(stopDemand)
	<-demandDone
	stopLoop()
	if ran.IsZero() {
		t.Fatalf("the guard batch never ran in %v of demand that left %d gaps between its ticks: a batch that looks once per tick starves on a busy instance", time.Since(start).Round(time.Millisecond), len(gaps))
	}
	mu.Lock()
	defer mu.Unlock()
	inside := false
	for _, g := range gaps {
		if !ran.Before(g[0]) && !ran.After(g[1]) {
			inside = true
		}
	}
	t.Logf("the batch ran %v after the loop started; gaps %v", ran.Sub(start).Round(time.Millisecond), gaps)
	if !inside {
		t.Errorf("the batch ran at %v, outside every gap in the demand", ran.Sub(start).Round(time.Millisecond))
	}
	if n := f.undecided(t); n != 0 {
		t.Errorf("%d blocks unchecked after the batch ran", n)
	}
}
