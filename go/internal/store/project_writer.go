package store

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/GottZ/ctx/internal/pgxdb"
)

// projectTenantLockSQL is runTenantLockSQL for the tenant of the project $1:
// the gate of a project's tenant, shared. No row, no gate, for a project that
// is gone. The project's tenant never changes, so the read is stable.
const projectTenantLockSQL = `SELECT pg_advisory_xact_lock_shared(hashtext('ctx:run-tenant'), hashtext(tenant_id::text))
  FROM context_projects WHERE id = $1::uuid`

// projectTenantStatusSQL is the project's scope and its tenant's status, read
// in a statement of its own after the gate (a snapshot taken after the gate
// was granted).
const projectTenantStatusSQL = `SELECT p.scope::text, t.status
  FROM context_projects p JOIN context_tenants t ON t.id = p.tenant_id WHERE p.id = $1::uuid`

// holdProjectWriter is the first step of every transaction that writes a
// project's sealed secrets or deletes the project (LockForgeTarget,
// LockProjectForSecret, dropsForgeToken, DeleteProject), before the project
// row and the secret rows. It takes two gates, in one round trip:
//
//   - the request's (gateRequestKey): ErrRequestKeyGone when the key is gone
//     or lost the project's scope. The scope is read here because these
//     writers name the project, not the scope; it never changes;
//   - the gate of the project's tenant (projectTenantLockSQL), for every
//     caller: ErrTenantOffboarding when that tenant's delete has begun; a
//     suspended tenant passes. A server-admin's key is not among the keys the
//     tenant-delete's key step waits for, so before, such a writer held the
//     project row while the key step's foreign-key SET NULL on the creator's
//     key locked a secret row of the project and then waited for the project
//     row, and the writer waited for that secret row (40P01; PostgreSQL
//     rolled the tenant delete back). The delete waits, once it has marked
//     the tenant offboarding, for every writer that holds this gate
//     (awaitRunTenantWrites), so its passes meet none; a writer after the
//     mark reads the tenant offboarding here and writes nothing.
//
// The key step of ANOTHER tenant's delete, which removes the key that created
// the project or set its secrets, waits for neither gate: it takes the project
// rows, then the secret rows in id order (detachKeyRefs), and so does every
// caller here; the one that takes both of a project's secrets (DeleteProject)
// locks them in that order first.
//
// A project that is gone is not refused: the caller's row lock finds no row
// either.
func holdProjectWriter(ctx context.Context, tx pgx.Tx, projectID string) error {
	key, isRequest := requestKey(ctx)
	if !isRequest {
		if err := holdRunTenant(ctx, tx); err != nil {
			return err
		}
	}
	return holdProjectGates(ctx, tx, projectID, key, isRequest)
}

// HoldProjectTenant is holdProjectWriter's second gate alone, the first step
// of every other transaction that takes more than one row of a project: its
// row and the mappings (LockProjectForCursor, RecordForgeRepository), an
// issue's block with its mapping or the blocks it names (forge.Applier,
// forge.Pusher). The tenant's delete takes the same rows in its own order —
// the blocks as it finds them, their mappings by the cascade, the project at
// the end —, and without the gate the two met in a deadlock (issue #619). A
// sync of a tenant whose delete has begun writes nothing more
// (ErrTenantOffboarding); one of a suspended tenant ends as it began.
func HoldProjectTenant(ctx context.Context, tx pgx.Tx, projectID string) error {
	return holdProjectGates(ctx, tx, projectID, RequestKey{}, false)
}

// holdProjectGates takes, in one round trip, the gate of key when the caller
// is a request, and the gate of the project's tenant.
func holdProjectGates(ctx context.Context, tx pgx.Tx, projectID string, key RequestKey, isRequest bool) error {
	b := &pgx.Batch{}
	if isRequest {
		queueKeyGate(b, key)
	}
	b.Queue(projectTenantLockSQL, projectID)
	b.Queue(projectTenantStatusSQL, projectID)
	br := tx.SendBatch(ctx, b)
	var lost lostScopes
	var keyErr error
	if isRequest {
		lost, keyErr = readKeyGate(br, key)
	}
	_, lockErr := br.Exec()
	var scope, status string
	statusErr := br.QueryRow().Scan(&scope, &status)
	closeErr := br.Close()
	switch {
	case keyErr != nil:
		return keyErr
	case len(lost) > 0 && pgxdb.MalformedUUID(lockErr):
		return ErrRequestKeyGone // it names no project, and the key lost a scope
	case lockErr != nil:
		return fmt.Errorf("store: project tenant gate: %w", lockErr)
	case errors.Is(statusErr, pgx.ErrNoRows):
		return closeErr // the project is gone
	case statusErr != nil:
		return fmt.Errorf("store: project tenant gate: %w", statusErr)
	}
	if err := lost.refuse(scope); err != nil {
		return err
	}
	if status == tenantStatusOffboarding {
		return ErrTenantOffboarding
	}
	return closeErr
}
