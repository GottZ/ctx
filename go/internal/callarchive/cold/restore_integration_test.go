//go:build integration

package cold

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/callarchive/arcfile"
	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
	"github.com/GottZ/ctx/internal/testtree"
)

// logged collects what the test writes to the log.
func logged(t *testing.T) *bytes.Buffer {
	t.Helper()
	log, before := new(bytes.Buffer), slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(log, nil)))
	t.Cleanup(func() { slog.SetDefault(before) })
	return log
}

// dumpDatabase is a pg_dump of f's database, by the program itself, into a file
// beside the server; without the rows of the archive, as backup.sh does it, unless
// withRows.
func (f *packFixture) dumpDatabase(t *testing.T, withRows bool) (dump string) {
	t.Helper()
	dump = "/tmp/" + strings.TrimPrefix(must(url.Parse(f.dsn)).Path, "/") + ".dump"
	args := []string{"-Fc", "-f", dump}
	if !withRows {
		args = append(args, "--exclude-table-data=public.context_call_archive", "--exclude-table-data=_timescaledb_internal._hyper_*")
	}
	f.client(t, f.dsn, "pg_dump", args...)
	return dump
}

// client runs a program of PostgreSQL, which has to succeed.
func (f *packFixture) client(t *testing.T, dsn, program string, args ...string) {
	t.Helper()
	if code, out := testdb.RunClientTool(t, dsn, program, args...); code != 0 {
		t.Fatalf("%s %q: exit %d: %s", program, args, code, out)
	}
}

// restores are the ways a dump comes back: each brings it into the database and
// returns that database's address, which is the same one but in the last.
var restores = map[string]func(t *testing.T, f *packFixture, dump string) (dsn string){
	"the catalog alone": func(t *testing.T, f *packFixture, dump string) string {
		args := []string{"--data-only", "--disable-triggers"}
		for _, table := range []string{"stores", "cold", "copies", "erasures", "erasure_targets"} {
			f.exec(t, `TRUNCATE context_call_archive_`+table+` CASCADE`)
			args = append(args, "-t", "context_call_archive_"+table)
		}
		f.client(t, f.dsn, "pg_restore", append(args, dump)...)
		return f.dsn
	},
	"over what is there": func(t *testing.T, f *packFixture, dump string) string {
		// What --clean asks of a hypertable and its chunks TimescaleDB refuses, and
		// pg_restore goes on: the end of it is 1 and this line, and nothing else.
		if code, out := testdb.RunClientTool(t, f.dsn, "pg_restore", "--clean", "--if-exists", dump); code != 1 || !strings.Contains(out, "warning: errors ignored on restore: ") {
			t.Fatalf("pg_restore --clean: exit %d: %s", code, out)
		}
		return f.dsn
	},
	"into an empty schema": func(t *testing.T, f *packFixture, dump string) string {
		for _, sql := range []string{`DROP EXTENSION timescaledb CASCADE`, `DROP SCHEMA public CASCADE`, `CREATE SCHEMA public`, `CREATE EXTENSION timescaledb`, `SELECT timescaledb_pre_restore()`} {
			f.client(t, f.dsn, "psql", "-c", sql)
		}
		f.client(t, f.dsn, "pg_restore", dump)
		f.client(t, f.dsn, "psql", "-c", `SELECT timescaledb_post_restore()`)
		return f.dsn
	},
	"into a new database": func(t *testing.T, f *packFixture, dump string) string {
		u := must(url.Parse(f.dsn))
		name := strings.TrimPrefix(u.Path, "/") + "_restored"
		f.exec(t, `CREATE DATABASE `+name)
		t.Cleanup(func() {
			_, _ = f.pool.Exec(context.Background(), `DROP DATABASE IF EXISTS `+name+` WITH (FORCE)`)
		})
		u.Path = "/" + name
		for _, sql := range []string{`CREATE EXTENSION IF NOT EXISTS timescaledb`, `SELECT timescaledb_pre_restore()`} {
			f.client(t, u.String(), "psql", "-c", sql)
		}
		f.client(t, u.String(), "pg_restore", dump)
		f.client(t, u.String(), "psql", "-c", `SELECT timescaledb_post_restore()`)
		return u.String()
	},
}

