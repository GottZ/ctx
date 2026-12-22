package store

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/pgxdb"
)

// The mark of a tenant-delete that runs (issue #593, point 5): a SHARED
// SESSION advisory lock of the tenant, held from before the delete's first
// step to its end. A status alone does not tell a delete that runs from one
// that stopped part-way or from a tenant an operator set to 'offboarding' by
// hand; UpdateTenant refuses to take the tenant out of 'offboarding' only
// while this lock is held. Nothing ever waits for it: two deletes of one
// tenant run side by side, and UpdateTenant reads who holds it instead of
// asking for it. It ends with its session, so a delete whose instance dies
// leaves nothing held once the database notices (what stands then is
// 'offboarding', as after any delete that stopped). A delete whose session
// breaks goes on without the mark: a status set back then is what the last
// round's check is for (ErrTenantStatusSetBack).
//
// The delete's work goes on over the pool, one short transaction after the
// other; the lock lives on a connection of its own, outside the pool: the
// deletes that run add one connection each, and none of them can keep the
// pool's last connection while it waits for another.
const (
	tenantDeleteHoldSQL    = `SELECT pg_advisory_lock_shared(hashtext('ctx:tenant-delete'), hashtext($1::uuid::text))`
	tenantDeleteReleaseSQL = `SELECT pg_advisory_unlock_shared(hashtext('ctx:tenant-delete'), hashtext($1::uuid::text))`

	// tenantDeleteRunningSQL: a delete of the tenant $1 holds its mark now.
	tenantDeleteRunningSQL = `SELECT EXISTS (SELECT 1 FROM pg_locks l
 WHERE ` + advisoryHeldSQL + `
   AND l.classid = hashtext('ctx:tenant-delete')::oid AND l.objid = hashtext($1::uuid::text)::oid)`
)

// pruneTurnSQL is the turn of a tenant-delete's transaction: every one that
// takes rows takes it first, exclusively, one lock for the database. Two
// deletes at once whose tenants' keys wrote into each other's scopes want the
// same rows — the one drains a scope table by table, the other takes its keys
// out of them in the order of its statements and of its foreign keys —, and
// each held some and waited for the other's (40P01 in 12 of 56 forced rounds,
// issue #619). With the turn the steps of two deletes alternate and never
// overlap, whatever they take. Nobody else asks for it, and who waits for it
// holds nothing yet, so it joins no cycle; it goes with its transaction, not
// with the delete, so a second delete of the same tenant runs beside the first
// as before and an instance that dies leaves none.
const pruneTurnSQL = `SELECT pg_advisory_xact_lock(hashtext('ctx:tenant-delete-turn'), 0)`

// takePruneTurn takes the turn (pruneTurnSQL), the first statement of a
// transaction of the prune.
func takePruneTurn(ctx context.Context, tx pgx.Tx) error {
	if _, err := tx.Exec(ctx, pruneTurnSQL); err != nil {
		return fmt.Errorf("tenant-delete turn: %w", err)
	}
	return nil
}

// ErrTenantDeleteRunning: the tenant's status was to leave 'offboarding'
// while a delete of the tenant runs (UpdateTenant). Nothing was written.
var ErrTenantDeleteRunning = errors.New("store: a delete of the tenant is running; its status stays offboarding until that delete has ended")

// holdTenantDelete takes the mark of a running delete of the tenant and
// returns what gives it back.
func holdTenantDelete(ctx context.Context, pool *pgxpool.Pool, tenantID string) (release func(), err error) {
	return holdSession(ctx, pool, "store: prune tenant: hold", tenantDeleteHoldSQL, tenantDeleteReleaseSQL, tenantID)
}

// holdSession takes a session advisory lock with holdSQL for id ($1) on a
// connection of its own, outside the pool, and returns what gives it back:
// releaseSQL and the end of the session. what names it in an error.
func holdSession(ctx context.Context, pool *pgxpool.Pool, what, holdSQL, releaseSQL, id string) (release func(), err error) {
	conn, err := pgx.ConnectConfig(ctx, pool.Config().ConnConfig)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", what, err)
	}
	// The unlock is a statement of its own: a closed connection ends its
	// session only when the server gets to it, and who asks right after the
	// holder's end (a status change after the delete's answer) would still
	// find the mark.
	release = func() {
		rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		_, _ = conn.Exec(rctx, releaseSQL, id)
		_ = conn.Close(rctx)
	}
	if _, err := conn.Exec(ctx, holdSQL, id); err != nil {
		release()
		return nil, fmt.Errorf("%s: %w", what, err)
	}
	return release, nil
}

// refuseWhileDeleting answers ErrTenantDeleteRunning while a delete of the
// tenant runs. The caller holds the tenant's row: a delete that takes its
// mark after this read marks the row offboarding after the caller's commit
// (markTenantOffboarding waits for the row), and one that took it before is
// seen here — so no status the caller writes stands over a running delete.
func refuseWhileDeleting(ctx context.Context, tx pgx.Tx, tenantID string) error {
	var running bool
	if err := tx.QueryRow(ctx, tenantDeleteRunningSQL, tenantID).Scan(&running); err != nil {
		return fmt.Errorf("store: tenant delete running: %w", err)
	}
	if running {
		return ErrTenantDeleteRunning
	}
	return nil
}

// updateTenantStatus is UpdateTenant's statement behind the check that no
// delete of the tenant runs, in one transaction under the tenant's row.
func updateTenantStatus(ctx context.Context, pool *pgxpool.Pool, id, status, displayName string) (*Tenant, error) {
	var t *Tenant
	if err := pgxdb.Write(ctx, pool, pgxdb.At("store: update tenant"), func(tx pgx.Tx) error {
		var one int
		if err := tx.QueryRow(ctx,
			`SELECT 1 FROM context_tenants WHERE id = $1::uuid FOR NO KEY UPDATE`, id).Scan(&one); err != nil {
			return err
		}
		if err := refuseWhileDeleting(ctx, tx, id); err != nil {
			return err
		}
		var err error
		t, err = scanTenant(tx.QueryRow(ctx, updateTenantSQL, id, status, displayName))
		return err
	}); err != nil {
		return nil, err
	}
	return t, nil
}
