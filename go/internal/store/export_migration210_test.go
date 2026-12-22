package store

import (
	"context"

	"github.com/jackc/pgx/v5/pgxpool"
)

// PickClassifySQLForTest, NewestBlobsSQLForTest and MarkStaleSQLForTest are the
// statements production sends, for a plan or cost pin.
const PickClassifySQLForTest = pickClassifySQL

func NewestBlobsSQLForTest(conds string) string { return newestBlobsSQL(conds) }

var MarkStaleSQLForTest = markEmbedExcludedStaleSQL

// EmbedExcludedLeftForTest is the left check of the mark for one scope that
// answered true.
func EmbedExcludedLeftForTest(ctx context.Context, pool *pgxpool.Pool, name, scope string) (bool, error) {
	return embedExcludedLeft(ctx, pool, name, []string{scope}, nil, true)
}
