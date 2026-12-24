//go:build linux && !race

package oai

import (
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// threadCPU is the processor time the calling thread has used so far. A
// thread that another process keeps off its core uses none, so the difference
// of two readings is what the code between them cost, not how long it waited.
// The caller holds its thread (runtime.LockOSThread).
func threadCPU(t *testing.T) time.Duration {
	t.Helper()
	var ts unix.Timespec
	if err := unix.ClockGettime(unix.CLOCK_THREAD_CPUTIME_ID, &ts); err != nil {
		t.Fatalf("the thread's processor time: %v", err)
	}
	return time.Duration(ts.Nano())
}
