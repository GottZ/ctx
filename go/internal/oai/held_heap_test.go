package oai_test

import (
	"os"
	"os/exec"
	"runtime"
	"runtime/debug"
	"runtime/metrics"
	"strings"
	"sync/atomic"
	"testing"
)

// heldPeak is the most heap f holds at once: the largest live heap the
// collector marks while f runs, above the live heap before it, over the
// cycles it read. The collector runs at GOGC=1, and a finalizer re-armed at
// every cycle reads /gc/heap/live:bytes, the heap the last cycle marked. A
// cycle missed by the finalizer can only lower the reading.
//
// With the marking beside f, as the runtime does it by default, what f
// allocates during a cycle counts as marked, garbage or not, and f may be
// done before the finalizer ran. A process started with heldPeakGODEBUG marks
// and sweeps with the world stopped, so a cycle marks the bytes reachable at
// that moment, and starts the next one when f has allocated about a hundredth
// of the live heap. On one P, set here, the scheduler runs the finalizers of a
// cycle before f goes on, but for one cycle in about forty; a hold that lives
// for a single cycle takes more than one run to be read for certain.
func heldPeak(f func()) (held int64, cycles int64) {
	if heldPeakStopsTheWorld() {
		defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(1))
	}
	defer debug.SetGCPercent(debug.SetGCPercent(1))
	runtime.GC()
	runtime.GC()
	base := liveHeap()
	var peak, read atomic.Int64
	var stop atomic.Bool
	var arm func()
	arm = func() {
		s := &heldSentinel{}
		runtime.SetFinalizer(s, func(*heldSentinel) {
			if !stop.Load() {
				memMaxInt(&peak, liveHeap())
				read.Add(1)
				arm()
			}
		})
	}
	arm()
	f()
	stop.Store(true)
	return peak.Load() - base, read.Load()
}

// heldPeakGODEBUG makes heldPeak read what is reachable, without garbage (see
// there); the runtime reads it at the start of the process only.
const heldPeakGODEBUG = "gcstoptheworld=2"

func heldPeakStopsTheWorld() bool { return strings.Contains(os.Getenv("GODEBUG"), heldPeakGODEBUG) }

// heldSentinel carries a pointer so the allocator never folds it into a tiny
// block (a finalizer there could wait for its neighbours).
type heldSentinel struct {
	_ *int
	_ [8]int
}

// liveHeap is the heap the last collection marked.
func liveHeap() int64 {
	s := []metrics.Sample{{Name: "/gc/heap/live:bytes"}}
	metrics.Read(s)
	return int64(s[0].Value.Uint64())
}

var heldSink [8][]byte

// TestHeldPeakTellsAHoldFromGarbage: in a process with heldPeakGODEBUG, 64
// buffers of 64 KiB made one after the other, each dropped for the next, read
// as one buffer held, and eight of them kept read as eight — never as the 4
// MiB allocated.
func TestHeldPeakTellsAHoldFromGarbage(t *testing.T) {
	if !heldPeakStopsTheWorld() {
		cmd := exec.Command(os.Args[0], "-test.run=^TestHeldPeakTellsAHoldFromGarbage$", "-test.count=1", "-test.v")
		cmd.Env = append(os.Environ(), "GODEBUG="+heldPeakGODEBUG)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
		return
	}
	const size, made = 64 << 10, 64
	for _, keep := range []int{1, len(heldSink)} {
		got, cycles := heldPeak(func() {
			for i := range made {
				heldSink[i%keep] = nil
				heldSink[i%keep] = make([]byte, size)
			}
		})
		clear(heldSink[:])
		t.Logf("%d of %d buffers kept: %d B held, %d cycles read", keep, made, got, cycles)
		if want := int64(keep) * size; got < want || got > want+size/2 {
			t.Errorf("%d of %d buffers of %d B kept: %d B held at once, want %d and at most %d more", keep, made, size, got, want, size/2)
		}
	}
}
