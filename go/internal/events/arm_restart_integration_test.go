//go:build integration

package events

// Issue #838: the interval of an arm counts from its last run, not from the
// start of the process. Every test here starts the arm's own loop as Run does,
// stops it as a shutdown does, lets the time pass in the database (elapse) and
// starts it again on a new Scheduler, which is a restart of ctxd.

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/config"
	"github.com/GottZ/ctx/internal/testdb"
)

const (
	armRuns   = 20 * time.Second       // within this an arm that is due has run, on a loaded runner too
	armStands = 700 * time.Millisecond // for this one that is not due is watched
)

// elapse lets d pass: every record of a run moves into the past by it.
func elapse(t *testing.T, pool *pgxpool.Pool, d time.Duration) {
	t.Helper()
	for table, cols := range map[string][]string{
		"graph_overview_run":  {"started_at", "finished_at"},
		"graph_overview_meta": {"computed_at", "last_attempt_at"},
		"context_recall_runs": {"ran_at"},
		"context_arm_runs":    {"last_run_at"},
	} {
		var known bool
		if err := pool.QueryRow(context.Background(), `SELECT to_regclass($1) IS NOT NULL`, table).Scan(&known); err != nil {
			t.Fatal(err)
		}
		if !known {
			continue // a release before migration 214
		}
		var set []string
		for _, c := range cols {
			set = append(set, fmt.Sprintf("%s = %s - make_interval(secs => $1)", c, c))
		}
		if _, err := pool.Exec(context.Background(), "UPDATE "+table+" SET "+strings.Join(set, ", "), d.Seconds()); err != nil {
			t.Fatalf("%s: %v", table, err)
		}
	}
}

// startArm runs an arm's loop and returns what a shutdown does to it.
func startArm(t *testing.T, loop func(context.Context)) (stop func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); loop(ctx) }()
	stop = func() {
		cancel()
		select {
		case <-done:
		case <-time.After(armRuns):
			t.Error("the arm did not end with its context")
		}
	}
	t.Cleanup(stop)
	return stop
}

// within waits until ok holds and reports whether it did in time.
func within(d time.Duration, ok func() bool) bool {
	for end := time.Now().Add(d); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
		if ok() {
			return true
		}
	}
	return ok()
}

