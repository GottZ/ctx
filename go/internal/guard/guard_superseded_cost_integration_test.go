//go:build integration

// The cost of migration 201 (docs/operations.md, "Migration 201"): what the
// candidate predicate "superseded by no other block" — the pointer and the
// per-row probe of the supersedes links — costs a guard check, before and
// after, on the same store and the same probes. A measurement, not a gate:
//
//	CTX_GUARD_SUPERSEDED_MEASURE=1 [CTX_GUARD_SUPERSEDED_ROWS=200000] \
//	  go test -tags=integration -p 1 -count=1 -v -timeout 90m -run TestGuardSupersededCost ./internal/guard/
//
// The store is seeded by SQL with the user triggers off (as the EXPLAIN gate
// of T7 does): rows blocks in ten scopes of one tenant, vectors clustered
// around 4 000 centres, the HNSW index built after the load with the
// production parameters (m 16, ef_construction 128; serial, in 2 GB of
// maintenance_work_mem — a parallel build needs shared memory a test
// container does not have); dream links with a
// fan-in like the live store's (half the blocks get three incoming topical
// links) and 1 % hub targets with 50 incoming; 2 % of the blocks superseded
// by a pinned link with the pointer set (a declaration's shape), 2 % hidden by
// a link alone (raw 0.9, weighted 0.675). How a row got its state does not
// change what a check reads; the correctness of the states is pinned by the
// tests that write through the production path
// (guard_superseded_integration_test.go).
//
// Measured per check: wall time of the statement (guard.CheckBlockForTest
// with the batch's ef_search 800 and index plan, or the exact statement),
// and the blocks fetched from the HNSW index, context_blocks and
// context_dream_links with the three indexes the predicate can read —
// idx_dream_links_target, the primary key, idx_dream_links_supersedes
// (pg_stat_get_xact_blocks_fetched around it). The
// bodies of 188 and 201 alternate ABBA over eight rounds, the same probes in
// every round; the exact route compares the statement with and without the
// predicate on a scope of 400 blocks. Then a crowd: probes with k superseded
// blocks nearer than their live duplicate, through the index.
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

	"github.com/GottZ/ctx/internal/blocktype"
	"github.com/GottZ/ctx/internal/guard"
	"github.com/GottZ/ctx/internal/testdb"
	"github.com/GottZ/ctx/migrations"
)

// spCostStats are the blocks one check fetched.
type spCostStats struct{ hnsw, heap, links int64 }

const spCostStatsSQL = `SELECT pg_stat_get_xact_blocks_fetched('idx_embedding_hnsw'::regclass),
	pg_stat_get_xact_blocks_fetched('context_blocks'::regclass),
	pg_stat_get_xact_blocks_fetched('idx_dream_links_target'::regclass)
	  + pg_stat_get_xact_blocks_fetched('context_dream_links_pkey'::regclass)
	  + pg_stat_get_xact_blocks_fetched('idx_dream_links_supersedes'::regclass)
	  + pg_stat_get_xact_blocks_fetched('context_dream_links'::regclass)`

func spCostRead(t *testing.T, tx pgx.Tx) spCostStats {
	t.Helper()
	var s spCostStats
	if err := tx.QueryRow(context.Background(), spCostStatsSQL).Scan(&s.hnsw, &s.heap, &s.links); err != nil {
		t.Fatal(err)
	}
	return s
}

// spCostSeedSQL builds the store: $1 rows in the scopes cost-s0..s9, $2 rows
// in costx-s (the exact route's circle). Vectors: a centre plus noise.
const spCostSeedSQL = `
CREATE TEMP TABLE sp_centres AS
  SELECT c, ARRAY(SELECT random()::real - 0.5 + 0 * c FROM generate_series(1, 1024)) AS v
    FROM generate_series(0, 3999) c;
CREATE UNIQUE INDEX ON sp_centres (c);
ANALYZE sp_centres;
INSERT INTO context_blocks (id, category, title, content, scope, type_name, embedding)
SELECT ('019f2010-0000-7000-9000-' || lpad(to_hex(i), 12, '0'))::uuid,
       'cost', 'cost-' || i, 'x', 'cost-s' || (i %% 10), 'knowledge',
       ARRAY(SELECT u.x + (random()::real - 0.5) * 0.25 + 0 * i FROM unnest(sc.v) WITH ORDINALITY u(x, k) ORDER BY u.k)::vector(1024)
  FROM generate_series(0, %d - 1) i
  JOIN sp_centres sc ON sc.c = (i::bigint * 7919) %% 4000;
INSERT INTO context_blocks (id, category, title, content, scope, type_name, embedding)
SELECT ('019f2011-0000-7000-9000-' || lpad(to_hex(i), 12, '0'))::uuid,
       'cost', 'costx-' || i, 'x', 'costx-s', 'knowledge',
       ARRAY(SELECT u.x + (random()::real - 0.5) * 0.25 + 0 * i FROM unnest(sc.v) WITH ORDINALITY u(x, k) ORDER BY u.k)::vector(1024)
  FROM generate_series(0, %d - 1) i
  JOIN sp_centres sc ON sc.c = i %% 40;
`

