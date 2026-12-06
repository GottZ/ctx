// Achse 02 C-4: the by-id read of several blocks in one statement — the read
// behind manage `get` with `ids`, which a hook of the Hermes plugin
// ctx_checkpoint makes with up to 16 block ids where it would otherwise make
// one request per id.
package store

import (
	"context"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/blocktype"
)

// GetBlocksOmitting reads the blocks among ids that GetBlockOmitting answers —
// the same visibility (live, and in one of readScopes or among the granted
// block ids), the same columns, metadata redaction and framing — with one
// statement for the whole list: a primary-key probe per id. It answers the
// found blocks by their id (lower case, as the database writes a uuid); an
// unknown id, a block the caller does not see and an archived block are all
// simply absent, so a caller cannot tell them apart. ids are full block ids as
// ResolveBlockID answers them; any other text names no block and is left out
// before the statement, and a list without a block id issues no statement at
// all. The caller bounds the list (manage get: 16).
func GetBlocksOmitting(ctx context.Context, pool *pgxpool.Pool, set *blocktype.Set, ids []string, readScopes []string, grantedBlockIDs []string, omit BlockReadOmit) (map[string]*Block, error) {
	if err := RequireScopes(readScopes); err != nil { // T07 fail-closed (design/01 §5.4)
		return nil, err
	}
	if grantedBlockIDs == nil {
		grantedBlockIDs = []string{} // deterministic '{}'::uuid[], never NULL
	}
	want := make([]string, 0, len(ids))
	for _, id := range ids {
		if IsFullUUID(id) && idIsUUIDText(id) {
			want = append(want, strings.ToLower(id))
		}
	}
	found := make(map[string]*Block, len(want))
	if len(want) == 0 {
		return found, nil
	}
	rows, err := pool.Query(ctx,
		`SELECT `+blockByIDColumns(omit)+`
		 FROM context_blocks
		 WHERE id = ANY($1::uuid[]) AND `+liveVisibleSQL,
		want, readScopes, grantedBlockIDs)
	if err != nil {
		return nil, fmt.Errorf("store: get blocks: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		b, err := scanBlockByID(rows, set)
		if err != nil {
			return nil, fmt.Errorf("store: get blocks scan: %w", err)
		}
		found[b.ID] = b
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: get blocks rows: %w", err)
	}
	return found, nil
}
