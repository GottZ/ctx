//go:build integration

package schemacontract

import (
	"context"
	"errors"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/testdb"
)

// TestRunCheckSingleFlight_ModeSourceDBOff is design/03 §7 W03-3 Gate 2's
// integration half: a context_settings row contract.mode='off' (env unset)
// must NOT disable the check — RunCheckSingleFlight's Report carries
// mode=warn/source=db AND a visible mode_source_db_off finding (design/03
// §4.4), proving the wiring end-to-end (ResolveMode's unit proof in
// mode_test.go only covers the pure function).
func TestRunCheckSingleFlight_ModeSourceDBOff(t *testing.T) {
	t.Setenv(EnvContractMode, "") // ensure no env override leaks in from the test environment
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()

	if _, err := pool.Exec(ctx,
		`INSERT INTO context_settings (scope, key, value) VALUES ('_global', 'contract.mode', '"off"')`,
	); err != nil {
		t.Fatalf("seeding contract.mode=off: %v", err)
	}

	report, err := RunCheckSingleFlight(ctx, pool)
	if err != nil {
		t.Fatalf("RunCheckSingleFlight: %v", err)
	}
	if report.Mode != ModeWarn {
		t.Errorf("Mode = %s, want %s (off from DB must not be honored)", report.Mode, ModeWarn)
	}
	if report.ModeSource != SourceDB {
		t.Errorf("ModeSource = %s, want %s", report.ModeSource, SourceDB)
	}
	found := findDrift(report.Drifts, "contract.mode")
	if found == nil {
		t.Fatalf("no mode_source_db_off finding — drifts: %+v", report.Drifts)
	}
	if found.Class != ClassModeSourceDBOff || found.Severity != SeverityParam {
		t.Errorf("got class=%s severity=%s, want %s/%s", found.Class, found.Severity, ClassModeSourceDBOff, SeverityParam)
	}
	if report.Status != StatusDrift {
		t.Errorf("Status = %s, want drift (the db-off finding alone must surface as drift)", report.Status)
	}

	// Also visible through the process-wide holder — RunCheckSingleFlight
	// must have published it, not just returned it.
	stored, ok := LatestReport()
	if !ok {
		t.Fatal("LatestReport: no report stored")
	}
	if stored.ModeSource != SourceDB || findDrift(stored.Drifts, "contract.mode") == nil {
		t.Errorf("stored report does not carry the same mode/finding: %+v", stored)
	}
}

// TestRunCheckSingleFlight_WhatItsAgeCountsBy: a check hands its report a time of
// the clock that nobody sets, and how long the check before it took.
func TestRunCheckSingleFlight_WhatItsAgeCountsBy(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	before := latestReport.Load()
	t.Cleanup(func() { latestReport.Store(before) })
	StoreReport(Report{Status: StatusOK, took: time.Hour})
	report, err := RunCheckSingleFlight(context.Background(), pool)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(report.read.String(), " m=") || !report.read.After(report.CheckedAt) {
		t.Errorf("read %s, checked_at %s: want the end of the check, with its monotonic reading, behind its begin", report.read, report.CheckedAt)
	}
	if report.took <= 0 || report.tookBefore != time.Hour {
		t.Errorf("took %s, the one before %s; want its own and the stored one's", report.took, report.tookBefore)
	}
}

