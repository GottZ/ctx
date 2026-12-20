package store

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/GottZ/ctx/internal/pgxdb"
)

// The archive gate of a model consumer (#680 layer 4): an advisory lock per
// consumer that orders the call archive's inserts of the consumer's rows —
// the backend side of its /v1 requests — against a write of its recording
// switch (record_bodies). The writer takes it shared as the first lock of
// an insert and reads the switch in a statement of its own after it
// (HoldArchiveConsumer); an update of the switch takes it exclusively before
// it locks the consumer's row (UpdateConsumerChecked, lockArchiveConsumer).
// An insert that holds the gate commits before the switch does; every
// insert after the switch's commit reads it. Switching record_bodies off
// therefore leaves no row after the switch, and a running request's later
// wire calls write none.
//
// A gate and not a share lock on the consumer's row: the row is what every
// writer of the consumer locks first (a key rotation, a deactivation, a
// tenant's delete — model_keys.go), and new share lockers of a row pass a
// waiting exclusive one, so a backlog of the consumer's rows could hold a
// key rotation back for as long as it lasts. The advisory queue is fair (a
// waiting exclusive request is not passed by new shared ones, as with the
// run tenant's gate), and nothing but the switch waits for it. A hash
// collision of two consumers costs waiting, not a wrong answer.
const (
	archiveConsumerSharedSQL    = `SELECT pg_advisory_xact_lock_shared(hashtext('ctx:archive-consumer'), hashtext($1::uuid::text))`
	archiveConsumerExclusiveSQL = `SELECT pg_advisory_xact_lock(hashtext('ctx:archive-consumer'), hashtext($1::uuid::text))`
	archiveConsumerReadSQL      = `SELECT tenant_id::text, coalesce(tenant_scope, ''), record_bodies FROM context_model_consumers WHERE id = $1::uuid`
)

// ArchiveConsumer is a model consumer as the call archive's insert reads it
// under its gate (HoldArchiveConsumer).
type ArchiveConsumer struct {
	// Tenant is the consumer's tenant, Scope its tenant scope ("" for none).
	Tenant, Scope string
	// Records is record_bodies.
	Records bool
}

// ErrArchiveConsumerGone: the consumer of a call archive row does not exist
// (any more).
var ErrArchiveConsumerGone = errors.New("store: the model consumer of the archive row is gone")

// HoldArchiveConsumer takes, in tx, the archive gate of the consumer id
// (shared) and then reads the consumer, in a statement of its own whose
// snapshot is taken once the gate is held: a switch of record_bodies that
// committed before reads as switched, one that waits for the gate waits for
// tx. ErrArchiveConsumerGone for a consumer that does not exist. The gate
// holds until tx ends.
func HoldArchiveConsumer(ctx context.Context, tx pgx.Tx, id string) (ArchiveConsumer, error) {
	var k ArchiveConsumer
	b := &pgx.Batch{}
	b.Queue(archiveConsumerSharedSQL, id)
	b.Queue(archiveConsumerReadSQL, id)
	br := tx.SendBatch(ctx, b)
	_, lockErr := br.Exec()
	readErr := br.QueryRow().Scan(&k.Tenant, &k.Scope, &k.Records)
	closeErr := br.Close()
	switch {
	case lockErr != nil:
		if pgxdb.AbsentOrMalformed(lockErr) {
			return k, ErrArchiveConsumerGone
		}
		return k, fmt.Errorf("store: archive consumer gate: %w", lockErr)
	case readErr != nil:
		if pgxdb.AbsentOrMalformed(readErr) {
			return k, ErrArchiveConsumerGone
		}
		return k, fmt.Errorf("store: archive consumer read: %w", readErr)
	case closeErr != nil:
		return k, fmt.Errorf("store: archive consumer gate: %w", closeErr)
	}
	return k, nil
}

// lockArchiveConsumer takes, in tx, the archive gate of the consumer id
// exclusively: an update of its record_bodies waits for the inserts of its
// archive rows that hold the gate, and the inserts after it read the switch
// as the update wrote it. Held until tx ends.
func lockArchiveConsumer(ctx context.Context, tx pgx.Tx, id string) error {
	if _, err := tx.Exec(ctx, archiveConsumerExclusiveSQL, id); err != nil {
		if pgxdb.AbsentOrMalformed(err) {
			return ErrModelConsumerNotFound
		}
		return fmt.Errorf("model_consumers: archive gate: %w", err)
	}
	return nil
}
