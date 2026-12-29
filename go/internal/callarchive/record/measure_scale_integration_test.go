//go:build integration

package record_test

import (
	"context"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/GottZ/ctx/internal/callarchive/record"
	"github.com/GottZ/ctx/internal/pgxdb"
	"github.com/GottZ/ctx/internal/store"
)

// measureN is CTX_ARCHIVE_MEASURE as a count of at least least; the test is
// skipped without it.
func measureN(t *testing.T, least int) int {
	t.Helper()
	s := os.Getenv("CTX_ARCHIVE_MEASURE")
	if s == "" {
		t.Skip("CTX_ARCHIVE_MEASURE not set")
	}
	n, err := strconv.Atoi(s)
	if err != nil || n < least {
		t.Fatalf("CTX_ARCHIVE_MEASURE=%q: want a count of at least %d", s, least)
	}
	return n
}

// purgePassBefore is the purge's pass over the archive as it was before it
// went on behind its last row (#698 point J): every batch began at the first
// row of the scope again.
const purgePassBefore = `DELETE FROM context_call_archive WHERE (id, created_at) IN (
 SELECT a.id, a.created_at FROM context_call_archive a
  WHERE a.scopes @> ARRAY[$1::text]
    AND CASE WHEN a.block_ids IS NULL THEN $4::bool AND a.created_at <= $2
             ELSE EXISTS (SELECT 1 FROM unnest(a.block_ids) AS x(id)
                           WHERE NOT EXISTS (SELECT 1 FROM context_blocks b WHERE b.id = x.id)) END
  LIMIT $3)`

