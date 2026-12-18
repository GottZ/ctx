//go:build integration

package record_test

import (
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/callarchive/record"
	"github.com/GottZ/ctx/internal/store"
)

//	go test -tags=integration ./internal/callarchive/record/ -run TestRecordUnfilteredPurgeUnderASkewedClock -count=1 -v

// TestRecordUnfilteredPurgeUnderASkewedClock (#716 round 3, R3-1): ctxd's
// clock runs ahead of or behind the database's. A purge's as_of is the
// database's now(); a row's start must be on the same clock, or the
// unfiltered purge and the writer's check compare two clocks:
//
//   - ahead: a row written before the purge carries a start after its
//     as_of and stays; a call in flight during the purge reaches the writer
//     after it, passes the check and stays;
//   - behind: a call that begins after the purge carries a start before its
//     as_of, and the writer drops it as purged.
//
// Each case on one clock: no row of a call that began before the purge
// stays, the row of a call that began after it is written, and the next
// unfiltered purge takes it.
func TestRecordUnfilteredPurgeUnderASkewedClock(t *testing.T) {
	for _, skew := range []time.Duration{5 * time.Second, 5 * time.Minute, -5 * time.Second, -5 * time.Minute} {
		t.Run(skew.String(), func(t *testing.T) {
			f := newFixture(t, record.Options{})
			record.SetClockForTest(f.rec, func() time.Time { return time.Now().Add(skew) })
			a := f.tenant(t, "arch-sk", "arch-sk1")
			f.setPolicy(func(p *record.Policy) { p.Tenants = map[string]bool{a: true} })

			// Written before the purge.
			finishAttempt(f.beginBlockless(t, "arch-sk1", a))
			f.settle(t)
			if n := f.rows(t, `scopes = ARRAY['arch-sk1']`); n != 1 {
				t.Fatalf("%d rows before the purge, want 1 (stats %+v)", n, f.rec.Stats())
			}
			// The attempt's duration is read on the recorder's clock too, not
			// against its skew (the attempt above took milliseconds).
			if n := f.rows(t, `duration_ms NOT BETWEEN 0 AND 4000`); n != 0 {
				t.Errorf("%d row(s) with a duration off by the skew", n)
			}
			// In flight during the purge.
			inFlight := f.beginBlockless(t, "arch-sk1", a)
			res := purge(t, f.pool, "arch-sk1", store.PurgeFilter{})
			finishAttempt(inFlight)
			f.settle(t)
			if n := f.rows(t, `scopes = ARRAY['arch-sk1']`); n != 0 {
				t.Errorf("%d row(s) of calls that began before the unfiltered purge stay after it (deleted %+v, stats %+v)",
					n, res.Deleted, f.rec.Stats())
			}

			// Begun after the purge: written, and on the purge's clock after
			// its as_of.
			time.Sleep(200 * time.Millisecond)
			finishAttempt(f.beginBlockless(t, "arch-sk1", a))
			f.settle(t)
			if n := f.rows(t, `scopes = ARRAY['arch-sk1'] AND created_at > $1`, res.AsOf); n != 1 {
				t.Errorf("a call that began after the purge: %d rows after its as_of, want 1 (stats %+v)", n, f.rec.Stats())
			}
			purge(t, f.pool, "arch-sk1", store.PurgeFilter{})
			if n := f.rows(t, `scopes = ARRAY['arch-sk1']`); n != 0 {
				t.Errorf("%d row(s) written before the second unfiltered purge stay after it", n)
			}
		})
	}
}
