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

// ErrRunTenantGone: the tenant a server run writes for is not active any more
// — being deleted, gone, or suspended — and the write wrote nothing (issue
// #555). A run reads its tenants at the start of its cycle (only active ones)
// and writes later; the tenant's delete may have begun in between, or an
// operator suspended it. Runs skip the write: it is not an error of the run.
var ErrRunTenantGone = errors.New("store: the tenant this run writes for is not active (suspended or being deleted); nothing was written")

// runTenantCtx is the context key of a server run's tenant (WithRunTenant).
type runTenantCtx struct{}

// WithRunTenant returns ctx carrying the tenant a server run acts for — the
// tenant whose scopes the run read and writes into (the scheduler's
// background tenants). Every write of
// the run that puts a row into a scope then holds that tenant's gate
// (holdRunTenant), as a request's write holds its key's (holdRequestKey). A
// run without a tenant (the tenant-less single pass of a deployment without
// a tenant register) carries none and holds nothing.
func WithRunTenant(ctx context.Context, tenantID string) context.Context {
	if tenantID == "" {
		return ctx
	}
	return context.WithValue(ctx, runTenantCtx{}, tenantID)
}

// runTenant is the tenant WithRunTenant put into ctx, "" for none.
func runTenant(ctx context.Context) string {
	id, _ := ctx.Value(runTenantCtx{}).(string)
	return id
}

// runTenantLockSQL is a run's tenant gate: a SHARED transaction-level
// advisory lock in the two-key space of tenants. The tenant-delete first
// marks the tenant offboarding (markTenantOffboarding) and then waits until
// every transaction that holds the gate has ended (awaitRunTenantWrites), so
// a run's write that found the tenant active commits before the delete goes
// on — and the delete's passes, which all come after that, delete its rows —
// and a run's write after the mark finds the tenant no longer active and
// writes nothing (runTenantActiveSQL). Each closing round of the delete takes
// the gate EXCLUSIVELY (pruneTenantClose). A hash collision of two tenants
// costs waiting, not a wrong answer. The writers of a project's forge token
// take it for the project's tenant too (holdProjectTenant).
const runTenantLockSQL = `SELECT pg_advisory_xact_lock_shared(hashtext('ctx:run-tenant'), hashtext($1::uuid::text))`

// runTenantActiveSQL is the run's decision after its gate, in a statement of
// its own (a snapshot taken after the gate was granted).
const runTenantActiveSQL = `SELECT 1 FROM context_tenants WHERE id = $1::uuid AND status = 'active'`

// runTenantExclusiveSQL is the delete's side of the gate in its closing
// rounds (pruneTenantClose).
const runTenantExclusiveSQL = `SELECT pg_advisory_xact_lock(hashtext('ctx:run-tenant'), hashtext($1::uuid::text))`

// holdRunTenant is holdRequestKey for a context without a request key: it
// takes the run tenant's gate and answers ErrRunTenantGone when the tenant is
// not active any more. Nothing for a context without a run tenant.
func holdRunTenant(ctx context.Context, tx pgx.Tx) error {
	return HoldRunTenant(ctx, tx, runTenant(ctx))
}

// HoldRunTenant takes, in tx, the gate of the tenant a server run writes for
// and answers ErrRunTenantGone when the tenant is not active any more; nothing
// for "" — holdRunTenant with the tenant named, for a run whose writes leave
// this package (the overview's persist, which runs in a worker process and
// gets its tenant through its options).
func HoldRunTenant(ctx context.Context, tx pgx.Tx, tenant string) error {
	if tenant == "" {
		return nil
	}
	b := &pgx.Batch{}
	b.Queue(runTenantLockSQL, tenant)
	b.Queue(runTenantActiveSQL, tenant)
	br := tx.SendBatch(ctx, b)
	_, lockErr := br.Exec()
	var one int
	activeErr := br.QueryRow().Scan(&one)
	closeErr := br.Close()
	switch {
	case lockErr != nil:
		return fmt.Errorf("store: run tenant gate: %w", lockErr)
	case activeErr == nil:
		return closeErr
	case pgxdb.AbsentOrMalformed(activeErr):
		return ErrRunTenantGone
	default:
		return fmt.Errorf("store: run tenant gate: %w", activeErr)
	}
}

