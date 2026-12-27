package cold

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/callarchive"
)

// Checking the files again. A file that was whole when it was published can rot, be cut or
// be taken away, and nothing would say so before somebody needs it. So each run of the
// archive's janitor has one read, that whose last check is the longest ago, and its
// SHA-256 held against the catalog's (Check). What it finds goes into the catalog, where
// Drop asks for it: a day leaves the table only by way of a file that is present there,
// and is read once more for that. Nothing else follows from a check. It removes nothing,
// replaces nothing and packs nothing, and it does not end anything another run left.

// checkable are the current files of the catalog that are to be where it says. One that an
// operator has put away (offline) is not, and none of an archive without one.
const checkable = ` FROM context_call_archive_copies p JOIN context_call_archive_cold c ON c.id = p.archive_id AND c.generation = p.generation
  JOIN context_call_archive_stores s ON s.id = p.store_id AND s.retired_at IS NULL
 WHERE c.state IN ('packed', 'cold') AND p.state IN ('present', 'damaged', 'missing')`

func someCheckable(ctx context.Context, pool *pgxpool.Pool) (some bool, err error) {
	if err := pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1`+checkable+`)`).Scan(&some); err != nil {
		return false, fmt.Errorf("call archive: the files to check: %w", err)
	}
	return some, nil
}

// Checked is what Check found.
type Checked struct {
	ID   string `json:"id"`   // of the archive; "": there is no file to check
	File string `json:"file"` // its name
	// Unreadable is why the disk did not give the file: then nothing is known about it,
	// and the catalog says what it said.
	Unreadable string `json:"unreadable,omitempty"`
}

// Check reads the file whose last check is the longest ago and enters in the catalog what
// it is: present, damaged or missing. A file that was damaged or missing and is whole
// again, because somebody has put the right one back, is present again. tried says when a
// file was unreadable last, by its archive: that counts as its turn, so it does not stand
// before all others for ever.
func Check(ctx context.Context, o Options, tried map[string]time.Time) (*Checked, error) {
	ctx, unlock, err := lockRun(ctx, o.Pool)
	if err != nil {
		return nil, err
	}
	defer unlock()
	// A directory that no file is in is not opened: that would enter it in the catalog.
	if some, err := someCheckable(ctx, o.Pool); err != nil || !some {
		return &Checked{}, err
	}
	p, closePlace, err := openPlace(ctx, o)
	if err != nil {
		return nil, err
	}
	defer closePlace()
	ids := slices.Sorted(maps.Keys(tried))
	at := make([]time.Time, len(ids))
	for i, id := range ids {
		at[i] = tried[id]
	}
	var of copyOf
	var want fileSum
	err = o.Pool.QueryRow(ctx, `SELECT c.id::text, c.generation, p.store_id::text, p.file_name, c.file_bytes, c.file_sha256`+checkable+` AND s.id = $1::uuid
	  ORDER BY greatest(p.checked_at, (SELECT t.at FROM unnest($2::uuid[], $3::timestamptz[]) AS t(id, at) WHERE t.id = c.id)) NULLS FIRST, c.range_start, c.part LIMIT 1`, p.id, ids, at).
		Scan(&of.archive, &of.generation, &of.store, &of.file, &want.bytes, &want.sha256)
	if errors.Is(err, pgx.ErrNoRows) {
		return &Checked{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("call archive: the file to check: %w", err)
	}
	found := &Checked{ID: of.archive, File: of.file}
	why := want.of(ctx, p, of.file)
	switch {
	case ctx.Err() != nil:
		return nil, withCause(ctx, fmt.Errorf("call archive: check %s: %w", of.file, ctx.Err()))
	case why == nil:
		_, err = o.Pool.Exec(ctx, `UPDATE context_call_archive_copies SET state = 'present', note = CASE WHEN state = 'present' THEN note END, checked_at = statement_timestamp()
		  WHERE archive_id = $1::uuid AND generation = $2 AND store_id = $3::uuid AND state IN ('present', 'damaged', 'missing')`, of.archive, of.generation, of.store)
	case errors.Is(why, fs.ErrNotExist):
		err = of.unfit(ctx, o.Pool, "missing", why)
	case errors.Is(why, errNotIt):
		err = of.unfit(ctx, o.Pool, "damaged", why)
	default:
		found.Unreadable = why.Error()
	}
	if err != nil {
		return nil, fmt.Errorf("call archive: the check of %s: %w", of.file, err)
	}
	return found, nil
}

// copyOf is one file in the catalog.
type copyOf struct {
	archive    string
	generation int
	store      string
	file       string
	offline    bool // the catalog had it as put away when the run began
}

// unfit enters that the file is state. The note keeps when it was first found so, and why:
// a later check that finds the same moves only the time of the check. A file that an
// operator has put away since the run began, and entered as that, stays so: his note says
// where it is.
func (c copyOf) unfit(ctx context.Context, pool *pgxpool.Pool, state string, why error) error {
	_, err := pool.Exec(ctx, `UPDATE context_call_archive_copies SET state = $4, checked_at = statement_timestamp(),
	    note = CASE WHEN state = $4 AND note IS NOT NULL THEN note ELSE to_char(statement_timestamp() AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS"Z"') || ': ' || $5 END
	  WHERE archive_id = $1::uuid AND generation = $2 AND store_id = $3::uuid AND (state IN ('present', 'damaged', 'missing') OR state = 'offline' AND $6)`, c.archive, c.generation, c.store, state, why.Error(), c.offline)
	return err
}

// Checker is the server's side of the checks: it has one made and says which files do not
// pass. One run at a time uses it.
type Checker struct {
	Pool *pgxpool.Pool
	// Ask makes the check (Worker.Check).
	Ask func(ctx context.Context, tried map[string]time.Time) (*Checked, error)

	unread map[string]unreadable // by archive; the catalog has no word for it
}

type unreadable struct {
	since, tried time.Time
	why          string
}

// Check has the next file checked and returns which it was, and every file that did not
// pass its last check, oldest day first; nil when that could not be read. Without a file
// in the catalog it starts nothing. An error is that no file was checked, or none could
// be: the list is there beside it.
func (c *Checker) Check(ctx context.Context) (last callarchive.FileCheck, unfit []callarchive.UnfitFile, err error) {
	some, err := someCheckable(ctx, c.Pool)
	if err != nil {
		return last, nil, err
	}
	if !some {
		c.unread = nil
		return callarchive.FileCheck{At: time.Now().UTC()}, []callarchive.UnfitFile{}, nil
	}
	tried := map[string]time.Time{}
	for id, u := range c.unread {
		tried[id] = u.tried
	}
	found, err := c.Ask(ctx, tried)
	if err == nil {
		now := time.Now().UTC()
		last = callarchive.FileCheck{At: now, File: found.File}
		if found.Unreadable == "" {
			delete(c.unread, found.ID)
		} else {
			u, again := c.unread[found.ID]
			if !again {
				u.since = now
			}
			u.tried, u.why = now, found.Unreadable
			if c.unread == nil {
				c.unread = map[string]unreadable{}
			}
			c.unread[found.ID] = u
		}
	}
	unfit, e := c.unfit(ctx)
	return last, unfit, errors.Join(err, e)
}

// unfit lists the files that did not pass.
func (c *Checker) unfit(ctx context.Context) ([]callarchive.UnfitFile, error) {
	rows, err := c.Pool.Query(ctx, `SELECT c.id::text, c.range_start, p.file_name, p.state, coalesce(p.note, ''), coalesce(p.checked_at, p.created_at), s.place, c.state = 'cold', EXISTS (
	    SELECT 1 FROM context_call_archive t WHERE t.created_at >= c.range_start AND t.created_at < c.range_end)`+checkable+` AND (p.state <> 'present' OR c.id = ANY($1::uuid[])) ORDER BY c.range_start, c.part`, slices.Collect(maps.Keys(c.unread)))
	if err != nil {
		return nil, fmt.Errorf("call archive: the files that did not pass their check: %w", err)
	}
	out, still := []callarchive.UnfitFile{}, map[string]unreadable{}
	var f callarchive.UnfitFile
	var id, note, place string
	var isCold, inTable bool
	if _, err := pgx.ForEachRow(rows, []any{&id, &f.Day, &f.File, &f.State, &note, &f.Since, &place, &isCold, &inTable}, func() error {
		f := f
		f.Day, f.Since, f.OnlyCopy = f.Day.UTC(), f.Since.UTC(), isCold || !inTable
		if f.State == copyPresent {
			u := c.unread[id]
			still[id] = u
			f.State, f.Since, note = "unreadable", u.since, u.why
		} else if at, why, ok := strings.Cut(note, ": "); ok {
			if since, err := time.Parse(time.RFC3339, at); err == nil { // an older note has none
				f.Since, note = since, why
			}
		}
		f.Reason = whatToDo(f, note, place)
		out = append(out, f)
		return nil
	}); err != nil {
		return nil, fmt.Errorf("call archive: the files that did not pass their check: %w", err)
	}
	c.unread = still
	return out, nil
}

// whatToDo is why f does not pass, what hangs on it, and the way out.
func whatToDo(f callarchive.UnfitFile, why, place string) string {
	day := f.Day.Format(time.DateOnly)
	back := fmt.Sprintf(`put the right file, %s, back into %s from your second copy. The janitor checks it again in its turn; at once does it ctx manage call-archive-apply '' '{"day":"%s"}', which also applies the erasure orders that wait for it`, f.File, place, day)
	if f.State == "unreadable" {
		back = fmt.Sprintf("look at the disk under %s, and see that you have a second copy of %s", place, f.File)
	}
	if f.OnlyCopy {
		return fmt.Sprintf("%s. The table does not have %s, so this file is the only place ctx knows for its rows. Leave what there is of it where it is, and %s", why, day, back)
	}
	return fmt.Sprintf("%s. The table has %s as well and keeps it for as long as no file of it passes, whatever archive.retention_days and archive.max_bytes say. This release does not pack a day a second time: %s", why, day, back)
}
