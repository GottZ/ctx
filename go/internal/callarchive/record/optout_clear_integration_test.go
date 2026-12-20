//go:build integration

package record_test

import (
	"context"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/callarchive/record"
	"github.com/GottZ/ctx/internal/store"
)

// TestOptOutAndClearBesideAWaitingRow (#751 point 2): a row passes the
// opt-out check and then waits in its insert for a lock on a block it
// shows (a transaction that holds the block FOR UPDATE: a delete or a key
// change in flight). Meanwhile the tenant opts out and clears its archive.
// The clear empties the archive of every row the opt-out did not stop: it
// waits for the row that read the opt-out before it was set, and deletes it
// once it is in. Before, the clear ran beside the waiting row, did not see
// it, and the row was committed after the clear: an opted-out tenant kept a
// row it had cleared. The clear queues no lock: a row of the same tenant
// that comes while it waits is not held back by it.
//
//	go test -tags=integration ./internal/callarchive/record/ -run TestOptOutAndClearBesideAWaitingRow -count=1 -v
func TestOptOutAndClearBesideAWaitingRow(t *testing.T) {
	// An insert timeout far above the test's hold: the row must wait, not
	// give up.
	f := newFixture(t, record.Options{InsertTimeout: time.Minute})
	ctx := context.Background()
	tn := f.tenant(t, "arch-optclear", "arch-optclear-s")
	f.setPolicy(func(p *record.Policy) { p.Tenants = map[string]bool{tn: true} })
	b, err := store.UpsertBlock(ctx, f.pool, "learnings", "opt-out beside a waiting row", "content", nil, nil,
		"arch-optclear-s", true, store.SensitivityWrite{Value: backends.SensInternal}, "")
	if err != nil {
		t.Fatal(err)
	}
	other, err := store.UpsertBlock(ctx, f.pool, "learnings", "a row while the clear waits", "content", nil, nil,
		"arch-optclear-s", true, store.SensitivityWrite{Value: backends.SensInternal}, "")
	if err != nil {
		t.Fatal(err)
	}

	hold, err := f.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	released := false
	release := func() {
		if !released {
			released = true
			_ = hold.Rollback(ctx)
		}
	}
	defer release()
	if _, err := hold.Exec(ctx, `SELECT 1 FROM context_blocks WHERE id = $1::uuid FOR UPDATE`, b.ID); err != nil {
		t.Fatal(err)
	}

	f.callShowing(t, "guard-verdict", []string{b.ID}, "arch-optclear-s")
	// The writer passed the tenant's checks and waits for the block.
	waitFor(t, 10*time.Second, "the row's insert waiting for the held block", func() bool {
		var n int
		if err := f.pool.QueryRow(ctx, `SELECT count(*)::int FROM pg_stat_activity
		 WHERE datname = current_database() AND wait_event_type = 'Lock' AND query LIKE '%FOR KEY SHARE%'`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n == 1
	})

	f.setting(t, "arch-optclear-s", "true")
	scopes, err := store.TenantScopes(ctx, f.pool, tn)
	if err != nil {
		t.Fatal(err)
	}
	type cleared struct {
		n   int64
		err error
	}
	done := make(chan cleared, 1)
	go func() {
		n, err := store.ClearCallArchive(ctx, f.pool, scopes)
		done <- cleared{n, err}
	}()
	// A row of the same tenant that comes while the clear waits reads the
	// opt-out and is not written — without waiting for the clear (a clear
	// that queued for the tenant's gate would hold it, and the writer's
	// slot it takes, until the waiting row is in).
	f.callShowing(t, "guard-verdict", []string{other.ID}, "arch-optclear-s")
	waitFor(t, 5*time.Second, "the later row refused while the clear may wait", func() bool { return f.rec.Stats().SkippedTenant == 1 })
	// Without the wait a clear of a near-empty table returns in
	// milliseconds; with it, it cannot return before the block is released.
	var res cleared
	waited := false
	select {
	case res = <-done:
	case <-time.After(3 * time.Second):
		waited = true
		release()
		res = <-done
	}
	release()
	if res.err != nil {
		t.Fatalf("clear: %v", res.err)
	}
	f.settle(t)

	if n := f.rows(t, `scopes && $1::text[]`, scopes); n != 0 {
		t.Errorf("%d row(s) of the opted-out tenant after its clear (the clear deleted %d, waited for the row: %v): the row that read the opt-out before it was set was committed after the clear",
			n, res.n, waited)
	}
	if st := f.rec.Stats(); st.Recorded != 1 || st.Failed != 0 || st.SkippedTenant != 1 {
		t.Errorf("stats %+v, want the waiting row written (and cleared), the later one refused, none failed", st)
	}
	if !waited || res.n != 1 {
		t.Errorf("the clear waited for the row: %v, deleted %d — want it to wait and delete the row", waited, res.n)
	}

	// A row after the opt-out is not written, and the clear before it does
	// not wait for anything.
	f.callShowing(t, "guard-verdict", []string{b.ID}, "arch-optclear-s")
	f.settle(t)
	if n := f.rows(t, `scopes && $1::text[]`, scopes); n != 0 {
		t.Errorf("%d row(s) written after the opt-out", n)
	}
}

// waitFor polls cond until it holds or d passes.
func waitFor(t *testing.T, d time.Duration, what string, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(d); !cond(); {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}
