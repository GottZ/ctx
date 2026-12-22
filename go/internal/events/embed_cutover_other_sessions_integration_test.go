//go:build integration

// What else is connected to the database while a swap runs (issues #651 and
// #706):
//
//   - a guard batch holds the writes of context_blocks for as long as it
//     checks its blocks; a confirm and a rollback waited for it on the table
//     and ended at their 5 s lock timeout. They wait on the round lock now,
//     and the batch ends with the block in hand (#706, point 1);
//
//   - the answer to a lock timeout names who holds the lock (#706, point 2);
//
//   - a settings or type write that read "no model" and commits after the
//     first confirm left a row bound to no model (#651, point 10);
//
//   - a cosine in the environment of another instance, and an instance of an
//     older release, went unseen (#651, points 5 and 7).
//
//     go test -tags=integration ./internal/events/ -run 'TestSwapBesideAGuardBatch|TestSwapNames|TestFirstConfirmStamps|TestStampingWrites|TestSwapSees' -count=1 -v
package events

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/blocktype"
	"github.com/GottZ/ctx/internal/config"
	"github.com/GottZ/ctx/internal/embedmigration"
	"github.com/GottZ/ctx/internal/guard"
	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

// gbPausedPool hands a guard batch a transaction that stops before its first
// savepoint, the pick's, until resume: the batch holds its locks and its
// binding then.
type gbPausedPool struct {
	*pgxpool.Pool
	paused, release chan struct{}
	once            sync.Once
}

func (p *gbPausedPool) resume() { p.once.Do(func() { close(p.release) }) }

func (p *gbPausedPool) BeginTx(ctx context.Context, opts pgx.TxOptions) (pgx.Tx, error) {
	tx, err := p.Pool.BeginTx(ctx, opts)
	return &gbPausedTx{Tx: tx, p: p}, err
}

type gbPausedTx struct {
	pgx.Tx
	p    *gbPausedPool
	done bool
}

func (t *gbPausedTx) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	if !t.done && strings.HasPrefix(sql, "SAVEPOINT ") {
		t.done = true
		close(t.p.paused)
		<-t.p.release
	}
	return t.Tx.Exec(ctx, sql, args...)
}

func TestSwapBesideAGuardBatch(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	defer resetCutoverFixture(t, pool)
	migID := seedConfirmReady(t, pool, 0)
	for i, title := range []string{"gb a", "gb b", "gb c"} {
		seedBothSpaces(t, pool, title, 2*time.Hour, verifyUnitVec(uint64(i+1)), verifyUnitVec(uint64(i+11)), migToModel)
	}
	undecided := func() (n int) {
		t.Helper()
		if err := pool.QueryRow(ctx, `SELECT count(*)::int FROM context_blocks WHERE title LIKE 'gb %' AND metadata->>'guard_checked_at' IS NULL`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	reg := blocktype.NewRegistry()

	for _, c := range []struct {
		name   string
		action func() error
		left   int // blocks the batch did not get to
	}{
		{"confirm", func() error {
			_, err := ConfirmEmbedMigration(ctx, pool, backends.NewPool(pool, nil), migID)
			return err
		}, 2},
		{"rollback", func() error {
			_, err := RollbackEmbedMigration(ctx, pool, backends.NewPool(pool, nil), migID, "issue 706")
			return err
		}, 1},
	} {
		if err := reg.Reload(ctx, pool); err != nil { // the first confirm stamps the type rows
			t.Fatal(err)
		}
		pp := &gbPausedPool{Pool: pool, paused: make(chan struct{}), release: make(chan struct{})}
		batch := make(chan error, 1)
		go func() {
			_, err := guard.RunGuardBatch(ctx, pp, reg.Snapshot(), 100, config.Defaults().GuardSearch())
			batch <- err
		}()
		select {
		case <-pp.paused:
		case err := <-batch:
			t.Fatalf("%s: the batch ended (%v) before its pick", c.name, err)
		}
		defer pp.resume() // before the fixture is reset, should the test end here
		swap := make(chan error, 1)
		go func() { swap <- c.action() }()
		waitForWaitingSession(t, pool)
		if err := guardWriteWithin(ctx, pool, `UPDATE context_blocks SET tags = tags WHERE title = 'gb a'`); err != nil {
			t.Errorf("a block write while the %s waited for a guard batch = %v, want it to go through", c.name, err)
		}
		select {
		case err := <-swap:
			t.Fatalf("%s beside a guard batch that holds its locks for 6 s = %v, want it to wait", c.name, err)
		case <-time.After(6 * time.Second): // past the 5 s of the table locks
		}
		pp.resume()
		if err := <-batch; err != nil {
			t.Errorf("%s: the batch = %v", c.name, err)
		}
		if err := <-swap; err != nil {
			t.Fatalf("%s after the batch = %v, want it through", c.name, err)
		}
		if n := undecided(); n != c.left {
			t.Errorf("%s: %d blocks without a decision after the batch, want %d: it ends with the block in hand once a swap waits", c.name, n, c.left)
		}
	}
}

// guardWriteWithin runs one statement whose lock waits end after a second.
func guardWriteWithin(ctx context.Context, pool *pgxpool.Pool, sql string) error {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `SET LOCAL lock_timeout = '1s'`); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, sql); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// While a swap holds the round lock, the scheduler's guard turn does nothing,
// leaves the last run's time alone, stays pending and looks again soon.
func TestGuardTurnBesideASwapStaysPending(t *testing.T) {
	f := newGuardDeferralFixture(t)
	ctx := context.Background()
	f.s.NotifyBlockWrite(f.review[1])
	swap, err := f.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = swap.Rollback(ctx) }()
	if err := holdEmbedArmRounds(ctx, swap); err != nil {
		t.Fatal(err)
	}
	wait := f.s.guardTick(ctx)
	ran, _, _ := f.s.LastArmRuns()
	if n := f.undecided(t); wait != guardYieldWait || !ran.IsZero() || !f.pending() || n != 2 {
		t.Errorf("guard turn beside a swap: next look in %v, last run %v, pending %v, %d blocks undecided; want %v, none, true, 2", wait, ran, f.pending(), n, guardYieldWait)
	}
	if err := swap.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	wait = f.s.guardTick(ctx)
	ran, _, _ = f.s.LastArmRuns()
	if n := f.undecided(t); wait != guardInterval || ran.IsZero() || n != 0 {
		t.Errorf("guard turn after the swap: next look in %v, last run %v, %d blocks undecided; want %v, a time, 0", wait, ran, n, guardInterval)
	}
}

