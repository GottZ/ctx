package record

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/instances"
	"github.com/GottZ/ctx/internal/pgxdb"
	"github.com/GottZ/ctx/internal/store"
)

// Dropping days of the archive (janitor.go), one chunk in a transaction.

// EraseLockSQL takes the call archive's erase lock, exclusively: a transaction
// that publishes a file or takes a day out of the table holds it against every
// deletion and report, which hold it shared (internal/store,
// call_archive_erasure.go).
const EraseLockSQL = `SELECT pg_advisory_xact_lock(hashtext('ctx:archive-erase'), 0)`

// ErrBusy: a day stays in the table for now, because something holds the
// archive, or another run is at work.
var ErrBusy = errors.New("call archive: something holds the archive")

// ErrSilent: a day stays in the table for now, because the process that would check its
// file does not come back from their directory (cold, life.go).
var ErrSilent = errors.New("call archive: the directory of the archive's files does not answer")

// Locks takes the locks of one transaction, which wait no longer than LockWait
// together. Each alone would be too much: while the second lock is waited for,
// whoever asks for the first one waits as well.
type Locks struct {
	tx    pgx.Tx
	until time.Time
}

// NewLocks starts the wait.
func NewLocks(tx pgx.Tx) *Locks { return &Locks{tx: tx, until: time.Now().Add(LockWait)} }

// Limit gives the next statements of the transaction, for each of their locks,
// what is left of the wait; at the end a lock that is free is still had.
func (l *Locks) Limit(ctx context.Context) error {
	_, err := l.tx.Exec(ctx, fmt.Sprintf(`SET LOCAL lock_timeout = %d`, max(time.Until(l.until).Milliseconds(), 1)))
	return err
}

// Take runs a statement that takes a lock.
func (l *Locks) Take(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	if err := l.Limit(ctx); err != nil {
		return pgconn.CommandTag{}, err
	}
	return l.tx.Exec(ctx, sql, args...)
}

// Waited: err says that a lock was not had in time, or not without a deadlock.
func Waited(err error) bool {
	var pg *pgconn.PgError
	return errors.As(err, &pg) && pg.Code == lockNotAvailable || pgxdb.SerializationConflict(err)
}

// archiveDay is one chunk of the archive, and what its files say about it.
type archiveDay struct {
	start, end time.Time
	chunk      string // the table of the day, quoted
	file       string // "", filePacked, fileLate, fileOwed or fileNone
}

// bare: no file has the day, and it goes as it is.
func (d archiveDay) bare() bool { return d.file == "" }

// is: o is the day.
func (d archiveDay) is(o store.OwedArchiveDay) bool { return o.Day.Equal(d.start) }

const (
	// filePacked: a file holds the day, and so does the table.
	filePacked = "packed"
	// fileLate: a file holds the day, or orders took every row of it, and what the
	// table has came after it.
	fileLate = "late"
	// fileOwed: somebody wanted the day packed, and no file that the catalog knows has it:
	// the packing is at work, was stopped, has failed or was not begun. The table is what is left of it, or nearly: a file
	// that a stopped run has finished can be there, with rows that the table has not,
	// and without some that it has. A day can come here from a file as well, by way of
	// a dump that was taken while it was packed (cold, onlyHere).
	fileOwed = "owed"
	// fileNone: no file has the day and nobody has asked for one, in an archive that has a
	// directory for its files (directory). Without a directory such a day is "".
	fileNone = "none"

	// filesOfSQL is what the catalog has of the range [$1, $2). An expired file was
	// given up by somebody (givenUpSQL), and its day is "". An empty one has no file either,
	// but the rows that came after it are in none, as before its last row went.
	filesOfSQL = `SELECT CASE WHEN bool_or(f.state = 'packed') THEN 'packed' WHEN bool_or(f.state <> 'packing') THEN 'late' ELSE 'owed' END
  FROM context_call_archive_cold f WHERE f.range_start < %[2]s AND f.range_end > %[1]s AND ` + store.EntryOfDay + ` HAVING count(*) > 0`
	// givenUpSQL: every part of the range [$1, $2) was given up. A chunk can be longer than a
	// day, and goes as a whole: one day of it that nobody gave up keeps it.
	givenUpSQL = `coalesce((SELECT range_agg(tstzrange(g.range_start, g.range_end)) @> tstzrange(%[1]s, %[2]s)
  FROM context_call_archive_cold g WHERE g.range_start < %[2]s AND g.range_end > %[1]s AND g.state = 'expired'), false)`
	daysSQL = `SELECT c.range_start, c.range_end, format('%%I.%%I', c.chunk_schema, c.chunk_name), coalesce(%s, '') FROM timescaledb_information.chunks c
 WHERE c.hypertable_schema = current_schema() AND c.hypertable_name = 'context_call_archive' ORDER BY c.range_end`
)

