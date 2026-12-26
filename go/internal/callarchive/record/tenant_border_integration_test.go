//go:build integration

package record_test

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/callarchive"
	"github.com/GottZ/ctx/internal/callarchive/record"
	"github.com/GottZ/ctx/internal/httpx"
	"github.com/GottZ/ctx/internal/store"
)

// What decides whose rows are written and whose are deleted (#698 points 1
// to 3, B, G, K, L; #741 points 1, 6, 7), each with a second tenant beside
// the one it is about.
//
//	go test -tags=integration ./internal/callarchive/record/ -run 'TestBorder' -count=1 -v

// border is a fixture with two recording tenants, A (scopes bd-a1, bd-a2)
// and B (bd-b1).
func border(t *testing.T, opts record.Options) (f *fixture, a, b string) {
	t.Helper()
	f = newFixture(t, opts)
	a = f.tenant(t, "border-a", "bd-a1", "bd-a2")
	b = f.tenant(t, "border-b", "bd-b1")
	f.setPolicy(func(p *record.Policy) { p.Tenants = map[string]bool{a: true, b: true} })
	return f, a, b
}

// begin starts an attempt of a call over scopes that shows blocks.
func (f *fixture) begin(t *testing.T, blocks []string, scopes ...string) httpx.TapAttempt {
	t.Helper()
	c := callarchive.NewCall("guard-verdict")
	c.Scopes, c.Sensitivity, c.BlockIDs = scopes, "internal", blocks
	anchor(t, c)
	at := f.rec.Begin(callarchive.WithCall(context.Background(), c), httpx.WireOpenAIChat, "/v1/chat/completions", []byte(`{"messages":[]}`))
	if at == nil {
		t.Fatal("the call was not admitted")
	}
	return at
}

// hold runs sql in a transaction that stays open until release.
func (f *fixture) hold(t *testing.T, sql string, args ...any) (release func()) {
	t.Helper()
	ctx := context.Background()
	tx, err := f.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, sql, args...); err != nil {
		_ = tx.Rollback(ctx)
		t.Fatal(err)
	}
	release = func() { _ = tx.Rollback(ctx) }
	t.Cleanup(release)
	return release
}

// TestBorderAHeldLockHoldsItsRowsAlone (#698 point K): tenant A's delete
// holds, or waits for, A's run gate, or a delete holds a block A's rows show.
// A's rows step aside; B's are written meanwhile, although there are more
// rows of A than writer slots and more than the queue holds. Once the lock is
// gone A's rows are written too, none lost to a timeout, and nothing stays
// on the memory account. Before, two rows of A took both slots, and B's rows
// waited, then the queue dropped them.
func TestBorderAHeldLockHoldsItsRowsAlone(t *testing.T) {
	const runGate = `SELECT pg_advisory_xact_lock(hashtext('ctx:run-tenant'), hashtext($1::uuid::text))`
	for _, c := range []struct {
		name string
		hold func(f *fixture, a, block string) (release func())
	}{
		{"the run gate", func(f *fixture, a, _ string) func() { return f.hold(t, runGate, a) }},
		{"a delete waiting for the run gate", func(f *fixture, a, _ string) func() {
			// A run of A writes; the delete's exclusive request waits behind
			// it, and a waiting delete is not passed by new shared holders.
			run := f.hold(t, `SELECT pg_advisory_xact_lock_shared(hashtext('ctx:run-tenant'), hashtext($1::uuid::text))`, a)
			done := make(chan struct{})
			go func() {
				defer close(done)
				tx, err := f.pool.Begin(context.Background())
				if err != nil {
					return
				}
				defer func() { _ = tx.Rollback(context.Background()) }()
				_, _ = tx.Exec(context.Background(), runGate, a)
			}()
			f.waitingOn(t, runGate)
			return func() { run(); <-done }
		}},
		{"a block a delete holds", func(f *fixture, _, block string) func() {
			return f.hold(t, `SELECT 1 FROM context_blocks WHERE id = $1::uuid FOR UPDATE`, block)
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			const queue = 8
			f, a, _ := border(t, record.Options{Slots: 2, MaxQueue: queue, InsertTimeout: 10 * time.Second})
			block := f.block(t, "bd-a1", "learnings", "a block of A")
			f.callShowing(t, "guard-verdict", []string{f.block(t, "bd-b1", "learnings", "a block of B")}, "bd-b1") // measures the table
			f.settle(t)
			release := c.hold(f, a, block)
			for i := range queue {
				f.callShowing(t, "guard-verdict", []string{block}, "bd-a1")
				waitFor(t, 5*time.Second, "A's row aside", func() bool { return record.ParkedForTest(f.rec) == i+1 })
			}
			for range queue {
				f.call(t, "guard-verdict", "bd-b1")
			}
			waitFor(t, 5*time.Second, "B's rows written while A's lock is held", func() bool {
				return f.rows(t, `scopes = ARRAY['bd-b1']`) == queue+1
			})
			if n := f.rows(t, `scopes = ARRAY['bd-a1']`); n != 0 {
				t.Errorf("%d rows of A written past the held lock", n)
			}
			release()
			f.settle(t)
			if n := f.rows(t, `scopes = ARRAY['bd-a1']`); n != queue {
				t.Errorf("%d rows of A after the lock was let go, want %d", n, queue)
			}
			if s := f.rec.Stats(); s.Recorded != 2*queue+1 || s.Failed != 0 || s.DroppedQueue != 0 || record.ParkedForTest(f.rec) != 0 {
				t.Errorf("stats %+v, %d rows aside; want every row recorded", s, record.ParkedForTest(f.rec))
			}
			if used := record.AccountForTest(f.rec); used != 0 {
				t.Errorf("%d B stay on the memory account", used)
			}
		})
	}
}

