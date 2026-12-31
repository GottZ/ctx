//go:build integration

package testdb

import (
	"context"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
)

// HoldMaintenance keeps ANALYZE, VACUUM, REINDEX and CLUSTER, those of
// autovacuum included, off every table of pool's database until the returned
// func runs or the test ends: a connection of its own holds SHARE UPDATE
// EXCLUSIVE on them, which conflicts with the locks of these commands and lets
// rows be read and written. It waits for a command under way to end. The tables
// every database of the server shares are left out.
//
// A pin on what a statement costs needs it. Such a command invalidates what
// the other sessions have cached of the catalog, the catalog's own tables
// included, and a statement that runs next reads it again within its own
// execution, where EXPLAIN counts it: a hundred buffers and more that no plan
// is to blame for. New statistics also turn the plan between two statements
// the pin compares. Maintenance beside the statement is not part of the cost
// such a pin is about; a statement that reads more by itself reads it under
// the lock as well.
//
// What the sessions had cached before is not refreshed by it: run a statement
// once unmeasured under the lock first.
func HoldMaintenance(t *testing.T, pool *pgxpool.Pool) (release func()) {
	t.Helper()
	ctx := HangGuard(t)
	conn := OwnConn(t, pool)
	var tables []string
	if err := conn.QueryRow(ctx, `SELECT array_agg(oid::regclass::text ORDER BY oid) FROM pg_class
		WHERE relkind IN ('r', 'm') AND NOT relisshared AND relpersistence <> 't'`).Scan(&tables); err != nil {
		t.Fatalf("hold maintenance: %v", err)
	}
	for _, sql := range []string{`BEGIN`, `LOCK TABLE ` + strings.Join(tables, ", ") + ` IN SHARE UPDATE EXCLUSIVE MODE`} {
		if _, err := conn.Exec(ctx, sql); err != nil {
			t.Fatalf("hold maintenance: %v", err)
		}
	}
	return func() {
		t.Helper()
		if _, err := conn.Exec(context.Background(), `COMMIT`); err != nil {
			t.Fatalf("hold maintenance: %v", err)
		}
		_ = conn.Close(context.Background())
	}
}

// PrimaryKeyBuffers is what the rows ids of table cost by its primary key, one
// at a time: per row one descent of a tree over every row, the row's page and
// the versions of the row that no vacuum has removed. A reference for a
// statement that reads a few rows by an index of fewer rows, in the state the
// statement is measured in.
func PrimaryKeyBuffers(t *testing.T, pool *pgxpool.Pool, table string, ids ...string) (buffers int64) {
	t.Helper()
	if len(ids) == 0 {
		t.Fatalf("no row of %s to refer to", table)
	}
	for _, id := range ids {
		buffers += settled(t, pool, `SELECT * FROM `+table+` WHERE id = $1::uuid`, `"Index Name": "`+table+`_pkey"`, id)
	}
	return buffers
}

// IndexDefinitionBuffers is what reading the definition of the index costs: a
// statement that checks an index before it uses it reads that much of the
// catalog, and no table.
func IndexDefinitionBuffers(t *testing.T, pool *pgxpool.Pool, index string) int64 {
	t.Helper()
	return settled(t, pool, `SELECT pg_get_indexdef(indexrelid) FROM pg_index WHERE indexrelid = to_regclass($1)`,
		`"Index Name": "pg_index_indexrelid_index"`, index)
}

// settled is the buffers of the second of two executions of a reference, whose
// plan must contain by.
func settled(t *testing.T, pool *pgxpool.Pool, sql, by string, arg any) int64 {
	t.Helper()
	ExplainCustom(t, pool, sql, arg)
	pc := ExplainCustom(t, pool, sql, arg)
	if !strings.Contains(pc.Plan, by) {
		t.Fatalf("the reference is not read by %s:\n%s", by, pc.Plan)
	}
	return pc.Buffers
}
