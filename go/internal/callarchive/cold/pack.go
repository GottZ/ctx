package cold

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"runtime/debug"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/callarchive/arcfile"
	"github.com/GottZ/ctx/internal/callarchive/rows"
	"github.com/GottZ/ctx/internal/pgxdb"
	"github.com/GottZ/ctx/internal/provenance"
	"github.com/GottZ/ctx/internal/store"
)

// pageRows is the page of step 2, the export's.
const pageRows = 100

// cleanupGrace is what a run that was told to stop may take to remove its files
// and its catalog row: as long as pgxdb gives a transaction to end.
const cleanupGrace = 5 * time.Second

// inRange selects the rows of a chunk's range.
const inRange = `t.created_at >= $1 AND t.created_at < $2`

// errChanged: the table has rows of the file no more, or not as they were read,
// or a scope of them has another owner. The file is thrown away and written
// anew.
var errChanged = errors.New("call archive: the day changed while it was packed")

// rowSum is what a run keeps of a row it has read, or, unread, of one that was
// listed and not there any more when its page was read.
type rowSum struct {
	unread  bool
	content [sha256.Size]byte
	version uint32 // xmin: an UPDATE gives the row another one
}

// read counts the rows of sums that were read.
func read(sums map[uuid.UUID]rowSum) (n int) {
	for _, s := range sums {
		if !s.unread {
			n++
		}
	}
	return n
}

// run is one Pack.
type run struct {
	Options
	start, end time.Time
	place      *place          // nil: not opened yet
	columns    map[string]bool // Drop: those that the rows of the file have
	closePlace func()
	leftover   error                // of a rewrite, that could not be cleared
	kept       []keptFile           // the finished files of stopped attempts that stay; nil: not all were looked at
	sums       map[uuid.UUID]rowSum // of the last attempt
}

// Pack packs the UTC day that begins at day (package comment) and returns the
// file's catalog entry. A day whose file is published already is answered from
// the catalog. A Refusal says why nothing was packed; after any error the table
// is as it was and the catalog names no new file, unless the database could not
// be reached to find out: the next run then settles it. A day that could have been
// packed is owed a file then (owe).
func Pack(ctx context.Context, o Options, day time.Time) (*Result, error) {
	owed, err := owe(ctx, o.Pool, day)
	if err != nil {
		return nil, err
	}
	r := &run{Options: o, start: day.UTC(), end: day.UTC().AddDate(0, 0, 1)}
	res, err := r.pack(ctx)
	var no *Refusal
	if owed && errors.As(err, &no) && stillOwed(ctx, o.Pool, day) {
		err = fmt.Errorf("%w. %s", err, DayStays)
	}
	return res, err
}

// stillOwed: a day that was owed a file when its packing began is owed one now that this has
// failed. It can have been given up under the run (store.GiveUpSQL). Where that cannot be
// told, it was not.
func stillOwed(ctx context.Context, pool *pgxpool.Pool, day time.Time) bool {
	ctx, stop := context.WithTimeout(context.WithoutCancel(ctx), cleanupGrace)
	defer stop()
	owed, err := owes(ctx, pool, day)
	return owed || err != nil
}

// DayStays is what holds of a day that is owed a file.
const DayStays = "The day stays in the table until a file of it has been checked, whatever archive.retention_days and archive.max_bytes say"

// StaysError is why the packing of a day that is owed a file has failed. A Refusal says that
// the day stays itself. (It holds as well when the file was published and only the word of it
// is lost: the drop checks it.)
type StaysError struct{ Err error }

func (e *StaysError) Error() string { return e.Err.Error() + ". " + DayStays }
func (e *StaysError) Unwrap() error { return e.Err }

