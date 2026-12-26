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

	"github.com/GottZ/ctx/internal/pgxdb"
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
	file       string // "", filePacked or fileLate
}

const (
	// filePacked: a file holds the day, and so does the table.
	filePacked = "packed"
	// fileLate: a file holds the day, or orders took every row of it, and what the
	// table has came after it.
	fileLate = "late"

	// publishedOfSQL is what the files of the range [$1, $2) are. An expired one was
	// given up, and its day counts as one without. An empty one has no file either,
	// but the rows that came after it are in none, as before its last row went.
	publishedOfSQL = `SELECT CASE WHEN bool_or(f.state = 'packed') THEN 'packed' ELSE 'late' END
  FROM context_call_archive_cold f WHERE f.range_start < %[2]s AND f.range_end > %[1]s AND f.state IN ('packed', 'cold', 'empty') HAVING count(*) > 0`
	daysSQL = `SELECT c.range_start, c.range_end, format('%%I.%%I', c.chunk_schema, c.chunk_name), coalesce((%s), '') FROM timescaledb_information.chunks c
 WHERE c.hypertable_schema = current_schema() AND c.hypertable_name = 'context_call_archive' ORDER BY c.range_end`
)

// archiveDays lists the archive's chunks, oldest first. A day the packer works
// on has no file yet: it counts as one without.
func archiveDays(ctx context.Context, pool *pgxpool.Pool, catalog bool) ([]archiveDay, error) {
	file := `NULL::text`
	if catalog {
		file = fmt.Sprintf(publishedOfSQL, "c.range_start", "c.range_end")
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

func strataBefore(ctx context.Context, pool *pgxpool.Pool, edge time.Time) (strata, error) {
	rows, err := pool.Query(ctx, strataSQL, edge)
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
func (r *Recorder) dropAged(ctx context.Context, pool *pgxpool.Pool, catalog bool, cutoff time.Time, kept map[time.Time]bool) (held bool, err error) {
	days, err := archiveDays(ctx, pool, catalog)
	if err != nil {
		return false, err
	}
	days = slices.DeleteFunc(days, func(d archiveDay) bool { return d.end.After(cutoff) })
	if len(days) == 0 {
		return false, nil
	}
	lost, err := strataBefore(ctx, pool, days[len(days)-1].end)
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
// something holds the archive (held), or somebody else has taken it since the
// days were listed (none of the three: nothing is wrong and nothing is waited
// for).
//
// A day no file has goes as it is: that is what a retention and a limit mean.
// A packed day goes when its file has been read and found whole and holds every
// row that goes (DropPacked), so nothing of it is lost. Rows that came after
// the file of their day was read are in no file, and somebody wanted that day
// kept: they stay until a release packs them.
func (r *Recorder) dropDay(ctx context.Context, pool *pgxpool.Pool, catalog bool, d archiveDay, lost strata, kept map[time.Time]bool) (dropped, held bool, err error) {
	switch d.file {
	case fileLate:
		// Nothing is left of them, for one after a deletion: then the chunk goes.
		if dropped, err = r.dropEmpty(ctx, pool, d); err == nil && !dropped {
			r.keep(ctx, d, errors.New("its rows came after the file of the day was read, and nothing packs them yet"), kept)
			return false, false, nil
		}
	case filePacked:
		if k := r.kept[d.start]; time.Now().Before(k.until) {
			kept[d.start] = true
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
				kept[d.start] = true
			}
		}
	default:
		err = r.dropUnpacked(ctx, pool, catalog, d)
	}
	switch {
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
	if d.file == "" { // what a file holds is not lost
		n = lost.drop(d)
		r.cnt.strataLost.Add(n)
	}
	slog.Info("call archive: a day was dropped", "day", d.start, "in_a_file", d.file != "", "strata_lost", n)
	return true, false, nil
}

// keptDay is a day the janitor had to leave.
type keptDay struct {
	until time.Time     // no further try before
	wait  time.Duration // what the last one was put off by
}

// keep enters a day that has to stay. To find that out again can take reading
// a whole file, so each try puts the next one off for twice as long.
func (r *Recorder) keep(ctx context.Context, d archiveDay, why error, kept map[time.Time]bool) {
	kept[d.start] = true
	k, again := r.kept[d.start]
	k.wait = max(2*k.wait, r.opts.JanitorEvery)
	k.until = time.Now().Add(k.wait)
	r.kept[d.start] = k
	level := slog.LevelWarn
	if again && d.file == fileLate {
		level = slog.LevelDebug // nothing changes about it
	}
	slog.Log(ctx, level, "call archive: a day is due to be dropped and stays in the table", "day", d.start, "reason", why)
}

// rowsOfSQL: the table has rows of the day [$1, $2).
const rowsOfSQL = `SELECT EXISTS (SELECT 1 FROM context_call_archive WHERE created_at >= $1 AND created_at < $2)`

// dropEmpty drops the chunk of a day whose rows are in a file or deleted, if it
// has none, and the catalog's entry for the rows that had come late.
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
// a day: no deletion or report runs beside it, and the catalog is asked once
// more, since the packer may have published the day meanwhile.
func (r *Recorder) dropUnpacked(ctx context.Context, pool *pgxpool.Pool, catalog bool, d archiveDay) error {
	return asBusy(pgxdb.Write(ctx, pool, pgxdb.At("call archive: janitor: drop"), func(tx pgx.Tx) error {
		locks := NewLocks(tx)
		if catalog {
			if _, err := locks.Take(ctx, EraseLockSQL); err != nil {
				return err
			}
			var published bool
			if err := tx.QueryRow(ctx, `SELECT EXISTS (`+fmt.Sprintf(publishedOfSQL, "$1", "$2")+`)`, d.start, d.end).Scan(&published); err != nil {
				return err
			}
			if published {
				return fmt.Errorf("%w: the day was packed a moment ago", ErrBusy)
			}
		}
		if err := locks.Limit(ctx); err != nil {
			return err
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
