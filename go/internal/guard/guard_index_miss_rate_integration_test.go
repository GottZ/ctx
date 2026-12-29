//go:build integration

// The nightly half of TestIJRecallFilteredANN (issue #783): how often the
// guard's check through the HNSW index misses a duplicate in its own scope,
// as a rate over freshly grown graphs, against the rate measured before.
//
// The graph is random (a row's level is drawn at its insert) and cannot be
// seeded, so what one graph finds is a coin. On the gate's fixture now and
// then (9 of 520 CI runs) a graph has its entry point on an island of identical fillers and the
// duplicate without an incoming edge; no window reaches it then (one such
// graph read page by page, issue #783). The rate belongs to the fixture's
// geometry, not to a store: real vectors have no exact ties. It is here to
// notice a change of the search under the guard — another pgvector, other
// index parameters, a scan that no longer iterates —, which moves it far more
// than a night's chance.
//
// Two windows per graph: the guard's own, wider than the crowd of 300 nearer
// foreign rows, and pgvector's default of 40, which finds the duplicate only
// because the scan goes on behind the crowd. That the batch sets its window
// is pinned by TestGuardBatchEfSearchIsTransactionLocal.
//
// Skipped unless CTX_GUARD_MISS_RATE_GRAPHS names a number of graphs; CI's
// nightly job guard-index-miss-rate sets it (docs/development.md).
//
//	CTX_GUARD_MISS_RATE_GRAPHS=40 go test -tags=integration ./internal/guard/ -run TestGuardIndexMissRate -count=1 -timeout 60m -v
package guard_test

import (
	"context"
	"math"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/blocktype"
	"github.com/GottZ/ctx/internal/guard"
	"github.com/GottZ/ctx/internal/testdb"
)

// missRateBaseline is the rate the night is compared with: this fixture over
// 913 graphs on 2026-12-22 (the production image, PostgreSQL 18.6, pgvector
// 0.8.7), 0.22 %, 95 % interval 0.06 to 0.80 %; both graphs that missed did
// so at every window measured (40, 80, 100, 200, 400, 800). At 240 graphs the
// alarm rings from 7 misses on. Measure it again when a change that is meant
// to move it lands.
var missRateBaseline = missCount{missed: 2, graphs: 913}

// missRateAlarm is the level of the test: a night is red when nights at the
// baseline's rate would miss as often or more with a lower probability.
const missRateAlarm = 0.001

type missCount struct{ missed, graphs int }

// tail is the probability that a night of c.graphs graphs misses c.missed or
// more of them when its rate is base's (Fisher's exact test, one-sided): the
// draw of c.graphs out of all graphs of both, so the baseline's own
// uncertainty is part of it.
func (c missCount) tail(base missCount) float64 {
	choose := func(n, k int) float64 {
		a, _ := math.Lgamma(float64(n + 1))
		b, _ := math.Lgamma(float64(k + 1))
		d, _ := math.Lgamma(float64(n - k + 1))
		return a - b - d
	}
	all, missed := c.graphs+base.graphs, c.missed+base.missed
	var p float64
	for k := c.missed; k <= min(missed, c.graphs); k++ {
		if missed-k > base.graphs {
			continue
		}
		p += math.Exp(choose(missed, k) + choose(all-missed, c.graphs-k) - choose(all, c.graphs))
	}
	return p
}

// TestMissRateAlarm: the alarm of the nightly rate is silent at the
// baseline's rate and at a night without a miss, and rings when the search
// misses always, or several times as often as before.
func TestMissRateAlarm(t *testing.T) {
	const night = 240
	expected := int(math.Round(float64(night*missRateBaseline.missed) / float64(missRateBaseline.graphs)))
	for _, c := range []struct {
		missed int
		alarm  bool
	}{{0, false}, {expected, false}, {2*expected + 1, false}, {night / 20, true}, {night, true}} {
		if p := (missCount{c.missed, night}).tail(missRateBaseline); (p < missRateAlarm) != c.alarm {
			t.Errorf("%d of %d graphs missed: p = %.2g, alarm %v, want %v", c.missed, night, p, p < missRateAlarm, c.alarm)
		}
	}
	if p := (missCount{0, night}).tail(missRateBaseline); math.Abs(p-1) > 1e-9 {
		t.Errorf("0 or more misses have probability %v, want 1", p)
	}
}