// owe enters the UTC day that begins at day in the catalog as one that is owed a file, and
// says whether it is owed one now. It comes before everything that a packing can hang at,
// fail at or be refused for: the start of its process (Worker.Pack), another run, the
// memory, the directory. The janitor would take a day that is due for one that nobody
// wanted packed, and drop the only copy of it, while its packing hangs or whoever asked
// for it repairs what was wrong. The entry goes when a file of the day is published, or,
// if the day has no row any more, with its chunk (record, dropEmpty).
//
// A day that is no day to pack is owed nothing: one that is not over, or is not one chunk
// of the table (chunk says so), and one that the catalog has a file of. One without a row
// is owed nothing either, and is entered all the same: a row of it can still be on its way,
// which nobody could tell afterwards from one that nobody wanted packed.
//
// A janitor that is about to drop the day has or waits for the lock of its chunk, and
// closes the catalog to writers then for a last look into it (record, dropUnpacked). So
// nothing here asks the chunk for anything before the entry is there: the janitor sees it,
// or was first, and then there is no chunk by the time that the catalog is open again and
// the statement, which waited for that, looks for one.
func owe(ctx context.Context, pool *pgxpool.Pool, day time.Time) (owed bool, err error) {
	start, end := day.UTC(), day.UTC().AddDate(0, 0, 1)
	_, err = pool.Exec(ctx, `INSERT INTO context_call_archive_cold (id, range_start, range_end, part, state)
	  SELECT $1::uuid, c.range_start, c.range_end, 1, 'packing' FROM timescaledb_information.chunks c
	   WHERE c.hypertable_schema = current_schema() AND c.hypertable_name = 'context_call_archive' AND c.range_start = $2 AND c.range_end = $3 AND c.range_end <= now()
	  ON CONFLICT (range_start, range_end, part) DO NOTHING`, newID(), start, end)
	if err == nil {
		owed, err = owes(ctx, pool, day)
	}
	if err != nil {
		return false, fmt.Errorf("call archive: enter the day as one to pack: %w", err)
	}
	return owed, nil
}

