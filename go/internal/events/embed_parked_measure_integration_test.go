//go:build integration

package events

import (
	"context"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/config"
	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

// TestParkedBlocksMeasure measures what parked blocks cost the arm (issue
// #536, point 9) in a store of CTX_M212_ROWS blocks (skipped without it): the
// buffers and the time of a pick that finds nothing, with the parked blocks of
// the sizes CTX_M212_PARKED names, at both values of random_page_cost, and a
// release round: how long the tenant's release takes, and how many of the
// released blocks the arm has parked again after at most
// CTX_M212_ROUND_SECONDS (120). Measurement only; it runs on a tree before
// migration 212 as well.
//
//	CTX_M212_ROWS=1000000 CTX_M212_PARKED=10000,100000 go test -tags=integration ./internal/events/ -run TestParkedBlocksMeasure -count=1 -v -timeout 60m
func TestParkedBlocksMeasure(t *testing.T) {
	rows := os.Getenv("CTX_M212_ROWS")
	if rows == "" {
		t.Skip("CTX_M212_ROWS unset: measurement only")
	}
	limit := 120 * time.Second
	if v, err := strconv.Atoi(os.Getenv("CTX_M212_ROUND_SECONDS")); err == nil {
		limit = time.Duration(v) * time.Second
	}
	ctx := context.Background()
	for parked := range strings.SplitSeq(os.Getenv("CTX_M212_PARKED"), ",") {
		t.Run("parked="+parked, func(t *testing.T) {
			pool := testdb.SetupTestDB(t)
			s := NewScheduler(pool, config.NewStore(&config.Config{}), backends.NewPool(nil, nil), StartupConfig{})
			srv, _ := releaseEmbedServer(t, 0, nil)
			router := releaseRouter(t, srv.URL)
			const scope = "m212-t:data"
			tn, err := store.CreateTenant(ctx, pool, "m212-t", "m212-t")
			if err != nil {
				t.Fatal(err)
			}
			if _, err := store.AssignTenantScope(ctx, pool, tn.ID, scope, nil); err != nil {
				t.Fatal(err)
			}
			for _, q := range []string{
				`DROP INDEX IF EXISTS idx_embedding_hnsw`,
				`DROP INDEX IF EXISTS idx_blocks_guard_keys`,
				`ALTER TABLE context_blocks DISABLE TRIGGER USER`,
				// The rest of the store: blocks the backfill does not take.
				`INSERT INTO context_blocks (category, title, content, scope, type_name, embed_excluded, created_at, updated_at)
				 SELECT 'cat-' || g % 20, 'a title of an ordinary length for block ' || g, repeat('lorem ipsum dolor sit amet ', 40) || g, 'm212-' || g % 50,
				        'checkpoint', true, now() - g * interval '1 second', now() - g * interval '1 second'
				   FROM generate_series(1, ` + rows + `) g`,
				`INSERT INTO context_blocks (category, title, content, scope, created_at, updated_at)
				 SELECT 'learnings', 'parked ' || g, repeat('a long text ', 40) || g, '` + scope + `', now() - g * interval '1 second', now()
				   FROM generate_series(1, ` + parked + `) g`,
				`ALTER TABLE context_blocks ENABLE TRIGGER USER`,
				`INSERT INTO context_embed_failures (block_id, migration_id, attempts, last_error, last_class, next_attempt_at)
				 SELECT id, NULL, 1, 'oversize: seeded', 'oversize', 'infinity' FROM context_blocks WHERE scope = '` + scope + `'`,
				`VACUUM ANALYZE context_blocks`,
				`VACUUM ANALYZE context_embed_failures`,
			} {
				if _, err := pool.Exec(ctx, q); err != nil {
					t.Fatalf("%.60s: %v", q, err)
				}
			}
			owned := []string{scope}
			cl := backfillClasses(router, releaseCfg(50, time.Minute, time.Hour), owned, router.EmbedCeiling())
			for _, rpc := range testdb.RandomPageCosts {
				p := testdb.WithRandomPageCost(t, pool, rpc)
				releasePickBuffers(t, p, router, owned) // warm
				start := time.Now()
				var none string
				err := p.QueryRow(ctx, backfillPickSQL, append(cl.Args(), []string{})...).Scan(&none, &none, &none)
				took := time.Since(start)
				if err == nil {
					t.Fatal("the idle pick found a block")
				}
				t.Logf("MEASURE rows=%s parked=%s random_page_cost=%s: an idle pick reads %d buffers, %s",
					rows, parked, rpc, releasePickBuffers(t, p, router, owned), took.Round(10*time.Microsecond))
			}

			var released int64
			start := time.Now()
			for {
				dry, err := store.ReleaseBackfillMemos(ctx, pool, store.BackfillRelease{Class: store.EmbedFailureOversize, TenantID: tn.ID, Hold: time.Hour})
				if err != nil {
					t.Fatal(err)
				}
				if dry.Counted == 0 {
					break
				}
				res, err := store.ReleaseBackfillMemos(ctx, pool, store.BackfillRelease{Class: store.EmbedFailureOversize, TenantID: tn.ID, Hold: time.Hour, Confirm: &dry.Counted, AsOf: &dry.AsOf})
				if err != nil {
					t.Fatal(err)
				}
				released += res.Released
			}
			t.Logf("MEASURE rows=%s parked=%s: releasing %d memos page by page took %s", rows, parked, released, time.Since(start).Round(time.Millisecond))

			small := releaseCfg(50, time.Minute, time.Hour)
			start = time.Now()
			n, done := 0, false
			for time.Since(start) < limit {
				out, err := s.backfillStep(ctx, router, small, owned)
				if err != nil {
					t.Fatal(err)
				}
				if done = out == backfillIdle; done {
					break
				}
				n++
			}
			took := time.Since(start)
			tail := time.Now()
			for range 20 {
				if _, err := s.backfillStep(ctx, router, small, owned); err != nil {
					t.Fatal(err)
				}
			}
			t.Logf("MEASURE rows=%s parked=%s: the round parked %d of %d again in %s (ended: %v); a step costs %s at its end",
				rows, parked, n, released, took.Round(time.Millisecond), done, (time.Since(tail) / 20).Round(10*time.Microsecond))
		})
	}
}
