//go:build integration

// embed-parallel, part B: the findings of the review bot on #657 after the
// second independent review.
//
// Run: `go test -tags=integration ./internal/events/ -run 'TestEmbedMigrateRoundsOutliveAPoolOutage|TestReloadDrainRetriesASecretLookupPastItsTime' -count=1 -v`.
package events

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/config"
	"github.com/GottZ/ctx/internal/dispatch"
	"github.com/GottZ/ctx/internal/embed"
	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

// disableOnAdmit is the dispatcher with one twist: right after the first
// admission it seeds the pool snapshot with every row disabled — a reload
// (an eject profile, every embed row switched off) that lands after the
// cycle's guard and the round's admission, before the round resolves the
// chains of the blocks it picked.
type disableOnAdmit struct {
	*dispatch.Dispatcher
	bp   *backends.Pool
	rows []backends.Backend
	once sync.Once
}

func (a *disableOnAdmit) disable() {
	a.once.Do(func() {
		off := make([]backends.Backend, len(a.rows))
		copy(off, a.rows)
		for i := range off {
			off[i].Enabled = false
		}
		a.bp.SeedSnapshotForTest(off)
	})
}

func (a *disableOnAdmit) Acquire(ctx context.Context, req dispatch.Request) (*dispatch.Lease, context.Context, error) {
	l, rc, err := a.Dispatcher.Acquire(ctx, req)
	if err == nil {
		a.disable()
	}
	return l, rc, err
}

func (a *disableOnAdmit) AcquireAny(ctx context.Context, cands []dispatch.Candidate) (int, *dispatch.Lease, context.Context, error) {
	i, l, rc, err := a.Dispatcher.AcquireAny(ctx, cands)
	if err == nil {
		a.disable()
	}
	return i, l, rc, err
}

// TestEmbedMigrateRoundsOutliveAPoolOutage (review bot on #657, finding 1):
// a reload that disables the pool's only embed row after the cycle's guard
// and the round's admission leaves no chain for any block. That is an outage
// of the pool, not a block whose sensitivity no row may receive: the blocks
// are deferred and nothing is memoized. Before, every picked block — public
// ones included — earned a sensitivity_ineligible memo with infinity, the
// pick passes such memos for good, and once the row was back the blocks
// never migrated (skipped for good, up to the cycle's quota).
func TestEmbedMigrateRoundsOutliveAPoolOutage(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	pool := ctxdSizedPool(t, testdb.SetupTestDB(t))
	ctx := context.Background()
	s := NewScheduler(pool, config.NewStore(&config.Config{}), backends.NewPool(nil, nil), StartupConfig{})
	s.embedVerifySync = true
	migID := seedMigrationRow(t, pool, "running")
	seedMarkedBlocks(t, func(title, content string, age time.Duration) string {
		return seedMigratableBlock(t, pool, title, content, "public", age)
	}, 4, 40)
	srv := newListEmbedServer(t, func([]string) (int, int, time.Duration) { return 0, embed.TargetDims, 0 })
	rows := []backends.Backend{embedNextPoolRow("embed-a", srv.srv.URL, 100)}
	bpool := backends.NewPool(nil, nil)
	bpool.SeedSnapshotForTest(rows)
	adm := &disableOnAdmit{Dispatcher: slotDispatcher(t, map[string]int{srv.srv.URL: 4}), bp: bpool, rows: rows}

	// The cycle in which the row goes away.
	if err := s.runEmbedMigrationCycle(ctx, backfillRouter(bpool, adm), migCfg(8, 0)); err != nil {
		t.Fatalf("cycle: %v", err)
	}
	var memos int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM context_embed_failures`).Scan(&memos); err != nil {
		t.Fatal(err)
	}
	st := readMigrationRow(t, pool, migID)
	t.Logf("after the outage: memos %d, counters (m/f/s) %d/%d/%d, status %s", memos, st.Migrated, st.Failed, st.Skipped, st.Status)
	if memos != 0 || st.Skipped != 0 {
		t.Errorf("%d memo(s), skipped %d after a pool outage — want none: no block's sensitivity was at fault", memos, st.Skipped)
	}

	// The row is back: every block migrates.
	bpool.SeedSnapshotForTest(rows)
	d := slotDispatcher(t, map[string]int{srv.srv.URL: 4})
	for range 3 {
		if err := s.runEmbedMigrationCycle(ctx, backfillRouter(bpool, d), migCfg(8, 0)); err != nil {
			t.Fatalf("cycle after the outage: %v", err)
		}
	}
	st = readMigrationRow(t, pool, migID)
	if got := countNextEmbedded(t, pool); got != 4 || st.Migrated != 4 {
		t.Fatalf("after the row came back: embedding_next %d, migrated %d (skipped %d) — want all 4 blocks migrated", got, st.Migrated, st.Skipped)
	}
}

// TestReloadDrainRetriesASecretLookupPastItsTime (review bot on #657, finding
// 2): the drain's deadline per attempt (#653, point 1) covers the secret
// lookups of Pool.Reload too. A lookup that outlasts it used to be logged and
// the row published without its key, and Reload returned nil — the drain took
// that for a success and stopped, and the backend went out keyless until some
// later reload. Now Reload returns the deadline before it publishes (the
// previous snapshot stays), and the drain tries again.
func TestReloadDrainRetriesASecretLookupPastItsTime(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	oldTimeout, oldPause := spaceReloadTimeout, spaceReloadRetry
	spaceReloadTimeout, spaceReloadRetry = 200*time.Millisecond, 10*time.Millisecond
	t.Cleanup(func() { spaceReloadTimeout, spaceReloadRetry = oldTimeout, oldPause })

	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	if _, err := pool.Exec(ctx,
		`INSERT INTO context_backends (name, base_url, scope, api_key_ref) VALUES ('keyed', 'https://keyed.example.com/v1', $1, 'the-ref')`,
		backends.GlobalScope); err != nil {
		t.Fatalf("seed backend: %v", err)
	}
	// The first lookup holds until its context ends (a secret store that
	// stalls); every later one answers.
	var lookups atomic.Int32
	resolver := func(ctx context.Context, _, _, _ string) (string, error) {
		if lookups.Add(1) == 1 {
			<-ctx.Done()
			return "", ctx.Err()
		}
		return "the-key", nil
	}
	bp := backends.NewPool(pool, resolver)
	ReloadAfterSpaceMoved(ctx, bp, "test", "block-1", store.ErrServingSpaceMoved)

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if v, ok := spaceReloads.Load(bp); ok && lookups.Load() > 0 && !v.(*spaceReload).running.Load() {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	key, found := "", false
	for _, b := range bp.Snapshot() {
		if b.Name == "keyed" {
			key, found = b.APIKey, true
		}
	}
	t.Logf("lookups %d, row in the snapshot %v, key %q", lookups.Load(), found, key)
	if !found || key != "the-key" {
		t.Fatalf("after the drain the row is in the snapshot: %v, with key %q — want it with its key: a lookup cut by the attempt's deadline must not publish the row keyless and end the drain", found, key)
	}
}
