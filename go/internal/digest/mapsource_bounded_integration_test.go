//go:build integration

// Issue #525: the map's source reads the lines a map can show, not the blocks
// of the read window, and the map is the one the whole window gives.
//
//	go test -tags=integration ./internal/digest/ -run 'TestMapSource' -count=1 -v
package digest

import (
	"context"
	"encoding/json"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

// wholeWindowQuery is the source before migration 210: every block of the
// window, grouped by category.
const wholeWindowQuery = `SELECT id, title, category, scope
		FROM context_blocks
		WHERE scope = ANY($1::text[]) AND NOT is_archived
		  AND type_name = ANY($2::text[])
		ORDER BY category COLLATE "C"`

var boundedTypes = []string{"knowledge", "reference"}

// boundedSeed stores n blocks in the scope mb-a and n/3 in each of mb-b and a
// foreign scope, over six categories of very different sizes: equal titles in
// two scopes, titles whose order differs between bytes and languages, archived
// blocks and a type the digest leaves out.
func boundedSeed(t *testing.T, pool *pgxpool.Pool, n int) {
	t.Helper()
	ctx := context.Background()
	for _, s := range []struct {
		scope string
		n     int
	}{{"mb-a", n}, {"mb-b", n / 3}, {"mb-foreign", n / 3}} {
		if _, err := pool.Exec(ctx, `INSERT INTO context_blocks (category, title, content, scope, type_name, is_archived)
			SELECT CASE WHEN i % 10 < 6 THEN 'big' WHEN i % 10 < 8 THEN 'Mid' WHEN i % 100 < 95 THEN 'äther' WHEN i % 1000 < 998 THEN 'small' ELSE 'tiny-' || i % 2 END,
			       (ARRAY['Zeta', 'alpha', 'Äpfel', 'x', '🙂'])[i % 5 + 1] || ' ' || repeat('t', i % 37) || i, 'b', $1,
			       CASE WHEN i % 11 = 0 THEN 'session-digest' WHEN i % 3 = 0 THEN 'reference' ELSE 'knowledge' END, i % 13 = 0
			  FROM generate_series(1, $2) i`, s.scope, s.n); err != nil {
			t.Fatalf("seed %s: %v", s.scope, err)
		}
	}
	if _, err := pool.Exec(ctx, `VACUUM ANALYZE context_blocks`); err != nil {
		t.Fatal(err)
	}
}

func TestMapSourceGivesTheMapOfTheWholeWindow(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	boundedSeed(t, pool, 6000)
	for _, scopes := range [][]string{{"mb-a"}, {"mb-a", "mb-b"}, {"mb-b", "mb-a", "mb-b"}, {"mb-none"}} {
		for _, budget := range []int{60, 130, 200, 600, 2000, 9000, 60000, maxMapBytes, 4 << 20} {
			whole := newMapBuilder("mb-a", budget)
			rows, err := pool.Query(ctx, wholeWindowQuery, scopes, boundedTypes)
			if err != nil {
				t.Fatal(err)
			}
			window := 0
			for rows.Next() {
				var r mapRow
				if err := rows.Scan(&r.id, &r.title, &r.category, &r.scope); err != nil {
					t.Fatal(err)
				}
				window++
				whole.add(r)
			}
			if err := rows.Err(); err != nil {
				t.Fatal(err)
			}
			b := newMapBuilder("mb-a", budget)
			if err := scanMapRows(ctx, pool, scopes, boundedTypes, b); err != nil {
				t.Fatalf("scopes %v, budget %d: %v", scopes, budget, err)
			}
			if b.blocks != window {
				t.Errorf("scopes %v, budget %d: %d blocks counted, the window holds %d", scopes, budget, b.blocks, window)
			}
			if window == 0 {
				continue
			}
			want, got := whole.render("2026-12-22"), b.render("2026-12-22")
			if got != want {
				t.Errorf("scopes %v, budget %d: the map differs from the whole window's:\n%s\nwant\n%s", scopes, budget, firstLines(got.text), firstLines(want.text))
			}
		}
	}
}

func firstLines(s string) string {
	lines := strings.SplitN(s, "\n", 13)
	return strings.Join(lines[:min(len(lines), 12)], "\n")
}

// TestMapSourceDriftedCounters: a counter that says more than the scope holds
// costs the map a wrong number at most until the reconcile, and none at all
// where the source read the pair to its end.
func TestMapSourceDriftedCounters(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	boundedSeed(t, pool, 90)
	build := func() mapText {
		b := newMapBuilder("mb-a", maxMapBytes)
		if err := scanMapRows(ctx, pool, []string{"mb-a"}, boundedTypes, b); err != nil {
			t.Fatal(err)
		}
		return b.render("2026-12-22")
	}
	want := build()
	if _, err := pool.Exec(ctx, `INSERT INTO context_block_count_deltas (scope, category, type_name, is_archived, guard_status, n) VALUES ('mb-a', 'big', 'knowledge', false, NULL, 7)`); err != nil {
		t.Fatal(err)
	}
	if got := build(); got != want {
		t.Errorf("a counter seven too high changed the map of a scope read to its end:\n%s\nwant\n%s", firstLines(got.text), firstLines(want.text))
	}
	// Past what a map can list, too: the rows say that the pair ended before.
	if _, err := pool.Exec(ctx, `UPDATE context_block_count_deltas SET n = 1000000 WHERE n = 7`); err != nil {
		t.Fatal(err)
	}
	if got := build(); got.blocks != want.blocks || got.listed != want.listed {
		t.Errorf("a counter a million too high: %d blocks, %d listed; want %d and %d", got.blocks, got.listed, want.blocks, want.listed)
	}
}

// TestMapSourceOfShortestLines: titles of one letter make lines close to the
// shortest a map can hold, where the lines read per category decide: every
// budget of a sweep gives the map of the whole window.
func TestMapSourceOfShortestLines(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `INSERT INTO context_blocks (category, title, content, scope)
		SELECT c, chr(33 + i), 'b', 'mb-a' FROM unnest(ARRAY['a', 'b', 'c']) c, generate_series(0, 60) i WHERE c <> 'c' OR i < 3`); err != nil {
		t.Fatal(err)
	}
	var all []mapRow
	rows, err := pool.Query(ctx, wholeWindowQuery, []string{"mb-a"}, boundedTypes)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var r mapRow
		if err := rows.Scan(&r.id, &r.title, &r.category, &r.scope); err != nil {
			t.Fatal(err)
		}
		all = append(all, r)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	for budget := 60; budget < 2200; budget += 3 {
		whole, b := newMapBuilder("mb-a", budget), newMapBuilder("mb-a", budget)
		for _, r := range all {
			whole.add(r)
		}
		if err := scanMapRows(ctx, pool, []string{"mb-a"}, boundedTypes, b); err != nil {
			t.Fatal(err)
		}
		if got, want := b.render("d"), whole.render("d"); got != want {
			t.Fatalf("budget %d: the map differs from the whole window's:\n%s\nwant\n%s", budget, got.text, want.text)
		}
	}
}

