package handler

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/auth"
	"github.com/GottZ/ctx/internal/pgxdb"
	"github.com/GottZ/ctx/internal/store"
)

// A single update is a write of the key's budget (query.rate_limit_write)
// on every surface, as a store is and as an update item of a block batch is
// (issue #519). A direct update — manage update, the MCP update tool — spends
// it in its own transaction (store.UpdateBlockBooked): an update that
// changes the row is booked with its commit, one that changes nothing costs
// nothing, one that does not fit writes nothing and answers 429 rate_limit,
// the single store's answer at the budget. A staged update — the MCP update
// tool for a confirm_writes key, the web chat's ctx_update — pays at intent
// in the stage's transaction, as every staged write does (the web chat's
// staged ctx_store too), and its confirm books nothing. This file is the one
// place the rule is applied: to stop booking single updates, the two
// surfaces call store.UpdateBlock and store.StagePendingWrite again.

// updateWriteBudget is the key's write budget of a single update, with the
// limit of requestWriteLimit (0 = no limit: nothing refused, every changing
// update still booked); nil for an identity without a key, which has no
// budget to book on. An error means that the limit could not be read: the
// update is refused.
func updateWriteBudget(ctx context.Context, pool *pgxpool.Pool, cfg ConfigStore, ar *auth.AuthResult) (*store.WriteBudget, error) {
	if ar.ApiKeyID == "" {
		return nil, nil
	}
	limit, err := requestWriteLimit(ctx, pool, cfg, ar)
	if err != nil {
		return nil, err
	}
	return &store.WriteBudget{APIKeyID: ar.ApiKeyID, Limit: limit}, nil
}

// updateBudgetReject is the refusal of an update the budget does not fit
// (*store.WriteBudgetError): the single store's sentence and class; nil for
// any other error.
func updateBudgetReject(err error) *writeReject {
	var over *store.WriteBudgetError
	if !errors.As(err, &over) {
		return nil
	}
	return classRateLimit.reject(fmt.Sprintf("Rate limit exceeded: max %d writes per 60 seconds", over.Limit))
}

// stageWithIntent stages a card and books its write intents in one
// transaction, under the key's budget lock (store.ReserveWriteIntents): no
// card without its booking, no booking without its card, and two stages of
// one key count one after the other. A budget that does not fit stages
// nothing (*store.WriteBudgetError), and one that is used up already sends no
// card (store.CheckWriteIntents, which takes no lock). The stage comes before
// the booking: it takes the request key's gate, the first lock of the
// transaction, and the budget lock is the last (store.StagePendingWriteTx,
// issue #593).
func stageWithIntent(ctx context.Context, pool *pgxpool.Pool, budget *store.WriteBudget, intents int, stage func(pgx.Tx) (*store.PendingWrite, error)) (*store.PendingWrite, error) {
	var pw *store.PendingWrite
	if err := pgxdb.Write(ctx, pool, pgxdb.At("stage write"), func(tx pgx.Tx) error {
		if budget != nil {
			if err := store.CheckWriteIntents(ctx, tx, *budget, intents); err != nil {
				return err
			}
		}
		var err error
		if pw, err = stage(tx); err != nil || budget == nil {
			return err
		}
		return store.ReserveWriteIntents(ctx, tx, *budget, intents)
	}); err != nil {
		return nil, err
	}
	return pw, nil
}
