package cold

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"maps"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/callarchive"
	"github.com/GottZ/ctx/internal/callarchive/arcfile"
	"github.com/GottZ/ctx/internal/callarchive/record"
	"github.com/GottZ/ctx/internal/pgxdb"
	"github.com/GottZ/ctx/internal/store"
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
//
// An entry without an attempt takes the place of the row, as of rows that came late:
// the day is owed a file as before the attempt (owe), and the janitor leaves it in the
// table until it is packed (record, fileOwed). A stopped attempt can also be one of a
// restored dump, whose day was in a file for good, and the file that goes here the last
// trace of that. Without the entry the day would be one that nobody wanted packed, and
// the first run that finds it due would drop the only copy that is left. Only a run that
// takes back its own attempt (own) leaves none when the table has no chunk of the day any
// more: it had one when the run began, so the day was given up beside it
// (store.GiveUpSQL), or every row of it was deleted.
func discard(ctx context.Context, pool *pgxpool.Pool, d disk, a attempt, own bool) (published bool, err error) {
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
		_, err := tx.Exec(ctx, `WITH gone AS (DELETE FROM context_call_archive_cold WHERE id = $1::uuid AND attempt = $2::uuid AND state = 'packing' RETURNING range_start, range_end, part)
		  INSERT INTO context_call_archive_cold (id, range_start, range_end, part, state) SELECT $3::uuid, range_start, range_end, part, 'packing' FROM gone
		  WHERE NOT $4 OR EXISTS (SELECT 1 FROM timescaledb_information.chunks k WHERE k.hypertable_schema = current_schema() AND k.hypertable_name = 'context_call_archive' AND k.range_start = gone.range_start)`, a.archive, a.id, newID(), own)
		return err
	})
	if err != nil {
		err = fmt.Errorf("call archive: discard attempt %s: %w", a.id, err)
	}
	return published, err
}

