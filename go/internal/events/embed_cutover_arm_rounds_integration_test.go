//go:build integration

// Issue #666, point 1: "Pause the migration before the confirm or the
// rollback" could not be followed — the pause takes a running migration only,
// the confirm runs in verifying and the rollback in done, where the backfill
// arm and the dream loop's backfill are the ones whose rounds hold row locks
// over their wire calls. A round in flight past the swap's 5 s lock timeout
// failed the swap. The swap now holds the arms' rounds back itself: every
// round takes the arms' round lock shared, tried, as its first statement; the
// swap takes it exclusively before it locks anything, waits for the rounds in
// flight without a lock on context_blocks, and no round starts while it
// waits or runs.
//
//	go test -tags=integration ./internal/events/ -run 'TestSwapWaitsForTheEmbedArmRounds|TestEmbedArmRoundsPickNothingWhileASwapHoldsThem' -count=1 -v
package events

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/config"
	"github.com/GottZ/ctx/internal/dispatch"
	"github.com/GottZ/ctx/internal/embed"
	"github.com/GottZ/ctx/internal/testdb"
)

// The arms' round lock as the tests take it: a round's shared try, a swap's
// exclusive wait. Spelled out here, not taken from the production constants:
// the two tests below hold the production code on either side to this key.
const (
	testArmRoundShared    = `SELECT pg_try_advisory_xact_lock_shared(hashtext('ctx:embed_arm_round'), hashtext('context_blocks'))`
	testArmRoundExclusive = `SELECT pg_advisory_xact_lock(hashtext('ctx:embed_arm_round'), hashtext('context_blocks'))`
)

// holdRound opens a transaction that does what a round of an embed arm does
// before its wire call — the arms' round lock shared, then the row lock of
// the block titled title — and holds both until the returned func ends it.
func holdRound(t *testing.T, pool *pgxpool.Pool, title string) func() {
	t.Helper()
	ctx := context.Background()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var ok bool
	if err := tx.QueryRow(ctx, testArmRoundShared).Scan(&ok); err != nil || !ok {
		_ = tx.Rollback(ctx)
		t.Fatalf("round lock: %v %v", ok, err)
	}
	var id string
	if err := tx.QueryRow(ctx, `SELECT id::text FROM context_blocks WHERE title = $1 FOR UPDATE`, title).Scan(&id); err != nil {
		_ = tx.Rollback(ctx)
		t.Fatalf("row lock: %v", err)
	}
	done := false
	end := func() {
		if !done {
			done = true
			_ = tx.Commit(ctx)
		}
	}
	t.Cleanup(end)
	return end
}

