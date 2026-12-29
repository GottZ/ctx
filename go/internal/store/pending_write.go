package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/pgxdb"
)

// ErrPendingWriteNotFound is the fail-closed consume/lookup result: no OPEN,
// non-expired stage matches (unknown hash, foreign key, already consumed, or
// expired). The caller rejects the confirm — it never "helpfully" executes.
//
// A stage of the caller's own key that expired or was refused answers with
// *PendingWriteLapsedError, which is this error too: a stage is consumed by the
// transaction of its write (SpendPendingWrite), so one that is not consumed was
// not executed. What is left for the bare error is a payload whose latest stage
// was executed, or none of this key's. The latest one speaks for its payload:
// staging it again takes the ones that lapsed before out of the way
// (StagePendingWriteTx).
var ErrPendingWriteNotFound = errors.New("store: pending write not found")

// PendingWriteLapsedError is the miss of a stage the caller's key made and
// whose write was never executed and never will be. It says nothing about
// another key's stages: the row is found by the caller's key.
type PendingWriteLapsedError struct {
	// Refused: its confirm refused it (RefusePendingWrite); else it expired.
	Refused   bool
	ExpiresAt time.Time
}

func (e *PendingWriteLapsedError) Error() string {
	if e.Refused {
		return "store: pending write was refused when it was confirmed; it was not executed"
	}
	return "store: pending write expired at " + e.ExpiresAt.UTC().Format(time.RFC3339) + "; it was not executed"
}

func (e *PendingWriteLapsedError) Is(target error) bool { return target == ErrPendingWriteNotFound }

// ErrPendingWriteKeyGone is StagePendingWrite's answer when the staging key's
// row is gone (deleted between the caller's authentication and the stage):
// nothing is staged and no open stage is re-armed. Since migration 194 no
// foreign key ties a stage to its key (issue #277); every statement that
// writes a stage — the new stage, the re-arm, the consume — reads the key row
// FOR KEY SHARE before it touches a stage row (pendingWriteKeySQL), so it and
// the tenant prune's key delete are ordered: the prune waits for one holding
// the key and then deletes its stage, one that comes second finds no key.
var ErrPendingWriteKeyGone = errors.New("store: the key of the staged write is gone")

// pendingWriteKeySQL is the key read of the re-arm and the consume: the
// caller's key row, locked FOR KEY SHARE, as a scalar sub-select the stage
// statement compares api_key_id with. PostgreSQL runs it once, as an init
// plan, before the scan that finds the stage rows — so the statement holds
// the key before it locks a stage — and a key whose row is gone yields NULL,
// which matches no stage. It sits after the statement's target table in the
// text, so the statement locks context_pending_writes before
// context_api_keys, the order migration 194's drop takes them in.
//
// Why the re-arm and the consume need it: the tenant prune deletes the keys,
// then their stages (PruneTenant). A stage delete that waits for an update of
// the stage row by another transaction deletes nothing on this hypertable
// once that update commits — the Custom Scan (ModifyHypertable) of
// PostgreSQL 18.6 / TimescaleDB 2.31.0 does not delete the updated row, a
// plain table does — so an update that held a stage without its key left the
// stage behind. Holding the key makes the prune's key delete wait for the
// update's commit; its stage delete, a statement later, reads the stage as
// the update left it.
const pendingWriteKeySQL = `(SELECT k.id FROM context_api_keys k WHERE k.id = $1::uuid FOR KEY SHARE)`

// PendingWrite is one staged LLM-path write (context_pending_writes, 089).
// Payload is the SERVER-HELD authoritative op payload: the confirm call
// selects the row by hash only and can alter nothing (tamper-proof by
// construction, F6-C6 §3.1).
type PendingWrite struct {
	ID          string
	APIKeyID    string
	Scope       string
	Op          string // 'store' | 'update'
	Origin      string // 'mcp' | 'chat'
	Payload     json.RawMessage
	PayloadHash string
	CreatedAt   time.Time
	ExpiresAt   *time.Time // nil = never expires (writes.confirm_ttl = 0)
	ConsumedAt  *time.Time // set by its write (SpendPendingWrite), or by a later stage once it has lapsed
}

