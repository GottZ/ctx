package cold

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/callarchive/arcfile"
	"github.com/GottZ/ctx/internal/callarchive/record"
	"github.com/GottZ/ctx/internal/pgxdb"
)

// attempt is one try to write a generation of an archive. Its id is in the
// catalog row while it lasts and in every name it gives a file, so no two
// attempts ever have a name in common, and what one left behind is found from
// its catalog row alone.
type attempt struct {
	archive, id string
	start       time.Time // of the range, a UTC day
	part        int
	generation  int
}

// The names of an attempt's files: while they are written, and for good.
func (a attempt) tmp() string      { return a.archive + "." + a.id + arcfile.Suffix + ".tmp" }
func (a attempt) tmpIndex() string { return a.archive + "." + a.id + arcfile.IndexSuffix + ".tmp" }
func (a attempt) file() string     { return a.base() + arcfile.Suffix }
func (a attempt) index() string    { return a.base() + arcfile.IndexSuffix }

func (a attempt) base() string {
	return fmt.Sprintf("%s.p%d.g%d.%s", a.start.UTC().Format(time.DateOnly), a.part, a.generation, a.id)
}

func (a attempt) names() []string {
	return []string{a.tmp(), a.tmpIndex(), a.file(), a.index()}
}

// discard takes back what a left: its files, then its catalog row. If the
// catalog has published them it touches nothing and says so: a COMMIT whose
// answer was lost may have gone through. The row is locked first, so a
// publishing transaction of a that is still under way ends before this one
// looks, or finds nothing to publish after it.
func discard(ctx context.Context, pool *pgxpool.Pool, d disk, a attempt) (published bool, err error) {
	err = pgxdb.Write(ctx, pool, pgxdb.At("call archive: discard an attempt"), func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT 1 FROM context_call_archive_cold WHERE id = $1::uuid FOR UPDATE`, a.archive); err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM context_call_archive_copies WHERE archive_id = $1::uuid AND file_name = $2)`, a.archive, a.file()).
			Scan(&published); err != nil || published {
			return err
		}
		for _, name := range a.names() {
			if err := d.Remove(name); err != nil {
				return err
			}
		}
		if err := d.Sync(); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `DELETE FROM context_call_archive_cold WHERE id = $1::uuid AND attempt = $2::uuid AND state = 'packing'`, a.archive, a.id)
		return err
	})
	if err != nil {
		err = fmt.Errorf("call archive: discard attempt %s: %w", a.id, err)
	}
	return published, err
}

