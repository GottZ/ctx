package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/callarchive"
	"github.com/GottZ/ctx/internal/instances"
	"github.com/GottZ/ctx/internal/pgxdb"
)

// The places of the call archive's files. While the catalog knows one that is not
// retired, no day leaves the archive's table unless a file has it (internal/callarchive/
// record, directory). A directory that is not mounted, or that an instance is not given any
// more, changes nothing about that: only RetireArchiveStore does.
//
// A directory that a ctxd was started with and that has not become a place yet, because
// nothing could open it, is there as well (IntendArchiveStore). It keeps the days as a place
// does, and is none: no marker has its id, and no file and no run is ever looked for in it.

// IntendedStore is the condition that the row of context_call_archive_stores is such a
// directory. Its id is made of its path (version 5). That of a place is the one in its marker,
// which ctx makes up from the clock (version 7, or 8: FolderStore).
func IntendedStore(row string) string {
	return `coalesce(uuid_extract_version(` + row + `.id) = 5, false)`
}

// FolderStore is the condition that the row of context_call_archive_stores is a place that was
// a folder in a larger file system when a directory was entered as it, and not the top of one
// (cold, isTop): so it can be the folder below a disk that was not mounted. Its id has
// version 8. One that a release before this one entered has version 7, whatever it was, and so
// has one of which the kernel did not say what it is. A place with a note is none any more:
// it has been opened at another path (cold, movedPlace).
func FolderStore(row string) string {
	return `coalesce(uuid_extract_version(` + row + `.id) = 8, false) AND ` + row + `.note IS NULL`
}

// IntendArchiveStore enters the directory dir, which this ctxd is started with, before
// anything tries to open it, unless the catalog knows a place. Once it is there, no day
// leaves the table without a file, whatever becomes of dir, of the setting and of this
// process. It goes when a directory has become the place (cold, enterPlace), or is retired as
// one is. A ctxd that is started with dir after that enters it anew.
//
// The table is closed to writers first: a place that is being retired is one, and none
// any more once that is done.
func IntendArchiveStore(ctx context.Context, pool *pgxpool.Pool, dir string) error {
	err := pgxdb.Write(ctx, pool, pgxdb.At("store: enter the directory for the call archive's files"), func(tx pgx.Tx) error {
		if err := lockStores(ctx, tx); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `INSERT INTO context_call_archive_stores AS i (id, place) SELECT $1::uuid, $2
		  WHERE NOT EXISTS (SELECT 1 FROM context_call_archive_stores s WHERE s.retired_at IS NULL AND NOT `+IntendedStore("s")+`)
		  ON CONFLICT (id) DO UPDATE SET retired_at = NULL, created_at = now() WHERE i.retired_at IS NOT NULL`, uuid.NewSHA1(uuid.NameSpaceURL, []byte("file://"+dir)).String(), dir)
		return err
	})
	if err != nil {
		return fmt.Errorf("store: enter the directory for the call archive's files: %w", err)
	}
	return nil
}

// lockStores closes the table of the places to writers until tx ends, so that who enters a
// directory and who retires one come one after the other. It waits for no lock longer than
// callarchive.LockWait, and tx for none after it.
func lockStores(ctx context.Context, tx pgx.Tx) error {
	if _, err := tx.Exec(ctx, fmt.Sprintf(`SET LOCAL lock_timeout = %d`, callarchive.LockWait.Milliseconds())); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `LOCK TABLE context_call_archive_stores IN SHARE ROW EXCLUSIVE MODE`)
	return err
}

// RetireCommand takes the place out of the catalog. The JSON stands between single quotes
// of the shell, so one in the place is written as JSON can say it without.
func RetireCommand(place string) string {
	name, _ := json.Marshal(place) // fails for no string
	return `ctx manage call-archive-store-retire '' '{"place":` + strings.ReplaceAll(string(name), "'", `\u0027`) + `}'`
}