// TestBorderAFreeBlockPassesAHeldOne: two rows of one scope wait for two
// blocks. The one whose block is let go is written while the other's is still
// held: each try takes another row of the group.
func TestBorderAFreeBlockPassesAHeldOne(t *testing.T) {
	f, _, _ := border(t, record.Options{})
	held, freed := f.block(t, "bd-a1", "learnings", "stays held"), f.block(t, "bd-a1", "learnings", "is let go")
	const lock = `SELECT 1 FROM context_blocks WHERE id = $1::uuid FOR UPDATE`
	releaseHeld, releaseFreed := f.hold(t, lock, held), f.hold(t, lock, freed)
	for i, id := range []string{held, freed} {
		f.callShowing(t, "guard-verdict", []string{id}, "bd-a1")
		waitFor(t, 5*time.Second, "the row aside", func() bool { return record.ParkedForTest(f.rec) == i+1 })
	}
	releaseFreed()
	waitFor(t, 10*time.Second, "the row of the free block written", func() bool {
		return f.rows(t, `block_ids = ARRAY[$1::uuid]`, freed) == 1
	})
	if n := f.rows(t, `block_ids = ARRAY[$1::uuid]`, held); n != 0 {
		t.Errorf("%d rows written past the held block", n)
	}
	releaseHeld()
	f.settle(t)
	if n := f.rows(t, `true`); n != 2 {
		t.Errorf("%d rows at the end, want both", n)
	}
}

// TestBorderParkedRowsAreBounded: the rows that wait for a lock are as many
// as the queue may hold; one more of A is dropped and counted, B's rows and
// the queue's room are untouched, and a row of A whose tenant is deleted
// meanwhile is not written.
func TestBorderParkedRowsAreBounded(t *testing.T) {
	const queue = 4
	f, a, _ := border(t, record.Options{Slots: 1, MaxQueue: queue})
	release := f.hold(t, `SELECT pg_advisory_xact_lock(hashtext('ctx:run-tenant'), hashtext($1::uuid::text))`, a)
	for i := range queue {
		f.call(t, "guard-verdict", "bd-a1")
		waitFor(t, 5*time.Second, "A's row aside", func() bool { return record.ParkedForTest(f.rec) == i+1 })
	}
	f.call(t, "guard-verdict", "bd-a2")
	waitFor(t, 5*time.Second, "the row over the bound dropped", func() bool { return f.rec.Stats().DroppedQueue == 1 })
	f.call(t, "guard-verdict", "bd-b1")
	waitFor(t, 5*time.Second, "B's row written", func() bool { return f.rows(t, `scopes = ARRAY['bd-b1']`) == 1 })
	if _, err := f.pool.Exec(context.Background(), `UPDATE context_tenants SET status = 'offboarding' WHERE id = $1::uuid`, a); err != nil {
		t.Fatal(err)
	}
	release()
	f.settle(t)
	if s := f.rec.Stats(); s.Recorded != 1 || s.SkippedTenant != queue || s.Failed != 0 || f.rows(t, `true`) != 1 {
		t.Errorf("stats %+v, %d rows; want B's row alone and A's %d refused for their tenant", s, f.rows(t, `true`), queue)
	}
	if used := record.AccountForTest(f.rec); used != 0 {
		t.Errorf("%d B stay on the memory account", used)
	}
}

