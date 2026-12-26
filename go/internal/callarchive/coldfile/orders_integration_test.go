//go:build integration

package coldfile

import (
	"context"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/testdb"
)

// TestAsStored: the start of a call is compared as the database would have it.
func TestAsStored(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	base := time.Date(2026, 12, 10, 0, 59, 59, 0, time.UTC)
	for _, ns := range []int{0, 1, 499, 500, 501, 1499, 1500, 1501, 2500, 3500, 123_456_499, 123_456_500, 123_457_500, 999_999_499, 999_999_500, 999_999_999} {
		at := base.Add(time.Duration(ns))
		var want time.Time
		if err := pool.QueryRow(context.Background(), `SELECT $1::text::timestamptz`, at.Format(time.RFC3339Nano)).Scan(&want); err != nil {
			t.Fatal(err)
		}
		if got := asStored(at); !got.Equal(want) {
			t.Errorf("%s: %s, the database has %s", at.Format(time.RFC3339Nano), got.Format(time.RFC3339Nano), want.UTC().Format(time.RFC3339Nano))
		}
	}
}