// archiveDays lists the archive's chunks, oldest first.
func (r *Recorder) archiveDays(ctx context.Context, pool *pgxpool.Pool, catalog bool) ([]archiveDay, error) {
	none := ""
	if r.dir != "" {
		none = fileNone
	}
	file := `'` + none + `'`
	if catalog {
		file = fmt.Sprintf(`(`+filesOfSQL+`), CASE WHEN NOT `+givenUpSQL+` THEN '%[3]s' END`, "c.range_start", "c.range_end", none)
	}
	rows, err := pool.Query(ctx, fmt.Sprintf(daysSQL, file))
	if err != nil {
		return nil, fmt.Errorf("call archive: janitor: chunks: %w", err)
	}
	days, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (d archiveDay, err error) {
		err = row.Scan(&d.start, &d.end, &d.chunk, &d.file)
		return d, err
	})
	if err != nil {
		return nil, fmt.Errorf("call archive: janitor: chunks: %w", err)
	}
	return days, nil
}

// strataSQL finds the strata (pipeline, prompt version, outcome class) whose
// every row lies before $1, each with the days it has rows of: what the archive
// holds no example of any more once these days are dropped (ENTWURF §E6, the
// measure the durable sample of a later wave would hang on).
const strataSQL = `WITH doomed AS (
   SELECT DISTINCT pipeline, coalesce(prompt_version, '') AS v,
          CASE WHEN status IS NULL THEN coalesce(error_class, 'none')
               WHEN status BETWEEN 200 AND 299 THEN 'ok' ELSE 'http_' || status::text END AS outcome,
          date_bin('1 day', created_at, 'epoch'::timestamptz) AS day
     FROM context_call_archive WHERE created_at < $1)
 SELECT array_agg(d.day) FROM doomed d
  WHERE NOT EXISTS (
   SELECT 1 FROM context_call_archive a
    WHERE a.created_at >= $1 AND a.pipeline = d.pipeline AND coalesce(a.prompt_version, '') = d.v
      AND CASE WHEN a.status IS NULL THEN coalesce(a.error_class, 'none')
               WHEN a.status BETWEEN 200 AND 299 THEN 'ok' ELSE 'http_' || a.status::text END = d.outcome)
  GROUP BY d.pipeline, d.v, d.outcome`

// strata are the days of each stratum that ends before an edge. One statement
// reads the table for all days of a run.
type strata [][]time.Time

// strataOf are those that end with one of days, which are due, oldest first. They are read
// for a day that goes as it is (dropDay): days that stay can be many, at each run anew.
func strataOf(ctx context.Context, pool *pgxpool.Pool, days []archiveDay) (strata, error) {
	if !slices.ContainsFunc(days, archiveDay.bare) {
		return nil, nil
	}
	rows, err := pool.Query(ctx, strataSQL, days[len(days)-1].end)
	if err != nil {
		return nil, fmt.Errorf("call archive: janitor: strata: %w", err)
	}
	s, err := pgx.CollectRows(rows, pgx.RowTo[[]time.Time])
	if err != nil {
		return nil, fmt.Errorf("call archive: janitor: strata: %w", err)
	}
	return s, nil
}

// drop takes d out of s and returns how many strata had their last rows in it.
func (s strata) drop(d archiveDay) (lost int64) {
	for i, days := range s {
		s[i] = slices.DeleteFunc(days, func(t time.Time) bool { return !t.Before(d.start) && t.Before(d.end) })
		if len(days) > 0 && len(s[i]) == 0 {
			lost++
		}
	}
	return lost
}

// dropAged drops the days that end at or before cutoff, oldest first, and enters
// those that have to stay in kept. Behind something that holds the archive it
// stops (held): the days after would wait for the same, and the next run is not
// far.
func (r *Recorder) dropAged(ctx context.Context, pool *pgxpool.Pool, catalog bool, cutoff time.Time, kept map[time.Time]string) (held bool, err error) {
	days, err := r.archiveDays(ctx, pool, catalog)
	if err != nil {
		return false, err
	}
	days = slices.DeleteFunc(days, func(d archiveDay) bool { return d.end.After(cutoff) })
	if len(days) == 0 {
		return false, nil
	}
	lost, err := strataOf(ctx, pool, days)
	if err != nil {
		return false, err
	}
	for _, d := range days {
		if _, held, err = r.dropDay(ctx, pool, catalog, d, lost, kept); err != nil || held {
			return held, err
		}
	}
	return false, nil
}