// ArchiveStoreFile is a file that keeps its place from being retired.
type ArchiveStoreFile struct {
	ID    string    `json:"id"`
	Day   time.Time `json:"day"`
	State string    `json:"state"` // of the archive: packed or cold; of another one its file is still to be removed
	File  string    `json:"file"`
	Copy  string    `json:"copy"` // the state of the file
}

// ArchiveStoreAttempt is a run over files that was stopped, or is not over.
type ArchiveStoreAttempt struct {
	Attempt string    `json:"attempt"`
	Day     time.Time `json:"day"`
}

// ArchiveStoreUse is what a place of the archive's files is still needed for.
type ArchiveStoreUse struct {
	Files    []ArchiveStoreFile    `json:"files"`
	Attempts []ArchiveStoreAttempt `json:"attempts"`
	// OrdersOpen are the erasure orders that wait for one of Files.
	OrdersOpen int64 `json:"orders_open"`
	// Instances are the ctxd processes that have a directory for files, or do not say.
	Instances []string `json:"instances"`
}

// StoreInUseError is why a place is not retired.
type StoreInUseError struct {
	Place string
	Use   ArchiveStoreUse
}

func (e *StoreInUseError) Error() string {
	var why []string
	if n := len(e.Use.Files); n > 0 {
		why = append(why, fmt.Sprintf("it has %d files, for which %d erasure orders are open: a retired place is not checked, and no order reaches a file there", n, e.Use.OrdersOpen))
	}
	if n := len(e.Use.Attempts); n > 0 {
		why = append(why, fmt.Sprintf("%d runs over its files were stopped or are not over: start one ctxd with the directory, which clears them", n))
	}
	if n := len(e.Use.Instances); n > 0 {
		why = append(why, fmt.Sprintf("%d ctxd have archive.cold_dir, or do not say whether they have (%s): unset CTX_ARCHIVE_COLD_DIR there and restart them", n, strings.Join(e.Use.Instances, "; ")))
	}
	return fmt.Sprintf("%s is not retired: %s", e.Place, strings.Join(why, ". "))
}

var (
	// ErrArchiveRunAtWork: a run over the archive's files has the run lock.
	ErrArchiveRunAtWork = errors.New("a run over the archive's files is at work: ask again when it is done")
	// ErrCatalogHeld: a table of the archive's catalog was not had within callarchive.LockWait,
	// or not without a deadlock.
	ErrCatalogHeld = errors.New("something holds the catalog of the archive's files: ask again when it is done")
	// ErrNoSuchStore: the catalog knows no such place, or has retired it.
	ErrNoSuchStore = errors.New("the catalog knows no such place that is not retired")
)

// attemptOf: the attempt of c is in one of the places ids, or can be. Places follow one
// another, and its files are in the last that had been entered when it began (cold,
// clearStopped).
func attemptOf(ids string) string {
	return `c.attempt IS NOT NULL AND coalesce((SELECT x.id FROM context_call_archive_stores x WHERE x.created_at <= c.created_at AND NOT ` + IntendedStore("x") + ` ORDER BY x.created_at DESC LIMIT 1) = ANY(` + ids + `), true)`
}

// UnusedStore is the condition that the row of context_call_archive_stores is a place that
// the catalog has never had a file in, and no run that is open or was stopped.
func UnusedStore(row string) string {
	return `NOT EXISTS (SELECT 1 FROM context_call_archive_copies p WHERE p.store_id = ` + row + `.id) AND NOT EXISTS (SELECT 1 FROM context_call_archive_cold c WHERE ` + attemptOf(`ARRAY[`+row+`.id]`) + `)`
}

