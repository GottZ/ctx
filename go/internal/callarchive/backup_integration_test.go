//go:build integration

// Issue #677, acceptance 8: a dump made by backup.sh holds no row of the call
// archive. The tests run the repository's backup.sh (a copy, with its .env)
// against the shared test container, restore the context_store dump into a
// fresh database by TimescaleDB's procedure and count: the archive comes back
// empty with its chunks defined, the LLM log — another hypertable — comes back
// with its row.
//
// backup.sh talks to the database only through `docker exec`, so the tests
// need the docker CLI and bash on the host, as the script does in production.
package callarchive_test

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/testcontainers/testcontainers-go"

	"github.com/GottZ/ctx/internal/testdb"
)

// The credentials testdb's container runs with (runPostgres): a superuser.
const (
	tcUser     = "ctxtest"
	tcPassword = "ctxtest"
)

// TestBackupLeavesCallArchiveRowsOut: two archive rows in two daily chunks and
// one LLM log row; backup.sh exits 0, the dump's table of contents carries the
// archive's table and chunks but no data of them, and the restored database
// holds 0 archive rows, the archive's chunks, and the LLM log row. The second
// case compresses the chunks first: TimescaleDB 2.31 keeps a compressed
// chunk's rows in a table <chunk>_compressed beside it, under the same prefix.
func TestBackupLeavesCallArchiveRowsOut(t *testing.T) {
	needBackupTools(t)
	t.Run("plain", func(t *testing.T) { checkArchiveLeftOut(t, false) })
	t.Run("compressed", func(t *testing.T) { checkArchiveLeftOut(t, true) })
}