// StagePendingWrite records a staged write and returns the stored row.
// Idempotent per (api_key_id, payload_hash): an OPEN, non-expired row for the
// same key+hash is RE-ARMED (expires_at pushed out) instead of duplicated, so
// an LLM stage-storm collapses to one row. The dedup is app-side via this
// re-arm CTE — a partial unique index cannot exist on the hypertable (unique
// indexes must include the partitioning column, 089 header) — under a lock per
// key and payload (stageLockSQL): two stages side by side each found no open
// row and left two, and a client that confirms a hash again to learn what
// became of it would have executed the second.
//
// ttl <= 0 stores expires_at = NULL — the stage never expires. Expiry is
// deliberately DECOUPLED from eviction (writes.confirm_retention, D-E3).
//
// Both branches read the key row FOR KEY SHARE before they write: the re-arm
// through pendingWriteKeySQL, before it locks the open stage; a new stage
// takes the principal from it. A key row that is gone re-arms and stages
// nothing (ErrPendingWriteKeyGone), and a stage and the tenant prune are
// ordered either way (pendingWriteKeySQL). Cost: one primary-key read and
// one row lock of the key per call — the re-arm took neither before 194's
// code; the new stage's lock is the one the foreign key's check took.
//
// In its own transaction (StagePendingWriteTx); a stage that spends the write
// budget too composes that one with ReserveWriteIntents.
func StagePendingWrite(ctx context.Context, pool *pgxpool.Pool, apiKeyID, scope, op, origin string, payload json.RawMessage, payloadHash string, ttl time.Duration) (*PendingWrite, error) {
	var pw *PendingWrite
	if err := pgxdb.Write(ctx, pool, pgxdb.At("pending write: stage"), func(tx pgx.Tx) error {
		var err error
		pw, err = StagePendingWriteTx(ctx, tx, apiKeyID, scope, op, origin, payload, payloadHash, ttl)
		return err
	}); err != nil {
		return nil, err
	}
	return pw, nil
}

// stageLockSQL serializes what changes the stages of one payload of a key: a
// stage, a refusal and the write that executes one, which holds it to its
// commit. It comes after the request key's gate and before the stage rows, and
// before every lock of the write; who waits for it holds the gate alone. In
// particular a stage beside a running confirm of its payload waits here and not
// at the row: its statement locks every chunk before it gets to the row, and
// the eviction of one that is due would wait for it, with every other stage
// and lookup behind the eviction.
const stageLockSQL = `SELECT pg_advisory_xact_lock(hashtext('ctx:stage'), hashtext($1::text || $2::text))`