// RetireArchiveStore takes a place of the archive's files, by the name that the catalog has
// of it, out of the catalog for good, and returns since when. It is refused while the place
// is needed for anything (StoreInUseError). The run lock is held: nothing packs, writes
// anew or clears beside it, and no directory is opened. One that nothing could open yet is
// taken out as well, until a ctxd is started with it again.
//
// The table is closed to writers before anything is read. So a ctxd that is started with a
// directory meanwhile is seen here, or enters the directory once the place is retired. When
// something else holds that table, or one that is read after it, for too long, nothing is
// done (ErrCatalogHeld).
func RetireArchiveStore(ctx context.Context, pool *pgxpool.Pool, place string) (at time.Time, err error) {
	err = pgxdb.Write(ctx, pool, pgxdb.At("store: retire a place of the call archive's files"), func(tx pgx.Tx) (err error) {
		// Of the statements alone: an error of the COMMIT does not say that nothing was done.
		defer func() {
			if sqlState(err) == "55P03" || pgxdb.SerializationConflict(err) { // as record.Waited
				err = fmt.Errorf("%w: %w", ErrCatalogHeld, err)
			}
		}()
		var free bool
		if err := tx.QueryRow(ctx, `SELECT pg_try_advisory_xact_lock(`+ArchiveRunLock+`)`).Scan(&free); err != nil {
			return err
		}
		if !free {
			return ErrArchiveRunAtWork
		}
		if err := lockStores(ctx, tx); err != nil {
			return err
		}
		var ids []string
		if err := tx.QueryRow(ctx, `SELECT coalesce(array_agg(id::text), '{}') FROM context_call_archive_stores WHERE place = $1 AND retired_at IS NULL`, place).Scan(&ids); err != nil {
			return err
		}
		if len(ids) == 0 {
			return ErrNoSuchStore
		}
		use, err := archiveStoreUse(ctx, tx, ids)
		if err != nil {
			return err
		}
		if len(use.Files) > 0 || len(use.Attempts) > 0 || len(use.Instances) > 0 {
			return &StoreInUseError{Place: place, Use: use}
		}
		return tx.QueryRow(ctx, `WITH r AS (UPDATE context_call_archive_stores SET retired_at = now() WHERE id = ANY($1::uuid[]) RETURNING retired_at) SELECT max(retired_at) FROM r`, ids).Scan(&at)
	})
	if err != nil {
		return at, fmt.Errorf("store: retire a place of the call archive's files: %w", err)
	}
	return at.UTC(), nil
}

// archiveStoreUse is what the places ids are needed for. A file that is offline, damaged
// or missing counts: the catalog has rows in it.
func archiveStoreUse(ctx context.Context, tx pgx.Tx, ids []string) (use ArchiveStoreUse, err error) {
	found, err := tx.Query(ctx, `SELECT c.id::text, c.range_start, c.state, p.file_name, p.state FROM context_call_archive_copies p JOIN context_call_archive_cold c ON c.id = p.archive_id
	  WHERE p.store_id = ANY($1::uuid[]) AND (`+publishedFile+` AND p.generation = c.generation OR p.state = 'replaced') ORDER BY c.range_start, c.part, p.generation`, ids)
	if err != nil {
		return use, err
	}
	if use.Files, err = pgx.CollectRows(found, pgx.RowToStructByPos[ArchiveStoreFile]); err != nil {
		return use, err
	}
	if found, err = tx.Query(ctx, `SELECT c.attempt::text, c.range_start FROM context_call_archive_cold c WHERE `+attemptOf(`$1::uuid[]`)+` ORDER BY c.range_start, c.part`, ids); err != nil {
		return use, err
	}
	if use.Attempts, err = pgx.CollectRows(found, pgx.RowToStructByPos[ArchiveStoreAttempt]); err != nil {
		return use, err
	}
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM context_call_archive_erasure_targets g JOIN context_call_archive_cold c ON c.id = g.archive_id
	  WHERE g.applied_at IS NULL AND `+publishedFile+` AND EXISTS (SELECT 1 FROM context_call_archive_copies p WHERE p.archive_id = c.id AND p.store_id = ANY($1::uuid[]))`, ids).Scan(&use.OrdersOpen); err != nil {
		return use, err
	}
	for i := range use.Files {
		use.Files[i].Day = use.Files[i].Day.UTC()
	}
	for i := range use.Attempts {
		use.Attempts[i].Day = use.Attempts[i].Day.UTC()
	}
	use.Instances, err = instances.ArchiveDirs(ctx, tx)
	return use, err
}
