//go:build integration

// The copies of the erasure orders when the place of the archive's files changes, and beside
// everything else that has to do with the place (#698).
package cold

import (
	"context"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/callarchive"
	"github.com/GottZ/ctx/internal/callarchive/record"
	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testtree"
)

// copiesIn are the copies in the directory dir, by name, and what is in them.
func copiesIn(t *testing.T, dir string) map[string]string {
	t.Helper()
	in := map[string]string{}
	for _, e := range must(os.ReadDir(dir)) {
		if strings.Contains(e.Name(), orderSuffix) {
			in[e.Name()] = string(must(os.ReadFile(filepath.Join(dir, e.Name()))))
		}
	}
	return in
}

// TestOrdersFollowThePlace: the place changes, in each of the ways that there are. Copies keep
// none from that. The directory that is the place then gets every order of the catalog, and
// until it has them they count as missing. The one before keeps what it had, and with it what
// the catalog does not know.
func TestOrdersFollowThePlace(t *testing.T) {
	ctx := context.Background()
	for name, c := range map[string]struct {
		// change makes another directory the place, and returns where the one before is now, and
		// the orders that the catalog has lost and that other directory has.
		change func(t *testing.T, f *packFixture) (before, lost string)
	}{
		"it is retired, and ctxd is started with another one": {func(t *testing.T, f *packFixture) (string, string) {
			before := f.dir
			if _, err := store.RetireArchiveStore(ctx, f.pool, before); err != nil {
				t.Fatal(err)
			}
			if some, err := store.ArchiveFilesHaveAPlace(ctx, f.pool); err != nil || some {
				t.Errorf("the place is retired, and an instance without one says that there is one: %v %v", some, err)
			}
			refused(t, "a start with the retired one", f.start(t, before), "the catalog has retired "+before)
			c, err := CopyOrders(ctx, f.options(testHooks{top: f.top}))
			if refused(t, "copying into the retired one", err, "the catalog has retired "+before); c != nil {
				t.Errorf("%+v", c)
			}
			f.dir = testtree.Scratch(t)
			if err := f.start(t, f.dir); err != nil {
				t.Fatal(err)
			}
			return before, ""
		}},
		"it gives way to another path": {func(t *testing.T, f *packFixture) (string, string) {
			before := f.dir
			f.dir = testtree.Scratch(t)
			if err := f.start(t, f.dir); err != nil {
				t.Fatal(err)
			}
			return before, ""
		}},
		"it gives way to the disk that is mounted over it": {func(t *testing.T, f *packFixture) (string, string) {
			disk := f.aDisk(t)
			swap(t, f.dir, disk)
			if err := f.start(t, f.dir); err != nil {
				t.Fatal(err)
			}
			return disk, ""
		}},
		"another one is adopted in its stead": {func(t *testing.T, f *packFixture) (string, string) {
			// The directory of the files as the database left it, before that was restored from a
			// dump that had neither a file nor an order.
			before, known := f.dir, f.orders(t)
			f.dir = testtree.Scratch(t)
			f.exec(t, `CREATE TABLE since AS SELECT * FROM context_call_archive_erasures`)
			f.exec(t, `CREATE TABLE place AS SELECT * FROM context_call_archive_stores`)
			f.exec(t, `TRUNCATE context_call_archive_erasures, context_call_archive_stores CASCADE`)
			f.pack(t, testHooks{})
			f.clear(t, "pk-b")
			lost := f.orders(t)
			f.copyOrders(t, testHooks{})
			f.exec(t, `TRUNCATE context_call_archive_erasures, context_call_archive_stores, context_call_archive_cold CASCADE`)
			f.exec(t, `INSERT INTO context_call_archive_erasures SELECT * FROM since`)
			f.exec(t, `INSERT INTO context_call_archive_stores SELECT * FROM place`)
			if f.orders(t) != known || lost == "" {
				t.Fatalf("the catalog has %q, not %q", f.orders(t), known)
			}
			res, err := Adopt(ctx, f.options(testHooks{}), AdoptRequest{Apply: true, DeletionsRepeated: true})
			if err != nil {
				t.Fatal(err)
			}
			for _, file := range res.Files {
				if strings.Contains(file.File, orderSuffix) {
					t.Errorf("a copy of orders counts as a file of the archive: %+v", file)
				}
			}
			return before, lost
		}},
	} {
		t.Run(name, func(t *testing.T) {
			f := newPackFixture(t)
			f.seed(t, 12)
			f.alone(t)
			if err := f.start(t, f.dir); err != nil {
				t.Fatal(err)
			}
			f.clear(t, "pk-gone")
			f.purge(t, "pk-a")
			if c := f.copyOrders(t, testHooks{}); c.Written != 2 || c.Error != "" {
				t.Fatalf("%+v", c)
			}
			if err := os.WriteFile(filepath.Join(f.dir, uuid.NewString()+".o1.c1"+orderSuffix), []byte("of a deletion that the catalog does not know"), 0o600); err != nil {
				t.Fatal(err)
			}
			had, want := copiesIn(t, f.dir), f.orders(t)
			before, lost := c.change(t, f)
			if got := f.places(t); len(got) != 1 || got[0] != "place "+f.dir || f.orders(t) != want {
				t.Fatalf("%q is the place, not %s", got, f.dir)
			}
			if n := f.missing(t, &CopiedOrders{}); n != int64(strings.Count(want, "\n")+1) {
				t.Errorf("%d orders are missing, want all of\n%s", n, want)
			}
			c := f.copyOrders(t, testHooks{})
			if c.Written != 2 || c.Error != "" || f.missing(t, c) != 0 {
				t.Errorf("%+v, %d missing", c, f.missing(t, c))
			}
			if now := copiesIn(t, before); !maps.Equal(now, had) {
				t.Errorf("the directory that was the place has %v, not %v", now, had)
			}
			if lost != "" {
				want += "\n" + lost
			}
			if got := f.ordersInFiles(t); strings.Count(got, "\n") != strings.Count(want, "\n") || !sameOrders(got, want) {
				t.Errorf("the files have\n%s\nwant\n%s", got, want)
			}
		})
	}
}

