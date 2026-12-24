//go:build integration

package testdb

import (
	"context"
	"io"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	tcexec "github.com/testcontainers/testcontainers-go/exec"
)

// clientToolScript runs one Postgres client program of the container's own
// installation against one database over the container's loopback, with the
// credentials of runPostgres. $1 is the program, $2 the database, the rest
// its arguments. The version directory is appended to PATH for images that
// keep the client programs out of it.
const clientToolScript = `export PGPASSWORD=ctxtest PATH="$PATH:/usr/lib/postgresql/18/bin"; ` +
	`prog="$1"; db="$2"; shift 2; exec "$prog" -h 127.0.0.1 -U ctxtest -d "$db" "$@"`

// RunClientTool runs a Postgres client program (pg_dump, pg_restore, psql)
// inside the shared test container against the database of dsn (a DSN from
// SetupTestDBWithDSN) and returns its exit code and combined output. The
// program runs next to the server, so its version is the server's: a host
// pg_dump older than the server refuses to dump it, and a CI runner carries
// none of the server's version. Files the program writes stay inside the
// container, where a later call reads them.
func RunClientTool(t *testing.T, dsn, program string, args ...string) (int, string) {
	t.Helper()
	return inContainer(t, dsn, clientToolScript, append([]string{program}, args...)...)
}

// pasteScript is clientToolScript for a psql that reads $1 from its input.
const pasteScript = `export PGPASSWORD=ctxtest PATH="$PATH:/usr/lib/postgresql/18/bin"; ` +
	`printf '%s\n' "$1" | psql -X -h 127.0.0.1 -U ctxtest -d "$2" 2>&1`

// Paste gives text to a psql on the database of dsn as somebody pastes it: psql
// splits it into statements by its own rules, runs each by itself and goes on
// after an error. It returns the errors, a line each. A last statement without a
// semicolon is one: a psql at a terminal goes on waiting for the rest of it.
func Paste(t *testing.T, dsn, text string) (failures []string) {
	t.Helper()
	code, out := inContainer(t, dsn, pasteScript, text)
	if code != 0 {
		t.Fatalf("testdb: psql exit %d: %s", code, out)
	}
	for line := range strings.Lines(out) {
		if strings.Contains(line, "ERROR:") {
			failures = append(failures, strings.TrimSpace(line))
		}
	}
	if !strings.HasSuffix(strings.TrimSpace(text), ";") {
		failures = append(failures, "no semicolon ends the last statement: "+text)
	}
	return failures
}

func inContainer(t *testing.T, dsn, script string, args ...string) (int, string) {
	t.Helper()
	ensureShared(t)
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatalf("testdb: parse dsn: %v", err)
	}
	db := strings.TrimPrefix(u.Path, "/")
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	cmd := append([]string{"sh", "-c", script, "sh", args[0], db}, args[1:]...)
	// A client of the container knows nothing of the test binary's PGOPTIONS
	// (the nightly's random_page_cost 1.1): it gets them here.
	code, r, err := shared.container.Exec(ctx, cmd, tcexec.Multiplexed(), tcexec.WithEnv([]string{"PGOPTIONS=" + os.Getenv("PGOPTIONS")}))
	if err != nil {
		t.Fatalf("testdb: exec %.80s: %v", args[0], err)
	}
	out, err := io.ReadAll(r)
	if err != nil {
		t.Fatalf("testdb: read the output of %.80s: %v", args[0], err)
	}
	return code, string(out)
}

// RestoreIntoFreshDB dumps the store of srcDSN with pg_dump -Fc and restores
// it into an empty database of the same server, with TimescaleDB's pre- and
// post-restore around pg_restore, as a database is restored from ctx's dumps.
func RestoreIntoFreshDB(t *testing.T, src *pgxpool.Pool, srcDSN, target string) *pgxpool.Pool {
	t.Helper()
	ctx := context.Background()
	dump := "/tmp/" + target + ".dump"
	if code, out := RunClientTool(t, srcDSN, "pg_dump", "-Fc", "-f", dump); code != 0 {
		t.Fatalf("pg_dump exit %d: %s", code, out)
	}
	if _, err := src.Exec(ctx, `DROP DATABASE IF EXISTS `+target); err != nil {
		t.Fatal(err)
	}
	if _, err := src.Exec(ctx, `CREATE DATABASE `+target); err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(srcDSN)
	if err != nil {
		t.Fatal(err)
	}
	u.Path = "/" + target
	dstDSN := u.String()
	for _, sql := range []string{`CREATE EXTENSION IF NOT EXISTS timescaledb`, `SELECT timescaledb_pre_restore()`} {
		if code, out := RunClientTool(t, dstDSN, "psql", "-v", "ON_ERROR_STOP=1", "-c", sql); code != 0 {
			t.Fatalf("%s: exit %d: %s", sql, code, out)
		}
	}
	if code, out := RunClientTool(t, dstDSN, "pg_restore", "--no-owner", dump); code != 0 {
		t.Fatalf("pg_restore exit %d:\n%s", code, out)
	}
	if code, out := RunClientTool(t, dstDSN, "psql", "-v", "ON_ERROR_STOP=1", "-c", `SELECT timescaledb_post_restore()`); code != 0 {
		t.Fatalf("post restore: exit %d: %s", code, out)
	}
	dst, err := pgxpool.New(ctx, dstDSN)
	if err != nil {
		t.Fatal(err)
	}
	// Cleanups run last-in first-out: the pool closes before its database
	// is dropped.
	t.Cleanup(func() { _, _ = src.Exec(context.Background(), `DROP DATABASE IF EXISTS `+target+` WITH (FORCE)`) })
	t.Cleanup(dst.Close)
	return dst
}