// ErrRunTenantHeld: the gate TryRunTenant asked for is held, or waited for,
// exclusively: the tenant's delete is in a closing round. Nothing was
// written.
var ErrRunTenantHeld = errors.New("store: the run tenant's gate is held by the tenant's delete")

// runTenantTrySQL is runTenantLockSQL without the wait: false while the
// gate is held exclusively and while an exclusive request waits for it (a
// waiting delete is not passed here either).
const runTenantTrySQL = `SELECT pg_try_advisory_xact_lock_shared(hashtext('ctx:run-tenant'), hashtext($1::uuid::text))`

// TryRunTenant is HoldRunTenant for a writer that serves every tenant and
// must not wait for one (the call archive's): it takes the gate, or answers
// ErrRunTenantHeld at once. A closing round's exclusive request can wait for
// a run's write of minutes (one that a status set back by an older instance
// let in), and every shared request behind it with it.
func TryRunTenant(ctx context.Context, tx pgx.Tx, tenant string) error {
	b := &pgx.Batch{}
	b.Queue(runTenantTrySQL, tenant)
	b.Queue(runTenantActiveSQL, tenant)
	br := tx.SendBatch(ctx, b)
	var got bool
	lockErr := br.QueryRow().Scan(&got)
	var one int
	activeErr := br.QueryRow().Scan(&one)
	closeErr := br.Close()
	switch {
	case lockErr != nil:
		return fmt.Errorf("store: run tenant gate: %w", lockErr)
	case !got:
		return ErrRunTenantHeld
	case activeErr == nil:
		return closeErr
	case pgxdb.AbsentOrMalformed(activeErr):
		return ErrRunTenantGone
	default:
		return fmt.Errorf("store: run tenant gate: %w", activeErr)
	}
}

// holdProjectTenant takes, in tx, the gate of the project's tenant
// (runTenantLockSQL, shared) and answers ErrTenantOffboarding when that
// tenant's delete has begun; a suspended tenant passes. The writers of a
// project's forge token take it after the request's gate and before the
// project row (LockForgeTarget, dropsForgeToken, DeleteProject), for every
// caller: a server-admin's key is not among the keys the tenant-delete's
// key step waits for, so before, such a writer held the project row while
// the key step's foreign-key SET NULL on the creator's key locked the
// token's secret row and then waited for the project row — on an install
// whose triggers fire for the secrets first a deadlock, and on every
// install one for a token set, whose secret write waits for the creator's
// key row the key step deletes (40P01; PostgreSQL rolled the tenant delete
// back). The delete waits, once it has marked the tenant offboarding, for
// every writer that holds this gate (awaitRunTenantWrites), so the key step
// of this tenant, which comes after that, meets none; a writer after the mark
// reads the tenant offboarding here and writes nothing. Not covered: a project whose
// creator's key the key step of ANOTHER tenant's delete removes (a key of
// this tenant homed in a scope of that one) — the writer holds this
// tenant's gate, not that one's. A project that is gone takes no gate:
// the caller's row lock finds no row either. The project's tenant never
// changes, so the read without a lock is stable.
func holdProjectTenant(ctx context.Context, tx pgx.Tx, projectID string) error {
	var tenant string
	if err := tx.QueryRow(ctx,
		`SELECT tenant_id::text FROM context_projects WHERE id = $1::uuid`, projectID).Scan(&tenant); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		return err
	}
	b := &pgx.Batch{}
	b.Queue(runTenantLockSQL, tenant)
	b.Queue(`SELECT status FROM context_tenants WHERE id = $1::uuid`, tenant)
	br := tx.SendBatch(ctx, b)
	_, lockErr := br.Exec()
	var status string
	statusErr := br.QueryRow().Scan(&status)
	closeErr := br.Close()
	switch {
	case lockErr != nil:
		return fmt.Errorf("store: project tenant gate: %w", lockErr)
	case errors.Is(statusErr, pgx.ErrNoRows):
		return closeErr // the tenant is gone, and its projects with it
	case statusErr != nil:
		return fmt.Errorf("store: project tenant gate: %w", statusErr)
	case status == tenantStatusOffboarding:
		return ErrTenantOffboarding
	}
	return closeErr
}

