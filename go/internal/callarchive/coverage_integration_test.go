//go:build integration

package callarchive_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/GottZ/ctx/internal/testdb"
)

// TestCoverageCloneLeavesCallArchiveRowsOut is #698 point 20: the database
// clone `coverage.sh --system` works on holds no row of the call archive, as
// a dump of backup.sh holds none (scripts/lib/call-archive.sh is both
// scripts' lookup). The repository's script runs up to the start of the
// instrumented ctxd, against the test container: its Go steps do nothing
// here, and where it starts that container the test counts in the clone
// instead and lets the start fail, so the script ends and drops the clone.
func TestCoverageCloneLeavesCallArchiveRowsOut(t *testing.T) {
	needBackupTools(t)
	pool, dsn := testdb.SetupTestDBWithDSN(t)
	seedBackupRows(t, pool)
	cid := dbContainer(t, dsn)
	dir := stageScript(t, "coverage.sh", dbName(t, dsn))
	if err := os.Mkdir(filepath.Join(dir, "go"), 0o700); err != nil {
		t.Fatal(err)
	}
	const clone = "ctx_cov_698"
	code, out := runScript(t, []string{filepath.Join(dir, "coverage.sh"), "--short", "--system"}, dir, cid,
		"COV_OUT="+filepath.Join(dir, "out"), "COV_DB="+clone, "COV_CONTAINER=ctx-cov-698-test", "COV_CTX_CONTAINER="+cid,
		"BASH_FUNC_go%%=() { :; }",
		"BASH_FUNC_docker%%=() { if [ \"$1\" = run ]; then command docker exec \"$CTX_DB_CONTAINER\" psql -U \"$POSTGRES_USER\" -d \"$COV_DB\" -tAc \"$PROBE_SQL\" >&2; return 1; fi; command docker \"$@\"; }",
		`PROBE_SQL=SELECT format('clone: %s archive rows, %s archive chunks, %s llm log rows',
		  (SELECT count(*) FROM context_call_archive), (SELECT count(*) FROM show_chunks('context_call_archive')),
		  (SELECT count(*) FROM context_llm_log WHERE pipeline = 'backup-677-probe'))`)
	if code == 0 {
		t.Fatalf("coverage.sh went on after its container did not start:\n%s", out)
	}
	// Two chunks: seedBackupRows writes one row of yesterday and one of today.
	if want := "clone: 0 archive rows, 2 archive chunks, 1 llm log rows"; !strings.Contains(out, want) {
		t.Errorf("want %q in the script's output:\n%s", want, out)
	}
	var left int
	if err := pool.QueryRow(context.Background(), `SELECT count(*) FROM pg_database WHERE datname = $1`, clone).Scan(&left); err != nil {
		t.Fatal(err)
	}
	if left != 0 {
		t.Errorf("the clone %s outlived the script", clone)
	}
}
