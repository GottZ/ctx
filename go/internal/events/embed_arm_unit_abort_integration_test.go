//go:build integration

// Follow-up of #657 (issue #661): a unit the dispatcher takes away from a
// batched arm — preempted for interactive work, or reaped past its age — is
// no failure of the block its single was for. A list that fails as a whole
// goes again block by block under the units it held; while a retry is on the
// wire the units of the later retries wait idle, and they are the youngest
// background leases of the target, the first ones an interactive acquire
// preempts. The single on such a unit must leave its block to a later cycle
// (no memo, no failed count), as a list whose unit was taken does — and so
// must a single whose unit is preempted or reaped in flight.
//
// Run: `go test -tags=integration ./internal/events/ -run TestBatchedArmsBookNoFailureForATakenUnit -count=1 -v`.
package events

import (
	"context"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/config"
	"github.com/GottZ/ctx/internal/dispatch"
	"github.com/GottZ/ctx/internal/embed"
	"github.com/GottZ/ctx/internal/testdb"
)

// preemptDispatcher is a dispatcher whose policy gives url's origin slots
// slots and lets interactive demand preempt background leases there.
func preemptDispatcher(t *testing.T, set dispatch.Settings, url string, slots int) *dispatch.Dispatcher {
	t.Helper()
	d := dispatch.New(nil, set)
	t.Cleanup(d.Close)
	d.UpdatePolicy(dispatch.Policy{Targets: map[string]dispatch.TargetPolicy{
		originOf(t, url): {Slots: slots, PreemptBackground: true},
	}})
	return d
}

// interactiveDemand is interactive work on one target: acquires of the
// interactive class, each in its own goroutine — an acquire that finds the
// target full waits there, and its wait is what makes the dispatcher preempt.
type interactiveDemand struct {
	cancel context.CancelFunc
	wg     sync.WaitGroup
	mu     sync.Mutex
	leases []*dispatch.Lease
}

// demandPrincipalKey marks the contexts of interactiveDemand: the principal
// hook (dispatch.SetPrincipalHook, set by the test as ctxd sets it at boot)
// grants them a principal; every other context — the arms' — resolves to the
// zero principal and stays background.
type demandPrincipalKey struct{}

func startInteractiveDemand(d *dispatch.Dispatcher, url string, n int) *interactiveDemand {
	ctx, cancel := context.WithCancel(context.WithValue(context.Background(), demandPrincipalKey{},
		dispatch.Principal{ApiKeyID: "key-661", TenantID: "tenant-661", HomeScope: "scope-661"}))
	dm := &interactiveDemand{cancel: cancel}
	for range n {
		dm.wg.Go(func() {
			l, _, err := d.Acquire(ctx, dispatch.Request{Target: dispatch.Target{Origin: url}, Class: dispatch.ClassInteractive, Role: backends.RoleEmbed})
			if err != nil {
				return
			}
			dm.mu.Lock()
			dm.leases = append(dm.leases, l)
			dm.mu.Unlock()
		})
	}
	return dm
}

// end ends the acquires still waiting and gives every lease back.
func (dm *interactiveDemand) end() {
	if dm == nil {
		return
	}
	dm.cancel()
	dm.wg.Wait()
	dm.mu.Lock()
	defer dm.mu.Unlock()
	for _, l := range dm.leases {
		l.Release()
	}
}

// awaitPreempts waits until the dispatcher has spoken n cancels on its
// targets together (false after 5 s).
func awaitPreempts(d *dispatch.Dispatcher, n int64) bool {
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		var got int64
		for _, tg := range d.Snapshot().Targets {
			got += tg.Preempt.PreemptsTotal
		}
		if got >= n {
			return true
		}
	}
	return false
}

// firstRequestPreempted is the answer of a row (newListEmbedServer) whose
// first request is preempted on the wire: it raises interactive demand on
// the row's target — one acquire, which finds the target's one slot held by
// that request — waits until the dispatcher has preempted the request, and
// holds it until the preempt ends it. Later requests are answered at once.
type firstRequestPreempted struct {
	d         *dispatch.Dispatcher // set before the first request
	url       string
	once      sync.Once
	demand    *interactiveDemand
	preempted chan bool
}

