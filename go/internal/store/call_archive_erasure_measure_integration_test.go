//go:build integration

package store_test

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

// TestErasureOrderCost measures what the orders add to a deletion beside a
// catalog of 365 files with 100 000 of a million block ids each (the size of a
// year at the target scale, issue #698): one purge batch of 2 000 blocks, its
// dry run, the naming of the files by scope with 1 000 scopes per file, the
// report, and what the entry of one more file costs. By hand:
//
//	CTX_M216_COST=1 go test -tags=integration ./internal/store/ -run TestErasureOrderCost -count=1 -v -timeout 40m
func TestErasureOrderCost(t *testing.T) {
	if os.Getenv("CTX_M216_COST") == "" {
		t.Skip("a measurement by hand: set CTX_M216_COST=1")
	}
	ctx := context.Background()
	f := newErasureFixture(t)
	exec := func(what, sql string, args ...any) {
		t.Helper()
		start := time.Now()
		if _, err := f.pool.Exec(ctx, sql, args...); err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		t.Logf("%-58s %s", what, time.Since(start).Round(time.Millisecond))
	}
	blocks := func(scope string, n int) {
		t.Helper()
		if _, err := f.pool.Exec(ctx, `INSERT INTO context_blocks (category, title, content, scope) SELECT 'learnings', $1 || g, 'c', $1 FROM generate_series(1, $2) g`, scope, n); err != nil {
			t.Fatal(err)
		}
	}
	purge := func(what string) {
		t.Helper()
		q := store.PurgeQuery{Scope: f.other, AllTenants: true, Filter: store.PurgeFilter{Category: "learnings"}}
		start := time.Now()
		dry, err := store.PurgeScope(ctx, f.pool, q)
		if err != nil {
			t.Fatal(err)
		}
		dryTook := time.Since(start)
		q.ConfirmBlocks = &dry.Counted.Blocks
		start = time.Now()
		res, err := store.PurgeScope(ctx, f.pool, q)
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("%-58s dry run %s, run %s: %d blocks, %d files", what, dryTook.Round(100*time.Microsecond), time.Since(start).Round(100*time.Microsecond), res.Deleted.Blocks, res.ColdArchives.Matched)
	}
	blocks(f.other, 2000)
	purge("warm up")
	blocks(f.other, 2000)
	purge("a purge of 2000 blocks without a file")

	blocks(f.other, 2000)
	exec("a million block ids, the 2000 among them", `CREATE TABLE er_ids AS SELECT row_number() OVER () AS n, id FROM
	   (SELECT id FROM context_blocks WHERE scope = $1 UNION ALL SELECT gen_random_uuid() FROM generate_series(1, 998000)) x`, f.other)
	exec("drop the index for the fill", `DROP INDEX idx_call_archive_cold_block_ids`)
	scopes := make([]string, 1000)
	for i := range scopes {
		scopes[i] = fmt.Sprintf(`"er-many-%d":{"%s":%d}`, i, f.tenant, i+1)
	}
	first := testdb.PutColdFile(t, f.pool, testdb.ColdFile{Day: erasureDay.AddDate(-2, 0, 0), State: "cold"})
	exec("365 rows", `INSERT INTO context_call_archive_cold
	  SELECT (jsonb_populate_record(c, jsonb_build_object('id', uuidv7(), 'range_start', c.range_start + make_interval(days => d), 'range_end', c.range_end + make_interval(days => d),
	           'first_row', c.first_row + make_interval(days => d), 'last_row', c.last_row + make_interval(days => d), 'rows', 100000,
	           'scopes', $2::jsonb, 'tenants', jsonb_build_object($3::text, 100000)))).*
	    FROM context_call_archive_cold c, generate_series(1, 365) d WHERE c.id = $1::uuid`, first, "{"+strings.Join(scopes, ",")+"}", f.tenant)
	exec("100 000 ids for each of them", `UPDATE context_call_archive_cold c
	    SET block_ids = (SELECT array_agg(i.id ORDER BY i.id) FROM er_ids i WHERE hashint8(i.n * 100000 + extract(epoch FROM c.range_start)::bigint / 86400) % 10 = 0)
	  WHERE rows = 100000`)
	exec("vacuum", `VACUUM FULL context_call_archive_cold`)
	exec("the index", `CREATE INDEX idx_call_archive_cold_block_ids ON context_call_archive_cold USING gin (block_ids) WITH (fastupdate = off)`)
	exec("analyze", `ANALYZE context_call_archive_cold`)
	var size string
	if err := f.pool.QueryRow(ctx, `SELECT format('ids per file %s to %s, table %s, index %s', min(cardinality(block_ids)), max(cardinality(block_ids)),
	   pg_size_pretty(pg_table_size('context_call_archive_cold')), pg_size_pretty(pg_relation_size('idx_call_archive_cold_block_ids'))) FROM context_call_archive_cold WHERE rows = 100000`).Scan(&size); err != nil {
		t.Fatal(err)
	}
	t.Log(size)
	exec("one more file of 100 000 ids, as its publication pays it", `INSERT INTO context_call_archive_cold
	  SELECT (jsonb_populate_record(c, jsonb_build_object('id', uuidv7(), 'part', 2))).* FROM context_call_archive_cold c WHERE rows = 100000 ORDER BY range_start LIMIT 1`)

	// The files of n blocks, by the function, by a scan of the catalog, and by
	// the index asked for all of them at once.
	exec("the forms to compare", `CREATE FUNCTION er_at_once(p uuid[]) RETURNS SETOF uuid LANGUAGE sql STABLE SET enable_seqscan = off AS
	    'SELECT c.id FROM context_call_archive_cold c WHERE c.block_ids && p';
	  CREATE FUNCTION er_scan(p uuid[]) RETURNS SETOF uuid LANGUAGE sql STABLE SET enable_bitmapscan = off AS
	    'SELECT c.id FROM context_call_archive_cold c WHERE c.block_ids && p'`)
	for _, n := range []int{1, 100, 2000, 5000, 10000, 20000, 50000} {
		var ids []string
		if err := f.pool.QueryRow(ctx, `SELECT array_agg(id::text) FROM (SELECT id FROM er_ids ORDER BY n LIMIT $1) x`, n).Scan(&ids); err != nil {
			t.Fatal(err)
		}
		line := ""
		for _, fn := range []string{"ctx_call_archive_files_of", "er_at_once", "er_scan"} {
			best, files := time.Hour, 0
			for range 3 {
				start := time.Now()
				if err := f.pool.QueryRow(ctx, `SELECT count(*)::int FROM `+fn+`($1::text[]::uuid[])`, ids).Scan(&files); err != nil {
					t.Fatal(err)
				}
				best = min(best, time.Since(start))
			}
			line += fmt.Sprintf("  %s %s (%d)", fn, best.Round(100*time.Microsecond), files)
		}
		t.Logf("the files of %-7d blocks, best of 3 %s", n, line)
	}
	for _, fn := range []string{"ctx_call_archive_files_of", "er_at_once", "er_scan"} {
		exec("20 blocks no file has, "+fn, `SELECT count(*) FROM `+fn+`(ARRAY(SELECT gen_random_uuid() FROM generate_series(1, 20)))`)
	}
	exec("2000 blocks no file has, the function", `SELECT count(*) FROM ctx_call_archive_files_of(ARRAY(SELECT gen_random_uuid() FROM generate_series(1, 2000)))`)
	purge("a purge of 2000 blocks beside 366 files")
	blocks(f.other, 10000)
	purge("a purge of 10000 new blocks beside them")

	start := time.Now()
	res, err := store.ClearCallArchive(ctx, f.pool, store.ArchiveClear{Scopes: []string{"er-many-7"}})
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("%-58s %s: %d files", "a clear of a scope without a row in the table", time.Since(start).Round(100*time.Microsecond), res.ColdArchives.Matched)
	if _, err := f.pool.Exec(ctx, `INSERT INTO context_call_archive (created_at, pipeline, scopes) SELECT now() - make_interval(secs => g), 'er', '{er-many-8}' FROM generate_series(1, 20000) g`); err != nil {
		t.Fatal(err)
	}
	for _, scope := range []string{"er-many-8", "er-nobody"} {
		if _, err := f.pool.Exec(ctx, `INSERT INTO context_call_archive (created_at, pipeline, scopes) SELECT now() - make_interval(secs => g), 'er', ARRAY[$1::text] FROM generate_series(1, 20000) g`, scope); err != nil {
			t.Fatal(err)
		}
		start = time.Now()
		if res, err = store.ClearCallArchive(ctx, f.pool, store.ArchiveClear{Scopes: []string{scope}}); err != nil {
			t.Fatal(err)
		}
		t.Logf("%-58s %s: %d rows, %d files", "a clear of "+scope, time.Since(start).Round(100*time.Microsecond), res.Rows, res.ColdArchives.Matched)
	}
	if _, err := store.AssignTenantScope(ctx, f.pool, f.tenant, "er-many-9", nil); err != nil {
		t.Fatal(err)
	}
	start = time.Now()
	if res, err = store.ClearCallArchive(ctx, f.pool, store.ArchiveClear{TenantID: f.tenant, Scopes: []string{"er-many-9"}}); err != nil {
		t.Fatal(err)
	}
	t.Logf("%-58s %s: %d files", "the same for its owner", time.Since(start).Round(100*time.Microsecond), res.ColdArchives.Matched)
	var id string
	if err := f.pool.QueryRow(ctx, `SELECT id::text FROM er_ids WHERE n = 5000`).Scan(&id); err != nil {
		t.Fatal(err)
	}
	for what, q := range map[string]store.ArchiveQuestion{"a block": {BlockIDs: []string{id}}, "a scope": {Scopes: []string{"er-many-7"}}, "a tenant": {TenantIDs: []string{f.tenant}},
		"an API key": {APIKeyIDs: []string{id}}} {
		start = time.Now()
		r, err := store.ReportCallArchive(ctx, f.pool, q)
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("%-58s %s: %d files, %d wait", "the report for "+what, time.Since(start).Round(100*time.Microsecond), len(r.Files), r.Erasure)
	}
}
