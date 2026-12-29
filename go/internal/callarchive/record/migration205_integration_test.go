//go:build integration

package record_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/pgxdb"
	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

// Migration 205 (issue #697): four columns on the archive's hypertable. The
// file applies to an archive with filled chunks and beside the writers of
// other tables without waiting; beside an open insert into the archive it
// waits for its commit, and the inserts behind it wait for it; past its
// lock_timeout it gives up with nothing applied. A writer of 204 (v5.101.0)
// still inserts on the migrated schema. The way back of its header leaves
// the catalog of 204.
//
//	go test -tags=integration ./internal/callarchive/record/ -run TestMigration205 -count=1 -v

const m205 = 205

// insert204SQL is the insert of the writer of 204 as v5.101.0 ships it
// (git show 88eb7c80:go/internal/callarchive/record/writer.go, insertSQL):
// it names its columns, so the four new ones stay NULL.
const insert204SQL = `INSERT INTO context_call_archive
 (call_id, group_id, attempt, retry, pipeline, prompt_id, prompt_version, prompt_variant,
  wire, path, backend_name, model, scopes, block_ids, sensitivity,
  request_key, request_z, request_bytes, status, response_z, response_bytes, response_complete,
  headers, error_class, duration_ms, decode, inputs_z, nonces, ctx_version, stored_bytes, created_at)
 VALUES ($1::uuid, $2::uuid, $3, $4, $5, $6, $7, $8,
  $9, $10, $11, $12, $13, $31::uuid[], $14,
  $15, $16, $17, $18, $19, $20, $21,
  $22, $23, $24, $25, $26, $27, $28, $29, $30)`

func insert204(ctx context.Context, q interface {
	Exec(context.Context, string, ...any) (pgconn.CommandTag, error)
}, created time.Time) error {
	headers := map[string][]string{"Content-Type": {"application/json"}}
	_, err := q.Exec(ctx, insert204SQL,
		nil, nil, int16(0), false, "guard-verdict", nil, nil, nil,
		"openai-chat", "/v1/chat/completions", "row", "m", []string{"private"}, "internal",
		nil, []byte{0x28, 0xb5}, int32(2), int16(200), nil, int32(0), true,
		headers, nil, int32(1), nil, nil, nil, "v5.101.0", int32(2), created, nil)
	return err
}

// fillArchive puts rows days chunks of the archive, rows per chunk, in the
// form of 204's rows (a compressed request inline).
func fillArchive(t *testing.T, ctx context.Context, pool *pgxpool.Pool, days, rows int) {
	t.Helper()
	if _, err := pool.Exec(ctx, `INSERT INTO context_call_archive (pipeline, scopes, created_at, request_z, headers, stored_bytes)
	  SELECT 'guard-verdict', ARRAY['private'], now() - make_interval(days => d) - make_interval(secs => r),
	         decode(repeat('ab', 700), 'hex'), '{"Content-Type":["application/json"]}'::jsonb, 700
	  FROM generate_series(1, $1) AS d, generate_series(1, $2) AS r`, days, rows); err != nil {
		t.Fatal(err)
	}
}

func chunks(t *testing.T, ctx context.Context, pool *pgxpool.Pool) int {
	t.Helper()
	var n int
	if err := pool.QueryRow(ctx, `SELECT count(*)::int FROM timescaledb_information.chunks
	  WHERE hypertable_schema = current_schema() AND hypertable_name = 'context_call_archive'`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func columns205(t *testing.T, ctx context.Context, pool *pgxpool.Pool) int {
	t.Helper()
	var n int
	if err := pool.QueryRow(ctx, `SELECT count(*)::int FROM information_schema.columns WHERE table_schema = current_schema()
	  AND table_name = 'context_call_archive' AND column_name IN ('request_headers', 'header_level', 'credential_headers', 'headers_withheld')`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// TestMigration205WayBack: 205 on an archive of 30 filled daily chunks,
// beside an open block insert and an open new context_llm_log chunk (no
// wait); the writer of 204 inserts on the migrated schema; the way back of
// the header leaves the catalog of 204, and 205 applies again.
func TestMigration205WayBack(t *testing.T) {
	ctx := context.Background()
	pool := testdb.SetupTestDBUpTo(t, m205-1)
	fillArchive(t, ctx, pool, 30, 2000)
	at204 := m204Catalog(t, ctx, pool)

	holdBlock, err := pool.Begin(ctx) //nolint:forbidigo // test: a transaction held open on purpose
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = holdBlock.Rollback(ctx) }()
	if _, err := holdBlock.Exec(ctx, `INSERT INTO context_blocks (category, title, content, scope) VALUES ('learnings', 'm205', 'held', 'private')`); err != nil {
		t.Fatal(err)
	}
	holdLog, err := pool.Begin(ctx) //nolint:forbidigo // test: a transaction held open on purpose
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = holdLog.Rollback(ctx) }()
	if _, err := holdLog.Exec(ctx, `INSERT INTO context_llm_log (pipeline, model, host, created_at) VALUES ('m205', 'm', 'h', now() + interval '400 days')`); err != nil {
		t.Fatal(err)
	}
	n := chunks(t, ctx, pool)
	start := time.Now()
	if err := store.RunMigrationsUpTo(ctx, pool, m205); err != nil {
		t.Fatalf("migrate to 205: %v", err)
	}
	took := time.Since(start)
	t.Logf("migration 205 applied in %s on %d chunks (60 000 rows), beside an open block insert and an open new llm_log chunk", took.Round(time.Microsecond), n)
	if took > 2*time.Second {
		t.Errorf("205 took %s — it waited for a writer of another table or rewrote the rows", took)
	}
	_ = holdBlock.Rollback(ctx)
	_ = holdLog.Rollback(ctx)
	if c := columns205(t, ctx, pool); c != 4 {
		t.Fatalf("%d of the 4 columns", c)
	}

	// The writer of 204 (v5.101.0) on the migrated schema; into a chunk
	// that exists, so the way back compares the same chunks.
	var newest time.Time
	if err := pool.QueryRow(ctx, `SELECT max(created_at) FROM context_call_archive`).Scan(&newest); err != nil {
		t.Fatal(err)
	}
	if err := insert204(ctx, pool, newest); err != nil {
		t.Fatalf("the writer of 204 cannot insert on 205: %v", err)
	}
	var nulls int
	if err := pool.QueryRow(ctx, `SELECT count(*)::int FROM context_call_archive WHERE ctx_version = 'v5.101.0'
	  AND request_headers IS NULL AND header_level IS NULL AND credential_headers IS NULL AND headers_withheld IS NULL`).Scan(&nulls); err != nil || nulls != 1 {
		t.Errorf("rows of the 204 writer with the new columns NULL: %d (err %v), want 1", nulls, err)
	}

	if err := pgxdb.Write(ctx, pool, pgxdb.At("m205 way back"), func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `ALTER TABLE context_call_archive DROP COLUMN request_headers,
		    DROP COLUMN header_level, DROP COLUMN credential_headers, DROP COLUMN headers_withheld`); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `DELETE FROM _migrations WHERE version = 205`)
		return err
	}); err != nil {
		t.Fatalf("way back: %v", err)
	}
	if back := m204Catalog(t, ctx, pool); back != at204 {
		t.Errorf("the way back does not leave the catalog of 204:\n%s", diffLines(at204, back))
	}
	if err := store.RunMigrationsUpTo(ctx, pool, m205); err != nil {
		t.Fatalf("migrate to 205 after the way back: %v", err)
	}
	if c := columns205(t, ctx, pool); c != 4 {
		t.Fatalf("after the way back and again: %d of the 4 columns", c)
	}
}

