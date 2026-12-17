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
	l.Clear("r", "fp")
	if _, out := l.Holds("r", "fp", now.Add(time.Minute)); out {
		t.Fatal("a cleared row is still out")
	}
	l.Mark("", "fp", now)
	if l.Marked("") {
		t.Fatal("an empty row id was marked")
	}
}

// A mark and its take-back are bound to the configuration of the row (#655,
// points 1 and 2): a success of a call made under another fingerprint leaves
// the mark alone, and a change of the row's configuration drops the mark, so
// the row does not come back under its old fingerprint with the old mark. An
// unchanged row keeps its mark through Retain; a row that is gone loses it.
func TestLoopsBoundToTheFingerprint(t *testing.T) {
	var l Loops
	now := time.Now()
	l.Mark("r", "B", now)
	l.Clear("r", "A") // the late success of a call made under A
	if _, out := l.Holds("r", "B", now); !out {
		t.Fatal("a success under the old fingerprint took back the mark of the new one")
	}
	l.Clear("r", "B")
	if l.Marked("r") {
		t.Fatal("a success under the mark's fingerprint did not take it back")
	}

	l.Mark("r", "A", now)
	l.Mark("same", "S", now)
	l.Mark("gone", "G", now)
	rows := map[string]string{"r": "B", "same": "S"}
	l.Retain(func(row string) (string, bool) { fp, ok := rows[row]; return fp, ok })
	if l.Marked("r") || l.Marked("gone") {
		t.Fatal("Retain kept the mark of a row whose fingerprint changed or that is gone")
	}
	if _, out := l.Holds("same", "S", now); !out {
		t.Fatal("Retain dropped the mark of an unchanged row")
	}
	// Back to the old fingerprint within the hold: no old mark comes back.
	if _, out := l.Holds("r", "A", now.Add(time.Minute)); out {
		t.Fatal("a row moved away and back is out again without a new proof")
	}
	var empty Loops
	empty.Retain(func(string) (string, bool) { t.Fatal("Retain asked for a row with no mark stored"); return "", false })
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
					l.Clear(row, "fp")
				default:
					l.Holds(row, "fp", now)
					l.Retain(func(r string) (string, bool) { return "fp", r != "d" })
				}
			}
		}(g)
	}
	wg.Wait()
}