// dropDay takes one day out of the table, unless it has to stay (kept), or
// something holds the archive (held), or its file cannot be asked for (kept), or somebody else has taken it since the
// days were listed (none of the three: nothing is wrong and nothing is waited
// for).
//
// In an archive without a directory for its files a day nobody packed goes as it is: that
// is what a retention and a limit mean. With one it stays until a file has it (fileNone).
// A packed day goes when its file has been read and found whole and holds every
// row that goes (DropPacked), so nothing of it is lost. Rows that came after
// the file of their day was read are in no file, and somebody wanted that day
// kept: they stay until a release packs them. So does a day whose packing has not
// come to a file (fileOwed), until it has: nothing but a file that has been checked
// takes a day out of the table that somebody wanted in one.
func (r *Recorder) dropDay(ctx context.Context, pool *pgxpool.Pool, catalog bool, d archiveDay, lost strata, kept map[time.Time]string) (dropped, held bool, err error) {
	switch d.file {
	case fileLate, fileOwed, fileNone:
		// Nothing is left of them, for one after a deletion: then the chunk goes.
		if dropped, err = r.dropEmpty(ctx, pool, d); err == nil && !dropped {
			why := lateRows
			switch d.file {
			case fileNone:
				why = noFile(d, r.dir)
			case fileOwed:
				why = "a packing run has taken it up a moment ago" // since findOwed
				if i := slices.IndexFunc(r.owed, d.is); i >= 0 {
					why = r.owed[i].Reason
				}
			}
			r.keep(ctx, d, errors.New(why), kept)
			return false, false, nil
		}
	case filePacked:
		if k := r.kept[d.start]; time.Now().Before(k.until) {
			kept[d.start] = k.why
			return false, false, nil
		}
		err = errors.New("this instance has no archive.cold_dir to check its file in")
		if r.opts.DropPacked != nil {
			err = r.opts.DropPacked(ctx, d.start)
		}
		if dropped = err == nil; dropped {
			// What came after its file was put back, and stays.
			var late bool
			if err := pool.QueryRow(ctx, rowsOfSQL, d.start, d.end).Scan(&late); err != nil {
				return false, false, fmt.Errorf("call archive: janitor: late rows: %w", err)
			}
			if late {
				kept[d.start] = lateRows
			}
		}
	default:
		err = r.dropUnpacked(ctx, pool, catalog, d)
		var has directorySince
		if errors.As(err, &has) {
			d.file = fileNone
			r.keep(ctx, d, errors.New(noFile(d, string(has))), kept)
			return false, false, nil
		}
	}
	switch {
	case errors.Is(err, ErrSilent):
		// Nothing was found out about the day, so its next try is not put off, and a day
		// that needs no file is not held up.
		kept[d.start] = err.Error()
		slog.Log(ctx, slog.LevelDebug, "call archive: a day is due to be dropped, and its file cannot be asked for now", "day", d.start, "reason", err)
		return false, false, nil
	case errors.Is(err, ErrBusy):
		r.cnt.dropsSkipped.Add(1)
		r.jmu.Lock()
		r.jstats.skipped = time.Now()
		r.jmu.Unlock()
		slog.Warn("call archive: a day is due to be dropped and something holds the archive, the next run tries again", "day", d.start, "error", err)
		return false, true, nil
	case errors.Is(err, errGone):
		slog.Info("call archive: a day that was due to be dropped is gone already", "day", d.start)
		return false, false, nil
	case err != nil && d.file == filePacked && ctx.Err() == nil:
		r.keep(ctx, d, err, kept)
		return false, false, nil
	case err != nil:
		return false, false, fmt.Errorf("call archive: janitor: drop chunks: %w", err)
	}
	delete(r.kept, d.start)
	r.cnt.chunksDropped.Add(1)
	var n int64
	if d.bare() { // what a file holds is not lost
		n = lost.drop(d)
		r.cnt.strataLost.Add(n)
	}
	slog.Info("call archive: a day was dropped", "day", d.start, "in_a_file", !d.bare() && d.file != fileNone, "strata_lost", n)
	return true, false, nil
}