// TestMapSourceCostIsTheMaps: the source query reads the pages of a map's
// lines. Ten times the blocks in the window cost it no more, on the custom and
// the generic plan and under both random_page_cost values.
func TestMapSourceCostIsTheMaps(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	const lines = 40
	ctx := context.Background()
	read := func(n int) map[string]int64 {
		pool := testdb.SetupTestDB(t)
		boundedSeed(t, pool, n)
		args := sourceArgs(t, pool, []string{"mb-a", "mb-b"}, boundedTypes, lines)
		got := map[string]int64{}
		for _, rpc := range testdb.RandomPageCosts {
			for _, mode := range []string{"force_custom_plan", "force_generic_plan"} {
				conn, err := testdb.WithRandomPageCost(t, pool, rpc).Acquire(ctx)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := conn.Exec(ctx, `SET plan_cache_mode = `+mode); err != nil {
					t.Fatal(err)
				}
				var raw []byte
				if err := conn.QueryRow(ctx, "EXPLAIN (ANALYZE, BUFFERS, FORMAT JSON) "+mapSourceQuery, args...).Scan(&raw); err != nil {
					t.Fatal(err)
				}
				conn.Release()
				var doc []struct {
					Plan struct {
						Hit  int64 `json:"Shared Hit Blocks"`
						Read int64 `json:"Shared Read Blocks"`
					} `json:"Plan"`
				}
				if err := json.Unmarshal(raw, &doc); err != nil {
					t.Fatal(err)
				}
				key := rpc + "/" + mode
				got[key] = doc[0].Plan.Hit + doc[0].Plan.Read
				if !strings.Contains(string(raw), `"uq_blocks_identity"`) || strings.Contains(string(raw), "Seq Scan") {
					t.Errorf("%d blocks, %s: the source does not read the identity's index alone:\n%s", n, key, raw)
				}
			}
		}
		return got
	}
	small, large := read(3000), read(30000)
	for key, s := range small {
		if l := large[key]; l > 2*s {
			t.Errorf("%s: %d buffers for 3 000 blocks, %d for 30 000: the source grows with the window", key, s, l)
		}
	}
	t.Logf("buffers small %v, large %v", small, large)
}

// TestMapSourceMeasure measures the source on a window of CTX_MAPSOURCE_ROWS
// blocks (skipped without it) against the whole window's: measurement only, for
// docs/operations.md "Migration 210".
func TestMapSourceMeasure(t *testing.T) {
	n, _ := strconv.Atoi(os.Getenv("CTX_MAPSOURCE_ROWS"))
	if n == 0 {
		t.Skip("CTX_MAPSOURCE_ROWS unset: measurement only")
	}
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `ALTER TABLE context_blocks DISABLE TRIGGER trg_block_fulltext`); err != nil {
		t.Fatal(err)
	}
	boundedSeed(t, pool, n)
	if _, err := store.FoldBlockCountDeltas(ctx, pool); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		start := time.Now()
		rows, err := pool.Query(ctx, wholeWindowQuery, []string{"mb-a", "mb-b"}, boundedTypes)
		if err != nil {
			t.Fatal(err)
		}
		whole := newMapBuilder("mb-a", maxMapBytes)
		for rows.Next() {
			var r mapRow
			if err := rows.Scan(&r.id, &r.title, &r.category, &r.scope); err != nil {
				t.Fatal(err)
			}
			whole.add(r)
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		before := time.Since(start)
		start = time.Now()
		b := newMapBuilder("mb-a", maxMapBytes)
		if err := scanMapRows(ctx, pool, []string{"mb-a", "mb-b"}, boundedTypes, b); err != nil {
			t.Fatal(err)
		}
		t.Logf("MEASURE window of %d blocks: whole window %s, bounded source %s", b.blocks, before.Round(time.Millisecond), time.Since(start).Round(time.Millisecond))
		if b.render("d") != whole.render("d") {
			t.Error("the maps differ")
		}
	}
}
