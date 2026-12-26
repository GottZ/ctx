//go:build integration

package cold

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/callarchive"
	"github.com/GottZ/ctx/internal/callarchive/record"
)

// janitor is one run of the archive's janitor as ctxd has it: with a directory it
// clears what stopped runs left, and then it drops what is due under p.
func (f *packFixture) janitor(t *testing.T, directory bool, p record.Policy) record.Stats {
	t.Helper()
	o := record.Options{Pool: f.pool, Policy: func() record.Policy { return p }, JanitorEvery: time.Hour}
	if directory {
		o.Tidy = func(ctx context.Context) (map[string]callarchive.KeptFile, error) {
			return Tidy(ctx, f.options(testHooks{}))
		}
		o.DropPacked = func(ctx context.Context, day time.Time) error {
			_, err := Drop(ctx, f.options(testHooks{}), day)
			return err
		}
	}
	rec := record.New(o)
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); rec.Run(ctx) }()
	until(t, "the janitor has run", func() bool { return rec.Stats().LastJanitor != nil })
	stop()
	<-done
	s := rec.Stats()
	if s.JanitorError != "" {
		t.Errorf("the janitor: %s", s.JanitorError)
	}
	return s
}

// due are the settings under which packDay has to leave the table.
func due(t *testing.T) map[string]record.Policy {
	t.Helper()
	days := int(time.Since(packDay)/(24*time.Hour)) - 2
	if days < 1 {
		t.Skip("the day is too young for a retention")
	}
	return map[string]record.Policy{"by age": {RetentionDays: days}, "by size": {MaxBytes: 1}}
}

// throughAFile packs the day again and lets the janitor drop it: its rows ids are in
// a file that the catalog knows then, and in the table no more.
func (f *packFixture) throughAFile(t *testing.T, p record.Policy, ids []string) {
	t.Helper()
	if res := f.pack(t, testHooks{}); res.Rows != int64(len(ids)) || res.AlreadyPacked {
		t.Errorf("packed again: %+v", res)
	}
	f.janitor(t, true, p)
	if got := f.catalog(t); len(got) != 2 || !strings.HasPrefix(got[0], "archive p1 g1 cold") || len(f.dayIDs(t)) != 0 {
		t.Errorf("after the drop: catalog %q, %d rows in the table", got, len(f.dayIDs(t)))
	}
	f.once(t, ids)
}

// TestAFullDumpLosesNoDay (F1 of the review of #922): a dump that has the archive's
// rows, taken while a day was packed, is restored when the day has long been in its
// file alone. The table then has every row of the day, so the file is a leftover, and
// the day is due. One of the two stays, in this run of the janitor and in any later
// one, until the day is in a file again that the catalog knows.
func TestAFullDumpLosesNoDay(t *testing.T) {
	limits := due(t)
	limits["not due"] = record.Policy{}
	for name, p := range limits {
		for _, first := range []bool{true, false} { // whether ctxd starts with the directory
			t.Run(fmt.Sprintf("%s, at once with the directory %v", name, first), func(t *testing.T) {
				f := newPackFixture(t)
				ids := f.seed(t, 12)
				f.row(t, packDay.AddDate(0, 0, 10), 1)
				var dump string
				f.pack(t, testHooks{after: func(n int, _ attempt) error {
					if n == 2 {
						dump = f.dumpDatabase(t, true)
					}
					return nil
				}})
				f.drop(t, testHooks{})
				restores["into an empty schema"](t, f, dump)
				pool, err := pgxpool.New(context.Background(), f.dsn)
				if err != nil {
					t.Fatal(err)
				}
				defer pool.Close()
				f.pool = pool
				if got := f.catalog(t); len(f.dayIDs(t)) != 12 || len(got) != 1 || !strings.HasPrefix(got[0], "archive p1 g0 packing attempt") {
					t.Fatalf("restored: %d rows of the day, catalog %q: not the case of this test", len(f.dayIDs(t)), got)
				}
				for i, directory := range []bool{first, true, true} {
					s := f.janitor(t, directory, p)
					if got := f.dayIDs(t); !slices.Equal(got, ids) {
						t.Fatalf("run %d: %d of 12 rows are in the table, files %q", i+1, len(got), f.files(t))
					}
					if want := map[bool]int{true: 1}[name != "not due"]; s.DaysKept != want {
						t.Errorf("run %d: %d days kept, want %d", i+1, s.DaysKept, want)
					}
				}
				if got := f.files(t); len(got) != 0 {
					t.Errorf("the table has every row of the files %q", got)
				}
				// It gets due later.
				for how, p := range due(t) {
					if s := f.janitor(t, true, p); len(f.dayIDs(t)) != 12 || s.DaysKept != 1 {
						t.Fatalf("due later %s: %d of 12 rows are in the table, %+v", how, len(f.dayIDs(t)), s)
					}
				}
				f.throughAFile(t, due(t)["by age"], ids)
			})
		}
	}
}

