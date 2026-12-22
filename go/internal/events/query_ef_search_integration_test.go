//go:build integration

// query.ef_search in the background arms (issue #694): the recall check
// measures at the depth the search runs at, and the dream's router carries it.
//
//	go test -tags=integration ./internal/events/ -run TestQueryEfSearch -count=1 -v
package events

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/blocktype"
	"github.com/GottZ/ctx/internal/config"
	"github.com/GottZ/ctx/internal/testdb"
)

func TestQueryEfSearchInTheBackground(t *testing.T) {
	seeded := testdb.SetupTestDB(t)
	ctx := context.Background()
	seedRecallScope(t, seeded, recallSeedScope, 40)
	if _, err := seeded.Exec(ctx,
		`DO $$ BEGIN EXECUTE format('ALTER DATABASE %I SET hnsw.ef_search = 77', current_database()); END $$`); err != nil {
		t.Fatal(err)
	}
	pool, w := testdb.WatchSetting(t, seeded, 4, "hnsw.ef_search", func(sql string) bool { return strings.HasPrefix(sql, "SELECT /* recall_leg:ann */") })

	for _, tc := range []struct {
		name          string
		query, recall int
		want          int
		atTheLeg      string
	}{
		{"neither key", 0, 0, 0, "77"},
		{"the search's depth", 123, 0, 123, "123"},
		{"the check's own depth wins", 123, 200, 200, "200"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			truncateRecall(t, pool)
			rc := baseRC()
			rc.EfSearch = tc.recall
			cfg := &config.Config{RecallCheck: rc, Query: config.QueryConfig{EfSearch: tc.query}}
			s := NewScheduler(pool, config.NewStore(cfg), backends.NewPool(nil, nil), StartupConfig{})
			s.SetBlocktypeRegistry(blocktype.NewRegistry())
			if got := s.newRouter(cfg, "").EfSearch; got != tc.query {
				t.Errorf("the dream router's EfSearch = %d, want %d", got, tc.query)
			}
			w.Take()
			if !s.recallCheckOnce(ctx, true, new(uint64), func() int { return 0 }) {
				t.Fatal("the check did not run")
			}
			var n, matching int
			if err := pool.QueryRow(ctx,
				`SELECT count(*)::int, count(*) FILTER (WHERE valid AND ef_search = $1)::int FROM context_recall_runs`, tc.want).Scan(&n, &matching); err != nil {
				t.Fatal(err)
			}
			if n == 0 || matching != n {
				t.Errorf("%d of %d rows measured at ef_search %d", matching, n, tc.want)
			}
			if got := slices.Compact(w.Take()); !slices.Equal(got, []string{tc.atTheLeg}) {
				t.Errorf("hnsw.ef_search at the ANN legs = %v, want [%s] on every one", got, tc.atTheLeg)
			}
		})
	}
}
