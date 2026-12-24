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
// *PendingWriteLapsedError, which is this error too: since a stage is consumed
// by the transaction of its write and by nothing else (SpendPendingWrite), the
// row still tells that its write never happened. What is left for the bare
// error is a stage whose write was executed, or none of this key's.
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
	ConsumedAt  *time.Time // nil = not executed (SpendPendingWrite)
}

// StagePendingWrite records a staged write and returns the stored row.
// Idempotent per (api_key_id, payload_hash): an OPEN, non-expired row for the
// same key+hash is RE-ARMED (expires_at pushed out) instead of duplicated, so
// an LLM stage-storm collapses to one row. The dedup is app-side via this
// re-arm CTE — a partial unique index cannot exist on the hypertable (unique
// indexes must include the partitioning column, 089 header). The remaining
// concurrent-race duplicate is accepted: same hash = same server-held payload,
// consume picks exactly one row (rejected finding D1-m1).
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
	row := tx.QueryRow(ctx, `
		WITH rearm AS (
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
// The consume is ONE statement: the row transitions consumed_at NULL→now()
// exactly once. A second confirm of the stage waits for the first one's
// transaction at the row and then finds it consumed, or, if the first rolled
// back, consumes it itself. A replayed confirm and an expired stage both yield
// 0 rows, and the write answers ErrPendingWriteNotFound without having written
// (fail-closed; *PendingWriteLapsedError for the stage that expired). The key
// row is read FOR KEY SHARE before the stage is locked (pendingWriteKeySQL): a
// key that is gone consumes nothing, and a consume and the tenant prune are
// ordered.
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
// The stage row and the key's share are held as long as the write takes. Who
// waits for the row holds nothing but its gate and that share (a second
// confirm, a re-arm), so no lock cycle runs through it.
func SpendPendingWrite(ctx context.Context, pw *PendingWrite, scopes ...string) context.Context {
	return pgxdb.WithOpening(ctx, func(ctx context.Context, tx pgx.Tx) error {
		if err := holdRequestKey(ctx, tx, scopes...); err != nil {
			return fmt.Errorf("pending write: consume: %w", err)
		}
		return consumePendingWrite(ctx, tx, pw)
	})
}

// consumePendingWrite consumes the stage pw in the transaction of its write.
//
// It names the row by id AND created_at, and is planned with the value of
// created_at (QueryExecModeExec: no prepared statement, so no generic plan):
// the statement then locks the one hourly chunk the stage lies in. Without the
// time it locked every chunk, and the eviction of the oldest one
// (EvictPendingWrites) would wait as long as a confirmed write waits for a
// lock of its own.
func consumePendingWrite(ctx context.Context, tx pgx.Tx, pw *PendingWrite) error {
	tag, err := tx.Exec(ctx, `
		UPDATE context_pending_writes
		   SET consumed_at = now()
		 WHERE id = $2::uuid AND created_at = $3
		   AND api_key_id = `+pendingWriteKeySQL+`
		   AND consumed_at IS NULL
		   AND (expires_at IS NULL OR expires_at > now())`,
		pgx.QueryExecModeExec, pw.APIKeyID, pw.ID, pw.CreatedAt)
	if err != nil {
		return fmt.Errorf("pending write: consume: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return lapsedPendingWrite(ctx, tx, pw)
	}
	return nil
}

// RefusePendingWrite ends a stage whose confirm was refused for a cause in its
// payload or its target: the write rolled back and the stage's consume with
// it, and a stage that stayed open could send the refused statement to the
// database again and again for the one write it paid for. It is not consumed,
// which would say that its write was executed: it expires at the time it was
// created, which no other statement writes and which is past for every
// transaction that can see the row. A stage that another confirm has consumed
// meanwhile stays consumed. scopes as in SpendPendingWrite.
func RefusePendingWrite(ctx context.Context, pool *pgxpool.Pool, pw *PendingWrite, scopes ...string) error {
	return pgxdb.Write(ctx, pool, pgxdb.At("pending write: refuse"), func(tx pgx.Tx) error {
		if err := holdRequestKey(ctx, tx, scopes...); err != nil {
			return fmt.Errorf("pending write: refuse: %w", err)
		}
		if _, err := tx.Exec(ctx, `
			UPDATE context_pending_writes
			   SET expires_at = created_at
			 WHERE id = $2::uuid AND created_at = $3
			   AND api_key_id = `+pendingWriteKeySQL+`
			   AND consumed_at IS NULL`,
			pgx.QueryExecModeExec, pw.APIKeyID, pw.ID, pw.CreatedAt); err != nil {
			return fmt.Errorf("pending write: refuse: %w", err)
		}
		return nil
	})
}

// LookupPendingWrite returns the newest OPEN, non-expired stage for
// (api_key_id, payload_hash) WITHOUT consuming it — the card re-render /
// diagnosis read. Without one it answers why, as far as the key's own rows
// tell it: *PendingWriteLapsedError for a stage that expired or was refused,
// the bare ErrPendingWriteNotFound otherwise (consumed, unknown, another
// key's, evicted). Only rows that are not consumed are read, which is what the
// partial index idx_pending_open holds.
func LookupPendingWrite(ctx context.Context, pool *pgxpool.Pool, apiKeyID, payloadHash string) (*PendingWrite, error) {
	row := pool.QueryRow(ctx, `
		SELECT id, scope, op, origin, payload, created_at, expires_at, consumed_at,
		       (expires_at IS NULL OR expires_at > now()) AS open
		  FROM context_pending_writes
		 WHERE api_key_id = $1
		   AND payload_hash = $2
		   AND consumed_at IS NULL
		 ORDER BY open DESC, created_at DESC
		 LIMIT 1`,
		apiKeyID, payloadHash)

	pw := PendingWrite{APIKeyID: apiKeyID, PayloadHash: payloadHash}
	var open bool
	err := row.Scan(&pw.ID, &pw.Scope, &pw.Op, &pw.Origin, &pw.Payload, &pw.CreatedAt, &pw.ExpiresAt, &pw.ConsumedAt, &open)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrPendingWriteNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("pending write: lookup: %w", err)
	}
	if !open {
		return nil, lapsedPendingWrite(ctx, pool, &pw)
	}
	return &pw, nil
}

// lapsedPendingWrite says why the stage pw cannot be consumed:
// *PendingWriteLapsedError when it expired or was refused,
// ErrPendingWriteNotFound when it is consumed or gone. It locks the row: a
// confirm that began before the stage expired may still be writing, and only
// its end tells whether the stage was executed.
func lapsedPendingWrite(ctx context.Context, db pgxdb.Rower, pw *PendingWrite) error {
	var expires *time.Time
	var lapsed bool
	err := db.QueryRow(ctx, `
		SELECT expires_at, COALESCE(expires_at <= now(), false)
		  FROM context_pending_writes
		 WHERE id = $1::uuid AND created_at = $2 AND consumed_at IS NULL
		   FOR SHARE`,
		pgx.QueryExecModeExec, pw.ID, pw.CreatedAt).Scan(&expires, &lapsed)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return ErrPendingWriteNotFound
	case err != nil:
		return fmt.Errorf("pending write: lapsed: %w", err)
	case !lapsed:
		return ErrPendingWriteNotFound // open: its key is gone (pendingWriteKeySQL)
	}
	return &PendingWriteLapsedError{Refused: !expires.After(pw.CreatedAt), ExpiresAt: *expires}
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