// toTidy: stoppedAttempts, or the catalog knows no place for files yet, and the directory
// is to be entered as one. For the first run of a server (Options.first) also: the one that
// it knows never had a file, and may have to give way.
func toTidy(ctx context.Context, pool *pgxpool.Pool, first bool) (some bool, err error) {
	if some, err = stoppedAttempts(ctx, pool); err != nil || some {
		return some, err
	}
	if err := pool.QueryRow(ctx, `SELECT coalesce(bool_and($1 AND `+store.UnusedStore("s")+`), true) FROM context_call_archive_stores s WHERE s.retired_at IS NULL AND NOT `+store.IntendedStore("s"), first).Scan(&some); err != nil {
		return false, fmt.Errorf("call archive: the places of the files: %w", err)
	}
	return some, nil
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
// until there is one. A directory that is no place of the catalog yet becomes one, by
// being opened (openPlace). It applies no order. A run in progress, here or on another instance,
// has done it, and an attempt that it has open is its own: Tidy leaves it.
//
// It returns the finished files that stay, by their attempts; nil when it did not come
// to look at every one. An error about something else comes beside them.
func Tidy(ctx context.Context, o Options) (map[string]callarchive.KeptFile, error) {
	left, err := toTidy(ctx, o.Pool, o.first)
	if err != nil {
		return nil, err
	}
	kept := map[string]callarchive.KeptFile{}
	if !left {
		return kept, nil
	}
	ctx, unlock, err := lockRun(ctx, o.Pool)
	if errors.Is(err, record.ErrBusy) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer unlock()
	r := &run{Options: o}
	defer r.close()
	err = r.open(ctx)
	if r.kept == nil {
		return nil, err
	}
	if o.opened != nil {
		*o.opened = true
	}
	for _, k := range r.kept {
		kept[k.id] = k.KeptFile
	}
	return kept, errors.Join(err, r.leftover)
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
// An attempt whose finished file has rows that nothing else has (onlyHere), or cannot
// be asked, stays as it is, with a warning, until they are in the table again or
// somebody has removed it. It holds up no other day.
func (r *run) clearStopped(ctx context.Context, p *place) error {
	rows, err := r.Pool.Query(ctx, `SELECT c.id::text, c.attempt::text, c.range_start, c.part, c.generation + 1, c.packed_at,
	    coalesce((SELECT CASE WHEN s.id <> $1::uuid THEN s.place END FROM context_call_archive_stores s WHERE s.created_at <= c.created_at AND NOT `+store.IntendedStore("s")+` ORDER BY s.created_at DESC LIMIT 1), '')
	   FROM context_call_archive_cold c WHERE c.state = 'packing' AND c.attempt IS NOT NULL ORDER BY c.range_start, c.part`, p.id)
	if err != nil {
		return fmt.Errorf("call archive: stopped attempts: %w", err)
	}
	type left struct {
		attempt
		read      *time.Time // when every row of its file was; nil: it did not come to that
		elsewhere string     // the place its files are in, when that is another one
	}
	stopped, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (l left, err error) {
		err = row.Scan(&l.archive, &l.id, &l.start, &l.part, &l.generation, &l.read, &l.elsewhere)
		return l, err
	})
	if err != nil {
		return fmt.Errorf("call archive: stopped attempts: %w", err)
	}
	r.kept = []keptFile{}
	for _, a := range stopped {
		if stays, e := r.stays(ctx, p, a.attempt, a.read); e != nil {
			r.kept = nil
			return errors.Join(err, e)
		} else if stays {
			continue
		}
		if a.elsewhere != "" {
			slog.Warn("call archive: a packing attempt stopped in a place that is retired; these files there, if they exist, can be the only copy of rows of that day: when the table has them, pack the day again, which takes the attempt out of the catalog, and then remove the files", "place", a.elsewhere, "files", a.names(), "id", a.archive)
			// Nothing removes a file there; one that was brought here since has been
			// asked for. A day without a row is not packed, so nothing takes the
			// attempt's place either.
			var some bool
			if a.start.Equal(r.start) {
				if e := r.Pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM context_call_archive t WHERE `+inRange+`)`, r.start, r.end).Scan(&some); e != nil {
					r.kept = nil
					return errors.Join(err, fmt.Errorf("call archive: the rows of attempt %s: %w", a.id, e))
				}
			}
			if !some {
				r.keep(a.attempt, callarchive.KeptFile{Retired: a.elsewhere, Reason: "it is in " + a.elsewhere + ", a place that is retired: whether it exists cannot be seen from here"})
				continue
			}
		}
		published, e := discard(ctx, r.Pool, p, a.attempt, false)
		err = errors.Join(err, e)
		if e == nil {
			r.cleared(ctx, a.attempt, published)
		}
	}
	return err
}

// cleared says that the stopped attempt a is cleared, and what follows from it: nothing
// packs the day again by itself. A run that is to pack that very day does so next, and
// a day without a row is owed nothing.
func (r *run) cleared(ctx context.Context, a attempt, published bool) {
	start := a.start.UTC() // the day has 24 hours, that of the server's zone not always
	next := start.AddDate(0, 0, 1)
	about := []any{"day", start.Format(time.DateOnly), "attempt", a.id, "published", published}
	if owed, err := store.OwedArchiveDays(ctx, r.Pool, &start, &next); published || a.start.Equal(r.start) || err == nil && len(owed) == 0 {
		slog.Info("call archive: a stopped packing attempt was cleared", about...)
		return
	}
	slog.Warn("call archive: a stopped packing attempt was cleared, and its day has no file: it stays in the table, whatever its age and archive.max_bytes, until it is packed again", append(about, "pack_it_again", store.PackCommand(a.start))...)
}

// stays says whether the finished file of the stopped attempt a, whose rows were read
// by the time read, has to stay, and warns of it. The catalog has a as stopped, and
// need not be right: a database that was restored from a dump, taken while a packed
// the day, has a as open and not that it published the file, nor that the day left
// the table since. So the file is asked, and one that cannot be read whole may hold
// anything. An error is the end of ctx.
func (r *run) stays(ctx context.Context, p *place, a attempt, read *time.Time) (bool, error) {
	if _, err := p.Stat(a.file()); errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	of := &run{Options: r.Options, place: p, start: a.start.UTC(), end: a.start.UTC().AddDate(0, 0, 1)}
	only, all, err := of.onlyHere(ctx, a, read)
	if ctx.Err() != nil {
		return true, fmt.Errorf("call archive: the file of attempt %s: %w", a.id, ctx.Err())
	}
	about := []any{"day", of.start.Format(time.DateOnly), "file", a.file(), "files", a.names(), "id", a.archive}
	k := callarchive.KeptFile{Rows: &all, RowsOnlyHere: &only}
	switch {
	case err != nil:
		k = callarchive.KeptFile{Reason: fmt.Sprintf("what it holds cannot be told, so it can be the only copy of its day: %v", err)}
		slog.Warn("call archive: the finished file of a stopped packing attempt stays: what it holds cannot be told, so it can be the only copy of its day", append(about, "error", err)...)
	case only > 0:
		k.Reason = fmt.Sprintf("%d of its %d rows are nowhere else: the table does not have them as they are in the file, and no erasure order takes them that deleted since the file was read", only, all)
		slog.Warn("call archive: the finished file of a stopped packing attempt stays: it has rows that the table does not have as they are in the file and that no later erasure order names, so it can be the only copy of them. Was the database restored from a dump? If not, they were deleted while the day was packed, or without an order: remove the files by hand",
			append(about, "rows_only_here", only, "rows", all)...)
	default:
		return false, nil
	}
	r.keep(a, k)
	return true, nil
}

// keptFile is the file of a stopped attempt that stays.
type keptFile struct {
	attempt
	callarchive.KeptFile
}

func (r *run) keep(a attempt, k callarchive.KeptFile) {
	k.File, k.CheckedAt = a.file(), time.Now().UTC()
	r.kept = append(r.kept, keptFile{a, k})
}

// onlyHere counts the rows of the finished file of a that nothing else has: the table
// does not have them with the same content, as Drop asks it (rowsOf, compare), and
// none of the orders that deleted since the file was read takes them (Taking,
// store.ArchiveOrdersSince). No order names the file itself: the catalog never had it as
// published, or has forgotten it.
func (r *run) onlyHere(ctx context.Context, a attempt, read *time.Time) (only, all int, err error) {
	if r.Memory < 0 {
		return 0, 0, errors.New("the container leaves less memory beside the server (its limit less GOMEMLIMIT) than reading a file takes")
	}
	inTable, err := r.idsInTable(ctx)
	if err != nil {
		return 0, 0, err
	}
	idx, inFile, lost, err := r.rowsOf(ctx, a.file(), inTable)
	if err != nil {
		return 0, 0, err
	}
	if err := checkDay(idx, r.header(a)); err != nil {
		return 0, 0, err
	}
	same, err := r.compare(ctx, inFile, func(uuid.UUID, map[string]bool) error { return nil })
	if err != nil {
		return 0, 0, err
	}
	only = len(inFile) - same
	if len(lost) == 0 || read == nil {
		return only, len(inFile), nil
	}
	blocks := map[uuid.UUID]bool{}
	for id, row := range lost {
		if inFile[id].inTable {
			delete(lost, id) // it was put back meanwhile
			continue
		}
		for _, b := range row.Blocks {
			blocks[b] = true
		}
	}
	orders, err := store.ArchiveOrdersSince(ctx, r.Pool, a.archive, *read, slices.Collect(maps.Keys(blocks)))
	if err != nil {
		return 0, 0, err
	}
	n, _ := unnamed(orders, lost)
	return only - (len(lost) - n), len(inFile), nil
}