// TestADayWithAFileThatStays (F4 of the review of #922): the finished file of a
// stopped run stays, because a row of it is nowhere else. The day has rows that the
// file has not, so it stays in the table as well, whether ctxd has the directory or
// not. Once somebody has removed the file, the day is one to pack again.
func TestADayWithAFileThatStays(t *testing.T) {
	for name, p := range due(t) {
		t.Run(name, func(t *testing.T) {
			f := newPackFixture(t)
			f.seed(t, 12)
			f.row(t, packDay.AddDate(0, 0, 10), 1)
			h := testHooks{after: func(n int, _ attempt) error { return map[bool]error{true: errDisk}[n == 5] }, disk: func(d disk) disk { return keeping{d} }}
			if _, err := Pack(context.Background(), f.options(h), packDay); err == nil {
				t.Fatal("the run did not stop")
			}
			f.exec(t, `DELETE FROM context_call_archive WHERE id = $1::uuid`, f.dayIDs(t)[0])
			f.row(t, packDay.Add(23*time.Hour), 1)
			ids, files := f.dayIDs(t), f.files(t)
			for i, directory := range []bool{true, false, true} {
				s := f.janitor(t, directory, p)
				if got := f.dayIDs(t); !slices.Equal(got, ids) || !slices.Equal(f.files(t), files) || s.DaysKept != 1 {
					t.Fatalf("run %d: %d of %d rows are in the table, files %q of %q, %+v", i+1, len(got), len(ids), f.files(t), files, s)
				}
				// To pack it again is refused as long as the file is there, and the status says so.
				if why := s.KeptDays[0].Reason; directory && (!strings.Contains(why, files[0]) || !strings.Contains(why, "nowhere else")) || !directory && !strings.Contains(why, "no archive.cold_dir") {
					t.Errorf("run %d: the day stays because %q", i+1, why)
				}
			}
			for _, name := range files {
				if err := os.Remove(filepath.Join(f.dir, name)); err != nil {
					t.Fatal(err)
				}
			}
			f.janitor(t, true, p)
			if got := f.dayIDs(t); !slices.Equal(got, ids) {
				t.Fatalf("after the file was removed: %d of %d rows are in the table", len(got), len(ids))
			}
			f.throughAFile(t, p, ids)
		})
	}
}

