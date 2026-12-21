package events

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/jackc/pgx/v5/pgconn"
)

// shmBuildError is the error of the production switch (issue #695) in the
// wrapping of the index stage: code, file, routine and message as PostgreSQL
// 18 sends them for a segment /dev/shm cannot hold (read from the server in
// the test container: maintenance_work_mem 1 GB, /dev/shm 64 MB, two
// workers); segment name and size are those of the production log.
func shmBuildError() error {
	return fmt.Errorf("embed-migrate: create index (%s): %w", verifyNextHNSWIndexName, &pgconn.PgError{
		Severity: "ERROR", Code: "53100", File: "dsm_impl.c", Line: 307, Routine: "dsm_impl_posix",
		Message: `could not resize shared memory segment "/PostgreSQL.3141592653" to 4291891424 bytes: No space left on device`,
	})
}

func TestIndexBuildFailureDetailNamesSharedMemory(t *testing.T) {
	err := shmBuildError()
	detail := indexBuildFailureDetail(err)
	if detail != indexBuildShmCause+". Error: "+err.Error() {
		t.Fatalf("detail = %q, want the shared memory cause before the server's text", detail)
	}
	for _, want := range []string{"/dev/shm", "maintenance_work_mem", "shm_size", "not a disk error"} {
		if !strings.Contains(indexBuildShmCause, want) {
			t.Errorf("cause %q does not name %q", indexBuildShmCause, want)
		}
	}

	// The red verdict's summary is what last_error stores: the gate's and
	// the repair's both keep the cause and the SQLSTATE within the column's
	// 500 runes.
	sum := verifyRedSummary(&verifyReport{Index: verifyIndexSection{Result: verifyRed, Detail: detail}})
	if sum != "verify red: index: "+detail || utf8.RuneCountInString(sum) > 500 {
		t.Errorf("gate summary (%d runes) = %q, want the whole detail within 500 runes", utf8.RuneCountInString(sum), sum)
	}
	if n := utf8.RuneCountInString("verify index repair red: index: " + detail); n > 500 {
		t.Errorf("repair summary is %d runes, the cut at 500 would take the SQLSTATE", n)
	}
}

// A 53100 that is not the POSIX segment in /dev/shm is a disk, and an
// out-of-memory of the segment is no full /dev/shm: their detail stays the
// server's text alone.
func TestIndexBuildFailureDetailLeavesOtherErrors(t *testing.T) {
	for name, err := range map[string]error{
		"data file": &pgconn.PgError{Severity: "ERROR", Code: "53100", File: "md.c", Routine: "mdzeroextend",
			Message: `could not extend file "base/16384/16397": No space left on device`},
		"mmap segment in the data directory": &pgconn.PgError{Severity: "ERROR", Code: "53100", File: "dsm_impl.c", Routine: "dsm_impl_mmap",
			Message: `could not resize shared memory segment "pg_dynshmem/mmap.123" to 1048576 bytes: No space left on device`},
		"segment out of memory": &pgconn.PgError{Severity: "ERROR", Code: "53200", File: "dsm_impl.c", Routine: "dsm_impl_posix",
			Message: `could not resize shared memory segment "/PostgreSQL.1" to 1048576 bytes: Cannot allocate memory`},
		"no server error": errors.New("embed-migrate: index idx_embedding_next_hnsw after the build: exists=false, valid=false"),
	} {
		wrapped := fmt.Errorf("embed-migrate: create index (%s): %w", verifyNextHNSWIndexName, err)
		if got := indexBuildFailureDetail(wrapped); got != wrapped.Error() {
			t.Errorf("%s: detail = %q, want the error unchanged", name, got)
		}
	}
}
