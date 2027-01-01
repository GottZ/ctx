// Package cold takes old days of the call archive (context_call_archive) out
// of the table and into files (issue #698), in two steps that are asked for one
// by one. Pack writes a day into a .ctxarc file, checks it and enters it in the
// catalog (migration 216) as "packed"; every row stays in the table. Drop reads
// that file whole once more and takes the day out of the table; its rows are in
// the file alone from then on, and the catalog says "cold". So a row is at any
// time in the table, or in a file that is cold. A third step reaches the rows that
// were deleted since: Apply takes them out of the files, on command alone. Beside the files
// lies a copy of every erasure order, which a restored database lacks (orders.go).
//
// # Packing
//
// Pack takes one UTC day, which is one chunk of the table, through six steps. Before the
// first of them the catalog has the day as one that is owed a file (owe):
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
// directory follow from the attempt's catalog row, and exactly those files are
// removed by the next run before it begins, or by Tidy, which ctxd calls at its
// start and before each run of the archive's janitor. Until then the file of
// step 3 can be read and holds rows that are deleted meanwhile, so deletions
// and the report say that it is there (internal/store).
//
// The catalog that calls an attempt stopped can be wrong: a dump that was taken
// while a day was packed has it so for good, and once it is restored the file of
// that day may be the only copy of its rows. So a finished file goes only when each
// of its rows is somewhere else (onlyHere): in the table with the same content, as a
// drop asks it, or taken by an erasure order that was given since the file was read.
// Any other stays, also one that cannot be read or does not pass its check, with a
// warning, until the rows are in the table again or somebody has removed it. A run
// that fails takes back the file it has just written itself without asking: that one
// came from the table a moment ago.
//
// A day that was to be packed is owed a file until it has one, whatever became of the
// packing: an entry in the catalog says so from before anything that can hang or fail
// (owe) to the publication, with an attempt while there is one and without between two
// and after the last (discard), and the archive's janitor drops no such day. So no run takes
// away the one copy of a day and a later one the other, with nothing published between
// the two.
//
// # Dropping
//
// Drop takes a packed day, whose copy in this directory the catalog has as
// present, through four steps:
//
//  1. the file is read whole, without a lock: its checksum is the catalog's, and
//     of each row its id and a digest of its content stay in memory
//  2. the rows of the day are read from the table and held against the digests
//  3. rows of the file that the table does not have have to be named by an
//     erasure order for this file; one that none names was taken away behind the
//     catalog's back, and the day stays
//  4. the dropping transaction: the erase lock, then the file's catalog row, then
//     the chunk; the rows are held against the file once more, by id and
//     version; those that came after the file was read are set aside, the chunk is
//     dropped, they are put back, and the state becomes cold
//
// Nothing of it lasts unless the COMMIT does. A row that is deleted or changed
// between steps 1 and 4 starts Drop anew. A file found damaged or gone is
// entered as that, and its day stays in the table.
//
// # Applying erasure orders
//
// A deletion does not reach a file. It leaves an order that names the file
// (internal/store/call_archive_erasure.go), and Apply writes the file anew
// without the rows that its open orders take: the next generation, under a name of
// its own. The file is the only source, never the table, which is empty after a
// restore. A packed file is written anew as a cold one is: it holds the deleted
// rows as well, and afterwards it holds what the table has again, so a drop finds
// nothing missing that an order would have to explain.
//
//  1. the file is read whole and held against the catalog, and the orders that
//     are open now are asked about every row. No row goes: the orders are applied,
//     the file stays. Every row goes: there will be no file, and the state becomes
//     empty
//  2. the attempt's id goes into the file's catalog row; the state stays
//  3. the file is read again and written to a temporary name: a frame without a row
//     that goes is copied as it stands, of any other the lines that stay are
//     compressed anew, not one of them changed
//  4. fsync, the final name, fsync of the directory
//  5. the new file is read back from the disk: every row that stays is there, in its
//     place and byte for byte, no order takes any, and there is no other
//  6. the index goes beside the file
//  7. the transaction: the erase lock, then the file's catalog row; the row gets the
//     new generation and its index, the old file becomes replaced, and exactly the
//     orders of step 1 are applied. One that came since stays open
//  8. the old file is removed, after the COMMIT
//
// So the catalog has one valid generation at any time. What a stopped run left, a
// new file before the COMMIT or the old one after it, is removed as the files of a
// stopped packing are. The transaction runs on the session that holds the run
// lock: once another run has that lock, no COMMIT of this one can come any more.
//
// # Two locks
//
// The run lock ("ctx:archive-cold-run") belongs to the session of a
// connection and lasts for the run: one instance packs, drops or applies orders at
// a time. If the connection ends, the lock is free, and the run it belonged to stops. Should it
// go on for a moment, it does so under its own attempt id, which is in the names
// of its files and which step 6 looks for in the catalog.
//
// The erase lock ("ctx:archive-erase") belongs to the publishing, to the
// dropping and to the applying transaction, exclusively. Every deletion of archive
// rows holds it, shared, from before
// its first look at the rows to its commit
// (internal/store/call_archive_erasure.go). So a deletion lies wholly before the
// publication, and then the file has rows the table has not and is written
// anew, or wholly after it, and then it finds the file in the catalog and names
// it in its order. A run never holds it while it reads or writes files.
//
// Of a published file the erase lock comes before its catalog row, and both
// before the chunk. Behind the erase lock the janitor takes the chunk of a day that has
// no file first, and then closes the catalog and the table of the places to writers
// (record, dropUnpacked): who has a row of either to write by then waits for neither. A deletion holds the first and asks for the second (the key
// its orders refer to); one that waited for the lock behind a chunk that is
// being dropped would not see the rows that are put back.
//
// Source: https://github.com/GottZ/ctx
package cold

