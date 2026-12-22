package recblocks_test

import (
	"os"
	"runtime"
	"runtime/debug"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/recblocks"
)

// tinyBodies are request bodies of n bytes made of as many elements as fit:
// the shapes whose decomposition meets the most pieces per byte.
func tinyBodies(n int) map[string]recblocks.Input {
	fill := func(head, unit, tail string) []byte {
		k := (n - len(head) - len(tail)) / len(unit)
		s := head + strings.Repeat(unit, k)
		return []byte(strings.TrimSuffix(s, ",") + tail)
	}
	return map[string]recblocks.Input{
		"token_list":     {Op: "embed", Request: fill(`{"input":[`, "1,", `]}`)},
		"tiny_inputs":    {Op: "embed", Request: fill(`{"input":[`, `"",`, `]}`)},
		"tiny_messages":  {Op: "chat", Request: fill(`{"messages":[`, `{},`, `]}`)},
		"tiny_documents": {Op: "rerank", Request: fill(`{"query":"q","documents":[`, `"",`, `]}`)},
		"tiny_parts":     {Op: "chat", Request: fill(`{"messages":[{"role":"user","content":[`, `{},`, `]}]}`)},
		"tiny_members":   {Op: "chat", Request: fill(`{"messages":[{`, `"":1,`, `}]}`)},
		"top_members":    {Op: "embed", Request: fill(`{"input":"a",`, `"":1,`, `}`)},
		"tiny_tools":     {Op: "chat", Request: fill(`{"messages":[{"role":"assistant","tool_calls":[`, `{},`, `]}]}`)},
	}
}

// splitCost is what fn allocates in total and the most the heap holds above
// its baseline while it runs, collected every few percent of growth.
func splitCost(fn func()) (total, peak int64) {
	defer debug.SetGCPercent(debug.SetGCPercent(2))
	runtime.GC()
	var before, after, m runtime.MemStats
	runtime.ReadMemStats(&before)
	var most atomic.Int64
	stop, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		for {
			runtime.ReadMemStats(&m)
			most.Store(max(most.Load(), int64(m.HeapAlloc)-int64(before.HeapAlloc)))
			select {
			case <-stop:
				return
			case <-time.After(200 * time.Microsecond):
			}
		}
	}()
	fn()
	close(stop)
	<-done
	runtime.ReadMemStats(&after)
	return int64(after.TotalAlloc - before.TotalAlloc), most.Load()
}

// TestSplitHoldsNoListOfItsPieces: the split of a body made of nothing but
// tiny elements or members allocates a small multiple of the body — no list
// of its elements, no list of the members of an object (issue #574, point
// 14). What it does allocate per piece is the piece's address, garbage at
// once, and for the leftover members of the request (params) where each one
// stands. The bound lies between the dearest shape (20 × the body) and the
// cheapest one with the lists (51 ×; the dearest 89 ×).
func TestSplitHoldsNoListOfItsPieces(t *testing.T) {
	const n, bound = 1 << 20, 30
	for name, in := range tinyBodies(n) {
		in.State, in.Status, in.ResponseNull = "done", 200, true
		var before, after runtime.MemStats
		runtime.GC()
		runtime.ReadMemStats(&before)
		r := recblocks.DecomposeWindow(in, 0, 500)
		runtime.ReadMemStats(&after)
		if got := int64(after.TotalAlloc - before.TotalAlloc); got > bound*n {
			t.Errorf("%s: the split of %d bytes into %d blocks allocated %d bytes, %.1f × the body — want at most %d ×",
				name, n, r.Total, got, float64(got)/n, bound)
		}
	}
}

// TestMeasureSplitHeap (opt-in, CTX_RECORD_PROBE=1) logs what the split of
// an 8 MiB body costs per shape.
func TestMeasureSplitHeap(t *testing.T) {
	if os.Getenv("CTX_RECORD_PROBE") != "1" {
		t.Skip("opt-in probe (CTX_RECORD_PROBE=1)")
	}
	const n = 8 << 20
	for name, in := range tinyBodies(n) {
		in.State, in.Status, in.ResponseNull = "done", 200, true
		start := time.Now()
		var blocks int
		total, peak := splitCost(func() { blocks = recblocks.DecomposeWindow(in, 0, 500).Total })
		t.Logf("PROBE split %-15s %d blocks: allocated %6.1f MiB, peak %6.1f MiB over the body, %v", name, blocks,
			float64(total)/(1<<20), float64(peak)/(1<<20), time.Since(start).Round(time.Millisecond))
	}
}