// TestMeasurePurgeArchivePass measures an unfiltered purge's pass over the
// archive (#698 point J): a caller's home scope with n rows over 30 daily
// chunks, half of them without block ids (the pass deletes them) and half
// showing ten blocks of another scope (it checks and keeps them), beside n/10
// rows of another tenant. Before is the statement up to #698, run to its end
// and rolled back; after is the production path (store.PurgeScope).
//
//	CTX_ARCHIVE_MEASURE=1000000 go test -tags=integration ./internal/callarchive/record/ -run TestMeasurePurgeArchivePass -count=1 -timeout 60m -v
func TestMeasurePurgeArchivePass(t *testing.T) {
	n := measureN(t, 3000)
	f, _, _ := border(t, record.Options{})
	ctx := context.Background()
	if _, err := f.pool.Exec(ctx, `INSERT INTO context_blocks (category, title, content, scope)
	  SELECT 'learnings', 'shown ' || g, 'content', 'bd-a2' FROM generate_series(1, 100) g`); err != nil {
		t.Fatal(err)
	}
	fill := func(scope string, rows int) {
		if _, err := f.pool.Exec(ctx, `WITH b AS (SELECT array_agg(id) AS ids FROM context_blocks WHERE scope = 'bd-a2')
		  INSERT INTO context_call_archive (created_at, call_id, pipeline, scopes, block_ids, request_z, stored_bytes)
		  SELECT now() - make_interval(secs => 60 + (g::float8 / $2) * 29 * 86400), uuidv7(), 'query-synthesize', ARRAY[$1::text],
		         CASE WHEN g % 2 = 0 THEN b.ids[1 + g % 90 : 10 + g % 90] END, decode(repeat(md5(g::text), 24), 'hex'), 500
		    FROM generate_series(1, $2::int) g, b`, scope, rows); err != nil {
			t.Fatal(err)
		}
	}
	fill("bd-a1", n)
	fill("bd-b1", n/10)
	if _, err := f.pool.Exec(ctx, `ANALYZE context_call_archive`); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	before, batches := int64(n/2), 0
	if n > 200_000 {
		t.Log("before: not run above 200 000 rows, its time grows with their square")
	} else if err := pgxdb.Write(ctx, f.pool, pgxdb.At("measure"), func(tx pgx.Tx) error {
		for before = 0; ; {
			tag, err := tx.Exec(ctx, purgePassBefore, "bd-a1", time.Now(), 2000, true)
			if err != nil {
				return err
			}
			batches++
			if before += tag.RowsAffected(); tag.RowsAffected() == 0 {
				return pgx.ErrTxClosed // rolled back: the second run deletes the same rows
			}
		}
	}); err == nil {
		t.Fatal("the first run was not rolled back")
	} else {
		t.Logf("before: %d rows deleted in %d batches, %s", before, batches, time.Since(start).Round(time.Millisecond))
	}
	if _, err := f.pool.Exec(ctx, `VACUUM ANALYZE context_call_archive`); err != nil {
		t.Fatal(err)
	}
	start = time.Now()
	dry, err := store.PurgeScope(ctx, f.pool, store.PurgeQuery{Scope: "bd-a1", AllTenants: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("dry run: %d rows counted, %s", dry.Counted.CallArchive, time.Since(start).Round(time.Millisecond))
	start = time.Now()
	res, err := store.PurgeScope(ctx, f.pool, store.PurgeQuery{Scope: "bd-a1", AllTenants: true, ConfirmBlocks: &dry.Counted.Blocks})
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("after: %d rows deleted, %s for the whole run, its count included", res.Deleted.CallArchive, time.Since(start).Round(time.Millisecond))
	if kept, other := f.rows(t, `scopes = ARRAY['bd-a1']`), f.rows(t, `scopes = ARRAY['bd-b1']`); res.Deleted.CallArchive != before || kept != n-int(before) || other != n/10 {
		t.Errorf("deleted %d (before %d), %d of the scope left, %d of B; want %d and %d", res.Deleted.CallArchive, before, kept, other, n-int(before), n/10)
	}
}

// TestMeasureRowsOfManyBlocks measures what the block ids of a row cost
// (#741 point 1): a web chat row names every block its session ever showed.
// Per number of blocks, 100 rows through the writer: the time of one insert,
// the WAL and the growth of the block id index per row, right after a
// checkpoint (full page images of the blocks' pages) and after that.
//
//	CTX_ARCHIVE_MEASURE=3000 go test -tags=integration ./internal/callarchive/record/ -run TestMeasureRowsOfManyBlocks -count=1 -v
func TestMeasureRowsOfManyBlocks(t *testing.T) {
	most := measureN(t, 10)
	f, _, _ := border(t, record.Options{Slots: 1, InsertTimeout: time.Minute})
	ctx := context.Background()
	if _, err := f.pool.Exec(ctx, `INSERT INTO context_blocks (category, title, content, scope)
	  SELECT 'learnings', 'shown ' || g, repeat('content ', 120), 'bd-a1' FROM generate_series(1, $1) g`, max(most, 20_000)); err != nil {
		t.Fatal(err)
	}
	rows, err := f.pool.Query(ctx, `SELECT id::text FROM context_blocks WHERE scope = 'bd-a1' ORDER BY md5(id::text) LIMIT $1`, most)
	if err != nil {
		t.Fatal(err)
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatal(err)
	}
	scalar := func(sql string) int64 {
		var n int64
		if err := f.pool.QueryRow(ctx, sql).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	wal := func() int64 { return scalar(`SELECT pg_wal_lsn_diff(pg_current_wal_lsn(), '0/0')::bigint`) }
	index := func() int64 {
		return scalar(`SELECT coalesce(sum(pg_relation_size(i.indexrelid)), 0)::bigint FROM timescaledb_information.chunks c
		  JOIN pg_index i ON i.indrelid = format('%I.%I', c.chunk_schema, c.chunk_name)::regclass
		  JOIN pg_class k ON k.oid = i.indexrelid AND k.relname LIKE '%block_ids%' WHERE c.hypertable_name = 'context_call_archive'`)
	}
	insert := func(blocks, rows int) time.Duration {
		start := time.Now()
		for range rows {
			f.callShowing(t, "guard-verdict", ids[:blocks], "bd-a1")
			f.settle(t)
		}
		return time.Since(start) / time.Duration(rows)
	}
	insert(1, 20)
	for blocks := 10; ; blocks = min(blocks*10, most) {
		if _, err := f.pool.Exec(ctx, `CHECKPOINT`); err != nil {
			t.Fatal(err)
		}
		w0 := wal()
		insert(blocks, 1)
		w1, i0 := wal(), index()
		per := insert(blocks, 100)
		stored := scalar(`SELECT stored_bytes::bigint FROM context_call_archive ORDER BY created_at DESC LIMIT 1`)
		t.Logf("%5d blocks: %s a call with its row, WAL %d kB for the first row after a checkpoint and %d kB a row after it, block id index +%d kB a row, stored_bytes %d (%d of them ids)",
			blocks, per.Round(10*time.Microsecond), (w1-w0)/1000, (wal()-w1)/100/1000, (index()-i0)/100/1000, stored, 16*blocks)
		if blocks == most {
			break
		}
	}
}