// lateRows is why a day stays whose file does not have what the table has of it.
const lateRows = "its rows came after the file of the day was read, and nothing packs them yet"

// noFile is why the day d stays that no file has, and what to do about it; has is what
// directory says.
func noFile(d archiveDay, has string) string {
	return fmt.Sprintf("no file has it, and an archive with a directory for its files lets no day go without one: %s. Pack the day at the ctxd with the directory (%s): once it is due it goes, when its file has been checked. Until then it counts against archive.max_bytes", has, store.PackCommand(d.start))
}

// directory says which directory there is for the archive's files, "" for none: that of
// this instance, one that the catalog knows and that nobody has retired, a place or one that
// a ctxd was started with and nothing could open yet, or that of another ctxd, which may not
// have come to enter it. A ctxd of an older release may have one and enters none before it
// packs, so while one runs that does not say, there is one.
func (r *Recorder) directory(ctx context.Context, q interface {
	pgxdb.Querier
	pgxdb.Rower
}, catalog bool) (string, error) {
	if r.opts.Directory != "" {
		return "this instance has " + r.opts.Directory + " (archive.cold_dir)", nil
	}
	if catalog {
		var place string
		var intended bool
		err := q.QueryRow(ctx, `SELECT s.place, `+store.IntendedStore("s")+` FROM context_call_archive_stores s WHERE s.retired_at IS NULL ORDER BY 2, s.created_at, s.id LIMIT 1`).Scan(&place, &intended)
		if err == nil && intended {
			return fmt.Sprintf("a ctxd was started with %s as archive.cold_dir, and nothing could open that directory yet, for which its log has the reason. A ctxd that is started with a directory it can open, that one or another, makes it the place for the files. If there is to be no such directory, unset CTX_ARCHIVE_COLD_DIR where it is set, restart that ctxd, and take the directory out of the catalog (%s)", place, store.RetireCommand(place)), nil
		}
		if err == nil {
			return fmt.Sprintf("the catalog knows %s, and this instance has no archive.cold_dir. If there is to be no such directory any more, take it out of the catalog (%s)", place, store.RetireCommand(place)), nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return "", fmt.Errorf("the places of the archive's files: %w", err)
		}
	}
	others, err := instances.ReadOthers(ctx, q)
	if err != nil {
		return "", err
	}
	if len(others.ArchiveDir) > 0 {
		return "this instance has no archive.cold_dir, and another one has: " + others.ArchiveDir[0], nil
	}
	if unsaid := slices.Concat(others.ArchiveDirUnsaid, others.Older); len(unsaid) > 0 {
		return fmt.Sprintf("this instance has no archive.cold_dir, and another one may have one without saying so: %s. Update it or stop it: if there is no such directory, the day goes then as it is", unsaid[0]), nil
	}
	return "", nil
}

// directorySince is what directory said behind the locks of a drop, of an archive that had
// none when its days were listed.
type directorySince string

func (d directorySince) Error() string { return string(d) }

// keptDay is a day the janitor had to leave.
type keptDay struct {
	file  string // of the archiveDay
	why   string
	until time.Time     // no further try before
	wait  time.Duration // what the last one was put off by
}

// keep enters a day that has to stay. To find that out again takes reading a whole
// file when it is packed, so each try puts the next one off for twice as long.
func (r *Recorder) keep(ctx context.Context, d archiveDay, why error, kept map[time.Time]string) {
	k, level := r.kept[d.start], slog.LevelWarn
	switch d.file {
	case filePacked:
		k.wait = max(2*k.wait, r.opts.JanitorEvery)
		k.until = time.Now().Add(k.wait)
	case k.file:
		level = slog.LevelDebug // nothing changes about it
	}
	k.file, k.why = d.file, why.Error()
	r.kept[d.start], kept[d.start] = k, k.why
	slog.Log(ctx, level, "call archive: a day is due to be dropped and stays in the table", "day", d.start, "reason", why)
}

// rowsOfSQL: the table has rows of the day [$1, $2).
const rowsOfSQL = `SELECT EXISTS (SELECT 1 FROM context_call_archive WHERE created_at >= $1 AND created_at < $2)`