// TestLatestReport_AfterACheckThatWaited: a check behind a lock reads the schema
// once the lock is gone, so its report is of now, however long it waited, and no
// re-check is overdue. Counted from the begin of the check, an ok of this moment
// read as unchecked until the next one.
func TestLatestReport_AfterACheckThatWaited(t *testing.T) {
	t.Setenv(EnvContractMode, "")
	ctx, cancel := context.WithTimeout(context.Background(), testdb.CommitHoldBound)
	defer cancel()
	pool := testdb.SetupTestDB(t)
	stored, every := latestReport.Load(), recheckEvery.Load()
	t.Cleanup(func() { latestReport.Store(stored); recheckEvery.Store(every) })
	first, err := RunCheckSingleFlight(ctx, pool)
	if err != nil || first.Status != StatusOK {
		t.Fatalf("first check: status=%s err=%v, want ok", first.Status, err)
	}
	const pause = time.Second
	recheckEvery.Store(&cadence{pause: pause, since: time.Now().Add(-time.Hour)})

	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	if _, err := tx.Exec(ctx, `LOCK TABLE context_blocks IN ACCESS EXCLUSIVE MODE`); err != nil {
		t.Fatal(err)
	}
	checked := runCheckAsync(ctx, pool)
	time.Sleep(staleAfter*(pause+first.took) + pause) // a report does not live that long
	if got, _ := LatestReport(); got.Status != StatusUnchecked {
		t.Fatalf("behind the lock: status %s, want unchecked: not the case under test", got.Status)
	}
	if err := tx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if own := <-checked; own.err != nil || own.report.Status != StatusOK {
		t.Fatalf("the check that waited: status=%s err=%v, want ok", own.report.Status, own.err)
	}
	if got, _ := LatestReport(); got.Status != StatusOK || got.Stale != "" || time.Duration(got.AgeSeconds)*time.Second >= got.took {
		t.Errorf("once the lock is gone: status %s, age %d s after a check of %s, stale %q; want ok, of now", got.Status, got.AgeSeconds, got.took, got.Stale)
	}
}

// TestRunCheckSingleFlight_EnvOverridesDBEnforce is the integration cousin
// of TestResolveMode_EnvAlwaysWins's most adversarial cell: a DB row says
// enforce, but CTX_CONTRACT_MODE=off is set — the report must resolve to
// off/env, end-to-end through the real context_settings read.
func TestRunCheckSingleFlight_EnvOverridesDBEnforce(t *testing.T) {
	t.Setenv(EnvContractMode, ModeOff)
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()

	if _, err := pool.Exec(ctx,
		`INSERT INTO context_settings (scope, key, value) VALUES ('_global', 'contract.mode', '"enforce"')`,
	); err != nil {
		t.Fatalf("seeding contract.mode=enforce: %v", err)
	}

	report, err := RunCheckSingleFlight(ctx, pool)
	if err != nil {
		t.Fatalf("RunCheckSingleFlight: %v", err)
	}
	if report.Mode != ModeOff {
		t.Errorf("Mode = %s, want %s — rot unter der alten DB>env-Annahme (db=enforce würde hier gewinnen)", report.Mode, ModeOff)
	}
	if report.ModeSource != SourceEnv {
		t.Errorf("ModeSource = %s, want %s", report.ModeSource, SourceEnv)
	}
	if findDrift(report.Drifts, "contract.mode") != nil {
		t.Error("mode_source_db_off finding present, want none — env decided, the db=enforce value was never consulted as an off-attempt")
	}
}

// TestRunCheckSingleFlight_ConcurrentBurst_ExactlyOneIntrospection is
// design/03 §7 W03-3 Gate 3's single-flight probe: N concurrent
// RunCheckSingleFlight calls must perform exactly ONE Check execution — for
// callers that arrive while the check runs, the single-flight guard
// (recheck.go) makes this a structural guarantee (such a caller waits for it
// and runs no code path that could touch checkRunCount), so the assertion is
// exact rather than "at least 1, at most N". A caller whose goroutine starts
// only after the check ended would run a second one.
func TestRunCheckSingleFlight_ConcurrentBurst_ExactlyOneIntrospection(t *testing.T) {
	t.Setenv(EnvContractMode, "")
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()

	before := checkRunCount.Load()

	const n = 12
	var wg sync.WaitGroup
	var errs int32
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := RunCheckSingleFlight(ctx, pool); err != nil {
				atomic.AddInt32(&errs, 1)
			}
		}()
	}
	wg.Wait()

	// Every caller answers the one check's report (issue #761: a caller that
	// found a check in flight returned the stored report, or an error before
	// the first report of the process).
	if e := atomic.LoadInt32(&errs); e != 0 {
		t.Fatalf("%d of %d calls errored, want none", e, n)
	}

	got := checkRunCount.Load() - before
	if got != 1 {
		t.Errorf("checkRunCount delta = %d for %d concurrent callers, want exactly 1", got, n)
	}

	if _, ok := LatestReport(); !ok {
		t.Error("LatestReport: no report stored after the burst")
	}
}

