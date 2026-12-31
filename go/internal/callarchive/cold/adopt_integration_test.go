//go:build integration

package cold

import (
	"context"
	"errors"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
)

// onDisk is every file of the directory and what is in it, but for the marker.
func (f *packFixture) onDisk(t testing.TB) map[string]string {
	t.Helper()
	all := map[string]string{}
	for _, e := range must(os.ReadDir(f.dir)) {
		switch {
		case e.Name() == markerName:
		case !e.Type().IsRegular():
			all[e.Name()] = e.Type().String()
		default:
			all[e.Name()] = string(must(os.ReadFile(filepath.Join(f.dir, e.Name()))))
		}
	}
	return all
}

// adopt runs Adopt, which must neither take a file away nor change one.
func (f *packFixture) adopt(t testing.TB, q AdoptRequest) (*Adopted, error) {
	t.Helper()
	before := f.onDisk(t)
	res, err := Adopt(context.Background(), f.options(testHooks{}), q)
	if !maps.Equal(before, f.onDisk(t)) {
		t.Error("adopt changed the directory")
	}
	return res, err
}

// fate is what became of the file name: its state, or why it stays out.
func fate(t testing.TB, res *Adopted, name string) string {
	t.Helper()
	i := slices.IndexFunc(res.Files, func(f AdoptedFile) bool { return f.File == name })
	if i < 0 {
		t.Fatalf("nothing about %s: %+v", name, res.Files)
	}
	return res.Files[i].State + res.Files[i].Reason
}

func (f *packFixture) states(t testing.TB) []string {
	t.Helper()
	return must(collect[string](f.pool.Query(context.Background(), `SELECT format('%s p%s g%s %s', range_start::date, part, generation, state) FROM context_call_archive_cold ORDER BY range_start, part`)))
}

// forget empties the catalog, as that of a dump from before the first packing is.
func (f *packFixture) forget(t testing.TB) {
	t.Helper()
	for _, table := range []string{"stores", "cold", "copies", "erasures", "erasure_targets"} {
		f.exec(t, `TRUNCATE context_call_archive_`+table+` CASCADE`)
	}
}

const noRows = `DELETE FROM context_call_archive WHERE created_at >= '2026-12-10Z' AND created_at < '2026-12-11Z'`