func TestSwapNamesTheHolderOfALock(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	defer resetCutoverFixture(t, pool)
	migID := seedConfirmReady(t, pool, 0)
	bpool := func() *backends.Pool { return backends.NewPool(pool, nil) }
	confirm := func() error {
		_, err := ConfirmEmbedMigration(ctx, pool, bpool(), migID)
		return err
	}
	// Each action once beside the holder, then alone, so the next finds the
	// migration in the state it acts on.
	for _, c := range []struct {
		name, hold, mode, table string
		action                  func() error
	}{
		{"confirm beside a reader", `SELECT count(*) FROM context_blocks`, "AccessShareLock", "context_blocks", confirm},
		{"rollback beside a writer", `UPDATE context_blocks SET tags = tags`, "AccessShareLock", "context_blocks", func() error {
			_, err := RollbackEmbedMigration(ctx, pool, bpool(), migID, "issue 706")
			return err
		}},
	} {
		cfg := pool.Config().ConnConfig.Copy()
		cfg.RuntimeParams["application_name"] = "a nightly dump"
		conn, err := pgx.ConnectConfig(ctx, cfg)
		if err != nil {
			t.Fatal(err)
		}
		tx, err := conn.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(ctx, `LOCK TABLE context_blocks IN ACCESS SHARE MODE`); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(ctx, c.hold); err != nil {
			t.Fatal(err)
		}
		err = c.action()
		if err == nil {
			t.Fatalf("%s went through, want a lock timeout", c.name)
		}
		for _, want := range []string{"55P03", c.table + " is held by pid " + strconv.Itoa(int(conn.PgConn().PID())), `"a nightly dump"`, "idle in transaction", c.mode} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("%s: %v lacks %q", c.name, err, want)
			}
		}
		if err := conn.Close(ctx); err != nil {
			t.Fatal(err)
		}
		if err := c.action(); err != nil {
			t.Fatalf("%s, alone: %v", c.name, err)
		}
	}
}