// TestCopyingChangesNoPlace: the directory that ctxd is started with becomes the place also
// when the run that would have opened it found another one at work, and the copying comes
// first. But where the catalog knows a place, copying takes no other, also not one that it
// would give way to at a start: the disk may have gone that moment.
func TestCopyingChangesNoPlace(t *testing.T) {
	ctx := context.Background()
	f := newPackFixture(t)
	f.clear(t, "pk-a")
	if err := store.IntendArchiveStore(ctx, f.pool, f.dir); err != nil {
		t.Fatal(err)
	}
	if c := f.copyOrders(t, testHooks{top: f.top}); c.Written != 1 || c.Error != "" || strings.Join(f.places(t), ", ") != "place "+f.dir {
		t.Errorf("%+v, %q", c, f.places(t))
	}
	o := f.options(testHooks{top: f.top})
	o.Dir = testtree.Scratch(t)
	c, err := CopyOrders(ctx, o)
	refused(t, "another directory", err, "Is the disk mounted? Nothing was written", "The catalog never had a file there")
	if in := must(os.ReadDir(o.Dir)); c != nil || len(in) != 0 || strings.Join(f.places(t), ", ") != "place "+f.dir {
		t.Errorf("%+v, %v in the other directory, %q", c, in, f.places(t))
	}
	if err := f.start(t, o.Dir); err != nil || strings.Join(f.places(t), ", ") != "place "+o.Dir {
		t.Errorf("a start with the other one: %v, %q", err, f.places(t))
	}
}

// standing is a disk on which a copy is not begun before goOn is closed.
type standing struct {
	disk
	at   chan<- struct{}
	goOn <-chan struct{}
}

func (d standing) Create(name string) (outFile, error) {
	if strings.HasSuffix(name, orderSuffix+tmpSuffix) {
		d.at <- struct{}{}
		<-d.goOn
	}
	return d.disk.Create(name)
}