// TestBorderEvictionByStoredBytes (#698 points 1 and 3): the janitor drops a
// day of every tenant's rows only when the stored bytes are above
// archive.max_bytes. Not for a row of A in flight, and not for the old sum
// of a chunk that a clear of A has emptied while its counters have not
// reached the statistics; B's old day stays. Above the limit the oldest day
// goes, and no more than that.
func TestBorderEvictionByStoredBytes(t *testing.T) {
	ctx := context.Background()
	const day = 24 * time.Hour
	janitor := func(t *testing.T, f *fixture) {
		t.Helper()
		if err := f.rec.Janitor(ctx); err != nil {
			t.Fatal(err)
		}
	}
	t.Run("a row in flight", func(t *testing.T) {
		f, _, _ := border(t, record.Options{})
		f.insertOld(t, 10*day, 1, 5000, "bd-b1")
		f.insertOld(t, time.Hour, 1, 50, "bd-b1") // a newer chunk: the old one is not the last
		reached, release := record.HoldInsertForTest(f.rec)
		defer release()
		f.call(t, "guard-verdict", "bd-a1")
		<-reached
		f.setPolicy(func(p *record.Policy) { p.MaxBytes = 5100 }) // the stored bytes fit, with the row in flight they do not
		janitor(t, f)
		if n := f.rows(t, `scopes = ARRAY['bd-b1']`); n != 2 || f.rec.Stats().ChunksDropped != 0 {
			t.Errorf("B's rows: %d of 2, %d chunks dropped, for a row of A that is not stored yet", n, f.rec.Stats().ChunksDropped)
		}
		release()
		f.settle(t)
	})
	t.Run("a clear the statistics do not show yet", func(t *testing.T) {
		f, _, _ := border(t, record.Options{})
		f.insertOld(t, 10*day, 5, 1000, "bd-a1")
		f.insertOld(t, 10*day, 1, 1000, "bd-b1")
		f.insertOld(t, 5*day, 1, 1000, "bd-b1")
		janitor(t, f) // 7000 B, each old chunk's sum kept
		cfg, err := pgxpool.ParseConfig(f.pool.Config().ConnString())
		if err != nil {
			t.Fatal(err)
		}
		cfg.ConnConfig.RuntimeParams["track_counts"] = "off" // the statistics never hear of it
		quiet, err := pgxpool.NewWithConfig(ctx, cfg)
		if err != nil {
			t.Fatal(err)
		}
		defer quiet.Close()
		if n, err := store.ClearCallArchive(ctx, quiet, store.ArchiveClear{Scopes: []string{"bd-a1"}}); err != nil || n.Rows != 5 {
			t.Fatalf("clear of A: %d rows, %v", n.Rows, err)
		}
		f.setPolicy(func(p *record.Policy) { p.MaxBytes = 3000 })
		janitor(t, f)
		if n := f.rows(t, `scopes = ARRAY['bd-b1']`); n != 2 || f.rec.Stats().ChunksDropped != 0 {
			t.Errorf("B's rows: %d of 2, %d chunks dropped, although 2000 of 3000 B are stored", n, f.rec.Stats().ChunksDropped)
		}
		if s := f.rec.Stats(); s.Bytes != 2000 {
			t.Errorf("bytes %d after the run, want the 2000 stored", s.Bytes)
		}
	})
	t.Run("above the limit", func(t *testing.T) {
		f, _, _ := border(t, record.Options{})
		f.insertOld(t, 20*day, 1, 1000, "bd-a1")
		f.insertOld(t, 10*day, 1, 1000, "bd-b1")
		f.insertOld(t, 5*day, 1, 1000, "bd-b1")
		f.setPolicy(func(p *record.Policy) { p.MaxBytes = 2500 })
		janitor(t, f)
		if a, b := f.rows(t, `scopes = ARRAY['bd-a1']`), f.rows(t, `scopes = ARRAY['bd-b1']`); a != 0 || b != 2 || f.rec.Stats().ChunksDropped != 1 {
			t.Errorf("rows of A %d, of B %d, %d chunks dropped; want the oldest day alone gone", a, b, f.rec.Stats().ChunksDropped)
		}
	})
}

