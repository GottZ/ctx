package store

import (
	"context"

	"github.com/jackc/pgx/v5"
)

// DeleteArchiveOfBlocks is deleteArchiveOfBlocks for a purge of tenant.
func DeleteArchiveOfBlocks(ctx context.Context, tx pgx.Tx, tenant string, ids []string) (int64, error) {
	return deleteArchiveOfBlocks(ctx, tx, newArchiveDeletion("purge", tenant, AuditStamp{}), ids)
}
