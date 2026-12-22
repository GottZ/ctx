package store

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/pgxdb"
)

// UpdateBlockBooked is UpdateBlock for a client's update: an update that
// changes the row is a write of the key's budget (query.rate_limit_write),
// spent inside the update's transaction as a block batch spends it (issue
// #519). The transaction locks the row and compares it with what the update
// writes (changedSQL, the batch's no-op decision); a change of a key whose
// budget is already used up is refused there, before the statement, by a
// count without the lock; otherwise the change is written, then
// the key's budget lock is taken, the window counted (a *WriteBudgetError
// rolls the write back) and one 'write' row naming the block booked with the
// commit — no booking without the write, no write without the booking. An
// update that changes nothing, or finds no row, costs nothing and never takes
// the budget lock; one refused after its statement wrote costs a write
// (BookRefusedWrites). The internal writers (guard, dream, digest, forge sync,
// backfill) do not update through this function.
//
// The budget lock is the last lock of the transaction, as in a batch
// (UpsertBlocks), held from the count to the commit — WriteBudget.spend: a
// writer of the key waits for rows without it, so an update waiting for a
// row another transaction holds keeps no other write of its key waiting
// (review of PR #553), and its holder waits for nothing but its own count
// and booking, so no lock cycle runs through it.
//
// A nil budget books nothing: UpdateBlock.
func UpdateBlockBooked(ctx context.Context, pool *pgxpool.Pool, id string, data UpdateBlockData, writeScopes []string, budget *WriteBudget) (*Block, bool, error) {
	return updateBlock(ctx, pool, id, data, writeScopes, budget)
}

// charge decides, in the update's transaction and before its statement,
// whether the update is a write its budget pays for: the row it would write,
// read with the lock the statement takes, differs from what it writes.
// Without a budget, or for a row the statement will not find, nothing is
// charged. The budget is spent after the statement (WriteBudget.spend).
//
// The same read refuses an identity another live block holds
// (*BlockIdentityTakenError): the unique index would, once the new version of
// the row is written, and the caller paid nothing for it (review of PR #804).
// A holder this read does not see yet still meets the index.
func (u blockUpdate) charge(ctx context.Context, tx pgx.Tx, budget *WriteBudget) (bool, error) {
	if budget == nil {
		return false, nil
	}
	var changed bool
	var holder *string
	err := tx.QueryRow(ctx, fmt.Sprintf(
		`SELECT %s, %s FROM context_blocks WHERE %s FOR NO KEY UPDATE`, u.changedSQL(), u.holderSQL(), u.rowSQL()), u.args...).Scan(&changed, &holder)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil // the statement finds no row either
	}
	if err != nil {
		return false, fmt.Errorf("store: update block: compare: %w", err)
	}
	if holder != nil {
		return false, &BlockIdentityTakenError{ConflictID: *holder}
	}
	return changed, nil
}

// holderSQL is the id of the live block of the write scopes that holds the
// identity the update gives its row, NULL when none does: an equality probe of
// blockIdentityIndex.
func (u blockUpdate) holderSQL() string {
	if !u.identitySent {
		return "NULL::text"
	}
	id := map[string]string{"category": "context_blocks.category", "title": "context_blocks.title", "scope": "context_blocks.scope"}
	for _, a := range u.assign {
		if _, ok := id[a.col]; ok {
			id[a.col] = a.expr
		}
	}
	return fmt.Sprintf(`(SELECT o.id::text FROM context_blocks o
		   WHERE o.category = %s AND o.title = %s AND o.scope = %s AND NOT o.is_archived
		     AND o.id <> context_blocks.id AND o.scope = ANY($%d::text[]) LIMIT 1)`, id["category"], id["title"], id["scope"], u.scopeIdx)
}

// spend is the last step of a transaction that wrote the blocks ids on the
// budget: the key's budget lock, the count — n writes that do not fit are
// refused with *WriteBudgetError, and the transaction rolls its writes back —
// and one booking row per block, which commits with the writes. The lock is
// held from the count to the commit, so two writers of one key count and book
// one after the other, on every ctxd instance; taken last, after every write,
// it never waits while its holder holds a row a waiter for it wants.
func (b WriteBudget) spend(ctx context.Context, tx pgx.Tx, ids []string) error {
	if err := b.reserve(ctx, tx, len(ids)); err != nil {
		return err
	}
	return b.book(ctx, tx, ids, 0)
}

// BookRefusedWrites books the writes that the refusal err rolled back on the
// write budget of the key, as intents without a block (review of PR #804).
// Most refusals fall before the statement and cost the key nothing. Some only
// the written row can give, or an item of a batch after others were written,
// and the versions written have cost their pages and their WAL by then: a key
// repeated such a request past its budget. A fault of the server's books
// nothing.
//
// A failed booking is logged, never the caller's: the refusal stands.
func BookRefusedWrites(ctx context.Context, pool *pgxpool.Pool, apiKeyID string, err error) {
	n := refusedWrites(err)
	if n == 0 || apiKeyID == "" {
		return
	}
	ctx = context.WithoutCancel(ctx)
	if err := pgxdb.Write(ctx, pool, pgxdb.At("store: book refused writes"), func(tx pgx.Tx) error {
		return WriteBudget{APIKeyID: apiKeyID}.book(ctx, tx, nil, n)
	}); err != nil && !errors.Is(err, ErrRequestKeyGone) {
		slog.Error("store: the writes of a refused request are not booked", "error", err, "api_key_id", apiKeyID, "writes", n)
	}
}

// refusedWrites is how many block writes the refusal err rolled back: for a
// batch the items written before it (BatchItemError.wrote) and the refused
// one, where its own statement had written.
func refusedWrites(err error) int {
	var fault *pgconn.PgError
	if err == nil || errors.As(err, &fault) {
		return 0
	}
	var item *BatchItemError
	if errors.As(err, &item) {
		return item.wrote + refusedWrites(item.Err)
	}
	// The unique index refuses a taken identity (its DETAIL in refusedKey; the
	// read before the statement names none), the RETURNING an issue's
	// milestone, the probe of a moved identity an archived derivative's
	// (guardIdentityMove), the declaration's gates the state of its target.
	var taken *BlockIdentityTakenError
	var supersedes *SupersedesConflictError
	if errors.As(err, &taken) && taken.refusedKey != "" || errors.Is(err, ErrIssueMilestone) || errors.Is(err, errMovedOntoDerivative) ||
		errors.As(err, &supersedes) && supersedes.Kind != SupersedesNotAllowed {
		return 1
	}
	return 0
}
