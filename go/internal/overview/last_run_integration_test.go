//go:build integration

package overview

import (
	"context"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/testdb"
)

// TestLongestWaiting (issue #838): the partition whose last attempt is longest
// ago, by the journal or the attempt stamp, whichever is younger.
func TestLongestWaiting(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	partitions := [][]string{{"a", "b"}, {"c"}, {"d"}}
	want := func(what string, i int) {
		t.Helper()
		if got, err := LongestWaiting(ctx, pool, partitions); err != nil || got != i {
			t.Errorf("%s: %d, %v; want %d", what, got, err, i)
		}
	}
	run := func(scopes []string, hours int) {
		t.Helper()
		id, err := StartRun(ctx, pool, RunStart{ScopeSet: scopes, Resolution: 1})
		if err != nil {
			t.Fatal(err)
		}
		if err := FinishRun(ctx, pool, id, RunResult{Outcome: "ok"}); err != nil {
			t.Fatal(err)
		}
		exec(`UPDATE graph_overview_run SET started_at = now() - make_interval(hours => $2), finished_at = now() - make_interval(hours => $2) WHERE run_id = $1::uuid`, id, hours)
	}
	stamp := func(scope string, hours int) {
		t.Helper()
		exec(`INSERT INTO graph_overview_meta (scope, resolution, last_attempt_at) VALUES ($1, 1, now() - make_interval(hours => $2))
			ON CONFLICT (scope) DO UPDATE SET last_attempt_at = EXCLUDED.last_attempt_at`, scope, hours)
	}

	if _, ok, err := LastRun(ctx, pool); ok || err != nil {
		t.Errorf("last run of an empty journal: %t, %v", ok, err)
	}
	want("nothing ran", 0)
	run(partitions[0], 1)
	want("one ran", 1)
	run(partitions[1], 3)
	want("two ran", 2)
	run(partitions[2], 2)
	want("all ran", 1)
	if age, ok, err := LastRun(ctx, pool); !ok || err != nil || age.Round(time.Minute) != time.Hour {
		t.Errorf("last run: %s, %t, %v; want 1h", age, ok, err)
	}

	// Attempts that opened no journal row, one of a scope of the partition.
	stamp("c", 1)
	want("an attempt without a run", 2)
	stamp("d", 0)
	stamp("b", 5) // older than its run
	want("a stamp older than the run", 0)

	// The journal is purged after graph_overview.run_retention, the stamps stay.
	exec(`TRUNCATE graph_overview_run`)
	want("after a purge", 0)
	stamp("a", 0)
	stamp("c", 2)
	want("the youngest stamp of a partition counts", 1)

	// A run whose process died counts from its beginning, not from the sweep
	// that found it.
	exec(`TRUNCATE graph_overview_run, graph_overview_meta`)
	run(partitions[0], 5)
	run(partitions[1], 4)
	run(partitions[2], 4)
	exec(`UPDATE graph_overview_run SET outcome = 'running', finished_at = NULL WHERE scope_set = '{a,b}'`)
	if n, err := SweepStaleRuns(ctx, pool, time.Minute); err != nil || n != 1 {
		t.Fatalf("swept %d, %v", n, err)
	}
	want("a killed run", 0)

	// The clock was set back: a record in the future does not count, one of the
	// partition before now does.
	exec(`TRUNCATE graph_overview_run, graph_overview_meta`)
	for _, p := range partitions {
		run(p, 1)
	}
	stamp("c", -200)
	run(partitions[1], -200)
	want("ahead of the clock beside a run before it", 0)
	exec(`DELETE FROM graph_overview_run WHERE scope_set = '{c}' AND started_at < now()`)
	want("ahead of the clock alone", 1)
	if age, ok, err := LastRun(ctx, pool); !ok || err != nil || age >= 0 {
		t.Errorf("last run: %s, %t, %v; want one in the future", age, ok, err)
	}
	stamp("c", 0)
	want("attempted since", 0)
}
