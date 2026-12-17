package failover

import (
	"sync"
	"testing"
	"time"
)

// The take-back rules of a self-loop mark: its hold runs out, a changed
// fingerprint (origin or provider class) is in at once, a success clears it.
func TestLoopsTakeBack(t *testing.T) {
	var l Loops
	now := time.Unix(1_000_000, 0)
	if _, out := l.Holds("r", "fp", now); out {
		t.Fatal("an unmarked row is out")
	}
	l.Mark("r", "fp", now)
	if left, out := l.Holds("r", "fp", now.Add(time.Minute)); !out || left != LoopHold-time.Minute {
		t.Fatalf("marked row: out %v, left %v — want out, %v", out, left, LoopHold-time.Minute)
	}
	if _, out := l.Holds("r", "fp", now.Add(LoopHold)); out {
		t.Fatal("the mark outlived its hold")
	}
	if _, out := l.Holds("r", "other-origin", now.Add(time.Minute)); out {
		t.Fatal("a row with another fingerprint (corrected URL) is still out")
	}
	if _, out := l.Holds("other-row", "fp", now.Add(time.Minute)); out {
		t.Fatal("the mark of one row holds another")
	}
	l.Mark("r", "fp", now)
	l.Clear("r")
	if _, out := l.Holds("r", "fp", now.Add(time.Minute)); out {
		t.Fatal("a cleared row is still out")
	}
	l.Mark("", "fp", now)
	if l.Marked("") {
		t.Fatal("an empty row id was marked")
	}
}

// Marks, clears and reads from many goroutines (go test -race).
func TestLoopsConcurrent(t *testing.T) {
	var l Loops
	var wg sync.WaitGroup
	now := time.Now()
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < 500; i++ {
				row := string(rune('a' + (g+i)%4))
				switch i % 3 {
				case 0:
					l.Mark(row, "fp", now)
				case 1:
					l.Clear(row)
				default:
					l.Holds(row, "fp", now)
				}
			}
		}(g)
	}
	wg.Wait()
}
