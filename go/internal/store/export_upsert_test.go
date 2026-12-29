package store

import (
	"context"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// UpsertBlockTxForTest runs UpsertBlock's write inside a transaction the test
// holds open (issue #281): the gate in package store_test needs a first create
// of an identity that is written but not yet committed while a second writer's
// pre-read runs, the interleaving UpsertBlock's own transaction cannot be
// paused in. Production never calls it.
func UpsertBlockTxForTest(ctx context.Context, tx pgx.Tx, category, title, content, scope string) (*Block, error) {
	u, err := prepareUpsert(BlockBounds{}, category, title, content, nil, nil, scope, false, SensitivityWrite{}, "", ExtractDates(content))
	if err != nil {
		return nil, err
	}
	return u.exec(ctx, tx)
}

// UpsertDerivedTxForTest is UpsertBlockTxForTest for a derived writer: the
// metadata, the sensitivity intent (the badge) and the type of the write. The
// provenance gate's race test needs a derivative's first create that is
// written but not yet committed while a second writer runs. Production never
// calls it.
func UpsertDerivedTxForTest(ctx context.Context, tx pgx.Tx, category, title, content string, metadata map[string]any, scope string, sens SensitivityWrite, typeName string) (*Block, error) {
	u, err := prepareUpsert(BlockBounds{}, category, title, content, nil, metadata, scope, true, sens, typeName, ExtractDates(content))
	if err != nil {
		return nil, err
	}
	return u.exec(ctx, tx)
}

// UpsertOnConflictForTest is UpsertBlock whose pre-read saw no row, over an
// identity that has one: the INSERT meets it and ends in its conflict branch, as
// it does when another writer created the row between the two. The gate of a new
// row (guardInsertPath) is left out, which would find that row. Production
// never calls it.
func UpsertOnConflictForTest(ctx context.Context, pool *pgxpool.Pool, category, title, content string, tags []string, metadata map[string]any, scope string, scopeExplicit bool, sens SensitivityWrite, typeName string) (*Block, error) {
	u, err := prepareUpsert(BlockBounds{}, category, title, content, tags, metadata, scope, scopeExplicit, sens, typeName, ExtractDates(content))
	if err != nil {
		return nil, err
	}
	var b *Block
	err = pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		b, err = u.write(ctx, tx, u.query, u.args)
		return err
	})
	return b, err
}