// TestAdoptAfterARestore: a dump without the archive's rows (backup.sh), then two days
// go into files and a purge runs, then everything is lost but the directory.
func TestAdoptAfterARestore(t *testing.T) {
	f := newPackFixture(t)
	ctx := context.Background()
	f.seed(t, 12)
	kept := must(collect[string](f.pool.Query(ctx, `SELECT id::text FROM context_call_archive WHERE created_at >= $1 AND created_at < $2 AND NOT coalesce('pk-a' = ANY(scopes), false) ORDER BY id`, packDay, packDay.AddDate(0, 0, 1))))
	dump := f.dumpDatabase(t, false)
	next := packDay.AddDate(0, 0, 1)
	first := f.pack(t, testHooks{})
	f.drop(t, testHooks{})
	second := must(Pack(ctx, f.options(testHooks{}), next))
	must(Drop(ctx, f.options(testHooks{}), next))
	f.purge(t, "pk-a")

	g := *f
	g.dsn = restores["into a new database"](t, f, dump)
	g.pool = must(pgxpool.New(ctx, g.dsn))
	t.Cleanup(g.pool.Close)
	g.exec(t, `INSERT INTO context_call_archive_cold (id, range_start, range_end, state) VALUES (uuidv7(), $1, $2, 'packing')`, packDay, next)

	// Without adopt the restored database neither writes there nor removes anything.
	before, mark := g.onDisk(t), string(must(os.ReadFile(filepath.Join(g.dir, markerName))))
	id := g.row(t, packDay.AddDate(0, 0, -3), 1)
	var no *Refusal
	if _, err := Pack(ctx, g.options(testHooks{}), packDay.AddDate(0, 0, -3)); !errors.As(err, &no) || !strings.Contains(no.Reason, "belongs to another database") {
		t.Fatalf("pack: %v", err)
	}
	if _, err := Tidy(ctx, g.options(testHooks{})); !errors.As(err, &no) || !strings.Contains(no.Reason, "belongs to another database") {
		t.Fatalf("the start of ctxd: %v", err)
	}
	g.exec(t, `DELETE FROM context_call_archive WHERE id = $1::uuid`, id)
	// The refusal left the day owed a file, as it has since #934.
	if got := g.states(t); !slices.Equal(got, []string{"2026-12-07 p1 g0 packing", "2026-12-10 p1 g0 packing"}) {
		t.Fatalf("after a refused packing: %q", got)
	}
	g.exec(t, `DELETE FROM context_call_archive_cold WHERE range_start = $1`, packDay.AddDate(0, 0, -3))
	same := func(when string) {
		t.Helper()
		if !maps.Equal(before, g.onDisk(t)) || mark != string(must(os.ReadFile(filepath.Join(g.dir, markerName)))) {
			t.Fatalf("%s: the directory changed", when)
		}
		if got := g.states(t); !slices.Equal(got, []string{"2026-12-10 p1 g0 packing"}) {
			t.Fatalf("%s: %q", when, got)
		}
	}
	same("without adopt")

	res, err := g.adopt(t, AdoptRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if res.OtherDatabase == "" || !strings.Contains(fate(t, res, first.File), "by an order that this database does not have") || !strings.Contains(fate(t, res, second.File), "in the file alone") {
		t.Fatalf("%+v", res)
	}
	same("a dry run")
	for _, q := range []AdoptRequest{{Apply: true, DeletionsRepeated: true}, {Apply: true, DeletionsRepeated: true, Store: newID()}} {
		if _, err := g.adopt(t, q); !errors.As(err, &no) || !strings.Contains(no.Reason, "Nothing was written") {
			t.Fatalf("%+v: %v", q, err)
		}
		same("a directory of another database")
	}

	g.purge(t, "pk-a") // the deletion that the dump does not know, run again
	if res, err = g.adopt(t, AdoptRequest{Apply: true, DeletionsRepeated: true, Store: res.Store}); err != nil {
		t.Fatal(err)
	}
	if fate(t, res, first.File) != "cold" || fate(t, res, second.File) != "cold" {
		t.Fatalf("%+v", res)
	}
	if got := g.states(t); !slices.Equal(got, []string{"2026-12-10 p1 g1 cold", "2026-12-11 p1 g1 cold"}) {
		t.Fatalf("%q", got)
	}
	if n := g.openOrders(t); n == 0 {
		t.Fatal("no order names the files: a reader shows deleted rows")
	}
	if _, err := Apply(ctx, g.options(testHooks{}), ApplyRequest{}); err != nil {
		t.Fatal(err)
	}
	g.once(t, kept)
	if res, err = g.adopt(t, AdoptRequest{Apply: true}); err != nil || len(res.Files) != 0 || res.OtherDatabase != "" {
		t.Fatalf("again: %+v, %v", res, err)
	}
	if _, err := Drop(ctx, f.options(testHooks{}), packDay); err == nil {
		if _, _, err = openPlace(ctx, f.options(testHooks{})); err == nil {
			t.Error("the other database still writes to the directory")
		}
	}
}

// TestAdoptOneDay is what becomes of a file by what the table and the directory have.
func TestAdoptOneDay(t *testing.T) {
	word := AdoptRequest{Apply: true, DeletionsRepeated: true}
	for name, tc := range map[string]struct {
		lost  func(t *testing.T, f *packFixture, res *Result)
		q     AdoptRequest
		want  string // of the file: its state, or a part of the reason
		after []string
	}{
		"the table has the rows, and the day is owed a file": {
			lost: func(t *testing.T, f *packFixture, _ *Result) {
				f.forget(t)
				f.exec(t, `INSERT INTO context_call_archive_cold (id, range_start, range_end, state) VALUES (uuidv7(), $1, $2, 'packing')`, packDay, packDay.AddDate(0, 0, 1))
			},
			q: AdoptRequest{Apply: true}, want: "packed", after: []string{"2026-12-10 p1 g1 packed"},
		},
		"a chunk without rows": {
			lost: func(t *testing.T, f *packFixture, _ *Result) { f.forget(t); f.exec(t, noRows) },
			q:    word, want: "cold", after: []string{"2026-12-10 p1 g1 cold"},
		},
		"a chunk without rows, and an order can be missing": {
			lost: func(t *testing.T, f *packFixture, _ *Result) { f.forget(t); f.exec(t, noRows) },
			q:    AdoptRequest{Apply: true}, want: "in the file alone", after: []string{},
		},
		"the catalog knows the file, and the table lost the day": {
			lost: func(t *testing.T, f *packFixture, _ *Result) { f.exec(t, noRows) },
			q:    word, want: "cold", after: []string{"2026-12-10 p1 g1 cold"},
		},
		"a dump that was taken while the day was packed": {
			lost: func(t *testing.T, f *packFixture, res *Result) {
				f.forget(t)
				f.exec(t, noRows)
				f.exec(t, `INSERT INTO context_call_archive_cold (id, range_start, range_end, state, attempt) VALUES ($1::uuid, $2, $3, 'packing', $4::uuid)`, res.ID, packDay, packDay.AddDate(0, 0, 1), strings.Split(res.File, ".")[3])
			},
			q: word, want: "cold", after: []string{"2026-12-10 p1 g1 cold"},
		},
		"a chunk without rows, and an order from before the file": {
			lost: func(t *testing.T, f *packFixture, _ *Result) {
				f.forget(t)
				f.exec(t, noRows)
				// Its as_of is after the rows were written, so by its words it takes them.
				f.exec(t, `INSERT INTO context_call_archive_erasures (deletion_id, reason, covers, scopes, as_of, created_at) VALUES (uuidv7(), 'clear', 'scopes', '{pk-a}', now(), $1)`, packDay)
			},
			q: word, want: "whether they were deleted cannot be told", after: []string{},
		},
		"two packings of the day": {
			lost: func(t *testing.T, f *packFixture, _ *Result) { f.forget(t); f.pack(t, testHooks{}); f.forget(t) },
			q:    word, want: "files of two packings", after: []string{},
		},
		"two files of one generation": {
			lost: func(t *testing.T, f *packFixture, res *Result) {
				f.forget(t)
				f.twin(t, res.File, "g1")
			},
			q: word, want: "two files of the highest generation", after: []string{},
		},
		"two files of one generation, and one is damaged": {
			lost: func(t *testing.T, f *packFixture, res *Result) { f.forget(t); f.spoil(t, f.twin(t, res.File, "g1")) },
			q:    word, want: "cannot be told", after: []string{},
		},
		"the catalog has it as packed, the table lost the day, and a later generation is damaged": {
			lost: func(t *testing.T, f *packFixture, res *Result) { f.exec(t, noRows); f.twin(t, res.File, "g2") },
			q:    word, want: "another file of the day stays out", after: []string{"2026-12-10 p1 g1 packed"},
		},
		"rows that came later": {
			lost: func(t *testing.T, f *packFixture, _ *Result) { f.forget(t); f.exec(t, noRows); f.row(t, packDay, 3) },
			q:    word, want: "cold", after: []string{"2026-12-10 p1 g1 cold", "2026-12-10 p2 g0 packing"},
		},
		"some of the rows": {
			lost: func(t *testing.T, f *packFixture, res *Result) {
				f.forget(t)
				f.exec(t, noRows+` AND created_at > '2026-12-10 12:00Z'`)
			},
			q: word, want: "are nowhere else", after: []string{},
		},
		"another content": {
			lost: func(t *testing.T, f *packFixture, _ *Result) {
				f.forget(t)
				f.exec(t, `UPDATE context_call_archive SET model = 'other' WHERE created_at = $1`, packDay)
			},
			q: word, want: "another content", after: []string{},
		},
		"a damaged file of an owed day": {
			lost: func(t *testing.T, f *packFixture, res *Result) {
				f.forget(t)
				f.exec(t, `INSERT INTO context_call_archive_cold (id, range_start, range_end, state) VALUES (uuidv7(), $1, $2, 'packing')`, packDay, packDay.AddDate(0, 0, 1))
				f.spoil(t, res.File)
			},
			q: word, want: "does not pass its check", after: []string{"2026-12-10 p1 g0 packing"},
		},
		"a file under the name of another day": {
			lost: func(t *testing.T, f *packFixture, res *Result) {
				f.forget(t)
				if err := os.Rename(filepath.Join(f.dir, res.File), filepath.Join(f.dir, strings.Replace(res.File, "12-10", "12-09", 1))); err != nil {
					t.Fatal(err)
				}
				res.File = strings.Replace(res.File, "12-10", "12-09", 1)
			},
			q: word, want: "does not pass its check", after: []string{},
		},
		"a file that is a link": {
			lost: func(t *testing.T, f *packFixture, res *Result) {
				f.forget(t)
				if err := errors.Join(os.Rename(filepath.Join(f.dir, res.File), filepath.Join(f.dir, "elsewhere")), os.Symlink("elsewhere", filepath.Join(f.dir, res.File))); err != nil {
					t.Fatal(err)
				}
			},
			q: word, want: "no finished file", after: []string{},
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newPackFixture(t)
			f.seed(t, 12)
			packed := f.pack(t, testHooks{})
			tc.lost(t, f, packed)
			before, table := f.catalog(t), f.table(t)
			dry := tc.q
			dry.Apply = false
			for _, q := range []AdoptRequest{dry, tc.q} {
				res, err := f.adopt(t, q)
				if err != nil {
					t.Fatal(err)
				}
				if got := fate(t, res, packed.File); got != tc.want && (got == "packed" || got == "cold" || !strings.Contains(got, tc.want)) {
					t.Errorf("apply %v: %q, want %q", q.Apply, got, tc.want)
				}
				if !q.Apply && !slices.Equal(before, f.catalog(t)) {
					t.Error("a dry run changed the catalog")
				}
			}
			if got := f.states(t); !slices.Equal(got, tc.after) {
				t.Errorf("the catalog: %q, want %q", got, tc.after)
			}
			if f.table(t) != table {
				t.Error("the table changed")
			}
		})
	}
}