// TestADayStaysOwed: a day whose packing was stopped is owed a file until it has one.
// A run that takes it up again and fails, or is stopped in its turn, changes nothing
// about that, and one that fails with a day nobody had begun leaves no trace.
func TestADayStaysOwed(t *testing.T) {
	ctx := context.Background()
	fails := func(at int) testHooks {
		return testHooks{after: func(n int, _ attempt) error { return map[bool]error{true: errDisk}[n == at] }}
	}
	for at := range 6 {
		t.Run(fmt.Sprintf("step %d", at), func(t *testing.T) {
			f := newPackFixture(t)
			ids := f.seed(t, 12)
			f.row(t, packDay.AddDate(0, 0, 10), 1)
			if _, err := Pack(ctx, f.options(fails(at)), packDay); err == nil {
				t.Fatal("the run did not fail")
			}
			f.nothingPacked(t)

			h := fails(1)
			h.disk = func(d disk) disk { return keeping{d} }
			if _, err := Pack(ctx, f.options(h), packDay); err == nil {
				t.Fatal("the run did not stop")
			}
			owed := []string{"archive p1 g0 packing rows=?"}
			if _, err := Pack(ctx, f.options(fails(at)), packDay); err == nil {
				t.Fatal("the run did not fail")
			}
			if got := f.catalog(t); !slices.Equal(got, owed) {
				t.Errorf("a run that failed over it: catalog %q", got)
			}
			f.child(t, at).kill()
			until(t, "the dead run's lock is free", func() bool { return f.runLockFree(t) })
			for how, p := range due(t) {
				for _, directory := range []bool{false, true} {
					if s := f.janitor(t, directory, p); s.DaysKept != 1 || !slices.Equal(f.dayIDs(t), ids) {
						t.Fatalf("%s, with the directory %v: %d of 12 rows are in the table, %+v", how, directory, len(f.dayIDs(t)), s)
					}
				}
			}
			if got := f.catalog(t); !slices.Equal(got, owed) || len(f.files(t)) != 0 {
				t.Errorf("catalog %q, files %q", got, f.files(t))
			}
			f.throughAFile(t, due(t)["by age"], ids)
		})
	}
}

// TestAnOwedDayThatIsDeleted: when deletions have taken every row of it, nothing is
// owed any more, and the day goes with its entry.
func TestAnOwedDayThatIsDeleted(t *testing.T) {
	f := newPackFixture(t)
	f.seed(t, 12)
	f.row(t, packDay.AddDate(0, 0, 10), 1)
	f.child(t, 3).kill()
	until(t, "the dead run's lock is free", func() bool { return f.runLockFree(t) })
	for _, scope := range []string{"pk-a", "pk-b", "pk-gone"} {
		f.clear(t, scope)
	}
	f.row(t, packDay.AddDate(0, 0, 11), 1)
	p := due(t)["by age"]
	if s := f.janitor(t, true, p); s.DaysKept != 0 {
		t.Errorf("%+v", s)
	}
	f.nothingPacked(t)
}

