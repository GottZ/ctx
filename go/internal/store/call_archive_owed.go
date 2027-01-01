package store

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/GottZ/ctx/internal/callarchive"
	"github.com/GottZ/ctx/internal/pgxdb"
)

// ArchiveRunLock are the keys of the advisory lock that a run over the call archive's
// files holds in its session (internal/callarchive/cold).
const ArchiveRunLock = `hashtext('ctx:archive-cold-run'), 0`

// OwedArchiveDay is a UTC day of the call archive that was to be packed and whose packing
// has not come to a file that the catalog knows. The janitor leaves it in the table until it
// has (record, fileOwed), whatever its age and the size of the archive, and nothing
// packs it by itself. So it is named from the moment the catalog has it so, long before
// it is due: by then it takes the room of new rows.
type OwedArchiveDay struct {
	Day time.Time `json:"day"`
	// Since is when the packing began, or, once what it left is cleared, when that was.
	Since time.Time `json:"since"`
	// Attempt is that of a packing that nobody has cleared; its files are named after it.
	Attempt *string `json:"attempt,omitempty"`
	// Working: Attempt is there and a run over the archive's files is at work, which can be
	// that packing. Between two attempts of its own a run leaves the day for some
	// milliseconds as a stopped one does.
	Working bool `json:"-"`
	inTable bool // the table has rows of it
	// Reason is why the day stays, and what to do about it (Explain).
	Reason string `json:"reason" db:"-"`
}

// owedDaysSQL reads the days from the catalog. A lock is looked for after the catalog
// was: an attempt that is there, with nobody at work any more, was stopped, or has
// ended a moment ago.
const owedDaysSQL = `SELECT c.range_start, c.created_at, c.attempt::text, c.attempt IS NOT NULL AND EXISTS (
   SELECT 1 FROM pg_locks l, (SELECT ` + ArchiveRunLock + `) AS k(class, obj) WHERE l.locktype = 'advisory' AND l.database = (SELECT oid FROM pg_database WHERE datname = current_database())
      AND l.classid::bigint = k.class::bigint & 4294967295 AND l.objid::bigint = k.obj AND l.objsubid = 2 AND l.granted)
  FROM context_call_archive_cold c WHERE c.state = 'packing' AND c.part = 1
   AND ($1::timestamptz IS NULL OR c.range_end > $1) AND ($2::timestamptz IS NULL OR c.range_start < $2) ORDER BY c.range_start`