// TestRunCheckSingleFlight_ErrorSemantics_NeverServesStaleOK is design/03
// §7 W03-3 Gate 4: an introspection failure (here, a closed pool) must
// replace whatever "ok" report was stored with an unchecked one — never
// leave the old ok status readable (design/03 §4.5: "nie den alten
// ok-Stand stehen lassen").
func TestRunCheckSingleFlight_ErrorSemantics_NeverServesStaleOK(t *testing.T) {
	t.Setenv(EnvContractMode, "")
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()

	report, err := RunCheckSingleFlight(ctx, pool)
	if err != nil {
		t.Fatalf("first (healthy) RunCheckSingleFlight: %v", err)
	}
	if report.Status != StatusOK {
		t.Fatalf("first report Status = %s, want ok — drifts: %+v", report.Status, report.Drifts)
	}
	if stored, ok := LatestReport(); !ok || stored.Status != StatusOK {
		t.Fatalf("stored report after healthy run: ok=%v status=%v, want ok=true status=ok", ok, stored.Status)
	}

	pool.Close() // breaks every subsequent query on this pool

	report2, err2 := RunCheckSingleFlight(ctx, pool)
	if err2 == nil {
		t.Fatal("RunCheckSingleFlight against a closed pool: want an error")
	}
	if report2.Status != StatusUnchecked {
		t.Errorf("Status = %s, want unchecked", report2.Status)
	}

	stored, ok := LatestReport()
	if !ok {
		t.Fatal("LatestReport: no report stored")
	}
	if stored.Status != StatusUnchecked {
		t.Errorf("stored report Status = %s, want unchecked — the old ok-Stand is still readable, Gate 4 violated", stored.Status)
	}
}

// cancelOnQuery is a pgx tracer that calls cancel when a statement whose
// text holds needle starts, and records that it did.
type cancelOnQuery struct {
	needle string
	cancel func()
	fired  bool
}

func (c *cancelOnQuery) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	if strings.Contains(data.SQL, c.needle) {
		c.fired = true
		c.cancel()
	}
	return ctx
}

func (c *cancelOnQuery) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

// waitCheckOver waits until no check runs.
func waitCheckOver(t *testing.T) {
	t.Helper()
	for deadline := time.Now().Add(30 * time.Second); checkBegan.Load() != nil; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("a check still runs after 30 s")
		}
	}
}

// TestRunCheckSingleFlight_CallerGoneAtTheModeStoresAWholeReport: a caller goes
// away in the last read of its check, that of contract.mode. The check stores
// what it found, with the mode the database holds. Before, the read failed with
// the caller, and the report was stored with the mode warn that an unset
// contract.mode has. A check that had failed on the database by then is one
// that could not run (issue #761, point 2): unchecked.
func TestRunCheckSingleFlight_CallerGoneAtTheModeStoresAWholeReport(t *testing.T) {
	t.Setenv(EnvContractMode, "")
	admin, dsn := testdb.SetupTestDBWithDSN(t)
	bg := context.Background()
	if _, err := admin.Exec(bg, `INSERT INTO context_settings (scope, key, value) VALUES ('_global', 'contract.mode', '"enforce"')`); err != nil {
		t.Fatalf("contract.mode: %v", err)
	}
	// A role that may not read _migrations: Check fails on the database
	// (42501) in its migration-integrity step, after the introspection.
	const role = "contract_nomig_761"
	if _, err := admin.Exec(bg, `DO $$ BEGIN IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = '`+role+
		`') THEN CREATE ROLE `+role+` LOGIN PASSWORD 'role761' NOSUPERUSER; END IF; END $$;
		GRANT SELECT ON context_settings TO `+role); err != nil {
		t.Fatalf("role: %v", err)
	}
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatalf("parse dsn: %v", err)
	}
	noMigrations := *u
	noMigrations.User = url.UserPassword(role, "role761")
	for _, tc := range []struct{ name, dsn, status string }{
		{"the check found nothing", u.String(), StatusOK},
		{"the check had failed", noMigrations.String(), StatusUnchecked},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if r, err := RunCheckSingleFlight(bg, admin); err != nil || r.Status != StatusOK || r.Mode != ModeEnforce {
				t.Fatalf("first check: status=%s mode=%s err=%v, want ok in mode enforce", r.Status, r.Mode, err)
			}
			first, _ := LatestReport()
			cfg, err := pgxpool.ParseConfig(tc.dsn)
			if err != nil {
				t.Fatalf("pool config: %v", err)
			}
			ctx, cancel := context.WithCancel(bg)
			defer cancel()
			tracer := &cancelOnQuery{needle: "FROM context_settings WHERE scope = '_global' AND key = 'contract.mode'", cancel: cancel}
			cfg.ConnConfig.Tracer = tracer
			pool, err := pgxpool.NewWithConfig(bg, cfg)
			if err != nil {
				t.Fatalf("pool: %v", err)
			}
			t.Cleanup(pool.Close)

			_, _ = RunCheckSingleFlight(ctx, pool) // its answer goes to nobody
			waitCheckOver(t)
			if !tracer.fired {
				t.Fatal("the caller did not go away during the read of contract.mode: not the case under test")
			}
			stored, _ := LatestReport()
			if stored.CheckedAt.Equal(first.CheckedAt) || stored.Status != tc.status || stored.Mode != ModeEnforce {
				t.Errorf("stored: new=%v status=%s mode=%s, want the check's own, %s in mode enforce",
					!stored.CheckedAt.Equal(first.CheckedAt), stored.Status, stored.Mode, tc.status)
			}
		})
	}
}