// TestADayIsNeverBare: a deletion makes a packing begin anew. Between the two attempts
// the catalog has the day as one to pack, so no janitor finds one that nobody packs; and
// a run that gives up at last leaves nothing of that.
func TestADayIsNeverBare(t *testing.T) {
	f := newPackFixture(t)
	f.seed(t, 12)
	f.exec(t, `CREATE TABLE bare (n int)`)
	f.exec(t, `CREATE FUNCTION bare() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN
	  IF NOT EXISTS (SELECT 1 FROM context_call_archive_cold) THEN INSERT INTO bare VALUES (1); END IF; RETURN NULL; END $$`)
	f.exec(t, `CREATE CONSTRAINT TRIGGER bare AFTER DELETE ON context_call_archive_cold DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION bare()`)
	bare := func() (n int) {
		t.Helper()
		if err := f.pool.QueryRow(context.Background(), `SELECT count(*) FROM bare`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	once := true
	res := f.pack(t, testHooks{after: func(n int, _ attempt) error {
		if n == 4 && once {
			once = false
			f.clear(t, "pk-b")
		}
		return nil
	}})
	if n := bare(); n != 0 || res.Run.Attempts != 2 {
		t.Errorf("%d times the catalog had nothing of the day at a COMMIT, in %d attempts", n, res.Run.Attempts)
	}
	f.packed(t, res, nil)

	f.exec(t, `DELETE FROM context_call_archive_copies`)
	f.exec(t, `DELETE FROM context_call_archive_cold`)
	f.exec(t, `DELETE FROM bare`)
	for _, name := range f.files(t) {
		if err := os.Remove(filepath.Join(f.dir, name)); err != nil {
			t.Fatal(err)
		}
	}
	changing := testHooks{after: func(n int, _ attempt) error {
		if n == 4 {
			f.exec(t, `UPDATE context_call_archive SET pipeline = pipeline || 'x' WHERE created_at = $1`, packDay)
		}
		return nil
	}}
	_, err := Pack(context.Background(), f.options(changing), packDay)
	if n := bare(); err == nil || !strings.Contains(err.Error(), "keep changing") || n != 1 {
		t.Errorf("a day that is given up: %v, %d times nothing, want once, at the end", err, n)
	}
	f.nothingPacked(t)

	// One that was owed a file before is so afterwards.
	f.exec(t, `INSERT INTO context_call_archive_cold (id, range_start, range_end, state) VALUES (gen_random_uuid(), $1, $2, 'packing')`, packDay, packDay.AddDate(0, 0, 1))
	_, err = Pack(context.Background(), f.options(changing), packDay)
	if n := bare(); err == nil || n != 1 || !slices.Equal(f.catalog(t), []string{"archive p1 g0 packing rows=?"}) {
		t.Errorf("an owed day that is given up: %v, %d times nothing, catalog %q", err, n-1, f.catalog(t))
	}
}

// TestAStoppedPackingBetweenTwoAttempts (L4 of the review of #924): a deletion made the
// packing begin anew, and it ends before it has: it is told to stop, or the database
// fails it. It says so, and a day that was owed nothing before is owed nothing now; one
// that was, is.
func TestAStoppedPackingBetweenTwoAttempts(t *testing.T) {
	const owes = `INSERT INTO context_call_archive_cold (id, range_start, range_end, state) VALUES (gen_random_uuid(), $1, $2, 'packing')`
	for _, how := range []string{"told to stop", "a failure"} {
		for _, owed := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, owed before %v", how, owed), func(t *testing.T) {
				f := newPackFixture(t)
				f.seed(t, 12)
				if owed {
					f.exec(t, owes, packDay, packDay.AddDate(0, 0, 1))
				}
				// It acts on the entry that the first attempt leaves, once that is committed.
				ctx, stop := context.WithCancel(context.Background())
				defer stop()
				f.exec(t, `CREATE TABLE left_behind (n int)`)
				f.exec(t, `CREATE FUNCTION refuses() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN
				  IF NEW.attempt IS NOT NULL AND EXISTS (SELECT 1 FROM left_behind) THEN RAISE EXCEPTION 'the disk of the database is full'; END IF; RETURN NEW; END $$`)
				f.exec(t, `CREATE TRIGGER refuses BEFORE INSERT ON context_call_archive_cold FOR EACH ROW EXECUTE FUNCTION refuses()`)
				written := false
				o := f.options(testHooks{after: func(n int, _ attempt) error {
					if n == 5 { // what comes next finds the day changed, and removes the files
						f.clear(t, "pk-b")
						if how == "a failure" {
							f.exec(t, `INSERT INTO left_behind VALUES (1)`)
						}
						written = true
					}
					return nil
				}, disk: func(d disk) disk {
					return stops{d, func() {
						if written && how == "told to stop" {
							stop()
						}
					}}
				}})
				_, err := Pack(ctx, o, packDay)
				if err == nil || strings.Contains(err.Error(), "still there") {
					t.Fatalf("the run: %v", err)
				}
				want := []string(nil)
				if owed {
					want = []string{"archive p1 g0 packing rows=?"}
				}
				if got := f.catalog(t); !slices.Equal(got, want) || len(f.files(t)) != 0 {
					t.Errorf("after %v: catalog %q, files %q, want %q", err, got, f.files(t), want)
				}
			})
		}
	}
}

