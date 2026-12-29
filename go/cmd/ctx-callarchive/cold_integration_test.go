//go:build integration

package main

import (
	"bytes"
	"context"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/callarchive/cold"
	"github.com/GottZ/ctx/internal/testdb"
	"github.com/GottZ/ctx/internal/testtree"
)

// TestColdDayFromTheCommandLine: show and export find a day that is in a file
// alone, in the directory of the configuration or of -cold-dir; without it they
// end with 1 and name the day; with -partial they end with 2.
func TestColdDayFromTheCommandLine(t *testing.T) {
	pool, dsn := testdb.SetupTestDBWithDSN(t)
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}
	password, _ := u.User.Password()
	for k, v := range map[string]string{
		"CONTEXT_DB_HOST": u.Hostname(), "CONTEXT_DB_PORT": u.Port(), "CONTEXT_DB": strings.TrimPrefix(u.Path, "/"),
		"CONTEXT_DB_USER": u.User.Username(), "CONTEXT_DB_PASSWORD": password, "CONTEXT_DB_SSLMODE": "disable", "CTX_ARCHIVE_COLD_DIR": "",
	} {
		t.Setenv(k, v)
	}
	ctx, dir, out := context.Background(), testtree.Scratch(t), testtree.Scratch(t)
	day := time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)
	const call = "0193aaaa-0000-7000-8000-000000000001"
	if _, err := pool.Exec(ctx, `INSERT INTO context_call_archive (created_at, pipeline, scopes, sensitivity, call_id)
	  SELECT $1::timestamptz + make_interval(mins => i), 'cd', '{private}', 'internal', CASE i WHEN 7 THEN $2::uuid END FROM generate_series(1, 20) i`, day, call); err != nil {
		t.Fatal(err)
	}
	o := cold.Options{Pool: pool, Dir: dir}
	res, err := cold.Pack(ctx, o, day)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cold.Drop(ctx, o, day); err != nil {
		t.Fatal(err)
	}
	target := func(name string) string { return filepath.Join(out, name+".ctxarc") }
	for _, c := range []struct {
		name     string
		dir      string // CTX_ARCHIVE_COLD_DIR
		args     []string
		code     int
		rows     int    // lines on stdout
		says     string // on stderr
		leavesNo string
	}{
		{"one call", dir, []string{"show", "-call", call}, 0, 1, `"rows":1,`, ""},
		{"the flag", "", []string{"show", "-cold-dir", dir, "-limit", "0"}, 0, 20, `"rows":20,`, ""},
		{"the flag goes first", out, []string{"show", "-cold-dir", dir}, 0, 20, `"rows":20,`, ""},
		{"no directory", "", []string{"show"}, 1, 0, "2026-12-10 (20 rows in " + res.File + "): no directory", ""},
		{"no directory, partial", "", []string{"show", "-partial"}, 2, 0, "2026-12-10 is missing: 20 rows in " + res.File, ""},
		{"an export", dir, []string{"export", "-out", target("a")}, 0, 0, `"rows":20,`, ""},
		{"an export without the file", out, []string{"export", "-out", target("b")}, 1, 0, "2026-12-10 (20 rows in " + res.File + "): it is not in " + out, target("b")},
		{"a partial export", out, []string{"export", "-partial", "-out", target("c")}, 2, 0, `"missing_days":[{"day":"2026-12-10"`, ""},
		{"a file alone", "", []string{"show", "-file", filepath.Join(dir, res.File)}, 0, 20, "erasure orders", ""},
		{"a file and a directory", "", []string{"show", "-cold-dir", dir, "-file", filepath.Join(dir, res.File)}, 1, 0, "-file reads one file", ""},
	} {
		t.Setenv("CTX_ARCHIVE_COLD_DIR", c.dir)
		var stdout, stderr bytes.Buffer
		if code := run(c.args, &stdout, &stderr); code != c.code || strings.Count(stdout.String(), "\n") != c.rows || !strings.Contains(stderr.String(), c.says) {
			t.Errorf("%s: exit %d, want %d; %d rows, want %d; stderr %s", c.name, code, c.code, strings.Count(stdout.String(), "\n"), c.rows, stderr.String())
		}
		if _, err := os.Stat(c.leavesNo); c.leavesNo != "" && !os.IsNotExist(err) {
			t.Errorf("%s: it leaves a file (%v)", c.name, err)
		}
	}
}