// spCostLinksSQL: topical fan-in, hubs, and the two supersede shapes, inside
// each scope (a supersedes link joins blocks of one scope).
const spCostLinksSQL = `
CREATE TEMP TABLE sp_b AS
  SELECT id, scope, row_number() OVER (PARTITION BY scope ORDER BY id) AS r,
         count(*) OVER (PARTITION BY scope) AS n
    FROM context_blocks WHERE category = 'cost';
CREATE UNIQUE INDEX ON sp_b (scope, r);
ANALYZE sp_b;
INSERT INTO context_dream_links (source_block_id, target_block_id, relationship, confidence, raw_confidence, scope)
SELECT s.id, t.id, 'topical', 0.6, 0.8, s.scope
  FROM sp_b t CROSS JOIN generate_series(1, 3) j
  JOIN sp_b s ON s.scope = t.scope AND s.r = 1 + ((t.r * 31 + j * 1009) % t.n)
 WHERE t.r % 2 = 0 AND s.id <> t.id
ON CONFLICT DO NOTHING;
INSERT INTO context_dream_links (source_block_id, target_block_id, relationship, confidence, raw_confidence, scope)
SELECT s.id, t.id, 'topical', 0.6, 0.8, s.scope
  FROM sp_b t CROSS JOIN generate_series(1, 50) j
  JOIN sp_b s ON s.scope = t.scope AND s.r = 1 + ((t.r * 17 + j * 7) % t.n)
 WHERE t.r % 100 = 7 AND s.id <> t.id
ON CONFLICT DO NOTHING;
CREATE TEMP TABLE sp_pairs AS
  SELECT t.id AS target, s.id AS source, s.scope, t.r % 100 < 2 AS pointer
    FROM sp_b t JOIN sp_b s ON s.scope = t.scope AND s.r = 1 + (t.r % t.n)
   WHERE t.r % 100 < 4;
INSERT INTO context_dream_links (source_block_id, target_block_id, relationship, confidence, raw_confidence, scope, pinned)
SELECT source, target, 'supersedes', CASE WHEN pointer THEN 1 ELSE 0.675 END,
       CASE WHEN pointer THEN 1 ELSE 0.9 END, scope, pointer FROM sp_pairs
ON CONFLICT (source_block_id, target_block_id) DO UPDATE
  SET relationship = 'supersedes', confidence = EXCLUDED.confidence,
      raw_confidence = EXCLUDED.raw_confidence, pinned = EXCLUDED.pinned;
UPDATE context_blocks cb SET superseded_by = p.source, lifecycle_state = 'snapshot'
  FROM sp_pairs p WHERE p.pointer AND cb.id = p.target;
`

