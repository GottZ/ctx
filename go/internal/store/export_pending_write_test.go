package store

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/pgxdb"
)

// ConsumePendingWrite confirms the key's open stage of payloadHash with a write
// that writes nothing: the looked-up stage, spent by the transaction of a store
// write (SpendPendingWrite). A hash without an open stage goes the same way
// with a row that does not exist, so the request key's gate still answers
// first.
func ConsumePendingWrite(ctx context.Context, pool *pgxpool.Pool, apiKeyID, payloadHash string, scopes ...string) (*PendingWrite, error) {
	pw, lookupErr := LookupPendingWrite(ctx, pool, apiKeyID, payloadHash)
	if lookupErr != nil {
		pw = &PendingWrite{ID: "00000000-0000-0000-0000-000000000000", APIKeyID: apiKeyID}
	}
	err := pgxdb.Write(SpendPendingWrite(ctx, pw, scopes...), pool, pgxdb.At("pending write: consume"), func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT consumed_at FROM context_pending_writes WHERE id = $1`, pw.ID).Scan(&pw.ConsumedAt)
	})
	if errors.Is(err, ErrPendingWriteNotFound) && lookupErr != nil {
		return nil, lookupErr
	}
	if err != nil {
		return nil, err
	}
	return pw, nil
}
