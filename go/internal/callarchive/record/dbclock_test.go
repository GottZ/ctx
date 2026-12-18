package record

import (
	"testing"
	"time"
)

// TestDBClockMapsOntoTheDatabasesClock (#716 round 3, R3-1): the database's
// clock reads db at this process's base, wherever this process's own clock
// stands. Each reading is the database's clock at a statement and this
// process's clock after the answer, delay later. A start maps to the
// database's clock never later than the truth, earlier by the delay of the
// reading in use; of the readings within dbClockWindow the closest is kept,
// and after the window the next reading replaces it.
func TestDBClockMapsOntoTheDatabasesClock(t *testing.T) {
	base := time.Now() // carries the monotonic reading the mapping uses
	db := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	truth := func(local time.Time) time.Time { return db.Add(local.Sub(base)) }
	reading := func(at, delay time.Duration) clockReading {
		return clockReading{db: db.Add(at), here: base.Add(at + delay)}
	}
	var c dbClock
	start := base.Add(500 * time.Millisecond)
	steps := []struct {
		name  string
		rd    clockReading
		early time.Duration // how far before the truth the start maps
	}{
		{"first reading, 3 ms delay", reading(time.Second, 3*time.Millisecond), 3 * time.Millisecond},
		{"a closer one, 1 ms", reading(2*time.Second, time.Millisecond), time.Millisecond},
		{"a slow one within the window keeps the closer", reading(3*time.Second, 40*time.Millisecond), time.Millisecond},
		{"after the window the next replaces it", reading(13*time.Second, 5*time.Millisecond), 5 * time.Millisecond},
	}
	for _, s := range steps {
		got := c.startOf(s.rd, start)
		if want := truth(start).Add(-s.early); !got.Equal(want) {
			t.Errorf("%s: start maps to %s, want %s (%s before the truth)", s.name, got, want, s.early)
		}
		if got.After(truth(start)) {
			t.Errorf("%s: start maps after the database's clock at it", s.name)
		}
	}
	// One reading keeps the order and the distance of starts.
	a, b := base.Add(time.Second), base.Add(time.Second+time.Microsecond)
	rd := reading(14*time.Second, 2*time.Millisecond)
	if ma, mb := c.startOf(rd, a), c.startOf(rd, b); mb.Sub(ma) != time.Microsecond {
		t.Errorf("starts 1µs apart map %s apart", mb.Sub(ma))
	}
}