// StagePendingWriteTx is StagePendingWrite in the caller's transaction, whose
// FIRST lock it takes: the request key's gate (holdRequestKey), as every
// write of a request that puts a row into a scope does (issue #593, point 2).
// A key of another tenant that names a scope of a deleted tenant keeps its
// row, so the key row alone does not tell a stage that comes after the
// delete's key step; it left the scope's name, and the staged content, in a
// row the delete had passed. A caller that spends the write budget with the
// card (ReserveWriteIntents) does so after this call, the budget lock being
// the last of a write transaction (WriteBudget.spend): a stage that held it
// and then waited for its gate behind the key step would keep the key's other
// writers waiting for the budget while the key step waits for them.
//
// also names further scopes the payload writes into: the row binds one, a
// staged batch may write into several (OpStoreBatch).
func StagePendingWriteTx(ctx context.Context, tx pgx.Tx, apiKeyID, scope, op, origin string, payload json.RawMessage, payloadHash string, ttl time.Duration, also ...string) (*PendingWrite, error) {
	if err := holdRequestKey(ctx, tx, append([]string{scope}, also...)...); err != nil {
		return nil, fmt.Errorf("pending write: stage: %w", err)
	}
	if _, err := tx.Exec(ctx, stageLockSQL, apiKeyID, payloadHash); err != nil {
		return nil, fmt.Errorf("pending write: stage: lock: %w", err)
	}
	// lapsed: the stages of this payload that expired or were refused are out of
	// the lookup from here on, or they would answer "not executed" for the new
	// one once that is. Their expires_at stays before their consumed_at, which
	// no executed stage has (stageState).
	row := tx.QueryRow(ctx, `
		WITH lapsed AS (
			UPDATE context_pending_writes
			   SET consumed_at = now()
			 WHERE api_key_id = `+pendingWriteKeySQL+`
			   AND payload_hash = $6
			   AND consumed_at IS NULL
			   AND expires_at <= now()
		), rearm AS (
			UPDATE context_pending_writes
			   SET expires_at = CASE WHEN $7 <= 0::double precision THEN NULL
			                         ELSE now() + make_interval(secs => $7) END
			 WHERE api_key_id = `+pendingWriteKeySQL+`
			   AND payload_hash = $6
			   AND consumed_at IS NULL
			   AND (expires_at IS NULL OR expires_at > now())
			RETURNING id, scope, op, origin, payload, created_at, expires_at
		), ins AS (
			INSERT INTO context_pending_writes
			       (api_key_id, scope, op, origin, payload, payload_hash, expires_at, principal_id)
			SELECT k.id, $2, $3, $4, $5, $6,
			       CASE WHEN $7 <= 0::double precision THEN NULL
			            ELSE now() + make_interval(secs => $7) END,
			       k.principal_id
			  FROM context_api_keys k
			 WHERE k.id = $1::uuid
			   AND NOT EXISTS (SELECT 1 FROM rearm)
			   FOR KEY SHARE OF k
			RETURNING id, scope, op, origin, payload, created_at, expires_at
		)
		SELECT id, scope, op, origin, payload, created_at, expires_at FROM rearm
		UNION ALL
		SELECT id, scope, op, origin, payload, created_at, expires_at FROM ins`,
		apiKeyID, scope, op, origin, payload, payloadHash, ttl.Seconds())

	pw := PendingWrite{APIKeyID: apiKeyID, PayloadHash: payloadHash}
	err := row.Scan(&pw.ID, &pw.Scope, &pw.Op, &pw.Origin, &pw.Payload, &pw.CreatedAt, &pw.ExpiresAt)
	if errors.Is(err, pgx.ErrNoRows) {
		// Also a request whose key is gone (ErrRequestKeyGone, issue #555): the
		// handlers answer it as every write of such a request.
		return nil, fmt.Errorf("pending write: stage: %w (%w)", ErrPendingWriteKeyGone, ErrRequestKeyGone)
	}
	if err != nil {
		return nil, fmt.Errorf("pending write: stage: %w", err)
	}
	return &pw, nil
}

// SpendPendingWrite returns the context for the ONE store write that executes
// the looked-up stage pw: that write's transaction consumes the stage first
// (pgxdb.WithOpening), so the stage is spent exactly when the write is
// committed. A write that fails, or whose client leaves before the commit,
// leaves the stage open: before, the consume committed on its own, and a
// client that left in between had spent its confirmation for nothing.
//
// The row transitions consumed_at NULL→now() exactly once. A second confirm of
// the stage waits for the first one's transaction (stageLockSQL) and then finds
// it consumed, or, if the first rolled back, consumes it itself. A replayed
// confirm and an expired stage answer ErrPendingWriteNotFound without having
// written (fail-closed; *PendingWriteLapsedError for the stage that expired).
// The key row is read FOR KEY SHARE before the stage is locked
// (pendingWriteKeySQL): a key that is gone consumes nothing, and a consume and
// the tenant prune are ordered.
//
// scopes are those the card writes into, as the caller read them: its row's
// and, of a staged batch, its items' (none: a key that lost any scope is
// refused). The request key's gate comes first (holdRequestKey, issue #593),
// as in every write: the prune's sweep of the stages other keys left for its
// scopes deletes nothing when it waited for a consume of the row
// (pendingWriteKeySQL), so a consume of such a key must end before the key
// step or not begin. ErrRequestKeyGone then: nothing is consumed or written,
// and the prune takes the stage.
//
// The lock of the payload's stages, the stage row and the key's share are held
// as long as the write takes. Who waits for them holds nothing a write waits
// for (a second confirm, a stage, a refusal, a lookup), so no lock cycle runs
// through them.
func SpendPendingWrite(ctx context.Context, pw *PendingWrite, scopes ...string) context.Context {
	return pgxdb.WithOpening(ctx, func(ctx context.Context, tx pgx.Tx) error {
		if err := holdRequestKey(ctx, tx, scopes...); err != nil {
			return fmt.Errorf("pending write: consume: %w", err)
		}
		if _, err := tx.Exec(ctx, stageLockSQL, pw.APIKeyID, pw.PayloadHash); err != nil {
			return fmt.Errorf("pending write: consume: lock: %w", err)
		}
		return consumePendingWrite(ctx, tx, pw)
	})
}