// TestBorderFirstRowsWaitForAMeasurement (#698 point 2): after a start, with
// the archive at its limit and no janitor run yet, the writer measures the
// table before it decides about a row: A's new rows are refused, and the
// janitor's run then finds nothing over the limit and leaves B's oldest day
// alone. With room left the first row is written.
func TestBorderFirstRowsWaitForAMeasurement(t *testing.T) {
	f, _, _ := border(t, record.Options{})
	f.insertOld(t, 10*24*time.Hour, 10, 1000, "bd-b1")
	f.setPolicy(func(p *record.Policy) { p.MaxBytes = 10_000 })
	for range 5 {
		f.call(t, "guard-verdict", "bd-a1")
	}
	f.settle(t)
	if s := f.rec.Stats(); s.Recorded != 0 || s.SkippedBudget != 5 || s.Bytes != 10_000 {
		t.Errorf("stats %+v, want the 5 rows refused beside the 10000 B stored", s)
	}
	if err := f.rec.Janitor(context.Background()); err != nil {
		t.Fatal(err)
	}
	if n := f.rows(t, `scopes = ARRAY['bd-b1']`); n != 10 {
		t.Errorf("%d of B's 10 rows after the janitor", n)
	}

	fresh := record.New(record.Options{Pool: f.pool, Policy: func() record.Policy { return *f.pol.Load() }})
	record.Install(fresh)
	f.rec = fresh
	f.setPolicy(func(p *record.Policy) { p.MaxBytes = 20_000 })
	f.call(t, "guard-verdict", "bd-a1")
	f.settle(t)
	if s := f.rec.Stats(); s.Recorded != 1 || s.Bytes <= 10_000 {
		t.Errorf("stats %+v, want the first row written and the stored bytes counted", s)
	}
}

// TestBorderNoMeasurementCostsNoRow: the table cannot be measured when the
// first rows come (here a chunk is locked; a table too large for the time an
// insert may take does the same). They are written all the same, after one
// wait, and the janitor's measurement counts them later.
func TestBorderNoMeasurementCostsNoRow(t *testing.T) {
	f, _, _ := border(t, record.Options{InsertTimeout: time.Second})
	ctx := context.Background()
	f.insertOld(t, 10*24*time.Hour, 1, 1000, "bd-b1")
	var chunk string
	if err := f.pool.QueryRow(ctx, `SELECT format('%I.%I', chunk_schema, chunk_name) FROM timescaledb_information.chunks
	  WHERE hypertable_name = 'context_call_archive'`).Scan(&chunk); err != nil {
		t.Fatal(err)
	}
	release := f.hold(t, `LOCK TABLE `+chunk+` IN ACCESS EXCLUSIVE MODE`)
	for range 3 {
		f.call(t, "guard-verdict", "bd-a1")
	}
	f.settle(t)
	if s := f.rec.Stats(); s.Recorded != 3 || s.Failed != 0 {
		t.Errorf("stats %+v, want the 3 rows written without a measurement", s)
	}
	release()
	if err := f.rec.Janitor(ctx); err != nil {
		t.Fatal(err)
	}
	if s := f.rec.Stats(); s.Bytes != f.sum(t, `true`) || s.Bytes <= 1000 {
		t.Errorf("bytes %d after the janitor, want the %d stored", s.Bytes, f.sum(t, `true`))
	}
}

