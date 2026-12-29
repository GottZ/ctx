package events

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/GottZ/ctx/internal/config"
)

// TestDigestNotesDecideEveryOrder is the decision table of the background
// digest's notes (issue #525) for the orders a notification and a run can
// take: a notification of a topic map the digest wrote is no write; one that
// arrives while a run is under way is decided when the run ends, against the
// maps it reports; anything else is a write, and none is lost. The
// integration tests in digest_selftrigger_integration_test.go drive the same
// paths through PostgreSQL's notifications.
func TestDigestNotesDecideEveryOrder(t *testing.T) {
	type step struct {
		notify string   // an id to notify ("" = a write nobody knows)
		begin  int      // > 0: open a run over that many tenants
		end    []string // non-nil: end the run, reporting these maps
		panic  bool     // end the run as a panic does (no maps)
	}
	for _, c := range []struct {
		name    string
		known   []string // maps written by earlier runs
		steps   []step
		pending bool
	}{
		{"a known map, between runs", []string{"M"}, []step{{notify: "M"}}, false},
		{"a known map, during a run", []string{"M"}, []step{{begin: 1}, {notify: "M"}, {end: []string{"M"}}}, false},
		{"the run's first map before the run reports it", nil, []step{{begin: 1}, {notify: "M"}, {notify: "M"}, {end: []string{"M"}}}, false},
		{"the run's first map after the run reported it", nil, []step{{begin: 1}, {end: []string{"M"}}, {notify: "M"}}, false},
		{"another block during the run", nil, []step{{begin: 1}, {notify: "X"}, {end: []string{"M"}}}, true},
		{"the map, then another block", nil, []step{{begin: 1}, {notify: "M"}, {notify: "X"}, {end: []string{"M"}}}, true},
		{"another block, then the map", nil, []step{{begin: 1}, {notify: "X"}, {notify: "M"}, {end: []string{"M"}}}, true},
		{"two tenants, one map and another block", nil, []step{{begin: 2}, {notify: "M"}, {notify: "X"}, {end: []string{"M"}}}, true},
		{"two tenants, two maps", nil, []step{{begin: 2}, {notify: "M"}, {notify: "N"}, {end: []string{"M", "N"}}}, false},
		{"an unknown write during the run", nil, []step{{begin: 1}, {notify: ""}, {end: []string{"M"}}}, true},
		{"a run that panicked", nil, []step{{begin: 1}, {notify: "M"}, {panic: true}}, true},
		{"another block between runs", []string{"M"}, []step{{notify: "X"}}, true},
	} {
		s := &Scheduler{}
		for _, id := range c.known {
			if s.digestMaps == nil {
				s.digestMaps = map[string]digestMap{}
			}
			s.digestMaps[id] = digestMap{}
		}
		var notes *digestRunNotes
		for _, st := range c.steps {
			switch {
			case st.begin > 0:
				notes = s.beginDigestRun(st.begin)
			case st.end != nil:
				wrote := map[string][]string{}
				for _, id := range st.end {
					wrote[id] = nil
				}
				s.endDigestRun(notes, wrote)
			case st.panic:
				s.endDigestRun(notes, nil)
			default:
				s.NotifyBlockWrite(st.notify)
			}
		}
		if notes != nil {
			s.endDigestRun(notes, nil) // the deferred close: a no-op after the regular one
		}
		if s.digestPending != c.pending {
			t.Errorf("%s: digest pending %v, want %v", c.name, s.digestPending, c.pending)
		}
		if moved := s.writeGen != 0; moved != c.pending {
			t.Errorf("%s: write generation %d, want it moved only for a write (%v)", c.name, s.writeGen, c.pending)
		}
		if s.digestRun != nil {
			t.Errorf("%s: the run's notes are still open", c.name)
		}
	}
}

// TestDigestMapReportedDuringTheRunThatWroteIt (#525): a digest through
// the API wrote the map the background run under way wrote first, before that
// run reported it. The notifications of both name the run's own map; the report
// of the API's tells them apart, so a map over other scopes is written again.
func TestDigestMapReportedDuringTheRunThatWroteIt(t *testing.T) {
	for _, c := range []struct {
		name    string
		id      string
		window  []string
		pending bool
	}{
		{"over fewer scopes", "M", []string{"a"}, true},
		{"over the same", "M", []string{"b", "a"}, false},
		{"a map the run did not write, whose notification says nothing of its window", "other", []string{"a"}, true},
	} {
		s := &Scheduler{}
		notes := s.beginDigestRun(1)
		s.NotifyBlockWrite("M")
		s.DigestMapWritten(c.id, c.window)
		s.endDigestRun(notes, map[string][]string{"M": {"a", "b"}})
		if s.digestPending != c.pending || (s.writeGen != 0) != c.pending {
			t.Errorf("%s: pending %v, write generation %d; want pending %v", c.name, s.digestPending, s.writeGen, c.pending)
		}
	}
}

// TestDigestHoldTriesAFailedBuildAgainAfterADebounce (#525): the generation of
// a held tenant that cannot be built is tried once a debounce, and the tenant
// is released once it can be.
func TestDigestHoldTriesAFailedBuildAgainAfterADebounce(t *testing.T) {
	store := config.NewStore(config.Defaults())
	builds, broken := 0, true
	store.SetOverlay(func(_ context.Context, base *config.Config, _ string) (*config.Config, error) {
		builds++
		if broken {
			return nil, errors.New("the tenant's settings cannot be read")
		}
		own := *base
		return &own, nil
	})
	ctx := context.Background()
	h := &digestHold{}
	bt := backgroundTenant{scope: "held:main", id: "1"}
	h.settle(bt, bt.scope, 1, store.Snapshot(), &pgconn.PgError{Code: "22021"})
	now := time.Now()
	for _, c := range []struct {
		after    time.Duration
		mended   bool
		builds   int
		released bool
	}{
		{0, false, 1, false},
		{digestDebounce - time.Second, false, 1, false},
		{digestDebounce, false, 2, false},
		{2*digestDebounce - time.Second, true, 2, false},
		{2 * digestDebounce, true, 3, true},
	} {
		broken = !c.mended
		released := h.release(ctx, store, now.Add(c.after))
		if released != c.released || builds != c.builds {
			t.Errorf("%v after the failure: released %v after %d builds, want %v after %d", c.after, released, builds, c.released, c.builds)
		}
	}
	if h.settledAt(bt, 1) {
		t.Error("the released tenant is still settled")
	}
}
