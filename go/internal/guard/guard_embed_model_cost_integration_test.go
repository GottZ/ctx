//go:build integration

// The cost of the guard bound to a serving model (issue #651, point 1;
// migration 203, docs/operations.md "Migration 203"): what the condition
// "the vector is of the serving model" costs a check through the index and
// a pick, on the store of TestGuardSupersededCost. Measurements, not gates:
//
//	CTX_GUARD_MODEL_MEASURE=1 [CTX_GUARD_MODEL_ROWS=200000] \
//	  go test -tags=integration -p 1 -count=1 -v -timeout 120m -run 'TestGuardEmbedModelCost|TestGuardPickOtherModelCost' ./internal/guard/
//
// TestGuardEmbedModelCost seeds rows blocks (spCostSeedSQL, the table at
// fillfactor 50 so that a relabel is a HOT update and adds no index entry),
// all of one model, and measures per share of blocks of another model (0,
// 10, 50 %): the check through the index with the form of 201 (five
// parameters, every model a candidate) against the form of 203 (six, the
// serving model only), ABBA over four rounds, on probes of the serving
// model; then the agreement of the form of 203 through the index with the
// exact statement of the same model (guardCheckSourceExactModel) on a part of
// the probes. Then a crowd: probes with k blocks of another model nearer
// than their duplicate V of the serving model, through the index — whether
// the iterative scan still reaches V, beside the exact statement's answer.
//
// TestGuardPickOtherModelCost measures the pick of a batch bound to a model
// while F blocks of another model wait older than 100 of the serving model
// (the state after a confirm with a tenant's embed row left on the old
// model): time and blocks fetched of the pick with the model, against the
// pick without one.
package guard_test

import (
	"context"
	"fmt"
	"math/rand"
	"os"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/blocktype"
	"github.com/GottZ/ctx/internal/guard"
	"github.com/GottZ/ctx/internal/testdb"
)

const (
	emCostModel = "cost-model"
	emCostOther = "cost-other"
)

func emCostRows(t *testing.T) int {
	t.Helper()
	if os.Getenv("CTX_GUARD_MODEL_MEASURE") == "" {
		t.Skip("measurement; set CTX_GUARD_MODEL_MEASURE=1")
	}
	rows := 200_000
	if v := os.Getenv("CTX_GUARD_MODEL_ROWS"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1000 {
			t.Fatalf("CTX_GUARD_MODEL_ROWS=%q", v)
		}
		rows = n
	}
	return rows
}

func emCostExec(t *testing.T, ctx context.Context, conn *pgxpool.Conn, qs ...string) {
	t.Helper()
	for _, q := range qs {
		t0 := time.Now()
		if _, err := conn.Exec(ctx, q); err != nil {
			t.Fatalf("seed: %v\n%s", err, q[:min(len(q), 200)])
		}
		f := strings.Fields(q)
		t.Logf("step %s %s: %s", f[0], f[1], time.Since(t0).Round(time.Millisecond))
	}
}

