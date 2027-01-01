//go:build integration

package cold

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/callarchive/record"
	"github.com/GottZ/ctx/internal/store"
)

// start is the first run of a server that has the directory, up to its janitor: the catalog
// gets the directory, and then it is opened.
func (f *packFixture) start(t *testing.T, dir string) error {
	t.Helper()
	if err := store.IntendArchiveStore(context.Background(), f.pool, dir); err != nil {
		t.Fatal(err)
	}
	o := f.options(testHooks{top: f.top})
	o.Dir, o.first = dir, true
	_, err := Tidy(context.Background(), o)
	return err
}

// top says that a disk is mounted at dir: the directory f.disk is there (swap).
func (f *packFixture) top(dir string) (top, folder bool) {
	there, err := os.Stat(dir)
	top = err == nil && f.disk != nil && os.SameFile(there, f.disk)
	return top, !top
}

// aDisk makes a directory beside dir that counts as a disk, for swap to mount it.
func (f *packFixture) aDisk(t *testing.T) string {
	t.Helper()
	disk := subdir(t, filepath.Dir(f.dir), filepath.Base(f.dir)+"-disk")
	t.Cleanup(func() { _ = os.RemoveAll(disk) })
	var err error
	if f.disk, err = os.Stat(disk); err != nil {
		t.Fatal(err)
	}
	return disk
}

