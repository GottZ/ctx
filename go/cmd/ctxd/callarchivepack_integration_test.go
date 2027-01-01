//go:build integration

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/callarchive/cold"
	"github.com/GottZ/ctx/internal/callarchive/record"
	"github.com/GottZ/ctx/internal/config"
	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
	"github.com/GottZ/ctx/internal/testtree"
)

// workerEnv is the environment of a child that works on the database of dsn.
func workerEnv(t *testing.T, dsn string) {
	t.Helper()
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}
	password, _ := u.User.Password()
	for k, v := range map[string]string{
		"CONTEXT_DB_HOST": u.Hostname(), "CONTEXT_DB_PORT": u.Port(), "CONTEXT_DB": strings.TrimPrefix(u.Path, "/"),
		"CONTEXT_DB_USER": u.User.Username(), "CONTEXT_DB_PASSWORD": password, "CONTEXT_DB_SSLMODE": "disable",
	} {
		t.Setenv(k, v)
	}
}

// TestCallArchivePackProcess drives what `manage call-archive-offload` starts
// (#698): the server's own binary in its packing mode, configured by the
// environment alone, against a database and a directory.
func TestCallArchivePackProcess(t *testing.T) {
	pool, dsn := testdb.SetupTestDBWithDSN(t)
	argv, err := json.Marshal([]string{cold.WorkerCommand})
	if err != nil {
		t.Fatal(err)
	}
	dir := testtree.Scratch(t)
	workerEnv(t, dsn)
	for k, v := range map[string]string{"CTX_ARCHIVE_COLD_DIR": dir, argsHelperEnv: "1", argsHelperArgvEnv: string(argv)} {
		t.Setenv(k, v)
	}
	day := time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)
	// The ids are of the day too: an order goes by when a row was written (store.ArchiveRow).
	if _, err := pool.Exec(context.Background(), `INSERT INTO context_call_archive (id, created_at, pipeline, scopes)
	  SELECT uuidv7(r.at - clock_timestamp()), r.at, 'pk', '{private}' FROM (SELECT $1::timestamptz + make_interval(mins => i) AS at FROM generate_series(1, 20) i) r`, day); err != nil {
		t.Fatal(err)
	}
	w := &cold.Worker{Argv: []string{os.Args[0], "-test.run=^TestArgsHelperProcess$"}, Life: t.Context()}
	res, err := w.Pack(context.Background(), day)
	if err != nil {
		t.Fatal(err)
	}
	if res.Rows != 20 || res.AlreadyPacked || res.Place != dir {
		t.Errorf("%+v", res)
	}
	if _, err := os.Stat(filepath.Join(dir, res.File)); err != nil {
		t.Error(err)
	}
	var state string
	if err := pool.QueryRow(context.Background(), `SELECT state FROM context_call_archive_cold WHERE id = $1::uuid`, res.ID).Scan(&state); err != nil || state != "packed" {
		t.Errorf("the catalog says %q (%v)", state, err)
	}
	var no *cold.Refusal
	if _, err := w.Pack(context.Background(), day.AddDate(0, 0, 1)); !errors.As(err, &no) || !strings.Contains(no.Reason, "no rows of 2026-12-11") {
		t.Errorf("a day without rows: %v", err)
	}
	if _, err := pool.Exec(context.Background(), `WITH o AS (INSERT INTO context_call_archive_erasures (deletion_id, reason, covers, scopes, as_of) VALUES (gen_random_uuid(), 'clear', 'scopes', '{private}', $1) RETURNING id)
	  INSERT INTO context_call_archive_erasure_targets (erasure_id, archive_id) SELECT id, $2::uuid FROM o`, day.Add(5*time.Minute), res.ID); err != nil {
		t.Fatal(err)
	}
	applied, err := w.Apply(context.Background(), cold.ApplyRequest{Day: &day})
	if err != nil || len(applied.Files) != 1 || applied.Files[0].RowsRemoved != 5 || applied.Files[0].Generation != 2 || applied.Files[0].Refused != "" {
		t.Fatalf("applied: %+v %v", applied, err)
	}
	dropped, err := w.Drop(context.Background(), day)
	if err != nil {
		t.Fatal(err)
	}
	var left int
	if err := pool.QueryRow(context.Background(), `SELECT count(*) FROM context_call_archive`).Scan(&left); err != nil || left != 5 || dropped.State != "cold" || dropped.ID != res.ID || dropped.Drop == nil {
		t.Errorf("dropped: %+v, %d rows are left (%v)", dropped, left, err)
	}
	if _, err := w.Drop(context.Background(), day.AddDate(0, 0, 1)); !errors.As(err, &no) || no.Busy {
		t.Errorf("a day without a file: %v", err)
	}
	holder, err := pool.Acquire(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer holder.Release()
	if _, err := holder.Exec(context.Background(), `SELECT pg_advisory_lock(hashtext('ctx:archive-cold-run'), 0)`); err != nil {
		t.Fatal(err)
	}
	if _, err := w.Drop(context.Background(), day); !errors.Is(err, record.ErrBusy) {
		t.Errorf("beside another run: %v", err)
	}
	t.Setenv("CTX_ARCHIVE_COLD_DIR", "cold")
	if _, err := w.Pack(context.Background(), day); err == nil || !strings.Contains(err.Error(), "archive.cold_dir") {
		t.Errorf("a relative directory: %v", err)
	}
}

