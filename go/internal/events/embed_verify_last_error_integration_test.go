//go:build integration

// Gates of issues #695 and #696, on the run of the production switch they
// were found in: the verify gate's parallel HNSW build asks for a shared
// memory segment that the database server's /dev/shm cannot hold (SQLSTATE
// 53100), the verdict is red and pauses the migration; the operator removes
// the cause and resumes, the second verify is green and the confirm swaps.
//
//   - #695: the red summary in last_error (and the index stage's detail),
//     of the gate and of the index repair, names /dev/shm and
//     maintenance_work_mem before the server's text, so "No space left on
//     device" is not read as a full disk.
//   - #696: last_error is empty from the resume on, through the green verify
//     and the confirm; a finished migration does not read as failed.
//
// Run: `go test -tags=integration ./internal/events/ -run 'RedAtSharedMemory' -count=1 -v`.
package events

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"testing"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/embedmigration"
	"github.com/GottZ/ctx/internal/testdb"
	"github.com/jackc/pgx/v5/pgxpool"
)

// devShmKB reads the size of the database server's /dev/shm from the
// server's own mount table (the test user is a superuser, pg_read_file may
// read it). The test asks the build for more than that, so it must be a
// bounded tmpfs: an unbounded or host-sized one would let the request take
// memory instead of failing.
func devShmKB(t *testing.T, pool *pgxpool.Pool) int64 {
	t.Helper()
	var mounts string
	if err := pool.QueryRow(context.Background(), `SELECT pg_read_file('/proc/self/mounts')`).Scan(&mounts); err != nil {
		t.Fatalf("read the server's mount table: %v", err)
	}
	for _, line := range strings.Split(mounts, "\n") {
		f := strings.Fields(line)
		if len(f) < 4 || f[1] != "/dev/shm" {
			continue
		}
		for _, opt := range strings.Split(f[3], ",") {
			v, ok := strings.CutPrefix(opt, "size=")
			if !ok {
				continue
			}
			kb, err := strconv.ParseInt(strings.TrimSuffix(v, "k"), 10, 64)
			if err != nil || !strings.HasSuffix(v, "k") {
				t.Fatalf("/dev/shm size %q is not in kB", v)
			}
			if kb > 4<<20 {
				t.Fatalf("/dev/shm of the test server holds %d kB; the test needs a bounded one below 4 GB", kb)
			}
			return kb
		}
	}
	t.Fatalf("no sized /dev/shm in the server's mount table:\n%s", mounts)
	return 0
}

// shmShortScheduler is the production switch's condition: maintenance_work_mem
// above what /dev/shm holds and a parallel build. The build gets two workers
// by the table option (the fixture is far below
// min_parallel_table_scan_size), and its scheduler a pool with 64 MB more
// maintenance_work_mem than /dev/shm holds; pgvector's parallel HNSW build
// asks for one segment of about that size.
func shmShortScheduler(t *testing.T, pool *pgxpool.Pool) (*Scheduler, *pgxpool.Pool) {
	t.Helper()
	mwm := devShmKB(t, pool)/1024 + 64
	if mwm%1024 == 0 {
		mwm++ // current_setting would answer in GB
	}
	big := testdb.WithSessionSettings(t, pool, map[string]string{
		"maintenance_work_mem":             fmt.Sprintf("%dMB", mwm),
		"max_parallel_maintenance_workers": "2",
	})
	if _, err := pool.Exec(context.Background(), `ALTER TABLE context_blocks SET (parallel_workers = 2)`); err != nil {
		t.Fatalf("parallel build: %v", err)
	}
	s := newIndexTestScheduler(big)
	s.embedVerifySync = true
	return s, big
}

// wantShmCause holds the red summary of an index stage against #695: the
// stage's prefix, then the cause naming /dev/shm, maintenance_work_mem and
// shm_size, then the server's 53100 text as it was.
func wantShmCause(t *testing.T, what, prefix, got string) {
	t.Helper()
	shm := strings.Index(got, "/dev/shm")
	server := strings.Index(got, "SQLSTATE 53100")
	if !strings.HasPrefix(got, prefix) || shm < 0 || server < 0 || shm > server ||
		!containsAll(got, "maintenance_work_mem", "shm_size", "No space left on device") {
		t.Errorf("%s = %q — want %q, then /dev/shm, maintenance_work_mem and shm_size before the server's 53100 text", what, got, prefix)
	}
}

