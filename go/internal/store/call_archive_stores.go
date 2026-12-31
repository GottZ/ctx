package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/instances"
	"github.com/GottZ/ctx/internal/pgxdb"
)

// The places of the call archive's files. While the catalog knows one that is not
// retired, no day leaves the archive's table unless a file has it (internal/callarchive/
// record, directory). A directory that is not mounted, or that an instance is not given any
// more, changes nothing about that: only RetireArchiveStore does.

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
	// ErrNoSuchStore: the catalog knows no such place, or has retired it.
	ErrNoSuchStore = errors.New("the catalog knows no such place that is not retired")
)

// attemptOf: the attempt of c is in one of the places $1, or can be. Places follow one
// another, and its files are in the last that had been entered when it began (cold,
// clearStopped).
const attemptOf = `c.attempt IS NOT NULL AND coalesce((SELECT x.id FROM context_call_archive_stores x WHERE x.created_at <= c.created_at ORDER BY x.created_at DESC LIMIT 1) = ANY($1::uuid[]), true)`

// RetireArchiveStore takes a place of the archive's files, by the name that the catalog has
// of it, out of the catalog for good, and returns since when. It is refused while the place
// is needed for anything (StoreInUseError). The run lock is held: nothing packs, writes
// anew or clears beside it, and no directory is entered.
func RetireArchiveStore(ctx context.Context, pool *pgxpool.Pool, place string) (at time.Time, err error) {
	err = pgxdb.Write(ctx, pool, pgxdb.At("store: retire a place of the call archive's files"), func(tx pgx.Tx) error {
		var free bool
		if err := tx.QueryRow(ctx, `SELECT pg_try_advisory_xact_lock(`+ArchiveRunLock+`)`).Scan(&free); err != nil {
			return err
		}
		if !free {
			return ErrArchiveRunAtWork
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
	if found, err = tx.Query(ctx, `SELECT c.attempt::text, c.range_start FROM context_call_archive_cold c WHERE `+attemptOf+` ORDER BY c.range_start, c.part`, ids); err != nil {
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