func newFirstRequestPreempted() *firstRequestPreempted {
	return &firstRequestPreempted{preempted: make(chan bool, 1)}
}

func (f *firstRequestPreempted) answer([]string) (int, int, time.Duration) {
	first := false
	f.once.Do(func() {
		first = true
		f.demand = startInteractiveDemand(f.d, f.url, 1)
		f.preempted <- awaitPreempts(f.d, 1)
	})
	if first {
		return 0, embed.TargetDims, 10 * time.Second // ends with the preempted request
	}
	return 0, embed.TargetDims, 0
}

// await fails the test unless the first request came and was preempted.
func (f *firstRequestPreempted) await(t *testing.T) {
	t.Helper()
	select {
	case ok := <-f.preempted:
		if !ok {
			t.Fatalf("fixture: no preempt within 5 s")
		}
	case <-time.After(6 * time.Second):
		t.Fatalf("fixture: the request never reached the wire")
	}
}

// end ends the demand (the once orders the read after the first request).
func (f *firstRequestPreempted) end() {
	f.once.Do(func() {})
	f.demand.end()
}

func TestBatchedArmsBookNoFailureForATakenUnit(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	// An interactive acquire needs a principal (B8): the hook resolves the
	// demand's contexts only (demandPrincipalKey).
	dispatch.SetPrincipalHook(func(ctx context.Context) dispatch.Principal {
		p, _ := ctx.Value(demandPrincipalKey{}).(dispatch.Principal)
		return p
	})
	t.Cleanup(func() { dispatch.SetPrincipalHook(nil) })
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	s := NewScheduler(pool, config.NewStore(&config.Config{}), backends.NewPool(nil, nil), StartupConfig{})
	s.embedVerifySync = true
	seed := func(title, content string, age time.Duration) string {
		return seedMigratableBlock(t, pool, title, content, "internal", age)
	}
	memos := func(t *testing.T) int {
		t.Helper()
		var n int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM context_embed_failures`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	migrationPool := func(url string) *backends.Pool {
		bp := backends.NewPool(nil, nil)
		bp.SeedSnapshotForTest([]backends.Backend{embedNextPoolRow("embed-a", url, 100)})
		return bp
	}

	// The issue's case: a list of three fails as a whole; while the first
	// retry is on the wire, two interactive acquires arrive — one takes the
	// free slot, the other waits and preempts the youngest background lease,
	// an idle unit of a later retry. The retry on that unit defers its block:
	// no memo, no failed count, and the next cycle migrates it.
	t.Run("migration_retry_on_a_preempted_unit", func(t *testing.T) {
		defer resetMigrationFixture(t, pool)
		migID := seedMigrationRow(t, pool, "running")
		seedMarkedBlocks(t, seed, 3, 40)
		var d *dispatch.Dispatcher
		var url string
		var dm *interactiveDemand
		defer func() { dm.end() }()
		var once sync.Once
		preempted := make(chan bool, 1)
		srv := newListEmbedServer(t, func(blocks []string) (int, int, time.Duration) {
			if len(blocks) > 1 {
				return http.StatusInternalServerError, 0, 0 // the list fails as a whole: the retries
			}
			if blocks[0] == "blk-000" {
				once.Do(func() {
					dm = startInteractiveDemand(d, url, 2)
					preempted <- awaitPreempts(d, 1)
				})
			}
			return 0, embed.TargetDims, 0
		})
		url = srv.srv.URL
		// Four slots: the background share of three carries the list.
		d = preemptDispatcher(t, dispatch.DefaultSettings(), url, 4)
		router := backfillRouter(migrationPool(url), d)

		if err := s.runEmbedMigrationCycle(ctx, router, migCfg(3, 0)); err != nil {
			t.Fatalf("cycle: %v", err)
		}
		select {
		case ok := <-preempted:
			if !ok {
				t.Fatalf("fixture: no preempt within 5 s (wire calls %v)", srv.recorded())
			}
		case <-time.After(6 * time.Second):
			t.Fatalf("fixture: the first retry never ran (wire calls %v)", srv.recorded())
		}
		st := readMigrationRow(t, pool, migID)
		t.Logf("wire calls %v, counters (m/f/s) %d/%d/%d", srv.recorded(), st.Migrated, st.Failed, st.Skipped)
		if n := memos(t); n != 0 || st.Failed != 0 {
			t.Fatalf("%d memo(s), failed %d after a retry on a preempted unit — want none: the block is not at fault", n, st.Failed)
		}
		if st.Migrated != 2 || st.Status != "running" {
			t.Fatalf("migrated %d, status %q — want the two retries before the preempted one, running", st.Migrated, st.Status)
		}

		dm.end()
		if err := s.runEmbedMigrationCycle(ctx, router, migCfg(3, 0)); err != nil {
			t.Fatalf("second cycle: %v", err)
		}
		if st := readMigrationRow(t, pool, migID); st.Migrated != 3 || st.Failed != 0 || countNextEmbedded(t, pool) != 3 {
			t.Fatalf("after the demand: counters (m/f/s) %d/%d/%d, embedding_next %d — want 3/0/0 and 3", st.Migrated, st.Failed, st.Skipped, countNextEmbedded(t, pool))
		}
	})

	// A round of one block: its single is on the wire when an interactive
	// acquire finds the target full and preempts it.
	t.Run("migration_single_preempted_in_flight", func(t *testing.T) {
		defer resetMigrationFixture(t, pool)
		migID := seedMigrationRow(t, pool, "running")
		seedMarkedBlocks(t, seed, 1, 40)
		pre := newFirstRequestPreempted()
		defer pre.end()
		srv := newListEmbedServer(t, pre.answer)
		// One slot: the round's one unit takes it, the interactive acquire
		// waits and preempts that unit.
		pre.url = srv.srv.URL
		pre.d = preemptDispatcher(t, dispatch.DefaultSettings(), pre.url, 1)
		router := backfillRouter(migrationPool(pre.url), pre.d)

		start := time.Now()
		if err := s.runEmbedMigrationCycle(ctx, router, migCfg(1, 0)); err != nil {
			t.Fatalf("cycle: %v", err)
		}
		if took := time.Since(start); took > 8*time.Second {
			t.Fatalf("fixture: the preempted single ran for %v", took)
		}
		pre.await(t)
		st := readMigrationRow(t, pool, migID)
		if n := memos(t); n != 0 || st.Failed != 0 || st.Migrated != 0 {
			t.Fatalf("%d memo(s), counters (m/f/s) %d/%d/%d after a preempted single — want no memo and 0/0/0", n, st.Migrated, st.Failed, st.Skipped)
		}

		pre.end()
		if err := s.runEmbedMigrationCycle(ctx, router, migCfg(1, 0)); err != nil {
			t.Fatalf("second cycle: %v", err)
		}
		if st := readMigrationRow(t, pool, migID); st.Migrated != 1 || st.Failed != 0 {
			t.Fatalf("after the demand: counters (m/f/s) %d/%d/%d, want 1/0/0", st.Migrated, st.Failed, st.Skipped)
		}
	})

	// A follow-up link's lease can be taken as well: the head row fails the
	// single with a 502 (a class the walk goes on after), the walk goes on to
	// the next row through the non-blocking door (Q-I3), and that row's lease
	// is preempted on the wire. The walk's LAST attempt is the abort: the
	// block is deferred, not memoized for the head's failure.
	t.Run("migration_failover_link_preempted", func(t *testing.T) {
		defer resetMigrationFixture(t, pool)
		migID := seedMigrationRow(t, pool, "running")
		seedMarkedBlocks(t, seed, 1, 40)
		var headDown atomic.Bool
		headDown.Store(true)
		head := newListEmbedServer(t, func([]string) (int, int, time.Duration) {
			if headDown.Load() {
				return http.StatusBadGateway, 0, 0
			}
			return 0, embed.TargetDims, 0
		})
		pre := newFirstRequestPreempted()
		defer pre.end()
		next := newListEmbedServer(t, pre.answer)
		pre.url = next.srv.URL
		// The head is pass-through (no policy); the next row has one slot,
		// which its lease of the walk takes.
		pre.d = preemptDispatcher(t, dispatch.DefaultSettings(), pre.url, 1)
		bp := backends.NewPool(nil, nil)
		bp.SeedSnapshotForTest([]backends.Backend{embedNextPoolRow("embed-a", head.srv.URL, 100), embedNextPoolRow("embed-b", pre.url, 10)})
		router := backfillRouter(bp, pre.d)

		if err := s.runEmbedMigrationCycle(ctx, router, migCfg(1, 0)); err != nil {
			t.Fatalf("cycle: %v", err)
		}
		pre.await(t)
		st := readMigrationRow(t, pool, migID)
		t.Logf("head %v, next %v, counters (m/f/s) %d/%d/%d", head.recorded(), next.recorded(), st.Migrated, st.Failed, st.Skipped)
		if n := memos(t); n != 0 || st.Failed != 0 || st.Migrated != 0 {
			t.Fatalf("%d memo(s), counters (m/f/s) %d/%d/%d after a walk that ended on a preempted link — want no memo and 0/0/0", n, st.Migrated, st.Failed, st.Skipped)
		}

		pre.end()
		headDown.Store(false)
		if err := s.runEmbedMigrationCycle(ctx, router, migCfg(1, 0)); err != nil {
			t.Fatalf("second cycle: %v", err)
		}
		if st := readMigrationRow(t, pool, migID); st.Migrated != 1 || st.Failed != 0 {
			t.Fatalf("after the demand: counters (m/f/s) %d/%d/%d, want 1/0/0", st.Migrated, st.Failed, st.Skipped)
		}
	})

	// The order of the reads: a length refusal on an earlier link (another
	// model under to_model's name) pauses the migration although the walk
	// then ends on a taken unit — a deferral would hide the broken arming.
	t.Run("migration_refusal_before_a_preempted_link_pauses", func(t *testing.T) {
		defer resetMigrationFixture(t, pool)
		migID := seedMigrationRow(t, pool, "running")
		seedMarkedBlocks(t, seed, 1, 40)
		head := newListEmbedServer(t, func([]string) (int, int, time.Duration) { return 0, 4096, 0 })
		pre := newFirstRequestPreempted()
		defer pre.end()
		next := newListEmbedServer(t, pre.answer)
		pre.url = next.srv.URL
		pre.d = preemptDispatcher(t, dispatch.DefaultSettings(), pre.url, 1)
		prof := backends.EmbedProfiles{migFromModel: {NativeDims: 1024, StoredDims: 1024}, migToModel: {NativeDims: 1024, StoredDims: 1024}}
		headRow, nextRow := embedNextPoolRow("embed-a", head.srv.URL, 100), embedNextPoolRow("embed-b", pre.url, 10)
		headRow.EmbedProfiles, nextRow.EmbedProfiles = prof, prof
		bp := backends.NewPool(nil, nil)
		bp.SeedSnapshotForTest([]backends.Backend{headRow, nextRow})

		if err := s.runEmbedMigrationCycle(ctx, backfillRouter(bp, pre.d), migCfg(1, 0)); err != nil {
			t.Fatalf("cycle: %v", err)
		}
		pre.await(t)
		st := readMigrationRow(t, pool, migID)
		if st.Status != "paused" || st.LastErr == nil || !strings.Contains(*st.LastErr, "model guard") {
			t.Fatalf("status %q, last_error %v — want paused by the model guard", st.Status, st.LastErr)
		}
		if n := memos(t); n != 0 || countNextEmbedded(t, pool) != 0 {
			t.Fatalf("%d memo(s), %d vector(s) stored — want none", n, countNextEmbedded(t, pool))
		}
	})

	// The reaper's cancel is the other way the dispatcher takes a unit: a
	// round whose list failed holds its units over the retries, and the
	// reaper ends the units past lease_max_age — the retry on the wire with
	// them. Its block is deferred like a preempted one. The reaper looks
	// every 5 s; lease_max_age 1 s keeps the list (which fails at once) out
	// of its reach, so the pass that reaps finds the retry on the wire.
	t.Run("migration_retry_on_a_reaped_unit", func(t *testing.T) {
		defer resetMigrationFixture(t, pool)
		migID := seedMigrationRow(t, pool, "running")
		seedMarkedBlocks(t, seed, 3, 40)
		var healthy atomic.Bool
		srv := newListEmbedServer(t, func(blocks []string) (int, int, time.Duration) {
			switch {
			case healthy.Load():
				return 0, embed.TargetDims, 0
			case len(blocks) > 1:
				return http.StatusInternalServerError, 0, 0
			}
			return 0, embed.TargetDims, 15 * time.Second // ends with the reaped request
		})
		set := dispatch.DefaultSettings()
		set.LeaseMaxAge, set.LeaseReapGrace = time.Second, 0
		d := preemptDispatcher(t, set, srv.srv.URL, 4)
		router := backfillRouter(migrationPool(srv.srv.URL), d)

		if err := s.runEmbedMigrationCycle(ctx, router, migCfg(3, 0)); err != nil {
			t.Fatalf("cycle: %v", err)
		}
		if calls := srv.recorded(); d.Snapshot().ReapsTotal == 0 || len(calls) != 2 || len(calls[1]) != 1 || calls[1][0] != "blk-000" {
			t.Fatalf("fixture: reaps %d, wire calls %v — want the list, then the first retry reaped on the wire", d.Snapshot().ReapsTotal, calls)
		}
		st := readMigrationRow(t, pool, migID)
		t.Logf("wire calls %v, counters (m/f/s) %d/%d/%d", srv.recorded(), st.Migrated, st.Failed, st.Skipped)
		if n := memos(t); n != 0 || st.Failed != 0 {
			t.Fatalf("%d memo(s), failed %d after a retry on a reaped unit — want none", n, st.Failed)
		}

		d.UpdateSettings(dispatch.DefaultSettings())
		healthy.Store(true)
		if err := s.runEmbedMigrationCycle(ctx, router, migCfg(3, 0)); err != nil {
			t.Fatalf("second cycle: %v", err)
		}
		if st := readMigrationRow(t, pool, migID); st.Migrated != 3 || st.Failed != 0 {
			t.Fatalf("after the reap: counters (m/f/s) %d/%d/%d, want 3/0/0", st.Migrated, st.Failed, st.Skipped)
		}
	})

	// The backfill's retries share the single path's shape (backfillSingle):
	// the same preempt of an idle unit leaves no memo there either, and the
	// next pick embeds the block.
	t.Run("backfill_retry_on_a_preempted_unit", func(t *testing.T) {
		defer clearBlocks(t, pool)
		defer func() { _, _ = pool.Exec(ctx, `DELETE FROM context_embed_failures`) }()
		seedMarkedPending(t, s, 3)
		var d *dispatch.Dispatcher
		var url string
		var dm *interactiveDemand
		defer func() { dm.end() }()
		var once sync.Once
		preempted := make(chan bool, 1)
		srv := newListEmbedServer(t, func(blocks []string) (int, int, time.Duration) {
			if len(blocks) > 1 {
				return http.StatusInternalServerError, 0, 0
			}
			if blocks[0] == "blk-000" {
				once.Do(func() {
					dm = startInteractiveDemand(d, url, 2)
					preempted <- awaitPreempts(d, 1)
				})
			}
			return 0, embed.TargetDims, 0
		})
		url = srv.srv.URL
		bpool := backends.NewPool(nil, nil)
		bpool.SeedSnapshotForTest([]backends.Backend{embedPoolRow("embed-a", url, 100)})
		d = preemptDispatcher(t, dispatch.DefaultSettings(), url, 4)
		router := backfillRouter(bpool, d)

		if _, err := s.backfillStep(ctx, router, bfCfg(0, 0), nil); err != nil {
			t.Fatalf("backfill: %v", err)
		}
		select {
		case ok := <-preempted:
			if !ok {
				t.Fatalf("fixture: no preempt within 5 s (wire calls %v)", srv.recorded())
			}
		case <-time.After(6 * time.Second):
			t.Fatalf("fixture: the first retry never ran (wire calls %v)", srv.recorded())
		}
		t.Logf("wire calls %v", srv.recorded())
		if n := memos(t); n != 0 {
			t.Fatalf("%d memo(s) after a retry on a preempted unit — want none", n)
		}
		if got := pendingCount(t, pool); got != 1 {
			t.Fatalf("pending %d, want 1 (the block of the preempted unit, deferred)", got)
		}

		dm.end()
		if _, err := s.backfillStep(ctx, router, bfCfg(0, 0), nil); err != nil {
			t.Fatalf("second backfill: %v", err)
		}
		if got := pendingCount(t, pool); got != 0 {
			t.Fatalf("pending %d after the demand, want 0", got)
		}
	})
}
