//go:build integration

// The call archive's rows of the embed backfill and of the embedding
// migration do not wait for the pick that made their call (#751 point 1).
// A pick holds its blocks over its wire calls and commits after the last
// one; the writer locks the blocks a row names FOR KEY SHARE, so that a hard
// delete of one of them waits for the insert. Under a pick that locked FOR
// UPDATE the insert waited for the pick's commit: a refused list that went
// block by block (or a failover) kept the writer's slot, and the rows
// behind it, waiting for seconds, and a wait past the insert timeout lost
// the row as failed. The picks lock FOR NO KEY UPDATE, which a key-share
// lock does not wait for, while they still exclude each other and every
// delete and key change of their blocks.
//
// Each case refuses the list (the blocks then go one at a time) and, inside
// the first single's wire call, while the pick still holds every block,
// looks for the list's row in the archive and for a FOR UPDATE NOWAIT on a
// picked block being refused; inside the second single's call it looks for
// the first single's row, whose block the pick has written by then (an
// update of no key column) and still holds.
//
//	go test -tags=integration ./internal/events/ -run TestArchiveRowsDoNotWaitForThePick -count=1 -v
package events

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/config"
	"github.com/GottZ/ctx/internal/embed"
	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

// pickLockProbe is what the first single's wire call saw while its pick held
// the blocks: whether the list's row was in the archive, and whether a
// FOR UPDATE NOWAIT on a picked block was refused (55P03: the pick still
// held it, and would hold off a delete).
type pickLockProbe struct {
	mu       sync.Mutex
	probed   bool
	listRow  bool
	held     bool
	probeErr error
	// The second single's call: whether the first single's row was in the
	// archive while the pick held that block, after the pick wrote its
	// vector (an UPDATE that changes no key column).
	probedWritten bool
	writtenRow    bool
	writtenHeld   bool
}

