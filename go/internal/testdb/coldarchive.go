//go:build integration

package testdb

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// ColdFile is a file of the call archive as its catalog row (migration 216)
// describes it. What is left out reads as "none of its rows": the zero value of
// a rows_without_… count says that the index is whole.
type ColdFile struct {
	// Day is the UTC day of the file's rows; Part 0 reads as 1.
	Day  time.Time
	Part int
	// State: packed when empty.
	State string
	// Scopes: rows per scope and owner ("" for a scope nobody owned). Rows
	// defaults to the highest of these numbers.
	Scopes  map[string]map[string]int64
	Rows    int64
	Keys    map[string]int64
	Callers map[string]int64 // consumers
	Blocks  []string
	// WithoutBlocks, WithoutLog, WithoutTenant, WithoutScope are the counts of
	// rows that do not say it.
	WithoutBlocks, WithoutLog, WithoutTenant, WithoutScope int64
}

// PutColdFile writes f into the catalog and returns its id. It is the row the
// packer writes (internal/callarchive/cold), by hand: for the states no release
// brings a file into yet, and for indexes no day of rows is worth making for.
func PutColdFile(t testing.TB, pool *pgxpool.Pool, f ColdFile) (id string) {
	t.Helper()
	day := f.Day.UTC().Truncate(24 * time.Hour)
	if f.State == "" {
		f.State = "packed"
	}
	tenants := map[string]int64{}
	for _, owners := range f.Scopes {
		var n int64
		for owner, rows := range owners {
			n += rows
			if owner != "" {
				tenants[owner] = max(tenants[owner], rows)
			}
		}
		f.Rows = max(f.Rows, n)
	}
	object := func(v any) []byte {
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		if string(b) == "null" {
			return []byte("{}")
		}
		return b
	}
	if f.Blocks == nil {
		f.Blocks = []string{}
	}
	if err := pool.QueryRow(context.Background(), `INSERT INTO context_call_archive_cold
	  (id, range_start, range_end, part, state, generation, packed_at, cold_at, format_version, ctx_version, migration,
	   file_sha256, file_bytes, plain_bytes, rows, first_row, last_row,
	   scopes, tenants, pipelines, sensitivities, api_keys, consumers, block_ids,
	   rows_without_scope, rows_without_tenant, rows_without_pipeline, rows_without_sensitivity,
	   rows_without_block_ids, rows_without_log, rows_without_caller)
	 SELECT uuidv7(), $1::timestamptz, $1::timestamptz + interval '1 day', $2::int, $3::text, CASE WHEN $3::text = 'packing' THEN 0 ELSE 1 END,
	        now(), CASE WHEN $3::text = 'cold' THEN now() END, 2, 'test', 216, sha256(convert_to($1::text || $2::text, 'UTF8')), 1000, 9000,
	        $4::bigint, $1::timestamptz + interval '1 hour', $1::timestamptz + interval '23 hours',
	        $5::jsonb, $6::jsonb, '{}', '{}', $7::jsonb, $8::jsonb, ARRAY(SELECT u FROM unnest($9::uuid[]) u ORDER BY u),
	        $10::bigint, $11::bigint, 0, 0, $12::bigint, $13::bigint, 0
	 RETURNING id::text`,
		day, max(f.Part, 1), f.State, f.Rows, object(f.Scopes), object(tenants), object(f.Keys), object(f.Callers), f.Blocks,
		f.WithoutScope, f.WithoutTenant, f.WithoutBlocks, f.WithoutLog).Scan(&id); err != nil {
		t.Fatalf("catalog row: %v", err)
	}
	return id
}

// HoldEraseLock is the first step of the transactions that publish a file and
// that take its day out of the table: the call archive's erase lock,
// exclusively. Every deletion takes it shared (store, call_archive_erasure.go).
const HoldEraseLock = `SELECT pg_advisory_xact_lock(hashtext('ctx:archive-erase'), 0)`

// EraseLockWaiters is how many sessions of this database wait for that lock.
func EraseLockWaiters(t testing.TB, pool *pgxpool.Pool) (n int) {
	t.Helper()
	if err := pool.QueryRow(context.Background(), `SELECT count(*)::int FROM pg_locks l
	  WHERE l.locktype = 'advisory' AND NOT l.granted AND l.objsubid = 2 AND l.classid = hashtext('ctx:archive-erase')::oid AND l.objid = 0
	    AND l.database = (SELECT oid FROM pg_database WHERE datname = current_database())`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}