func checkArchiveLeftOut(t *testing.T, compress bool) {
	pool, dsn := testdb.SetupTestDBWithDSN(t)
	ctx := context.Background()
	seedBackupRows(t, pool)
	schema, prefix := archiveChunkPrefix(t, pool)
	if compress {
		if _, err := pool.Exec(ctx, `ALTER TABLE context_call_archive SET (timescaledb.compress)`); err != nil {
			t.Fatalf("enable compression: %v", err)
		}
		if _, err := pool.Exec(ctx, `SELECT compress_chunk(c) FROM show_chunks('context_call_archive') c`); err != nil {
			t.Fatalf("compress chunks: %v", err)
		}
	}

	var chunks int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM show_chunks('context_call_archive')`).Scan(&chunks); err != nil {
		t.Fatalf("source chunks: %v", err)
	}
	if chunks < 2 {
		t.Fatalf("source: %d archive chunks, want >= 2 (rows of yesterday and today)", chunks)
	}

	cid := dbContainer(t, dsn)
	ensureN8NDatabase(t, pool)
	dir := stageBackup(t, dbName(t, dsn))

	code, out := runBackup(t, dir, cid)
	if code != 0 {
		t.Fatalf("backup.sh exit %d, want 0:\n%s", code, out)
	}
	dump := onlyDump(t, dir, "context_store")

	toc := dumpTOC(t, cid, dump)
	if !strings.Contains(toc, " TABLE public context_call_archive ") {
		t.Errorf("the dump does not define context_call_archive:\n%s", toc)
	}
	var chunkTables, compressedTables, chunkData int
	for _, line := range strings.Split(toc, "\n") {
		switch {
		case strings.Contains(line, " TABLE DATA public context_call_archive "):
			t.Errorf("the dump carries the data of the archive's parent table: %s", line)
		case strings.Contains(line, " TABLE DATA "+schema+" "+prefix+"_"):
			chunkData++
			t.Errorf("the dump carries the data of an archive chunk: %s", line)
		case strings.Contains(line, " TABLE "+schema+" "+prefix+"_"):
			chunkTables++
			if strings.Contains(line, "_chunk_compressed ") {
				compressedTables++
			}
		}
	}
	if chunkTables-compressedTables < 2 {
		t.Errorf("the dump defines %d archive chunk tables, want >= 2", chunkTables-compressedTables)
	}
	if compress && compressedTables < 2 {
		t.Errorf("the dump defines %d compressed archive chunk tables, want >= 2 — the compressed storage is no longer named <chunk>_compressed, check the exclusion pattern of backup.sh", compressedTables)
	}
	t.Logf("dump TOC: %d archive chunk tables defined (%d of them compressed storage), %d with data", chunkTables, compressedTables, chunkData)

	restored := restoreDump(t, pool, dsn, cid, dump)
	var archiveRows, archiveChunks, probeRows int
	if err := restored.QueryRow(ctx, `SELECT count(*) FROM context_call_archive`).Scan(&archiveRows); err != nil {
		t.Fatalf("restored archive count: %v", err)
	}
	if err := restored.QueryRow(ctx, `SELECT count(*) FROM show_chunks('context_call_archive')`).Scan(&archiveChunks); err != nil {
		t.Fatalf("restored archive chunks: %v", err)
	}
	if err := restored.QueryRow(ctx, `SELECT count(*) FROM context_llm_log WHERE pipeline = 'backup-677-probe'`).Scan(&probeRows); err != nil {
		t.Fatalf("restored llm log count: %v", err)
	}
	t.Logf("restored: context_call_archive %d rows in %d chunks, context_llm_log probe %d rows", archiveRows, archiveChunks, probeRows)
	if archiveRows != 0 {
		t.Errorf("restored context_call_archive holds %d rows, want 0", archiveRows)
	}
	if archiveChunks != chunks {
		t.Errorf("restored context_call_archive has %d chunks, want the source's %d", archiveChunks, chunks)
	}
	if probeRows != 1 {
		t.Errorf("restored context_llm_log holds %d probe rows, want 1 (the check that other hypertables keep their data)", probeRows)
	}
}

// TestBackupSkipsDumpWhenArchiveLookupFails: the lookup of the archive's
// hypertable fails (a docker wrapper fails every psql run, pg_dump still
// works) ⇒ no context_store dump in this run, an [ERROR] line, exit 1; the
// n8n dump is made as before.
func TestBackupSkipsDumpWhenArchiveLookupFails(t *testing.T) {
	needBackupTools(t)
	pool, dsn := testdb.SetupTestDBWithDSN(t)
	seedBackupRows(t, pool)
	cid := dbContainer(t, dsn)
	ensureN8NDatabase(t, pool)
	dir := stageBackup(t, dbName(t, dsn))

	code, out := runBackup(t, dir, cid, psqlFailingDocker(t))
	if code != 1 {
		t.Errorf("backup.sh exit %d, want 1 (one error: the skipped context_store dump):\n%s", code, out)
	}
	if !strings.Contains(out, "[ERROR] context_store: call archive lookup failed") {
		t.Errorf("no [ERROR] line for the failed lookup:\n%s", out)
	}
	if files := dumps(t, dir, "context_store"); len(files) != 0 {
		t.Errorf("context_store dump written despite the failed lookup: %v\n%s", files, out)
	}
	onlyDump(t, dir, "n8n")
}

// TestBackupBeforeMigration204: a schema without the archive (migration 203)
// is dumped as before — exit 0, the LLM log's data in the dump.
func TestBackupBeforeMigration204(t *testing.T) {
	needBackupTools(t)
	pool, dsn := testdb.SetupTestDBUpToWithDSN(t, 203)
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `INSERT INTO context_llm_log (pipeline, model, host) VALUES ('backup-677-probe', 'm', 'h')`); err != nil {
		t.Fatalf("seed llm log: %v", err)
	}
	var schema, prefix string
	if err := pool.QueryRow(ctx, `SELECT associated_schema_name, associated_table_prefix
		FROM _timescaledb_catalog.hypertable WHERE table_name = 'context_llm_log'`).Scan(&schema, &prefix); err != nil {
		t.Fatalf("llm log hypertable: %v", err)
	}
	cid := dbContainer(t, dsn)
	ensureN8NDatabase(t, pool)
	dir := stageBackup(t, dbName(t, dsn))

	code, out := runBackup(t, dir, cid)
	t.Logf("backup.sh on a schema at 203: exit %d", code)
	if code != 0 {
		t.Fatalf("backup.sh exit %d, want 0:\n%s", code, out)
	}
	if strings.Contains(out, "[ERROR]") {
		t.Errorf("backup.sh reported an error on a schema at 203:\n%s", out)
	}
	toc := dumpTOC(t, cid, onlyDump(t, dir, "context_store"))
	if !strings.Contains(toc, " TABLE DATA "+schema+" "+prefix+"_") {
		t.Errorf("the dump of a schema at 203 carries no LLM log chunk data:\n%s", toc)
	}
}

// seedBackupRows writes two archive rows, yesterday and today (two daily
// chunks), and one LLM log row.
func seedBackupRows(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `
		INSERT INTO context_call_archive (created_at, pipeline, scopes, request_z, stored_bytes)
		VALUES (now() - interval '1 day', 'backup-677', ARRAY['private'], '\x01'::bytea, 1),
		       (now(),                    'backup-677', ARRAY['private'], '\x02'::bytea, 1)`); err != nil {
		t.Fatalf("seed archive: %v", err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO context_llm_log (pipeline, model, host) VALUES ('backup-677-probe', 'm', 'h')`); err != nil {
		t.Fatalf("seed llm log: %v", err)
	}
}