func TestEmbedVerifyRedAtSharedMemoryThenResumeGreenConfirm(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	seedCutoverBackend(t, pool, cutoverBackendName, flippableModelMap())
	migID := seedMigrationRow(t, pool, "verifying")
	seedCleanMigrated(t, pool, 3)
	s, big := shmShortScheduler(t, pool)

	runVerifyCycle(t, big, s, verifyTestCfg())
	st := readVerifyRow(t, pool, migID)
	rep := parseReport(t, st.Report)
	if st.Status != "paused" || rep.Result != verifyRed || rep.Index.Result != verifyRed {
		t.Fatalf("first verify: status %q, result %q, index %q (%s) — want paused, red at the index stage",
			st.Status, rep.Result, rep.Index.Result, rep.Index.Detail)
	}
	if st.LastErr == nil {
		t.Fatal("first verify: last_error is NULL, want the red summary")
	}
	wantShmCause(t, "last_error", "verify red: index: ", *st.LastErr)
	wantShmCause(t, "index detail", "", rep.Index.Detail)

	// The operator removes the cause (here: a serial build, which asks for
	// no segment) and resumes: the transition the manage action
	// embed-migration-resume makes.
	if _, err := pool.Exec(ctx, `ALTER TABLE context_blocks SET (parallel_workers = 0)`); err != nil {
		t.Fatalf("serial build: %v", err)
	}
	if err := embedmigration.Transition(ctx, pool, migID,
		embedmigration.StatusPaused, embedmigration.StatusRunning); err != nil {
		t.Fatalf("resume: %v", err)
	}
	if st = readVerifyRow(t, pool, migID); st.LastErr != nil {
		t.Errorf("after resume: last_error = %q, want NULL — the migration runs, the pause it names has ended", *st.LastErr)
	}

	runVerifyCycle(t, big, s, verifyTestCfg()) // drained: running → verifying
	runVerifyCycle(t, big, s, verifyTestCfg()) // the gate of the new watermark
	st = readVerifyRow(t, pool, migID)
	if rep = parseReport(t, st.Report); st.Status != "verifying" || rep.Result != verifyGreen {
		t.Fatalf("second verify: status %q, result %q (index %q: %s) — want verifying with a green verdict",
			st.Status, rep.Result, rep.Index.Result, rep.Index.Detail)
	}
	if st.LastErr != nil {
		t.Errorf("after the green verify: last_error = %q, want NULL", *st.LastErr)
	}

	if _, err := ConfirmEmbedMigration(ctx, pool, backends.NewPool(pool, nil), migID); err != nil {
		t.Fatalf("confirm: %v", err)
	}
	if st = readVerifyRow(t, pool, migID); st.Status != "done" || st.LastErr != nil {
		got := "NULL"
		if st.LastErr != nil {
			got = strconv.Quote(*st.LastErr)
		}
		t.Errorf("after the confirm: status %q, last_error %s — want done with last_error NULL", st.Status, got)
	}
}

// The index stage alone (issue #333) builds with the same DDL: a missing HNSW
// under a green verdict whose rebuild /dev/shm cannot hold pauses the row
// with the same cause in last_error and in the repair entry's detail.
func TestEmbedIndexRepairRedAtSharedMemory(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	pool := testdb.SetupTestDB(t)
	migID, _, _ := verifiedGreen(t, pool)
	dropIndexT(t, pool, verifyNextHNSWIndexName)
	s, big := shmShortScheduler(t, pool)

	runVerifyCycle(t, big, s, verifyTestCfg())
	st := readVerifyRow(t, pool, migID)
	entries := repairEntries(t, st.Report)
	if st.Status != "paused" || st.LastErr == nil || len(entries) != 1 || entries[0].Result != verifyRed {
		t.Fatalf("repair: status %q, last_error %v, index_repairs %+v — want paused with one red repair entry",
			st.Status, st.LastErr, entries)
	}
	wantShmCause(t, "last_error", "verify index repair red: index: ", *st.LastErr)
	wantShmCause(t, "repair detail", "", entries[0].Detail)
}