// TestBorderRetentionOnTheDatabasesClock (#698 point L): the janitor's
// cutoff is on the clock the rows' times are on. The database's clock here
// runs two days behind ctxd's: a chunk that ended one and a half days before
// ctxd's now is within a retention of one day on the database's, and stays.
func TestBorderRetentionOnTheDatabasesClock(t *testing.T) {
	f, _, _ := border(t, record.Options{})
	ctx := context.Background()
	if _, err := f.pool.Exec(ctx, `CREATE FUNCTION public.now() RETURNS timestamptz LANGUAGE sql STABLE AS $$ SELECT pg_catalog.now() - interval '2 days' $$`); err != nil {
		t.Fatal(err)
	}
	cfg, err := pgxpool.ParseConfig(f.pool.Config().ConnString())
	if err != nil {
		t.Fatal(err)
	}
	cfg.ConnConfig.RuntimeParams["search_path"] = "public, pg_catalog" // public.now() is found first
	behind, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer behind.Close()
	if _, err := f.pool.Exec(ctx, `INSERT INTO context_call_archive (created_at, pipeline, scopes, stored_bytes)
	  VALUES (pg_catalog.now() - interval '60 hours', 'dream-eval', ARRAY['bd-a1'], 10),
	         (pg_catalog.now() - interval '20 days', 'dream-eval', ARRAY['bd-b1'], 10)`); err != nil {
		t.Fatal(err)
	}
	rec := record.New(record.Options{Pool: behind, Policy: func() record.Policy { return *f.pol.Load() }})
	f.setPolicy(func(p *record.Policy) { p.RetentionDays = 1 })
	if err := rec.Janitor(ctx); err != nil {
		t.Fatal(err)
	}
	if a, b := f.rows(t, `scopes = ARRAY['bd-a1']`), f.rows(t, `scopes = ARRAY['bd-b1']`); a != 1 || b != 0 {
		t.Errorf("rows of A %d, of B %d; want A's row of half a day ago on the database's clock kept, B's of 18 days gone", a, b)
	}
}

// TestBorderSettingsAsOfTheInsert (#741 point 7): what the settings said when
// an attempt began does not carry its row past a change made while it ran.
func TestBorderSettingsAsOfTheInsert(t *testing.T) {
	f, a, _ := border(t, record.Options{})
	for _, c := range []struct {
		name  string
		set   func(*record.Policy)
		count func(record.Stats) int64
	}{
		{"the pipeline taken out", func(p *record.Policy) { p.Pipelines = map[string]bool{"dream-eval": true} },
			func(s record.Stats) int64 { return s.SkippedUnlisted }},
		{"the ceiling lowered", func(p *record.Policy) { p.MaxSensitivity = "public" },
			func(s record.Stats) int64 { return s.SkippedSensitivity }},
		{"tenant A taken out", func(p *record.Policy) { delete(p.Tenants, a) },
			func(s record.Stats) int64 { return s.SkippedTenant }},
	} {
		t.Run(c.name, func(t *testing.T) {
			before := *f.pol.Load()
			defer f.pol.Store(&before)
			had := c.count(f.rec.Stats())
			atA := f.begin(t, nil, "bd-a1")
			next := before
			next.Tenants = map[string]bool{}
			for id := range before.Tenants {
				next.Tenants[id] = true
			}
			c.set(&next)
			f.pol.Store(&next)
			finishAttempt(atA)
			f.settle(t)
			if n := f.rows(t, `true`); n != 0 || c.count(f.rec.Stats()) != had+1 {
				t.Errorf("%d rows, stats %+v; want the open attempt's row refused and counted", n, f.rec.Stats())
			}
		})
	}
	finishAttempt(f.begin(t, nil, "bd-b1"))
	f.settle(t)
	if n := f.rows(t, `scopes = ARRAY['bd-b1']`); n != 1 {
		t.Errorf("under the old settings again: %d rows of B, want 1", n)
	}
}

