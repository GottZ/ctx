//go:build integration

package main

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/callarchive"
	"github.com/GottZ/ctx/internal/callarchive/cold"
	"github.com/GottZ/ctx/internal/callarchive/record"
	"github.com/GottZ/ctx/internal/config"
	"github.com/GottZ/ctx/internal/testdb"
	"github.com/GottZ/ctx/internal/testtree"
)

// keepRig is an archive with days that are long due, a worker with real children, and the
// log.
type keepRig struct {
	pool *pgxpool.Pool
	dir  string
	w    *cold.Worker
	log  *sharedLog
}

const keepEvery = 2 * time.Second

func newKeepRig(t *testing.T, backs ...int) *keepRig {
	t.Helper()
	pool, dsn := testdb.SetupTestDBWithDSN(t)
	r := &keepRig{pool: pool, dir: testtree.Scratch(t), log: &sharedLog{}}
	for _, back := range append(backs, 0) {
		if _, err := pool.Exec(context.Background(), `INSERT INTO context_call_archive (created_at, pipeline, scopes) SELECT $1::timestamptz + make_interval(secs => i), 'pk', '{private}' FROM generate_series(1, 5) i`, r.day(back)); err != nil {
			t.Fatal(err)
		}
	}
	workerEnv(t, dsn)
	t.Setenv("CTX_ARCHIVE_COLD_DIR", r.dir)
	r.w = &cold.Worker{Argv: []string{os.Args[0], cold.WorkerCommand}, Pool: pool, Life: t.Context(), Every: keepEvery, Watch: &cold.Watch{}}
	before := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(r.log, nil)))
	t.Cleanup(func() { slog.SetDefault(before) })
	t.Cleanup(killPackChildren) // a child that hangs would outlive a test that fails
	return r
}

func (*keepRig) day(back int) time.Time {
	return time.Now().UTC().Truncate(24*time.Hour).AddDate(0, 0, -back)
}