// twin copies a file under the name of another attempt and generation, which the header
// of the copy does not follow.
func (f *packFixture) twin(t testing.TB, name, generation string) string {
	t.Helper()
	part := strings.Split(name, ".")
	part[2], part[3] = generation, newID()
	if err := os.WriteFile(filepath.Join(f.dir, strings.Join(part, ".")), must(os.ReadFile(filepath.Join(f.dir, name))), 0o600); err != nil {
		t.Fatal(err)
	}
	return strings.Join(part, ".")
}

// atOpen does something when the n-th file is opened.
type atOpen struct {
	disk
	n  *int
	do func()
}

func (d atOpen) Open(name string) (io.ReadCloser, error) {
	if *d.n--; *d.n == 0 {
		d.do()
	}
	return d.disk.Open(name)
}

// TestAdoptBesideADeletion: the rows go after the table was asked which it has, and
// before they are read. The file then holds deleted rows that nothing had counted.
func TestAdoptBesideADeletion(t *testing.T) {
	f := newPackFixture(t)
	f.seed(t, 12)
	packed := f.pack(t, testHooks{})
	f.forget(t)
	n := 2 // the file is opened to be checked, and then to be held against the table
	res, err := Adopt(context.Background(), f.options(testHooks{disk: func(d disk) disk {
		return atOpen{d, &n, func() { f.exec(t, noRows) }}
	}}), AdoptRequest{Apply: true})
	if err != nil {
		t.Fatal(err)
	}
	if got := fate(t, res, packed.File); !strings.Contains(got, "changed while") || len(f.states(t)) != 0 {
		t.Fatalf("%q, the catalog: %q", got, f.states(t))
	}
}