// TestAStoppedPackingTakesBackItsOwnEntryAlone: a run has lost its lock in its second
// attempt, and another instance has cleared that one: the day is owed a file. The first
// run ends with its error then, and that entry is not the one it had left.
func TestAStoppedPackingTakesBackItsOwnEntryAlone(t *testing.T) {
	ctx := context.Background()
	f := newPackFixture(t)
	f.seed(t, 12)
	other := must(pgxpool.New(ctx, f.dsn))
	defer other.Close()
	round := 0
	_, err := Pack(ctx, f.options(testHooks{after: func(n int, _ attempt) error {
		switch {
		case n == 1:
			if round++; round == 2 {
				f.loseTheLock(t)
				o := f.options(testHooks{})
				o.Pool = other
				if _, err := Tidy(ctx, o); err != nil {
					t.Error(err)
				}
			}
		case n == 5 && round == 1:
			f.clear(t, "pk-b")
		}
		return nil
	}}), packDay)
	if got := f.catalog(t); err == nil || round != 2 || !slices.Equal(got, []string{"archive p1 g0 packing rows=?"}) {
		t.Errorf("after %v in round %d: catalog %q", err, round, got)
	}
}

// stops is a disk that says when a file is removed.
type stops struct {
	disk
	removed func()
}

func (s stops) Remove(name string) error {
	defer s.removed()
	return s.disk.Remove(name)
}

// TestTidyNamesWhatStaysBesideAFailure: one attempt cannot be cleared, and the file of
// another stays for its rows. The failure does not hide the second.
func TestTidyNamesWhatStaysBesideAFailure(t *testing.T) {
	ctx := context.Background()
	f := newPackFixture(t)
	f.seed(t, 12)
	var stopped attempt
	stuck := testHooks{after: func(n int, a attempt) error { stopped = a; return map[bool]error{true: errDisk}[n == 5] }, disk: func(d disk) disk { return keeping{d} }}
	if _, err := Pack(ctx, f.options(stuck), packDay); err == nil {
		t.Fatal("the run did not stop")
	}
	kept := stopped.id
	f.exec(t, `DELETE FROM context_call_archive WHERE id = $1::uuid`, f.dayIDs(t)[0])
	if _, err := Pack(ctx, f.options(stuck), packDay.AddDate(0, 0, 1)); err == nil {
		t.Fatal("the run did not stop")
	}
	got, err := Tidy(ctx, f.options(testHooks{disk: stuck.disk}))
	if k, ok := got[kept]; err == nil || len(got) != 1 || !ok || k.RowsOnlyHere == nil || *k.RowsOnlyHere != 1 {
		t.Errorf("%v, %v, want the file of attempt %s beside an error", got, err, kept)
	}
}

// TestClearingSaysWhatIsLeftToDo (M2 of the review of #924): a run was killed, and what
// it left is cleared. The day stays for good now, nothing packs it by itself, and the
// one that cleared it warns of that with the command. Not when it packs that day next,
// or nothing is left of the day.
func TestClearingSaysWhatIsLeftToDo(t *testing.T) {
	ctx := context.Background()
	const warns = `call-archive-offload '' '{\"day\":\"2026-12-10\",\"drop\":false}'`
	other := packDay.AddDate(0, 0, 10)
	for name, c := range map[string]struct {
		clear func(f *packFixture) error
		want  int
	}{
		"before the janitor": {func(f *packFixture) error { _, err := Tidy(ctx, f.options(testHooks{})); return err }, 1},
		"another day":        {func(f *packFixture) error { _, err := Pack(ctx, f.options(testHooks{}), other); return err }, 1},
		"the day itself":     {func(f *packFixture) error { _, err := Pack(ctx, f.options(testHooks{}), packDay); return err }, 0},
		"a day without a row": {func(f *packFixture) error {
			if _, err := f.pool.Exec(ctx, `DELETE FROM context_call_archive WHERE created_at < $1`, other); err != nil {
				return err
			}
			_, err := Tidy(ctx, f.options(testHooks{}))
			return err
		}, 0},
	} {
		t.Run(name, func(t *testing.T) {
			f := newPackFixture(t)
			f.seed(t, 12)
			f.row(t, other, 1)
			f.child(t, 2).kill()
			until(t, "the dead run's lock is free", func() bool { return f.runLockFree(t) })
			log := logged(t)
			if err := c.clear(f); err != nil {
				t.Fatal(err)
			}
			n := 0
			for line := range strings.Lines(log.String()) {
				if strings.Contains(line, "level=WARN") && strings.Contains(line, warns) {
					n++
				}
			}
			if n != c.want || strings.Count(log.String(), "a stopped packing attempt was cleared") != 1 {
				t.Errorf("%d warnings, want %d:\n%s", n, c.want, log.String())
			}
		})
	}
}