// dropEmpty drops the chunk of a day whose rows are in a file or deleted, if it
// has none, and the catalog's entry for the rows that had come late, or for a day
// that was owed a file.
func (r *Recorder) dropEmpty(ctx context.Context, pool *pgxpool.Pool, d archiveDay) (dropped bool, err error) {
	var rows bool
	if err := pool.QueryRow(ctx, rowsOfSQL, d.start, d.end).Scan(&rows); err != nil || rows {
		return false, err
	}
	err = pgxdb.Write(ctx, pool, pgxdb.At("call archive: janitor: drop"), func(tx pgx.Tx) error {
		locks := NewLocks(tx)
		if _, err := locks.Take(ctx, EraseLockSQL); err != nil {
			return err
		}
		if _, err := locks.Take(ctx, `LOCK TABLE `+d.chunk+` IN ACCESS EXCLUSIVE MODE`); err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, rowsOfSQL, d.start, d.end).Scan(&rows); err != nil || rows {
			return err
		}
		if _, err := tx.Exec(ctx, `DELETE FROM context_call_archive_cold WHERE state = 'packing' AND attempt IS NULL AND range_start = $1 AND range_end = $2`, d.start, d.end); err != nil {
			return err
		}
		return dropChunk(ctx, tx, d)
	})
	return err == nil && !rows, asBusy(err)
}

// errGone: another instance, or a command, has dropped the day since the
// janitor listed it.
var errGone = errors.New("the day has no chunk any more")

// asBusy: a lock that was not had in time is an ErrBusy, a chunk that is not
// there any more to be locked an errGone.
func asBusy(err error) error {
	var pg *pgconn.PgError
	if errors.As(err, &pg) && pg.Code == "42P01" { // undefined_table
		return fmt.Errorf("%w: %w", errGone, err)
	}
	if Waited(err) {
		return fmt.Errorf("%w: %w", ErrBusy, err)
	}
	return err
}

// dropSQL drops the chunk [$1, $2).
const dropSQL = `SELECT count(*)::bigint FROM drop_chunks('context_call_archive', newer_than => $1::timestamptz, older_than => $2::timestamptz)`

// dropUnpacked drops a day no file has, in a transaction of its own. With a
// catalog of files it takes the erase lock first, as everything does that moves
// a day: no deletion or report runs beside it. The catalog is asked once more, since
// a packer may have begun with the day meanwhile, or published it, and that is the
// last thing before the drop: behind the lock of the day, which can be long in coming,
// and with the catalog closed to writers (SHARE), so an entry is either seen or comes
// when the day is gone, and its run finds no row. Who writes to the catalog has the
// erase lock by then or waits for no lock that is held here. The same goes for a directory
// that the archive has got since (directory), and for the table of its places.
func (r *Recorder) dropUnpacked(ctx context.Context, pool *pgxpool.Pool, catalog bool, d archiveDay) error {
	return asBusy(pgxdb.Write(ctx, pool, pgxdb.At("call archive: janitor: drop"), func(tx pgx.Tx) error {
		locks := NewLocks(tx)
		if !catalog {
			if err := locks.Limit(ctx); err != nil {
				return err
			}
			return dropChunk(ctx, tx, d)
		}
		for _, sql := range []string{EraseLockSQL, `LOCK TABLE ` + d.chunk + ` IN ACCESS EXCLUSIVE MODE`, `LOCK TABLE context_call_archive_cold IN SHARE MODE`, `LOCK TABLE context_call_archive_stores IN SHARE MODE`} {
			if _, err := locks.Take(ctx, sql); err != nil {
				return err
			}
		}
		var wanted, givenUp bool
		if err := tx.QueryRow(ctx, fmt.Sprintf(`SELECT EXISTS (`+filesOfSQL+`), `+givenUpSQL, "$1", "$2"), d.start, d.end).Scan(&wanted, &givenUp); err != nil {
			return err
		}
		if wanted {
			return fmt.Errorf("%w: a packing run has taken the day up a moment ago", ErrBusy)
		}
		if !givenUp {
			if has, err := r.directory(ctx, tx, catalog); err != nil {
				return err
			} else if has != "" {
				return directorySince(has)
			}
		}
		return dropChunk(ctx, tx, d)
	}))
}

// dropChunk drops the chunk of d.
func dropChunk(ctx context.Context, tx pgx.Tx, d archiveDay) error {
	var n int64
	if err := tx.QueryRow(ctx, dropSQL, d.start, d.end).Scan(&n); err != nil {
		return err
	}
	switch n {
	case 0:
		return errGone
	case 1:
		return nil
	}
	return fmt.Errorf("%d chunks between %s and %s, not one", n, d.start, d.end)
}
