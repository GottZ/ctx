//go:build linux

package packfmt

import (
	"testing"

	"golang.org/x/sys/unix"
)

// threadCPU is the computing time the calling thread has used, in nanoseconds.
// It stands still while the thread waits for a core, so a loaded machine does
// not move it as it moves a clock. The caller holds the thread
// (runtime.LockOSThread).
func threadCPU(t *testing.T) (int64, bool) {
	t.Helper()
	var ts unix.Timespec
	if err := unix.ClockGettime(unix.CLOCK_THREAD_CPUTIME_ID, &ts); err != nil {
		t.Fatal(err)
	}
	return ts.Nano(), true
}
