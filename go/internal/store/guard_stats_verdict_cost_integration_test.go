//go:build integration

package store_test

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

// TestGuardStatsReadsNoArchivedRows (review A1 of #635, round 2): guard-stats
// counts the verdict's archives (verdict_archived) without reading the
// archived blocks — at 10 M blocks a scan of every archived row per call is
// seconds and gigabytes. The test counts the rows of context_blocks the call
// reads (pg_stat_user_tables, flushed by the calling backend itself) beside
// 3 000 archived duplicates, and checks the method on a statement that does
// read them. The archived rows are written in one statement: a cost fixture,
// not a guard path (the verdict's own archive is covered by the dream and
// handler suites).
func TestGuardStatsReadsNoArchivedRows(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	const archived = 3000
	if _, err := pool.Exec(ctx, `INSERT INTO context_blocks (category, title, content, scope, guard_status, is_archived, metadata)
		SELECT 'learnings', 'a' || g, 'Inhalt ' || g, 'private', 'archived_dup', true,
		       jsonb_build_object('guard_verdict', jsonb_build_object('verdict', 'same', 'action', 'archive'))
		  FROM generate_series(1, $1::int) g`, archived); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `ANALYZE context_blocks`); err != nil {
		t.Fatal(err)
	}
	cfg := pool.Config().Copy()
	cfg.MaxConns, cfg.MinConns = 1, 0
	one, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer one.Close()
	// reads is the number of context_blocks rows this backend has read so
	// far: the flush is forced for the backend's next idle moment, which
	// follows the first statement, and the second reads the flushed numbers.
	reads := func() int64 {
		t.Helper()
		if _, err := one.Exec(ctx, `SELECT pg_stat_force_next_flush()`); err != nil {
			t.Fatal(err)
		}
		var n int64
		if err := one.QueryRow(ctx, `SELECT COALESCE(seq_tup_read, 0) + COALESCE(idx_tup_fetch, 0)
			FROM pg_stat_user_tables WHERE relid = 'context_blocks'::regclass`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}

	r0 := reads()
	if _, err := one.Exec(ctx, `SELECT count(*) FROM context_blocks WHERE is_archived AND metadata ? 'guard_verdict'`); err != nil {
		t.Fatal(err)
	}
	r1 := reads()
	if r1-r0 < archived {
		t.Fatalf("the probe does not see a scan of the archived rows: %d rows read, want ≥ %d", r1-r0, archived)
	}
	st, err := store.GetGuardStats(ctx, one, []string{"private"})
	if err != nil {
		t.Fatal(err)
	}
	r2 := reads()
	if got := r2 - r1; got >= archived {
		t.Fatalf("guard-stats read %d rows of context_blocks beside %d archived ones (archived_dups %d, verdict_archived %d) — it reads them all",
			got, archived, st.ArchivedDups, st.VerdictArchived)
	}
}