// TestBesideTheCopying: the directory takes its time while orders are copied. What works in it
// as well is told so at once, by name. What does not, does not wait: a deletion, a ctxd that
// is started, and a day that goes without a file.
func TestBesideTheCopying(t *testing.T) {
	ctx := context.Background()
	f := newPackFixture(t)
	f.seed(t, 4)
	given := packDay.AddDate(0, 0, -1)
	f.row(t, given.Add(time.Hour), 1)
	if _, err := Pack(ctx, f.options(testHooks{}), given); err != nil {
		t.Fatal(err)
	}
	f.exec(t, `UPDATE context_call_archive_cold SET state = 'expired'`) // somebody gave that day up
	f.pack(t, testHooks{})
	f.clear(t, "pk-a")
	at, goOn := make(chan struct{}, 1), make(chan struct{})
	type end struct {
		c   *CopiedOrders
		err error
	}
	ended := make(chan end, 1)
	go func() {
		c, err := CopyOrders(ctx, f.options(testHooks{disk: func(d disk) disk { return standing{d, at, goOn} }}))
		ended <- end{c, err}
	}()
	select {
	case <-at:
	case e := <-ended:
		t.Fatalf("the copying has not begun: %+v %v", e.c, e.err)
	}
	o := f.options(testHooks{})
	janitor := record.New(record.Options{Pool: f.pool, Policy: func() record.Policy { return due(t)["by age"] }, JanitorEvery: time.Hour, Directory: f.dir,
		DropPacked: func(ctx context.Context, day time.Time) error { _, err := Drop(ctx, o, day); return err }})
	works := map[string]bool{"a deletion": true, "a ctxd that is started": true, "the janitor": true}
	for name, ask := range map[string]func(context.Context) error{
		"call-archive-offload":       func(ctx context.Context) error { _, err := Pack(ctx, o, packDay); return err },
		"call-archive-offload, drop": func(ctx context.Context) error { _, err := Drop(ctx, o, packDay); return err },
		"call-archive-apply":         func(ctx context.Context) error { _, err := Apply(ctx, o, ApplyRequest{}); return err },
		"the check of a file":        func(ctx context.Context) error { _, err := Check(ctx, o, nil); return err },
		"adopt":                      func(ctx context.Context) error { _, err := Adopt(ctx, o, AdoptRequest{Apply: true}); return err },
		"another copying":            func(ctx context.Context) error { _, err := CopyOrders(ctx, o); return err },
		"call-archive-store-retire":  func(ctx context.Context) error { _, err := store.RetireArchiveStore(ctx, f.pool, f.dir); return err },
		"a ctxd that is started":     func(ctx context.Context) error { return store.IntendArchiveStore(ctx, f.pool, f.dir) },
		"the janitor":                janitor.Janitor,
		"a deletion": func(ctx context.Context) error {
			_, err := store.ClearCallArchive(ctx, f.pool, store.ArchiveClear{Scopes: []string{"pk-b"}, Stamp: store.APIStamp(uuid.NewString(), "pk")})
			return err
		},
	} {
		// Who stood behind a lock would stand there for as long as that waits (LockWait).
		of, stop := context.WithTimeout(ctx, callarchive.LockWait)
		began := time.Now()
		err := ask(of)
		stop()
		t.Logf("%s: %v, after %v", name, err, time.Since(began).Round(time.Millisecond))
		switch {
		case works[name]:
			if err != nil {
				t.Errorf("%s: %v", name, err)
			}
		case name == "call-archive-store-retire":
			if !errors.Is(err, store.ErrArchiveRunAtWork) {
				t.Errorf("%s: %v", name, err)
			}
		case !errors.Is(err, record.ErrBusy) || !strings.Contains(err.Error(), "copies the erasure orders"):
			t.Errorf("%s: %v", name, err)
		}
	}
	if s := janitor.Stats(); s.ChunksDropped != 1 || len(f.ids(t, `SELECT id::text FROM context_call_archive WHERE created_at < $1`, packDay)) != 0 || len(f.dayIDs(t)) == 0 {
		t.Errorf("the janitor has dropped %d days, %+v", s.ChunksDropped, s.KeptDays)
	}
	close(goOn)
	e := <-ended
	if e.err != nil || e.c.Error != "" || e.c.Written != 1 || f.missing(t, e.c) != 1 {
		t.Fatalf("the copying: %+v %v, %d missing, want the order of the deletion beside it", e.c, e.err, f.missing(t, e.c))
	}
	if c := f.copyOrders(t, testHooks{}); c.Written != 1 || f.missing(t, c) != 0 {
		t.Errorf("the next one: %+v", c)
	}
}

// TestCopyingWhileThePlaceIsRetired: whichever statement of the retirement comes next when
// orders are to be copied, they are copied before it, or a run is at work. Neither waits for
// the other, and the place is retired.
func TestCopyingWhileThePlaceIsRetired(t *testing.T) {
	ctx := context.Background()
	f := newPackFixture(t)
	f.clear(t, "pk-a")
	copied, beside := 0, 0
	for n := 1; ; n++ {
		f.exec(t, `DELETE FROM context_call_archive_stores`)
		for name := range copiesIn(t, f.dir) {
			if err := os.Remove(filepath.Join(f.dir, name)); err != nil {
				t.Fatal(err)
			}
		}
		if err := f.start(t, f.dir); err != nil {
			t.Fatal(err)
		}
		next, cfg := "", f.pool.Config()
		cfg.ConnConfig.Tracer = &beforeStatement{n: n, do: func(sql string) {
			next = sql
			of, stop := context.WithTimeout(ctx, callarchive.LockWait)
			defer stop()
			switch c, err := CopyOrders(of, f.options(testHooks{})); {
			case err == nil && c.Error == "" && c.Written == 1:
				copied++
			case errors.Is(err, record.ErrBusy):
				beside++
			default:
				t.Errorf("before %q: %+v %v", sql, c, err)
			}
		}}
		pool := must(pgxpool.NewWithConfig(ctx, cfg))
		_, err := store.RetireArchiveStore(ctx, pool, f.dir)
		pool.Close()
		if err != nil || f.retired(t) != 1 {
			t.Fatalf("a copying before %q: %v", next, err)
		}
		if next == "" { // it has no statement n
			break
		}
	}
	if copied == 0 || beside == 0 {
		t.Errorf("%d times the orders were copied, %d times a run was at work", copied, beside)
	}
}