// A settings write that read "no model" before the first confirm: the confirm
// waits for it and stamps its row with the model it leaves, so the row counts
// for it again after a rollback. The type writes hold the same gate
// (TestStampingWritesWaitForTheSwap).
func TestFirstConfirmStampsAWriteInFlight(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	defer resetCutoverFixture(t, pool)
	migID := seedConfirmReady(t, pool, 0)
	write, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = write.Rollback(ctx) }()
	if _, err := store.UpsertSettingStampedDisplacing(ctx, write, "query.semantic_floor", store.GlobalScope, json.RawMessage(`0.42`), nil); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := ConfirmEmbedMigration(ctx, pool, backends.NewPool(pool, nil), migID)
		done <- err
	}()
	select {
	case err := <-done:
		t.Errorf("the first confirm ended (%v) beside a settings write that read no model, want it to wait", err)
		done <- err
	case <-time.After(1500 * time.Millisecond):
	}
	if err := write.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatalf("confirm: %v", err)
	}
	var stamp string
	if err := pool.QueryRow(ctx, `SELECT COALESCE(metadata->>'embed_model', '') FROM context_settings WHERE key = 'query.semantic_floor'`).Scan(&stamp); err != nil {
		t.Fatal(err)
	}
	if stamp != migFromModel {
		t.Errorf("stamp of a floor written while no model was named = %q, want %q: without it the row counts for no model", stamp, migFromModel)
	}
}

