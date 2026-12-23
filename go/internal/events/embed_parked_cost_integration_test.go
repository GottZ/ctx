//go:build integration

package events

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/config"
	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

// TestParkedBlocksCostThePickNothing (issue #536, point 9): a pick that finds
// nothing read every parked block of its classes and its memo, 5 to 8 buffers
// each, once per tick, tenant and instance; and in a release round in which the
// blocks are parked again the pick of the k-th block read the k-1 before it, so
// the round was quadratic. The blocks are parked by the arm, released by the
// tenant's admin and parked by the arm again. Bound: the pick reads no more than
// a tenth of a buffer per parked block above what it reads without one, on the
// custom and the generic plan at both values of random_page_cost.
//
//	go test -tags=integration ./internal/events/ -run TestParkedBlocksCostThePickNothing -count=1 -v
func TestParkedBlocksCostThePickNothing(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	s := NewScheduler(pool, config.NewStore(&config.Config{}), backends.NewPool(nil, nil), StartupConfig{})
	srv, _ := releaseEmbedServer(t, 0, nil)
	router := releaseRouter(t, srv.URL)
	const scope, n = "m212-c:data", 400
	tn, err := store.CreateTenant(ctx, pool, "m212-c", "m212-c")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.AssignTenantScope(ctx, pool, tn.ID, scope, nil); err != nil {
		t.Fatal(err)
	}
	owned := []string{scope}
	small := releaseCfg(50, time.Minute, time.Hour)
	parkAll := func(limit int) {
		t.Helper()
		for i := range limit {
			if out, err := s.backfillStep(ctx, router, small, owned); err != nil || out != backfillParked {
				t.Fatalf("step %d: %v, %v; want a parked block", i, out, err)
			}
		}
	}
	cost := func() map[string]int64 {
		t.Helper()
		if _, err := pool.Exec(ctx, `ANALYZE context_blocks, context_embed_failures`); err != nil {
			t.Fatal(err)
		}
		cl := backfillClasses(router, small, owned, router.EmbedCeiling())
		args := append(cl.Args(), []string{})
		out := map[string]int64{}
		for _, rpc := range testdb.RandomPageCosts {
			p := testdb.WithRandomPageCost(t, pool, rpc)
			// The first pick behind a park still meets the entries the parked
			// blocks left in the index and marks them dead.
			testdb.ExplainCustom(t, p, backfillPickSQL, args...)
			out[rpc+" custom"] = testdb.ExplainCustom(t, p, backfillPickSQL, args...).Buffers
			out[rpc+" generic"] = testdb.ExplainGeneric(t, p, backfillPickSQL, args...).Buffers
		}
		return out
	}
	want := func(when string, parked int, before, after map[string]int64) {
		t.Helper()
		t.Logf("%s: %d parked, buffers of a pick %v, without parked blocks %v", when, parked, after, before)
		for plan, b := range after {
			if limit := before[plan] + int64(parked/10); b > limit {
				t.Errorf("%s, random_page_cost %s plan: a pick beside %d parked blocks reads %d buffers, want at most %d", when, plan, parked, b, limit)
			}
		}
	}

	// The rest of the scope: blocks the backfill does not take. Where the scope
	// holds little else, the planner reads all of it.
	if _, err := pool.Exec(ctx, `INSERT INTO context_blocks (category, title, content, scope, type_name)
		SELECT 'learnings', 'm212 rest ' || g, repeat('lorem ipsum ', 40), $1, 'checkpoint' FROM generate_series(1, 10000) g`, scope); err != nil {
		t.Fatal(err)
	}
	long := strings.Repeat("a long text ", 40)
	none := cost()
	for i := range n {
		if _, err := store.UpsertBlock(ctx, pool, "learnings", fmt.Sprintf("m212 %03d", i), long, nil, nil, scope, true, store.SensitivityWrite{}, ""); err != nil {
			t.Fatal(err)
		}
	}
	parkAll(n)
	want("an idle pick", n, none, cost())

	rel := store.BackfillRelease{Class: store.EmbedFailureOversize, TenantID: tn.ID, Hold: time.Hour}
	dry, err := store.ReleaseBackfillMemos(ctx, pool, rel)
	if err != nil || dry.Counted != n {
		t.Fatalf("dry run: %+v, %v", dry, err)
	}
	rel.Confirm, rel.AsOf = &dry.Counted, &dry.AsOf
	if res, err := store.ReleaseBackfillMemos(ctx, pool, rel); err != nil || res.Released != n {
		t.Fatalf("release: %+v, %v", res, err)
	}
	const rest = 20
	parkAll(n - rest)
	want("in a release round", n-rest, none, cost())
	parkAll(rest)
	if out, err := s.backfillStep(ctx, router, small, owned); err != nil || out != backfillIdle {
		t.Errorf("after the round: %v, %v; want nothing left", out, err)
	}
}