// consumePendingWrite consumes the stage pw in the transaction of its write.
func consumePendingWrite(ctx context.Context, tx pgx.Tx, pw *PendingWrite) error {
	state, err := lockPendingWrite(ctx, tx, pw)
	if err != nil {
		return err
	}
	if state != stageOpen {
		return pw.missed(state)
	}
	return setLockedPendingWrite(ctx, tx, pw, "consumed_at = now()")
}

// stageState is what a stage's row says of it.
type stageState int

const (
	stageGone     stageState = iota // no row: evicted, or its key is gone
	stageOpen                       // neither consumed nor lapsed
	stageExecuted                   // consumed by its write
	stageLapsed                     // expired or refused, and not executed
)

// lockPendingWrite locks the stage's row and reads its state, and its
// consumed_at and expires_at into pw. It waits for whoever writes the row: a confirm that is
// executing the stage, whose end alone says whether it was executed; a re-arm;
// a refusal.
//
// The lock is a statement of its own, before the update that needs it. An
// update of this hypertable that waited for another one of the row changes
// nothing once that commits (as its delete does, pendingWriteKeySQL), and a
// caller would read that as a stage that is gone.
//
// The row is named by id AND created_at, planned with the value of created_at
// (QueryExecModeExec: no prepared statement, so no generic plan): the statement
// then locks the one hourly chunk the stage lies in. Without the time it locked
// every chunk, and the eviction of the oldest one (EvictPendingWrites) would
// wait as long as a confirmed write waits for a lock of its own.
func lockPendingWrite(ctx context.Context, db pgxdb.Rower, pw *PendingWrite) (stageState, error) {
	var lapsed bool
	err := db.QueryRow(ctx, `
		SELECT consumed_at, expires_at, COALESCE(expires_at <= COALESCE(consumed_at, now()), false)
		  FROM context_pending_writes
		 WHERE id = $2::uuid AND created_at = $3
		   AND api_key_id = `+pendingWriteKeySQL+`
		   FOR NO KEY UPDATE`,
		pgx.QueryExecModeExec, pw.APIKeyID, pw.ID, pw.CreatedAt).Scan(&pw.ConsumedAt, &pw.ExpiresAt, &lapsed)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return stageGone, nil
	case err != nil:
		return stageGone, fmt.Errorf("pending write: lock: %w", err)
	case lapsed:
		return stageLapsed, nil
	case pw.ConsumedAt != nil:
		return stageExecuted, nil
	}
	return stageOpen, nil
}

// missed is the error of a stage that is not open.
func (pw *PendingWrite) missed(state stageState) error {
	if state != stageLapsed {
		return ErrPendingWriteNotFound
	}
	return &PendingWriteLapsedError{Refused: !pw.ExpiresAt.After(pw.CreatedAt), ExpiresAt: *pw.ExpiresAt}
}

// setLockedPendingWrite changes the row lockPendingWrite has locked in tx.
func setLockedPendingWrite(ctx context.Context, tx pgx.Tx, pw *PendingWrite, set string) error {
	tag, err := tx.Exec(ctx, `UPDATE context_pending_writes SET `+set+` WHERE id = $1::uuid AND created_at = $2`,
		pgx.QueryExecModeExec, pw.ID, pw.CreatedAt)
	if err == nil && tag.RowsAffected() != 1 {
		err = fmt.Errorf("%d rows of a locked stage changed", tag.RowsAffected())
	}
	if err != nil {
		return fmt.Errorf("pending write: set %s: %w", set, err)
	}
	return nil
}

// PendingWriteMissed is why the looked-up stage pw is not open any more: the
// error LookupPendingWrite answers for such a stage, or nil while it is open.
// It waits for a confirm that is executing the stage.
func PendingWriteMissed(ctx context.Context, pool *pgxpool.Pool, pw *PendingWrite) error {
	now := *pw
	state, err := lockPendingWrite(ctx, pool, &now)
	if err != nil || state == stageOpen {
		return err
	}
	return now.missed(state)
}

