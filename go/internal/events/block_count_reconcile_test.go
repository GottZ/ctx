package events

import (
	"context"
	"sync/atomic"
	"testing"
	"time"
)

// TestWaitHotIntervalAppliesALoweredInterval is PR #269 finding 4: a wait that
// began under a long interval ends within one slice after the interval is
// lowered, instead of after the old interval (the runEmbedBackfillLoop
// convention).
func TestWaitHotIntervalAppliesALoweredInterval(t *testing.T) {
	var iv atomic.Int64
	iv.Store(int64(time.Hour))
	go func() {
		time.Sleep(30 * time.Millisecond)
		iv.Store(int64(10 * time.Millisecond))
	}()
	start := time.Now()
	if _, ok := waitHotInterval(context.Background(), start, func() time.Duration { return time.Duration(iv.Load()) },
		20*time.Millisecond, 0, nil); !ok {
		t.Fatal("wait reported a cancelled context")
	}
	if took := time.Since(start); took > 2*time.Second {
		t.Fatalf("wait took %v after the interval was lowered to 10ms", took)
	}
}

// TestWaitHotIntervalCapAndCancel: maxWait bounds the wait below the interval,
// an interval switched to 0 ends it, a kick ends it and says so, a cancelled
// context reports false.
func TestWaitHotIntervalCapAndCancel(t *testing.T) {
	every := func(d time.Duration) func() time.Duration { return func() time.Duration { return d } }
	start := time.Now()
	if woken, ok := waitHotInterval(context.Background(), start, every(time.Hour),
		10*time.Millisecond, 30*time.Millisecond, nil); woken || !ok || time.Since(start) > 2*time.Second {
		t.Fatalf("capped wait: %t, %t, took %v", woken, ok, time.Since(start))
	}
	if woken, ok := waitHotInterval(context.Background(), time.Now(), every(0), time.Hour, 0, nil); woken || !ok {
		t.Fatal("an interval of 0 must end the wait")
	}
	kick := make(chan struct{}, 1)
	kick <- struct{}{}
	if woken, ok := waitHotInterval(context.Background(), time.Now(), every(time.Hour), time.Hour, 0, kick); !woken || !ok {
		t.Fatal("a kick must end the wait and be reported")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, ok := waitHotInterval(ctx, time.Now(), every(time.Hour), time.Hour, 0, nil); ok {
		t.Fatal("a cancelled context must report false")
	}
}