// owes: the catalog has the UTC day that begins at day as one that is owed a file, and the
// table has a row of it.
func owes(ctx context.Context, pool *pgxpool.Pool, day time.Time) (owed bool, err error) {
	return owed, pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM context_call_archive_cold WHERE range_start = $1 AND range_end = $2 AND part = 1 AND state = 'packing')
	  AND EXISTS (SELECT 1 FROM context_call_archive t WHERE `+inRange+`)`, day.UTC(), day.UTC().AddDate(0, 0, 1)).Scan(&owed)
}

// pack is Pack, once the day is in the catalog.
func (r *run) pack(ctx context.Context) (*Result, error) {
	if r.Memory < 0 {
		return nil, refuse("the container leaves less memory beside the server (its limit less GOMEMLIMIT) than packing takes, %d MiB: give it more", packBase>>20)
	}
	ctx, unlock, err := lockRun(ctx, r.Pool)
	if err != nil {
		return nil, err
	}
	defer unlock()
	defer r.close()
	// What a stopped attempt left goes first, whatever day is asked for: its file
	// can hold rows that are deleted by now, and no order names it.
	left, err := stoppedAttempts(ctx, r.Pool)
	if err != nil {
		return nil, err
	}
	var leftErr error
	if left {
		leftErr = r.open(ctx)
	}
	// Then what the catalog and the table say: a packed day is answered whatever
	// became of its rows or of the directory, and one that is no day to pack leaves no
	// trace in the directory.
	if have, err := r.published(ctx); err != nil || have != nil {
		if leftErr != nil {
			slog.Warn("call archive: what a stopped packing attempt left is still there", "error", leftErr)
		}
		return have, err
	}
	if leftErr != nil {
		return nil, leftErr
	}
	size, err := r.chunk(ctx)
	if err != nil {
		return nil, err
	}
	if err := noDump(ctx, r.Pool, "would have this packing in it and not the file, which nobody who restores it would know of"); err != nil {
		return nil, err
	}
	if err := r.open(ctx); err != nil {
		return nil, err
	}
	for _, k := range r.kept {
		if k.start.Equal(r.start) {
			return nil, refuse("an earlier packing run of %s has left the file %s, which stays: %s. The day is not packed until these rows are in the table again or somebody has removed the file", r.start.Format(time.DateOnly), k.File, k.Reason)
		}
	}
	if err := r.roomFor(size); err != nil {
		return nil, err
	}
	// A deletion that runs beside this takes rows, so every round misses some
	// that the one before has read. One that misses none has another cause, and
	// that could go on for ever.
	var before map[uuid.UUID]rowSum
	for n := 1; ; n, before = n+1, r.sums {
		stats, err := r.attempt(ctx)
		if errors.Is(err, errChanged) && ctx.Err() == nil {
			if n > 1 && !missesSome(before, r.sums) {
				return nil, refuse("the rows of %s keep changing while they are packed (%v)", r.start.Format(time.DateOnly), err)
			}
			continue
		}
		if err != nil {
			return nil, withCause(ctx, err)
		}
		res, err := r.published(ctx)
		if err != nil {
			return nil, err
		}
		if res == nil {
			return nil, errors.New("call archive: the packed file is not in the catalog")
		}
		stats.Attempts = n
		res.AlreadyPacked, res.Run = false, stats
		return res, nil
	}
}

// open opens the directory, once, and clears what stopped attempts left in it.
func (r *run) open(ctx context.Context) error {
	if r.place != nil {
		return nil
	}
	p, closePlace, err := openPlace(ctx, r.Options)
	if err != nil {
		return err
	}
	if err := r.clearStopped(ctx, p); err != nil {
		closePlace()
		return err
	}
	// What a rewrite left stands in the way of its own file alone.
	if r.leftover = clearRewrites(ctx, r.Pool, p); r.leftover != nil {
		slog.Warn("call archive: what a rewrite left is still there, the next run tries again", "error", r.leftover)
	}
	r.place, r.closePlace = p, closePlace
	return nil
}

func (r *run) close() {
	if r.closePlace != nil {
		r.closePlace()
	}
}

// missesSome: now has not read a row that before has.
func missesSome(before, now map[uuid.UUID]rowSum) bool {
	for id, s := range before {
		if t := now[id]; !s.unread && (t == (rowSum{}) || t.unread) {
			return true
		}
	}
	return false
}

// withCause adds why ctx ended to an error that came of it.
func withCause(ctx context.Context, err error) error {
	if cause := context.Cause(ctx); cause != nil && !errors.Is(err, cause) {
		return fmt.Errorf("%w (%w)", err, cause)
	}
	return err
}

// runLock is the run lock while a run has it: the session of conn holds it.
type runLock struct {
	conn  *pgxpool.Conn
	base  context.Context // of the run, without its end
	lost  context.CancelCauseFunc
	pause func() // ends the watch over conn
}

// lockRun takes the run lock on a connection of its own. The context it returns
// ends when that connection does: the lock is gone then, and another instance
// may be packing.
func lockRun(ctx context.Context, pool *pgxpool.Pool) (context.Context, func(), error) {
	ctx, l, err := takeRunLock(ctx, pool)
	if err != nil {
		return nil, nil, err
	}
	return ctx, l.release, nil
}

func takeRunLock(ctx context.Context, pool *pgxpool.Pool) (context.Context, *runLock, error) {
	conn, err := pool.Acquire(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("call archive: run lock: %w", err)
	}
	var got bool
	if err := conn.QueryRow(ctx, tryRunLockSQL).Scan(&got); err != nil {
		conn.Release()
		return nil, nil, fmt.Errorf("call archive: run lock: %w", err)
	}
	if !got {
		conn.Release()
		return nil, nil, busy("a run over the archive's files is at work already, here or by another instance: it packs or drops a day, writes a file anew, checks one, clears up after a stopped run, takes files into the catalog, or copies the erasure orders; ask again when it is done")
	}
	locked, cancel := context.WithCancelCause(ctx)
	l := &runLock{conn: conn, base: context.WithoutCancel(ctx), lost: cancel}
	l.watch()
	return locked, l, nil
}

func (l *runLock) watch() {
	watch, stop := context.WithCancel(l.base)
	done := make(chan struct{})
	go func() {
		defer close(done)
		// Nobody notifies: this returns when the connection ends, or stop does.
		if _, err := l.conn.Conn().WaitForNotification(watch); err != nil && watch.Err() == nil {
			l.lost(fmt.Errorf("call archive: the run lock is lost: %w", err))
		}
	}()
	l.pause = func() { stop(); <-done }
}

// session runs fn on the connection that holds the lock. A transaction in there
// ends no later than the lock does, so while it is open no other run has begun.
func (l *runLock) session(fn func(*pgxpool.Conn) error) error {
	l.pause()
	defer l.watch()
	return fn(l.conn)
}

func (l *runLock) release() {
	l.pause()
	l.lost(nil)
	uctx, end := context.WithTimeout(l.base, cleanupGrace)
	defer end()
	if _, err := l.conn.Exec(uctx, releaseRunLockSQL); err != nil {
		_ = l.conn.Conn().Close(uctx) // the lock ends with its session
	}
	l.conn.Release()
}

// chunk finds the chunk of the day and returns its size in the table. A file
// holds a chunk whole: the day leaves the table later as a chunk.
func (r *run) chunk(ctx context.Context) (size int64, err error) {
	var over, some bool
	if err := r.Pool.QueryRow(ctx, `SELECT now() >= $2::timestamptz, EXISTS (SELECT 1 FROM context_call_archive t WHERE `+inRange+`)`, r.start, r.end).Scan(&over, &some); err != nil {
		return 0, fmt.Errorf("call archive: the day: %w", err)
	}
	switch name := r.start.Format(time.DateOnly); {
	case !over:
		return 0, refuse("%s is not over (UTC): its rows are still coming in", name)
	case !some:
		return 0, refuse("the table has no rows of %s", name)
	}
	c, err := r.findChunk(ctx)
	return c.size, err
}

// chunk is the part of the table that is the day.
type chunk struct {
	schema, table string
	name          string // as drop_chunks says it
	size          int64
}

func (r *run) findChunk(ctx context.Context) (c chunk, err error) {
	var from, to time.Time
	if err := r.Pool.QueryRow(ctx, `SELECT chunk_schema, chunk_name, format('%I.%I', chunk_schema, chunk_name), pg_total_relation_size(format('%I.%I', chunk_schema, chunk_name)::regclass), range_start, range_end
	   FROM timescaledb_information.chunks
	  WHERE hypertable_schema = current_schema() AND hypertable_name = 'context_call_archive' AND range_start <= $1 AND range_end > $1`, r.start).
		Scan(&c.schema, &c.table, &c.name, &c.size, &from, &to); err != nil {
		return c, fmt.Errorf("call archive: the chunk of the day: %w", err)
	}
	if !from.Equal(r.start) || !to.Equal(r.end) {
		return c, refuse("the chunk with %s reaches from %s to %s, which is not one UTC day", r.start.Format(time.DateOnly), from.UTC().Format(time.RFC3339), to.UTC().Format(time.RFC3339))
	}
	return c, nil
}

// roomFor refuses a day of size bytes in the table when the directory has less
// free: packed it takes less, whatever its rows are.
func (r *run) roomFor(size int64) error {
	free, known, err := r.place.Free()
	if err != nil {
		return refuse("%s: free space: %v", r.place.dir, err)
	}
	if known && free < uint64(max(size, 0)) {
		return refuse("%s has %d bytes free; the day takes %d in the table, and that much has to be free before it is packed", r.place.dir, free, size)
	}
	return nil
}

// publishedSQL reads the file of a range as the catalog has it, with the rows
// that came too late for it (publish).
const publishedSQL = `SELECT c.id::text, c.state, c.generation, c.part, c.packed_at, c.cold_at, c.rows, c.first_row, c.last_row, c.file_bytes, c.plain_bytes, encode(c.file_sha256, 'hex'),
       coalesce(p.file_name, ''), coalesce(p.state, 'missing'), coalesce(s.id::text, ''), coalesce(s.place, ''),
       coalesce((SELECT l.rows FROM context_call_archive_cold l WHERE l.range_start = c.range_start AND l.range_end = c.range_end AND l.part = c.part + 1 AND l.state = 'packing' AND l.attempt IS NULL), 0)
  FROM context_call_archive_cold c
  LEFT JOIN context_call_archive_copies p ON p.archive_id = c.id AND p.generation = c.generation
  LEFT JOIN context_call_archive_stores s ON s.id = p.store_id
 WHERE c.range_start = $1 AND c.range_end = $2 AND c.state <> 'packing' ORDER BY c.part DESC, p.state <> 'present', s.created_at LIMIT 1`

// catalogued is the day's file as the catalog has it; nil: it has none.
func (r *run) catalogued(ctx context.Context) (*Result, error) {
	res := Result{AlreadyPacked: true, RangeStart: r.start, RangeEnd: r.end}
	err := r.Pool.QueryRow(ctx, publishedSQL, r.start, r.end).Scan(&res.ID, &res.State, &res.Generation, &res.Part, &res.PackedAt, &res.ColdAt, &res.Rows,
		&res.FirstRow, &res.LastRow, &res.FileBytes, &res.PlainBytes, &res.SHA256, &res.File, &res.copy, &res.store, &res.Place, &res.LateRows)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("call archive: the day in the catalog: %w", err)
	}
	if n := len(res.File) - len(arcfile.Suffix); n > 0 {
		res.Index = res.File[:n] + arcfile.IndexSuffix
	}
	return &res, nil
}

// published is the day's packed file if the catalog has one. A file the catalog
// knows to be gone or damaged is no answer, and packing its day again is not
// this release's.
func (r *run) published(ctx context.Context) (*Result, error) {
	res, err := r.catalogued(ctx)
	if err != nil || res == nil {
		return nil, err
	}
	if res.State != "packed" {
		return nil, refuse("the catalog has a file of %s in the state %s; this release packs a day only once", r.start.Format(time.DateOnly), res.State)
	}
	if res.copy != copyPresent {
		return nil, refuse("the catalog has the file of %s, %s, as %s; this release packs a day only once", r.start.Format(time.DateOnly), res.File, res.copy)
	}
	return res, nil
}

// copyPresent is the state of a file that is where the catalog says,
// copyOffline that of one an operator has put where ctx cannot read it
// (context_call_archive_copies).
const (
	copyPresent = "present"
	copyOffline = "offline"
)

// attempt takes the day through the six steps once. Whatever ends it before
// the publication, its files go again, and its catalog row makes room for one that
// says that the day is owed a file.
func (r *run) attempt(ctx context.Context) (stats *RunStats, err error) {
	stats = &RunStats{}
	archive, err := store.ClockID(ctx, r.Pool) // its time is when the file was begun
	if err != nil {
		return stats, fmt.Errorf("call archive: enter the attempt: %w", err)
	}
	a := attempt{archive: archive, id: newID(), start: r.start, part: 1, generation: 1}
	defer func() {
		if err == nil {
			return
		}
		dctx, stop := context.WithTimeout(context.WithoutCancel(ctx), cleanupGrace)
		defer stop()
		published, derr := discard(dctx, r.Pool, r.place, a, true)
		switch {
		case derr != nil:
			err = fmt.Errorf("%v; what the run left is still there, the next run removes it: %w", err, derr) //nolint:errorlint // the run is over, whatever err was
		case published:
			err = nil // the answer to the COMMIT was lost, the COMMIT was not; stats has what is known
		}
	}()

	if err := r.enter(ctx, a); err != nil {
		return stats, fmt.Errorf("call archive: enter the attempt: %w", err)
	}
	if err := r.test.step(1, a); err != nil {
		return stats, err
	}

	began := time.Now()
	sums, err := r.write(ctx, a)
	if err != nil {
		return stats, r.actionable(err)
	}
	if err := r.test.step(2, a); err != nil {
		return stats, err
	}
	// Before there is a finished file: a deletion from here on takes rows that it has
	// (onlyHere). The publication sets the time anew.
	if tag, err := r.Pool.Exec(ctx, `UPDATE context_call_archive_cold SET packed_at = clock_timestamp() WHERE id = $1::uuid AND attempt = $2::uuid AND state = 'packing'`, a.archive, a.id); err != nil {
		return stats, fmt.Errorf("call archive: the time of the reading: %w", err)
	} else if err := stillMine(tag); err != nil {
		return stats, err
	}
	if err := errors.Join(r.place.Publish(a.tmp(), a.file()), r.place.Sync()); err != nil {
		return stats, r.actionable(err)
	}
	r.sums, stats.PackMS = sums, time.Since(began).Milliseconds()
	if err := r.test.step(3, a); err != nil {
		return stats, err
	}

	began = time.Now()
	debug.FreeOSMemory() // the encoder's window, before the decoder takes its own
	idx, err := r.verify(ctx, a, sums)
	if err != nil && ctx.Err() != nil {
		return stats, err
	}
	if err != nil {
		return stats, refuse("the file just written to %s does not hold what was read from the table: %v", r.place.dir, err)
	}
	stats.VerifyMS = time.Since(began).Milliseconds()
	if err := r.test.step(4, a); err != nil {
		return stats, err
	}

	if err := errors.Join(write(r.place, a.tmpIndex(), idx.WriteFile), r.place.Publish(a.tmpIndex(), a.index()), r.place.Sync()); err != nil {
		return stats, r.actionable(err)
	}
	if err := enterIndex(ctx, r.Pool, a, idx); err != nil {
		return stats, err
	}
	if err := r.test.step(5, a); err != nil {
		return stats, err
	}

	held, err := r.publish(ctx, a, idx, sums, time.Since(began)+time.Duration(stats.PackMS)*time.Millisecond)
	if err != nil {
		return stats, err
	}
	stats.LockMS = held.Milliseconds()
	return stats, r.test.step(6, a)
}

// enter puts a into the catalog, in the place of the entry that says that the day is owed
// a file (owe, discard).
func (r *run) enter(ctx context.Context, a attempt) error {
	return pgxdb.Write(ctx, r.Pool, pgxdb.At("call archive: enter an attempt"), func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `DELETE FROM context_call_archive_cold WHERE range_start = $1 AND range_end = $2 AND part = 1 AND state = 'packing' AND attempt IS NULL`, r.start, r.end); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `INSERT INTO context_call_archive_cold (id, range_start, range_end, part, state, attempt)
		  VALUES ($1::uuid, $2, $3, $4, 'packing', $5::uuid)`, a.archive, r.start, r.end, a.part, a.id)
		return err
	})
}

func newID() string { return uuid.Must(uuid.NewV7()).String() }

// actionable turns what an operator can act on into a refusal: a failure of the
// directory, a full disk for one, and a day that takes more memory than there
// is. Any other error stays what it is.
func (r *run) actionable(err error) error {
	var path *fs.PathError
	var link *os.LinkError
	switch {
	case errors.As(err, &path), errors.As(err, &link):
		return refuse("%s: %v", r.place.dir, err)
	case errors.Is(err, arcfile.ErrMemory):
		return refuse("%v; the limit follows from what the container leaves beside the server: give it more memory", err)
	}
	return err
}

// write is step 2 up to its fsync: the day in a.tmp(). It returns what the
// file was given, row by row.
func (r *run) write(ctx context.Context, a attempt) (map[uuid.UUID]rowSum, error) {
	sums := map[uuid.UUID]rowSum{}
	n := 0
	// The file comes first: a directory that cannot be written is found before
	// the day is read.
	return sums, write(r.place, a.tmp(), func(w io.Writer) error {
		plan, err := rows.List(ctx, r.Pool, inRange, []any{r.start, r.end}, 0)
		if err != nil {
			return err
		}
		callers, err := r.callers(ctx)
		if err != nil {
			return err
		}
		var migration int
		if err := r.Pool.QueryRow(ctx, `SELECT max(version)::int FROM _migrations`).Scan(&migration); err != nil {
			return fmt.Errorf("call archive: migration: %w", err)
		}
		dec, err := rows.NewDecoder()
		if err != nil {
			return err
		}
		defer dec.Close()
		now := time.Now()
		aw, err := arcfile.NewWriter(w, arcfile.Header{CreatedAt: &now, CtxVersion: provenance.BuildVersion(), Migration: migration, Archive: r.header(a)},
			arcfile.WriterOptions{Memory: r.Memory})
		if err != nil {
			return err
		}
		if err := plan.Read(ctx, r.Pool, inRange, []any{r.start, r.end}, pageRows, func(raw *rows.Raw) error {
			row, err := dec.Row(raw)
			if err != nil {
				return err
			}
			line, err := plan.Line(row)
			if err != nil {
				return err
			}
			var call struct {
				ID *uuid.UUID `json:"call_id"`
			}
			if err := rows.Exact(row.Meta, &call); err != nil {
				return fmt.Errorf("call archive: row %s: call_id: %w", row.ID, err)
			}
			if call.ID != nil {
				line.Log = callers[*call.ID]
			}
			content, err := contentOf(line)
			if err != nil {
				return fmt.Errorf("call archive: row %s: %w", row.ID, err)
			}
			if err := aw.Write(line); err != nil {
				return err
			}
			id, err := uuid.Parse(line.ID())
			if err != nil {
				return err
			}
			sums[id] = rowSum{content: content, version: raw.Version}
			if n++; n%pageRows == 1 {
				return r.test.step(0, a)
			}
			return nil
		}); err != nil {
			return err
		}
		if n == 0 {
			return refuse("the rows of %s were deleted while they were read", r.start.Format(time.DateOnly))
		}
		_, err = aw.Close(struct {
			Rows int `json:"rows"`
			// Gone were listed and deleted before their page was read.
			Gone int `json:"rows_gone"`
		}{n, plan.Rows - n})
		for id := range plan.IDs() {
			if _, read := sums[id]; !read {
				sums[id] = rowSum{unread: true}
			}
		}
		return err
	})
}

// header is what the file of a says that it holds.
func (r *run) header(a attempt) *arcfile.Archive {
	return &arcfile.Archive{ID: a.archive, RangeStart: &r.start, RangeEnd: &r.end, Part: a.part, Generation: a.generation}
}

// contentOf is the digest of everything a file says of a row. The columns are
// taken in one spelling: the database and the file write the same JSON with
// other spaces and escapes.
func contentOf(r *arcfile.Row) (sum [sha256.Size]byte, err error) {
	columns := jsontext.Value(bytes.Clone(r.Columns))
	if err := columns.Format(jsontext.AllowDuplicateNames(true)); err != nil {
		return sum, fmt.Errorf("columns: %w", err)
	}
	of, err := json.Marshal(struct {
		Tenants []string
		Log     *arcfile.Log
	}{r.ScopeTenants, r.Log})
	if err != nil {
		return sum, err
	}
	h := sha256.New()
	for _, part := range [][]byte{columns, of, r.Request, r.Response, r.Inputs} {
		// The length, and NULL apart from empty: no two rows run together.
		n := int64(len(part))
		if part == nil {
			n = -1
		}
		h.Write(binary.LittleEndian.AppendUint64(nil, uint64(n))) //nolint:gosec // G115: a tag, not a number
		h.Write(part)
	}
	return [sha256.Size]byte(h.Sum(nil)), nil
}

// callersSQL finds who made the calls of the range: the archive's rows carry a
// call id, and the call's row in the LLM log has the same in its metadata, with
// the API key or the consumer. metadata has no index, so the log is read by its
// time, [$3, $4) here.
const callersSQL = `WITH calls AS (SELECT DISTINCT t.call_id AS id FROM context_call_archive t WHERE ` + inRange + ` AND t.call_id IS NOT NULL)
SELECT c.id, coalesce(l.api_key_id::text, ''), coalesce(l.consumer_id::text, '')
  FROM context_llm_log l JOIN calls c ON c.id = CASE WHEN pg_input_is_valid(l.metadata->>'call_id', 'uuid') THEN (l.metadata->>'call_id')::uuid END
 WHERE l.created_at >= $3 AND l.created_at < $4`

// callers are the callers of the range by call id. A log row is written after
// its call began, so none is older than the range; how much younger one is
// depends on how long the call took. So the log is read forward from the start
// of the day, first for a day beyond its end and then in steps of double the
// length, until every call has its row or the log ends.
func (r *run) callers(ctx context.Context) (map[uuid.UUID]*arcfile.Log, error) {
	out := map[uuid.UUID]*arcfile.Log{}
	err := pgxdb.Read(ctx, r.Pool, pgxdb.At("callers"), func(tx pgx.Tx) error {
		var calls int
		var now time.Time
		if err := tx.QueryRow(ctx, `SELECT count(DISTINCT t.call_id), now() FROM context_call_archive t WHERE `+inRange, r.start, r.end).Scan(&calls, &now); err != nil {
			return err
		}
		step := r.end.Sub(r.start)
		for from, to := r.start, r.end.Add(step); len(out) < calls && !from.After(now); from, to = to, to.Add(step) {
			step *= 2
			found, err := tx.Query(ctx, callersSQL, r.start, r.end, from, to)
			if err != nil {
				return err
			}
			var id uuid.UUID
			var log arcfile.Log
			if _, err := pgx.ForEachRow(found, []any{&id, &log.APIKeyID, &log.ConsumerID}, func() error {
				// A call can have more than one row; one that names nobody does
				// not take away the name another gives.
				if have := out[id]; have == nil || *have == (arcfile.Log{}) {
					l := log
					out[id] = &l
				}
				return nil
			}); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("call archive: %w", err)
	}
	return out, nil
}

// verify is step 4: it reads the file of a back from the disk and holds it
// against what write gave it. Reading alone shows that the file is whole in
// itself; that it holds the day, every row of it with its content, follows from
// sums.
func (r *run) verify(ctx context.Context, a attempt, sums map[uuid.UUID]rowSum) (*arcfile.Index, error) {
	f, err := r.place.Open(a.file())
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	idx, err := arcfile.Read(f, arcfile.ReaderOptions{Memory: r.Memory}, func(row *arcfile.Row) error {
		if err := ctx.Err(); err != nil {
			return err // told to stop: there is a file to remove yet
		}
		id, err := uuid.Parse(row.ID())
		if err != nil {
			return err
		}
		want := sums[id]
		if want == (rowSum{}) || want.unread {
			return fmt.Errorf("row %s was not read from the table", id)
		}
		got, err := contentOf(row)
		if err != nil {
			return fmt.Errorf("row %s: %w", id, err)
		}
		if got != want.content {
			return fmt.Errorf("row %s has another content than in the table", id)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	// The reader refuses an id that comes twice.
	if n := read(sums); idx.Rows != int64(n) {
		return nil, fmt.Errorf("%d rows, %d were read from the table", idx.Rows, n)
	}
	return idx, checkDay(idx, r.header(a))
}

// checkDay holds what a file says about itself against the archive it is to be.
// A file with filters is an export of a selection: it can be whole and still
// lack rows of its range.
func checkDay(idx *arcfile.Index, want *arcfile.Archive) error {
	got := idx.Archive
	switch {
	case idx.Filters != nil:
		return fmt.Errorf("it is an export with filters (%.200s), not the archive of a day", idx.Filters)
	case got == nil || got.RangeStart == nil || got.RangeEnd == nil:
		return errors.New("it does not say which range it holds")
	case got.ID != want.ID || got.Part != want.Part || got.Generation != want.Generation || !got.RangeStart.Equal(*want.RangeStart) || !got.RangeEnd.Equal(*want.RangeEnd):
		return fmt.Errorf("it is generation %d of part %d of the archive %s (%s to %s), not generation %d of part %d of %s", got.Generation, got.Part, got.ID,
			got.RangeStart.Format(time.RFC3339), got.RangeEnd.Format(time.RFC3339), want.Generation, want.Part, want.ID)
	}
	return nil
}