func queryInt(t *testing.T, pool *pgxpool.Pool, sql string, args ...any) (n int) {
	t.Helper()
	if err := pool.QueryRow(context.Background(), sql, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// overviewRuns are the scope sets the overview arm ran, in their order.
func overviewRuns(t *testing.T, pool *pgxpool.Pool) []string {
	t.Helper()
	var sets []string
	if err := pool.QueryRow(context.Background(), `
		SELECT COALESCE(array_agg(array_to_string(scope_set, '+') ORDER BY started_at), '{}')
		  FROM graph_overview_run WHERE outcome <> 'running'`).Scan(&sets); err != nil {
		t.Fatal(err)
	}
	return sets
}

// overviewScheduler rebuilds for the tenants that own the given scopes, one each.
func overviewScheduler(t *testing.T, pool *pgxpool.Pool, scopes ...string) *Scheduler {
	t.Helper()
	cfg := config.Defaults()
	cfg.GraphOverview.Enabled = true
	cfg.GraphOverview.RebuildInterval = time.Hour
	s := stampScheduler(t, pool, cfg)
	s.backgroundTenantsFn = func(context.Context) []backgroundTenant {
		var out []backgroundTenant
		for _, sc := range scopes {
			out = append(out, backgroundTenant{scope: "tenant-" + sc, owned: []string{sc}})
		}
		return out
	}
	return s
}

func TestOverviewArmGoesOnAcrossARestart(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	stampBlock(t, pool, "00000000-0000-4000-8000-000000000838", "private", "a block")
	runs := func() int { return len(overviewRuns(t, pool)) }

	// Never built: the boot build, and one run is one run.
	stop := startArm(t, overviewScheduler(t, pool, "private").runOverviewRebuild)
	if !within(armRuns, func() bool { return runs() == 1 }) {
		t.Fatal("a store without an overview is not built at the start")
	}
	if within(armStands, func() bool { return runs() != 1 }) {
		t.Fatalf("%d runs after the boot build, want 1", runs())
	}
	stop()

	// Restarted when most of the interval is to come.
	elapse(t, pool, 50*time.Minute)
	stop = startArm(t, overviewScheduler(t, pool, "private").runOverviewRebuild)
	if within(armStands, func() bool { return runs() != 1 }) {
		t.Fatal("a restart 10 minutes before the arm is due runs it")
	}
	stop()

	// Restarted just before it is due: it waits for the rest. The seconds hold
	// what the test itself took since the run.
	elapse(t, pool, 10*time.Minute-8*time.Second)
	stop = startArm(t, overviewScheduler(t, pool, "private").runOverviewRebuild)
	if within(armStands, func() bool { return runs() != 1 }) {
		t.Fatal("a restart 8 seconds before the arm is due runs it at once")
	}
	if !within(armRuns, func() bool { return runs() == 2 }) {
		t.Fatal("restarted 8 seconds before it is due, the arm does not run: its interval counts from the start of the process")
	}
	stop()

	// Restarted long after, on a journal of a release that had no row for it.
	elapse(t, pool, 25*time.Hour)
	if _, err := pool.Exec(context.Background(), `DO $$ BEGIN
		IF to_regclass('context_arm_runs') IS NOT NULL THEN DELETE FROM context_arm_runs; END IF; END $$`); err != nil {
		t.Fatal(err)
	}
	stop = startArm(t, overviewScheduler(t, pool, "private").runOverviewRebuild)
	if !within(armRuns, func() bool { return runs() == 3 }) {
		t.Fatal("overdue at the start, the arm does not run")
	}
	if within(armStands, func() bool { return runs() != 3 }) {
		t.Fatalf("%d runs, want one for an arm that was overdue", runs())
	}
	stop()

	// A kick runs it ahead of the interval, and the interval counts from there.
	s := overviewScheduler(t, pool, "private")
	stop = startArm(t, s.runOverviewRebuild)
	s.KickOverviewRebuild()
	if !within(armRuns, func() bool { return runs() == 4 }) || within(armStands, func() bool { return runs() != 4 }) {
		t.Fatalf("%d runs after a kick, want 4", runs())
	}
	stop()

	// The journal alone says that it is not due: the first start of this
	// release on a store an older one served.
	if _, err := pool.Exec(context.Background(), `DELETE FROM context_arm_runs`); err != nil {
		t.Fatal(err)
	}
	stop = startArm(t, overviewScheduler(t, pool, "private").runOverviewRebuild)
	if within(armStands, func() bool { return runs() != 4 }) {
		t.Fatal("without its row the arm runs beside a journal that has a run of just now")
	}
	stop()
}

// TestOverviewArmHasNotHadItsTurnWhileItWaits: a restart while the arm waits for
// the queries costs it no turn, whether the interval or a kick had woken it.
func TestOverviewArmHasNotHadItsTurnWhileItWaits(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	stampBlock(t, pool, "00000000-0000-4000-8000-000000000838", "private", "a block")
	runs := func() int { return len(overviewRuns(t, pool)) }
	stop := startArm(t, overviewScheduler(t, pool, "private").runOverviewRebuild)
	if !within(armRuns, func() bool { return runs() == 1 }) {
		t.Fatal("no boot build")
	}
	stop()
	for n, kick := range []bool{false, true} {
		elapse(t, pool, 58*time.Minute)
		if !kick {
			elapse(t, pool, 10*time.Minute)
		}
		busy, _ := schedulerWithDemand(t, 1)
		s := overviewScheduler(t, pool, "private")
		s.SetDispatcher(busy.dispatcher)
		if kick {
			s.KickOverviewRebuild()
		}
		stop := startArm(t, s.runOverviewRebuild)
		if within(armStands, func() bool { return runs() != n+1 }) {
			t.Fatal("the rebuild runs beside a query")
		}
		stop()
		if kick {
			elapse(t, pool, 10*time.Minute)
		}
		stop = startArm(t, overviewScheduler(t, pool, "private").runOverviewRebuild)
		if !within(armRuns, func() bool { return runs() == n+2 }) {
			t.Fatalf("kicked: %t: overdue after a restart in the wait for the queries, the arm does not run", kick)
		}
		stop()
	}
}

// TestOverviewArmServesEveryTenantAcrossRestarts: a process that lives for one
// run only comes to every tenant in turn.
func TestOverviewArmServesEveryTenantAcrossRestarts(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	stampBlock(t, pool, "00000000-0000-4000-8000-000000000838", "private", "a block")
	stampBlock(t, pool, "00000000-0000-4000-8000-000000000839", "work", "another")
	stop := startArm(t, overviewScheduler(t, pool, "private", "work").runOverviewRebuild)
	if !within(armRuns, func() bool { return len(overviewRuns(t, pool)) == 2 }) {
		t.Fatal("the boot build does not come to both tenants")
	}
	stop()
	for n := 3; n <= 6; n++ {
		elapse(t, pool, 61*time.Minute)
		stop := startArm(t, overviewScheduler(t, pool, "private", "work").runOverviewRebuild)
		if !within(armRuns, func() bool { return len(overviewRuns(t, pool)) == n }) {
			t.Fatalf("restart %d: no run of an overdue arm: %v", n-2, overviewRuns(t, pool))
		}
		stop()
	}
	if got, want := overviewRuns(t, pool), []string{"private", "work", "private", "work", "private", "work"}; !slices.Equal(got, want) {
		t.Errorf("runs %v, want %v", got, want)
	}

	// A third tenant that never had a run is next.
	elapse(t, pool, 61*time.Minute)
	stop = startArm(t, overviewScheduler(t, pool, "private", "work", "shared").runOverviewRebuild)
	if !within(armRuns, func() bool { return len(overviewRuns(t, pool)) == 7 }) {
		t.Fatal("no run")
	}
	stop()
	if got := overviewRuns(t, pool)[6]; got != "shared" {
		t.Errorf("the next run is of %q, want the tenant without one", got)
	}
}

// TestOverviewArmAfterTheClockWasSetBack: every record of the arm lies nine days
// ahead. A start finds it due, and each tenant has its turn: one whose last
// attempt lies in the future does not wait until then.
func TestOverviewArmAfterTheClockWasSetBack(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	stampBlock(t, pool, "00000000-0000-4000-8000-000000000838", "private", "a block")
	stampBlock(t, pool, "00000000-0000-4000-8000-000000000839", "work", "another")
	served := func() []string {
		var sets []string
		if err := pool.QueryRow(context.Background(), `
			SELECT COALESCE(array_agg(array_to_string(scope_set, '+') ORDER BY started_at), '{}')
			  FROM graph_overview_run WHERE outcome <> 'running' AND started_at <= clock_timestamp()`).Scan(&sets); err != nil {
			t.Fatal(err)
		}
		return sets
	}
	stop := startArm(t, overviewScheduler(t, pool, "private", "work").runOverviewRebuild)
	if !within(armRuns, func() bool { return len(served()) == 2 }) {
		t.Fatal("no boot build")
	}
	time.Sleep(armStands) // the turn of the boot build ends
	stop()
	elapse(t, pool, -9*24*time.Hour)
	for n := 1; n <= 4; n++ {
		stop := startArm(t, overviewScheduler(t, pool, "private", "work").runOverviewRebuild)
		if !within(armRuns, func() bool { return len(served()) == n }) {
			t.Fatalf("start %d: the arm waits for the future, it ran for %v", n, served())
		}
		if within(armStands, func() bool { return len(served()) != n }) {
			t.Fatalf("start %d: one start, more than one run: %v", n, served())
		}
		stop()
		elapse(t, pool, 61*time.Minute)
	}
	if got, want := served(), []string{"private", "work", "private", "work"}; !slices.Equal(got, want) {
		t.Errorf("runs %v, want %v", got, want)
	}
}

// TestOverviewArmBesideAnUnboundedPass: a default tenant that owns no scope runs
// the pass over all of them, which leaves nothing on record once the journal is
// purged. It must not come first for good.
func TestOverviewArmBesideAnUnboundedPass(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	stampBlock(t, pool, "00000000-0000-4000-8000-000000000838", "private", "a block")
	stampBlock(t, pool, "00000000-0000-4000-8000-000000000839", "work", "another")
	turns := func() int {
		return queryInt(t, pool, `SELECT COALESCE(max(turns), 0) FROM context_arm_runs WHERE arm = 'overview rebuild'`)
	}
	start := func() (stop func()) {
		s := overviewScheduler(t, pool)
		cfg := config.Defaults()
		cfg.GraphOverview.Enabled, cfg.GraphOverview.RebuildInterval, cfg.GraphOverview.RunRetention = true, time.Hour, time.Minute
		s.cfg = config.NewStore(cfg)
		s.backgroundTenantsFn = func(context.Context) []backgroundTenant {
			return []backgroundTenant{{scope: "_global"}, {scope: "private", owned: []string{"private"}}, {scope: "work", owned: []string{"work"}}}
		}
		return startArm(t, s.runOverviewRebuild)
	}
	stop := start()
	if !within(armRuns, func() bool { return len(overviewRuns(t, pool)) == 3 }) {
		t.Fatal("no boot build")
	}
	time.Sleep(armStands) // the turn of the boot build ends
	stop()
	served := map[string]int{}
	for n := range 6 {
		elapse(t, pool, 61*time.Minute)
		stop := start()
		if !within(armRuns, func() bool { return turns() == n+2 }) {
			t.Fatalf("restart %d: no turn", n)
		}
		var last string
		if !within(armRuns, func() bool {
			return pool.QueryRow(context.Background(), `
				SELECT array_to_string(scope_set, '+') FROM graph_overview_run
				 WHERE outcome <> 'running' AND started_at > now() - interval '30 minutes'`).Scan(&last) == nil
		}) {
			t.Fatalf("restart %d: no run", n)
		}
		served[last]++
		stop()
	}
	for _, tenant := range []string{"", "private", "work"} {
		if served[tenant] != 2 {
			t.Errorf("six turns served %v, want each of the three twice", served)
			break
		}
	}
}

// TestOverviewArmSwitchedOffTakesOneTurn: a rebuild that is switched off opens no
// journal row, which must not make the arm due over and over.
func TestOverviewArmSwitchedOffTakesOneTurn(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	if _, err := pool.Exec(context.Background(), `
		INSERT INTO graph_overview_meta (scope, resolution, computed_at, last_attempt_at)
		VALUES ('private', 1, now() - interval '3 days', now() - interval '3 days')`); err != nil {
		t.Fatal(err)
	}
	s := overviewScheduler(t, pool, "private")
	cfg := config.Defaults()
	cfg.GraphOverview.Enabled = false
	s.cfg = config.NewStore(cfg)
	startArm(t, s.runOverviewRebuild)
	turns := func() int {
		return queryInt(t, pool, `SELECT COALESCE(max(turns), 0) FROM context_arm_runs WHERE arm = 'overview rebuild'`)
	}
	if !within(armRuns, func() bool { return turns() == 1 }) || within(armStands, func() bool { return turns() != 1 }) {
		t.Fatalf("%d turns, want 1", turns())
	}
}

func TestSixHourJanitorGoesOnAcrossARestart(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	old := func() int { return queryInt(t, pool, `SELECT count(*) FROM context_write_log`) }
	seed := func() {
		t.Helper()
		if _, err := pool.Exec(ctx, `
			INSERT INTO context_write_log (decision, similarity, scope, block_title, block_category, metadata, created_at)
			VALUES ('clean', 0.4, 'private', 'r', 'decisions', '{}'::jsonb, now() - interval '40 days')`); err != nil {
			t.Fatal(err)
		}
	}
	start := func() (stop func()) {
		c := &config.Config{}
		c.Scheduler.WriteLogRetentionDays = 30
		return startArm(t, dfScheduler(pool, c, nil).runSixHourJanitorLoop)
	}

	seed()
	stop := start()
	if !within(armRuns, func() bool { return old() == 0 }) {
		t.Fatal("a janitor that never ran does not run at the start")
	}
	// Wait for the end of the turn: a shutdown inside it is another case.
	time.Sleep(armStands)
	stop()

	seed()
	elapse(t, pool, 5*time.Hour)
	stop = start()
	if within(armStands, func() bool { return old() == 0 }) {
		t.Fatal("restarted after five of its six hours, the janitor runs")
	}
	stop()

	elapse(t, pool, 2*time.Hour)
	stop = start()
	if !within(armRuns, func() bool { return old() == 0 }) {
		t.Fatal("restarted after its six hours, the janitor does not run: the hours count from the start of the process")
	}
	stop()
}

func TestBlockCountReconcileGoesOnAcrossARestart(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	stampBlock(t, pool, "00000000-0000-4000-8000-000000000838", "private", "a block")
	runs := func() int {
		return queryInt(t, pool, `SELECT COALESCE(max(turns), 0) FROM context_arm_runs WHERE arm = 'block count reconcile'`)
	}
	start := func() (stop func()) {
		c := &config.Config{}
		c.Scheduler.BlockCountReconcileInterval = 24 * time.Hour
		return startArm(t, dfScheduler(pool, c, nil).runBlockCountReconcile)
	}
	stop := start()
	if within(armStands, func() bool { return runs() != 0 }) {
		t.Fatal("the first pass of a store comes at the boot, not an hour after")
	}
	stop()
	if _, err := pool.Exec(context.Background(), `
		INSERT INTO context_arm_runs (arm, last_run_at, turns) VALUES ('block count reconcile', now(), 7)`); err != nil {
		t.Fatal(err)
	}
	elapse(t, pool, 23*time.Hour)
	stop = start()
	if within(armStands, func() bool { return runs() != 7 }) {
		t.Fatal("restarted an hour before the next pass, it runs")
	}
	stop()
	elapse(t, pool, 2*time.Hour)
	stop = start()
	if !within(armRuns, func() bool { return runs() == 8 }) || within(armStands, func() bool { return runs() != 8 }) {
		t.Fatalf("turn %d, want 8: one pass, overdue at the start", runs())
	}
	stop()
}

// TestTopicLabelingServesEveryTenantAcrossRestarts: a tick that labels nothing
// leaves no trace of its tenant, so the round is the count of the turns.
func TestTopicLabelingServesEveryTenantAcrossRestarts(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	served := make(chan string, 16)
	start := func() (stop func()) {
		s := overviewScheduler(t, pool, "private", "work")
		cfg := config.Defaults()
		cfg.GraphOverview.Enabled, cfg.GraphOverview.LabelEnabled = true, true
		cfg.GraphOverview.LabelInterval = time.Hour
		s.cfg = config.NewStore(cfg)
		s.tenantFloorFn = func(_ context.Context, _ *config.Config, bt backgroundTenant) (config.ScopeFloor, error) {
			served <- bt.scope
			return nil, errors.New("asked, that is all")
		}
		return startArm(t, s.runTopicLabeling)
	}
	var got []string
	for i := range 4 {
		stop := start()
		select {
		case scope := <-served:
			got = append(got, scope)
		case <-time.After(armRuns):
			t.Fatalf("restart %d: a batch that is due does not start", i)
		}
		select {
		case scope := <-served:
			t.Fatalf("restart %d: a second batch, of %s, at once", i, scope)
		case <-time.After(armStands):
		}
		stop()
		stop = start()
		select {
		case scope := <-served:
			t.Fatalf("a restart right after a batch starts another, of %s", scope)
		case <-time.After(armStands):
		}
		stop()
		elapse(t, pool, 61*time.Minute)
	}
	if want := []string{"tenant-private", "tenant-work", "tenant-private", "tenant-work"}; !slices.Equal(got, want) {
		t.Errorf("served %v, want %v", got, want)
	}
}

// TestRecallCheckGoesOnAcrossARestart: the cheap run counts from the last run in
// its own table.
func TestRecallCheckGoesOnAcrossARestart(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	rc := config.Defaults().RecallCheck
	rc.Enabled, rc.Interval = true, 6*time.Hour
	rc.OffpeakHour = (time.Now().Hour() + 12) % 24 // not now
	start := func() (*Scheduler, func()) {
		s := newRecallScheduler(t, pool, rc)
		return s, startArm(t, s.runRecallCheck)
	}
	ran := func(s *Scheduler) func() bool { return func() bool { return !s.LastRecallRun().IsZero() } }

	s, stop := start()
	if !within(armRuns, ran(s)) {
		t.Fatal("a check that never ran does not run at the start")
	}
	stop()

	if _, err := pool.Exec(context.Background(), `
		INSERT INTO context_recall_runs (run_group, stratum, corpus_embedded, k, n_queries, query_source, ef_search, iterative_scan, valid)
		VALUES (gen_random_uuid(), 'small', 1, 10, 1, 'loo', 0, 'off', true)`); err != nil {
		t.Fatal(err)
	}
	elapse(t, pool, 5*time.Hour)
	s, stop = start()
	if within(armStands, ran(s)) {
		t.Fatal("restarted an hour before the check is due, it runs")
	}
	stop()
	elapse(t, pool, 2*time.Hour)
	s, stop = start()
	if !within(armRuns, ran(s)) {
		t.Fatal("restarted after its interval, the check does not run")
	}
	stop()

	// That run found nothing to measure and wrote no row. It ran all the same.
	s, stop = start()
	if within(armStands, ran(s)) {
		t.Fatal("a run that wrote no row is repeated at the next start")
	}
	stop()
}
