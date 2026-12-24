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
	t.Cleanup(func() { latestReport.Store(before); RecheckingEvery(0) })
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
		RecheckingEvery(tc.pause)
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
}