// markTenantOffboarding is the prune's first step (issue #547): the tenant's
// status becomes 'offboarding', which ctx_auth refuses for every key, session
// and OAuth token of the tenant from the next request on (the status gate of
// migration 060), which every run write and project writer that asks after it
// reads as the end of the tenant (runTenantActiveSQL, holdProjectTenant), and
// which takes the tenant's scopes out of the background runs at their next
// cycle (Scheduler.backgroundTenants). It waits for nothing but the tenant
// row; what already holds a gate is waited for after it: run writes by
// awaitRunTenantWrites, a request that authenticated before it by the key
// step (holdRequestKey).
//
// For the row it waits whatever its status is: a tenant that is offboarding
// already (an earlier delete stopped, an operator set it) may be on its way
// back to active in a transaction that has not committed (UpdateTenant), and
// an UPDATE that leaves the row out by its old status waits for nobody.
func markTenantOffboarding(ctx context.Context, pool *pgxpool.Pool, tenantID string) error {
	if _, err := pool.Exec(ctx,
		`UPDATE context_tenants SET status = 'offboarding', updated_at = now() WHERE id = $1::uuid`,
		tenantID); err != nil {
		return fmt.Errorf("store: prune tenant: mark offboarding: %w", err)
	}
	return nil
}

// runTenantHoldersSQL is the transactions that hold the gate of the tenant
// $1; with $2 (not NULL) only those of them.
const runTenantHoldersSQL = `SELECT DISTINCT l.virtualtransaction FROM pg_locks l
 WHERE ` + advisoryHeldSQL + `
   AND l.classid = hashtext('ctx:run-tenant')::oid AND l.objid = hashtext($1::uuid::text)::oid
   AND ($2::text[] IS NULL OR l.virtualtransaction = ANY($2::text[]))`

// awaitRunTenantWrites is the prune's second step (issues #555, #593): it
// waits until every transaction that holds the tenant's gate when it looks
// has ended. The mark is committed by then, so a holder it does not see took
// the gate after the mark and finds the tenant offboarding (READ COMMITTED,
// the status read is a statement after the gate); one it sees may have found
// it active, and its rows are committed when this returns, before the key
// step and the passes.
//
// It queues no lock. The first form took the gate exclusively and marked the
// tenant after that, in one transaction: a run write of minutes — the
// overview's persist, up to rebuild_timeout — left the tenant's keys and
// sessions open for as long as the delete waited, and held every other run
// of the tenant behind the waiting request, each with a pool connection.
func awaitRunTenantWrites(ctx context.Context, pool *pgxpool.Pool, tenantID string) error {
	return waitLockHolders(ctx, pool, "store: prune tenant: run writes in flight", runTenantHoldersSQL, tenantID)
}

// advisoryHeldSQL selects, in pg_locks l, the granted two-key advisory locks
// of this database: classid and objid are the keys, objsubid 2. pg_locks
// shows the advisory locks of every database of the cluster (#751 point 4).
const advisoryHeldSQL = `l.locktype = 'advisory' AND l.granted AND l.objsubid = 2
   AND l.database = (SELECT oid FROM pg_database WHERE datname = current_database())`

// lockHolderPoll and lockHolderPollMax bound the interval at which
// waitLockHolders looks again: a tenth of the time it has waited, so a wait
// of milliseconds ends in milliseconds and one of minutes does not read
// pg_locks fifty times a second.
const (
	lockHolderPoll    = 20 * time.Millisecond
	lockHolderPollMax = time.Second
)

// waitLockHolders waits until every transaction holdersSQL names has ended
// (or rolled back). holdersSQL selects pg_locks.virtualtransaction, unique
// among the running transactions, of the holders of a lock that arg names
// ($1), and with $2 (not NULL) only those of them; what names the wait in its
// error. It takes no lock itself, so nothing queues behind it, and a holder
// that comes after its first look is not waited for: the caller has made sure
// that such a one does no harm.
func waitLockHolders(ctx context.Context, pool *pgxpool.Pool, what, holdersSQL string, arg any) error {
	holders := func(of []string) ([]string, error) {
		rows, err := pool.Query(ctx, holdersSQL, arg, of)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", what, err)
		}
		out, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			return nil, fmt.Errorf("%s: %w", what, err)
		}
		return out, nil
	}
	start := time.Now()
	waiting, err := holders(nil)
	for err == nil && len(waiting) > 0 {
		select {
		case <-ctx.Done():
			return fmt.Errorf("%s: %d in flight: %w", what, len(waiting), ctx.Err())
		case <-time.After(min(max(time.Since(start)/10, lockHolderPoll), lockHolderPollMax)):
		}
		waiting, err = holders(waiting)
	}
	return err
}
