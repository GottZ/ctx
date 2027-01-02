//go:build integration

// What a copy of erasure orders has to be before it counts, and what CopyOrders and the
// status say when it is not that (#698).
package cold

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"
)

// askedDisk is a disk that says what is asked of it, in order, and refuses what it is told to.
type askedDisk struct {
	disk
	asked  *[]string
	refuse func(call string) error
	hides  string // a name that is not listed: its file came after that
}

func (d askedDisk) ask(call string, do func() error) error {
	*d.asked = append(*d.asked, call)
	if err := d.refuse(call); err != nil {
		return err
	}
	return do()
}

func (d askedDisk) Sync() error { return d.ask("sync the names", d.disk.Sync) }

func (d askedDisk) Remove(name string) error {
	return d.ask("remove "+name, func() error { return d.disk.Remove(name) })
}

func (d askedDisk) Names() (names []string, err error) {
	err = d.ask("list the names", func() error { names, err = d.disk.Names(); return err })
	return slices.DeleteFunc(names, func(n string) bool { return n == d.hides }), err
}

var errGone = errors.New("the disk is gone")

// refusing refuses the calls that begin so.
func refusing(call string) func(string) error {
	return func(c string) error {
		if call != "" && strings.HasPrefix(c, call) {
			return errGone
		}
		return nil
	}
}

// another gives the deletion of the only file in the directory one more order, and returns
// the names of its file before and after that.
func (f *packFixture) another(t testing.TB) (before, after string) {
	t.Helper()
	files := f.files(t)
	if len(files) != 1 || !strings.HasSuffix(files[0], ".o1.c1"+orderSuffix) {
		t.Fatalf("files %v, want one of one order", files)
	}
	f.exec(t, `INSERT INTO context_call_archive_erasures (deletion_id, reason, covers, scopes, as_of) SELECT deletion_id, 'clear', 'scopes', '{pk-later}', now() FROM context_call_archive_erasures`)
	return files[0], strings.Replace(files[0], ".o1.c1", ".o2.c1", 1)
}

// A file reads whole as soon as it has its name, and a power cut can still take the name
// away until the names are synced. So its orders are copied, and the file of the state
// before goes, only behind a sync that succeeded: in the run that gives the name, and in
// each later one that finds it.
func TestACopyCountsWhenItsNameLasts(t *testing.T) {
	f := newPackFixture(t)
	f.clear(t, "pk-a")
	f.copyOrders(t, testHooks{})
	before, after := f.another(t)
	var asked []string
	run := func(hides string, refuse func(string) error) *CopiedOrders {
		asked = nil
		return f.copyOrders(t, testHooks{disk: func(d disk) disk { return askedDisk{d, &asked, refuse, hides} }})
	}
	for _, which := range []string{"the run that gives the name", "the next one", "the one after that"} {
		c := run("", refusing("sync the names"))
		if files := f.files(t); f.missing(t, c) != 2 || !strings.Contains(c.Error, errGone.Error()) || !slices.Contains(files, before) || !slices.Contains(files, after) {
			t.Errorf("%s, and the names cannot be synced: %+v, %d of 2 orders missing, files %v", which, c, f.missing(t, c), files)
		}
	}
	c := run("", refusing(""))
	if f.missing(t, c) != 0 || c.Error != "" || c.Written != 0 || !slices.Equal(f.files(t), []string{after}) {
		t.Errorf("the names are synced: %+v, %d missing, files %v", c, f.missing(t, c), f.files(t))
	}
	// The sync comes behind the listing: one before it is for none of the names that came between.
	if want := []string{"list the names", "sync the names", "remove " + before}; !slices.Equal(asked, want) {
		t.Errorf("the disk was asked to %q, want %q", asked, want)
	}
	// One sync is for all the names that a run found, and when it fails none of their orders
	// counts: two of the first deletion, one of each other.
	f.clear(t, "pk-b")
	f.clear(t, "pk-gone")
	f.copyOrders(t, testHooks{})
	once := []string{"list the names", "sync the names"}
	if c := run("", refusing("sync the names")); f.missing(t, c) != 4 || c.Orders != 0 || !strings.Contains(c.Error, errGone.Error()) || !slices.Equal(asked, once) {
		t.Errorf("three copies that are there, and the names cannot be synced: %+v, %d of 4 orders missing, the disk was asked to %q", c, f.missing(t, c), asked)
	}
	if c := run("", refusing("")); f.missing(t, c) != 0 || c.Error != "" || !slices.Equal(asked, once) {
		t.Errorf("three copies that are there: %+v, the disk was asked to %q", c, asked)
	}
	// It is for none that came since, from a run that has lost its lock and not yet ended: the
	// last of the three is not among the names that this run found, and only its own sync fails.
	syncs, files := 0, f.files(t)
	late := files[len(files)-1]
	c = run(late, func(call string) error {
		if call == "sync the names" {
			if syncs++; syncs == 2 {
				return errGone
			}
		}
		return nil
	})
	if f.missing(t, c) != 1 || syncs != 2 || !strings.Contains(c.Error, late) || !strings.Contains(c.Error, errGone.Error()) {
		t.Errorf("a name that came behind the sync: %+v, %d missing after %d syncs, want the one order of %s", c, f.missing(t, c), syncs, late)
	}
}