// TestBorderABlockThatChangedTenants (#698 point B, #741 point 6): a block a
// call shows moves while the call runs. Within its tenant the row is
// written, under the scope the call read. Into another tenant's scope it is
// not: its own tenant can be deleted and the old scope's name given to a
// third before the insert, and the row, with the block's text, would be the
// third tenant's.
func TestBorderABlockThatChangedTenants(t *testing.T) {
	f, a, b := border(t, record.Options{})
	ctx := context.Background()
	moved := f.block(t, "bd-a1", "learnings", "moves within A")
	at := f.begin(t, []string{moved}, "bd-a1")
	f.move(t, moved, "bd-a1", "bd-a2")
	finishAttempt(at)
	f.settle(t)
	if n := f.rows(t, `scopes = ARRAY['bd-a1'] AND block_ids = ARRAY[$1::uuid]`, moved); n != 1 {
		t.Errorf("a block that moved within its tenant: %d rows, want 1", n)
	}

	taken := f.block(t, "bd-a1", "learnings", "moves to B")
	at = f.begin(t, []string{taken}, "bd-a1")
	f.move(t, taken, "bd-a1", "bd-b1")
	finishAttempt(at)
	f.settle(t)
	if n := f.rows(t, `block_ids = ARRAY[$1::uuid]`, taken); n != 0 || f.rec.Stats().SkippedTenant != 1 {
		t.Errorf("a block that moved to B: %d rows under A, stats %+v; want none, skipped_tenant 1", n, f.rec.Stats())
	}

	// The whole chain: moved to B, A deleted, A's scope given to C.
	last := f.block(t, "bd-a1", "learnings", "outlives A in B")
	at = f.begin(t, []string{last}, "bd-a1")
	f.move(t, last, "bd-a1", "bd-b1")
	if err := store.PruneTenant(ctx, f.pool, a, store.AuditStamp{}); err != nil {
		t.Fatal(err)
	}
	c := f.tenant(t, "border-c", "bd-a1")
	f.setPolicy(func(p *record.Policy) { p.Tenants = map[string]bool{b: true, c: true} })
	finishAttempt(at)
	f.settle(t)
	if n := f.rows(t, `scopes && ARRAY['bd-a1']`); n != 0 {
		t.Errorf("%d row(s) with B's block under the scope C got from the deleted A", n)
	}
}

// TestBorderPurgeCutsAtTheCallsStart (#698 point G): an attempt that begins
// after an unfiltered purge of A's scope, of a call that began before it (a
// fallback, or a retry), sends what the call read before the purge: its row
// is not written. A row that made it into the table between the purge's
// count and its pass goes with the pass, is counted by the dry run, and says
// when its call began. B's row and the row of a call that began later stay.
func TestBorderPurgeCutsAtTheCallsStart(t *testing.T) {
	f, a, _ := border(t, record.Options{})
	ctx := context.Background()
	call := callarchive.NewCall("guard-verdict")
	call.Scopes, call.Sensitivity, call.HomeScope, call.HomeTenant = []string{"bd-a1"}, "internal", "bd-a1", a
	attempt := func(i int) httpx.TapAttempt {
		at := f.rec.Begin(callarchive.WithAttempt(callarchive.WithCall(ctx, call), &callarchive.Attempt{Backend: "b", Index: i}),
			httpx.WireOpenAIChat, "/v1/chat/completions", []byte(`{}`))
		if at == nil {
			t.Fatal("not admitted")
		}
		return at
	}
	first := attempt(0)
	first.Failed("timeout")
	f.settle(t)
	time.Sleep(20 * time.Millisecond)
	if n := f.rows(t, `decode ? 'call_started_at' AND (decode->>'call_started_at')::timestamptz <= created_at`); n != 1 {
		t.Errorf("%d rows name their call's start, want the attempt's", n)
	}
	purge(t, f.pool, "bd-a1", store.PurgeFilter{})
	finishAttempt(attempt(1)) // the fallback begins after the purge
	f.settle(t)
	if n := f.rows(t, `scopes = ARRAY['bd-a1']`); n != 0 || f.rec.Stats().SkippedGone != 1 {
		t.Errorf("%d rows of a call that began before the purge, stats %+v; want none, skipped_gone 1", n, f.rec.Stats())
	}

	// Rows already in the table whose attempts began after the as_of of the
	// next purge: one of a call from before it, one of a later call; B's too.
	for _, r := range []struct{ scope, start string }{{"bd-a1", "-1 minute"}, {"bd-a1", "1 minute"}, {"bd-b1", "-1 minute"}} {
		if _, err := f.pool.Exec(ctx, `INSERT INTO context_call_archive (created_at, pipeline, scopes, decode)
		  VALUES (now() + interval '1 minute', 'guard-verdict', ARRAY[$1::text], jsonb_build_object('call_started_at', now() + $2::interval))`, r.scope, r.start); err != nil {
			t.Fatal(err)
		}
	}
	dry, err := store.PurgeScope(ctx, f.pool, store.PurgeQuery{Scope: "bd-a1", AllTenants: true})
	if err != nil || dry.Counted.CallArchive != 1 {
		t.Errorf("the dry run counts %d rows (err %v), want the one whose call began before it", dry.Counted.CallArchive, err)
	}
	res := purge(t, f.pool, "bd-a1", store.PurgeFilter{})
	if res.Deleted.CallArchive != 1 || f.rows(t, `scopes = ARRAY['bd-a1']`) != 1 || f.rows(t, `scopes = ARRAY['bd-b1']`) != 1 {
		t.Errorf("the purge deleted %d rows, %d of A and %d of B left; want 1, 1 and 1",
			res.Deleted.CallArchive, f.rows(t, `scopes = ARRAY['bd-a1']`), f.rows(t, `scopes = ARRAY['bd-b1']`))
	}
}

