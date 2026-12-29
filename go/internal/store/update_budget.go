package store

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"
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
func (u blockUpdate) charge(ctx context.Context, tx pgx.Tx, budget *WriteBudget) (bool, error) {
	if budget == nil {
		return false, nil
	}
	var changed bool
	err := tx.QueryRow(ctx, fmt.Sprintf(
		`SELECT %s FROM context_blocks WHERE %s FOR NO KEY UPDATE`, u.changedSQL(), u.rowSQL()), u.args...).Scan(&changed)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil // the statement finds no row either
	}
	if err != nil {
		return false, fmt.Errorf("store: update block: compare: %w", err)
	}
	return changed, nil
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

// followUp bounds what is done for a write after its outcome is settled, whether
// or not its client is still there: the handlers' followUpTimeout.
const followUp = 10 * time.Second

// BookRefusedWrites books the writes that the refusal err rolled back on the
// write budget of the key, as intents without a block (review of PR #804).
// Most refusals fall before the statement and cost the key nothing. Some only
// the written row can give, or an item of a batch after others were written,
// and the versions written have cost their pages and their WAL by then: a key
// repeated such a request past its budget (30 updates of 1 MB onto a taken
// title: 32 MB of WAL, at a limit of 5). A fault of the server's books nothing,
// and neither does a request whose client left before the commit: a batch cut
// off at an item answers with a *BatchItemError as a refused one does, and
// booked the items it had written, of which nothing was stored.
//
// A read of the identity's holder before the statement would keep the taken
// title free of charge, but it runs for every update that names a title, while
// the row is held, and the planner serves it from idx_trgm_title_gist, whose
// scan grows with the corpus (ProvenanceClaimed has the numbers).
//
// A failed booking is logged, never the caller's: the refusal stands.
func BookRefusedWrites(ctx context.Context, pool *pgxpool.Pool, apiKeyID string, err error) {
	n := refusedWrites(err)
	if n == 0 || apiKeyID == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), followUp)
	defer cancel()
	if err := pgxdb.Write(ctx, pool, pgxdb.At("store: book refused writes"), func(tx pgx.Tx) error {
		return WriteBudget{APIKeyID: apiKeyID}.book(ctx, tx, nil, n)
	}); err != nil && !errors.Is(err, ErrRequestKeyGone) {
		slog.Error("store: the writes of a refused request are not booked", "error", err, "api_key_id", apiKeyID, "writes", n)
	}
}

// refusedWrites is how many block writes the refusal err rolled back: for a
// batch the items written before it (BatchItemError.wrote) and the refused
// one, where its own statement had written. An error that is no refusal
// (pgxdb.Fault) is none.
func refusedWrites(err error) int {
	if err == nil || pgxdb.Fault(err) {
		return 0
	}
	var item *BatchItemError
	if errors.As(err, &item) {
		return item.wrote + refusedWrites(item.Err)
	}
	// The unique index refuses a taken identity, the RETURNING an issue's
	// milestone, the probe of a moved identity an archived derivative's
	// (guardIdentityMove), the declaration's gates the state of its target.
	var taken *BlockIdentityTakenError
	var supersedes *SupersedesConflictError
	if errors.As(err, &taken) || errors.Is(err, ErrIssueMilestone) || errors.Is(err, errMovedOntoDerivative) ||
		errors.As(err, &supersedes) && supersedes.Kind != SupersedesNotAllowed {
		return 1
	}
	return 0
}