// TestRestoredFromADumpOfAPacking (H1 of the review of #917): pg_dump runs while a
// day is packed, without the rows of the archive (backup.sh), and is restored when
// the day's file has long been the only copy of it. The catalog then has a stopped
// attempt and no file, the table has no row, and the file stays.
func TestRestoredFromADumpOfAPacking(t *testing.T) {
	ctx := context.Background()
	for how, restore := range restores {
		for _, state := range []string{"packed", "cold"} {
			t.Run(state+", "+how, func(t *testing.T) {
				f := newPackFixture(t)
				f.seed(t, 12)
				var dump string
				res := f.pack(t, testHooks{after: func(n int, _ attempt) error {
					if n == 2 { // the attempt is in the catalog, its file has no name yet
						dump = f.dumpDatabase(t, false)
					}
					return nil
				}})
				if state == "cold" {
					f.drop(t, testHooks{})
				}
				files := f.files(t)
				if how == "the catalog alone" {
					f.exec(t, `SELECT drop_chunks('context_call_archive', older_than => now() + interval '9 years')`)
				}
				dsn := restore(t, f, dump)
				pool, err := pgxpool.New(ctx, dsn)
				if err != nil {
					t.Fatal(err)
				}
				defer pool.Close()
				var rows int
				var attempt, inCatalog string
				if err := pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM context_call_archive WHERE created_at >= $1 AND created_at < $2),
				  (SELECT string_agg(attempt::text, ' ') FROM context_call_archive_cold),
				  (SELECT string_agg(state || ' ' || generation || ' ' || (attempt IS NOT NULL), ' ') FROM context_call_archive_cold)`, packDay, packDay.AddDate(0, 0, 1)).Scan(&rows, &attempt, &inCatalog); err != nil {
					t.Fatal(err)
				}
				if rows != 0 || inCatalog != "packing 0 true" {
					t.Fatalf("restored: %d rows of the day, catalog %q: not the case of this test", rows, inCatalog)
				}
				log := logged(t)
				for range 2 {
					_, err := Tidy(ctx, Options{Pool: pool, Dir: f.dir, Memory: 64 << 20})
					// The marker of the directory names the database it belongs to.
					if (err != nil) != (how == "into a new database") {
						t.Errorf("tidy: %v", err)
					}
				}
				if got := f.files(t); !slices.Equal(got, files) {
					t.Errorf("the only copy of the day is gone: files %q, before the restore %q", got, files)
				}
				if how == "into a new database" {
					return
				}
				if out := log.String(); !strings.Contains(out, "level=WARN") || !strings.Contains(out, res.File) {
					t.Errorf("the log does not name %s:\n%s", res.File, out)
				}
				report, err := store.ReportCallArchive(ctx, pool, store.ArchiveQuestion{Scopes: []string{"pk-a"}})
				if err != nil {
					t.Fatal(err)
				}
				if len(report.Unpublished) != 1 || report.Unpublished[0].Attempt != attempt || !strings.Contains(res.File, attempt) {
					t.Errorf("the report has the unpublished files %+v, not %s", report.Unpublished, attempt)
				}
				// Another day is packed beside it.
				next, err := Pack(ctx, Options{Pool: pool, Dir: f.dir, Memory: 64 << 20}, packDay.AddDate(0, 0, 1))
				if err == nil || !strings.Contains(err.Error(), "no rows of 2026-12-11") {
					t.Errorf("the next day, which has no rows: %+v, %v", next, err)
				}
				if _, err := os.Stat(filepath.Join(f.dir, res.File)); err != nil {
					t.Errorf("after a command for another day: %v", err)
				}
			})
		}
	}
}

// TestRestoredBesideRowsOfTheDay (R1 of the review of #917): a dump that was taken
// while a day was packed is back, and the table has rows of that day: one that came
// too late for the file, one that comes after the restore, or all but one. The file
// is the only copy of what the table has not, so it stays, and the log says of how
// many rows. With those back in the table it goes.
func TestRestoredBesideRowsOfTheDay(t *testing.T) {
	ctx := context.Background()
	for _, c := range []struct {
		name, how string
		drop      bool
		only, of  int // rows of the file that nothing else has
	}{
		{"one that the drop has put back", "the catalog alone", true, 12, 12},
		{"one that comes afterwards", "over what is there", true, 12, 12},
		{"all but one", "into an empty schema", false, 1, 13},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newPackFixture(t)
			f.seed(t, 12)
			var dump string
			res := f.pack(t, testHooks{after: func(n int, _ attempt) error {
				switch {
				case n == 1 && !c.drop: // with its rows, before they are listed
					dump = f.dumpDatabase(t, true)
					f.row(t, packDay.Add(23*time.Hour), 1)
				case n == 2 && c.drop:
					dump = f.dumpDatabase(t, false)
				}
				return nil
			}})
			f.exec(t, `CREATE SCHEMA kept`)
			f.exec(t, `CREATE TABLE kept.day AS SELECT * FROM context_call_archive WHERE created_at >= $1 AND created_at < $2`, packDay, packDay.AddDate(0, 0, 1))
			late := c.name == "one that the drop has put back"
			if late {
				f.row(t, packDay.Add(22*time.Hour), 1)
			}
			if c.drop {
				f.drop(t, testHooks{})
			}
			restores[c.how](t, f, dump)
			pool, err := pgxpool.New(ctx, f.dsn) // the sessions of the old one know the tables that are gone
			if err != nil {
				t.Fatal(err)
			}
			defer pool.Close()
			f.pool = pool
			if c.name == "one that comes afterwards" {
				f.exec(t, `INSERT INTO context_call_archive (created_at, pipeline, scopes) VALUES ($1, 'pk', '{pk-b}')`, packDay.Add(23*time.Hour))
			}
			catalog := f.catalog(t)
			if n := len(f.dayIDs(t)); n != c.of-c.only+map[bool]int{true: 1}[c.drop] || len(catalog) != 1 || !strings.HasPrefix(catalog[0], "archive p1 g0 packing attempt") {
				t.Fatalf("restored: %d rows of the day, catalog %q: not the case of this test", n, catalog)
			}
			// The questions of docs/operations.md: the file is in the first answer when the
			// catalog knows it, and its attempt in the second.
			_, doc, _ := strings.Cut(string(must(os.ReadFile("../../../../docs/operations.md"))), "#### Restoring a database that has packed days")
			_, doc, _ = strings.Cut(doc, "```sql\n")
			known, open, found := strings.Cut(doc, ";\n")
			open, _, _ = strings.Cut(open, ";")
			var names int
			var day time.Time
			var attempt string
			if err := pool.QueryRow(ctx, `SELECT count(*) FROM (`+known+`) q`).Scan(&names); err != nil || !found || names != 0 {
				t.Errorf("the files that the catalog knows: %d %v", names, err)
			}
			if err := pool.QueryRow(ctx, open).Scan(&day, &attempt); err != nil || !day.Equal(packDay) || !strings.Contains(res.File, attempt) {
				t.Errorf("the stopped attempts: %v %s %v", day, attempt, err)
			}
			files := f.files(t)
			stays := func(when string) {
				t.Helper()
				if got := f.files(t); !slices.Equal(got, files) || !slices.Equal(f.catalog(t), catalog) {
					t.Fatalf("%s: %d of %d rows were in the file alone, and it is gone: files %q, before %q; catalog %q", when, c.only, c.of, got, files, f.catalog(t))
				}
			}
			log := logged(t)
			for range 2 {
				if _, err := Tidy(ctx, f.options(testHooks{})); err != nil {
					t.Error(err)
				}
				stays("after a tidy")
			}
			for _, want := range []string{"level=WARN", res.File, "day=2026-12-10", fmt.Sprintf("rows_only_here=%d rows=%d", c.only, c.of)} {
				if out := log.String(); !strings.Contains(out, want) {
					t.Errorf("the log does not say %s:\n%s", want, out)
				}
			}
			report, err := store.ReportCallArchive(ctx, f.pool, store.ArchiveQuestion{Scopes: []string{"pk-a"}})
			if err != nil || len(report.Unpublished) != 1 || !strings.Contains(res.File, report.Unpublished[0].Attempt) {
				t.Errorf("the report has the unpublished files %+v (%v)", report.Unpublished, err)
			}
			// A command for the day itself does not take the attempt's place.
			var no *Refusal
			if _, err := Pack(ctx, f.options(testHooks{}), packDay); !errors.As(err, &no) || !strings.Contains(no.Reason, res.File) || !strings.Contains(no.Reason, fmt.Sprintf("%d of its %d rows", c.only, c.of)) {
				t.Errorf("packing the day: %v", err)
			}
			stays("after a command for the day")

			f.exec(t, `INSERT INTO context_call_archive SELECT * FROM kept.day ON CONFLICT DO NOTHING`)
			if _, err := Tidy(ctx, f.options(testHooks{})); err != nil {
				t.Error(err)
			}
			f.takeOwed(t, 1)
			f.nothingPacked(t)
		})
	}
}