func TestGuardEmbedModelCost(t *testing.T) {
	rows := emCostRows(t)
	pool := testdb.SetupTestDB(t)
	ctx, cancel := context.WithTimeout(context.Background(), 110*time.Minute)
	defer cancel()
	scopes := make([]string, 10)
	for i := range scopes {
		scopes[i] = fmt.Sprintf("cost-s%d", i)
	}
	epTenant(t, pool, "cost", scopes...)
	epTenant(t, pool, "costx", "costx-s")
	set := blocktype.NewRegistry().Snapshot()

	seed := strings.ReplaceAll(fmt.Sprintf(spCostSeedSQL, rows, 400), "type_name, embedding)", "type_name, embedding, embed_model)")
	seed = strings.ReplaceAll(seed, "::vector(1024)\n  FROM generate_series", "::vector(1024), '"+emCostModel+"'\n  FROM generate_series")
	if strings.Count(seed, "'"+emCostModel+"'") != 2 {
		t.Fatal("could not label the seed")
	}
	conn, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	// Released on every way out: a seed step that fails ends the test
	// (t.Fatalf) before the release below, and the fixture's pool.Close
	// waits for every acquired connection (issue #660, point 9).
	defer conn.Release()
	emCostExec(t, ctx, conn,
		`SET maintenance_work_mem = '2GB'`, `SET max_parallel_maintenance_workers = 0`,
		`ALTER TABLE context_blocks SET (fillfactor = 50)`,
		`DROP INDEX idx_embedding_hnsw`,
		`ALTER TABLE context_blocks DISABLE TRIGGER USER`,
		`ALTER TABLE context_blocks ENABLE TRIGGER trg_block_fulltext`,
		seed,
		`ALTER TABLE context_blocks ENABLE TRIGGER USER`,
		`CREATE INDEX idx_embedding_hnsw ON context_blocks USING hnsw ((embedding::halfvec(1024)) halfvec_cosine_ops) WITH (m = 16, ef_construction = 128)`,
		`ANALYZE context_blocks`)
	conn.Release()

	ids := func(q string) []string {
		r, err := pool.Query(ctx, q)
		if err != nil {
			t.Fatal(err)
		}
		out, err := pgx.CollectRows(r, pgx.RowTo[string])
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	// Probes of the serving model at every share: blocks of buckets 50–99,
	// never relabelled.
	probes := ids(`SELECT id::text FROM (SELECT id, row_number() OVER (ORDER BY id) r FROM context_blocks
		WHERE category = 'cost' AND scope LIKE 'cost-s%' AND abs(hashtext(id::text)) % 100 >= 50) x WHERE r % 499 = 1 LIMIT 200`)
	dup, rev := set.GuardThresholds("knowledge")
	cand := set.GuardCandidateTypes()

	type sample struct {
		took  time.Duration
		s     spCostStats
		match string
	}
	measure := func(ids []string, check func(tx pgx.Tx, id string) (*guard.GuardResult, error)) []sample {
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(ctx) //nolint:errcheck
		if _, err := tx.Exec(ctx, `SELECT set_config('hnsw.ef_search', '800', true), set_config('jit', 'off', true)`); err != nil {
			t.Fatal(err)
		}
		out := make([]sample, len(ids))
		for i, id := range ids {
			s0 := spCostRead(t, tx)
			t0 := time.Now()
			r, err := check(tx, id)
			took := time.Since(t0)
			if err != nil {
				t.Fatalf("check %s: %v", id, err)
			}
			s1 := spCostRead(t, tx)
			m := r.Decision
			if r.MatchedID != nil {
				m += " " + *r.MatchedID
			}
			out[i] = sample{took, spCostStats{s1.hnsw - s0.hnsw, s1.heap - s0.heap, s1.links - s0.links}, m}
		}
		return out
	}
	summary := func(name string, all []sample) {
		ts := make([]float64, len(all))
		var h, b float64
		for i, s := range all {
			ts[i] = float64(s.took.Microseconds()) / 1000
			h += float64(s.s.hnsw)
			b += float64(s.s.heap)
		}
		sort.Float64s(ts)
		n := float64(len(all))
		t.Logf("%-44s n=%4d p50 %7.2f ms  p90 %7.2f ms  HNSW %8.1f  heap %8.1f (blocks per check, mean)",
			name, len(all), ts[len(ts)/2], ts[len(ts)*9/10], h/n, b/n)
	}
	unbound := func(tx pgx.Tx, id string) (*guard.GuardResult, error) {
		return guard.CheckBlockForTest(ctx, tx, id, dup, rev, cand, false, false)
	}
	bound := func(tx pgx.Tx, id string) (*guard.GuardResult, error) {
		return guard.CheckBlockOfForTest(ctx, tx, id, dup, rev, cand, false, false, []string{emCostModel})
	}
	boundExact := func(tx pgx.Tx, id string) (*guard.GuardResult, error) {
		return guard.CheckBlockOfForTest(ctx, tx, id, dup, rev, cand, false, true, []string{emCostModel})
	}

	for _, share := range []int{0, 10, 50} {
		if share > 0 {
			t0 := time.Now()
			tag, err := pool.Exec(ctx, `UPDATE context_blocks SET embed_model = $1
				WHERE category = 'cost' AND embed_model = $2 AND abs(hashtext(id::text)) % 100 < $3`, emCostOther, emCostModel, share)
			if err != nil {
				t.Fatal(err)
			}
			var hot float64
			_ = pool.QueryRow(ctx, `SELECT n_tup_hot_upd::float8 / NULLIF(n_tup_upd, 0) FROM pg_stat_user_tables WHERE relname = 'context_blocks'`).Scan(&hot)
			t.Logf("relabel to %d %%: %d rows in %s (HOT share since start %.2f)", share, tag.RowsAffected(), time.Since(t0).Round(time.Millisecond), hot)
			if _, err := pool.Exec(ctx, `ANALYZE context_blocks`); err != nil {
				t.Fatal(err)
			}
		}
		var a, b []sample
		for _, form := range []string{"A", "B", "B", "A", "A", "B", "B", "A"} {
			if form == "A" {
				a = append(a, measure(probes, unbound)...)
			} else {
				b = append(b, measure(probes, bound)...)
			}
		}
		summary(fmt.Sprintf("%2d %% other, index, form of 201", share), a)
		summary(fmt.Sprintf("%2d %% other, index, form of 203", share), b)
		differ := 0
		for i := range probes {
			if a[i].match != b[i].match {
				differ++
			}
		}
		t.Logf("%2d %% other: %d of %d probes answered differently by the two forms (a match of another model)", share, differ, len(probes))
		// Agreement of the index route of 203 with the exact statement of
		// the same model, on the first 40 probes (an exact check reads the
		// tenant's whole circle).
		part := probes[:min(40, len(probes))]
		ix := measure(part, bound)
		ex := measure(part, boundExact)
		agree := 0
		for i := range part {
			if ix[i].match == ex[i].match {
				agree++
			}
		}
		summary(fmt.Sprintf("%2d %% other, exact, form of 203", share), ex)
		t.Logf("%2d %% other: the index route of 203 agrees with the exact statement on %d of %d probes", share, agree, len(part))
	}

	// The crowd: k blocks of another model nearer to the probe N than its
	// duplicate V of the serving model, in N's scope, through the index at
	// ef_search 800 (hnsw.max_scan_tuples at its default).
	rng := rand.New(rand.NewSource(6511))
	vecText := func(v []float32) string {
		var sb strings.Builder
		sb.WriteByte('[')
		for i, x := range v {
			if i > 0 {
				sb.WriteByte(',')
			}
			sb.WriteString(strconv.FormatFloat(float64(x), 'g', 7, 32))
		}
		sb.WriteByte(']')
		return sb.String()
	}
	insert := func(batch *pgx.Batch, title, model string, v []float32) {
		batch.Queue(`INSERT INTO context_blocks (category, title, content, scope, type_name, embedding, embed_model)
			VALUES ('crowd', $1, 'x', 'cost-s0', 'knowledge', $2::text::vector(1024), $3)`, title, vecText(v), model)
	}
	var maxScan string
	if err := pool.QueryRow(ctx, `SHOW hnsw.max_scan_tuples`).Scan(&maxScan); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ k, probes int }{{0, 5}, {100, 5}, {1000, 5}, {10000, 2}, {30000, 1}} {
		t0 := time.Now()
		var ns, vs []string
		for p := 0; p < c.probes; p++ {
			dir := epVec(rng)
			tag := fmt.Sprintf("crowd-%d-%d", c.k, p)
			for j := 0; j < c.k; j += 1000 {
				batch := &pgx.Batch{}
				for i := j; i < min(j+1000, c.k); i++ {
					insert(batch, fmt.Sprintf("%s-o%d", tag, i), emCostOther, epNear(rng, dir, 0.997))
				}
				if err := pool.SendBatch(ctx, batch).Close(); err != nil {
					t.Fatalf("crowd %s: %v", tag, err)
				}
			}
			batch := &pgx.Batch{}
			insert(batch, tag+"-v", emCostModel, epNear(rng, dir, 0.985))
			insert(batch, tag+"-n", emCostModel, dir)
			if err := pool.SendBatch(ctx, batch).Close(); err != nil {
				t.Fatalf("crowd %s: %v", tag, err)
			}
			for _, x := range []struct {
				title string
				into  *[]string
			}{{tag + "-n", &ns}, {tag + "-v", &vs}} {
				var id string
				if err := pool.QueryRow(ctx, `SELECT id::text FROM context_blocks WHERE title = $1`, x.title).Scan(&id); err != nil {
					t.Fatal(err)
				}
				*x.into = append(*x.into, id)
			}
		}
		seeded := time.Since(t0)
		var ix, ex []sample
		for r := 0; r < 3; r++ {
			ix = append(ix, measure(ns, bound)...)
		}
		ex = measure(ns, boundExact)
		hitIx, hitEx := 0, 0
		for i := range ns {
			if strings.HasSuffix(ix[i].match, " "+vs[i]) {
				hitIx++
			}
			if strings.HasSuffix(ex[i].match, " "+vs[i]) {
				hitEx++
			}
		}
		answers := make([]string, len(ns))
		for i := range ns {
			answers[i] = strings.Fields(ix[i].match)[0]
		}
		summary(fmt.Sprintf("crowd %5d other, index, form of 203", c.k), ix)
		t.Logf("crowd %5d other (max_scan_tuples %s, seeded in %s): the index route found V on %d of %d probes, the exact statement on %d (index answers %v)",
			c.k, maxScan, seeded.Round(time.Second), hitIx, len(ns), hitEx, answers)
	}
}

