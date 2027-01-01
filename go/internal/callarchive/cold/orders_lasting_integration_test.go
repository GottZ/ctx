//go:build integration

// What a copy of erasure orders has to be before it counts, and what CopyOrders and the
// status say when it is not that (#698).
package cold

import (
	"errors"
	"slices"
	"strings"
	"testing"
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

func (d askedDisk) Names() ([]string, error) {
	names, err := d.disk.Names()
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
	if want := []string{"sync the names", "remove " + before}; !slices.Equal(asked, want) {
		t.Errorf("the disk was asked to %q, want %q", asked, want)
	}
	// One sync is for all the names that a run found.
	f.clear(t, "pk-b")
	f.clear(t, "pk-gone")
	f.copyOrders(t, testHooks{})
	if c := run("", refusing("")); f.missing(t, c) != 0 || c.Error != "" || !slices.Equal(asked, []string{"sync the names"}) {
		t.Errorf("three copies that are there: %+v, the disk was asked to %q", c, asked)
	}
	// It is for none that came since, from a run that has lost its lock and not yet ended.
	syncs := 0
	if c := run(after, func(call string) error {
		if call != "sync the names" {
			return nil
		}
		syncs++
		return refusing(map[bool]string{true: "sync"}[syncs > 1])(call)
	}); f.missing(t, c) != 2 || !strings.Contains(c.Error, errGone.Error()) {
		t.Errorf("a name that came behind the sync: %+v, %d missing, want its two orders", c, f.missing(t, c))
	}
}