func TestGuardIndexMissRate(t *testing.T) {
	graphs := envN("CTX_GUARD_MISS_RATE_GRAPHS", 0)
	if graphs == 0 {
		t.Skip("CTX_GUARD_MISS_RATE_GRAPHS is not set: the rate is measured by the nightly job")
	}
	// A tenth of the gate's fixture but for the crowd of 300: the same miss
	// at a tenth of the time.
	const foreignN, smallN, bigN = 10_000, 20, 800
	set := blocktype.NewRegistry().Snapshot()
	search := guard.SearchDefaultForTest

	windows := []int{search.EfSearch, guard.EfSearchMin}
	var next, grown atomic.Int64
	missed := make([]atomic.Int64, len(windows))
	t.Run("graphs", func(t *testing.T) {
		for w := range envN("CTX_GUARD_MISS_RATE_WORKERS", 4) {
			t.Run("worker"+strconv.Itoa(w), func(t *testing.T) {
				t.Parallel()
				pool := testdb.SetupTestDB(t)
				ctx := context.Background()
				for next.Add(1) <= int64(graphs) {
					start := time.Now()
					if _, err := pool.Exec(ctx, `TRUNCATE context_blocks CASCADE`); err != nil {
						t.Fatal(err)
					}
					ijSeed(ctx, t, pool, foreignN, smallN, bigN)
					for i, window := range windows {
						if !missRateFinds(ctx, t, pool, set, window, search.ExactMaxCandidates) {
							missed[i].Add(1)
						}
					}
					t.Logf("graph %d of %d in %s; missed so far at windows %v: %d, %d", grown.Add(1), graphs,
						time.Since(start).Round(time.Second), windows, missed[0].Load(), missed[1].Load())
				}
			})
		}
	})
	if n := int(grown.Load()); n != graphs {
		t.Fatalf("%d of %d graphs measured", n, graphs)
	}
	for i, window := range windows {
		night := missCount{int(missed[i].Load()), graphs}
		p := night.tail(missRateBaseline)
		t.Logf("guard index miss rate at window %d: %d of %d graphs (%.2f %%), baseline %d of %d (%.2f %%), p = %.3g",
			window, night.missed, night.graphs, 100*float64(night.missed)/float64(night.graphs),
			missRateBaseline.missed, missRateBaseline.graphs, 100*float64(missRateBaseline.missed)/float64(missRateBaseline.graphs), p)
		if p < missRateAlarm {
			t.Errorf("at window %d the check through the HNSW index misses the duplicate on %d of %d graphs, more than the baseline %d of %d explains (p = %.2g < %v): what changed in the search? (docs/development.md)",
				window, night.missed, night.graphs, missRateBaseline.missed, missRateBaseline.graphs, p, missRateAlarm)
		}
	}
}

// missRateFinds asks the graph in pool for the big scope's duplicate through
// the guard's index route at the given window, and asserts that the second
// candidate source finds it whatever the graph answers (the two blocks have
// the same content).
func missRateFinds(ctx context.Context, t *testing.T, pool *pgxpool.Pool, set *blocktype.Set, window, budget int) bool {
	t.Helper()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	if _, err := tx.Exec(ctx, `SELECT set_config('hnsw.ef_search', $1, true)`, strconv.Itoa(window)); err != nil {
		t.Fatal(err)
	}
	dup, review := set.GuardThresholds("issue")
	index, err := guard.CheckBlockForTest(ctx, tx, ijBigQuery, dup, review, set.GuardCandidateTypes(), true, false)
	if err != nil {
		t.Fatal(err)
	}
	both, err := guard.CheckSecondSourceForTest(ctx, tx, index, set.GuardCandidateTypes(), true, nil, budget)
	if err != nil {
		t.Fatal(err)
	}
	if both.Decision != "near_duplicate" || both.MatchedID == nil || *both.MatchedID != ijBigDup {
		t.Errorf("window %d: with the second source the check answers %+v, want near_duplicate against %s", window, both, ijBigDup)
	}
	return index.MatchedID != nil && *index.MatchedID == ijBigDup
}