// waitForWaitingSession waits until another session of this database waits
// on a heavyweight lock.
func waitForWaitingSession(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		var n int
		if err := pool.QueryRow(context.Background(),
			`SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND pid <> pg_backend_pid() AND wait_event_type = 'Lock'`,
		).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n > 0 {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("no session waits on a lock within 20s")
}

// swapBesideARound runs action while a round holds a block past the swap's
// 5 s lock timeout, reads context_blocks and tries a new round while the
// swap waits, then ends the round. It returns the action's error, the
// reader's, and whether the new round got the arms' round lock.
func swapBesideARound(t *testing.T, pool *pgxpool.Pool, title string, action func() error) (actionErr, readErr error, newRound bool) {
	t.Helper()
	ctx := context.Background()
	end := holdRound(t, pool, title)
	done := make(chan error, 1)
	go func() { done <- action() }()
	waitForWaitingSession(t, pool)

	// A round that starts while the swap waits: its try fails, so new
	// rounds cannot keep the swap waiting.
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := tx.QueryRow(ctx, testArmRoundShared).Scan(&newRound); err != nil {
		t.Fatalf("new round's try: %v", err)
	}
	_ = tx.Rollback(ctx)

	// A reader while the swap waits: the swap holds no lock on
	// context_blocks yet, the reader answers.
	rctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	var n int
	readErr = pool.QueryRow(rctx, `SELECT count(*)::int FROM context_blocks`).Scan(&n)
	cancel()

	// The round's wire call outlasts the 5 s lock timeout of the swap.
	time.Sleep(6 * time.Second)
	end()
	select {
	case actionErr = <-done:
	case <-time.After(40 * time.Second):
		t.Fatal("the swap did not return within 40s after the round ended")
	}
	return actionErr, readErr, newRound
}

func TestSwapWaitsForTheEmbedArmRounds(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	newBPool := func() *backends.Pool { return backends.NewPool(pool, nil) }

	t.Run("confirm", func(t *testing.T) {
		defer resetCutoverFixture(t, pool)
		migID := seedConfirmReady(t, pool, 0)
		seedBothSpaces(t, pool, "held", 2*time.Hour, verifyUnitVec(1), verifyUnitVec(2), migToModel)
		err, readErr, newRound := swapBesideARound(t, pool, "held", func() error {
			_, err := ConfirmEmbedMigration(ctx, pool, newBPool(), migID)
			return err
		})
		if err != nil {
			t.Errorf("confirm beside a round in flight: %v; want it to wait for the round and go through", err)
		}
		if readErr != nil {
			t.Errorf("a reader of context_blocks while the confirm waits for the round: %v; want an answer", readErr)
		}
		if newRound {
			t.Error("a round started while the confirm waited for the rounds in flight; want its try to fail")
		}
		if st := readMigrationRow(t, pool, migID); st.Status == "done" {
			if _, err := RollbackEmbedMigration(ctx, pool, newBPool(), migID, "test baseline restore"); err != nil {
				t.Fatalf("baseline rollback: %v", err)
			}
		}
	})

	t.Run("rollback", func(t *testing.T) {
		defer resetCutoverFixture(t, pool)
		migID := seedConfirmReady(t, pool, 0)
		seedBothSpaces(t, pool, "held", 2*time.Hour, verifyUnitVec(1), verifyUnitVec(2), migToModel)
		if _, err := ConfirmEmbedMigration(ctx, pool, newBPool(), migID); err != nil {
			t.Fatalf("confirm: %v", err)
		}
		err, readErr, newRound := swapBesideARound(t, pool, "held", func() error {
			_, err := RollbackEmbedMigration(ctx, pool, newBPool(), migID, "issue 666")
			return err
		})
		if err != nil {
			t.Errorf("rollback beside a round in flight: %v; want it to wait for the round and go through", err)
		}
		if readErr != nil {
			t.Errorf("a reader of context_blocks while the rollback waits for the round: %v; want an answer", readErr)
		}
		if newRound {
			t.Error("a round started while the rollback waited for the rounds in flight; want its try to fail")
		}
		if st := readMigrationRow(t, pool, migID); st.Status == "done" {
			if _, err := RollbackEmbedMigration(ctx, pool, newBPool(), migID, "test baseline restore"); err != nil {
				t.Fatalf("baseline rollback: %v", err)
			}
		}
	})

	t.Run("a_round_past_the_wait_refuses_the_swap", func(t *testing.T) {
		defer resetCutoverFixture(t, pool)
		saved := cutoverArmsWait
		cutoverArmsWait = "1s"
		defer func() { cutoverArmsWait = saved }()
		migID := seedConfirmReady(t, pool, 0)
		seedBothSpaces(t, pool, "held", 2*time.Hour, verifyUnitVec(1), verifyUnitVec(2), migToModel)
		end := holdRound(t, pool, "held")
		_, err := ConfirmEmbedMigration(ctx, pool, newBPool(), migID)
		end()
		if !errors.Is(err, ErrCutoverArmsBusy) {
			t.Fatalf("confirm while a round outlasts the wait: %v; want ErrCutoverArmsBusy", err)
		}
		if st := readMigrationRow(t, pool, migID); st.Status != "verifying" {
			t.Errorf("status after the refusal = %s, want verifying", st.Status)
		}
		if columnExistsT(t, pool, "embedding_old") {
			t.Error("embedding_old exists after the refusal: the swap wrote something")
		}
		// The refusal names the round's session, and whom it waits for itself
		// (issue #706).
		edit, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = edit.Rollback(ctx) }()
		if _, err := edit.Exec(ctx, `SET LOCAL application_name = 'an open edit'; UPDATE context_blocks SET tags = tags WHERE title = 'held'`); err != nil {
			t.Fatal(err)
		}
		stuck, held := make(chan struct{}), make(chan func(), 1)
		go func() { // the round takes its lock and then waits for the edit's row
			defer close(stuck)
			round, err := pool.Begin(ctx)
			if err != nil {
				held <- func() {}
				return
			}
			_, _ = round.Exec(ctx, testArmRoundShared)
			held <- func() { _ = round.Rollback(ctx) }
			_, _ = round.Exec(ctx, `SELECT 1 FROM context_blocks WHERE title = 'held' FOR UPDATE`)
		}()
		endRound := <-held
		waitForStatementWaiting(t, pool, "SELECT 1 FROM context_blocks WHERE title = %")
		_, err = ConfirmEmbedMigration(ctx, pool, newBPool(), migID)
		_ = edit.Rollback(ctx)
		<-stuck
		endRound()
		if !errors.Is(err, ErrCutoverArmsBusy) {
			t.Fatalf("confirm behind a round that waits itself: %v; want ErrCutoverArmsBusy", err)
		}
		for _, want := range []string{"the round lock is held by pid ", " with ShareLock", ", itself waiting for pid ", `("an open edit")`} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("refusal %v lacks %q", err, want)
			}
		}
		// The round gone, the same confirm goes through.
		if _, err := ConfirmEmbedMigration(ctx, pool, newBPool(), migID); err != nil {
			t.Fatalf("confirm after the round ended: %v", err)
		}
		if _, err := RollbackEmbedMigration(ctx, pool, newBPool(), migID, "test baseline restore"); err != nil {
			t.Fatalf("baseline rollback: %v", err)
		}
	})

	// Last: the cleanup drops the _old columns, the swap's way back.
	t.Run("cleanup", func(t *testing.T) {
		defer resetCutoverFixture(t, pool)
		migID := seedConfirmReady(t, pool, 0)
		seedBothSpaces(t, pool, "held", 2*time.Hour, verifyUnitVec(1), verifyUnitVec(2), migToModel)
		if _, err := ConfirmEmbedMigration(ctx, pool, newBPool(), migID); err != nil {
			t.Fatalf("confirm: %v", err)
		}
		err, readErr, newRound := swapBesideARound(t, pool, "held", func() error {
			return CleanupEmbedMigration(ctx, pool, migID)
		})
		if err != nil {
			t.Errorf("cleanup beside a round in flight: %v; want it to wait for the round and go through", err)
		}
		if readErr != nil {
			t.Errorf("a reader of context_blocks while the cleanup waits for the round: %v; want an answer", readErr)
		}
		if newRound {
			t.Error("a round started while the cleanup waited for the rounds in flight; want its try to fail")
		}
	})
}

