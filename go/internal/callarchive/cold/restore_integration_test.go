//go:build integration

package cold

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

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

// TestRestoredFromADumpOfAPacking (H1 of the review of #917): pg_dump runs while a
// day is packed, without the rows of the archive (backup.sh), and is restored when
// the day's file has long been the only copy of it. The catalog then has a stopped
// attempt and no file, the table has no row, and the file stays.
func TestRestoredFromADumpOfAPacking(t *testing.T) {
	ctx := context.Background()
	catalog := []string{"stores", "cold", "copies", "erasures", "erasure_targets"}
	// How the dump comes back. The database is the same one but in the last.
	restores := map[string]func(t *testing.T, f *packFixture, dump string) (dsn string){
		"the catalog alone": func(t *testing.T, f *packFixture, dump string) string {
			args := []string{"--data-only", "--disable-triggers"}
			for _, table := range catalog {
				f.exec(t, `TRUNCATE context_call_archive_`+table+` CASCADE`)
				args = append(args, "-t", "context_call_archive_"+table)
			}
			f.exec(t, `SELECT drop_chunks('context_call_archive', older_than => now() + interval '9 years')`)
			testdb.RunClientTool(t, f.dsn, "pg_restore", append(args, dump)...)
			return f.dsn
		},
		"over what is there": func(t *testing.T, f *packFixture, dump string) string {
			testdb.RunClientTool(t, f.dsn, "pg_restore", "--clean", "--if-exists", dump)
			return f.dsn
		},
		"into an empty schema": func(t *testing.T, f *packFixture, dump string) string {
			for _, sql := range []string{`DROP EXTENSION timescaledb CASCADE`, `DROP SCHEMA public CASCADE`, `CREATE SCHEMA public`, `CREATE EXTENSION timescaledb`, `SELECT timescaledb_pre_restore()`} {
				if code, out := testdb.RunClientTool(t, f.dsn, "psql", "-c", sql); code != 0 {
					t.Fatalf("%s: %s", sql, out)
				}
			}
			testdb.RunClientTool(t, f.dsn, "pg_restore", dump)
			testdb.RunClientTool(t, f.dsn, "psql", "-c", `SELECT timescaledb_post_restore()`)
			return f.dsn
		},
		"into a new database": func(t *testing.T, f *packFixture, dump string) string {
			u := must(url.Parse(f.dsn))
			name := strings.TrimPrefix(u.Path, "/") + "_restored"
			f.exec(t, `CREATE DATABASE `+name)
			t.Cleanup(func() { _, _ = f.pool.Exec(ctx, `DROP DATABASE IF EXISTS `+name+` WITH (FORCE)`) })
			u.Path = "/" + name
			for _, sql := range []string{`CREATE EXTENSION IF NOT EXISTS timescaledb`, `SELECT timescaledb_pre_restore()`} {
				testdb.RunClientTool(t, u.String(), "psql", "-c", sql)
			}
			testdb.RunClientTool(t, u.String(), "pg_restore", dump)
			testdb.RunClientTool(t, u.String(), "psql", "-c", `SELECT timescaledb_post_restore()`)
			return u.String()
		},
	}
	for how, restore := range restores {
		for _, state := range []string{"packed", "cold"} {
			t.Run(state+", "+how, func(t *testing.T) {
				f := newPackFixture(t)
				f.seed(t, 12)
				dump := "/tmp/" + strings.TrimPrefix(must(url.Parse(f.dsn)).Path, "/") + ".dump"
				res := f.pack(t, testHooks{after: func(n int, _ attempt) error {
					if n == 2 { // the attempt is in the catalog, its file has no name yet
						if code, out := testdb.RunClientTool(t, f.dsn, "pg_dump", "-Fc", "-f", dump, "--exclude-table-data=public.context_call_archive", "--exclude-table-data=_timescaledb_internal._hyper_*"); code != 0 {
							t.Fatalf("pg_dump: %s", out)
						}
					}
					return nil
				}})
				if state == "cold" {
					f.drop(t, testHooks{})
				}
				files := f.files(t)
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
					err := Tidy(ctx, Options{Pool: pool, Dir: f.dir, Memory: 64 << 20})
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

// TestAStoppedAttemptWithoutRows: the finished file of a stopped attempt stays when
// the table has no row of its day, whatever became of them, until somebody removes
// it; then the attempt goes. One that did not come to a finished file goes at once.
func TestAStoppedAttemptWithoutRows(t *testing.T) {
	ctx := context.Background()
	for _, at := range []int{2, 5} {
		f := newPackFixture(t)
		f.seed(t, 4)
		var stopped attempt
		h := testHooks{after: func(n int, a attempt) error { stopped = a; return map[bool]error{true: errDisk}[n == at] },
			disk: func(d disk) disk { return keeping{d} }}
		if _, err := Pack(ctx, f.options(h), packDay); err == nil {
			t.Fatal("the run did not stop")
		}
		left := f.files(t)
		if len(left) == 0 || slices.Contains(left, stopped.file()) != (at == 5) {
			t.Fatalf("stopped at step %d: %q", at, left)
		}
		for _, scope := range []string{"pk-a", "pk-b", "pk-gone"} {
			f.clear(t, scope)
		}
		tidy := func() {
			t.Helper()
			if err := Tidy(ctx, f.options(testHooks{})); err != nil {
				t.Error(err)
			}
		}
		tidy()
		if at == 5 {
			if got := f.files(t); !slices.Equal(got, left) || len(f.catalog(t)) != 1 {
				t.Errorf("files %q of %q, catalog %q", got, left, f.catalog(t))
			}
			for _, name := range left {
				if err := os.Remove(filepath.Join(f.dir, name)); err != nil {
					t.Fatal(err)
				}
			}
			tidy()
		}
		f.nothingPacked(t)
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
	f.nothingPacked(t)
	_ = dump.Close(ctx)
	until(t, "the dump is over", func() bool {
		_, err = Pack(ctx, f.options(testHooks{}), packDay)
		return err == nil
	})
}