// TestRunCheckSingleFlight_CallerGoneKnowsTheMode: a caller whose context has
// ended gets no report of a check, but the mode of the environment: a boot that
// is stopped during its check still refuses to start in mode enforce.
func TestRunCheckSingleFlight_CallerGoneKnowsTheMode(t *testing.T) {
	t.Setenv(EnvContractMode, ModeEnforce)
	pool := testdb.SetupTestDB(t)
	gone, cancel := context.WithCancel(context.Background())
	cancel()
	r, err := RunCheckSingleFlight(gone, pool)
	if !errors.Is(err, context.Canceled) || r.Status != StatusUnchecked || r.Mode != ModeEnforce || r.ModeSource == "" {
		t.Errorf("status=%s mode=%q source=%q err=%v, want unchecked in mode enforce", r.Status, r.Mode, r.ModeSource, err)
	}
}

// holdCheckInPause makes the next pause before a second read of the indexes
// signal entered and wait for release; any later pause is the real one.
func holdCheckInPause(t *testing.T) (entered, release chan struct{}) {
	t.Helper()
	entered, release = make(chan struct{}), make(chan struct{})
	var once sync.Once
	saved := recheckInvalidIndexWait
	countSecondReads(t, func(ctx context.Context) error {
		held := false
		once.Do(func() { held = true })
		if !held {
			return saved(ctx)
		}
		close(entered)
		<-release
		return ctx.Err()
	})
	return entered, release
}

type checkResult struct {
	report Report
	err    error
}

func runCheckAsync(ctx context.Context, pool *pgxpool.Pool) <-chan checkResult {
	out := make(chan checkResult, 1)
	go func() {
		r, err := RunCheckSingleFlight(ctx, pool)
		out <- checkResult{r, err}
	}()
	return out
}

// waitHeld waits until the held check has entered its pause; a check that
// never pauses (it read no leftover) fails the test instead of hanging it.
// A check that does not reach its pause in time is released before the test
// fails, so that it does not stop there once it arrives: it would hold the
// flight, and a later caller on a background context in this test binary
// would wait for it forever (#764).
func waitHeld(t *testing.T, entered, release chan struct{}, held <-chan checkResult) {
	t.Helper()
	select {
	case <-entered:
	case r := <-held:
		t.Fatalf("the check ended without a pause: status=%s err=%v drifts=%+v", r.report.Status, r.err, r.report.Drifts)
	case <-time.After(30 * time.Second):
		close(release)
		select {
		case <-held:
		case <-time.After(30 * time.Second):
		}
		t.Fatal("the check did not reach its pause in 30s")
	}
}