// TestEmbedArmRoundsPickNothingWhileASwapHoldsThem: while a swap holds the
// arms' round lock, a round of the backfill arm and a cycle of the migration
// arm pick nothing and send nothing; once it is released they embed.
func TestEmbedArmRoundsPickNothingWhileASwapHoldsThem(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	s := NewScheduler(pool, config.NewStore(&config.Config{}), backends.NewPool(nil, nil), StartupConfig{})
	s.embedVerifySync = true

	holdSwap := func(t *testing.T) func() {
		t.Helper()
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(ctx, testArmRoundExclusive); err != nil {
			_ = tx.Rollback(ctx)
			t.Fatal(err)
		}
		done := false
		end := func() {
			if !done {
				done = true
				_ = tx.Rollback(ctx)
			}
		}
		t.Cleanup(end)
		return end
	}
	t.Run("backfill_round", func(t *testing.T) {
		defer clearBlocks(t, pool)
		seedPendingBlock(t, pool, "blk-001", time.Hour)
		srv := newListEmbedServer(t, func([]string) (int, int, time.Duration) { return 0, embed.TargetDims, 0 })
		bpool := backends.NewPool(nil, nil)
		bpool.SeedSnapshotForTest([]backends.Backend{embedPoolRow("bf", srv.srv.URL, 100)})
		d := dispatch.New(nil, dispatch.DefaultSettings())
		t.Cleanup(d.Close)

		end := holdSwap(t)
		rctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		ok, err := s.backfillOneEmbedding(rctx, backfillRouter(bpool, d), qi3Cfg(), nil)
		cancel()
		if err != nil || ok || len(srv.recorded()) != 0 || pendingCount(t, pool) != 1 {
			t.Errorf("backfill round while a swap holds the arms: (%v, %v), %d wire call(s), %d pending; want (false, nil), none, 1",
				ok, err, len(srv.recorded()), pendingCount(t, pool))
		}
		end()
		if ok, err := s.backfillOneEmbedding(ctx, backfillRouter(bpool, d), qi3Cfg(), nil); err != nil || !ok {
			t.Errorf("backfill round after the swap: (%v, %v), want (true, nil)", ok, err)
		}
	})

	t.Run("migration_cycle", func(t *testing.T) {
		defer resetMigrationFixture(t, pool)
		migID := seedMigrationRow(t, pool, "running")
		seedMigratableBlock(t, pool, "blk-001", "content", "internal", time.Hour)
		srv := newListEmbedServer(t, func([]string) (int, int, time.Duration) { return 0, embed.TargetDims, 0 })
		bpool := backends.NewPool(nil, nil)
		bpool.SeedSnapshotForTest([]backends.Backend{embedNextPoolRow("embed-a", srv.srv.URL, 100)})
		d := slotDispatcher(t, map[string]int{srv.srv.URL: 4})

		end := holdSwap(t)
		cctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		err := s.runEmbedMigrationCycle(cctx, backfillRouter(bpool, d), migCfg(8, 0))
		cancel()
		if st := readMigrationRow(t, pool, migID); err != nil || st.Migrated != 0 || len(srv.recorded()) != 0 {
			t.Errorf("migration cycle while a swap holds the arms: err %v, migrated %d, %d wire call(s); want nil, 0, none",
				err, st.Migrated, len(srv.recorded()))
		}
		end()
		if err := s.runEmbedMigrationCycle(ctx, backfillRouter(bpool, d), migCfg(8, 0)); err != nil {
			t.Fatalf("cycle after the swap: %v", err)
		}
		if st := readMigrationRow(t, pool, migID); st.Migrated != 1 {
			t.Errorf("migrated after the swap = %d, want 1", st.Migrated)
		}
	})
}
