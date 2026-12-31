//go:build integration

package cold

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/GottZ/ctx/internal/callarchive"
	"github.com/GottZ/ctx/internal/callarchive/record"
)

// TestADayThatWasToBePackedStays (M1 and M2 of the review of #928, as a class): somebody
// asks for a day to be packed, and it is not, wherever that ends: before the directory is
// asked for the first time, in it, or with the file nearly there. The day is due by its age
// and by the size of the archive. It leaves the table only when it is in a file at last.
func TestADayThatWasToBePackedStays(t *testing.T) {
	ctx := context.Background()
	fails := map[string]func(t *testing.T, f *packFixture, o *Options) (undo func()){
		"no memory": func(_ *testing.T, _ *packFixture, o *Options) func() { o.Memory = -1; return nil },
		"another run is at work": func(t *testing.T, f *packFixture, _ *Options) func() {
			_, unlock, err := lockRun(ctx, f.pool)
			if err != nil {
				t.Fatal(err)
			}
			return unlock
		},
		"a dump runs": func(t *testing.T, f *packFixture, _ *Options) func() {
			dump, err := pgx.Connect(ctx, f.dsn+"&application_name=pg_dump")
			if err != nil {
				t.Fatal(err)
			}
			return func() { _ = dump.Close(ctx) }
		},
		"no directory": func(_ *testing.T, f *packFixture, o *Options) func() {
			o.Dir = filepath.Join(f.dir, "nope")
			return nil
		},
		"a marker that is none": func(t *testing.T, f *packFixture, _ *Options) func() {
			marker := filepath.Join(f.dir, markerName)
			if err := os.WriteFile(marker, []byte("{}"), 0o600); err != nil {
				t.Fatal(err)
			}
			return func() { _ = os.Remove(marker) }
		},
		"no room": func(_ *testing.T, _ *packFixture, o *Options) func() {
			o.test.disk = func(d disk) disk { return fullDisk{d} }
			return nil
		},
	}
	for n, name := range []string{"its first page", "its entry", "its reading", "its name", "its check", "its index"} {
		fails["it fails behind "+name] = func(_ *testing.T, _ *packFixture, o *Options) func() {
			o.test.after = func(at int, _ attempt) error { return map[bool]error{true: errDisk}[at == n] }
			return nil
		}
	}
	for name, fail := range fails {
		t.Run(name, func(t *testing.T) {
			f := newPackFixture(t)
			ids := f.seed(t, 12)
			f.alone(t)
			f.row(t, packDay.AddDate(0, 0, 10), 1)
			slices.Sort(ids)
			o := f.options(testHooks{})
			undo := func() {}
			if back := fail(t, f, &o); back != nil {
				undo = sync.OnceFunc(back)
				t.Cleanup(undo) // before the pool is closed, which waits for the run lock's connection
			}
			_, err := Pack(ctx, o, packDay)
			var no *Refusal
			if err == nil || errors.As(err, &no) != strings.HasSuffix(err.Error(), DayStays) {
				t.Errorf("the answer: %v", err)
			}
			if got := f.catalog(t); !slices.Equal(got, []string{"archive p1 g0 packing rows=?"}) || len(f.files(t)) != 0 {
				t.Errorf("after %v: catalog %q, files %q", err, got, f.files(t))
			}
			for how, p := range due(t) {
				for _, directory := range []bool{false, true} {
					if s := f.janitor(t, directory, p); s.DaysKept != 1 || len(s.OwedDays) != 1 || !slices.Equal(f.dayIDs(t), ids) {
						t.Fatalf("%s, with the directory %v: %d of 12 rows are in the table, %+v", how, directory, len(f.dayIDs(t)), s)
					}
				}
			}
			undo()
			f.throughAFile(t, due(t)["by age"], ids)
		})
	}
}

