//go:build integration

package testdb

import (
	"context"
	"slices"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
)

// WantBlockDates fails when the date stores of the block id hold other dates
// than days ("2006-01-02", in any order): its content_times, which the linear
// temporal ranking reads, and its rows in context_temporal, which the cyclic
// ones read and which hold its creation time as well. rowDays, when given,
// are the days of the rows where they are not those of content_times (nil for
// a block whose rows are of its creation time alone).
func WantBlockDates(t *testing.T, pool *pgxpool.Pool, id, what string, days []string, rowDays ...[]string) {
	t.Helper()
	var times, rows []string
	var created bool
	if err := pool.QueryRow(context.Background(), `
		SELECT ARRAY(SELECT DISTINCT to_char(at AT TIME ZONE 'UTC', 'YYYY-MM-DD') FROM unnest(b.content_times) AS t(at) ORDER BY 1),
		       ARRAY(SELECT DISTINCT to_char(ct.source_time AT TIME ZONE 'UTC', 'YYYY-MM-DD') FROM context_temporal ct
		              WHERE ct.block_id = b.id AND ct.source_time <> b.created_at ORDER BY 1),
		       EXISTS (SELECT 1 FROM context_temporal ct WHERE ct.block_id = b.id AND ct.source_time = b.created_at)
		  FROM context_blocks b WHERE b.id = $1::uuid`, id).Scan(&times, &rows, &created); err != nil {
		t.Fatalf("%s: read the dates of block %s: %v", what, id, err)
	}
	want := slices.Sorted(slices.Values(days))
	wantRows := want
	if len(rowDays) > 0 {
		wantRows = slices.Sorted(slices.Values(rowDays[0]))
	}
	if !slices.Equal(times, want) || !slices.Equal(rows, wantRows) || !created {
		t.Errorf("%s: content_times %q, date rows %q, rows of the creation time %v; want %q, %q, true",
			what, times, rows, created, want, wantRows)
	}
}