// TestAdoptARetiredPlace: also a run that only reports is refused there.
func TestAdoptARetiredPlace(t *testing.T) {
	f := newPackFixture(t)
	f.seed(t, 12)
	f.pack(t, testHooks{})
	f.exec(t, `UPDATE context_call_archive_stores SET retired_at = now()`)
	for _, apply := range []bool{false, true} {
		var no *Refusal
		if _, err := f.adopt(t, AdoptRequest{Apply: apply}); !errors.As(err, &no) || !strings.Contains(no.Reason, "has retired") {
			t.Errorf("apply %v: %v", apply, err)
		}
	}
}

// spoil turns one byte in the middle of a file.
func (f *packFixture) spoil(t testing.TB, name string) {
	t.Helper()
	at := filepath.Join(f.dir, name)
	b := must(os.ReadFile(at))
	b[len(b)/2] ^= 0x40
	if err := errors.Join(os.Chmod(at, 0o600), os.WriteFile(at, b, 0o600)); err != nil {
		t.Fatal(err)
	}
}

// TestAdoptGenerations: the file was written anew after the dump, and the one before it
// lies there still, or again. Its rows were deleted on command.
func TestAdoptGenerations(t *testing.T) {
	word := AdoptRequest{Apply: true, DeletionsRepeated: true}
	for name, tc := range map[string]struct {
		knows1, spoil2 bool
		want1, want2   string // "": nothing is said of it
		after          []string
	}{
		"the catalog knows the first": {true, false, "", "cold", []string{"2026-12-10 p1 g2 cold"}},
		"the catalog knows neither":   {false, false, "there is a later generation", "cold", []string{"2026-12-10 p1 g2 cold"}},
		"the second is damaged":       {false, true, "cannot be told", "does not pass its check", []string{}},
	} {
		t.Run(name, func(t *testing.T) {
			f := newPackFixture(t)
			f.seed(t, 12)
			one := f.pack(t, testHooks{})
			f.drop(t, testHooks{})
			first := must(os.ReadFile(filepath.Join(f.dir, one.File)))
			dump := f.dumpDatabase(t, false)
			f.purge(t, "pk-a")
			two := f.one(t, testHooks{})
			_, left := f.current(t)
			if err := os.WriteFile(filepath.Join(f.dir, one.File), first, 0o600); err != nil {
				t.Fatal(err)
			}
			if tc.knows1 {
				restores["the catalog alone"](t, f, dump)
				// A copy in a place that was given up holds the deleted rows as well.
				f.exec(t, `WITH s AS (INSERT INTO context_call_archive_stores (id, place, retired_at) VALUES (uuidv7(), '/old', now()) RETURNING id)
				  INSERT INTO context_call_archive_copies (archive_id, generation, store_id, file_name, file_bytes, file_sha256, state)
				  SELECT p.archive_id, p.generation, s.id, p.file_name, p.file_bytes, p.file_sha256, 'offline' FROM context_call_archive_copies p, s`)
			} else {
				f.forget(t)
			}
			if tc.spoil2 {
				f.spoil(t, two.File)
			}
			res, err := f.adopt(t, word)
			if err != nil {
				t.Fatal(err)
			}
			for file, want := range map[string]string{one.File: tc.want1, two.File: tc.want2} {
				if want != "" && !strings.Contains(fate(t, res, file), want) {
					t.Errorf("%s: %q, want %q", file, fate(t, res, file), want)
				}
			}
			if got := f.states(t); !slices.Equal(got, tc.after) {
				t.Fatalf("the catalog: %q, want %q", got, tc.after)
			}
			if old := must(collect[string](f.pool.Query(context.Background(), `SELECT state FROM context_call_archive_copies WHERE generation = 1`))); tc.knows1 && !slices.Equal(old, []string{"replaced", "replaced"}) {
				t.Errorf("the copies of the first: %q", old)
			}
			if len(tc.after) > 0 {
				f.once(t, slices.Sorted(maps.Keys(left)))
			}
		})
	}
}