// TestADayStaysThoughItsPackingDoesNotStart: the process that is to pack the day does not
// come to life, or another one that is silent stands before it. The server has entered the
// day by then.
func TestADayStaysThoughItsPackingDoesNotStart(t *testing.T) {
	ctx := context.Background()
	f := newPackFixture(t)
	f.seed(t, 4)
	w := &Worker{Argv: []string{filepath.Join(f.dir, "nope")}, Pool: f.pool, Life: ctx, Watch: &Watch{}}
	var stays *StaysError
	if _, err := w.Pack(ctx, packDay); !errors.As(err, &stays) || !strings.Contains(err.Error(), "the packing process") || !errors.Is(err, fs.ErrNotExist) || !strings.HasSuffix(err.Error(), DayStays) {
		t.Errorf("a process that does not start: %v", err)
	}
	f.takeOwed(t, 1)
	w.Argv = []string{os.Args[0], "-test.run=^TestWorkerChild$"}
	t.Setenv("WORKER_CHILD", "fail") // as over a disk that is gone
	if _, err := w.Pack(ctx, packDay); !errors.As(err, &stays) || !strings.Contains(err.Error(), "the reason") {
		t.Errorf("a process that fails: %v", err)
	}
	f.takeOwed(t, 1)
	// Of a day that is owed nothing it is not said, and a refusal says it itself.
	if _, err := w.Pack(ctx, packDay.AddDate(0, 0, -9)); err == nil || errors.As(err, &stays) {
		t.Errorf("a day that is not there: %v", err)
	}
	t.Setenv("WORKER_CHILD", "refuse")
	if _, err := w.Pack(ctx, packDay); err == nil || errors.As(err, &stays) {
		t.Errorf("a refusal: %v", err)
	}
	f.takeOwed(t, 1)

	run := &callarchive.SilentRun{Since: time.Now(), Doing: "sync", File: "f"}
	w.Watch.enter(run)
	_, err := w.Pack(ctx, packDay)
	if !errors.Is(err, record.ErrSilent) || !strings.Contains(err.Error(), "in its call to sync f: ") || !strings.HasSuffix(err.Error(), "was not begun: ask again when it moves again or has ended. "+DayStays) {
		t.Errorf("behind a silent run: %v", err)
	}
	f.takeOwed(t, 1)
	// Of any other day nothing is said that does not hold.
	other, empty := packDay.AddDate(0, 0, 1), packDay.AddDate(0, 0, 2)
	f.row(t, other, 1)
	if _, err := Pack(ctx, f.options(testHooks{}), other); err != nil {
		t.Fatal(err)
	}
	f.exec(t, `DELETE FROM context_call_archive WHERE id = $1::uuid`, f.row(t, empty, 1))
	for name, ask := range map[string]func() error{
		"a day without a chunk": func() error { _, err := w.Pack(ctx, packDay.AddDate(0, 0, -9)); return err },
		"a day without a row":   func() error { _, err := w.Pack(ctx, empty); return err },
		"a packed day":          func() error { _, err := w.Pack(ctx, other); return err },
		"a drop":                func() error { _, err := w.Drop(ctx, packDay); return err },
	} {
		if err := ask(); !errors.Is(err, record.ErrSilent) || strings.Contains(err.Error(), "stays in the table") {
			t.Errorf("%s: %v", name, err)
		}
	}
	if s := f.janitor(t, false, record.Policy{}); len(s.OwedDays) != 0 {
		t.Errorf("owed: %+v", s.OwedDays)
	}
	f.takeOwed(t, 1) // the day without a row: the note goes with its chunk
	// The caller may be gone by the time that his day is entered.
	gone, leave := context.WithCancel(ctx)
	leave()
	if _, err := w.Pack(gone, packDay); !errors.Is(err, record.ErrSilent) {
		t.Errorf("a caller who is gone: %v", err)
	}
	f.takeOwed(t, 1)
}

// TestADayWithoutARowIsEntered (L3 of the review of #934): a row of a day can still be on
// its way when somebody asks for the day to be packed. So a day that has none is entered as
// well. Nothing names it while it has none, and it goes with its chunk. If a row comes, the
// day is owed a file, as if the row had been there.
func TestADayWithoutARowIsEntered(t *testing.T) {
	for _, comes := range []bool{false, true} {
		t.Run(fmt.Sprintf("a row comes: %v", comes), func(t *testing.T) {
			f := newPackFixture(t)
			f.exec(t, `DELETE FROM context_call_archive WHERE id = $1::uuid`, f.row(t, packDay, 1))
			f.row(t, packDay.AddDate(0, 0, 10), 1)
			_, err := Pack(context.Background(), f.options(testHooks{}), packDay)
			var no *Refusal
			if !errors.As(err, &no) || !strings.HasSuffix(err.Error(), "the table has no rows of 2026-12-10") {
				t.Fatalf("a day without a row: %v", err)
			}
			if s := f.janitor(t, true, record.Policy{}); len(s.OwedDays) != 0 {
				t.Errorf("a day without a row is named: %+v", s.OwedDays)
			}
			if !comes {
				if s := f.janitor(t, true, due(t)["by age"]); s.DaysKept != 0 || s.ChunksDropped != 1 {
					t.Errorf("%+v", s)
				}
				f.nothingPacked(t)
				return
			}
			ids := []string{f.row(t, packDay, 1)}
			for how, p := range due(t) {
				if s := f.janitor(t, true, p); s.DaysKept != 1 || len(s.OwedDays) != 1 || !slices.Equal(f.dayIDs(t), ids) {
					t.Fatalf("%s: %d rows are in the table, %+v", how, len(f.dayIDs(t)), s)
				}
			}
			f.throughAFile(t, due(t)["by age"], ids)
		})
	}
}

