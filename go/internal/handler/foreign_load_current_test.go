package handler

// hourly_current of a foreign_load row (#732): whether the evaluated hour is
// the newest one that could have a verdict when the last round landed. The
// release preflight (conformance/oai/live/smoke.py) reads it for a
// pass-through target, which has no other verdict: an hour that stays in
// place because the newer one has none is no evidence of "no foreign load".

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/dispatch"
)

func TestForeignLoadHourlyCurrent(t *testing.T) {
	// The hours are UTC's, whatever zone ctxd runs in: one whose offset is no
	// whole hour turns its hour in the middle of them.
	for _, zone := range []*time.Location{time.UTC, time.FixedZone("+05:45", 5*3600+45*60), time.FixedZone("-09:30", -(9*3600 + 30*60))} {
		t.Run(zone.String(), func(t *testing.T) {
			r := newKindRig(t)
			now := r.d.now
			r.d.now = func() time.Time { return now().In(zone) }
			fail := false
			read := r.d.hourlyCalls
			r.d.hourlyCalls = func(ctx context.Context, hour time.Time) (map[string]int64, error) {
				if fail {
					return nil, errors.New("log unavailable")
				}
				return read(ctx, hour)
			}
			rows := []backends.Backend{r.row("engine-chat", "q4_batch")}
			step := func(at string, responses int64, want bool, wantHour, why string) {
				t.Helper()
				row := r.round(at, rows, true, responses)
				raw, err := json.Marshal(row)
				if err != nil {
					t.Fatal(err)
				}
				var got struct {
					HourlyCurrent *bool            `json:"hourly_current"`
					Hourly        *foreignLoadHour `json:"hourly"`
				}
				if err := json.Unmarshal(raw, &got); err != nil {
					t.Fatal(err)
				}
				hour := "none"
				if got.Hourly != nil {
					hour = got.Hourly.Hour.UTC().Format("15:04")
				}
				if got.HourlyCurrent == nil || *got.HourlyCurrent != want || hour != wantHour {
					t.Fatalf("%s: hour %s, want hourly_current %v of hour %s (%s): %s", at, hour, want, wantHour, why, raw)
				}
			}
			// Grace is 7 s: the read of an hour is due from then on.
			step("10:00:02", 1000, false, "none", "no hour evaluated")
			step("11:00:02", 1000, false, "none", "no hour evaluated")
			step("11:00:08", 1000, true, "10:00", "the hour before")
			step("11:44:59", 1000, true, "10:00", "the hour before")
			step("11:59:58", 1000, true, "10:00", "the hour before")
			step("12:00:00", 1000, true, "10:00", "hour 11 is not due yet")
			step("12:00:07", 1000, true, "11:00", "due and read")
			fail = true
			step("13:00:02", 1000, true, "11:00", "hour 12 is not due yet")
			step("13:00:07", 1000, false, "11:00", "the read of hour 12 is due and fails")
			step("13:00:08", 1000, false, "11:00", "it still fails")
			step("13:45:00", 1000, false, "11:00", "it still fails")
			fail = false
			step("13:45:05", 1000, true, "12:00", "read at last")
			step("14:00:30", 1000, false, "12:00", "the boundary round came too late: hour 13 is not compared")
			step("15:00:02", 1000, false, "12:00", "hour 13 would be the one now")
			step("16:00:02", 1000, false, "12:00", "hour 15 waits, hour 14 had no start")
			step("16:00:08", 1000, true, "15:00", "the hour before")
			step("17:00:02", 10, true, "15:00", "hour 16 is not due yet")
			step("17:00:08", 10, false, "15:00", "the engine restarted: hour 16 is not compared")
		})
	}
}

// One read of an hour serves every probed origin, each with its own count.
func TestForeignLoadOneReadServesEveryOrigin(t *testing.T) {
	r := newKindRig(t)
	other := httptest.NewServer(http.HandlerFunc(r.eng.serve))
	t.Cleanup(other.Close)
	otherOrigin, err := dispatch.NormalizeOrigin(other.URL)
	if err != nil {
		t.Fatal(err)
	}
	reads := 0
	r.d.hourlyCalls = func(context.Context, time.Time) (map[string]int64, error) {
		reads++
		return map[string]int64{r.origin: 100, otherOrigin: 40}, nil
	}
	rows := []backends.Backend{r.row("a", "q4_batch"), r.row("b", "q4_batch")}
	rows[1].Host = other.URL
	r.round("10:00:02", rows, true, 1000)
	r.round("11:00:02", rows, true, 1100)
	r.round("11:00:08", rows, true, 1100)
	want := map[string]string{r.origin: "10:00 engine=100 ctx=100 suspected=false", otherOrigin: "10:00 engine=100 ctx=40 suspected=true"}
	for _, row := range *r.d.section() {
		if got := kindHourly(row); got != want[row.Target] {
			t.Errorf("%s: %s, want %s", row.Target, got, want[row.Target])
		}
	}
	if reads != 1 {
		t.Errorf("%d reads of the one due hour, want 1", reads)
	}
}