// opening is a disk that says when a file is opened to be read.
type opening struct {
	disk
	now func()
}

func (o opening) Open(name string) (io.ReadCloser, error) {
	o.now()
	return o.disk.Open(name)
}

// TestWhatAStoppedAttemptLeaves: the finished file of an attempt that a crash has
// stopped goes when the table has every row of it, or an erasure order that was
// given since the file was read has taken what it lacks. In every other case, and
// when the file cannot be asked, it stays until somebody removes it; then the
// attempt goes.
func TestWhatAStoppedAttemptLeaves(t *testing.T) {
	ctx := context.Background()
	const every = `DELETE FROM context_call_archive WHERE created_at >= '2026-12-10Z' AND created_at < '2026-12-11Z'`
	path := func(f *packFixture, a attempt) string { return filepath.Join(f.dir, a.file()) }
	var endThePurge func()
	var early time.Time
	for _, c := range []struct {
		name          string
		before, since func(t *testing.T, f *packFixture, a attempt)
		says          string // "": the file goes
		tight         bool
		reading       func(t *testing.T, f *packFixture) // behind the last row that is read
		opening       func(t *testing.T, f *packFixture) // when the clearing opens the file
	}{
		{name: "nothing"},
		{name: "a row that came later", since: func(t *testing.T, f *packFixture, _ attempt) { f.row(t, packDay.Add(time.Hour), 1) }},
		{name: "an order for some rows", since: func(t *testing.T, f *packFixture, _ attempt) { f.clear(t, "pk-b") }},
		{name: "an order over a block", since: func(t *testing.T, f *packFixture, _ attempt) { f.purge(t, "pk-a") }},
		{name: "orders for every row", since: func(t *testing.T, f *packFixture, _ attempt) {
			for _, scope := range []string{"pk-a", "pk-b", "pk-gone"} {
				f.clear(t, scope)
			}
		}},
		// It names the time it counted at, which is before the file was read.
		{name: "a purge counted before the file was read, and deleted after",
			before: func(t *testing.T, f *packFixture, _ attempt) { endThePurge = f.halfAPurge(t, beforeItsPass) },
			since:  func(*testing.T, *packFixture, attempt) { endThePurge() }},
		// It is at work as well from the moment that it takes its time (L1 of the review of #929).
		{name: "a purge was still counting when the file was read, and deleted after",
			before: func(t *testing.T, f *packFixture, _ attempt) { endThePurge = f.halfAPurge(t, whileItCounts) },
			since:  func(*testing.T, *packFixture, attempt) { endThePurge() }},
		{name: "a purge had its time and was not counting yet when the file was read, and deleted after",
			before: func(t *testing.T, f *packFixture, _ attempt) { endThePurge = f.purgeBehindItsTime(t) },
			since:  func(*testing.T, *packFixture, attempt) { endThePurge() }},
		// The database was restored from a dump without the rows, and somebody has given a
		// purge from before the file a time that is too late.
		{name: "a purge was run again up to a time before the file was read", says: "rows_only_here=4 rows=12",
			before: func(t *testing.T, f *packFixture, _ attempt) {
				early = f.clock(t)
				time.Sleep(5 * time.Millisecond)
			},
			since: func(t *testing.T, f *packFixture, _ attempt) {
				f.exec(t, `DELETE FROM context_call_archive WHERE scopes = '{pk-b}'`)
				deletions["purge of a scope"](f, t, &early)
			}},
		{name: "every row went without an order", says: "rows_only_here=12 rows=12",
			since: func(t *testing.T, f *packFixture, _ attempt) { f.exec(t, every) }},
		{name: "one row went without an order, beside an order", says: "rows_only_here=1 rows=12", since: func(t *testing.T, f *packFixture, _ attempt) {
			f.clear(t, "pk-b")
			f.exec(t, `DELETE FROM context_call_archive WHERE id = (SELECT id FROM context_call_archive WHERE scopes = '{pk-a}' AND created_at >= '2026-12-10Z' AND created_at < '2026-12-11Z' LIMIT 1)`)
		}},
		{name: "one row was changed", says: "rows_only_here=1 rows=12", since: func(t *testing.T, f *packFixture, _ attempt) {
			f.exec(t, `UPDATE context_call_archive SET sensitivity = 'public' WHERE id = $1::uuid`, f.dayIDs(t)[3])
		}},
		// The order would take them by its words. But they came after it, and it has
		// deleted none of them.
		{name: "rows went without an order that an older one names", says: "rows_only_here=5 rows=13",
			before: func(t *testing.T, f *packFixture, _ attempt) {
				f.clear(t, "pk-b")
				for i := range 5 {
					f.row(t, packDay.Add(time.Duration(i)*time.Hour), 1)
				}
			},
			since: func(t *testing.T, f *packFixture, _ attempt) {
				f.exec(t, `DELETE FROM context_call_archive WHERE scopes = '{pk-b}'`)
			}},
		{name: "a byte of the file is another", says: "cannot be", since: func(t *testing.T, f *packFixture, a attempt) {
			b := must(os.ReadFile(path(f, a)))
			b[len(b)/2] ^= 1
			if err := os.WriteFile(path(f, a), b, 0o600); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "the file is cut", says: "cannot be", since: func(t *testing.T, f *packFixture, a attempt) {
			if err := os.Truncate(path(f, a), 100); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "the file is another archive's", says: "cannot be", since: func(t *testing.T, f *packFixture, a attempt) {
			f.rewrite(t, a, func(h *arcfile.Header, _ *arcfile.Row) bool {
				if h != nil {
					h.Archive.ID = uuid.NewString()
				}
				return true
			})
		}},
		// Such an order can name a row that came behind it, and that it left.
		{name: "a deletion came before the file was finished", says: "rows_only_here=4 rows=12",
			reading: func(t *testing.T, f *packFixture) { f.clear(t, "pk-b") }},
		// The table has the one again, nothing the other.
		{name: "a row that an order took comes back while the file is read, another is gone", says: "rows_only_here=1 rows=12",
			since: func(t *testing.T, f *packFixture, _ attempt) {
				f.exec(t, `CREATE TABLE kept AS SELECT * FROM context_call_archive WHERE scopes = '{pk-b}' AND created_at >= '2026-12-10Z' AND created_at < '2026-12-11Z' LIMIT 1`)
				f.clear(t, "pk-b")
				f.exec(t, `DELETE FROM context_call_archive WHERE id = $1::uuid`, f.dayIDs(t)[0])
			},
			opening: func(t *testing.T, f *packFixture) {
				f.exec(t, `INSERT INTO context_call_archive SELECT * FROM kept ON CONFLICT DO NOTHING`)
			}},
		{name: "there is no memory to read it", says: "cannot be", tight: true},
	} {
		for _, at := range []int{3, 5} { // the file has its name; the index is in the catalog
			t.Run(fmt.Sprintf("%s, step %d", c.name, at), func(t *testing.T) {
				f := newPackFixture(t)
				f.seed(t, 12)
				if c.before != nil {
					c.before(t, f, attempt{})
				}
				var stopped attempt
				h := testHooks{after: func(n int, a attempt) error {
					if n == 2 && c.reading != nil {
						c.reading(t, f)
					}
					stopped = a
					return map[bool]error{true: errDisk}[n == at]
				}, disk: func(d disk) disk { return keeping{d} }}
				if _, err := Pack(ctx, f.options(h), packDay); err == nil {
					t.Fatal("the run did not stop")
				}
				if c.since != nil {
					c.since(t, f, stopped)
				}
				files, catalog := f.files(t), f.catalog(t)
				if !slices.Contains(files, stopped.file()) {
					t.Fatalf("no finished file: %q", files)
				}
				o := f.options(testHooks{})
				if c.opening != nil {
					o.test.disk = func(d disk) disk { return opening{d, func() { c.opening(t, f) }} }
				}
				if c.tight {
					o.Memory = -1
				}
				log := logged(t)
				kept, err := Tidy(ctx, o)
				if err != nil {
					t.Error(err)
				}
				// What the report shows of it.
				k, stays := kept[stopped.id]
				if numbers := k.Rows != nil && k.RowsOnlyHere != nil; stays != (c.says != "") || len(kept) > 1 || stays && (k.File != stopped.file() || k.Reason == "" || k.CheckedAt.IsZero() ||
					numbers == (c.says == "cannot be") || numbers && fmt.Sprintf("rows_only_here=%d rows=%d", *k.RowsOnlyHere, *k.Rows) != c.says) {
					t.Errorf("the files that stay: %+v", kept)
				}
				if c.says != "" {
					if got := f.files(t); !slices.Equal(got, files) || !slices.Equal(f.catalog(t), catalog) {
						t.Fatalf("files %q of %q, catalog %q of %q", got, files, f.catalog(t), catalog)
					}
					if out := log.String(); !strings.Contains(out, "level=WARN") || !strings.Contains(out, stopped.file()) || !strings.Contains(out, c.says) {
						t.Errorf("the log:\n%s", out)
					}
					// Another day is packed beside it.
					if !c.tight {
						if _, err := Pack(ctx, o, packDay.AddDate(0, 0, 1)); err != nil {
							t.Errorf("the next day: %v", err)
						}
						f.exec(t, `DELETE FROM context_call_archive_copies`)
						f.exec(t, `DELETE FROM context_call_archive_cold WHERE state = 'packed'`)
					}
					for _, name := range f.files(t) {
						if err := os.Remove(filepath.Join(f.dir, name)); err != nil {
							t.Fatal(err)
						}
					}
					if _, err := Tidy(ctx, o); err != nil {
						t.Error(err)
					}
				}
				f.takeOwed(t, 1)
				f.nothingPacked(t)
			})
		}
	}
	t.Run("in a place that is retired", func(t *testing.T) {
		f := newPackFixture(t)
		f.seed(t, 4)
		h := testHooks{after: func(n int, _ attempt) error { return map[bool]error{true: errDisk}[n == 5] }, disk: func(d disk) disk { return keeping{d} }}
		if _, err := Pack(ctx, f.options(h), packDay); err == nil {
			t.Fatal("the run did not stop")
		}
		f.exec(t, `UPDATE context_call_archive_stores SET retired_at = now()`)
		for _, scope := range []string{"pk-a", "pk-b", "pk-gone"} {
			f.clear(t, scope)
		}
		f.dir = testtree.Scratch(t)
		if _, err := Pack(ctx, f.options(testHooks{}), packDay); err == nil || !strings.Contains(err.Error(), "no rows of 2026-12-10") {
			t.Errorf("%v", err)
		}
		if got := f.catalog(t); len(got) != 1 {
			t.Errorf("the catalog has lost the attempt: %q", got)
		}
	})
	t.Run("in a place that is retired, and its files were moved to the new one", func(t *testing.T) {
		f := newPackFixture(t)
		f.seed(t, 4)
		var stopped attempt
		h := testHooks{after: func(n int, a attempt) error { stopped = a; return map[bool]error{true: errDisk}[n == 5] }, disk: func(d disk) disk { return keeping{d} }}
		if _, err := Pack(ctx, f.options(h), packDay); err == nil {
			t.Fatal("the run did not stop")
		}
		f.exec(t, `UPDATE context_call_archive_stores SET retired_at = now()`)
		f.exec(t, `DELETE FROM context_call_archive WHERE id = ANY($1::uuid[])`, f.dayIDs(t)[1:])
		old := f.dir
		f.dir = testtree.Scratch(t)
		if err := os.Rename(filepath.Join(old, stopped.file()), filepath.Join(f.dir, stopped.file())); err != nil {
			t.Fatal(err)
		}
		if _, err := Pack(ctx, f.options(testHooks{}), packDay); err == nil || !strings.Contains(err.Error(), stopped.file()) {
			t.Errorf("%v", err)
		}
		if got := f.files(t); !slices.Equal(got, []string{stopped.file()}) || len(f.catalog(t)) != 1 {
			t.Errorf("three of four rows were in the file alone: files %q, catalog %q", got, f.catalog(t))
		}
	})
}

// TestWorkerTidies: the server starts a child to clear up only when something is
// left, and takes nothing but its word for it.
func TestWorkerTidies(t *testing.T) {
	ctx := context.Background()
	f := newPackFixture(t)
	none := &Worker{Argv: []string{filepath.Join(f.dir, "nope")}, Life: ctx}
	if _, err := none.Tidy(ctx, f.pool); err == nil {
		t.Error("a directory that the catalog does not know is not entered")
	}
	f.exec(t, `INSERT INTO context_call_archive_stores (id, place) VALUES (gen_random_uuid(), '/archive')`)
	if _, err := none.Tidy(ctx, f.pool); err == nil {
		t.Error("a place that never had a file is not looked at when the server starts")
	}
	none.opened.Store(true)
	if kept, err := none.Tidy(ctx, f.pool); err != nil || kept == nil || len(kept) != 0 {
		t.Errorf("with nothing left: %v %v", kept, err)
	}
	f.exec(t, `INSERT INTO context_call_archive_cold (id, range_start, range_end, state, attempt) VALUES (gen_random_uuid(), '2026-12-10Z', '2026-12-11Z', 'packing', gen_random_uuid())`)
	if _, err := none.Tidy(ctx, f.pool); err == nil {
		t.Error("a child that cannot be started")
	}
	w := &Worker{Argv: []string{os.Args[0], "-test.run=^TestWorkerChild$"}, Life: ctx}
	w.opened.Store(true)
	var no *Refusal
	for mode, c := range map[string]struct {
		right func(error) bool
		kept  int // -1: it is not known
	}{
		"tidy":              {func(err error) bool { return err == nil }, 1},
		"tidy beside a run": {func(err error) bool { return err == nil }, -1},
		"tidy in part":      {func(err error) bool { return err != nil && err.Error() == "a rewrite is stuck" }, 1},
		"something else":    {func(err error) bool { return errors.Is(err, errNoAnswer) }, -1},
		"refuse":            {func(err error) bool { return errors.As(err, &no) && no.Reason == "not today" }, -1},
		"fail":              {func(err error) bool { return err != nil && strings.Contains(err.Error(), "the reason") }, -1},
	} {
		t.Setenv("WORKER_CHILD", mode)
		kept, err := w.Tidy(ctx, f.pool)
		if !c.right(err) || (kept == nil) != (c.kept < 0) || kept != nil && len(kept) != c.kept || c.kept > 0 && kept["a"].File != "f" {
			t.Errorf("%s: %v %v", mode, kept, err)
		}
	}
}

// TestNoFileUnderADump: a day is not packed while a pg_dump runs, which would have
// the attempt and not the file.
func TestNoFileUnderADump(t *testing.T) {
	ctx := context.Background()
	f := newPackFixture(t)
	f.seed(t, 4)
	dump, err := pgx.Connect(ctx, f.dsn+"&application_name=pg_dump")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = dump.Close(ctx) }()
	_, err = Pack(ctx, f.options(testHooks{}), packDay)
	var no *Refusal
	if !errors.As(err, &no) || !no.Busy || !strings.Contains(no.Reason, "pg_dump") {
		t.Errorf("%v", err)
	}
	f.takeOwed(t, 1)
	f.nothingPacked(t)
	_ = dump.Close(ctx)
	until(t, "the dump is over", func() bool {
		_, err = Pack(ctx, f.options(testHooks{}), packDay)
		return err == nil
	})
}
