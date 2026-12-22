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
var ErrPendingWriteNotFound = errors.New("store: pending write not found")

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
	ConsumedAt  *time.Time // nil = open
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

// ConsumePendingWrite atomically consumes the newest OPEN, non-expired stage
// for (api_key_id, payload_hash) and returns it for execution. ONE statement:
// the row transitions consumed_at NULL→now() exactly once — a replayed
// confirm, an expired stage, a foreign key or an unknown hash all yield
// 0 rows ⇒ ErrPendingWriteNotFound (fail-closed). The outer guards re-check
// open+unexpired so a race between the selecting subquery and the UPDATE
// rejects instead of double-consuming. The key row is read FOR KEY SHARE
// before the stage is locked (pendingWriteKeySQL): a key that is gone
// consumes nothing, and a consume and the tenant prune are ordered. Cost: one
// primary-key read and one row lock of the key per confirm.
//
// scopes are those the card writes into, as the caller read them: its row's
// and, of a staged batch, its items' (none: a key that lost any scope is
// refused). The request key's gate comes first (holdRequestKey, issue #593):
// the prune's sweep of the stages other keys left for its scopes deletes
// nothing when it waited for a consume of the row (pendingWriteKeySQL), so a
// consume of such a key must end before the key step or not begin.
// ErrRequestKeyGone then: the stage is not consumed, and the prune takes it.
func ConsumePendingWrite(ctx context.Context, pool *pgxpool.Pool, apiKeyID, payloadHash string, scopes ...string) (*PendingWrite, error) {
	var pw *PendingWrite
	if err := pgxdb.Write(ctx, pool, pgxdb.At("pending write: consume"), func(tx pgx.Tx) error {
		if err := holdRequestKey(ctx, tx, scopes...); err != nil {
			return fmt.Errorf("pending write: consume: %w", err)
		}
		var err error
		pw, err = consumePendingWrite(ctx, tx, apiKeyID, payloadHash)
		return err
	}); err != nil {
		return nil, err
	}
	return pw, nil
}

// consumePendingWrite is ConsumePendingWrite's statement.
func consumePendingWrite(ctx context.Context, tx pgx.Tx, apiKeyID, payloadHash string) (*PendingWrite, error) {
	row := tx.QueryRow(ctx, `
		UPDATE context_pending_writes
		   SET consumed_at = now()
		 WHERE id = (SELECT id
		               FROM context_pending_writes
		              WHERE api_key_id = `+pendingWriteKeySQL+`
		                AND payload_hash = $2
		                AND consumed_at IS NULL
		                AND (expires_at IS NULL OR expires_at > now())
		              ORDER BY created_at DESC
		              LIMIT 1)
		   AND consumed_at IS NULL
		   AND (expires_at IS NULL OR expires_at > now())
		RETURNING id, scope, op, origin, payload, created_at, expires_at, consumed_at`,
		apiKeyID, payloadHash)

	pw := PendingWrite{APIKeyID: apiKeyID, PayloadHash: payloadHash}
	err := row.Scan(&pw.ID, &pw.Scope, &pw.Op, &pw.Origin, &pw.Payload, &pw.CreatedAt, &pw.ExpiresAt, &pw.ConsumedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrPendingWriteNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("pending write: consume: %w", err)
	}
	return &pw, nil
}

// LookupPendingWrite returns the newest OPEN, non-expired stage for
// (api_key_id, payload_hash) WITHOUT consuming it — the card re-render /
// diagnosis read. Same fail-closed miss semantics as consume.
func LookupPendingWrite(ctx context.Context, pool *pgxpool.Pool, apiKeyID, payloadHash string) (*PendingWrite, error) {
	row := pool.QueryRow(ctx, `
		SELECT id, scope, op, origin, payload, created_at, expires_at, consumed_at
		  FROM context_pending_writes
		 WHERE api_key_id = $1
		   AND payload_hash = $2
		   AND consumed_at IS NULL
		   AND (expires_at IS NULL OR expires_at > now())
		 ORDER BY created_at DESC
		 LIMIT 1`,
		apiKeyID, payloadHash)

	pw := PendingWrite{APIKeyID: apiKeyID, PayloadHash: payloadHash}
	err := row.Scan(&pw.ID, &pw.Scope, &pw.Op, &pw.Origin, &pw.Payload, &pw.CreatedAt, &pw.ExpiresAt, &pw.ConsumedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrPendingWriteNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("pending write: lookup: %w", err)
	}
	return &pw, nil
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
