package store

import (
	"context"

	"github.com/jackc/pgx/v5"
)

// DeleteArchiveOfBlocks is deleteArchiveOfBlocks for a purge of tenant.
func DeleteArchiveOfBlocks(ctx context.Context, tx pgx.Tx, tenant string, ids []string) (int64, error) {
	d, err := newArchiveDeletion(ctx, tx, "purge", tenant, AuditStamp{})
	if err != nil {
		return 0, err
	}
	return deleteArchiveOfBlocks(ctx, tx, d, ids)
}
