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
// reading in use: within a window the one the window began with, the next
// window the best of the last, and after an idle writer the reading at
// hand.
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
		{"a closer one within the window: the window keeps its reading", reading(2*time.Second, time.Millisecond), 3 * time.Millisecond},
		{"a slow one", reading(3*time.Second, 40*time.Millisecond), 3 * time.Millisecond},
		{"the next window: the best of the last", reading(11500*time.Millisecond, 5*time.Millisecond), time.Millisecond},
		{"after an idle writer: the reading at hand", reading(30*time.Second, 8*time.Millisecond), 8 * time.Millisecond},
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
}

// TestDBClockKeepsTheOrderOfStarts (#716 round 3, independent review F1):
// two writer slots map a later start first, with a slower reading, and an
// earlier start next, with a better one. Within a window both map with one
// reading: the order and the distance of the starts stay.
func TestDBClockKeepsTheOrderOfStarts(t *testing.T) {
	base := time.Now()
	db := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	reading := func(at, delay time.Duration) clockReading {
		return clockReading{db: db.Add(at), here: base.Add(at + delay)}
	}
	var c dbClock
	x, y := base.Add(time.Second), base.Add(time.Second+time.Microsecond)
	c.startOf(reading(time.Second, 2*time.Millisecond), x)
	my := c.startOf(reading(2*time.Second, 4*time.Millisecond), y)
	mx := c.startOf(reading(2*time.Second, 100*time.Microsecond), x)
	if d := my.Sub(mx); d != time.Microsecond {
		t.Errorf("starts 1µs apart map %s apart", d)
	}
}
