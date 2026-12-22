package embedmigration

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// Table lock modes as pg_locks names them.
const (
	ModeRowExclusive      = "RowExclusiveLock"
	ModeShare             = "ShareLock"
	ModeShareRowExclusive = "ShareRowExclusiveLock"
	ModeAccessExclusive   = "AccessExclusiveLock"
)

// lockConflicts is, per mode asked for here, the modes a request for it waits
// for (PostgreSQL's table of conflicting lock modes).
var lockConflicts = map[string][]string{
	ModeRowExclusive:      {ModeShare, ModeShareRowExclusive, "ExclusiveLock", ModeAccessExclusive},
	ModeShare:             {ModeRowExclusive, "ShareUpdateExclusiveLock", ModeShareRowExclusive, "ExclusiveLock", ModeAccessExclusive},
	ModeShareRowExclusive: {ModeRowExclusive, "ShareUpdateExclusiveLock", ModeShare, ModeShareRowExclusive, "ExclusiveLock", ModeAccessExclusive},
	ModeAccessExclusive: {"AccessShareLock", "RowShareLock", ModeRowExclusive, "ShareUpdateExclusiveLock", ModeShare, ModeShareRowExclusive,
		"ExclusiveLock", ModeAccessExclusive},
}

// LockWaitError is a statement that waited for a lock of Mode on Table until
// lock_timeout ended it (55P03).
type LockWaitError struct {
	Table, Mode string
	Err         error
}

func (e *LockWaitError) Error() string { return e.Err.Error() }
func (e *LockWaitError) Unwrap() error { return e.Err }

// LockWait marks err, of a statement that takes table in mode, as a
// LockWaitError when lock_timeout ended it; any other error is returned as it
// is.
func LockWait(table, mode string, err error) error {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "55P03" {
		return &LockWaitError{Table: table, Mode: mode, Err: err}
	}
	return err
}

// lockHoldersSQL names the sessions that hold table $1 in one of the modes
// $2, the longest transaction first. A session of another database role shows
// no state and no start of its transaction to a caller without
// pg_read_all_stats. No statement text: it can carry a block's content.
const lockHoldersSQL = `SELECT a.pid, a.application_name, COALESCE(host(a.client_addr), ''), COALESCE(a.backend_type, ''),
	       COALESCE(a.state, ''), l.mode, extract(epoch FROM clock_timestamp() - a.xact_start)::float8
	  FROM pg_locks l JOIN pg_stat_activity a ON a.pid = l.pid
	 WHERE l.locktype = 'relation' AND l.granted AND l.mode = ANY($2::text[])
	   AND l.database = (SELECT oid FROM pg_database WHERE datname = current_database())
	   AND l.relation = to_regclass($1) AND a.pid <> pg_backend_pid()
	 ORDER BY a.xact_start NULLS LAST, a.pid LIMIT 5`

// NameLockHolders adds to err, when a LockWaitError is in it, the sessions
// that hold the lock now (issue #706). q is another connection than the one
// that waited, read after its transaction ended — a moment after the wait, so
// the holder may be gone, which is said as well. An err without a lock wait
// is returned as it is.
func NameLockHolders(ctx context.Context, q Querier, err error) error {
	var wait *LockWaitError
	if !errors.As(err, &wait) {
		return err
	}
	holders, rerr := lockHolders(ctx, q, wait)
	switch {
	case rerr != nil:
		return fmt.Errorf("%w — who holds %s could not be read: %w", err, wait.Table, rerr)
	case len(holders) == 0:
		return fmt.Errorf("%w — no session holds %s any more: run it again", err, wait.Table)
	}
	return fmt.Errorf("%w — %s is held by %s; run it again once that has ended", err, wait.Table, strings.Join(holders, "; "))
}

func lockHolders(ctx context.Context, q Querier, wait *LockWaitError) ([]string, error) {
	rows, err := q.Query(ctx, lockHoldersSQL, wait.Table, lockConflicts[wait.Mode])
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (string, error) {
		var pid int
		var app, addr, kind, state, mode string
		var age *float64
		if err := row.Scan(&pid, &app, &addr, &kind, &state, &mode, &age); err != nil {
			return "", err
		}
		var who []string
		if kind != "" && kind != "client backend" {
			who = append(who, kind) // an autovacuum worker, say
		}
		if app != "" {
			who = append(who, fmt.Sprintf("%q", app))
		}
		if addr != "" {
			who = append(who, addr)
		}
		if state != "" {
			who = append(who, state)
		}
		s := fmt.Sprintf("pid %d", pid)
		if len(who) > 0 {
			s += " (" + strings.Join(who, ", ") + ")"
		}
		s += " with " + mode
		if age != nil {
			s += fmt.Sprintf(", its transaction %s old", (time.Duration(*age * float64(time.Second))).Round(100*time.Millisecond))
		}
		return s, nil
	})
}