// probeWritten runs once, in the call of the second block: it waits up to
// wait for the row of the single call of the block titled prev, whose vector
// the pick has written by then, and tries the lock on that block.
func (p *pickLockProbe) probeWritten(pool *pgxpool.Pool, pipeline, prev string, wait time.Duration) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.probedWritten {
		return
	}
	p.probedWritten = true
	ctx, cancel := context.WithTimeout(context.Background(), wait+5*time.Second)
	defer cancel()
	for deadline := time.Now().Add(wait); ; {
		var rows int
		if err := pool.QueryRow(ctx, `SELECT count(*)::int FROM context_call_archive
		 WHERE pipeline = $1 AND block_ids = ARRAY(SELECT id FROM context_blocks WHERE title = $2)`, pipeline, prev).Scan(&rows); err != nil {
			p.probeErr = err
			return
		}
		if rows > 0 {
			p.writtenRow = true
			break
		}
		if time.Now().After(deadline) {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	var one int
	err := pool.QueryRow(ctx, `SELECT 1 FROM context_blocks WHERE title = $1 FOR UPDATE NOWAIT`, prev).Scan(&one)
	var pgErr *pgconn.PgError
	switch {
	case errors.As(err, &pgErr) && pgErr.Code == "55P03":
		p.writtenHeld = true
	case err != nil:
		p.probeErr = err
	}
}

// probe runs once, in the first call of one block (titled block, which its
// pick holds): it waits up to wait for the row of a list of pipeline, then
// tries the lock.
func (p *pickLockProbe) probe(pool *pgxpool.Pool, pipeline, block string, wait time.Duration) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.probed {
		return
	}
	p.probed = true
	ctx, cancel := context.WithTimeout(context.Background(), wait+5*time.Second)
	defer cancel()
	for deadline := time.Now().Add(wait); ; {
		var rows int
		if err := pool.QueryRow(ctx, `SELECT count(*)::int FROM context_call_archive WHERE pipeline = $1 AND cardinality(block_ids) > 1`,
			pipeline).Scan(&rows); err != nil {
			p.probeErr = err
			return
		}
		if rows > 0 {
			p.listRow = true
			break
		}
		if time.Now().After(deadline) {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	var one int
	err := pool.QueryRow(ctx, `SELECT 1 FROM context_blocks WHERE title = $1 FOR UPDATE NOWAIT`, block).Scan(&one)
	var pgErr *pgconn.PgError
	switch {
	case errors.As(err, &pgErr) && pgErr.Code == "55P03":
		p.held = true
	case err != nil:
		p.probeErr = err
	}
}

func (p *pickLockProbe) check(t *testing.T) {
	t.Helper()
	p.mu.Lock()
	defer p.mu.Unlock()
	switch {
	case !p.probed:
		t.Fatal("no single call after the refused list — the case would prove nothing")
	case p.probeErr != nil:
		t.Fatalf("probe: %v", p.probeErr)
	case !p.held:
		t.Fatal("a FOR UPDATE NOWAIT on the block of the single's call passed inside that call: its pick no longer holds it against a delete")
	case !p.listRow:
		t.Error("the refused list's row was not in the archive while its pick held the blocks: the writer waited for the pick's commit")
	}
	switch {
	case !p.probedWritten:
		t.Fatal("no second single call — the written block's case would prove nothing")
	case !p.writtenHeld:
		t.Fatal("the first single's block was no longer held by its pick in the second single's call — the case would prove nothing")
	case !p.writtenRow:
		t.Error("the first single's row was not in the archive while its pick held the block it had written: the writer waited for the pick's commit")
	}
}

func TestArchiveRowsDoNotWaitForThePick(t *testing.T) {
	pool := ctxdSizedPool(t, testdb.SetupTestDB(t))
	ctx := context.Background()
	s := NewScheduler(pool, config.NewStore(&config.Config{}), backends.NewPool(nil, nil), StartupConfig{})
	s.embedVerifySync = true
	const blocks = 4
	// The writer's wait for the list's row: far below the insert timeout
	// (5 s), far above an insert that waits for nothing.
	const wait = 2 * time.Second

	t.Run("backfill", func(t *testing.T) {
		defer func() {
			clearBlocks(t, pool)
			_, _ = pool.Exec(ctx, `DELETE FROM context_embed_failures`)
			_, _ = pool.Exec(ctx, `DELETE FROM context_call_archive`)
		}()
		rec := arcEVRecorder(t, pool, arcEVPolicy("embed-backfill", backends.SensCredentials, store.DefaultTenantID))
		seedMarkedPending(t, s, blocks)
		var p pickLockProbe
		srv := newListEmbedServer(t, func(got []string) (int, int, time.Duration) {
			if len(got) > 1 {
				return http.StatusInternalServerError, 0, 0
			}
			p.probe(pool, "embed-backfill", got[0], wait)
			if got[0] == "blk-001" {
				p.probeWritten(pool, "embed-backfill", "blk-000", wait)
			}
			return 0, embed.TargetDims, 0
		})
		bpool := backends.NewPool(nil, nil)
		bpool.SeedSnapshotForTest([]backends.Backend{embedPoolRow("embed-a", srv.srv.URL, 100)})
		if _, err := s.backfillStep(ctx, backfillRouter(bpool, slotDispatcher(t, map[string]int{srv.srv.URL: blocks + 1})), bfCfg(0, 0), nil); err != nil {
			t.Fatalf("backfill: %v", err)
		}
		aeSettle(t, pool, rec)
		p.check(t)
		calls := len(srv.recorded())
		if st := rec.Stats(); st.Recorded != int64(calls) || st.Failed != 0 {
			t.Errorf("stats %+v after %d wire calls, want each recorded and none failed", st, calls)
		}
	})

	t.Run("migrate", func(t *testing.T) {
		defer resetMigrationFixture(t, pool)
		defer func() { _, _ = pool.Exec(ctx, `DELETE FROM context_call_archive`) }()
		rec := arcEVRecorder(t, pool, arcEVPolicy("embed-migrate", backends.SensCredentials, store.DefaultTenantID))
		seedMigrationRow(t, pool, "running")
		seedMarkedBlocks(t, func(title, content string, age time.Duration) string {
			return seedMigratableBlock(t, pool, title, content, "internal", age)
		}, blocks, 40)
		// One worker (armWorkerCap of a pool of four connections): it takes
		// every unit a round may hold, so the refused list and the singles
		// the probes compare are of one round. Two workers can share the
		// units out, and a round that holds the first block alone has
		// committed it before the second one's call, with the locking right.
		s := NewScheduler(smallPool(t, pool, 4), config.NewStore(&config.Config{}), backends.NewPool(nil, nil), StartupConfig{})
		s.embedVerifySync = true
		if n := s.armWorkerCap(); n != 1 {
			t.Fatalf("%d workers, the case needs one", n)
		}
		var p pickLockProbe
		srv := newListEmbedServer(t, func(got []string) (int, int, time.Duration) {
			if len(got) > 1 {
				return http.StatusInternalServerError, 0, 0
			}
			p.probe(pool, "embed-migrate", got[0], wait)
			if got[0] == "blk-001" {
				p.probeWritten(pool, "embed-migrate", "blk-000", wait)
			}
			return 0, embed.TargetDims, 0
		})
		bpool := backends.NewPool(nil, nil)
		bpool.SeedSnapshotForTest([]backends.Backend{embedNextPoolRow("embed-a", srv.srv.URL, 100)})
		if err := s.runEmbedMigrationCycle(ctx, backfillRouter(bpool, slotDispatcher(t, map[string]int{srv.srv.URL: blocks})), migCfg(blocks, 0)); err != nil {
			t.Fatalf("cycle: %v", err)
		}
		aeSettle(t, pool, rec)
		p.check(t)
		calls := len(srv.recorded())
		if st := rec.Stats(); st.Recorded != int64(calls) || st.Failed != 0 {
			t.Errorf("stats %+v after %d wire calls, want each recorded and none failed", st, calls)
		}
	})
}
