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

// LockWaitError is a statement that waited for a lock until lock_timeout
// ended it (55P03).
type LockWaitError struct {
	On    string // the lock, as the operator reads it: a table's name, "the round lock"
	Err   error
	where string   // the lock in pg_locks l
	modes []string // the modes the request waits for
}

func (e *LockWaitError) Error() string { return e.Err.Error() }
func (e *LockWaitError) Unwrap() error { return e.Err }

// LockWait marks err, of a statement that takes table in mode, as a
// LockWaitError when lock_timeout ended it; any other error is returned as it
// is.
func LockWait(table, mode string, err error) error {
	return lockWait(err, table, `l.locktype = 'relation' AND l.relation = to_regclass('`+table+`')`, lockConflicts[mode])
}

// RoundLockWait is LockWait for RoundHoldSQL.
func RoundLockWait(err error) error {
	return lockWait(err, "the round lock", advisoryLock("ctx:embed_arm_round", "context_blocks"), []string{ModeShare, "ExclusiveLock"})
}

// advisoryLock is the two-key advisory lock of the classes a and b in pg_locks l.
func advisoryLock(a, b string) string {
	return `l.locktype = 'advisory' AND l.objsubid = 2 AND l.classid = hashtext('` + a + `')::oid AND l.objid = hashtext('` + b + `')::oid`
}

func lockWait(err error, on, where string, modes []string) error {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "55P03" {
		return &LockWaitError{On: on, Err: err, where: where, modes: modes}
	}
	return err
}

// lockHoldersSQL names the sessions that hold a lock, or wait for it, in one
// of the modes $1: holders first, of each the longest transaction first, with
// what a session waits for itself. A session of another database role shows no
// state and no start of its transaction to a caller without
// pg_read_all_stats. No statement text: it can carry a block's content.
const lockHoldersSQL = `SELECT a.pid, a.application_name, COALESCE(host(a.client_addr), ''), COALESCE(a.backend_type, ''),
	       COALESCE(a.state, ''), l.mode, l.granted, extract(epoch FROM clock_timestamp() - a.xact_start)::float8,
	       ARRAY(SELECT 'pid ' || b.pid || CASE WHEN b.application_name <> '' THEN ' ("' || b.application_name || '")' ELSE '' END
	               FROM pg_stat_activity b WHERE b.pid = ANY(pg_blocking_pids(a.pid)) ORDER BY b.pid)
	  FROM pg_locks l JOIN pg_stat_activity a ON a.pid = l.pid
	 WHERE l.mode = ANY($1::text[]) AND l.database = (SELECT oid FROM pg_database WHERE datname = current_database())
	   AND a.pid <> pg_backend_pid() AND `

// NameLockHolders adds to err, when a LockWaitError is in it, the sessions
// that hold the lock now (issue #706), or stand before it in the queue: a
// request waits for a stronger one that waits already, too. q is another
// connection than the one that waited, read after its transaction ended — a
// moment after the wait, so the holder may be gone, which is said as well. An
// err without a lock wait is returned as it is.
func NameLockHolders(ctx context.Context, q Querier, err error) error {
	var wait *LockWaitError
	if !errors.As(err, &wait) {
		return err
	}
	holders, queue, rerr := lockHolders(ctx, q, wait)
	var who []string
	if len(holders) > 0 {
		who = append(who, wait.On+" is held by "+strings.Join(holders, "; "))
	}
	if len(queue) > 0 {
		who = append(who, "in the queue for "+wait.On+": "+strings.Join(queue, "; "))
	}
	switch {
	case rerr != nil:
		return fmt.Errorf("%w — who holds %s could not be read: %w", err, wait.On, rerr)
	case len(who) == 0:
		return fmt.Errorf("%w — no session holds %s any more: run it again", err, wait.On)
	}
	return fmt.Errorf("%w — %s; run it again once that has ended", err, strings.Join(who, "; "))
}

func lockHolders(ctx context.Context, q Querier, wait *LockWaitError) (holders, queue []string, err error) {
	rows, err := q.Query(ctx, lockHoldersSQL+wait.where+` ORDER BY l.granted DESC, a.xact_start NULLS LAST, a.pid LIMIT 5`, wait.modes)
	if err != nil {
		return nil, nil, err
	}
	var pid int
	var app, addr, kind, state, mode string
	var granted bool
	var age *float64
	var blockers []string
	_, err = pgx.ForEachRow(rows, []any{&pid, &app, &addr, &kind, &state, &mode, &granted, &age, &blockers}, func() error {
		var who []string
		if kind != "" && kind != "client backend" {
			who = append(who, kind) // an autovacuum worker, say
		}
		if app != "" {
			who = append(who, fmt.Sprintf("%q", app))
		}
		for _, v := range []string{addr, state} {
			if v != "" {
				who = append(who, v)
			}
		}
		s := fmt.Sprintf("pid %d", pid)
		if len(who) > 0 {
			s += " (" + strings.Join(who, ", ") + ")"
		}
		s += " with " + mode
		if age != nil {
			s += fmt.Sprintf(", its transaction %s old", (time.Duration(*age * float64(time.Second))).Round(100*time.Millisecond))
		}
		if len(blockers) > 0 {
			s += ", itself waiting for " + strings.Join(blockers, " and ")
		}
		if granted {
			holders = append(holders, s)
		} else {
			queue = append(queue, s)
		}
		return nil
	})
	return holders, queue, err
}
