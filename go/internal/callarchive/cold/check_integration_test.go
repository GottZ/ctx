//go:build integration

package cold

import (
	"bytes"
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/callarchive"
	"github.com/GottZ/ctx/internal/callarchive/arcfile"
	"github.com/GottZ/ctx/internal/provenance"
	"github.com/GottZ/ctx/internal/store"
)

// checks is a Checker that checks without a child process.
func (f *packFixture) checks(h testHooks) *Checker {
	return &Checker{Pool: f.pool, Ask: func(ctx context.Context, tried map[string]time.Time) (*Checked, error) {
		return Check(ctx, f.options(h), tried)
	}}
}

// check has one file checked and returns its day and those that do not pass, as
// "day state".
func check(t *testing.T, c *Checker) (day string, unfit []string, files []callarchive.UnfitFile) {
	t.Helper()
	last, files, err := c.Check(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, u := range files {
		unfit = append(unfit, u.Day.Format(time.DateOnly)+" "+u.State)
	}
	day, _, _ = strings.Cut(last.File, ".")
	return day, unfit, files
}

// threeDays packs three days, each a moment after the one before.
func (f *packFixture) threeDays(t *testing.T) (days []string, files []*Result) {
	t.Helper()
	for i := range 3 {
		start := packDay.AddDate(0, 0, i)
		for n := range 4 {
			f.row(t, start.Add(time.Duration(n)*time.Hour), n)
		}
		res, err := Pack(context.Background(), f.options(testHooks{}), start)
		if err != nil {
			t.Fatal(err)
		}
		days, files = append(days, start.Format(time.DateOnly)), append(files, res)
	}
	return days, files
}

// flip changes one bit in the middle of a file, and neither its size nor its time.
func flip(t *testing.T, path string) {
	t.Helper()
	st, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	b[len(b)/2] ^= 1
	if err := errors.Join(os.WriteFile(path, b, 0o600), os.Chtimes(path, st.ModTime(), st.ModTime())); err != nil {
		t.Fatal(err)
	}
}

// TestFilesAreCheckedInTurn (#698, layer 5 A): each run checks one file, that whose last
// check is the longest ago. A flipped bit and a file that is gone are found when it is
// their turn, are said with the day, since when and what to do, and stay as they are;
// nothing in the directory or the table changes. The right file put back is found as well.
func TestFilesAreCheckedInTurn(t *testing.T) {
	f := newPackFixture(t)
	c := f.checks(testHooks{})
	if day, unfit, _ := check(t, c); day != "" || len(unfit) != 0 || len(f.files(t)) != 0 {
		t.Fatalf("nothing is packed: %q %q, files %q", day, unfit, f.files(t))
	}
	days, res := f.threeDays(t)
	if _, err := Drop(context.Background(), f.options(testHooks{}), packDay.AddDate(0, 0, 2)); err != nil {
		t.Fatal(err)
	}
	var turns []string
	for range 4 {
		day, unfit, _ := check(t, c)
		if turns = append(turns, day); len(unfit) != 0 {
			t.Errorf("%s: %q", day, unfit)
		}
	}
	if want := []string{days[0], days[1], days[2], days[0]}; !slices.Equal(turns, want) {
		t.Errorf("checked %q, want %q", turns, want)
	}

	second := t.TempDir()
	path := func(i int) string { return filepath.Join(f.dir, res[i].File) }
	for i := range res {
		b, err := os.ReadFile(path(i))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(second, res[i].File), b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	flip(t, path(1))
	if err := os.Remove(path(2)); err != nil {
		t.Fatal(err)
	}
	before, table := f.files(t), f.table(t)
	if day, unfit, files := check(t, c); day != days[1] || !slices.Equal(unfit, []string{days[1] + " damaged"}) || files[0].OnlyCopy ||
		!strings.Contains(files[0].Reason, "SHA-256") || !strings.Contains(files[0].Reason, `ctx manage call-archive-apply '' '{"day":"`+days[1]+`"}'`) || files[0].File != res[1].File {
		t.Errorf("a flipped bit: %s %+v", day, files)
	}
	day, unfit, files := check(t, c)
	if day != days[2] || !slices.Equal(unfit, []string{days[1] + " damaged", days[2] + " missing"}) || !files[1].OnlyCopy || !strings.Contains(files[1].Reason, "the only place") {
		t.Errorf("a file that is gone: %s %+v", day, files)
	}
	// Found again they are what they were, since when they were; also for a server that
	// has just started.
	f.exec(t, `UPDATE context_call_archive_copies SET checked_at = checked_at - interval '1 hour', note = replace(note, extract(year FROM now())::text || '-', '2020-')`)
	for _, c := range []*Checker{c, f.checks(testHooks{})} {
		for range 3 {
			_, unfit, files = check(t, c)
		}
		if !slices.Equal(unfit, []string{days[1] + " damaged", days[2] + " missing"}) || files[0].Since.Year() != 2020 || files[1].Since.Year() != 2020 {
			t.Errorf("found again: %+v", files)
		}
	}
	if !slices.Equal(f.files(t), before) || f.table(t) != table {
		t.Errorf("the checks have changed something: files %q, before %q", f.files(t), before)
	}

	for i := 1; i < 3; i++ {
		b, err := os.ReadFile(filepath.Join(second, res[i].File))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path(i), b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for range 3 {
		_, unfit, _ = check(t, c)
	}
	var clean int
	if err := f.pool.QueryRow(context.Background(), `SELECT count(*) FROM context_call_archive_copies WHERE state = 'present' AND note IS NULL`).Scan(&clean); err != nil || len(unfit) != 0 || clean != 3 {
		t.Errorf("the right files are back: %q, %d are present (%v)", unfit, clean, err)
	}
}

// TestNoDayGoesByADamagedFile: what a check found holds for the drop, by command and by
// the janitor, also when the file looks right again: a file counts once it has been
// checked. And a check that passed is not one of the drop: that reads the file itself.
func TestNoDayGoesByADamagedFile(t *testing.T) {
	f := newPackFixture(t)
	ids := f.seed(t, 12)
	f.alone(t)
	f.row(t, packDay.AddDate(0, 0, 10), 1)
	res := f.pack(t, testHooks{})
	path := filepath.Join(f.dir, res.File)
	whole, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	c := f.checks(testHooks{})
	stays := func(when, why string) {
		t.Helper()
		_, err := Drop(context.Background(), f.options(testHooks{}), packDay)
		var no *Refusal
		if !errors.As(err, &no) || !strings.Contains(no.Reason, why) {
			t.Errorf("%s: %v", when, err)
		}
		for name, p := range due(t) {
			if s := f.janitor(t, true, p); s.DaysKept != 1 || !slices.Equal(f.dayIDs(t), ids) {
				t.Errorf("%s, %s: %d days are kept, %d rows", when, name, s.DaysKept, len(f.dayIDs(t)))
			}
		}
	}
	flip(t, path)
	if _, unfit, _ := check(t, c); len(unfit) != 1 {
		t.Fatalf("%q", unfit)
	}
	stays("the check found it damaged", "as damaged")
	if err := os.WriteFile(path, whole, 0o600); err != nil {
		t.Fatal(err)
	}
	stays("the right file is there, and not checked", "as damaged")
	if _, unfit, _ := check(t, c); len(unfit) != 0 {
		t.Fatalf("%q", unfit)
	}
	flip(t, path)
	stays("it was whole at the last check", "is damaged")
	if err := os.WriteFile(path, whole, 0o600); err != nil {
		t.Fatal(err)
	}
	check(t, c)
	f.janitor(t, true, due(t)["by age"])
	if len(f.dayIDs(t)) != 0 {
		t.Errorf("checked and whole: %d rows are in the table", len(f.dayIDs(t)))
	}
	f.once(t, ids)
}

// badSector is a disk that does not give one file.
type badSector struct {
	disk
	name string
	bad  *bool
}

func (d badSector) Open(name string) (io.ReadCloser, error) {
	f, err := d.disk.Open(name)
	if err == nil && name == d.name && *d.bad {
		return noBytes{f, name}, nil
	}
	return f, err
}

type noBytes struct {
	io.ReadCloser
	name string
}

func (f noBytes) Read([]byte) (int, error) {
	return 0, &fs.PathError{Op: "read", Path: f.name, Err: syscall.EIO}
}

// TestAFileTheDiskDoesNotGive: it is not called damaged, which would keep its day out of
// the way of a drop for good, it is said, and it does not stand before the others.
func TestAFileTheDiskDoesNotGive(t *testing.T) {
	f := newPackFixture(t)
	days, res := f.threeDays(t)
	bad := true
	c := f.checks(testHooks{disk: func(d disk) disk { return badSector{d, res[0].File, &bad} }})
	var turns []string
	for range 4 {
		day, unfit, files := check(t, c)
		if turns = append(turns, day); !slices.Equal(unfit, []string{days[0] + " unreadable"}) || !strings.Contains(files[0].Reason, "input/output error") {
			t.Errorf("%s: %+v", day, files)
		}
	}
	if want := []string{days[0], days[1], days[2], days[0]}; !slices.Equal(turns, want) {
		t.Errorf("checked %q, want %q", turns, want)
	}
	var present int
	if err := f.pool.QueryRow(context.Background(), `SELECT count(*) FROM context_call_archive_copies WHERE state = 'present'`).Scan(&present); err != nil || present != 3 {
		t.Errorf("%d are present in the catalog (%v)", present, err)
	}
	bad = false
	var unfit []string
	for range 3 {
		_, unfit, _ = check(t, c)
	}
	if len(unfit) != 0 {
		t.Errorf("the disk gives it again: %q", unfit)
	}
	// A directory that is not there says nothing about its files.
	c.Ask = func(ctx context.Context, tried map[string]time.Time) (*Checked, error) {
		o := f.options(testHooks{})
		o.Dir = filepath.Join(f.dir, "nope")
		return Check(ctx, o, tried)
	}
	if last, files, err := c.Check(context.Background()); err == nil || files == nil || len(files) != 0 || last.File != "" {
		t.Errorf("without its directory: %+v %+v %v", last, files, err)
	}
}

// awayDisk is a disk whose file is put away at the moment that somebody opens it.
type awayDisk struct {
	disk
	name string
	away func()
}

func (d awayDisk) Open(name string) (io.ReadCloser, error) {
	if name == d.name {
		d.away()
	}
	return d.disk.Open(name)
}

func (d awayDisk) Stat(name string) (fs.FileInfo, error) {
	if name == d.name {
		d.away()
	}
	return d.disk.Stat(name)
}

// TestAFileThatIsPutAwayStaysSo (L2 of the review of #928): an operator puts a file away
// and says where, while a run is about to read it. The run does not find it. That it is
// missing does not take the place of what the operator has said.
func TestAFileThatIsPutAwayStaysSo(t *testing.T) {
	ctx := context.Background()
	for name, run := range map[string]func(o Options, id string) error{
		"check": func(o Options, _ string) error { _, err := Check(ctx, o, nil); return err },
		"drop":  func(o Options, _ string) error { _, err := Drop(ctx, o, packDay); return err },
		"apply": func(o Options, id string) error { _, err := Apply(ctx, o, ApplyRequest{Archive: id}); return err },
	} {
		t.Run(name, func(t *testing.T) {
			f := newPackFixture(t)
			ids := f.seed(t, 6)
			slices.Sort(ids)
			res := f.pack(t, testHooks{})
			if name == "apply" { // without an order it reads only what did not pass before
				f.exec(t, `UPDATE context_call_archive_copies SET state = 'damaged'`)
			}
			var away bool
			err := run(f.options(testHooks{disk: func(d disk) disk {
				return awayDisk{d, res.File, func() {
					if away {
						return
					}
					away = true
					if n, err := store.SetArchiveFilesOffline(ctx, f.pool, "", &packDay, "in the safe"); err != nil {
						t.Errorf("%v %v", n, err)
					}
					if err := os.Rename(filepath.Join(f.dir, res.File), filepath.Join(f.dir, "..", filepath.Base(f.dir)+".safe")); err != nil {
						t.Error(err)
					}
				}}
			}}), res.ID)
			t.Cleanup(func() { _ = os.Remove(filepath.Join(f.dir, "..", filepath.Base(f.dir)+".safe")) })
			var state, note string
			if err := f.pool.QueryRow(ctx, `SELECT state, coalesce(note, '') FROM context_call_archive_copies`).Scan(&state, &note); err != nil {
				t.Fatal(err)
			}
			if !away || state != copyOffline || note != "in the safe" || (name == "drop") != (err != nil) || !slices.Equal(f.dayIDs(t), ids) {
				t.Errorf("after %v: the catalog says %q, %q; %d of 6 rows", err, state, note, len(f.dayIDs(t)))
			}
		})
	}
}

// TestAnotherWholeFileTakesNoDay (L6 of the review of #928): in the place of the packed
// file lies one that is whole in itself, of the same archive, with the same rows and as
// long as the catalog says. Only its bytes are others, so only the SHA-256 tells it.
func TestAnotherWholeFileTakesNoDay(t *testing.T) {
	ctx := context.Background()
	f := newPackFixture(t)
	ids := f.seed(t, 6)
	slices.Sort(ids)
	res := f.pack(t, testHooks{})
	path := filepath.Join(f.dir, res.File)
	whole, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	skip := func(*arcfile.Row) error { return nil }
	idx, err := arcfile.Read(bytes.NewReader(whole), arcfile.ReaderOptions{}, skip)
	if err != nil {
		t.Fatal(err)
	}
	var twin bytes.Buffer
	later := time.Now().Add(time.Hour)
	if _, _, err := arcfile.Rewrite(&twin, bytes.NewReader(whole), arcfile.Header{CreatedAt: &later, CtxVersion: provenance.BuildVersion(), Migration: idx.Migration, Archive: idx.Archive},
		arcfile.WriterOptions{}, func(n int) bool { return n < len(idx.Frames) }, func(*arcfile.Row) (bool, error) { return true, nil }, func() any {
			return struct {
				Rows int `json:"rows"`
			}{6}
		}); err != nil {
		t.Fatal(err)
	}
	if other, err := arcfile.Read(bytes.NewReader(twin.Bytes()), arcfile.ReaderOptions{}, skip); err != nil || other.Rows != idx.Rows || other.File.SHA256 == res.SHA256 {
		t.Fatalf("the other file is not one: %+v, %v", other, err)
	}
	if err := os.WriteFile(path, twin.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	f.exec(t, `UPDATE context_call_archive_cold SET file_bytes = $1`, twin.Len())
	for name, run := range map[string]func() error{
		"drop":  func() error { _, err := Drop(ctx, f.options(testHooks{}), packDay); return err },
		"check": func() error { _, err := Check(ctx, f.options(testHooks{}), nil); return err },
		"apply": func() error { _, err := Apply(ctx, f.options(testHooks{}), ApplyRequest{Archive: res.ID}); return err },
	} {
		// A drop reads only a file that passed before, and an apply without an order only one
		// that did not.
		f.exec(t, `UPDATE context_call_archive_copies SET note = NULL, state = $1`, map[bool]string{true: "damaged", false: copyPresent}[name == "apply"])
		err := run()
		if (name == "drop") != (err != nil) || !slices.Contains(f.catalog(t), "copy "+res.File+" damaged") || !slices.Equal(f.dayIDs(t), ids) {
			t.Errorf("%s: %v; catalog %q, %d of 6 rows", name, err, f.catalog(t), len(f.dayIDs(t)))
		}
	}
}