// names are those of everything in the directory, the marker too.
func (f *packFixture) names(t *testing.T) (names []string) {
	t.Helper()
	entries, err := os.ReadDir(f.dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

// refused: err is a refusal that says what is in says.
func refused(t *testing.T, when string, err error, says ...string) {
	t.Helper()
	var no *Refusal
	if !errors.As(err, &no) {
		t.Fatalf("%s: %v", when, err)
	}
	for _, what := range says {
		if !strings.Contains(no.Reason, what) {
			t.Fatalf("%s: %v, want %q", when, err, what)
		}
	}
}

// What a refusal says to do: restart, for a place that gives way then; use another path, for
// one that does not; have back what gives way to nothing; and see where its files are. What was
// at the same path before, as the folder below a disk, is not to keep the marker after a copy.
const (
	restartHelps = "it takes the place of that one when ctxd is started with it"
	anotherPath  = "make an empty directory in it, of mode 0700, and start ctxd with that one"
	staysThere   = "it gives way to no other, because it was a disk, ctxd cannot tell whether it was one, or it has been opened at another path since: have it back, or, if this one is right, copy ctxarc-store.json from there into this one"
	whereFiles   = "The archive's files are there, another directory that was at this path before: have it back, or, if this is where they belong, copy everything that it holds, ctxarc-store.json included, into this one while ctxd is stopped" + removeThere
	removeThere  = ", check the copy, and remove what was copied from there, ctxarc-store.json included, before ctxd starts: with its marker ctxd takes that directory for the place whenever it is at this path again, as when a disk is missing"
)

// rows are the ids of a query.
func (f *packFixture) ids(t *testing.T, sql string, args ...any) []string {
	t.Helper()
	found, err := f.pool.Query(context.Background(), sql, args...)
	if err != nil {
		t.Fatal(err)
	}
	ids, err := pgx.CollectRows(found, pgx.RowTo[string])
	if err != nil {
		t.Fatal(err)
	}
	return ids
}

// places are the entries of the directories that are not retired: what each is, and where.
func (f *packFixture) places(t *testing.T) []string {
	t.Helper()
	return f.ids(t, `SELECT CASE WHEN `+store.IntendedStore("s")+` THEN 'wanted ' ELSE 'place ' END || s.place FROM context_call_archive_stores s WHERE s.retired_at IS NULL ORDER BY 1`)
}

// swap exchanges the directories a and b, as mounting a disk over one does.
func swap(t *testing.T, a, b string) {
	t.Helper()
	if err := errors.Join(os.Rename(a, a+".swap"), os.Rename(b, a), os.Rename(a+".swap", b)); err != nil {
		t.Fatal(err)
	}
}

func subdir(t *testing.T, dir, name string) string {
	t.Helper()
	sub := filepath.Join(dir, name)
	if err := os.Mkdir(sub, 0o700); err != nil {
		t.Fatal(err)
	}
	return sub
}

// TestADirectoryThatNeverOpenedKeepsTheDays (#698, W1b): a ctxd was started once with a
// directory that nothing can open, and is gone, or has the setting no more. An instance without a
// directory keeps the days all the same, and says how to take the word back. That works, for as
// long as no ctxd is started with it again; and the first directory that can be opened
// takes the place of every one that could not.
func TestADirectoryThatNeverOpenedKeepsTheDays(t *testing.T) {
	ctx := context.Background()
	for name, p := range due(t) {
		t.Run(name, func(t *testing.T) {
			f := newPackFixture(t)
			f.seed(t, 4)
			f.alone(t)
			table := f.table(t)
			typo := filepath.Join(f.dir, "nope") // there is none
			keeps := func(when, dir string) {
				t.Helper()
				s := f.janitor(t, false, p)
				if s.DaysKept != 1 || s.ChunksDropped != 0 || f.table(t) != table {
					t.Fatalf("%s: %+v", when, s)
				}
				if why := s.KeptDays[0].Reason; !strings.Contains(why, "nothing could open that directory yet") || !strings.Contains(why, store.RetireCommand(dir)) || !strings.Contains(why, store.PackCommand(packDay)) {
					t.Errorf("%s: %s", when, why)
				}
			}
			for range 2 {
				if err := f.start(t, typo); err == nil {
					t.Fatal("it was opened")
				}
			}
			if got := f.places(t); !slices.Equal(got, []string{"wanted " + typo}) {
				t.Fatalf("%q", got)
			}
			keeps("after the start", typo)
			if _, err := store.RetireArchiveStore(ctx, f.pool, typo); err != nil {
				t.Fatalf("the command of the reason: %v", err)
			}
			if err := f.start(t, typo); err == nil || !slices.Equal(f.places(t), []string{"wanted " + typo}) {
				t.Fatalf("started with it again: %v, %q", err, f.places(t))
			}
			keeps("started with it again", typo)

			// The path is repaired, beside another ctxd that has a directory (first is not set).
			// Nothing is left of the wrong one.
			if err := store.IntendArchiveStore(ctx, f.pool, f.dir); err != nil {
				t.Fatal(err)
			}
			if _, err := Tidy(ctx, f.options(testHooks{})); err != nil || !slices.Equal(f.places(t), []string{"place " + f.dir}) {
				t.Fatalf("the right one: %v, %q", err, f.places(t))
			}
			if s := f.janitor(t, false, p); s.DaysKept != 1 || f.table(t) != table || !strings.Contains(s.KeptDays[0].Reason, "the catalog knows "+f.dir) {
				t.Errorf("with a place: %+v", s)
			}
			// While there is a place, no other directory is entered: the place keeps the days.
			if err := f.start(t, typo); err == nil || !slices.Equal(f.places(t), []string{"place " + f.dir}) {
				t.Errorf("beside a place: %v, %q", err, f.places(t))
			}
			if _, err := store.RetireArchiveStore(ctx, f.pool, f.dir); err != nil {
				t.Fatal(err)
			}
			// Started with it all the same: it is refused, and keeps the days until it is taken back.
			if err := f.start(t, f.dir); err == nil || !strings.Contains(err.Error(), "the catalog has retired") || !slices.Equal(f.places(t), []string{"wanted " + f.dir}) {
				t.Fatalf("a retired place: %v, %q", err, f.places(t))
			}
			keeps("started with a retired place", f.dir)
			if _, err := store.RetireArchiveStore(ctx, f.pool, f.dir); err != nil {
				t.Fatal(err)
			}
			if s := f.janitor(t, false, p); s.DaysKept != 0 || s.ChunksDropped != 1 {
				t.Errorf("retired: %+v", s)
			}
		})
	}
}

// TestADirectoryIsWantedWhileADayGoes: a janitor without a directory has listed a day that
// is due, and waits for a reader of it, when a ctxd is started that has one. The day stays.
func TestADirectoryIsWantedWhileADayGoes(t *testing.T) {
	ctx := context.Background()
	f := newPackFixture(t)
	f.seed(t, 4)
	f.alone(t)
	table := f.table(t)
	tx, err := f.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	chunk := f.chunkName(t)
	if _, err := tx.Exec(ctx, `LOCK TABLE `+chunk+` IN ACCESS SHARE MODE`); err != nil {
		t.Fatal(err)
	}
	done := make(chan record.Stats, 1)
	go func() { done <- f.janitor(t, false, due(t)["by age"]) }()
	until(t, "the janitor waits for the day", func() (waits bool) {
		if err := f.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_locks WHERE NOT granted AND relation = $1::text::regclass)`, chunk).Scan(&waits); err != nil {
			t.Fatal(err)
		}
		return waits
	})
	if err := store.IntendArchiveStore(ctx, f.pool, "/nowhere"); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if s := <-done; s.DaysKept != 1 || f.table(t) != table {
		t.Errorf("%+v", s)
	}
}

// TestADayWaitsForADirectoryThatIsBeingEntered: the entry of a directory is written and not
// committed when a janitor without one comes to the last look before a day goes. It waits
// for that entry, and the day stays.
func TestADayWaitsForADirectoryThatIsBeingEntered(t *testing.T) {
	ctx := context.Background()
	f := newPackFixture(t)
	f.seed(t, 4)
	f.alone(t)
	table := f.table(t)
	if err := store.IntendArchiveStore(ctx, f.pool, "/nowhere"); err != nil {
		t.Fatal(err)
	}
	f.exec(t, `UPDATE context_call_archive_stores SET retired_at = now()`)
	tx := must(f.pool.Begin(ctx))
	defer func() { _ = tx.Rollback(ctx) }()
	must(tx.Exec(ctx, `UPDATE context_call_archive_stores SET retired_at = NULL`))
	done := make(chan record.Stats, 1)
	go func() { done <- f.janitor(t, false, due(t)["by age"]) }()
	until(t, "the janitor waits for the entry, or is done", func() bool {
		return len(done) > 0 || len(f.ids(t, `SELECT pid::text FROM pg_locks WHERE NOT granted AND relation = 'context_call_archive_stores'::regclass`)) > 0
	})
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if s := <-done; s.DaysKept != 1 || f.table(t) != table {
		t.Errorf("%+v", s)
	}
}

// TestTheEntryWaitsNoLongerThanADrop: ctxd enters its directory before it serves, so a lock
// that somebody holds on the places does not hold up the start for good.
func TestTheEntryWaitsNoLongerThanADrop(t *testing.T) {
	ctx, stop := context.WithTimeout(context.Background(), 4*record.LockWait)
	defer stop()
	f := newPackFixture(t)
	tx := must(f.pool.Begin(ctx))
	defer func() { _ = tx.Rollback(context.Background()) }()
	must(tx.Exec(ctx, `LOCK TABLE context_call_archive_stores IN ROW EXCLUSIVE MODE`))
	if err := store.IntendArchiveStore(ctx, f.pool, "/nowhere"); !record.Waited(err) {
		t.Errorf("behind somebody who holds the places: %v", err)
	}
}

// TestADirectoryIsWantedWhileThePlaceIsRetired: the place is being retired when a ctxd is
// started with a directory. That one waits for it, and the days have it to stay for.
func TestADirectoryIsWantedWhileThePlaceIsRetired(t *testing.T) {
	ctx := context.Background()
	f := newPackFixture(t)
	if err := f.start(t, f.dir); err != nil {
		t.Fatal(err)
	}
	tx, err := f.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `UPDATE context_call_archive_stores SET retired_at = now()`); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- store.IntendArchiveStore(ctx, f.pool, "/nowhere") }()
	select {
	case err := <-done:
		t.Fatalf("it did not wait: %v", err)
	case <-time.After(record.LockWait / 10):
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil || !slices.Equal(f.places(t), []string{"wanted /nowhere"}) {
		t.Errorf("%v, %q", err, f.places(t))
	}
}

// beforeStatement calls do before its connection runs the statement n, counted from 1.
type beforeStatement struct {
	n  int
	do func(sql string)
}

func (b *beforeStatement) TraceQueryStart(ctx context.Context, _ *pgx.Conn, q pgx.TraceQueryStartData) context.Context {
	if b.n--; b.n == 0 {
		b.do(q.SQL)
	}
	return ctx
}

func (*beforeStatement) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

// TestACtxdIsStartedWhileThePlaceIsRetired (#698): whichever statement of the retirement comes
// next when a ctxd with a directory is started, the retirement sees that one and is refused,
// or the directory is entered once the place is retired. So the day stays in the table, also
// when that ctxd has ended before its janitor ran.
func TestACtxdIsStartedWhileThePlaceIsRetired(t *testing.T) {
	ctx := context.Background()
	for name, c := range map[string]struct {
		place   bool // what is retired is a place for files, not a directory that nothing could open
		another bool // the ctxd is started with another directory
	}{
		"a place":                                  {place: true},
		"a place, and another directory":           {place: true, another: true},
		"a directory that nothing could ever open": {},
	} {
		t.Run(name, func(t *testing.T) {
			f := newPackFixture(t)
			f.seed(t, 4)
			f.alone(t)
			table := f.table(t)
			known, dir := "/nowhere", "/nowhere"
			if c.place {
				known = f.dir
			}
			if c.place && !c.another {
				dir = f.dir
			}
			seen, entered := 0, 0
			for n := 1; ; n++ {
				f.exec(t, `DELETE FROM context_call_archive_stores`)
				if err := store.IntendArchiveStore(ctx, f.pool, known); err != nil {
					t.Fatal(err)
				}
				if c.place {
					if _, err := Tidy(ctx, f.options(testHooks{})); err != nil {
						t.Fatal(err)
					}
				}
				want := f.places(t)
				next, end, started := "", func() {}, make(chan error, 1)
				cfg := f.pool.Config()
				cfg.ConnConfig.Tracer = &beforeStatement{n: n, do: func(sql string) {
					next, end = sql, f.called(t, "ctxd dBCD2345 v218 env=")
					go func() { started <- store.IntendArchiveStore(ctx, f.pool, dir) }()
					until(t, "the start is over, or waits for the retirement", func() bool {
						return len(started) > 0 || len(f.ids(t, `SELECT pid::text FROM pg_locks WHERE NOT granted AND relation = 'context_call_archive_stores'::regclass AND database = (SELECT oid FROM pg_database WHERE datname = current_database())`)) > 0
					})
				}}
				pool := must(pgxpool.NewWithConfig(ctx, cfg))
				_, err := store.RetireArchiveStore(ctx, pool, known)
				pool.Close()
				if next == "" { // it has no statement n
					break
				}
				if err := <-started; err != nil {
					t.Fatalf("a start before %q: %v", next, err)
				}
				var used *store.StoreInUseError
				switch {
				case err == nil:
					entered++
					want = []string{"wanted " + dir}
				case errors.As(err, &used) && len(used.Use.Instances) == 1 && strings.HasPrefix(used.Use.Instances[0], "ctxd dBCD2345 "):
					seen++
				default:
					t.Fatalf("a start before %q: %v", next, err)
				}
				if places := f.places(t); !slices.Equal(places, want) {
					t.Errorf("a start before %q: the retirement says %v, and the catalog knows %q, want %q", next, err, places, want)
				}
				end()
				until(t, "that ctxd has ended", func() bool {
					return len(f.ids(t, `SELECT pid::text FROM pg_stat_activity WHERE datname = current_database() AND application_name LIKE 'ctxd %'`)) == 0
				})
				if s := f.janitor(t, false, due(t)["by age"]); s.DaysKept != 1 || f.table(t) != table {
					t.Fatalf("a start before %q: the day is gone: %+v", next, s)
				}
			}
			if seen == 0 || entered == 0 {
				t.Errorf("%d starts were seen, and %d entered their directory", seen, entered)
			}
		})
	}
}

// TestTheRetirementWaitsNoLongerThanADrop: it has the run lock while it waits for the places,
// and no day is packed in that time.
func TestTheRetirementWaitsNoLongerThanADrop(t *testing.T) {
	f := newPackFixture(t)
	ctx, stop := context.WithTimeout(context.Background(), 4*record.LockWait)
	defer stop()
	if err := store.IntendArchiveStore(ctx, f.pool, "/nowhere"); err != nil {
		t.Fatal(err)
	}
	tx := must(f.pool.Begin(ctx))
	defer func() { _ = tx.Rollback(context.Background()) }()
	must(tx.Exec(ctx, `LOCK TABLE context_call_archive_stores IN ROW EXCLUSIVE MODE`))
	if _, err := store.RetireArchiveStore(ctx, f.pool, "/nowhere"); !record.Waited(err) || f.retired(t) != 0 {
		t.Errorf("behind somebody who holds the places: %v, %d retired", err, f.retired(t))
	}
}

// TestAWantedDirectoryIsNoPlace: nothing takes a directory that nothing could open for one
// that has files. The attempt that began since it was entered is in the place before it, and
// neither the report nor the check of the files asks for it.
func TestAWantedDirectoryIsNoPlace(t *testing.T) {
	ctx := context.Background()
	f := newPackFixture(t)
	f.seed(t, 4)
	a := f.stopped(t)
	f.exec(t, `UPDATE context_call_archive_stores SET retired_at = now()`) // by hand: the command refuses it
	if err := store.IntendArchiveStore(ctx, f.pool, "/nowhere"); err != nil {
		t.Fatal(err)
	}
	f.exec(t, `UPDATE context_call_archive_cold SET created_at = now()`)
	if c, err := Check(ctx, f.options(testHooks{}), nil); err == nil && c.File != "" {
		t.Errorf("a file was checked: %+v", c)
	}
	if _, err := store.RetireArchiveStore(ctx, f.pool, "/nowhere"); err != nil {
		t.Errorf("the attempt is taken to be there: %v", err)
	}
	other := subdir(t, f.dir, "other")
	o := f.options(testHooks{})
	o.Dir, o.first = other, true
	kept, err := Tidy(ctx, o)
	if err != nil || kept[a.id].Retired != f.dir {
		t.Errorf("the attempt is in %s: %v, %+v", f.dir, err, kept)
	}
}

// TestAPlaceWithoutAFileGivesWay (#698, W1b, L3): at the first start the disk is not mounted,
// and the empty directory below it becomes the place. Once the disk is there, a run that
// is to write a file refuses it, and the next start takes it. Whichever of the two is
// there at a start is taken, as long as neither ever had a file. With a file nothing
// gives way any more, and a directory of another database is never taken.
func TestAPlaceWithoutAFileGivesWay(t *testing.T) {
	ctx := context.Background()
	f := newPackFixture(t)
	f.seed(t, 4)
	disk := f.aDisk(t)
	place := func(when string) string {
		t.Helper()
		ids := f.ids(t, `SELECT id::text FROM context_call_archive_stores`)
		b, err := os.ReadFile(filepath.Join(f.dir, markerName))
		var m marker
		if err := errors.Join(err, json.Unmarshal(b, &m)); err != nil {
			t.Fatal(when, err)
		}
		if len(ids) != 1 || ids[0] != m.ID {
			t.Fatalf("%s: the catalog has %q, the directory is %s", when, ids, m.ID)
		}
		return m.ID
	}
	pack := func() error { _, err := Pack(ctx, f.options(testHooks{top: f.top}), packDay); return err }

	if err := f.start(t, f.dir); err != nil {
		t.Fatal(err)
	}
	below := place("without the disk")
	swap(t, f.dir, disk)
	refused(t, "packing, the disk is there", pack(), "Is the disk mounted? Nothing was written. The catalog never had a file there, another directory that was at this path before: if this is the right directory, "+restartHelps)
	if _, err := Tidy(ctx, f.options(testHooks{})); err != nil { // another run of the janitor's
		t.Fatal(err)
	}
	if entries, err := os.ReadDir(f.dir); err != nil || len(entries) != 0 {
		t.Fatalf("something was written: %v (%v)", entries, err)
	}
	if err := f.start(t, f.dir); err != nil {
		t.Fatal(err)
	}
	right := place("with the disk")
	if right == below {
		t.Fatal("the same place")
	}
	swap(t, f.dir, disk)
	refused(t, "packing, the disk is gone", pack(), staysThere)
	refused(t, "a start, the disk is gone", f.start(t, f.dir), "its ctxarc-store.json is that of another directory. Is the disk mounted?", staysThere+" while ctxd is stopped"+removeThere+". If it is gone for good")
	if names := f.names(t); !slices.Equal(names, []string{markerName}) {
		t.Fatalf("in the folder below the disk: %q", names)
	}
	swap(t, f.dir, disk)
	if err := f.start(t, f.dir); err != nil || place("the disk is back") != right {
		t.Fatal(err)
	}

	// A run that is over has left nothing, one that is open has: the place stays.
	a := f.stopped(t)
	swap(t, f.dir, disk)
	refused(t, "a run was stopped in it", f.start(t, f.dir), "is not the place the catalog knows", whereFiles)
	swap(t, f.dir, disk)
	if _, err := Tidy(ctx, f.options(testHooks{})); err != nil || slices.Contains(f.files(t), a.file()) {
		t.Fatalf("%v, %q", err, f.files(t))
	}
	if err := pack(); err != nil {
		t.Fatal(err)
	}
	swap(t, f.dir, disk)
	open := func() error {
		o := f.options(testHooks{top: f.top})
		o.first = true
		_, _, err := openPlace(ctx, o)
		if err != nil && (strings.Contains(err.Error(), restartHelps) || strings.Contains(err.Error(), anotherPath)) {
			t.Errorf("a hint that does not help: %v", err)
		}
		return err
	}
	if err := f.start(t, f.dir); err != nil { // as before, a start does not look at a place with files
		t.Fatal(err)
	}
	refused(t, "it has a file", open(), "is not the place the catalog knows", whereFiles)
	if err := os.Remove(filepath.Join(f.dir, markerName)); err != nil {
		t.Fatal(err)
	}
	refused(t, "it has a file, and there is no marker", open(), "Is the disk mounted? Nothing was written", whereFiles)
	if ids := f.ids(t, `SELECT id::text FROM context_call_archive_stores`); !slices.Equal(ids, []string{right}) {
		t.Errorf("the catalog has %q, not %s", ids, right)
	}
}

// TestAStartWithoutTheDiskTakesNothing: the directory was there when ctxd was first started
// with it, as a disk of its own or as a folder on one, and never had a file. At a later start
// the disk is not mounted, and the folder below it is empty and can be written. Neither the
// start nor a run that packs takes that folder, and the disk is the place as soon as it is
// back, without a restart.
func TestAStartWithoutTheDiskTakesNothing(t *testing.T) {
	ctx := context.Background()
	for _, what := range []string{"a disk", "a folder on a disk"} {
		t.Run(what, func(t *testing.T) {
			f := newPackFixture(t)
			f.seed(t, 4)
			f.alone(t)
			disk, says := f.aDisk(t), []string{"has no ctxarc-store.json", "Is the disk mounted? Nothing was written", staysThere}
			if what != "a disk" {
				f.disk, says[2] = nil, anotherPath
			}
			pack := func() error { _, err := Pack(ctx, f.options(testHooks{top: f.top}), packDay); return err }
			swap(t, f.dir, disk)
			if err := f.start(t, f.dir); err != nil {
				t.Fatal(err)
			}
			table, stores := f.table(t), f.ids(t, `SELECT id::text FROM context_call_archive_stores`)
			swap(t, f.dir, disk)
			for range 2 { // each run of the janitor's, until the disk is back
				refused(t, "a start without the disk", f.start(t, f.dir), says...)
			}
			refused(t, "packing without the disk", pack(), says...)
			if names := f.names(t); len(names) != 0 || !slices.Equal(f.ids(t, `SELECT id::text FROM context_call_archive_stores`), stores) {
				t.Fatalf("without the disk: %q in the folder below it, the places %q, they were %q", names, f.places(t), stores)
			}
			if s := f.janitor(t, false, due(t)["by age"]); s.DaysKept != 1 || f.table(t) != table {
				t.Errorf("%+v", s)
			}
			if what == "a disk" { // and a disk is not taken for another one
				is := f.disk
				var err error
				if f.disk, err = os.Stat(f.dir); err != nil {
					t.Fatal(err)
				}
				refused(t, "a start with another disk", f.start(t, f.dir), says...)
				f.disk = is
			}
			swap(t, f.dir, disk)
			if err := pack(); err != nil {
				t.Fatal(err)
			}
			if err := f.start(t, f.dir); err != nil {
				t.Fatal(err)
			}
			if names := f.names(t); len(names) != 3 || f.table(t) != table {
				t.Errorf("on the disk: %q", names)
			}
		})
	}
}

// TestAPlaceGivesWayToAnotherPath: a path that somebody mistyped was a directory that could be
// opened. The right one takes the place, a disk or not, and so does a directory in the one
// that was refused, as the refusal says. Once the disk is the place, nothing does.
func TestAPlaceGivesWayToAnotherPath(t *testing.T) {
	f := newPackFixture(t)
	f.seed(t, 1)
	wrong := subdir(t, f.dir, "wrong")
	if err := f.start(t, wrong); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(wrong, markerName)); err != nil { // the disk is not mounted, say
		t.Fatal(err)
	}
	refused(t, "the same path", f.start(t, wrong+"/"), "Is the disk mounted?", anotherPath)
	for _, right := range []string{subdir(t, wrong, "in-it"), subdir(t, f.dir, "right")} {
		if err := f.start(t, right); err != nil || !slices.Equal(f.places(t), []string{"place " + right}) {
			t.Fatalf("%v, %q", err, f.places(t))
		}
	}
	if _, err := os.Stat(filepath.Join(f.dir, "right", markerName)); err != nil {
		t.Error(err)
	}
	disk := f.aDisk(t)
	if err := f.start(t, disk); err != nil || !slices.Equal(f.places(t), []string{"place " + disk}) {
		t.Fatalf("the right one is a disk: %v, %q", err, f.places(t))
	}
	refused(t, "beside the disk", f.start(t, wrong), staysThere)
}

// TestADiskGivesWayToNoOtherPath: the place was a disk when it was entered, or a release before
// this one entered it (the id says no more than that), and never had a file. ctxd is started
// with another path, where the disk is not mounted. Neither the start nor a run that packs
// takes the folder there, and each of the three things that the refusal names helps.
func TestADiskGivesWayToNoOtherPath(t *testing.T) {
	ctx := context.Background()
	for _, helps := range []string{"the disk is mounted there", "the marker is copied there", "the place is retired"} {
		t.Run(helps, func(t *testing.T) {
			f := newPackFixture(t)
			f.seed(t, 4)
			old, disk := f.dir, f.aDisk(t)
			swap(t, old, disk)
			if err := f.start(t, old); err != nil {
				t.Fatal(err)
			}
			swap(t, old, disk)
			f.dir = subdir(t, old, "other")
			pack := func() error { _, err := Pack(ctx, f.options(testHooks{top: f.top}), packDay); return err }
			stores := func() []string {
				return f.ids(t, `SELECT id::text FROM context_call_archive_stores WHERE retired_at IS NULL`)
			}
			table, before := f.table(t), stores()
			says := []string{"has no ctxarc-store.json", "Is the disk mounted? Nothing was written", staysThere, store.RetireCommand(old)}
			refused(t, "a start with another path", f.start(t, f.dir), says...)
			refused(t, "packing", pack(), says...)
			is := f.disk
			f.disk = must(os.Stat(f.dir))
			refused(t, "a start with another disk there", f.start(t, f.dir), says...)
			f.disk = is
			if names := f.names(t); len(names) != 0 || !slices.Equal(stores(), before) || f.table(t) != table {
				t.Fatalf("something was written: %q, the places %q", names, f.places(t))
			}
			switch helps {
			case "the disk is mounted there":
				swap(t, f.dir, disk)
			case "the marker is copied there":
				if err := os.WriteFile(filepath.Join(f.dir, markerName), must(os.ReadFile(filepath.Join(disk, markerName))), 0o600); err != nil {
					t.Fatal(err)
				}
			default:
				must(store.RetireArchiveStore(ctx, f.pool, old))
			}
			if err := errors.Join(f.start(t, f.dir), pack()); err != nil {
				t.Fatal(err)
			}
			if names := f.names(t); len(names) != 3 || slices.Equal(stores(), before) != (helps != "the place is retired") || f.table(t) != table {
				t.Errorf("%q, the places %q", names, f.places(t))
			}
		})
	}
}

// TestAMovedPlaceGivesWayToNothing: a folder on a disk is the place, and is moved with its
// marker to another path before a day was packed. Once ctxd has opened it there, a start without
// the disk takes nothing at that path either, and the disk is the place as soon as it is back.
func TestAMovedPlaceGivesWayToNothing(t *testing.T) {
	ctx := context.Background()
	f := newPackFixture(t)
	f.seed(t, 4)
	first, moved, away := subdir(t, f.dir, "first"), filepath.Join(f.dir, "moved"), filepath.Join(f.dir, "away")
	if err := errors.Join(f.start(t, first), os.Rename(first, moved), f.start(t, moved), os.Rename(moved, away)); err != nil {
		t.Fatal(err)
	}
	f.dir = subdir(t, f.dir, "moved")
	before := f.ids(t, `SELECT id::text FROM context_call_archive_stores`)
	pack := func() error { _, err := Pack(ctx, f.options(testHooks{top: f.top}), packDay); return err }
	refused(t, "a start without the disk", f.start(t, f.dir), "has no ctxarc-store.json", "Is the disk mounted? Nothing was written", "it gives way to no other")
	refused(t, "packing without the disk", pack(), "Is the disk mounted? Nothing was written")
	if names := f.names(t); len(names) != 0 || !slices.Equal(f.ids(t, `SELECT id::text FROM context_call_archive_stores`), before) {
		t.Fatalf("in the folder below the disk: %q, the places %q", names, f.places(t))
	}
	swap(t, f.dir, away)
	if err := errors.Join(f.start(t, f.dir), pack()); err != nil || len(f.names(t)) != 3 {
		t.Errorf("the disk is back: %v, %q", err, f.names(t))
	}
}

// TestAPlaceNobodyCanTellGivesWayToNothing: where the kernel does not say whether the directory
// is the top of a file system, it can have been a disk, and is none that gives way.
func TestAPlaceNobodyCanTellGivesWayToNothing(t *testing.T) {
	ctx := context.Background()
	f := newPackFixture(t)
	first, other := subdir(t, f.dir, "first"), subdir(t, f.dir, "other")
	start := func(dir string) error {
		o := f.options(testHooks{top: func(string) (bool, bool) { return false, false }})
		o.Dir, o.first = dir, true
		_, err := Tidy(ctx, o)
		return err
	}
	if err := start(first); err != nil {
		t.Fatal(err)
	}
	refused(t, "another path", start(other), "Is the disk mounted? Nothing was written", staysThere)
	if names := must(os.ReadDir(other)); len(names) != 0 || !slices.Equal(f.places(t), []string{"place " + first}) {
		t.Errorf("%q, the places %q", names, f.places(t))
	}
}

// TestAPlaceWithAFileStays: a day was packed into the folder below a disk that was not
// mounted. Neither the disk nor another path takes the place then, and the refusal says where
// the files are.
func TestAPlaceWithAFileStays(t *testing.T) {
	ctx := context.Background()
	f := newPackFixture(t)
	f.seed(t, 4)
	table, disk := f.table(t), f.aDisk(t)
	if err := f.start(t, f.dir); err != nil {
		t.Fatal(err)
	}
	must(Pack(ctx, f.options(testHooks{top: f.top}), packDay))
	stores := f.places(t)
	swap(t, f.dir, disk)
	open := func(dir string) error {
		o := f.options(testHooks{top: f.top})
		o.Dir, o.first = dir, true
		_, _, err := openPlace(ctx, o)
		return err
	}
	refused(t, "the disk", open(f.dir), "Is the disk mounted? Nothing was written", whereFiles)
	another := open(subdir(t, disk, "other"))
	refused(t, "another path", another, "Is the disk mounted? Nothing was written", "The archive's files are there: have it back")
	if strings.Contains(another.Error(), removeThere) {
		t.Errorf("it was at another path: %v", another)
	}
	if names := f.names(t); len(names) != 0 || !slices.Equal(f.places(t), stores) || f.table(t) != table {
		t.Errorf("on the disk: %q, the places %q", names, f.places(t))
	}
}

// TestNoOtherDatabasesDirectoryIsTaken: a place that gives way does so to a directory of
// this database, or to one that is nobody's.
func TestNoOtherDatabasesDirectoryIsTaken(t *testing.T) {
	f := newPackFixture(t)
	if err := f.start(t, f.dir); err != nil {
		t.Fatal(err)
	}
	before := f.places(t)
	other := subdir(t, f.dir, "other")
	for name, change := range map[string]func(*marker){
		"another database": func(m *marker) { m.Database++ },
		"another cluster":  func(m *marker) { m.Cluster = "1" },
	} {
		var m marker
		if err := json.Unmarshal(must(os.ReadFile(filepath.Join(f.dir, markerName))), &m); err != nil {
			t.Fatal(err)
		}
		change(&m)
		if err := os.WriteFile(filepath.Join(other, markerName), must(json.Marshal(m)), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := f.start(t, other); err == nil || !strings.Contains(err.Error(), "belongs to another database") || !slices.Equal(f.places(t), before) {
			t.Errorf("%s: %v, %q", name, err, f.places(t))
		}
	}
}

// TestAPlaceGivesWayToNoneBesideAnotherCtxd: while another ctxd has a directory, or may
// have one, nobody can tell which of the two is the right one, and nothing changes. One that
// has none does not count.
func TestAPlaceGivesWayToNoneBesideAnotherCtxd(t *testing.T) {
	ctx := context.Background()
	f := newPackFixture(t)
	w := &Worker{}
	for name, want := range map[string]bool{
		"":                            true,
		"ctxd nBCD2345 v218 env=":     true,
		"ctxd dBCD2345 v218 env=":     false,
		"ctxd ABCD2345 v217 env=":     false,
		"ctxd nBCD2345 v218 env= -d-": true,
	} {
		end := func() {}
		if name != "" {
			end = f.called(t, name)
		}
		if got, err := w.first(ctx, f.pool); err != nil || got != want {
			t.Errorf("beside %q: %v, %v", name, got, err)
		}
		end()
		until(t, "its session is gone", func() bool {
			return len(f.ids(t, `SELECT pid::text FROM pg_stat_activity WHERE datname = current_database() AND application_name = $1 AND $1 <> ''`, name)) == 0
		})
	}
	// One of a release that does not name its sessions: its listener waits.
	older := must(pgx.ConnectConfig(ctx, f.pool.Config().ConnConfig.Copy()))
	must(older.Exec(ctx, `listen "ctx_events"`))
	if got, err := w.first(ctx, f.pool); err != nil || got {
		t.Errorf("beside a ctxd without a name: %v, %v", got, err)
	}
	if err := older.Close(ctx); err != nil {
		t.Fatal(err)
	}
	w.opened.Store(true)
	if got, err := w.first(ctx, f.pool); err != nil || got {
		t.Errorf("once it was opened: %v, %v", got, err)
	}
}

// TestAPlaceStaysForACtxdThatCameSince: another ctxd starts when this one has looked for
// others and its child has not taken the run lock yet, and opens the place. That one keeps it:
// the child looks again. The server that the child is of is no other one.
func TestAPlaceStaysForACtxdThatCameSince(t *testing.T) {
	ctx := context.Background()
	f := newPackFixture(t)
	const own = "ctxd dAAAA222 v218 env="
	t.Setenv("PGAPPNAME", own) // as the child has it
	defer f.called(t, own)()
	place, other := subdir(t, f.dir, "place"), subdir(t, f.dir, "other")
	if err := f.start(t, place); err != nil {
		t.Fatal(err)
	}
	if first, err := (&Worker{}).first(ctx, f.pool); err != nil || !first {
		t.Fatalf("there is no other one yet: %v, %v", first, err)
	}
	end := f.called(t, "ctxd dBCD2345 v218 env=")
	theirs := f.options(testHooks{})
	theirs.Dir = place
	opens := func() error {
		_, closePlace, err := openPlace(ctx, theirs)
		if err == nil {
			closePlace()
		}
		return err
	}
	if err := opens(); err != nil {
		t.Fatal(err)
	}
	refused(t, "beside the other one", f.start(t, other), restartHelps, "no other ctxd that has one is running")
	if err := opens(); err != nil || !slices.Equal(f.places(t), []string{"place " + place}) || len(must(os.ReadDir(other))) != 0 {
		t.Errorf("the other one has lost its place: %v, %q", err, f.places(t))
	}
	end()
	until(t, "the other one is gone", func() bool {
		return len(f.ids(t, `SELECT pid::text FROM pg_stat_activity WHERE application_name LIKE 'ctxd dBCD2345%'`)) == 0
	})
	if err := f.start(t, other); err != nil || !slices.Equal(f.places(t), []string{"place " + other}) {
		t.Errorf("alone again: %v, %q", err, f.places(t))
	}
}

// TestTidyChild is not a test: it is the child of TestOnlyAnOpenedDirectoryCounts. It says
// nothing until the file WORKER_CHILD_FILE is gone, and then tidies.
func TestTidyChild(t *testing.T) {
	dsn := os.Getenv("WORKER_CHILD_DSN")
	if dsn == "" {
		t.Skip("a child of TestOnlyAnOpenedDirectoryCounts")
	}
	ctx := context.Background()
	q := must(ReadRequest(os.Stdin))
	pool := must(pgxpool.New(ctx, dsn))
	must(pool.Exec(ctx, os.Getenv("WORKER_CHILD_SQL")))
	for _, err := os.Stat(os.Getenv("WORKER_CHILD_FILE")); err == nil; _, err = os.Stat(os.Getenv("WORKER_CHILD_FILE")) {
		time.Sleep(time.Millisecond)
	}
	if err := RunWorker(ctx, Options{Pool: pool, Dir: os.Getenv("WORKER_CHILD_DIR")}, q, os.Stdout); err != nil {
		t.Fatal(err)
	}
	os.Exit(0)
}

// TestOnlyAnOpenedDirectoryCounts: a server has opened its directory when its child says so,
// also when nobody waits for the child any more, and not when the child found nothing to do.
func TestOnlyAnOpenedDirectoryCounts(t *testing.T) {
	ctx := context.Background()
	f := newPackFixture(t)
	t.Setenv("WORKER_CHILD_DSN", f.pool.Config().ConnString())
	t.Setenv("WORKER_CHILD_DIR", f.dir)
	worker := func(every time.Duration) *Worker {
		return &Worker{Argv: []string{os.Args[0], "-test.run=^TestTidyChild$"}, Life: ctx, Every: every, Watch: &Watch{}}
	}
	t.Run("nothing left", func(t *testing.T) {
		// Another instance has a place by the time that the child looks.
		end := f.called(t, "ctxd dBCD2345 v218 env=")
		defer end()
		t.Setenv("WORKER_CHILD_SQL", `INSERT INTO context_call_archive_stores (id, place) VALUES ('01900000-0000-8000-8000-000000000001', '/theirs')`)
		w := worker(0)
		if kept, err := w.Tidy(ctx, f.pool); err != nil || kept == nil || len(f.names(t)) != 0 {
			t.Fatalf("%v, %v, %q", kept, err, f.names(t))
		}
		if w.opened.Load() {
			t.Error("the directory counts as opened")
		}
		f.exec(t, `DELETE FROM context_call_archive_stores`)
	})
	t.Run("late", func(t *testing.T) {
		hold := filepath.Join(t.TempDir(), "hold")
		if err := os.WriteFile(hold, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		t.Setenv("WORKER_CHILD_FILE", hold)
		w := worker(time.Second)
		if _, err := w.Tidy(ctx, f.pool); !errors.Is(err, record.ErrSilent) || w.opened.Load() {
			t.Fatalf("it is not silent: %v", err)
		}
		if err := os.Remove(hold); err != nil {
			t.Fatal(err)
		}
		until(t, "the directory is a place", func() bool { return slices.Equal(f.places(t), []string{"place " + f.dir}) })
		until(t, "the directory counts as opened", w.opened.Load)
	})
}

// TestAdoptTakesTheStead: the database was restored, and ctxd was started before the disk
// with the files was mounted. The empty directory it took does not shut the files out.
func TestAdoptTakesTheStead(t *testing.T) {
	ctx := context.Background()
	f := newPackFixture(t)
	f.seed(t, 4)
	f.pack(t, testHooks{})
	disk := f.dir
	f.exec(t, `DELETE FROM context_call_archive_copies`)
	f.exec(t, `DELETE FROM context_call_archive_cold`)
	f.exec(t, `DELETE FROM context_call_archive_stores`)
	if err := f.start(t, subdir(t, disk, "below")); err != nil {
		t.Fatal(err)
	}
	for _, apply := range []bool{false, true} {
		res, err := Adopt(ctx, f.options(testHooks{}), AdoptRequest{Apply: apply, DeletionsRepeated: true})
		if err != nil {
			t.Fatalf("apply %v: %v", apply, err)
		}
		if got := f.places(t); (got[0] == "place "+disk) != apply || len(got) != 1 {
			t.Errorf("apply %v: %q, %+v", apply, got, res)
		}
	}
}

// givesUp gives the day up while the run holds the entry of its attempt and waits for the
// erase lock, to publish.
func (f *packFixture) givesUp(t *testing.T) func() {
	t.Helper()
	ctx := context.Background()
	conn, err := f.pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	const keys = `hashtext('ctx:archive-erase'), 0`
	if _, err := conn.Exec(ctx, `SELECT pg_advisory_lock(`+keys+`)`); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer conn.Release()
		until(t, "the run waits to publish", func() bool {
			return len(f.ids(t, `SELECT pid::text FROM pg_locks WHERE NOT granted AND locktype = 'advisory'`)) == 1
		})
		attempt := f.ids(t, `SELECT attempt::text FROM context_call_archive_cold`)[0]
		if _, err := conn.Exec(ctx, store.GiveUpSQL(packDay, "= '"+attempt+"'"), pgx.QueryExecModeSimpleProtocol); err != nil {
			t.Error(err)
		}
		if _, err := conn.Exec(ctx, `SELECT pg_advisory_unlock(`+keys+`)`); err != nil {
			t.Error(err)
		}
	}()
	return func() { <-done }
}

// TestARunWhoseDayIsGivenUp leaves neither a file nor an entry, and does not say that the
// day stays.
func TestARunWhoseDayIsGivenUp(t *testing.T) {
	ctx := context.Background()
	f := newPackFixture(t)
	f.seed(t, 4)
	f.alone(t)
	wait := func() {}
	_, err := Pack(ctx, f.options(testHooks{after: func(n int, _ attempt) error {
		if n == 5 {
			wait = f.givesUp(t)
		}
		return nil
	}}), packDay)
	wait()
	if err == nil || !strings.Contains(err.Error(), "were deleted") || strings.Contains(err.Error(), DayStays) {
		t.Errorf("the run says: %v", err)
	}
	if n := len(f.dayIDs(t)); n != 0 || len(f.catalog(t)) != 0 || len(f.files(t)) != 0 {
		t.Errorf("%d rows, the catalog %q, the files %q", n, f.catalog(t), f.files(t))
	}
}
