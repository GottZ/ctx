// Package cold packs a day of the call archive (context_call_archive) into a
// .ctxarc file (issue #698). This is the first half of taking old days out of
// the table: the file is written, checked and entered in the catalog
// (migration 216) as "packed", and every row stays in the table. Dropping a
// packed day is a later release's.
//
// # A run
//
// Pack takes one UTC day, which is one chunk of the table, through six steps:
//
//  1. the run lock, and the catalog row of the attempt (state packing)
//  2. the rows are read page by page, no snapshot over the whole length, and
//     written to <archive>.<attempt>.ctxarc.tmp; of each row its id, its
//     version and a digest of its content stay in memory
//  3. fsync, the final name (which is never taken from another file), fsync of
//     the directory
//  4. the file is read back from the disk and held against what step 2 read,
//     row by row: ids and contents
//  5. the index goes beside the file, and into the attempt's catalog row
//  6. the publishing transaction: under the erase lock the rows of the file are
//     held against the rows of the table, and the owners it gives their scopes
//     against today's, then the state becomes packed
//
// A run that stops anywhere before the end of step 6 leaves the table as it was
// and the catalog without a published file. The names of what it left in the
// directory follow from the attempt's catalog row, and the next run removes
// exactly those files before it begins.
//
// # Two locks
//
// The run lock ("ctx:archive-cold-run") belongs to the session of a
// connection and lasts for the run: one instance packs at a time. If the
// connection ends, the lock is free, and the run it belonged to stops. Should it
// go on for a moment, it does so under its own attempt id, which is in the names
// of its files and which step 6 looks for in the catalog.
//
// The erase lock ("ctx:archive-erase") belongs to the publishing transaction,
// exclusively. Every deletion of archive rows holds it, shared, from before
// its first look at the rows to its commit
// (internal/store/call_archive_erasure.go). So a deletion lies wholly before the
// publication, and then the file has rows the table has not and is written
// anew, or wholly after it, and then it finds the file in the catalog and names
// it in its order. A run never holds it while it reads or writes files.
//
// Source: https://github.com/GottZ/ctx
package cold

import (
	"fmt"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// The two locks (package comment). Both sides of the erase lock use these two
// keys; the shared one is eraseLockSQL of internal/store.
const (
	tryRunLockSQL     = `SELECT pg_try_advisory_lock(hashtext('ctx:archive-cold-run'), 0)`
	releaseRunLockSQL = `SELECT pg_advisory_unlock(hashtext('ctx:archive-cold-run'), 0)`
	eraseLockSQL      = `SELECT pg_advisory_xact_lock(hashtext('ctx:archive-erase'), 0)`
)

// Options are what a run works with.
type Options struct {
	Pool *pgxpool.Pool
	// Dir is archive.cold_dir.
	Dir string
	// Memory bounds the longest line of the file and what is kept about its
	// rows, on both ways (arcfile.WriterOptions.Memory); 0: the format's
	// default; below 0: there is not enough to pack at all (LimitMemory).
	Memory int64

	test testHooks
}

// testHooks are the places where a test steps in; nil in ctxd.
type testHooks struct {
	// after runs when step n of an attempt has ended (0: a page of step 2 is
	// written). An error ends the run as a failure of that step would.
	after func(n int, a attempt) error
	// publishing runs within step 6, under the erase lock, when the file has been
	// held against the table and nothing is written yet.
	publishing func()
	// disk wraps what the run does to its directory.
	disk func(disk) disk
}

func (h testHooks) step(n int, a attempt) error {
	if h.after == nil {
		return nil
	}
	return h.after(n, a)
}

// Refusal is a run that was not begun, or not ended, for a reason an operator
// can act on. The table is as it was.
type Refusal struct{ Reason string }

func (r *Refusal) Error() string { return r.Reason }

func refuse(format string, args ...any) error {
	return &Refusal{Reason: fmt.Sprintf(format, args...)}
}

// Result is the packed file of a day as the catalog has it.
type Result struct {
	// AlreadyPacked: the file was there before this run, which wrote nothing.
	AlreadyPacked bool   `json:"already_packed"`
	ID            string `json:"id"`
	State         string `json:"state"`
	Generation    int    `json:"generation"`
	Part          int    `json:"part"`
	// Place is the directory, as ctxd sees it; File and Index are the names in
	// it.
	Place      string     `json:"place"`
	File       string     `json:"file"`
	Index      string     `json:"index"`
	RangeStart time.Time  `json:"range_start"`
	RangeEnd   time.Time  `json:"range_end"`
	PackedAt   time.Time  `json:"packed_at"`
	Rows       int64      `json:"rows"`
	FirstRow   *time.Time `json:"first_row"`
	LastRow    *time.Time `json:"last_row"`
	FileBytes  int64      `json:"file_bytes"`
	PlainBytes int64      `json:"plain_bytes"`
	SHA256     string     `json:"sha256"`
	// LateRows are rows of the day that came after the file was read, as of
	// PackedAt: no file holds them, the table does.
	LateRows int64 `json:"late_rows"`
	// Run is what this run did; nil when it wrote nothing.
	Run *RunStats `json:"run,omitempty"`
}

// RunStats is the account of a run that packed.
type RunStats struct {
	// Attempts: more than 1 when a deletion took rows of the day while it was
	// packed, and the file was written anew.
	Attempts int `json:"attempts"`
	// The time of the last attempt's reading and writing, of its check, and how
	// long the publishing transaction held the erase lock.
	PackMS   int64 `json:"pack_ms"`
	VerifyMS int64 `json:"verify_ms"`
	LockMS   int64 `json:"lock_ms"`
}