import (
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/callarchive/record"
	"github.com/GottZ/ctx/internal/store"
)

// The run lock (package comment). The erase lock is record.EraseLockSQL; the
// shared side of it is eraseLockSQL of internal/store.
const (
	tryRunLockSQL     = `SELECT pg_try_advisory_lock(` + store.ArchiveRunLock + `)`
	releaseRunLockSQL = `SELECT pg_advisory_unlock(` + store.ArchiveRunLock + `)`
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

	// first: the server was started with Dir, and no run has opened it since (openPlace).
	first bool
	// opened: where Tidy says that it has opened Dir; nil: nowhere.
	opened *bool
	life   *life // what the run does to Dir, for who watches it
	test   testHooks
}

// testHooks are the places where a test steps in; nil in ctxd.
type testHooks struct {
	// after runs when step n of an attempt has ended (0: a page of step 2 is
	// written). An error ends the run as a failure of that step would.
	after func(n int, a attempt) error
	// publishing runs within step 6, under the erase lock, when the file has been
	// held against the table and nothing is written yet.
	publishing func()
	// dropped runs when step n of Drop has ended; within the transaction, tx is
	// set: 4 under the erase lock and the chunk's, 5 when the chunk is dropped, 6
	// with everything done but the COMMIT; 7 comes after it.
	dropped func(n int, tx pgx.Tx) error
	// applied runs when step n of a rewrite has ended (rewrite.next); within its
	// transaction, tx is set: inSettle under the erase lock and the row's, 7 with
	// everything done but the COMMIT; 8 comes after it.
	applied func(n int, tx pgx.Tx) error
	// disk wraps what the run does to its directory.
	disk func(disk) disk
	// top says instead of the kernel whether dir is the top of a file system (isTop).
	top func(dir string) (top, folder bool)
}

func (h testHooks) step(n int, a attempt) error {
	if h.after == nil {
		return nil
	}
	return h.after(n, a)
}

func (h testHooks) dropStep(n int, tx pgx.Tx) error {
	if h.dropped == nil {
		return nil
	}
	return h.dropped(n, tx)
}

func (h testHooks) applyStep(n int, tx pgx.Tx) error {
	if h.applied == nil {
		return nil
	}
	return h.applied(n, tx)
}

// inSettle is the step within the transaction of a rewrite, before it writes.
const inSettle = -1

// Refusal is a run that was not begun, or not ended, for a reason an operator
// can act on. The table is as it was.
type Refusal struct {
	Reason string
	// Busy: nothing is wrong, something holds the archive now. It is then a
	// record.ErrBusy.
	Busy bool
	// Silent: the run was begun, or stands before one that was, and its process does not
	// come back from the directory (life.go). It is then a record.ErrSilent.
	Silent bool
}

func (r *Refusal) Error() string { return r.Reason }
func (r *Refusal) Is(target error) bool {
	return r.Busy && target == record.ErrBusy || r.Silent && target == record.ErrSilent
}

func refuse(format string, args ...any) error {
	return &Refusal{Reason: fmt.Sprintf(format, args...)}
}

func busy(format string, args ...any) error {
	return &Refusal{Reason: fmt.Sprintf(format, args...), Busy: true}
}

// Result is the packed file of a day as the catalog has it.
type Result struct {
	// AlreadyPacked: the file was there before this run, which wrote no file.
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
	ColdAt     *time.Time `json:"cold_at,omitempty"`
	Rows       int64      `json:"rows"`
	FirstRow   *time.Time `json:"first_row"`
	LastRow    *time.Time `json:"last_row"`
	FileBytes  int64      `json:"file_bytes"`
	PlainBytes int64      `json:"plain_bytes"`
	SHA256     string     `json:"sha256"`
	// LateRows are rows of the day that came after the file was read, as of
	// PackedAt, or of ColdAt once the day is cold: no file holds them, the table
	// does.
	LateRows int64 `json:"late_rows"`
	// Run is what this run did; nil when it wrote nothing. Drop is what it took
	// to drop the day; nil when this run did not.
	Run  *RunStats  `json:"run,omitempty"`
	Drop *DropStats `json:"drop,omitempty"`

	store, copy string // the place of the file, and its state there
}

// DropStats is the account of a run that dropped a day.
type DropStats struct {
	// ErasedRows are rows of the file that the table did not have any more; an
	// erasure order names the file for each.
	ErasedRows int64 `json:"erased_rows"`
	// The time to read the file, to hold the table's rows against it, to wait for
	// the locks of the dropping transaction, and how long that held the erase lock
	// then.
	VerifyMS  int64 `json:"verify_ms"`
	CompareMS int64 `json:"compare_ms"`
	WaitMS    int64 `json:"wait_ms"`
	LockMS    int64 `json:"lock_ms"`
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