// The test binary is the server's child when the server's own code starts it as that
// (callArchiveWorker takes the binary that runs).
func init() {
	if len(os.Args) == 2 && os.Args[1] == cold.WorkerCommand {
		os.Exit(callArchivePackMode())
	}
}

// TestStoppedPackingGoesAtTheStart (review of #911, M1): what a packing run that
// was killed left in archive.cold_dir is removed when ctxd starts, by the
// janitor's first run, if the table has every row of its file. One of them is not
// enough: the file has the others alone, and it stays (R1 of the review of #917).
// Without the setting ctxd does not touch the directory, starts no process for it, and
// says from the catalog that the day waits.
func TestStoppedPackingGoesAtTheStart(t *testing.T) {
	ctx := context.Background()
	pool, dsn := testdb.SetupTestDBWithDSN(t)
	dir := testtree.Scratch(t)
	day := time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)
	if _, err := pool.Exec(ctx, `INSERT INTO context_call_archive (created_at, pipeline, scopes) SELECT $1::timestamptz + make_interval(mins => i), 'pk', '{private}' FROM generate_series(1, 3) i`, day); err != nil {
		t.Fatal(err)
	}
	res, err := cold.Pack(ctx, cold.Options{Pool: pool, Dir: dir}, day)
	if err != nil {
		t.Fatal(err)
	}
	// The catalog as a run leaves it that is killed before it publishes the file.
	left, attempt := filepath.Join(dir, res.File), strings.Split(res.File, ".")[3]
	for _, sql := range []string{
		`DELETE FROM context_call_archive_copies`,
		`UPDATE context_call_archive_cold SET state = 'packing', generation = 0, attempt = '` + attempt + `'`,
		`CREATE TABLE kept AS SELECT * FROM context_call_archive`,
	} {
		if _, err := pool.Exec(ctx, sql); err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range []struct {
		setting string
		rows    int
		gone    bool
	}{{"", 3, false}, {dir, 0, false}, {dir, 1, false}, {dir, 3, true}} {
		t.Setenv("CTX_ARCHIVE_COLD_DIR", c.setting)
		if _, err := pool.Exec(ctx, `DELETE FROM context_call_archive`); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, `INSERT INTO context_call_archive SELECT * FROM kept ORDER BY id LIMIT $1`, c.rows); err != nil {
			t.Fatal(err)
		}
		cfg := archiveConfig(t, nil)
		workerEnv(t, dsn) // archiveConfig has set another database's
		var log bytes.Buffer
		before := slog.Default()
		slog.SetDefault(slog.New(slog.NewTextHandler(&log, nil)))
		var rec *record.Recorder
		func() {
			run, stop := context.WithCancel(ctx)
			defer stop()
			startCallArchive(run, pool, config.NewStore(cfg))
			rec = record.Installed()
			defer record.Install(nil)
			for end := time.Now().Add(60 * time.Second); rec.Stats().LastJanitor == nil && time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
			}
		}()
		slog.SetDefault(before)
		// The file is read by the child, not in the server.
		child, named := strings.Index(log.String(), "the packing process"), strings.Index(log.String(), attempt)
		if c.setting == "" && (child >= 0 || named < 0 || !strings.Contains(log.String(), "this instance has no archive.cold_dir")) || c.setting != "" && (child < 0 || named < child) {
			t.Errorf("CTX_ARCHIVE_COLD_DIR=%q: the log:\n%s", c.setting, log.String())
		}
		var attempts int
		if err := pool.QueryRow(ctx, `SELECT count(attempt) FROM context_call_archive_cold`).Scan(&attempts); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(left); rec.Stats().LastJanitor == nil || os.IsNotExist(err) != c.gone || (attempts == 0) != c.gone {
			t.Errorf("CTX_ARCHIVE_COLD_DIR=%q, %d of 3 rows in the table: the file: %v, attempts in the catalog: %d", c.setting, c.rows, err, attempts)
		}
	}
	if again, err := cold.Pack(ctx, cold.Options{Pool: pool, Dir: dir}, day); err != nil || again.Rows != 3 {
		t.Errorf("the day is packed anew: %+v %v", again, err)
	}
}

