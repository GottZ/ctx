package store

import (
	"context"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/pgxdb"
)

// syncMapAheadPage is the number of mappings one transaction of
// SettleSyncMapAhead writes. A fixed bound, not a policy, like embedParkedPage.
const syncMapAheadPage = 1000

// wrongAheadSQL are the next $2 mappings behind block $1 whose mark is not what
// block and base say (migration 213, context_sync_map_ahead). The key bounds both
// tables: a merge join reads the one it does not bound from its start, so each
// page read every block before it.
const wrongAheadSQL = `SELECT m.block_id FROM context_project_sync_map m JOIN context_blocks b ON b.id = m.block_id
	 WHERE m.block_id > $1 AND b.id > $1 AND m.ahead <> (NOT b.is_archived AND (m.forge_id = 0 OR ` + aheadOfBaseSQL + `))
	 ORDER BY m.block_id LIMIT $2`

// SettleSyncMapAhead brings context_project_sync_map.ahead to what the blocks
// and the bases say and returns how many mappings it changed. The triggers of
// migration 213 keep the column from that file on; what is left to do is the
// mappings from before it, which all say ahead and are read by every push until
// then, and whatever was written while the triggers did not fire. That is why it
// looks for the other direction too: a mapping that is ahead and does not say so
// would never be pushed. A start runs it in the background; it reads every
// mapping once.
//
// It computes no mark itself: a write of the column has the mapping's trigger
// compute it, under the row's lock and from the block as it is by then. A
// mapping somebody holds is passed over, and one whose block somebody holds stays
// at ahead, so this waits for nobody with a page of them in hand, and the error
// says that asking again later does the rest.
func SettleSyncMapAhead(ctx context.Context, pool *pgxpool.Pool) (changed int64, err error) {
	held := int64(0)
	for last := uuid.Nil; ; {
		rows, err := pool.Query(ctx, wrongAheadSQL, last, syncMapAheadPage)
		if err != nil {
			return changed, fmt.Errorf("store: the mappings whose mark is wrong: %w", err)
		}
		ids, err := pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
		if err != nil {
			return changed, fmt.Errorf("store: the mappings whose mark is wrong: %w", err)
		}
		if len(ids) == 0 {
			break
		}
		var n int64
		if err := pool.QueryRow(ctx, `WITH marked AS (UPDATE context_project_sync_map SET ahead = true WHERE block_id = ANY(ARRAY(
				SELECT block_id FROM context_project_sync_map WHERE block_id = ANY($1) ORDER BY block_id FOR NO KEY UPDATE SKIP LOCKED))
			RETURNING old.ahead <> new.ahead AS changed)
			SELECT count(*) FILTER (WHERE changed) FROM marked`, ids).Scan(&n); err != nil {
			return changed, fmt.Errorf("store: marking mappings: %w", err)
		}
		changed += n
		held += int64(len(ids)) - n
		last = ids[len(ids)-1]
	}
	if held > 0 {
		return changed, fmt.Errorf("store: %d mappings whose mark is not what their block says are held by another transaction", held)
	}
	return changed, nil
}

// shareSyncMaps takes the lock of the mappings of blockID's project as a write of
// the block does (trg_block_sync_ahead): shared, and nothing for a block without a
// mapping. A transaction that writes a mapping and its block takes it behind the
// block and before the mapping: the block's trigger would ask for it with the
// mapping in hand, which whoever has the lock alone waits for.
//
// The project row comes before it, FOR KEY SHARE. Such a transaction writes the
// mapping twice, once by the trigger, and at the second write of a row
// PostgreSQL checks its foreign keys again, whatever changed: it would ask for
// the project row with the lock in hand, and a project delete holds that row and
// waits for the lock.
func shareSyncMaps(ctx context.Context, tx pgxdb.Execer, blockID string) error {
	if _, err := tx.Exec(ctx, `WITH held AS (SELECT p.id FROM context_projects p JOIN context_project_sync_map m ON m.project_id = p.id
			WHERE m.block_id = $1::uuid FOR KEY SHARE OF p)
		SELECT pg_advisory_xact_lock_shared(hashtext('ctx:sync-map'), hashtext(id::text)) FROM held`, blockID); err != nil {
		return fmt.Errorf("store: share sync maps: %w", err)
	}
	return nil
}

// lockSyncMaps keeps the writers of the project's blocks away from its mappings
// until the transaction ends. A write of a mapped block takes the block, then
// this lock shared, then the mapping (trg_block_sync_ahead, migration 213), and
// goes on to the next block with all of it in hand; a guard resolution of many
// blocks takes them in the order of its plan. Whoever writes more than one
// mapping of a project would meet it in a deadlock, each with a mapping the
// other waits for, so it takes this lock first: behind the project row, before
// the first mapping, and no block after it. One project per transaction: a write
// of blocks of two projects takes theirs in no order.
func lockSyncMaps(ctx context.Context, tx pgxdb.Execer, projectID string) error {
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext('ctx:sync-map'), hashtext($1::uuid::text))`, projectID); err != nil {
		return fmt.Errorf("store: lock sync maps: %w", err)
	}
	return nil
}