// The file of an earlier state that cannot be removed is no reason not to count the later
// one, and it is said as long as it is there: by the run that wrote the later one, and by
// those that find it.
func TestAnEarlierStateThatStaysIsSaid(t *testing.T) {
	f := newPackFixture(t)
	f.clear(t, "pk-a")
	f.copyOrders(t, testHooks{})
	before, after := f.another(t)
	var asked []string
	for i, stays := range []string{"remove " + before, "remove " + before, ""} {
		c := f.copyOrders(t, testHooks{disk: func(d disk) disk { return askedDisk{d, &asked, refusing(stays), ""} }})
		want := []string{before, after}
		if stays == "" {
			want = []string{after}
		}
		said := strings.Contains(c.Error, "a file of an earlier state") && strings.Contains(c.Error, after) && strings.Contains(c.Error, errGone.Error())
		if said != (stays != "") || f.missing(t, c) != 0 || c.Written != map[bool]int{true: 1}[i == 0] || !slices.Equal(f.files(t), want) {
			t.Errorf("run %d: %+v, %d missing, files %v, want %v", i, c, f.missing(t, c), f.files(t), want)
		}
	}
}

// An order of a kind that this release does not know, as of a later one that the database
// has seen, can have more to say than is copied. So its deletion is not copied and counts
// as missing, and every other one is copied.
func TestAnUnknownKindOfOrderIsNotCopied(t *testing.T) {
	f := newPackFixture(t)
	f.clear(t, "pk-a")
	f.exec(t, `ALTER TABLE context_call_archive_erasures DROP CONSTRAINT context_call_archive_erasures_covers_check`)
	f.exec(t, `INSERT INTO context_call_archive_erasures (deletion_id, reason, covers, scopes, as_of) SELECT $1::uuid, 'clear', k, '{pk-b}', now() FROM unnest('{scopes,scopes_of_later}'::text[]) k`, uuid.Must(uuid.NewV7()).String())
	c := f.copyOrders(t, testHooks{})
	if files := f.files(t); f.missing(t, c) != 2 || c.Written != 1 || len(files) != 1 || !strings.Contains(c.Error, `"scopes_of_later", which this release does not know`) {
		t.Errorf("%+v, %d missing, want the two orders of the deletion, files %v", c, f.missing(t, c), files)
	}
}

// A catalog with fewer orders than were copied is another one, as behind a restore: none of
// its orders counts as copied until a run has held the directory against it.
func TestACatalogWithFewerOrdersIsAnother(t *testing.T) {
	f := newPackFixture(t)
	for range 3 {
		f.clear(t, "pk-a")
	}
	c := f.copyOrders(t, testHooks{})
	if c.Orders != 3 || f.missing(t, c) != 0 {
		t.Fatalf("%+v, %d missing", c, f.missing(t, c))
	}
	if _, err := f.pool.Exec(context.Background(), `TRUNCATE context_call_archive_erasures CASCADE`); err != nil {
		t.Fatal(err)
	}
	f.clear(t, "pk-b")
	f.clear(t, "pk-b")
	if n := f.missing(t, c); n != 2 {
		t.Errorf("%d of the 2 orders of another catalog are missing, want both", n)
	}
	if c = f.copyOrders(t, testHooks{}); f.missing(t, c) != 0 || c.Written != 2 {
		t.Errorf("the next run: %+v, %d missing", c, f.missing(t, c))
	}
}