// TestClearingLooksAtTheDayAlone: the day after a cleared one is owed a file, the cleared
// one has no row. Where the clocks go back the day of the server's zone has 25 hours.
func TestClearingLooksAtTheDayAlone(t *testing.T) {
	berlin, err := time.LoadLocation("Europe/Berlin")
	if err != nil {
		t.Skip(err)
	}
	f := newPackFixture(t)
	day := time.Date(2026, 10, 25, 0, 0, 0, 0, time.UTC)
	f.exec(t, `INSERT INTO context_call_archive_cold (id, range_start, range_end, state) VALUES (gen_random_uuid(), $1, $2, 'packing')`, day.AddDate(0, 0, 1), day.AddDate(0, 0, 2))
	f.row(t, day.AddDate(0, 0, 1), 1)
	log := logged(t)
	(&run{Options: f.options(testHooks{})}).cleared(context.Background(), attempt{id: newID(), start: day.In(berlin), part: 1}, false)
	if strings.Contains(log.String(), "level=WARN") || !strings.Contains(log.String(), "day=2026-10-25") {
		t.Errorf("%s", log.String())
	}
}

// waits is a disk whose first look for room waits: a run has asked the table for the
// day then, and has not entered it.
type waits struct {
	disk
	there chan<- struct{}
	goOn  <-chan struct{}
}

func (w waits) Free() (uint64, bool, error) {
	w.there <- struct{}{}
	<-w.goOn
	return w.disk.Free()
}

// TestADayIsPackedThoughItsDropWaits (L1 of the review of #924): a day that nobody
// packed is due, and the janitor waits for a reader of it. A packing run enters the day
// meanwhile. The janitor leaves it, and the run comes to its file.
func TestADayIsPackedThoughItsDropWaits(t *testing.T) {
	ctx := context.Background()
	f := newPackFixture(t)
	ids := f.seed(t, 12)
	f.row(t, packDay.AddDate(0, 0, 10), 1)
	there, goOn, entered := make(chan struct{}), make(chan struct{}), make(chan struct{})
	packed := make(chan error, 1)
	go func() {
		_, err := Pack(ctx, f.options(testHooks{disk: func(d disk) disk { return waits{d, there, goOn} }, after: func(n int, _ attempt) error {
			if n == 1 {
				close(entered)
			}
			return nil
		}}), packDay)
		packed <- err
	}()
	select {
	case <-there:
	case err := <-packed:
		t.Fatalf("the run did not come to the day: %v", err)
	}
	reader := must(f.pool.Begin(ctx))
	defer func() { _ = reader.Rollback(ctx) }()
	if _, err := reader.Exec(ctx, `LOCK TABLE `+f.chunkName(t)+` IN ACCESS SHARE MODE`); err != nil {
		t.Fatal(err)
	}
	dropped := make(chan struct{})
	go func() { defer close(dropped); f.janitor(t, false, due(t)["by age"]) }()
	until(t, "the drop waits", func() (some bool) {
		if err := f.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_locks WHERE mode = 'AccessExclusiveLock' AND NOT granted AND database = (SELECT oid FROM pg_database WHERE datname = current_database()))`).Scan(&some); err != nil {
			t.Fatal(err)
		}
		return some
	})
	close(goOn)
	<-entered
	if err := reader.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	<-dropped
	if err := <-packed; err != nil {
		t.Error(err)
	}
	if got := f.dayIDs(t); !slices.Equal(got, ids) || len(f.files(t)) != 2 {
		t.Errorf("%d of 12 rows are in the table, files %q", len(got), f.files(t))
	}
}