// TestMigration205BesideTheArchiveWriter: an insert into the archive that is
// still open holds the ALTER until it commits, and an insert that comes
// while the ALTER waits waits behind it. An open insert past the file's
// lock_timeout (3 s) ends the migration with nothing applied; the next run
// applies it.
func TestMigration205BesideTheArchiveWriter(t *testing.T) {
	ctx := context.Background()
	pool := testdb.SetupTestDBUpTo(t, m205-1)
	fillArchive(t, ctx, pool, 3, 100)

	// An insert held open past the lock_timeout: nothing applied.
	long, err := pool.Begin(ctx) //nolint:forbidigo // test: a transaction held open on purpose
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = long.Rollback(ctx) }() // every way out: the pool's close waits for its connection
	if err := insert204(ctx, long, time.Now()); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	err = store.RunMigrationsUpTo(ctx, pool, m205)
	waited := time.Since(start)
	var pgErr *pgconn.PgError
	if err == nil || !errors.As(err, &pgErr) || pgErr.Code != "55P03" {
		t.Fatalf("205 beside an insert held open: err %v after %s, want lock_timeout (55P03)", err, waited)
	}
	t.Logf("205 beside an insert held open: gave up after %s with %s", waited.Round(time.Millisecond), pgErr.Code)
	if c := columns205(t, ctx, pool); c != 0 {
		t.Errorf("the failed run left %d columns", c)
	}
	_ = long.Rollback(ctx)

	// An insert that is still open: the ALTER waits for it, and an insert
	// started while the ALTER waits waits behind it, until the first commits.
	// waiting is how many statements like like wait for a lock (a
	// migration's statement is its file, whose head names it).
	waiting := func(like string) int {
		var n int
		if err := pool.QueryRow(ctx, `SELECT count(*)::int FROM pg_stat_activity
		  WHERE datname = current_database() AND wait_event_type = 'Lock' AND query LIKE $1`, like).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	short, err := pool.Begin(ctx) //nolint:forbidigo // test: a transaction held open on purpose
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = short.Rollback(ctx) }()
	if err := insert204(ctx, short, time.Now()); err != nil {
		t.Fatal(err)
	}
	migrated := make(chan error, 1)
	go func() { migrated <- store.RunMigrationsUpTo(ctx, pool, m205) }()
	waitFor(t, 10*time.Second, "the ALTER waiting for the open insert", func() bool { return waiting(`%205_call_archive_request_headers.sql%`) == 1 })
	behind := make(chan error, 1)
	go func() { behind <- insert204(ctx, pool, time.Now()) }()
	waitFor(t, 2*time.Second, "the insert waiting behind the ALTER", func() bool { return waiting(`%INSERT INTO context_call_archive%`) == 1 })
	select {
	case err := <-migrated:
		t.Fatalf("205 ended beside the open insert: %v", err)
	case err := <-behind:
		t.Fatalf("the insert behind the ALTER ended before it: %v", err)
	default:
	}
	if err := short.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-migrated; err != nil {
		t.Fatalf("205 after the insert committed: %v", err)
	}
	if err := <-behind; err != nil {
		t.Errorf("the insert behind the ALTER: %v", err)
	}
	if c := columns205(t, ctx, pool); c != 4 {
		t.Errorf("%d of the 4 columns", c)
	}
}