// RefusePendingWrite ends a stage whose confirm was refused for a cause in its
// payload or its target: the write rolled back and the stage's consume with
// it, and a stage that stayed open could send the refused statement to the
// database again and again for the one write it paid for. It is not consumed,
// which would say that its write was executed: it expires at the time it was
// created, which no other statement writes and which is past for every
// transaction that can see the row. A stage that is not open any more stays as
// it is. scopes as in SpendPendingWrite.
func RefusePendingWrite(ctx context.Context, pool *pgxpool.Pool, pw *PendingWrite, scopes ...string) error {
	return pgxdb.Write(ctx, pool, pgxdb.At("pending write: refuse"), func(tx pgx.Tx) error {
		if err := holdRequestKey(ctx, tx, scopes...); err != nil {
			return fmt.Errorf("pending write: refuse: %w", err)
		}
		if _, err := tx.Exec(ctx, stageLockSQL, pw.APIKeyID, pw.PayloadHash); err != nil {
			return fmt.Errorf("pending write: refuse: lock: %w", err)
		}
		locked := *pw
		if state, err := lockPendingWrite(ctx, tx, &locked); err != nil || state != stageOpen {
			return err
		}
		return setLockedPendingWrite(ctx, tx, &locked, "expires_at = created_at")
	})
}

// LookupPendingWrite returns the OPEN, non-expired stage for
// (api_key_id, payload_hash) WITHOUT consuming it — the card re-render /
// diagnosis read. Without one it answers why, as far as the key's own rows
// tell it: *PendingWriteLapsedError for a stage that expired or was refused,
// the bare ErrPendingWriteNotFound otherwise (executed, unknown, another
// key's, evicted). It reads rows that are not consumed, which is what the
// partial index idx_pending_open holds.
//
// A stage that has expired is locked before it is called lapsed: a confirm
// that began before may still be writing (lockPendingWrite). When the row
// turns out to be consumed, by that confirm or by a new stage of the payload,
// the lookup starts over; each turn takes another transaction's change.
func LookupPendingWrite(ctx context.Context, pool *pgxpool.Pool, apiKeyID, payloadHash string) (*PendingWrite, error) {
	for {
		pw := PendingWrite{APIKeyID: apiKeyID, PayloadHash: payloadHash}
		var open bool
		err := pool.QueryRow(ctx, `
			SELECT id, scope, op, origin, payload, created_at, expires_at, consumed_at,
			       (expires_at IS NULL OR expires_at > now()) AS open
			  FROM context_pending_writes
			 WHERE api_key_id = $1
			   AND payload_hash = $2
			   AND consumed_at IS NULL
			 ORDER BY open DESC, created_at DESC
			 LIMIT 1`,
			apiKeyID, payloadHash).Scan(&pw.ID, &pw.Scope, &pw.Op, &pw.Origin, &pw.Payload, &pw.CreatedAt, &pw.ExpiresAt, &pw.ConsumedAt, &open)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrPendingWriteNotFound
		}
		if err != nil {
			return nil, fmt.Errorf("pending write: lookup: %w", err)
		}
		if open {
			return &pw, nil
		}
		state, err := lockPendingWrite(ctx, pool, &pw)
		if err != nil {
			return nil, err
		}
		if state == stageGone || state == stageLapsed && pw.ConsumedAt == nil {
			return nil, pw.missed(state)
		}
	}
}

// EvictPendingWrites drops whole hypertable chunks of context_pending_writes
// older than the retention window (writes.confirm_retention, D-W3). Eviction
// is chunk-drop by design (E4): no row-DELETE, no dead-tuple bloat, no
// autovacuum pressure — and it is column-blind, so never-confirmed stages
// (consumed_at IS NULL) age out exactly like consumed ones (D2-M3). A chunk
// is only dropped when its ENTIRE 1h time range is older than the cutoff, so
// fresh stages in the current chunk always survive.
//
// retention <= 0 is the 0-is-off convention (keep forever, D-E3): eviction is
// DECOUPLED from the expiry clock — an expired-but-retained stage merely
// rejects consumes until its chunk ages out.
//
// Returns the number of chunks dropped (0 on a quiet minute — the common case
// at the measured stage rate of ≪ 0.01 QPS).
func EvictPendingWrites(ctx context.Context, pool *pgxpool.Pool, retention time.Duration) (int64, error) {
	if retention <= 0 {
		return 0, nil
	}
	var dropped int64
	err := pool.QueryRow(ctx, `
		SELECT count(*)
		  FROM drop_chunks('context_pending_writes',
		                   older_than => now() - make_interval(secs => $1))`,
		retention.Seconds()).Scan(&dropped)
	if err != nil {
		return 0, fmt.Errorf("pending write: evict chunks: %w", err)
	}
	return dropped, nil
}