// OwedArchiveDays are the owed days that overlap [since, until), oldest first. One
// whose rows were all deleted is owed nothing any more, unless its attempt is still to
// be cleared: a file of that can have some.
func OwedArchiveDays(ctx context.Context, q interface {
	pgxdb.Querier
	pgxdb.Rower
}, since, until *time.Time) ([]OwedArchiveDay, error) {
	rows, err := q.Query(ctx, owedDaysSQL, since, until)
	if err != nil {
		return nil, fmt.Errorf("store: owed days of the call archive: %w", err)
	}
	found, err := pgx.CollectRows(rows, pgx.RowToStructByPos[OwedArchiveDay])
	if err != nil {
		return nil, fmt.Errorf("store: owed days of the call archive: %w", err)
	}
	days := []OwedArchiveDay{}
	for _, d := range found {
		d.Day = d.Day.UTC() // of 24 hours, whatever the zone of the session has
		if err := q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM context_call_archive WHERE created_at >= $1 AND created_at < $2)`, d.Day, d.Day.AddDate(0, 0, 1)).Scan(&d.inTable); err != nil {
			return nil, fmt.Errorf("store: the rows of an owed day: %w", err)
		}
		if d.inTable || d.Attempt != nil {
			days = append(days, d)
		}
	}
	return days, nil
}

// PackCommand packs the UTC day that begins at day.
func PackCommand(day time.Time) string {
	return fmt.Sprintf(`ctx manage call-archive-offload '' '{"day":"%s","drop":false}'`, day.UTC().Format(time.DateOnly))
}

// EntryOfDay: the entry f of the catalog says what became of its day, so that the day does
// not go as one that nobody packed: a file has it, had it, or is owed. Of the parts behind
// the first a packing entry is only a note of late rows, and an expired file was given up.
const EntryOfDay = `(f.state IN ('packed', 'cold', 'empty') OR f.state = 'packing' AND f.part = 1)`

// GiveUpSQL takes the UTC day that begins at day out of the table for good, and its entry
// as one that is owed a file, whose attempt is as said, out of the catalog. The erase lock
// comes first, as for everything that moves a day, and the entry last: the janitor asks for
// it behind the chunk (record, dropUnpacked). The statement can be older than what became
// of the day, so behind the lock it asks as the janitor does, and any other entry keeps the
// day: a file can have it by now, and not the rows that came after it. The catalog is closed
// to writers before that look (SHARE), as by the janitor, so a run that takes the day up is
// seen, or comes when the day is gone, and finds no row. Whoever has the entry locked, to
// publish or to clear its attempt, waits for one of these locks: the entry is left to that
// run then, which finds the day gone.
//
// While it waits for a reader of the day, a long query or a dump, deletions wait for the
// first lock and packing runs of any day for the second. So it waits for no lock longer than a
// drop of the janitor does, and then fails with nothing done.
func GiveUpSQL(day time.Time, attempt string) string {
	from, to := day.UTC().Format(time.DateOnly), day.UTC().AddDate(0, 0, 1).Format(time.DateOnly)
	return fmt.Sprintf(`BEGIN ISOLATION LEVEL READ COMMITTED; SET LOCAL lock_timeout = %[4]d; SELECT pg_advisory_xact_lock(hashtext('ctx:archive-erase'), 0); LOCK TABLE context_call_archive_cold IN SHARE MODE; SELECT drop_chunks('context_call_archive', newer_than => timestamptz '%[1]sZ', older_than => timestamptz '%[2]sZ') WHERE NOT EXISTS (SELECT 1 FROM context_call_archive_cold f WHERE f.range_start < '%[2]sZ' AND f.range_end > '%[1]sZ' AND `+EntryOfDay+` AND (f.state = 'packing' AND f.attempt %[3]s) IS NOT TRUE); DELETE FROM context_call_archive_cold WHERE id IN (SELECT id FROM context_call_archive_cold WHERE state = 'packing' AND attempt %[3]s AND part = 1 AND range_start = '%[1]sZ' FOR UPDATE SKIP LOCKED); COMMIT`, from, to, attempt, callarchive.LockWait.Milliseconds())
}

// adoptCommand says what a directory has that the catalog does not know, and with -apply
// enters it there (cold.Adopt).
const adoptCommand = `ctx-callarchive adopt -cold-dir <its directory>`

// ended is what the catalog says with an attempt that nobody is at work on. One that fails
// takes itself back, but for what its directory does not let go. In a database that was
// restored from a dump it can also be one that was still open then and has ended well.
const ended = "its packing was stopped or has failed, as far as the catalog knows"

// Explain writes d.Reason for an instance that has archive.cold_dir, or has not. kept
// are the finished files of stopped attempts that it knows to stay, by attempt.
func (d *OwedArchiveDay) Explain(directory bool, kept map[string]callarchive.KeptFile) {
	stays := "Until then neither archive.retention_days nor archive.max_bytes takes it out of the table, and it goes on counting against archive.max_bytes, at which the archive records nothing new"
	then := fmt.Sprintf("pack the day again (%s)", PackCommand(d.Day))
	if !d.inTable {
		stays, then = "The table has no row of the day, so what the run left can be the only copy", "nothing is left to pack"
	}
	var attempt string
	if d.Attempt != nil {
		attempt = *d.Attempt
	}
	// The way of docs/operations.md for a day that cannot be packed any more.
	giveUp := func(attempt string) string {
		return "To give the day up, so that it leaves the table now and NO copy of it is left that the catalog knows: " + GiveUpSQL(d.Day, attempt)
	}
	switch file := kept[attempt]; {
	case file.File != "" && !d.inTable:
		d.Reason = fmt.Sprintf(ended+", and has left the file %s, which stays: %s. %s: look at it before you remove it. When its rows are in the table again, pack the day again (%s)", file.File, file.Reason, stays, PackCommand(d.Day))
	case file.Retired != "":
		d.Reason = fmt.Sprintf(ended+", and its file %s can be in %s, a place that is retired. That holds up no packing: if the table has every row of the day, %s, now. If it has not, the file there can be the only copy of the rest: look at it first. %s", file.File, file.Retired, then, stays)
	case file.File != "":
		d.Reason = fmt.Sprintf(ended+", and has left the file %s, which stays: %s. When these rows are in the table again, or somebody has looked at the file and removed it, %s. %s", file.File, file.Reason, then, stays)
	case d.Working:
		d.Reason = "a packing run has it open, or a stopped one had while another is at work now: that one clears it, or the next run of the janitor does. " + stays
	case directory && attempt != "":
		d.Reason = fmt.Sprintf(ended+", and what that left, the files of attempt %s, is not cleared: the log says why. Once it is, %s. %s", attempt, then, stays)
		if d.inTable {
			d.Reason += ". When these files are out of reach for good: " + giveUp("= '"+attempt+"'")
		}
	case directory:
		d.Reason = fmt.Sprintf("its packing has come to no file: %s. %s. If this database was restored from a dump, a file that the catalog does not know can have the day, and more of it than the table: look for it before you pack (%s), because a day that is packed again shuts that file out for good. %s", then, stays, adoptCommand, giveUp("IS NULL"))
	case attempt != "" && !d.inTable:
		d.Reason = fmt.Sprintf(ended+", and this instance has no archive.cold_dir, so it cannot say what that left. %s, and nothing removes such a file. If attempt %s has left one, enter it in the catalog (%s)", stays, attempt, adoptCommand)
	case attempt != "":
		d.Reason = fmt.Sprintf(ended+", and this instance has no archive.cold_dir, so it can neither clear what that left nor pack the day. The files of attempt %s can be the only copy of rows: set CTX_ARCHIVE_COLD_DIR to their directory, here or at another instance; once they are cleared, %s. %s", attempt, then, stays)
	default:
		d.Reason = fmt.Sprintf("its packing has come to no file, and this instance has no archive.cold_dir to pack it in: set CTX_ARCHIVE_COLD_DIR, here or at another instance, and %s there. %s. If this database was restored from a dump, a file that the catalog does not know can have the day: first look for it (%s). %s", then, stays, adoptCommand, giveUp("IS NULL"))
	}
}
