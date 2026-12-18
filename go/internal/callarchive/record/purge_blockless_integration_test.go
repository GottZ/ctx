//go:build integration

package record_test

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/callarchive"
	"github.com/GottZ/ctx/internal/callarchive/record"
	"github.com/GottZ/ctx/internal/httpx"
	"github.com/GottZ/ctx/internal/store"
)

//	go test -tags=integration ./internal/callarchive/record/ -run 'TestRecord.*Blockless|TestRecordUnfilteredPurge' -count=1 -v

// purgeAudits counts the scope_purge audit rows of scope whose filter is
// empty (a purge of the whole scope).
func (f *fixture) purgeAudits(t *testing.T, scope string) int {
	t.Helper()
	return f.count(t, `SELECT count(*)::int FROM context_settings_audit
	  WHERE entity_type = 'scope_purge' AND entity_key = $1 AND new_value->'filter' = '{}'::jsonb`, scope)
}

func (f *fixture) count(t *testing.T, sql string, args ...any) int {
	t.Helper()
	var n int
	if err := f.pool.QueryRow(context.Background(), sql, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// countedArchive is the dry run's counted.call_archive as the API answers
// it (absent: -1).
func countedArchive(t *testing.T, c store.PurgeCounts) int {
	t.Helper()
	raw, err := json.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	v, ok := m["call_archive"].(float64)
	if !ok {
		return -1
	}
	return int(v)
}

// TestRecordUnfilteredPurgeOfAScopeWithoutBlocks (#716 round 2, P1): a
// scope that holds no block and no blob can hold rows without block_ids —
// a query's translation under its caller's home scope (#680). The dry run of
// an unfiltered purge counts them (counted.call_archive), the run with
// confirm_blocks 0 deletes them and leaves its audit row; a filtered purge
// of the same scope deletes nothing and writes no audit row, as before.
func TestRecordUnfilteredPurgeOfAScopeWithoutBlocks(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t, record.Options{})
	a := f.tenant(t, "arch-pe", "arch-pe1")
	f.setPolicy(func(p *record.Policy) { p.Tenants = map[string]bool{a: true} })
	f.call(t, "guard-verdict", "arch-pe1")
	f.call(t, "guard-verdict", "arch-pe1")
	f.settle(t)
	if n := f.rows(t, `block_ids IS NULL`); n != 2 {
		t.Fatalf("rows without block_ids %d, want 2", n)
	}

	// Filtered: a filter describes blocks; nothing matches, nothing goes.
	res := purge(t, f.pool, "arch-pe1", store.PurgeFilter{Category: "none"})
	if res.Deleted == nil || *res.Deleted != (store.PurgeDeleted{}) || f.rows(t, `true`) != 2 {
		t.Errorf("filtered purge of a scope without blocks deleted %+v, %d rows left — want nothing deleted", res.Deleted, f.rows(t, `true`))
	}
	if n := f.purgeAudits(t, "arch-pe1"); n != 0 {
		t.Errorf("%d audit rows of an unfiltered purge after the filtered one", n)
	}

	dry, err := store.PurgeScope(ctx, f.pool, store.PurgeQuery{Scope: "arch-pe1", AllTenants: true})
	if err != nil {
		t.Fatal(err)
	}
	if dry.Counted.Blocks != 0 || dry.Counted.Blobs != 0 || countedArchive(t, dry.Counted) != 2 {
		t.Errorf("dry run counted %+v (call_archive %d), want 0 blocks, 0 blobs and the 2 rows without block_ids",
			dry.Counted, countedArchive(t, dry.Counted))
	}
	res = purge(t, f.pool, "arch-pe1", store.PurgeFilter{})
	if res.Deleted == nil || res.Deleted.CallArchive != 2 {
		t.Errorf("unfiltered purge of a scope without blocks deleted %+v, want the 2 rows without block_ids", res.Deleted)
	}
	if n := f.rows(t, `true`); n != 0 {
		t.Errorf("%d rows left after the unfiltered purge, want 0", n)
	}
	if n := f.purgeAudits(t, "arch-pe1"); n != 1 {
		t.Errorf("%d audit rows of the unfiltered purge, want 1", n)
	}
}

// beginBlockless starts an attempt of a call that shows no block, anchored by
// its home scope and tenant (a request's translation), on the scope.
func (f *fixture) beginBlockless(t *testing.T, scope, tenant string) httpx.TapAttempt {
	t.Helper()
	c := callarchive.NewCall("guard-verdict")
	c.Scopes, c.Sensitivity = []string{scope}, "internal"
	c.HomeScope, c.HomeTenant = scope, tenant
	at := f.rec.Begin(callarchive.WithCall(context.Background(), c), httpx.WireOpenAIChat, "/v1/chat/completions",
		[]byte(`{"messages":[{"role":"user","content":"a query of the purged scope's caller"}]}`))
	if at == nil {
		t.Fatal("the call was not admitted")
	}
	return at
}

func finishAttempt(at httpx.TapAttempt) {
	at.Sent(nil)
	if w := at.Response(http.StatusOK, nil); w != nil {
		_, _ = w.Write([]byte(`{"choices":[]}`))
	}
	at.Done(14, true)
}

// TestRecordBlocklessRowInFlightDuringTheUnfilteredPurge (#716 round 2, P3;
// the reviewer's L-2): a call that shows no block began before an unfiltered
// purge of its scope and reaches the writer after the purge ended. Its row
// would predate the purge's as_of and land after the purge's archive pass;
// the writer finds the purge's audit row and writes nothing (skipped_gone).
// Once with a block in the scope (the purge runs its batches) and once
// without (the purge's only work is the archive). A call that begins after
// the purge is written.
func TestRecordBlocklessRowInFlightDuringTheUnfilteredPurge(t *testing.T) {
	for _, withBlock := range []bool{true, false} {
		name := "scope_without_blocks"
		if withBlock {
			name = "scope_with_a_block"
		}
		t.Run(name, func(t *testing.T) {
			f := newFixture(t, record.Options{})
			a := f.tenant(t, "arch-pif", "arch-pif1")
			f.setPolicy(func(p *record.Policy) { p.Tenants = map[string]bool{a: true} })
			if withBlock {
				f.block(t, "arch-pif1", "keep", "a block of the scope")
			}
			inFlight := f.beginBlockless(t, "arch-pif1", a)
			res := purge(t, f.pool, "arch-pif1", store.PurgeFilter{})
			finishAttempt(inFlight)
			f.settle(t)
			if n := f.rows(t, `scopes = ARRAY['arch-pif1'] AND block_ids IS NULL AND created_at <= $1`, res.AsOf); n != 0 {
				t.Errorf("%d row(s) without block_ids that predate the unfiltered purge (as_of %s) were written after it and stay", n, res.AsOf)
			}
			if s := f.rec.Stats(); s.SkippedGone != 1 {
				t.Errorf("stats %+v, want the row skipped as gone", s)
			}

			finishAttempt(f.beginBlockless(t, "arch-pif1", a))
			f.settle(t)
			if n := f.rows(t, `scopes = ARRAY['arch-pif1'] AND block_ids IS NULL`); n != 1 {
				t.Errorf("a call that began after the purge: %d rows, want 1", n)
			}
		})
	}
}

// TestRecordBlocklessRowInFlightDuringAFilteredPurge: a filtered purge
// deletes no row without block ids, so a call that shows no block and is on
// its way to the writer while one runs is written.
func TestRecordBlocklessRowInFlightDuringAFilteredPurge(t *testing.T) {
	f := newFixture(t, record.Options{})
	a := f.tenant(t, "arch-pff", "arch-pff1")
	f.setPolicy(func(p *record.Policy) { p.Tenants = map[string]bool{a: true} })
	f.block(t, "arch-pff1", "drop", "a block the filter matches")
	inFlight := f.beginBlockless(t, "arch-pff1", a)
	res := purge(t, f.pool, "arch-pff1", store.PurgeFilter{Category: "drop"})
	if res.Deleted == nil || res.Deleted.Blocks != 1 {
		t.Fatalf("filtered purge deleted %+v, want the block", res.Deleted)
	}
	finishAttempt(inFlight)
	f.settle(t)
	if n := f.rows(t, `scopes = ARRAY['arch-pff1'] AND block_ids IS NULL`); n != 1 {
		t.Errorf("a call that shows no block, in flight during a filtered purge: %d rows, want 1", n)
	}
}

// TestRecordUnfilteredPurgeWaitsForABlocklessInsert (#716 round 2, P3): a
// row without block_ids whose insert holds its scope's gate when an
// unfiltered purge reaches its archive pass. The purge waits for the insert
// to commit and then deletes the row; it does not pass it and leave it
// behind. The writer is held inside its insert by the test, which holds the
// row's tenant gate (store.HoldRunTenant, taken after the scope's).
func TestRecordUnfilteredPurgeWaitsForABlocklessInsert(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t, record.Options{InsertTimeout: 20 * time.Second})
	a := f.tenant(t, "arch-pw", "arch-pw1")
	f.setPolicy(func(p *record.Policy) { p.Tenants = map[string]bool{a: true} })

	hold, err := f.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = hold.Rollback(ctx) }()
	if _, err := hold.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext('ctx:run-tenant'), hashtext($1::uuid::text))`, a); err != nil {
		t.Fatal(err)
	}
	waiting := func() int {
		return f.count(t, `SELECT count(*)::int FROM pg_locks WHERE locktype = 'advisory' AND NOT granted`)
	}
	waitFor := func(n int) bool {
		for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
			if waiting() >= n {
				return true
			}
		}
		return false
	}

	f.call(t, "guard-verdict", "arch-pw1") // its insert now waits for the tenant gate
	if !waitFor(1) {
		t.Fatal("the writer's insert does not wait for the tenant gate the test holds")
	}
	type out struct {
		res *store.PurgeResult
		err error
	}
	done := make(chan out, 1)
	go func() {
		zero := int64(0)
		res, err := store.PurgeScope(ctx, f.pool, store.PurgeQuery{Scope: "arch-pw1", AllTenants: true, ConfirmBlocks: &zero})
		done <- out{res, err}
	}()
	barrier := waitFor(2)
	var o out
	ended := false
	select {
	case o = <-done:
		ended = true
		t.Errorf("the purge ended (deleted %+v, err %v) while a row of its scope was being inserted", o.res.Deleted, o.err)
	default:
		if !barrier {
			t.Error("the purge neither ended nor waits for the insert")
		}
	}
	if err := hold.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if !ended {
		select {
		case o = <-done:
		case <-time.After(20 * time.Second):
			t.Fatal("the purge did not end after the insert")
		}
	}
	if o.err != nil {
		t.Fatalf("purge: %v", o.err)
	}
	f.settle(t)
	if n := f.rows(t, `scopes = ARRAY['arch-pw1'] AND block_ids IS NULL AND created_at <= $1`, o.res.AsOf); n != 0 {
		t.Errorf("%d row(s) without block_ids that predate the purge stay after it", n)
	}
	if o.res.Deleted == nil || o.res.Deleted.CallArchive != 1 {
		t.Errorf("the purge deleted %+v, want the row it waited for", o.res.Deleted)
	}
	if s := f.rec.Stats(); s.Recorded != 1 {
		t.Errorf("stats %+v, want the row written before the purge's archive pass", s)
	}
}
