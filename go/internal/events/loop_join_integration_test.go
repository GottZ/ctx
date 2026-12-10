//go:build integration

// The join helper for the scheduler's background loops in this package's
// integration tests: every loop a test starts has returned before the test
// ends.
package events

import (
	"context"
	"sync"
	"testing"
)

// startLoop runs run on a context of its own and returns the function that
// stops it: cancel, then wait until run has returned. The test's cleanup calls
// it as well (calling it twice is harmless), so no loop outlives the test that
// started it.
//
// Cancelling alone does not order anything: a cancelled loop can still be in
// its current slice, reading a package variable that a later test sets, and
// under -race that is a data race. The embed-backfill arm reads
// backfillArmPoll on every slice. Issue #369 reports the restore in
// TestEmbedBackfillArm_IntervalHotReload_Integration against that test's own
// loop; the set in the same test against a finished, never joined loop of
// TestEmbedBackfillArm_Pacing_Integration was found while fixing it (#606).
// The distiller arm reads distillWakeDebounce and distillDemandRetry, which
// other tests in this package set, in the same way.
func startLoop(t *testing.T, ctx context.Context, run func(context.Context)) (stop func()) {
	t.Helper()
	loopCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		run(loopCtx)
	}()
	var once sync.Once
	stop = func() {
		once.Do(func() {
			cancel()
			<-done
		})
	}
	t.Cleanup(stop)
	return stop
}
