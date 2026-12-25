//go:build integration

package events

import (
	"context"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/config"
	"github.com/GottZ/ctx/internal/recall"
	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

func every(d time.Duration) func() time.Duration { return func() time.Duration { return d } }

// TestArmTurnsOneOfSeveralInstancesRuns: instances that find the arm due in the
// same moment run it once between them, and the next run is an interval later.
func TestArmTurnsOneOfSeveralInstancesRuns(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	defer wg.Wait()
	defer cancel()
	var runs atomic.Int64
	for _, ran := range []bool{false, true} {
		if ran {
			elapse(t, pool, 2*time.Hour)
		}
		start := make(chan struct{})
		rctx, stop := context.WithCancel(ctx)
		runs.Store(0)
		for range 8 {
			wg.Go(func() {
				a := armTurns{s: dfScheduler(pool, &config.Config{}, nil), arm: "probe", began: time.Now(), interval: every(time.Hour)}
				<-start
				for a.next(rctx) {
					runs.Add(1)
					a.done(rctx)
				}
			})
		}
		close(start)
		if !within(armRuns, func() bool { return runs.Load() > 0 }) || within(armStands, func() bool { return runs.Load() != 1 }) {
			t.Errorf("ran before: %t: %d of 8 instances ran, want 1", ran, runs.Load())
		}
		stop()
		wg.Wait()
	}
}

// TestArmTurnsAJournalFromTheFuture: a journal row of before the clock was set
// back does not hide the turn another instance has taken.
func TestArmTurnsAJournalFromTheFuture(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	ctx, cancel := context.WithTimeout(context.Background(), armStands)
	defer cancel()
	if taken, err := store.TakeArmTurn(ctx, pool, "probe", store.ArmRun{}); err != nil || !taken {
		t.Fatal(taken, err)
	}
	a := armTurns{
		s: dfScheduler(pool, &config.Config{}, nil), arm: "probe", began: time.Now().Add(-2 * time.Hour), interval: every(time.Hour),
		journal: func(context.Context) (time.Duration, bool, error) { return -time.Hour, true, nil },
	}
	if a.next(ctx) {
		t.Error("the arm runs beside the turn that was just taken")
	}
}

// TestArmTurnsARunThatEndsWhileAnotherWaits: an instance that found the arm due
// during a run longer than the interval does not start one when that run has
// ended meanwhile: the interval counts from the end.
func TestArmTurnsARunThatEndsWhileAnotherWaits(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	s := dfScheduler(pool, &config.Config{}, nil)
	ctx, cancel := context.WithTimeout(context.Background(), armStands)
	defer cancel()
	long := armTurns{s: s, arm: "probe", began: time.Now(), interval: every(time.Hour)}
	if !long.next(ctx) {
		t.Fatal("the first run does not start")
	}
	elapse(t, pool, 2*time.Hour)
	waits := 0
	other := armTurns{s: s, arm: "probe", began: time.Now(), interval: every(time.Hour), yield: func(ctx context.Context) {
		waits++
		long.done(ctx)
	}}
	if other.next(ctx) || waits != 1 {
		t.Errorf("after %d waits: a second run beside one that has just ended", waits)
	}
}

// TestArmTurnsWithoutItsRow: the row is bookkeeping. An arm that cannot read it,
// or cannot write it, runs by its own clock, neither never nor in a loop.
func TestArmTurnsWithoutItsRow(t *testing.T) {
	prev := armPoll
	t.Cleanup(func() { armPoll = prev })
	armPoll = 20 * time.Millisecond
	for name, broken := range map[string]string{
		"unreadable": `DROP TABLE context_arm_runs`,
		"unwritable": `INSERT INTO context_arm_runs VALUES ('probe', now() - interval '9 days', 3);
			CREATE FUNCTION refuse() RETURNS trigger LANGUAGE plpgsql AS 'BEGIN RAISE EXCEPTION ''no''; END';
			CREATE TRIGGER refuse BEFORE INSERT OR UPDATE ON context_arm_runs FOR EACH ROW EXECUTE FUNCTION refuse()`,
	} {
		t.Run(name, func(t *testing.T) {
			pool := testdb.SetupTestDB(t)
			if _, err := pool.Exec(context.Background(), broken); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			a := armTurns{s: dfScheduler(pool, &config.Config{}, nil), arm: "probe", began: time.Now(), interval: every(300 * time.Millisecond)}
			runs := 0
			for a.next(ctx) {
				runs++
				a.done(ctx)
			}
			if runs < 2 || runs > 7 {
				t.Errorf("%d runs in 2 s at an interval of 300 ms", runs)
			}
		})
	}
}

// TestArmTurnsWaitsBeforeItTakesTheTurn: an arm that stands behind the queries
// has not had its turn while it waits for them, so a restart in between costs
// none.
func TestArmTurnsWaitsBeforeItTakesTheTurn(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	s := dfScheduler(pool, &config.Config{}, nil)
	ctx, cancel := context.WithCancel(context.Background())
	waits := make(chan struct{})
	a := armTurns{s: s, arm: "probe", began: time.Now(), interval: every(time.Hour), yield: func(ctx context.Context) {
		close(waits)
		<-ctx.Done()
	}}
	ended := make(chan bool)
	go func() { ended <- a.next(ctx) }()
	<-waits
	cancel()
	if <-ended {
		t.Error("the arm runs after its context ended")
	}
	if r, err := store.LastArmRun(context.Background(), pool, "probe"); err != nil || r.Turns != 0 {
		t.Errorf("last run %+v, %v: a turn was taken before the wait for the queries", r, err)
	}
}

// TestArmTurnsARecordInTheFuture: after the database's clock was set back the last
// run lies in the future. That does not say when it was, so the arm is due, and
// what its run writes is what the next start reads. A process that counted from
// its own start would never come to the arm where it is deployed more often than
// the interval.
func TestArmTurnsARecordInTheFuture(t *testing.T) {
	const ahead = -9 * 24 * time.Hour
	record := func(age time.Duration, ok bool) func(context.Context) (time.Duration, bool, error) {
		return func(context.Context) (time.Duration, bool, error) { return age, ok, nil }
	}
	for name, tc := range map[string]struct {
		row     bool
		journal func(context.Context) (time.Duration, bool, error)
		due     bool
	}{
		"its row":                                {true, nil, true},
		"its row, and no journal row":            {true, record(0, false), true},
		"its journal":                            {false, record(ahead, true), true},
		"both":                                   {true, record(ahead, true), true},
		"its row, and a run in the journal":      {true, record(10*time.Minute, true), false},
		"its row, and an old run in the journal": {true, record(2*time.Hour, true), true},
	} {
		t.Run(name, func(t *testing.T) {
			pool := testdb.SetupTestDB(t)
			if tc.row {
				if _, err := pool.Exec(context.Background(), `
					INSERT INTO context_arm_runs VALUES ('probe', now() + interval '9 days', 3)`); err != nil {
					t.Fatal(err)
				}
			}
			logs := &lockedBuf{}
			prev := slog.Default()
			slog.SetDefault(slog.New(slog.NewTextHandler(logs, nil)))
			defer slog.SetDefault(prev)

			ran := func(within time.Duration) bool {
				ctx, cancel := context.WithTimeout(context.Background(), within)
				defer cancel()
				a := armTurns{s: dfScheduler(pool, &config.Config{}, nil), arm: "probe", began: time.Now(), interval: every(time.Hour), journal: tc.journal}
				if !a.next(ctx) {
					return false
				}
				a.done(ctx)
				return true
			}
			if !tc.due {
				if ran(armStands) {
					t.Error("the arm runs beside a run ten minutes ago")
				}
			} else if !ran(armRuns) {
				t.Error("the arm waits for a run in the future")
			}
			if out := logs.String(); !strings.Contains(out, "level=WARN") || !strings.Contains(out, "arm=probe") {
				t.Errorf("no warning that names the arm: %q", out)
			}
			if ran(armStands) {
				t.Error("the next start runs the arm again")
			}
		})
	}
}

// TestArmTurnsAHotInterval: an interval that was off or long is read again while
// the arm waits.
func TestArmTurnsAHotInterval(t *testing.T) {
	prev := armPoll
	t.Cleanup(func() { armPoll = prev })
	armPoll = 10 * time.Millisecond
	pool := testdb.SetupTestDB(t)
	if _, err := pool.Exec(context.Background(), `INSERT INTO context_arm_runs VALUES ('probe', now(), 3)`); err != nil {
		t.Fatal(err)
	}
	var interval atomic.Int64
	a := armTurns{
		s: dfScheduler(pool, &config.Config{}, nil), arm: "probe", began: time.Now(),
		interval: func() time.Duration { return time.Duration(interval.Load()) },
	}
	ctx, cancel := context.WithTimeout(context.Background(), armRuns)
	defer cancel()
	ran := make(chan bool, 1)
	go func() { ran <- a.next(ctx) }()
	for _, iv := range []time.Duration{0, time.Hour} {
		interval.Store(int64(iv))
		select {
		case <-ran:
			t.Fatalf("the arm ran at an interval of %s", iv)
		case <-time.After(200 * time.Millisecond):
		}
	}
	interval.Store(int64(50 * time.Millisecond))
	if !<-ran {
		t.Error("the arm did not run after its interval was shortened")
	}
	if a.turn != 4 || a.round != 3 {
		t.Errorf("turn %d, round %d; want 4, 3", a.turn, a.round)
	}
}

// TestRecallResume: the rotation over the expensive strata goes on after the one
// measured last.
func TestRecallResume(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	s := dfScheduler(pool, &config.Config{}, nil)
	ctx := context.Background()
	resume := func() (time.Time, uint64) {
		return s.recallResume(ctx, &armTurns{s: s, arm: "recall check", journal: func(ctx context.Context) (time.Duration, bool, error) { return recall.LastRun(ctx, pool) }})
	}
	if last, cursor := resume(); !last.IsZero() || cursor != 0 {
		t.Errorf("without a run: %v, %d", last, cursor)
	}
	for i, tc := range []struct {
		stratum string
		cursor  uint64
	}{{"large", 1}, {"small", 1}, {"all", 0}, {"small", 0}} {
		if _, err := pool.Exec(ctx, `
			INSERT INTO context_recall_runs (ran_at, run_group, stratum, corpus_embedded, k, n_queries, query_source, ef_search, iterative_scan, valid)
			VALUES (now() - make_interval(mins => $1), gen_random_uuid(), $2, 1, 10, 1, 'loo', 0, 'off', true)`, 60-i, tc.stratum); err != nil {
			t.Fatal(err)
		}
		last, cursor := resume()
		if age := time.Since(last); cursor != tc.cursor || age < 59*time.Minute-time.Duration(i)*time.Minute || age > 62*time.Minute {
			t.Errorf("after %s: %s ago, cursor %d; want cursor %d", tc.stratum, age, cursor, tc.cursor)
		}
	}

	// The clock was set back: the check is due, and a row in the future does not
	// name the stratum of every off-peak run until its time has come.
	elapse(t, pool, -9*24*time.Hour)
	if last, cursor := resume(); time.Since(last) < 24*time.Hour || cursor != 0 {
		t.Errorf("all runs in the future: %v, %d", last, cursor)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO context_recall_runs (ran_at, run_group, stratum, corpus_embedded, k, n_queries, query_source, ef_search, iterative_scan, valid)
		VALUES (now() - interval '1 minute', gen_random_uuid(), 'large', 1, 10, 1, 'loo', 0, 'off', true)`); err != nil {
		t.Fatal(err)
	}
	if _, cursor := resume(); cursor != 1 {
		t.Errorf("large was measured last before now: cursor %d, want 1", cursor)
	}
}