// archiveChunkPrefix returns the schema and table-name prefix of the
// archive's chunks, from TimescaleDB's catalog.
func archiveChunkPrefix(t *testing.T, pool *pgxpool.Pool) (schema, prefix string) {
	t.Helper()
	if err := pool.QueryRow(context.Background(), `SELECT associated_schema_name, associated_table_prefix
		FROM _timescaledb_catalog.hypertable WHERE table_name = 'context_call_archive'`).Scan(&schema, &prefix); err != nil {
		t.Fatalf("archive hypertable: %v", err)
	}
	return schema, prefix
}

// dbName is the database of dsn.
func dbName(t *testing.T, dsn string) string {
	t.Helper()
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatalf("parse dsn: %v", err)
	}
	return strings.TrimPrefix(u.Path, "/")
}

// dbContainer finds the id of the container that serves dsn: the container of
// this test session whose port 5432 is published on dsn's host port. A host
// port is bound by one container at a time, so the match is unique.
func dbContainer(t *testing.T, dsn string) string {
	t.Helper()
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatalf("parse dsn: %v", err)
	}
	// "org.testcontainers.sessionId" is testcontainers-go's core.LabelSessionID
	// (internal); the exported constant of that name is deprecated and differs.
	out, err := exec.Command("docker", "ps", "--no-trunc",
		"--filter", "label=org.testcontainers.sessionId="+testcontainers.SessionID(),
		"--format", "{{.ID}}\t{{.Ports}}").Output()
	if err != nil {
		t.Fatalf("docker ps: %v", err)
	}
	var ids []string
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		id, ports, ok := strings.Cut(line, "\t")
		if ok && strings.Contains(ports, ":"+u.Port()+"->5432/tcp") {
			ids = append(ids, id)
		}
	}
	if len(ids) != 1 {
		t.Fatalf("containers publishing 5432 on host port %s: %v, want exactly one (docker ps:\n%s)", u.Port(), ids, out)
	}
	return ids[0]
}

// ensureN8NDatabase creates the database backup.sh dumps as n8n, so that a run
// without a fault exits 0; it is dropped after the test.
func ensureN8NDatabase(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `CREATE DATABASE n8n`); err != nil {
		t.Fatalf("create n8n database: %v", err)
	}
	t.Cleanup(func() {
		if _, err := pool.Exec(context.Background(), `DROP DATABASE IF EXISTS n8n WITH (FORCE)`); err != nil {
			t.Logf("drop n8n database: %v", err)
		}
	})
}

// stageBackup stages backup.sh (stageScript): the dumps land in the
// directory's backups/, and no backup.d hook of the checkout runs.
func stageBackup(t *testing.T, db string) string {
	t.Helper()
	return stageScript(t, "backup.sh", db)
}

