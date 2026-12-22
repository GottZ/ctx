//go:build integration

package events

import (
	"context"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/callarchive"
	"github.com/GottZ/ctx/internal/callarchive/record"
	"github.com/GottZ/ctx/internal/config"
	"github.com/GottZ/ctx/internal/embed"
	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

// TestMeasureArchiveMultiXacts measures what the archive writer's key-share
// lock costs beside a pick's lock on the same blocks (#751): PostgreSQL
// keeps two holders of one row's lock in a MultiXact. An embedding migration
// over n blocks runs through the production cycle, as many workers as
// ctxd's pool allows on three slot targets, alternately without and with
// recording (off, on, on, off); per run the MultiXacts and their members
// (pg_control_checkpoint), their share of the WAL (pg_walinspect) and the
// time. Skipped without CTX_ARCHIVE_MEASURE.
//
//	CTX_ARCHIVE_MEASURE=3000 go test -tags=integration ./internal/events/ -run TestMeasureArchiveMultiXacts -count=1 -v
func TestMeasureArchiveMultiXacts(t *testing.T) {
	nStr := os.Getenv("CTX_ARCHIVE_MEASURE")
	if nStr == "" {
		t.Skip("CTX_ARCHIVE_MEASURE not set")
	}
	n, err := strconv.Atoi(nStr)
	if err != nil || n < 1 {
		t.Fatalf("CTX_ARCHIVE_MEASURE=%q: want a number of blocks", nStr)
	}
	pool := ctxdSizedPool(t, testdb.SetupTestDB(t))
	ctx := context.Background()
	s := NewScheduler(pool, config.NewStore(&config.Config{}), backends.NewPool(nil, nil), StartupConfig{})
	s.embedVerifySync = true
	// pg_walinspect reads the segments of a whole run after its checkpoint.
	for _, q := range []string{`CREATE EXTENSION IF NOT EXISTS pg_walinspect`, `ALTER SYSTEM SET wal_keep_size = '16GB'`, `SELECT pg_reload_conf()`} {
		if _, err := pool.Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		for _, q := range []string{`ALTER SYSTEM RESET wal_keep_size`, `SELECT pg_reload_conf()`} {
			if _, err := pool.Exec(context.Background(), q); err != nil {
				t.Error(err)
			}
		}
	})
	rec := arcEVRecorder(t, pool, arcEVPolicy("embed-migrate", backends.SensCredentials, store.DefaultTenantID))

	type reading struct {
		multis, members int64
		lsn             string
	}
	read := func() (r reading) {
		t.Helper()
		if _, err := pool.Exec(ctx, `CHECKPOINT`); err != nil {
			t.Fatal(err)
		}
		if err := pool.QueryRow(ctx, `SELECT next_multixact_id::text::bigint, next_multi_offset::text::bigint, pg_current_wal_insert_lsn()::text
		  FROM pg_control_checkpoint()`).Scan(&r.multis, &r.members, &r.lsn); err != nil {
			t.Fatal(err)
		}
		return r
	}
	const slots = 17 // lists of up to 16 texts, one slot for interactive work
	bpool := backends.NewPool(nil, nil)
	var rows []backends.Backend
	bySlots := map[string]int{}
	for _, name := range []string{"embed-a", "embed-b", "embed-c"} {
		srv := newListEmbedServer(t, func([]string) (int, int, time.Duration) {
			return 0, embed.TargetDims, 20 * time.Millisecond
		})
		rows = append(rows, embedNextPoolRow(name, srv.srv.URL, 100))
		bySlots[srv.srv.URL] = slots
	}
	bpool.SeedSnapshotForTest(rows)
	router := backfillRouter(bpool, slotDispatcher(t, bySlots))

	for i, on := range []bool{false, true, true, false} {
		seedMigrationRow(t, pool, "running")
		seedMarkedBlocks(t, func(title, content string, age time.Duration) string {
			return seedMigratableBlock(t, pool, title, content, "internal", age)
		}, n, 2000)
		callarchive.SetEnabled(func() bool { return on })
		if on {
			record.Install(rec)
		} else {
			record.Install(nil)
		}
		was, before := rec.Stats(), read()
		start := time.Now()
		for done := int64(0); done < int64(n); {
			if err := s.runEmbedMigrationCycle(ctx, router, migCfg(n, 0)); err != nil {
				t.Fatal(err)
			}
			now := countNextEmbedded(t, pool)
			if now == done {
				t.Fatalf("a cycle migrated nothing: %d of %d blocks", now, n)
			}
			done = now
		}
		took := time.Since(start)
		aeSettle(t, pool, rec)
		settled := time.Since(start)
		after, is := read(), rec.Stats()
		var wal, multiRecords, multiWAL int64
		if err := pool.QueryRow(ctx, `SELECT coalesce(sum(combined_size), 0)::bigint,
		    coalesce(sum(count) FILTER (WHERE "resource_manager/record_type" = 'MultiXact'), 0)::bigint,
		    coalesce(sum(combined_size) FILTER (WHERE "resource_manager/record_type" = 'MultiXact'), 0)::bigint
		  FROM pg_get_wal_stats($1::pg_lsn, $2::pg_lsn)`, before.lsn, after.lsn).Scan(&wal, &multiRecords, &multiWAL); err != nil {
			t.Fatal(err)
		}
		t.Logf("run %d recording %v: %d blocks in %s (settled %s) | rows recorded %d failed %d gone %d dropped %d | multixacts %d members %d | WAL %d B, of it %d multixact records %d B",
			i+1, on, n, took.Round(time.Millisecond), settled.Round(time.Millisecond),
			is.Recorded-was.Recorded, is.Failed-was.Failed, is.SkippedGone-was.SkippedGone, is.DroppedQueue-was.DroppedQueue,
			after.multis-before.multis, after.members-before.members, wal, multiRecords, multiWAL)
		resetMigrationFixture(t, pool)
	}
	var horizon string
	if err := pool.QueryRow(ctx, `SELECT current_setting('autovacuum_multixact_freeze_max_age')`).Scan(&horizon); err != nil {
		t.Fatal(err)
	}
	t.Logf("autovacuum_multixact_freeze_max_age %s", horizon)
}
