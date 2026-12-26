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

// OwedArchiveDay is a UTC day of the call archive whose packing was begun and has not
// come to a file that the catalog knows. The janitor leaves it in the table until it
// has (record, fileOwed), whatever its age and the size of the archive, and nothing
// packs it by itself. So it is named from the moment the catalog has it so, long before
// it is due: by then it takes the room of new rows.
type OwedArchiveDay struct {
	Day time.Time `json:"day"`
	// Since is when the packing began, or, once what it left is cleared, when that was.
	Since time.Time `json:"since"`
	// Attempt is that of a packing that nobody has cleared; its files are named after it.
	Attempt *string `json:"attempt,omitempty"`
	// Working: a run over the archive's files is at work, and can be that packing.
	Working bool `json:"-"`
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
		some := d.Attempt != nil
		if !some {
			if err := q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM context_call_archive WHERE created_at >= $1 AND created_at < $1 + interval '1 day')`, d.Day).Scan(&some); err != nil {
				return nil, fmt.Errorf("store: the rows of an owed day: %w", err)
			}
		}
		if some {
			d.Day = d.Day.UTC()
			days = append(days, d)
		}
	}
	return days, nil
}

// PackCommand packs the UTC day that begins at day.
func PackCommand(day time.Time) string {
	return fmt.Sprintf(`ctx manage call-archive-offload '' '{"day":"%s","drop":false}'`, day.UTC().Format(time.DateOnly))
}

// Explain writes d.Reason for an instance that has archive.cold_dir, or has not. kept
// are the finished files of stopped attempts that it knows to stay, by attempt.
func (d *OwedArchiveDay) Explain(directory bool, kept map[string]callarchive.KeptFile) {
	const stays = "neither archive.retention_days nor archive.max_bytes takes it out of the table before it is packed, and it goes on counting against archive.max_bytes, at which the archive records nothing new"
	var file callarchive.KeptFile
	if d.Attempt != nil {
		file = kept[*d.Attempt]
	}
	switch {
	case file.File != "":
		d.Reason = fmt.Sprintf("its packing was stopped and has left the file %s, which stays: %s. When these rows are in the table again, or somebody has looked at the file and removed it, pack the day again (%s). Until then %s", file.File, file.Reason, PackCommand(d.Day), stays)
	case d.Working:
		d.Reason = "a packing run has it open, or a stopped one had while another is at work now, which clears that: " + stays
	case directory:
		d.Reason = fmt.Sprintf("its packing was stopped, and no file that the catalog knows has it: pack it again (%s). Until then %s", PackCommand(d.Day), stays)
	case d.Attempt != nil:
		d.Reason = fmt.Sprintf("its packing was stopped, and this instance has no archive.cold_dir, so it can neither clear what that left nor pack the day. The files of attempt %s can be the only copy of rows: set CTX_ARCHIVE_COLD_DIR to their directory, here or at another instance, and pack the day again there (%s). Until then %s", *d.Attempt, PackCommand(d.Day), stays)
	default:
		d.Reason = fmt.Sprintf("its packing was stopped, no file that the catalog knows has it, and this instance has no archive.cold_dir to pack it in: set CTX_ARCHIVE_COLD_DIR, here or at another instance, and pack the day again there (%s). Until then %s. To give the day up, so that it goes for its age or size and NO copy of it is left anywhere: DELETE FROM context_call_archive_cold WHERE state = 'packing' AND attempt IS NULL AND part = 1 AND range_start = '%sZ'", PackCommand(d.Day), stays, d.Day.UTC().Format(time.DateOnly))
	}
}
