package store

import (
	"context"
	"fmt"
	"slices"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/pgxdb"
)

// embedParkedPage is the number of blocks one transaction of SettleEmbedParked
// holds. A fixed bound, not a policy, like BackfillReleaseMaxLimit.
const embedParkedPage = 1000

// unmarkedParkedSQL are the next $2 blocks behind $1 that are parked and not
// marked, in the order of the memos (idx_embed_failures_backfill).
const unmarkedParkedSQL = `SELECT f.block_id FROM context_embed_failures f JOIN context_blocks b ON b.id = f.block_id
	 WHERE f.migration_id IS NULL AND f.next_attempt_at = 'infinity' AND NOT b.embed_parked AND f.block_id > $1
	 ORDER BY f.block_id LIMIT $2`

// markedUnparkedSQL are the blocks marked without a park. It reads
// idx_blocks_embed_parked and nothing while that does not stand.
var markedUnparkedSQL = `SELECT b.id FROM context_blocks b
	 WHERE ` + parkedIndexReady + ` AND b.embed_parked AND NOT EXISTS (SELECT 1 FROM context_embed_failures f
	   WHERE f.block_id = b.id AND f.migration_id IS NULL AND f.next_attempt_at = 'infinity')`

// SettleEmbedParked brings context_blocks.embed_parked to what the memos say and
// returns how many blocks it changed. The triggers of migration 212 keep the
// column from that file on; what is left to do is the blocks parked before it,
// and whatever was written while the triggers did not fire (a restore of the
// data alone with --disable-triggers). A block marked without a park would never
// be embedded again, one parked without the mark is read by every pick. A start
// runs it in the background; it reads the parked blocks once.
//
// Each page takes its blocks and then reads their memos: whoever writes a memo
// holds its block already, or waits for it in the trigger and writes the mark
// after this transaction. A block somebody holds is passed over, and the error
// says that asking again later does the rest.
func SettleEmbedParked(ctx context.Context, pool *pgxpool.Pool) (changed int64, err error) {
	held := 0
	settle := func(ids []uuid.UUID) error {
		return pgxdb.Write(ctx, pool, pgxdb.Stages{}, func(tx pgx.Tx) error {
			rows, err := tx.Query(ctx, `SELECT id FROM context_blocks WHERE id = ANY($1) ORDER BY id FOR NO KEY UPDATE SKIP LOCKED`, ids)
			if err != nil {
				return err
			}
			mine, err := pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
			if err != nil {
				return err
			}
			tag, err := tx.Exec(ctx, `UPDATE context_blocks b SET embed_parked = NOT b.embed_parked
				 WHERE b.id = ANY($1) AND b.embed_parked <> EXISTS (SELECT 1 FROM context_embed_failures f
				   WHERE f.block_id = b.id AND f.migration_id IS NULL AND f.next_attempt_at = 'infinity')`, mine)
			if err != nil {
				return err
			}
			held += len(ids) - len(mine)
			changed += tag.RowsAffected()
			return nil
		})
	}
	for last := uuid.Nil; ; {
		rows, err := pool.Query(ctx, unmarkedParkedSQL, last, embedParkedPage)
		if err != nil {
			return changed, fmt.Errorf("store: the parked blocks without their mark: %w", err)
		}
		ids, err := pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
		if err != nil {
			return changed, fmt.Errorf("store: the parked blocks without their mark: %w", err)
		}
		if len(ids) == 0 {
			break
		}
		if err := settle(ids); err != nil {
			return changed, fmt.Errorf("store: marking parked blocks: %w", err)
		}
		last = ids[len(ids)-1]
	}
	rows, err := pool.Query(ctx, markedUnparkedSQL)
	if err != nil {
		return changed, fmt.Errorf("store: the marked blocks without a park: %w", err)
	}
	stray, err := pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
	if err != nil {
		return changed, fmt.Errorf("store: the marked blocks without a park: %w", err)
	}
	for ids := range slices.Chunk(stray, embedParkedPage) {
		if err := settle(ids); err != nil {
			return changed, fmt.Errorf("store: unmarking blocks: %w", err)
		}
	}
	if held > 0 {
		return changed, fmt.Errorf("store: %d blocks whose embed_parked is not their memo's are held by another transaction", held)
	}
	return changed, nil
}