// TestTheServerCopiesTheOrders (#698): a ctxd with a directory copies every erasure order
// into it by a process of its own: those that were given before at its start, and that of a
// deletion behind the deletion.
func TestTheServerCopiesTheOrders(t *testing.T) {
	ctx, stop := context.WithCancel(context.Background())
	t.Cleanup(killPackChildren)
	defer stop()
	pool, dsn := testdb.SetupTestDBWithDSN(t)
	dir := testtree.Scratch(t)
	clear := func() {
		t.Helper()
		if _, err := pool.Exec(ctx, `INSERT INTO context_call_archive (created_at, pipeline, scopes) VALUES (now(), 'pk', '{private}')`); err != nil {
			t.Fatal(err)
		}
		if c, err := store.ClearCallArchive(ctx, pool, store.ArchiveClear{Scopes: []string{"private"}}); err != nil || c.DeletionID == "" {
			t.Fatalf("%+v %v", c, err)
		}
	}
	clear()
	t.Setenv("CTX_ARCHIVE_COLD_DIR", dir)
	cfg := archiveConfig(t, nil)
	workerEnv(t, dsn) // archiveConfig has set another database's
	startCallArchive(ctx, pool, config.NewStore(cfg))
	defer record.Install(nil)
	for n := int64(1); n < 3; n++ {
		keepUntil(t, "the orders are copied", func() bool {
			o := record.Installed().Stats().OrderCopies
			return o != nil && o.Orders != nil && *o.Orders == n && o.NotCopied != nil && *o.NotCopied == 0
		})
		if files, err := filepath.Glob(filepath.Join(dir, "*.ctxord")); err != nil || int64(len(files)) != n {
			t.Errorf("%d orders, and the directory has %q (%v)", n, files, err)
		}
		clear()
		record.OrdersGiven(ctx)
	}
}

