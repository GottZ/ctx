package embedmigration

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"
)

// The round lock (issue #666 point 1; the guard's batches since issue #706).
//
// A swap (confirm, rollback, cleanup) and the naming of a serving model take
// context_blocks in a mode that waits for everybody who holds its writes, and
// everybody who comes after them waits behind them: a lock they cannot get at
// once must not be waited for on the table. The transactions that hold the
// writes for longer than a statement — a round of an embed arm (over its wire
// call) and a guard batch (over up to a hundred checks, seconds on a large
// store) — therefore hold this advisory lock shared for their length, tried
// as their first statement (RoundMayStart), and a swap or a naming takes it
// exclusively before it locks anything (HoldRounds): it waits for the rounds
// and batches in flight while readers and writers of context_blocks go on. A
// request that waits makes every later try fail, so new rounds do not starve
// it, and none starts until it commits or rolls back. A guard batch in flight
// also looks for a waiting request between two blocks (RoundWaitedFor) and
// commits early, so it is waited for no longer than one check takes; and it
// asks for the table without waiting, so it never holds this lock while it
// stands behind somebody else (guard.bindBatch).
//
// An advisory lock is database-wide: the rounds and batches of every instance
// are held back. The guard batches of an older release do not take it; a
// confirm and a naming refuse beside such an instance (package instances).
const (
	// RoundTrySQL is a round's try of the lock.
	RoundTrySQL = `SELECT pg_try_advisory_xact_lock_shared(hashtext('ctx:embed_arm_round'), hashtext('context_blocks'))`
	// RoundHoldSQL is a swap's or a naming's wait for it.
	RoundHoldSQL = `SELECT pg_advisory_xact_lock(hashtext('ctx:embed_arm_round'), hashtext('context_blocks'))`
	// roundWaitedForSQL reads the lock table for a request of it that waits:
	// a two-key advisory lock shows its keys as classid and objid, objsubid 2.
	// The holder's own try cannot tell — PostgreSQL grants a lock a session
	// holds already without looking at the queue.
	roundWaitedForSQL = `SELECT EXISTS (SELECT 1 FROM pg_locks
		WHERE locktype = 'advisory' AND NOT granted AND objsubid = 2
		  AND database = (SELECT oid FROM pg_database WHERE datname = current_database())
		  AND classid = hashtext('ctx:embed_arm_round')::oid AND objid = hashtext('context_blocks')::oid)`
)

// RoundMayStart takes the round lock shared for the rest of tx, without
// waiting. false while a swap or a naming holds it or waits for it: the
// caller does nothing now and comes back later.
func RoundMayStart(ctx context.Context, tx pgx.Tx) (bool, error) {
	var ok bool
	if err := tx.QueryRow(ctx, RoundTrySQL).Scan(&ok); err != nil {
		return false, fmt.Errorf("round lock: %w", err)
	}
	return ok, nil
}

// RoundWaitedFor reports whether a swap or a naming waits for the round lock.
func RoundWaitedFor(ctx context.Context, q Querier) (bool, error) {
	var waited bool
	if err := q.QueryRow(ctx, roundWaitedForSQL).Scan(&waited); err != nil {
		return false, fmt.Errorf("round lock: who waits: %w", err)
	}
	return waited, nil
}

// The stamp gate (issue #651, point 10). A write that names a type's guard
// thresholds or a cosine-scale setting stamps its row with the serving model
// it reads in its transaction (store.stampThresholdsModel,
// store.UpsertSettingStampedDisplacing), and the first move of the pointer
// stamps every row that has no stamp (events.bindFirstSwitch). A writer that
// read "no model" and committed after that left a row without a stamp: it
// counts for no model, also after a rollback to the one it was written for.
// Such a writer holds this advisory lock shared from before it reads the
// pointer to its commit, and whoever moves the pointer takes it exclusively
// before it reads the rows: the writers in flight are waited for and their
// rows seen, and a later one reads the new pointer. It works while no pointer
// exists, where no row could be locked.
const (
	stampSharedSQL = `SELECT pg_advisory_xact_lock_shared(hashtext('ctx:serving_stamp'), hashtext('context_embed_models'))`
	stampHoldSQL   = `SELECT pg_advisory_xact_lock(hashtext('ctx:serving_stamp'), hashtext('context_embed_models'))`
)

// ServingModelForStamp is ReadServingModel for a write that stamps its row
// with the answer: tx holds the stamp gate first, so the model it reads is
// the one that serves when it commits. The caller takes it before it locks
// the row it writes — whoever holds the gate updates those rows.
func ServingModelForStamp(ctx context.Context, tx pgx.Tx) (string, error) {
	if _, err := tx.Exec(ctx, stampSharedSQL); err != nil {
		return "", fmt.Errorf("embedmigration: stamp gate: %w", err)
	}
	return ReadServingModel(ctx, tx)
}

// HoldStamps waits, within tx's lock_timeout, for the stamping writes in
// flight and holds later ones until tx ends. Taken before the caller locks a
// table: a stamping write is one row, and nothing waits behind the caller
// meanwhile.
func HoldStamps(ctx context.Context, tx pgx.Tx) error {
	if _, err := tx.Exec(ctx, stampHoldSQL); err != nil {
		return fmt.Errorf("embedmigration: hold the writes that stamp a type or a setting with the serving model: %w",
			lockWait(err, "the stamp gate", advisoryLock("ctx:serving_stamp", "context_embed_models"), []string{ModeShare, "ExclusiveLock"}))
	}
	return nil
}