// stageScript copies script and the libraries it sources into a temporary
// directory, next to an .env for the test container.
func stageScript(t *testing.T, script, db string) string {
	t.Helper()
	root, err := filepath.Abs(filepath.Join("..", "..", ".."))
	if err != nil {
		t.Fatalf("repository root: %v", err)
	}
	dir := t.TempDir()
	lib := filepath.Join("scripts", "lib")
	for _, rel := range []string{script, filepath.Join(lib, "db-container.sh"), filepath.Join(lib, "call-archive.sh")} {
		data, err := os.ReadFile(filepath.Join(root, rel))
		if err != nil {
			t.Fatalf("read %s: %v", rel, err)
		}
		dst := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
			t.Fatalf("mkdir for %s: %v", rel, err)
		}
		if err := os.WriteFile(dst, data, 0o600); err != nil {
			t.Fatalf("write %s: %v", rel, err)
		}
	}
	env := fmt.Sprintf("POSTGRES_USER=%[1]s\nPOSTGRES_PASSWORD=%[2]s\n"+
		"POSTGRES_NON_ROOT_USER=%[1]s\nPOSTGRES_NON_ROOT_PASSWORD=%[2]s\n"+
		"CONTEXT_DB=%[3]s\nCONTEXT_DB_USER=%[1]s\nCONTEXT_DB_PASSWORD=%[2]s\n", tcUser, tcPassword, db)
	if err := os.WriteFile(filepath.Join(dir, ".env"), []byte(env), 0o600); err != nil {
		t.Fatalf("write .env: %v", err)
	}
	return dir
}

// runBackup runs the staged backup.sh against container cid; extra are
// added to its environment. It returns the exit code and the combined output.
func runBackup(t *testing.T, dir, cid string, extra ...string) (int, string) {
	t.Helper()
	return runScript(t, []string{filepath.Join(dir, "backup.sh")}, dir, cid, extra...)
}

// runScript is runBackup for a staged script with its arguments (args).
func runScript(t *testing.T, args []string, dir, cid string, extra ...string) (int, string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "bash", args...)
	var env []string
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		switch k {
		case "CTX_DB_CONTAINER", "BACKUP_HOOKS_DIR", "PGPASSWORD":
			continue
		}
		if strings.HasPrefix(k, "BASH_FUNC_") {
			continue
		}
		env = append(env, kv)
	}
	cmd.Env = append(append(env, "CTX_DB_CONTAINER="+cid, "BACKUP_HOOKS_DIR="+filepath.Join(dir, "no-hooks")), extra...)
	out, err := cmd.CombinedOutput()
	code := 0
	if err != nil {
		var ee *exec.ExitError
		if !errors.As(err, &ee) {
			t.Fatalf("run %v: %v\n%s", args, err, out)
		}
		code = ee.ExitCode()
	}
	return code, string(out)
}

// psqlFailingDocker is an environment entry that makes bash define docker
// as a function (an exported bash function): it fails every command naming
// psql and hands everything else to the real docker. A function and not a
// wrapper file on PATH: the temporary directory can be mounted noexec, and
// bash then skips the wrapper and runs the real docker.
func psqlFailingDocker(t *testing.T) string {
	t.Helper()
	if _, err := exec.LookPath("docker"); err != nil {
		t.Fatalf("docker: %v", err)
	}
	return "BASH_FUNC_docker%%=() { local a; for a in \"$@\"; do if [ \"$a\" = psql ]; then echo 'psql: error: injected by the test' >&2; return 2; fi; done; command docker \"$@\"; }"
}

// dumps lists the dumps of label in the staged backups directory.
func dumps(t *testing.T, dir, label string) []string {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(dir, "backups", label+"-*.dump"))
	if err != nil {
		t.Fatalf("glob: %v", err)
	}
	return files
}

// onlyDump returns the one non-empty dump of label.
func onlyDump(t *testing.T, dir, label string) string {
	t.Helper()
	files := dumps(t, dir, label)
	if len(files) != 1 {
		t.Fatalf("%s dumps: %v, want exactly one", label, files)
	}
	if fi, err := os.Stat(files[0]); err != nil || fi.Size() == 0 {
		t.Fatalf("%s dump %s is empty or unreadable (%v)", label, files[0], err)
	}
	return files[0]
}

