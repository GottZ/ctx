package schemacontract

import (
	"strings"
	"testing"
	"time"
)

// TestLatestReport_AgeAndStale: a stored report says how old it is, and counts as
// unchecked once it has outlived three re-checks, each a pause and as long as its
// own check took. While no re-check is due (contract.recheck_interval 0) it is
// the operator's decision to live with an old one.
func TestLatestReport_AgeAndStale(t *testing.T) {
	before := latestReport.Load()
	t.Cleanup(func() { latestReport.Store(before); recheckEvery.Store(nil) })
	found := []Drift{{Class: ClassUnknownObject, Severity: SeverityParam, Object: "table:x"}}
	for _, tc := range []struct {
		what        string
		age, took   time.Duration
		pause       time.Duration
		status      string
		want, stale string
	}{
		{"one pause old", time.Minute, 0, time.Minute, StatusOK, StatusOK, ""},
		{"the next check is late", 170 * time.Second, 0, time.Minute, StatusOK, StatusOK, ""},
		{"three re-checks missed", 190 * time.Second, 0, time.Minute, StatusOK, StatusUnchecked, "3m10s ago; a re-check is due every 1m0s"},
		{"a check that takes longer than the pause", 20 * time.Second, 6 * time.Second, time.Second, StatusOK, StatusOK, ""},
		{"and one that does not end", 22 * time.Second, 6 * time.Second, time.Second, StatusOK, StatusUnchecked, "due every 1s"},
		{"a drift is no more certain", time.Hour, 0, time.Minute, StatusDrift, StatusUnchecked, "1h0m0s ago"},
		{"a pause of a century", 24 * time.Hour, 0, 1 << 62, StatusOK, StatusOK, ""},
		{"no re-check is due", 24 * time.Hour, 0, 0, StatusOK, StatusOK, ""},
		{"a clock that was set back", -time.Hour, 0, time.Minute, StatusOK, StatusOK, ""},
	} {
		recheckEvery.Store(&cadence{pause: tc.pause, since: time.Now().Add(-48 * time.Hour)})
		StoreReport(Report{Status: tc.status, CheckedAt: time.Now().Add(-tc.age), Drifts: found, took: tc.took})
		got, ok := LatestReport()
		if !ok || got.Status != tc.want || (got.Stale == "") != (tc.stale == "") || !strings.Contains(got.Stale, tc.stale) {
			t.Errorf("%s: status %s, stale %q; want %s, %q", tc.what, got.Status, got.Stale, tc.want, tc.stale)
		}
		if want := int64(max(0, tc.age) / time.Second); got.AgeSeconds != want {
			t.Errorf("%s: age %d s, want %d", tc.what, got.AgeSeconds, want)
		}
		if len(got.Drifts) != 1 {
			t.Errorf("%s: what the check found is gone: %+v", tc.what, got.Drifts)
		}
	}

	// The wall clock is set while a report stands: how old that is says the clock
	// that runs on.
	recheckEvery.Store(&cadence{pause: time.Minute, since: time.Now().Add(-48 * time.Hour)})
	for what, tc := range map[string]struct {
		set, age time.Duration
		want     string
	}{
		"set back over a check that hangs": {-time.Hour, 10 * time.Minute, StatusUnchecked},
		"set forward":                      {time.Hour, 10 * time.Second, StatusOK},
	} {
		StoreReport(Report{Status: StatusOK, CheckedAt: time.Now().Add(-tc.age - tc.set).UTC(), read: time.Now().Add(-tc.age)})
		if got, _ := LatestReport(); got.Status != tc.want || got.AgeSeconds != int64(tc.age/time.Second) {
			t.Errorf("the clock %s: status %s, age %d s; want %s, %s", what, got.Status, got.AgeSeconds, tc.want, tc.age)
		}
	}

	// A check that waited behind a lock says nothing about how long the next takes;
	// two that took as long do.
	for what, tc := range map[string]struct {
		before time.Duration
		want   string
	}{
		"waited":                  {time.Second, StatusUnchecked},
		"takes that long":         {10 * time.Minute, StatusOK},
		"is the first of its own": {0, StatusOK},
	} {
		StoreReport(Report{Status: StatusOK, read: time.Now().Add(-5 * time.Minute), took: 10 * time.Minute, tookBefore: tc.before})
		if got, _ := LatestReport(); got.Status != tc.want {
			t.Errorf("a check that %s: status %s five minutes later, want %s", what, got.Status, tc.want)
		}
	}

	// contract.recheck_interval turned on, or shortened, over an old report: the
	// first re-check on the new pause is only beginning.
	StoreReport(Report{Status: StatusOK, CheckedAt: time.Now().Add(-10 * time.Hour)})
	for _, was := range []time.Duration{0, 24 * time.Hour} {
		recheckEvery.Store(&cadence{pause: was, since: time.Now().Add(-48 * time.Hour)})
		RecheckingEvery(time.Minute)
		RecheckingEvery(time.Minute)
		if got, _ := LatestReport(); got.Status != StatusOK {
			t.Errorf("a pause of %s until now: status %s (%s), want ok", was, got.Status, got.Stale)
		}
	}
	recheckEvery.Load().since = time.Now().Add(-4 * time.Minute)
	RecheckingEvery(time.Minute) // says the same pause again
	if got, _ := LatestReport(); got.Status != StatusUnchecked {
		t.Errorf("four minutes on the new pause: status %s, want unchecked", got.Status)
	}
}
