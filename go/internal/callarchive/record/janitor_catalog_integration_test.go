//go:build integration

package record_test

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/GottZ/ctx/internal/callarchive/record"
	"github.com/GottZ/ctx/internal/testdb"
)

// TestJanitorDropsAPackedDay (#698): the janitor drops a day for its age or its
// size whether or not a file holds it. It does so as the catalog of the files
// has to see it: under the erase lock, so that no deletion runs beside it, and
// with the day entered as cold in the same transaction, since its rows are in the
// file alone from then on. Behind a deletion that runs for long it steps aside,
// and the next run drops the day.
func TestJanitorDropsAPackedDay(t *testing.T) {
	f := newFixture(t, record.Options{})
	ctx := context.Background()
	day := func(ago int) time.Time {
		return time.Now().UTC().Truncate(24*time.Hour).AddDate(0, 0, -ago)
	}
	for ago, n := range map[int]int{60: 2, 40: 1, 3: 1} {
		for range n {
			if _, err := f.pool.Exec(ctx, `INSERT INTO context_call_archive (created_at, pipeline, scopes, stored_bytes) VALUES ($1, 'jd', '{jd}', 10)`, day(ago).Add(time.Hour)); err != nil {
				t.Fatal(err)
			}
		}
	}
	old := testdb.PutColdFile(t, f.pool, testdb.ColdFile{Day: day(60), Rows: 1})
	young := testdb.PutColdFile(t, f.pool, testdb.ColdFile{Day: day(3), Rows: 1})
	// The old day has a row that came after its file was read; the day of 40
	// days ago is being packed.
	late := testdb.PutColdFile(t, f.pool, testdb.ColdFile{Day: day(60), Part: 2, State: "packing", Rows: 1})
	running := testdb.PutColdFile(t, f.pool, testdb.ColdFile{Day: day(40), State: "packing"})
	if _, err := f.pool.Exec(ctx, `UPDATE context_call_archive_cold SET attempt = gen_random_uuid() WHERE id = $1::uuid`, running); err != nil {
		t.Fatal(err)
	}
	states := func() (out []string) {
		t.Helper()
		rows, err := f.pool.Query(ctx, `SELECT CASE id::text WHEN $1 THEN 'old' WHEN $2 THEN 'young' WHEN $3 THEN 'late' ELSE 'running' END || ' ' || state || CASE WHEN cold_at IS NULL THEN '' ELSE ' cold_at' END
		  FROM context_call_archive_cold ORDER BY 1`, old, young, late)
		if err != nil {
			t.Fatal(err)
		}
		if out, err = pgx.CollectRows(rows, pgx.RowTo[string]); err != nil {
			t.Fatal(err)
		}
		return out
	}
	before := []string{"late packing", "old packed", "running packing", "young packed"}
	f.setPolicy(func(p *record.Policy) { p.RetentionDays = 30 })

	deletion, err := f.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = deletion.Rollback(ctx) }()
	if _, err := deletion.Exec(ctx, `SELECT pg_advisory_xact_lock_shared(hashtext('ctx:archive-erase'), 0)`); err != nil {
		t.Fatal(err)
	}
	began := time.Now()
	if err := f.rec.Janitor(ctx); err != nil {
		t.Errorf("behind a deletion: %v", err)
	}
	if n, waited := f.rows(t, `true`), time.Since(began); n != 4 || waited > 2*record.LockWait || !slices.Equal(states(), before) {
		t.Errorf("behind a deletion: %d rows after %s, catalog %q; want all 4 and the catalog as it was", n, waited, states())
	}
	if err := deletion.Rollback(ctx); err != nil {
		t.Fatal(err)
	}

	if err := f.rec.Janitor(ctx); err != nil {
		t.Fatal(err)
	}
	if n, s := f.rows(t, `true`), f.rec.Stats(); n != 1 || s.ChunksDropped != 2 {
		t.Errorf("%d rows, %d chunks dropped, want the young day's row and 2", n, s.ChunksDropped)
	}
	if got, want := states(), []string{"old cold cold_at", "running packing", "young packed"}; !slices.Equal(got, want) {
		t.Errorf("catalog %q, want %q", strings.Join(got, ", "), want)
	}
}