// The writes that stamp their row wait for a swap that moves the pointer and
// carry the model that serves when they commit.
func TestStampingWritesWaitForTheSwap(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	defer resetCutoverFixture(t, pool)
	resetMigrationFixture(t, pool)
	seedConfirmReady(t, pool, 0) // registers both models
	thresholds := json.RawMessage(`{"v":1,"guard":{"threshold_duplicate":0.985,"threshold_review":0.95}}`)
	old, err := store.CreateBlockType(ctx, pool, store.BlockTypeWrite{Name: "sw-old", Scope: store.GlobalScope, Config: thresholds, StampGuardThresholds: true}, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	for name, write := range map[string]func() error{
		"a type created": func() error {
			_, err := store.CreateBlockType(ctx, pool, store.BlockTypeWrite{Name: "sw-new", Scope: store.GlobalScope, Config: thresholds, StampGuardThresholds: true}, nil, "")
			return err
		},
		"a type updated": func() error {
			_, err := store.UpdateBlockType(ctx, pool, old.ID, []string{store.GlobalScope}, store.BlockTypeUpdate{Config: thresholds,
				GuardThresholdsNamed: store.GuardThresholdNames{Duplicate: true, Review: true}}, nil, "")
			return err
		},
	} {
		if _, err := pool.Exec(ctx, `UPDATE context_embed_models SET serving = false`); err != nil {
			t.Fatal(err)
		}
		swap, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if err := embedmigration.HoldStamps(ctx, swap); err != nil {
			t.Fatal(err)
		}
		if err := embedmigration.SwitchServing(ctx, swap, migToModel); err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() { done <- write() }()
		select {
		case err := <-done:
			t.Errorf("%s: the write ended (%v) while a swap held the stamps, want it to wait", name, err)
			done <- err
		case <-time.After(700 * time.Millisecond):
		}
		if err := swap.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		if err := <-done; err != nil {
			t.Fatalf("%s: %v", name, err)
		}
	}
	for _, name := range []string{"sw-old", "sw-new"} {
		var stamp string
		if err := pool.QueryRow(ctx, `SELECT COALESCE(metadata->>'embed_model', '') FROM context_block_types WHERE name = $1`, name).Scan(&stamp); err != nil {
			t.Fatal(err)
		}
		if stamp != migToModel {
			t.Errorf("stamp of %s = %q, want %q, the model that serves when the write commits", name, stamp, migToModel)
		}
	}
}

// otherSession opens a session on the pool's database as another process
// would: named app, its last statement last.
func otherSession(t *testing.T, pool *pgxpool.Pool, app, last string) (end func()) {
	t.Helper()
	ctx := context.Background()
	cfg := pool.Config().ConnConfig.Copy()
	cfg.RuntimeParams["application_name"] = app
	conn, err := pgx.ConnectConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Exec(ctx, last); err != nil {
		t.Fatal(err)
	}
	pid := conn.PgConn().PID()
	end = func() {
		if conn.IsClosed() {
			return
		}
		_ = conn.Close(ctx)
		for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
			var n int
			if err := pool.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity WHERE pid = $1`, pid).Scan(&n); err != nil || n == 0 || time.Now().After(deadline) {
				return
			}
		}
	}
	t.Cleanup(end)
	return end
}

func TestSwapSeesTheOtherInstances(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	defer resetCutoverFixture(t, pool)
	migID := seedConfirmReady(t, pool, 0)
	bpool := func() *backends.Pool { return backends.NewPool(pool, nil) }
	const listens = `listen "ctx_settings_write"` // pgxlisten's form, the listener's last statement

	refused := func(want error, texts ...string) {
		t.Helper()
		_, err := ConfirmEmbedMigration(ctx, pool, bpool(), migID)
		if !errors.Is(err, want) {
			t.Fatalf("confirm = %v, want %v", err, want)
		}
		for _, s := range texts {
			if !strings.Contains(err.Error(), s) {
				t.Errorf("refusal %v lacks %q", err, s)
			}
		}
		if p := pointerOf(t, pool); p != "" {
			t.Errorf("pointer after the refusal = %q, want none", p)
		}
	}

	// Two sessions of one instance count as one.
	envA := otherSession(t, pool, "ctxd AAAA1111 v209 env=SEMANTIC_FLOOR,RECALL_CHECK_EPSILON", listens)
	envB := otherSession(t, pool, "ctxd AAAA1111 v209 env=SEMANTIC_FLOOR,RECALL_CHECK_EPSILON", `SELECT 1`)
	refused(ErrConfirmCosineEnv, "CTX_SEMANTIC_FLOOR, CTX_RECALL_CHECK_EPSILON in the environment of ctxd AAAA1111 (pid ")
	if _, err := ConfirmEmbedMigration(ctx, pool, bpool(), migID); strings.Count(err.Error(), "AAAA1111") != 1 {
		t.Errorf("refusal %v names one instance %d times", err, strings.Count(err.Error(), "AAAA1111"))
	}
	envA()
	envB()

	// An older release names no session; its listener gives it away. The
	// confirm refuses before it asks an endpoint anything.
	old := otherSession(t, pool, "", listens)
	refused(ErrConfirmOlderInstance, "a ctxd of an older release (pid ", ", connected since ")
	if _, err := ConfirmEmbedMigration(ctx, pool, bpool(), migID, WithEndpointProbes(func(context.Context) ([]*embedmigration.EndpointProbe, error) {
		t.Error("the confirm probed the endpoints beside an older ctxd, want the refusal first")
		return nil, nil
	})); !errors.Is(err, ErrConfirmOlderInstance) {
		t.Errorf("confirm with probes = %v, want %v", err, ErrConfirmOlderInstance)
	}
	old()

	// A named one from before the space reference (migration 211, issue #650):
	// its re-embed arm stores without holding anything to it.
	arm := otherSession(t, pool, "ctxd DDDD4444 v210 env=", listens)
	refused(embedmigration.ErrOlderArm, "ctxd DDDD4444 of schema 210 (pid ")
	arm()

	// One that connects between the preflight and the swap is seen as well.
	var late func()
	confirmBeforeSwapHook = func() { late = otherSession(t, pool, "", listens) }
	refused(ErrConfirmOlderInstance)
	confirmBeforeSwapHook = nil
	late()

	// Another instance of this release without such a value, a client that
	// listens by hand, and one that calls itself something like a ctxd are no
	// reason.
	otherSession(t, pool, "ctxd exporter", `SELECT 1`)
	otherSession(t, pool, "ctxd BBBB2222 v211 env=", listens)
	otherSession(t, pool, "psql", `LISTEN ctx_block_write`)
	if _, err := ConfirmEmbedMigration(ctx, pool, bpool(), migID); err != nil {
		t.Fatalf("confirm beside an instance of this release: %v", err)
	}

	// The way back is not refused: its answer names both.
	otherSession(t, pool, "ctxd CCCC3333 v209 env=SEMANTIC_FLOOR", `SELECT 1`)
	otherSession(t, pool, "", listens)
	t.Setenv("CTX_RECALL_CHECK_EPSILON", "0.01")
	res, err := RollbackEmbedMigration(ctx, pool, bpool(), migID, "issue 651")
	if err != nil {
		t.Fatalf("rollback: %v", err)
	}
	warns := strings.Join(res.Warnings, "\n")
	for _, want := range []string{"CTX_RECALL_CHECK_EPSILON set on this instance; CTX_SEMANTIC_FLOOR in the environment of ctxd CCCC3333 (pid ", "it applies to " + migFromModel + "'s space",
		"a ctxd of an older release (pid ", "stop it"} {
		if !strings.Contains(warns, want) {
			t.Errorf("rollback warnings lack %q:\n%s", want, warns)
		}
	}
	if strings.Contains(warns, "BBBB2222") {
		t.Errorf("rollback warnings name an instance that has nothing set:\n%s", warns)
	}
}
