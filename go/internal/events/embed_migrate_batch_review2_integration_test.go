//go:build integration

// embed-parallel, part B: the findings of the second independent review of
// #657 that the migration arm's rounds answer.
//
// Run: `go test -tags=integration ./internal/events/ -run TestEmbedMigrateBatchedReview2 -count=1 -v`.
package events

import (
	"context"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/config"
	"github.com/GottZ/ctx/internal/testdb"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// lockBlockTitled holds the block titled title in a foreign transaction (the
// arms' lock-free peek still sees it, their pick skips it) until the returned
// release.
func lockBlockTitled(t *testing.T, pool *pgxpool.Pool, title string) (release func()) {
	t.Helper()
	ctx := context.Background()
	tx, err := pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		t.Fatalf("foreign tx: %v", err)
	}
	var id string
	if err := tx.QueryRow(ctx, `SELECT id::text FROM context_blocks WHERE title = $1 FOR UPDATE`, title).Scan(&id); err != nil {
		_ = tx.Rollback(ctx)
		t.Fatalf("lock %s: %v", title, err)
	}
	return func() { _ = tx.Rollback(ctx) }
}

func TestEmbedMigrateBatchedReview2_Integration(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	pool := ctxdSizedPool(t, testdb.SetupTestDB(t))
	ctx := context.Background()
	s := NewScheduler(pool, config.NewStore(&config.Config{}), backends.NewPool(nil, nil), StartupConfig{})
	s.embedVerifySync = true

	// Finding 2: the oldest pending block has no chain (credentials on a row
	// that takes no credentials), so the round that peeked it takes no
	// units. When its pick skips that block (a foreign transaction holds it)
	// and takes the next one, which has a chain, the round has no admission
	// for it: no wire call, no memo — the block goes back to the queue and a
	// later round serves it with units. Before, it went to the wire without
	// an admitter ("embed_next call site without dispatch admitter (I-D1)")
	// and earned a wire-class failure memo.
	t.Run("a_round_without_units_memoizes_nothing", func(t *testing.T) {
		defer resetMigrationFixture(t, pool)
		migID := seedMigrationRow(t, pool, "running")
		seedMigratableBlock(t, pool, "blk-cred", "a credential", "credentials", 10*time.Minute)
		seedMarkedBlocks(t, func(title, content string, age time.Duration) string {
			return seedMigratableBlock(t, pool, title, content, "internal", age)
		}, 3, 40)
		srv := newListEmbedServer(t, nil)
		row := embedNextPoolRow("embed-a", srv.srv.URL, 100)
		row.Trust = backends.TrustNoCredentials
		bpool := backends.NewPool(nil, nil)
		bpool.SeedSnapshotForTest([]backends.Backend{row})
		d := slotDispatcher(t, map[string]int{srv.srv.URL: 4})

		release := lockBlockTitled(t, pool, "blk-cred")
		time.AfterFunc(300*time.Millisecond, release)
		defer release()
		if err := s.runEmbedMigrationCycle(ctx, backfillRouter(bpool, d), migCfg(8, 0)); err != nil {
			t.Fatalf("cycle: %v", err)
		}
		type memo struct{ title, class string }
		var memos []memo
		q, err := pool.Query(ctx, `SELECT b.title, f.last_class FROM context_embed_failures f JOIN context_blocks b ON b.id = f.block_id ORDER BY b.title`)
		if err != nil {
			t.Fatal(err)
		}
		for q.Next() {
			var m memo
			if err := q.Scan(&m.title, &m.class); err != nil {
				t.Fatal(err)
			}
			memos = append(memos, m)
		}
		q.Close()
		st := readMigrationRow(t, pool, migID)
		t.Logf("wire calls %v, memos %v, counters (m/f/s) %d/%d/%d", srv.recorded(), memos, st.Migrated, st.Failed, st.Skipped)
		for _, m := range memos {
			if m.title != "blk-cred" {
				t.Errorf("memo %q on %s — a block with a chain earned a memo in a round without units", m.class, m.title)
			}
		}
		if st.Failed != 0 || st.Migrated != 3 || st.Skipped != 1 {
			t.Fatalf("counters (m/f/s) %d/%d/%d, want 3/0/1: the three blocks with a chain migrated, the credential skipped", st.Migrated, st.Failed, st.Skipped)
		}
	})
}