// TestADirectoryThatHangs (L2 of the reviews of #913 and #927): the file of a packed day
// that is due cannot be opened, the call does not come back (a pipe that nobody writes
// to). The janitor leaves the child to itself and does what needs no file: the day that
// has no row any more goes, the archive is measured, a day that is owed a file is named. The
// status says since when and at which file. The run after it starts no second child, and
// when the directory answers nothing has gone: neither the day nor the file.
func TestADirectoryThatHangs(t *testing.T) {
	ctx := context.Background()
	t.Cleanup(killPackChildren) // one that hangs would outlive a test that fails
	pool, dsn := testdb.SetupTestDBWithDSN(t)
	dir := testtree.Scratch(t)
	today := time.Now().UTC().Truncate(24 * time.Hour)
	day := func(back int) time.Time { return today.AddDate(0, 0, -back) }
	for _, back := range []int{40, 39, 38, 0} { // packed, without a row since, owed a file, young
		if _, err := pool.Exec(ctx, `INSERT INTO context_call_archive (created_at, pipeline, scopes) SELECT $1::timestamptz + make_interval(secs => i), 'pk', '{private}' FROM generate_series(1, 3) i`, day(back)); err != nil {
			t.Fatal(err)
		}
	}
	packed, err := cold.Pack(ctx, cold.Options{Pool: pool, Dir: dir}, day(40))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO context_call_archive_cold (id, range_start, range_end, part, state) VALUES (gen_random_uuid(), $1, $2, 1, 'packing')`, day(38), day(37)); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `DELETE FROM context_call_archive WHERE created_at >= $1 AND created_at < $2`, day(39), day(38)); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(dir, packed.File)
	if err := os.Rename(file, file+".away"); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(file, 0o600); err != nil {
		t.Fatal(err)
	}
	left := func() (days []int) {
		t.Helper()
		for _, back := range []int{40, 39, 38, 0} {
			var rows int
			if err := pool.QueryRow(ctx, `SELECT count(*) FROM context_call_archive WHERE created_at >= $1 AND created_at < $2`, day(back), day(back-1)).Scan(&rows); err != nil {
				t.Fatal(err)
			}
			if rows == 3 {
				days = append(days, back)
			} else if rows != 0 {
				t.Errorf("%d rows are left of the day %d days ago", rows, back)
			}
		}
		return days
	}

	t.Setenv("CTX_ARCHIVE_COLD_DIR", dir)
	cfg := archiveConfig(t, nil)
	workerEnv(t, dsn) // archiveConfig has set another database's
	run, stop := context.WithCancel(ctx)
	defer stop()
	rec := record.New(coldOptions(run, record.Options{Pool: pool, Policy: func() record.Policy { return record.Policy{RetentionDays: 10} }, JanitorEvery: 2 * time.Second}, config.NewStore(cfg)))
	done := make(chan struct{})
	go func() { defer close(done); rec.Run(run) }()
	wait := func(what string, is func(s record.Stats) bool) record.Stats {
		t.Helper()
		for end := time.Now().Add(60 * time.Second); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
			if s := rec.Stats(); is(s) {
				return s
			}
		}
		t.Fatalf("%s: not in a minute; the status: %+v", what, rec.Stats())
		return record.Stats{}
	}

	// A child that takes a second to begin is silent as well, for as long as that.
	s := wait("the janitor ends its run", func(s record.Stats) bool {
		return s.LastJanitor != nil && s.SilentRun != nil && s.SilentRun.File != ""
	})
	if got := left(); !slices.Equal(got, []int{40, 38, 0}) {
		t.Errorf("the days %v are left: the one without a row goes, no other", got)
	}
	if r := s.SilentRun; r == nil || r.Doing != "open" || r.File != packed.File || time.Since(r.Since) > time.Minute {
		t.Errorf("the status about the run: %+v", r)
	}
	if s.JanitorError != "" || s.Chunks != 3 || len(s.OwedDays) != 1 || len(s.KeptDays) != 2 || !strings.Contains(s.KeptDays[0].Reason, "silent since") {
		t.Errorf("the rest of the status: %+v", s)
	}
	children := func() int {
		n := 0
		all, err := os.ReadDir("/proc")
		if err != nil {
			t.Fatal(err)
		}
		for _, p := range all {
			if line, err := os.ReadFile(filepath.Join("/proc", p.Name(), "stat")); err == nil && strings.Contains(string(line), fmt.Sprintf(") S %d ", os.Getpid())) {
				n++
			}
		}
		return n
	}
	// One that began before the first fell silent finds the run lock taken and ends.
	wait("the first child is alone", func(s record.Stats) bool {
		return s.SilentRun != nil && time.Since(s.SilentRun.Since) > 10*time.Second && children() == 1
	})
	for range 3 {
		last := *s.LastJanitor
		s = wait("the next run ends", func(s record.Stats) bool { return s.LastJanitor.After(last) })
	}
	if n := children(); n != 1 || s.SilentRun == nil || !slices.Equal(left(), []int{40, 38, 0}) {
		t.Errorf("three runs later: %d children, not one; silent: %+v; days %v", n, s.SilentRun, left())
	}

	// The directory answers: the file that is read then is none. It is put back.
	w, err := os.OpenFile(file, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	_ = w.Close()
	wait("the run moves again", func(s record.Stats) bool { return s.SilentRun == nil })
	stop()
	<-done
	if got := left(); !slices.Equal(got, []int{40, 38, 0}) {
		t.Errorf("when the directory answers, the days %v are left", got)
	}
	for _, name := range []string{file, file + ".away"} {
		if _, err := os.Lstat(name); err != nil {
			t.Error(err)
		}
	}
}

// TestTheStartEntersTheDirectory (#698, W1b): the catalog has the directory before a
// janitor runs, before anything tries to open it, and also when nothing can. The janitor makes
// up for an entry that failed. The first directory that can be opened becomes the place, and
// while it has no file, the next start takes the directory that is there by then.
func TestTheStartEntersTheDirectory(t *testing.T) {
	ctx := context.Background()
	pool, dsn := testdb.SetupTestDBWithDSN(t)
	dir := filepath.Join(testtree.Scratch(t), "archive")
	t.Setenv("CTX_ARCHIVE_COLD_DIR", dir)
	cfg := config.NewStore(archiveConfig(t, nil))
	workerEnv(t, dsn) // archiveConfig has set another database's
	server := func() record.Options { return coldOptions(ctx, record.Options{Pool: pool}, cfg) }
	entry := func(want string) (id string) {
		t.Helper()
		var is string
		if err := pool.QueryRow(ctx, `SELECT s.id::text, CASE WHEN `+store.IntendedStore("s")+` THEN 'wanted' ELSE 'place' END FROM context_call_archive_stores s WHERE s.place = $1 AND s.retired_at IS NULL`, dir).Scan(&id, &is); err != nil || is != want {
			t.Fatalf("it is %q, not %q (%v)", is, want, err)
		}
		return id
	}
	mount := func() {
		t.Helper()
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	o := server()
	entry("wanted")
	for range 2 {
		if _, err := pool.Exec(ctx, `DELETE FROM context_call_archive_stores`); err != nil {
			t.Fatal(err)
		}
		if _, err := o.Tidy(ctx); err == nil || !strings.Contains(err.Error(), "no such file") {
			t.Fatalf("a directory that is not there: %v", err)
		}
		entry("wanted")
	}
	mount()
	if kept, err := o.Tidy(ctx); err != nil || kept == nil {
		t.Fatal(kept, err)
	}
	first := entry("place")
	if err := os.Rename(dir, dir+"-before"); err != nil {
		t.Fatal(err)
	}
	mount()
	// The place has another path, so it gives way, but at a start alone.
	if _, err := pool.Exec(ctx, `UPDATE context_call_archive_stores SET place = place || '-before'`); err != nil {
		t.Fatal(err)
	}
	var before string
	if _, err := o.Tidy(ctx); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `SELECT id::text FROM context_call_archive_stores WHERE retired_at IS NULL`).Scan(&before); err != nil || before != first {
		t.Fatalf("a run in the middle changes the place (%v)", err)
	}
	if _, err := server().Tidy(ctx); err != nil || entry("place") == first {
		t.Errorf("the next start does not take the directory (%v)", err)
	}
}