// TestRecordCountsTheBlockIDs (#741 point 1): the ids of the blocks a row
// shows count in stored_bytes, 16 bytes each: a chat session whose rows name
// every block it ever showed reaches the budget with them.
func TestRecordCountsTheBlockIDs(t *testing.T) {
	f, _, _ := border(t, record.Options{})
	var ids []string
	for i := range 50 {
		ids = append(ids, f.block(t, "bd-a1", "learnings", fmt.Sprintf("block %d", i)))
	}
	f.callShowing(t, "guard-verdict", ids[:1], "bd-a1")
	f.settle(t)
	f.callShowing(t, "guard-verdict", ids, "bd-a1")
	f.settle(t)
	var one, all int64
	if err := f.pool.QueryRow(context.Background(), `SELECT min(stored_bytes) FILTER (WHERE cardinality(block_ids) = 1),
	  min(stored_bytes) FILTER (WHERE cardinality(block_ids) = 50) FROM context_call_archive`).Scan(&one, &all); err != nil {
		t.Fatal(err)
	}
	// The two rows differ in their ids and in the digits of nothing else.
	if all-one != 49*16 {
		t.Errorf("a row of 50 blocks stores %d B, one of 1 block %d B; want 49 ids of 16 B between them", all, one)
	}
}

// TestRecordHeaderBytesAndRedirect (#698 points 21, 23): a header value that
// is no UTF-8 is in the row byte for byte, in both directions, and the row
// of a followed redirect holds the redirect's answer; the export tool's
// columns read both.
func TestRecordHeaderBytesAndRedirect(t *testing.T) {
	f, _, _ := border(t, record.Options{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		if r.URL.Path == "/old" {
			w.Header().Set("Location", "/new")
			w.Header().Set("Set-Cookie", "sid=hop")
			w.WriteHeader(http.StatusTemporaryRedirect)
			return
		}
		w.Header().Set("X-Raw", "caf\xe9")
		_, _ = io.WriteString(w, `{}`)
	}))
	defer srv.Close()
	c := callarchive.NewCall("guard-verdict")
	c.Scopes, c.Sensitivity = []string{"bd-a1"}, "internal"
	anchor(t, c)
	body := `{"messages":[]}`
	req, err := http.NewRequestWithContext(callarchive.WithCall(context.Background(), c), http.MethodPost, srv.URL+"/old", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("X-Sent", "na\xefve")
	resp, err := httpx.DoRetryOnce(httpx.PooledClient(), req, []byte(body), httpx.WireOpenAIChat)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	f.settle(t)
	var status int
	var location, raw, sent string
	var credential []string
	if err := f.pool.QueryRow(context.Background(), `SELECT (request_headers->0->'answer'->>'status')::int,
	    request_headers->0->'answer'->'headers'->'Location'->>0,
	    encode(decode(headers->'X-Raw'->0->>'base64', 'base64'), 'hex'),
	    (SELECT encode(decode(h->1->>'base64', 'base64'), 'hex') FROM jsonb_array_elements(request_headers->1->'headers') h WHERE h->>0 = 'X-Sent'),
	    credential_headers
	  FROM context_call_archive WHERE call_id = $1::uuid AND NOT request_headers->1 ? 'answer'`, c.ID).Scan(&status, &location, &raw, &sent, &credential); err != nil {
		t.Fatal(err)
	}
	if status != 307 || location != "/new" || len(credential) != 1 || credential[0] != "Set-Cookie" {
		t.Errorf("the redirect's answer: status %d Location %q, credential_headers %v; want 307, /new and its Set-Cookie", status, location, credential)
	}
	if raw != "636166e9" || sent != "6e61ef7665" {
		t.Errorf("header bytes: received %s sent %s; want them as they went on the wire", raw, sent)
	}
}