// TestTheEntryOfADayEndsWithTheServer: the database holds the entry up, and the server shuts
// down. Whoever asked gets an error, and nothing has begun.
func TestTheEntryOfADayEndsWithTheServer(t *testing.T) {
	ctx := context.Background()
	f := newPackFixture(t)
	f.seed(t, 4)
	tx := must(f.pool.Begin(ctx))
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `LOCK TABLE context_call_archive_cold IN SHARE MODE`); err != nil {
		t.Fatal(err)
	}
	life, shutdown := context.WithCancel(ctx)
	defer shutdown()
	w := &Worker{Argv: []string{filepath.Join(f.dir, "nope")}, Pool: f.pool, Life: life, Watch: &Watch{}}
	asked := make(chan error, 1)
	go func() { _, err := w.Pack(ctx, packDay); asked <- err }()
	until(t, "the entry waits", func() (waits bool) {
		if err := f.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_locks WHERE NOT granted AND relation = 'context_call_archive_cold'::regclass)`).Scan(&waits); err != nil {
			t.Fatal(err)
		}
		return waits
	})
	shutdown()
	select {
	case err := <-asked:
		if !errors.Is(err, context.Canceled) {
			t.Errorf("a shutdown: %v", err)
		}
	case <-time.After(time.Minute):
		t.Fatal("the command outlives the server")
	}
	if err := tx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	f.nothingPacked(t)
}

// TestADayIsWantedBeforeTheLastLook: the janitor has the day's chunk and has not looked into
// the catalog for the last time when somebody asks for the day to be packed. The entry is
// there while the chunk is still held, so the janitor finds it.
func TestADayIsWantedBeforeTheLastLook(t *testing.T) {
	ctx := context.Background()
	f := newPackFixture(t)
	f.seed(t, 4)
	tx := must(f.pool.Begin(ctx))
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `LOCK TABLE `+f.chunkName(t)+` IN ACCESS EXCLUSIVE MODE`); err != nil {
		t.Fatal(err)
	}
	asked := make(chan error, 1)
	go func() {
		owed, err := owe(ctx, f.pool, packDay)
		if err == nil && !owed {
			err = errors.New("the day is owed nothing")
		}
		asked <- err
	}()
	until(t, "the entry is there", func() bool { return slices.Equal(f.catalog(t), []string{"archive p1 g0 packing rows=?"}) })
	if err := tx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-asked; err != nil {
		t.Error(err)
	}
}

// TestADayIsWantedWhileItGoes: the janitor has closed the catalog for its last look, found
// nothing of the day, and drops it, when somebody asks for the day to be packed. The wish
// waits for the janitor, and no entry is made for a day that is not there any more.
func TestADayIsWantedWhileItGoes(t *testing.T) {
	ctx := context.Background()
	f := newPackFixture(t)
	f.seed(t, 4)
	for range 6 { // so often that the database has a plan of its own for the statement
		if owed, err := owe(ctx, f.pool, packDay.AddDate(0, 0, -9)); owed || err != nil {
			t.Fatalf("a day that is not there: %v, %v", owed, err)
		}
	}
	tx := must(f.pool.Begin(ctx))
	defer func() { _ = tx.Rollback(ctx) }()
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := tx.Exec(ctx, sql, args...); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	exec(`LOCK TABLE ` + f.chunkName(t) + ` IN ACCESS EXCLUSIVE MODE`)
	exec(`LOCK TABLE context_call_archive_cold IN SHARE MODE`)
	type answer struct {
		owed bool
		err  error
	}
	asked := make(chan answer, 1)
	go func() { owed, err := owe(ctx, f.pool, packDay); asked <- answer{owed, err} }()
	until(t, "the wish waits for the catalog", func() (waits bool) {
		if err := f.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_locks WHERE NOT granted AND relation = 'context_call_archive_cold'::regclass)`).Scan(&waits); err != nil {
			t.Fatal(err)
		}
		return waits
	})
	exec(`SELECT drop_chunks('context_call_archive', newer_than => $1::timestamptz, older_than => $2::timestamptz)`, packDay, packDay.AddDate(0, 0, 1))
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if a := <-asked; a.owed || a.err != nil {
		t.Errorf("a day that has gone is owed %v, %v", a.owed, a.err)
	}
	f.nothingPacked(t)
}