func TestGuardPickOtherModelCost(t *testing.T) {
	emCostRows(t)
	pool := testdb.SetupTestDB(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Minute)
	defer cancel()
	types := blocktype.NewRegistry().Snapshot().GuardCheckTypes()
	conn, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Release() // a failed step ends the test before the release below (issue #660, point 9)
	emCostExec(t, ctx, conn, `DROP INDEX idx_embedding_hnsw`)
	conn.Release()
	vec := `(SELECT ARRAY(SELECT 0.03125::real FROM generate_series(1, 1024))::vector(1024))`
	other := 0
	for _, f := range []int{10_000, 100_000} {
		t0 := time.Now()
		if _, err := pool.Exec(ctx, `INSERT INTO context_blocks (category, title, content, scope, type_name, embedding, embed_model, created_at)
			SELECT 'pick', 'other-' || i, 'x', 'private', 'knowledge', `+vec+`, $1, timestamptz '2026-12-01' + i * interval '1 second'
			  FROM generate_series($2::int, $3::int - 1) i`, emCostOther, other, f); err != nil {
			t.Fatal(err)
		}
		other = f
		if _, err := pool.Exec(ctx, `DELETE FROM context_blocks WHERE title LIKE 'serving-%'`); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, `INSERT INTO context_blocks (category, title, content, scope, type_name, embedding, embed_model, created_at)
			SELECT 'pick', 'serving-' || i, 'x', 'private', 'knowledge', `+vec+`, $1, timestamptz '2026-12-10' + i * interval '1 second'
			  FROM generate_series(0, 99) i`, emCostModel); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, `VACUUM ANALYZE context_blocks`); err != nil {
			t.Fatal(err)
		}
		t.Logf("%d blocks of another model waiting, 100 of the serving model newer (seeded in %s)", f, time.Since(t0).Round(time.Millisecond))
		run := func(name string, labels []string) {
			var ts []float64
			var heap, idx int64
			for r := 0; r < 7; r++ {
				tx, err := pool.Begin(ctx)
				if err != nil {
					t.Fatal(err)
				}
				// A failed statistics read ends the test before the rollback
				// below; the open transaction would hold its connection and
				// the fixture's pool.Close with it (issue #660, point 9).
				defer func() { _ = tx.Rollback(ctx) }()
				read := func() (h, i int64) {
					if err := tx.QueryRow(ctx, `SELECT pg_stat_get_xact_blocks_fetched('context_blocks'::regclass),
						pg_stat_get_xact_blocks_fetched('idx_guard_pending_type'::regclass)`).Scan(&h, &i); err != nil {
						t.Fatal(err)
					}
					return h, i
				}
				h0, i0 := read()
				t1 := time.Now()
				got, err := guard.PickPendingOfForTest(ctx, tx, types, labels, 100)
				took := time.Since(t1)
				h1, i1 := read()
				_ = tx.Rollback(ctx)
				if err != nil {
					t.Fatalf("pick: %v", err)
				}
				if r == 0 {
					t.Logf("%s: picked %d", name, len(got))
				}
				if r > 0 { // the first run warms the cache
					ts = append(ts, float64(took.Microseconds())/1000)
					heap += h1 - h0
					idx += i1 - i0
				}
			}
			sort.Float64s(ts)
			n := int64(len(ts))
			t.Logf("%-40s p50 %8.2f ms  max %8.2f ms  heap %8d  idx_guard_pending_type %6d (blocks fetched per pick)",
				name, ts[len(ts)/2], ts[len(ts)-1], heap/n, idx/n)
		}
		run(fmt.Sprintf("F=%d, pick without a model", f), nil)
		run(fmt.Sprintf("F=%d, pick bound to the serving model", f), []string{emCostModel})
	}
}