// clientInContainer runs a Postgres client program inside container cid with
// the dump on stdin, over the container's loopback with the test credentials
// (the password goes by name, `-e PGPASSWORD`, as in backup.sh).
func clientInContainer(t *testing.T, cid, dump string, args ...string) (int, string) {
	t.Helper()
	f, err := os.Open(dump)
	if err != nil {
		t.Fatalf("open dump: %v", err)
	}
	defer f.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	script := `PATH="$PATH:/usr/lib/postgresql/18/bin"; exec "$@"`
	cmd := exec.CommandContext(ctx, "docker", append([]string{"exec", "-i", "-e", "PGPASSWORD", cid, "sh", "-c", script, "sh"}, args...)...)
	cmd.Env = append(os.Environ(), "PGPASSWORD="+tcPassword)
	cmd.Stdin = f
	out, err := cmd.CombinedOutput()
	if err != nil {
		var ee *exec.ExitError
		if !errors.As(err, &ee) {
			t.Fatalf("docker exec %v: %v\n%s", args, err, out)
		}
		return ee.ExitCode(), string(out)
	}
	return 0, string(out)
}

// dumpTOC is `pg_restore --list` of dump.
func dumpTOC(t *testing.T, cid, dump string) string {
	t.Helper()
	code, out := clientInContainer(t, cid, dump, "pg_restore", "--list")
	if code != 0 {
		t.Fatalf("pg_restore --list exit %d:\n%s", code, out)
	}
	return out
}

var restoreSeq atomic.Int64

// restoreDump restores dump into a fresh database by TimescaleDB's procedure
// (extension first, timescaledb_pre_restore, pg_restore,
// timescaledb_post_restore) and returns a pool on it; the database is dropped
// after the test.
func restoreDump(t *testing.T, pool *pgxpool.Pool, dsn, cid, dump string) *pgxpool.Pool {
	t.Helper()
	ctx := context.Background()
	name := fmt.Sprintf("ctxrestore_%d", restoreSeq.Add(1))
	if _, err := pool.Exec(ctx, "CREATE DATABASE "+name); err != nil {
		t.Fatalf("create %s: %v", name, err)
	}
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatalf("parse dsn: %v", err)
	}
	u.Path = "/" + name
	restored, err := pgxpool.New(ctx, u.String())
	if err != nil {
		t.Fatalf("connect %s: %v", name, err)
	}
	t.Cleanup(func() {
		restored.Close()
		if _, err := pool.Exec(context.Background(), "DROP DATABASE IF EXISTS "+name+" WITH (FORCE)"); err != nil {
			t.Logf("drop %s: %v", name, err)
		}
	})
	if _, err := restored.Exec(ctx, `CREATE EXTENSION IF NOT EXISTS timescaledb`); err != nil {
		t.Fatalf("restore: create extension: %v", err)
	}
	if _, err := restored.Exec(ctx, `SELECT timescaledb_pre_restore()`); err != nil {
		t.Fatalf("restore: timescaledb_pre_restore: %v", err)
	}
	code, out := clientInContainer(t, cid, dump, "pg_restore", "-h", "127.0.0.1", "-U", tcUser, "-d", name)
	if code != 0 {
		t.Fatalf("pg_restore exit %d:\n%s", code, out)
	}
	if _, err := restored.Exec(ctx, `SELECT timescaledb_post_restore()`); err != nil {
		t.Fatalf("restore: timescaledb_post_restore: %v", err)
	}
	// timescaledb_pre_restore/post_restore change database settings that a
	// session reads at its start: open the reads on fresh connections.
	restored.Reset()
	return restored
}

// needBackupTools skips where backup.sh and coverage.sh cannot run at all: they
// drive the database container with the docker CLI and need bash. CI's runners have
// both; a test image that reaches the docker socket only through the
// testcontainers library (the test server's) has no CLI.
func needBackupTools(t *testing.T) {
	t.Helper()
	for _, tool := range []string{"docker", "bash"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("the script needs %s on PATH: %v", tool, err)
		}
	}
}