// answeredWhileHeld fails the test when a caller answered while the check in
// flight is held in its pause: its answer is a report from before that check.
// It lets the held check end first, so that nothing of it outlives the test.
func answeredWhileHeld(t *testing.T, got <-chan checkResult, release chan struct{}, held <-chan checkResult) {
	t.Helper()
	select {
	case r := <-got:
		close(release)
		<-held
		t.Fatalf("answered while the check was in flight: status=%s err=%v (a report from before that check)", r.report.Status, r.err)
	case <-time.After(500 * time.Millisecond):
	}
}

// staleOKBeforeALeftover stores an ok report, then leaves the leftover of an
// aborted build, which the next check reports as breaking.
func staleOKBeforeALeftover(t *testing.T) *pgxpool.Pool {
	t.Helper()
	t.Setenv(EnvContractMode, "")
	pool := testdb.SetupTestDB(t)
	if r, err := RunCheckSingleFlight(context.Background(), pool); err != nil || r.Status != StatusOK {
		t.Fatalf("first check: status=%s err=%v, want ok", r.Status, err)
	}
	abortedBuild(t, pool, phaseWaitSnapshots)
	return pool
}

// TestRunCheckSingleFlight_RefreshWaitsForTheCheckInFlight (issue #761,
// point 3): a caller that asks for a check while one runs waits for it and
// answers its report. It answered the stored report at once, and since #757
// that can be an ok from before the change the check in flight finds.
func TestRunCheckSingleFlight_RefreshWaitsForTheCheckInFlight(t *testing.T) {
	pool := staleOKBeforeALeftover(t)
	bg := context.Background()

	entered, release := holdCheckInPause(t)
	before := checkRunCount.Load()
	held := runCheckAsync(bg, pool)
	waitHeld(t, entered, release, held)
	refresh := runCheckAsync(bg, pool)
	answeredWhileHeld(t, refresh, release, held)
	close(release)

	f, r := <-held, <-refresh
	if f.err != nil || r.err != nil {
		t.Fatalf("errors: in flight %v, refresh %v", f.err, r.err)
	}
	wantInactive(t, r.report, "index:"+scopeUpdatedIndex, SeverityBreaking, "leftover of an aborted")
	if !r.report.CheckedAt.Equal(f.report.CheckedAt) {
		t.Errorf("the refresh answered a report of %v, the check in flight one of %v: want the same", r.report.CheckedAt, f.report.CheckedAt)
	}
	if n := checkRunCount.Load() - before; n != 1 {
		t.Errorf("%d checks ran, want 1 (the refresh waits for the one in flight)", n)
	}
}

// TestRunCheckSingleFlight_WaiterOfACheckWhoseCallerWentAwayGetsItsReport: the
// caller that started a check goes away while another waits for it. The check
// goes on, and the waiter gets its report: no second one runs.
func TestRunCheckSingleFlight_WaiterOfACheckWhoseCallerWentAwayGetsItsReport(t *testing.T) {
	pool := staleOKBeforeALeftover(t)
	bg := context.Background()
	gone, cancel := context.WithCancel(bg)
	defer cancel()

	entered, release := holdCheckInPause(t)
	before := checkRunCount.Load()
	held := runCheckAsync(gone, pool)
	waitHeld(t, entered, release, held)
	waiter := runCheckAsync(bg, pool)
	answeredWhileHeld(t, waiter, release, held)
	cancel()
	if f := <-held; !errors.Is(f.err, context.Canceled) || f.report.Status != StatusUnchecked {
		t.Errorf("the caller that went away: status=%s err=%v, want unchecked and context.Canceled at once", f.report.Status, f.err)
	}
	close(release)

	w := <-waiter
	if w.err != nil {
		t.Fatalf("the waiter: %v", w.err)
	}
	wantInactive(t, w.report, "index:"+scopeUpdatedIndex, SeverityBreaking, "leftover of an aborted")
	if stored, _ := LatestReport(); !stored.CheckedAt.Equal(w.report.CheckedAt) {
		t.Errorf("stored a report of %v, the waiter's is one of %v: want the same", stored.CheckedAt, w.report.CheckedAt)
	}
	if n := checkRunCount.Load() - before; n != 1 {
		t.Errorf("%d checks ran, want the one", n)
	}
}

