package store

import (
	"context"

	"github.com/jackc/pgx/v5/pgxpool"
)

// LeftOutIndexesForTest are the indexes SettleIndexes builds: name and
// definition.
func LeftOutIndexesForTest() [][2]string {
	out := make([][2]string, len(leftOutIndexes))
	for i, x := range leftOutIndexes {
		out[i] = [2]string{x.name, x.def}
	}
	return out
}

// BlockIdentityDefForTest is the definition of the identity's index.
var BlockIdentityDefForTest = blockIdentity.def

// EmbedParkedPageForTest is the number of blocks one transaction of
// SettleEmbedParked holds.
const EmbedParkedPageForTest = embedParkedPage

// SwapPendingSensIndexForTest is the second half of the replacement of
// idx_embedding_pending_sens: what stands as its successor takes its name.
func SwapPendingSensIndexForTest(ctx context.Context, pool *pgxpool.Pool) error {
	conn, err := pool.Acquire(ctx)
	if err != nil {
		return err
	}
	defer conn.Release()
	next := pendingSensIndex
	next.name += "_new"
	return swapIndex(ctx, conn.Conn(), pendingSensIndex, next)
}