func TestGuardSupersededCost(t *testing.T) {
	if os.Getenv("CTX_GUARD_SUPERSEDED_MEASURE") == "" {
		t.Skip("measurement; set CTX_GUARD_SUPERSEDED_MEASURE=1")
	}
	rows := 200_000
	if v := os.Getenv("CTX_GUARD_SUPERSEDED_ROWS"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1000 {
			t.Fatalf("CTX_GUARD_SUPERSEDED_ROWS=%q", v)
		}
		rows = n
	}
	const smallCircle = 400
	pool := testdb.SetupTestDB(t)
	ctx, cancel := context.WithTimeout(context.Background(), 85*time.Minute)
	defer cancel()
	scopes := make([]string, 10)
	for i := range scopes {
		scopes[i] = fmt.Sprintf("cost-s%d", i)
	}
	epTenant(t, pool, "cost", scopes...)
	epTenant(t, pool, "costx", "costx-s")
	set := blocktype.NewRegistry().Snapshot()

	start := time.Now()
	conn, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`SET maintenance_work_mem = '2GB'`, `SET max_parallel_maintenance_workers = 0`,
		`DROP INDEX idx_embedding_hnsw`,
		`ALTER TABLE context_blocks DISABLE TRIGGER USER`,
		`ALTER TABLE context_blocks ENABLE TRIGGER trg_block_fulltext`,
		fmt.Sprintf(spCostSeedSQL, rows, smallCircle),
		`ALTER TABLE context_blocks ENABLE TRIGGER USER`,
		`ALTER TABLE context_dream_links DISABLE TRIGGER USER`,
		spCostLinksSQL,
		`ALTER TABLE context_dream_links ENABLE TRIGGER USER`,
		`CREATE INDEX idx_embedding_hnsw ON context_blocks USING hnsw ((embedding::halfvec(1024)) halfvec_cosine_ops) WITH (m = 16, ef_construction = 128)`,
		`ANALYZE context_blocks`, `ANALYZE context_dream_links`,
	} {
		t0 := time.Now()
		if _, err := conn.Exec(ctx, q); err != nil {
			conn.Release()
			t.Fatalf("seed: %v\n%s", err, q[:min(len(q), 200)])
		}
		t.Logf("seed step %s: %s", strings.Fields(q)[0]+" "+strings.Fields(q)[1], time.Since(t0).Round(time.Millisecond))
	}
	conn.Release()
	var nBlocks, nLinks, nPointer, nLinkOnly int64
	var maxFanIn int64
	if err := pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM context_blocks),
		(SELECT count(*) FROM context_dream_links),
		(SELECT count(*) FROM context_blocks WHERE superseded_by IS NOT NULL),
		(SELECT count(*) FROM context_blocks cb WHERE superseded_by IS NULL AND EXISTS (SELECT 1 FROM context_dream_links dl
		   WHERE dl.target_block_id = cb.id AND dl.relationship = 'supersedes')),
		(SELECT max(n) FROM (SELECT count(*) n FROM context_dream_links GROUP BY target_block_id) x)`).
		Scan(&nBlocks, &nLinks, &nPointer, &nLinkOnly, &maxFanIn); err != nil {
		t.Fatal(err)
	}
	t.Logf("store: %d blocks, %d links (max fan-in %d), %d superseded by pointer, %d by a link only; seeded in %s",
		nBlocks, nLinks, maxFanIn, nPointer, nLinkOnly, time.Since(start).Round(time.Second))

	probesOf := func(q string) []string {
		r, err := pool.Query(ctx, q)
		if err != nil {
			t.Fatal(err)
		}
		ids, err := pgx.CollectRows(r, pgx.RowTo[string])
		if err != nil {
			t.Fatal(err)
		}
		return ids
	}
	// Probes: live blocks, every 997th, so the pick does not follow the seed.
	bigProbes := probesOf(`SELECT id::text FROM (SELECT id, row_number() OVER (ORDER BY id) r FROM context_blocks
		WHERE category = 'cost' AND scope LIKE 'cost-s%' AND superseded_by IS NULL) x WHERE r % 997 = 1 LIMIT 200`)
	smallProbes := probesOf(`SELECT id::text FROM context_blocks WHERE scope = 'costx-s' ORDER BY id LIMIT 100`)

	body := func(version int) {
		names, err := migrations.FS.ReadDir(".")
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range names {
			if strings.HasPrefix(e.Name(), strconv.Itoa(version)+"_") {
				sql, err := migrations.FS.ReadFile(e.Name())
				if err != nil {
					t.Fatal(err)
				}
				if _, err := pool.Exec(ctx, string(sql)); err != nil {
					t.Fatalf("body %d: %v", version, err)
				}
				return
			}
		}
		t.Fatalf("no migration %d", version)
	}
	exactNew := guard.GuardCheckSourceExactForTest
	exactOld := strings.Replace(exactNew, "\n\t       AND "+guard.GuardNotSupersededSQLForTest, "", 1)
	if exactOld == exactNew {
		t.Fatal("could not take the predicate out of the exact statement")
	}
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
		var h, b, l float64
		for i, s := range all {
			ts[i] = float64(s.took.Microseconds()) / 1000
			h += float64(s.s.hnsw)
			b += float64(s.s.heap)
			l += float64(s.s.links)
		}
		sort.Float64s(ts)
		n := float64(len(all))
		t.Logf("%-34s n=%4d p50 %6.2f ms  p90 %6.2f ms  HNSW %8.1f  heap %7.1f  links %6.1f (blocks per check, mean)",
			name, len(all), ts[len(ts)/2], ts[len(ts)*9/10], h/n, b/n, l/n)
	}

	// Index route, ABBA over eight rounds: body 188 (A) and 201 (B).
	indexCheck := func(tx pgx.Tx, id string) (*guard.GuardResult, error) {
		return guard.CheckBlockForTest(ctx, tx, id, dup, rev, cand, false, false)
	}
	var rounds = map[int][][]sample{}
	for _, v := range []int{188, 201, 201, 188, 188, 201, 201, 188} {
		body(v)
		rounds[v] = append(rounds[v], measure(bigProbes, indexCheck))
	}
	for _, v := range []int{188, 201} {
		var all []sample
		for _, r := range rounds[v] {
			all = append(all, r...)
		}
		summary(fmt.Sprintf("index route, body %d", v), all)
	}
	differ := 0
	for i := range bigProbes {
		if rounds[188][0][i].match != rounds[201][0][i].match {
			differ++
		}
	}
	t.Logf("index route: %d of %d probes answered differently by 188 and 201 (a superseded or hidden match)", differ, len(bigProbes))

	// Exact route on the small circle, with and without the predicate.
	exactCheck := func(src string) func(tx pgx.Tx, id string) (*guard.GuardResult, error) {
		return func(tx pgx.Tx, id string) (*guard.GuardResult, error) {
			var r guard.GuardResult
			var matched, title, scope *string
			var cross, pair bool
			err := tx.QueryRow(ctx, `SELECT g.decision, g.top_similarity, g.matched_id::text, g.matched_title, g.matched_scope, g.is_cross_scope, false
				FROM `+src+` g`, id, dup, rev, cand, false).Scan(&r.Decision, &r.Similarity, &matched, &title, &scope, &cross, &pair)
			r.MatchedID = matched
			return &r, err
		}
	}
	// After: the batch's own call (guardExactPlanOn around the statement).
	exactAfter := func(tx pgx.Tx, id string) (*guard.GuardResult, error) {
		return guard.CheckBlockForTest(ctx, tx, id, dup, rev, cand, false, true)
	}
	var exOld, exNew []sample
	for _, old := range []bool{true, false, false, true, true, false, false, true} {
		check := exactAfter
		if old {
			check = exactCheck(exactOld)
		}
		s := measure(smallProbes, check)
		if old {
			exOld = append(exOld, s...)
		} else {
			exNew = append(exNew, s...)
		}
	}
	summary("exact route, circle 400, before", exOld)
	summary("exact route, circle 400, after", exNew)

	// The crowd: k superseded blocks nearer than the live duplicate V of the
	// probe N, all superseded by one block through pinned links with the
	// pointer set, five probes per k, through the index at ef_search 800.
	rng := rand.New(rand.NewSource(2012))
	vecText := func(v []float32) string {
		var b strings.Builder
		b.WriteByte('[')
		for i, x := range v {
			if i > 0 {
				b.WriteByte(',')
			}
			b.WriteString(strconv.FormatFloat(float64(x), 'g', 7, 32))
		}
		b.WriteByte(']')
		return b.String()
	}
	insert := func(batch *pgx.Batch, title string, v []float32) {
		batch.Queue(`INSERT INTO context_blocks (category, title, content, scope, type_name, embedding)
			VALUES ('crowd', $1, 'x', 'cost-s0', 'knowledge', $2::text::vector(1024))`, title, vecText(v))
	}
	for _, k := range []int{0, 10, 100, 1000} {
		var probes []string
		for p := 0; p < 5; p++ {
			dir := epVec(rng)
			tag := fmt.Sprintf("crowd-%d-%d", k, p)
			batch := &pgx.Batch{}
			for j := 0; j < k; j++ {
				insert(batch, fmt.Sprintf("%s-c%d", tag, j), epNear(rng, dir, 0.997))
			}
			insert(batch, tag+"-v", epNear(rng, dir, 0.985))
			insert(batch, tag+"-n", dir)
			batch.Queue(`INSERT INTO context_blocks (category, title, content, scope, type_name)
				VALUES ('crowd', $1, 'x', 'cost-s0', 'knowledge')`, tag+"-src")
			batch.Queue(`INSERT INTO context_dream_links (source_block_id, target_block_id, relationship, confidence, raw_confidence, scope, pinned)
				SELECT s.id, c.id, 'supersedes', 1, 1, 'cost-s0', true
				  FROM context_blocks s, context_blocks c
				 WHERE s.title = $1 || '-src' AND c.title LIKE $1 || '-c%'`, tag)
			batch.Queue(`UPDATE context_blocks SET superseded_by = (SELECT id FROM context_blocks WHERE title = $1 || '-src'),
				lifecycle_state = 'snapshot' WHERE title LIKE $1 || '-c%'`, tag)
			if err := pool.SendBatch(ctx, batch).Close(); err != nil {
				t.Fatalf("crowd %s: %v", tag, err)
			}
			var n string
			if err := pool.QueryRow(ctx, `SELECT id::text FROM context_blocks WHERE title = $1`, tag+"-n").Scan(&n); err != nil {
				t.Fatal(err)
			}
			probes = append(probes, n)
		}
		for _, v := range []int{188, 201} {
			body(v)
			var all []sample
			for r := 0; r < 4; r++ {
				all = append(all, measure(probes, indexCheck)...)
			}
			summary(fmt.Sprintf("crowd %4d, body %d", k, v), all)
			var wantV int
			for i, sm := range all[:len(probes)] {
				var title string
				if parts := strings.Fields(sm.match); len(parts) == 2 {
					if err := pool.QueryRow(ctx, `SELECT title FROM context_blocks WHERE id = $1::uuid`, parts[1]).Scan(&title); err != nil {
						t.Fatal(err)
					}
				}
				if strings.HasSuffix(title, "-v") {
					wantV++
					continue
				}
				if v != 201 {
					continue
				}
				// What the index route answered instead, and what the exact
				// statement answers for the same probe.
				tx, err := pool.Begin(ctx)
				if err != nil {
					t.Fatal(err)
				}
				r, err := guard.CheckBlockForTest(ctx, tx, probes[i], dup, rev, cand, false, true)
				_ = tx.Rollback(ctx)
				if err != nil {
					t.Fatal(err)
				}
				var et string
				if r.MatchedID != nil {
					if err := pool.QueryRow(ctx, `SELECT title FROM context_blocks WHERE id = $1::uuid`, *r.MatchedID).Scan(&et); err != nil {
						t.Fatal(err)
					}
				}
				t.Logf("crowd %d, probe %d: the index route answered %q (%q), the exact statement %s %q (%.4f)",
					k, i, sm.match, title, r.Decision, et, r.Similarity)
			}
			t.Logf("crowd %4d, body %d: %d of %d probes matched their live duplicate V", k, v, wantV, len(probes))
			// A probe the index route answers otherwise is logged above with
			// the exact statement's answer: HNSW recall, not a gate here.
		}
	}

	// The plans, for the record: the exact statement after, and the
	// function's candidate query after, both with the link probe.
	explain := func(name, q string, args ...any) {
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(ctx) //nolint:errcheck
		for _, s := range []string{`SELECT set_config('hnsw.ef_search', '800', true), set_config('jit', 'off', true)`, `SET LOCAL enable_bitmapscan = off`} {
			if _, err := tx.Exec(ctx, s); err != nil {
				t.Fatal(err)
			}
		}
		rows, err := tx.Query(ctx, "EXPLAIN (ANALYZE, BUFFERS, COSTS OFF) "+q, args...)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		defer rows.Close()
		var b strings.Builder
		for rows.Next() {
			var line string
			if err := rows.Scan(&line); err != nil {
				t.Fatal(err)
			}
			b.WriteString(line + "\n")
		}
		t.Logf("%s:\n%s", name, b.String())
	}
	explain("exact statement, circle 400, bitmap scans off", `SELECT * FROM `+exactNew+` g`, smallProbes[0], dup, rev, cand, false)
}