// stoppedAttempts: the catalog has attempts whose run has not ended them, or a
// file that a later generation has replaced and that is still to go.
func stoppedAttempts(ctx context.Context, pool *pgxpool.Pool) (some bool, err error) {
	if err := pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM context_call_archive_cold WHERE attempt IS NOT NULL)
	  OR EXISTS (SELECT 1 FROM context_call_archive_copies p JOIN context_call_archive_stores s ON s.id = p.store_id WHERE p.state = 'replaced' AND s.retired_at IS NULL)`).Scan(&some); err != nil {
		return false, fmt.Errorf("call archive: stopped attempts: %w", err)
	}
	return some, nil
}

// Tidy removes what stopped attempts left in o.Dir, and the files that a rewrite
// has replaced and did not get to remove, as the next run would: for the time
// until there is one. It applies no order. A run in progress, here or on another instance,
// has done it, and an attempt that it has open is its own: Tidy leaves it.
func Tidy(ctx context.Context, o Options) error {
	left, err := stoppedAttempts(ctx, o.Pool)
	if err != nil || !left {
		return err
	}
	ctx, unlock, err := lockRun(ctx, o.Pool)
	if errors.Is(err, record.ErrBusy) {
		return nil
	}
	if err != nil {
		return err
	}
	defer unlock()
	r := &run{Options: o}
	defer r.close()
	if err := r.open(ctx); err != nil {
		return err
	}
	return r.leftover
}

// clearStopped discards every attempt that a run left open. The run lock is
// held, so none of them has a run any more, or one that has lost the lock and
// cannot publish once its row is gone.
//
// Its files are in the place that was in use when it began, the last one that
// had been entered by then: places follow one another. If that is not p any
// more, they cannot be removed from here: a warning names them, and the attempt
// stays in the catalog, where deletions and the report find it. Only a run that
// packs the same day, which begins at day, takes its place there.
//
// An attempt whose finished file can be the only copy of its day (onlyCopy) stays as
// it is, with a warning, until somebody has looked at it.
func clearStopped(ctx context.Context, pool *pgxpool.Pool, p *place, day time.Time) error {
	rows, err := pool.Query(ctx, `SELECT c.id::text, c.attempt::text, c.range_start, c.part, c.generation + 1,
	    coalesce((SELECT CASE WHEN s.id <> $1::uuid THEN s.place END FROM context_call_archive_stores s WHERE s.created_at <= c.created_at ORDER BY s.created_at DESC LIMIT 1), '')
	   FROM context_call_archive_cold c WHERE c.state = 'packing' AND c.attempt IS NOT NULL ORDER BY c.range_start, c.part`, p.id)
	if err != nil {
		return fmt.Errorf("call archive: stopped attempts: %w", err)
	}
	type left struct {
		attempt
		elsewhere string // the place its files are in, when that is another one
	}
	stopped, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (l left, err error) {
		err = row.Scan(&l.archive, &l.id, &l.start, &l.part, &l.generation, &l.elsewhere)
		return l, err
	})
	if err != nil {
		return fmt.Errorf("call archive: stopped attempts: %w", err)
	}
	for _, a := range stopped {
		if a.elsewhere != "" {
			slog.Warn("call archive: a packing attempt stopped in a place that is retired; remove these files there, if they exist, and then its row in context_call_archive_cold", "place", a.elsewhere, "files", a.names(), "id", a.archive)
			if !a.start.Equal(day) {
				continue
			}
		}
		only, e := onlyCopy(ctx, pool, p, a.attempt, a.elsewhere != "")
		if e != nil {
			err = errors.Join(err, e)
			continue
		}
		if only {
			slog.Warn("call archive: the file of a stopped packing attempt stays: the table has no row of its day, so it can be the only copy. Was the database restored from a dump? If the rows were deleted, remove the files by hand",
				"day", a.start.UTC().Format(time.DateOnly), "file", a.file(), "files", a.names(), "id", a.archive)
			continue
		}
		published, e := discard(ctx, pool, p, a.attempt)
		err = errors.Join(err, e)
		if e == nil {
			slog.Info("call archive: a stopped packing attempt was cleared", "day", a.start.UTC().Format(time.DateOnly), "attempt", a.id, "published", published)
		}
	}
	return err
}

// onlyCopy says whether a has a finished file, here or elsewhere, and the table no
// row of its day. The catalog has a as stopped, and need not be right: a database
// that was restored from a dump, taken while a packed the day, has a as open and
// not that it published the file, nor that the day left the table since; and
// backup.sh leaves the rows of the archive out of the dump. That every row was
// deleted looks the same, so whoever sees it decides, not this run.
func onlyCopy(ctx context.Context, pool *pgxpool.Pool, d disk, a attempt, elsewhere bool) (bool, error) {
	if !elsewhere {
		if _, err := d.Stat(a.file()); errors.Is(err, fs.ErrNotExist) {
			return false, nil
		} else if err != nil {
			return false, fmt.Errorf("call archive: the file of attempt %s: %w", a.id, err)
		}
	}
	var some bool
	if err := pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM context_call_archive t WHERE `+inRange+`)`, a.start, a.start.AddDate(0, 0, 1)).Scan(&some); err != nil {
		return false, fmt.Errorf("call archive: the rows of attempt %s: %w", a.id, err)
	}
	return !some, nil
}