// left is how many rows the table has of the day.
func (r *keepRig) left(t *testing.T, back int) (n int) {
	t.Helper()
	if err := r.pool.QueryRow(context.Background(), `SELECT count(*) FROM context_call_archive WHERE created_at >= $1 AND created_at < $2`, r.day(back), r.day(back-1)).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// janitor is the first run of a new server's janitor.
func (r *keepRig) janitor(t *testing.T) record.Stats {
	t.Helper()
	rec := record.New(record.Options{Pool: r.pool, Policy: func() record.Policy { return record.Policy{RetentionDays: 10} }, JanitorEvery: keepEvery,
		Tidy:       func(ctx context.Context) (map[string]callarchive.KeptFile, error) { return r.w.Tidy(ctx, r.pool) },
		DropPacked: func(ctx context.Context, day time.Time) error { _, err := r.w.Drop(ctx, day); return err },
		Silent:     r.w.Watch.Silent})
	if err := rec.Janitor(context.Background()); err != nil {
		t.Fatal(err)
	}
	return rec.Stats()
}

// owes fails unless the day has every row and the status names it as one that is owed a
// file, with the command that packs it.
func (r *keepRig) owes(t *testing.T, when string, back int) {
	t.Helper()
	s := r.janitor(t)
	if n := r.left(t, back); n != 5 {
		t.Fatalf("%s: a janitor's run has left %d of 5 rows of the day that somebody wanted packed, and no file has them", when, n)
	}
	if len(s.OwedDays) != 1 || !s.OwedDays[0].Day.Equal(r.day(back)) || !strings.Contains(s.OwedDays[0].Reason, "archive.retention_days") || !slices.ContainsFunc(s.KeptDays, func(k record.KeptDay) bool { return k.Day.Equal(r.day(back)) }) {
		t.Errorf("%s: the status: owed %+v, kept %+v", when, s.OwedDays, s.KeptDays)
	} else if why := s.OwedDays[0].Reason; strings.HasPrefix(why, "the run at work has been silent since") != (r.w.Watch.Silent() != nil) {
		t.Errorf("%s: the day waits because %s", when, why)
	}
}

// goesByAFile packs the day and lets the janitor take it out of the table.
func (r *keepRig) goesByAFile(t *testing.T, back int) {
	t.Helper()
	res, err := r.w.Pack(context.Background(), r.day(back))
	if err != nil || res.Rows != 5 {
		t.Fatalf("packed again: %+v, %v", res, err)
	}
	s := r.janitor(t)
	var state string
	if err := r.pool.QueryRow(context.Background(), `SELECT state FROM context_call_archive_cold WHERE range_start = $1`, r.day(back)).Scan(&state); err != nil || state != "cold" || r.left(t, back) != 0 || len(s.OwedDays) != 0 {
		t.Errorf("after the drop: state %q (%v), %d rows, owed %+v", state, err, r.left(t, back), s.OwedDays)
	}
	if _, err := os.Stat(filepath.Join(r.dir, res.File)); err != nil {
		t.Error(err)
	}
}

// silentPack asks for the packing of the day, whose child is to fall silent.
func (r *keepRig) silentPack(t *testing.T, back int) {
	t.Helper()
	_, err := r.w.Pack(context.Background(), r.day(back))
	if !errors.Is(err, record.ErrSilent) {
		t.Fatalf("the packing is not silent: %v", err)
	}
	if says := err.Error(); strings.Contains(says, "Nothing is lost") || !strings.Contains(says, "stays in the table until a file of it has been checked") {
		t.Errorf("the operator reads: %s", says)
	}
}

// ended waits for the end of the child, and for what the log says of it.
func (r *keepRig) ended(t *testing.T, reason string) {
	t.Helper()
	keepUntil(t, "the child ends and the log says so", func() bool {
		return len(packChildren()) == 0 && strings.Contains(r.log.String(), "that was silent has ended")
	})
	said := false
	for line := range strings.Lines(r.log.String()) {
		if strings.Contains(line, "that was silent has ended") {
			said = strings.Contains(line, "level=WARN") && strings.Contains(line, reason) && strings.Contains(line, "call-archive-offload")
		}
	}
	if !said {
		t.Errorf("no warning says that the packing has failed (%q) and what is to do:\n%s", reason, r.log.String())
	}
}

// TestAPackingThatHangsBeforeItsFileKeepsItsDay (M1 of the review of #928): the directory
// does not answer when the packing asks whose it is, long before there is a file. The day
// is due. No janitor takes it out of the table, not beside the silence, not when the call
// has come back with an error, before it is in a file. A day that nobody wanted packed
// stays as well: the archive has a directory, also while that does not answer.
func TestAPackingThatHangsBeforeItsFileKeepsItsDay(t *testing.T) {
	r := newKeepRig(t, 45, 40, 39)
	if _, err := r.w.Pack(context.Background(), r.day(45)); err != nil {
		t.Fatal(err)
	}
	if _, err := r.w.Drop(context.Background(), r.day(45)); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(r.dir, "ctxarc-store.json")
	if err := errors.Join(os.Rename(marker, marker+".away"), syscall.Mkfifo(marker, 0o600)); err != nil {
		t.Fatal(err)
	}
	r.silentPack(t, 40)
	r.owes(t, "beside the silence", 40)
	if n := r.left(t, 39); n != 5 {
		t.Errorf("%d of 5 rows are left of the day that nobody wanted packed, and no file has them", n)
	}
	w, err := os.OpenFile(marker, os.O_WRONLY, 0) // the call comes back, with nothing in the marker
	if err != nil {
		t.Fatal(err)
	}
	_ = w.Close()
	r.ended(t, "is no marker this release reads")
	r.owes(t, "after the error", 40)
	if err := os.Rename(marker+".away", marker); err != nil {
		t.Fatal(err)
	}
	r.goesByAFile(t, 40)
}

// TestAPackingThatWakesWithAnErrorKeepsItsDay (M2 of the review of #928): the packing
// falls silent in the middle of its work and fails when it goes on. Nobody waits for it
// any more, so the log warns of it, and the day stays in the table.
func TestAPackingThatWakesWithAnErrorKeepsItsDay(t *testing.T) {
	ctx := context.Background()
	r := newKeepRig(t, 40)
	// The child stands before the database once its file is begun, and is stopped there.
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `LOCK TABLE _migrations IN ACCESS EXCLUSIVE MODE`); err != nil {
		t.Fatal(err)
	}
	var tmp []string
	stopped := make(chan bool, 1)
	go func() {
		defer func() { _ = tx.Rollback(ctx) }()
		for end := time.Now().Add(60 * time.Second); time.Now().Before(end); time.Sleep(2 * time.Millisecond) {
			if tmp, _ = filepath.Glob(filepath.Join(r.dir, "*.ctxarc.tmp")); len(tmp) == 1 {
				for _, pid := range packChildren() {
					_ = syscall.Kill(pid, syscall.SIGSTOP)
				}
				stopped <- true
				return
			}
		}
		stopped <- false
	}()
	r.silentPack(t, 40)
	if !<-stopped {
		t.Fatal("the packing has not begun its file")
	}
	r.owes(t, "beside the silence", 40)
	if err := os.Remove(tmp[0]); err != nil { // the disk has lost it
		t.Fatal(err)
	}
	for _, pid := range packChildren() {
		_ = syscall.Kill(pid, syscall.SIGCONT)
	}
	r.ended(t, filepath.Base(tmp[0]))
	r.owes(t, "after the error", 40)
	r.goesByAFile(t, 40)
}

// TestTheServerEntersTheDayItself: the process that is to pack a day does not come to
// life. The server that was asked has entered the day by then, as ctxd is wired.
func TestTheServerEntersTheDayItself(t *testing.T) {
	r := newKeepRig(t, 40)
	w, _ := callArchiveWorker(t.Context(), r.pool, config.NewStore(archiveConfig(t, nil)))
	w.Argv = []string{filepath.Join(r.dir, "nope")}
	if _, err := w.Pack(context.Background(), r.day(40)); err == nil {
		t.Fatal("the process has started")
	}
	r.owes(t, "without a process", 40)
}

func keepUntil(t *testing.T, what string, is func() bool) {
	t.Helper()
	for end := time.Now().Add(60 * time.Second); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		if is() {
			return
		}
	}
	t.Fatalf("%s: not in a minute", what)
}

// packChildren are the packing processes of this test.
func packChildren() (pids []int) {
	all, _ := os.ReadDir("/proc")
	for _, p := range all {
		pid, err := strconv.Atoi(p.Name())
		if err != nil {
			continue
		}
		stat, _ := os.ReadFile(filepath.Join("/proc", p.Name(), "stat"))
		argv, _ := os.ReadFile(filepath.Join("/proc", p.Name(), "cmdline"))
		_, after, _ := strings.Cut(string(stat), ") ")
		if f := strings.Fields(after); len(f) > 1 && f[1] == strconv.Itoa(os.Getpid()) && bytes.Contains(argv, []byte(cold.WorkerCommand)) {
			pids = append(pids, pid)
		}
	}
	return pids
}

func killPackChildren() {
	for _, pid := range packChildren() {
		_ = syscall.Kill(pid, syscall.SIGKILL)
	}
}

// sharedLog is a log that is read while others write to it.
type sharedLog struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *sharedLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *sharedLog) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}