// TestRunCheckSingleFlight_WaiterWhoseCallerGoesAway (issue #761, point 3):
// a waiter whose own caller goes away returns at once, unchecked with the
// cancellation, and the check in flight goes on and stores its report.
func TestRunCheckSingleFlight_WaiterWhoseCallerGoesAway(t *testing.T) {
	pool := staleOKBeforeALeftover(t)
	bg := context.Background()

	entered, release := holdCheckInPause(t)
	held := runCheckAsync(bg, pool)
	waitHeld(t, entered, release, held)
	gone, cancel := context.WithCancel(bg)
	waiter := runCheckAsync(gone, pool)
	answeredWhileHeld(t, waiter, release, held)
	cancel()
	select {
	case w := <-waiter:
		if !errors.Is(w.err, context.Canceled) || w.report.Status != StatusUnchecked {
			t.Errorf("the waiter whose caller went away: status=%s err=%v, want unchecked and context.Canceled", w.report.Status, w.err)
		}
	case <-time.After(5 * time.Second):
		t.Error("the waiter whose caller went away still waits for the check in flight")
	}
	close(release)

	f := <-held
	if f.err != nil {
		t.Fatalf("the check in flight: %v", f.err)
	}
	stored, _ := LatestReport()
	if !stored.CheckedAt.Equal(f.report.CheckedAt) {
		t.Errorf("stored a report of %v, want the check in flight's of %v", stored.CheckedAt, f.report.CheckedAt)
	}
	wantInactive(t, stored, "index:"+scopeUpdatedIndex, SeverityBreaking, "leftover of an aborted")
}

// TestRunCheckAfterChange (issue #693): the check a step asks for after it
// changed the schema does not take the answer of a check that began before the
// change. RunCheckSingleFlight would: it waits for the check in flight and
// answers its report, in which the tables were read before the column came.
func TestRunCheckAfterChange(t *testing.T) {
	pool := staleOKBeforeALeftover(t)
	bg := context.Background()
	const column = "table:context_tenants.probe_693"

	entered, release := holdCheckInPause(t)
	held := runCheckAsync(bg, pool)
	waitHeld(t, entered, release, held)
	if _, err := pool.Exec(bg, `ALTER TABLE context_tenants ADD COLUMN probe_693 text`); err != nil {
		close(release)
		<-held
		t.Fatalf("the change: %v", err)
	}
	after := make(chan checkResult, 1)
	go func() {
		r, err := RunCheckAfterChange(bg, pool)
		after <- checkResult{r, err}
	}()
	answeredWhileHeld(t, after, release, held)
	close(release)

	f, a := <-held, <-after
	if f.err != nil || a.err != nil {
		t.Fatalf("errors: in flight %v, after the change %v", f.err, a.err)
	}
	if findDrift(f.report.Drifts, column) != nil {
		t.Fatal("the check in flight saw the change: not the case under test")
	}
	if findDrift(a.report.Drifts, column) == nil {
		t.Errorf("the check after the change does not see it: %+v", a.report.Drifts)
	}
	if stored, _ := LatestReport(); !stored.CheckedAt.Equal(a.report.CheckedAt) {
		t.Errorf("stored a report of %v, want the check after the change of %v", stored.CheckedAt, a.report.CheckedAt)
	}

	// A caller that goes away while it waits gets no answer of that check.
	gone, cancel := context.WithCancel(bg)
	cancel()
	entered, release = holdCheckInPause(t)
	held = runCheckAsync(bg, pool)
	waitHeld(t, entered, release, held)
	if r, err := RunCheckAfterChange(gone, pool); !errors.Is(err, context.Canceled) || r.Status != StatusUnchecked {
		t.Errorf("a caller that went away: status=%s err=%v, want unchecked and context.Canceled", r.Status, err)
	}
	close(release)
	<-held
}

// findDrift is defined in check_integration_test.go (same package,
// integration-tagged); reused here without redeclaration.
