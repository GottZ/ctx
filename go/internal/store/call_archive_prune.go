package store

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5/pgxpool"
)

// pruneCallArchiveSQL deletes up to $2 rows of the call archive (migration
// 204, issue #677) that name a scope of $1 the tenant $3 still owns — the
// pruneScopeDeletes form for a table whose rows name several scopes
// (scopes text[], GIN idx_call_archive_scopes). Keyed by the primary key,
// not by ctid: the table is a hypertable, and a ctid is unique only within
// one chunk, so "ctid IN (…)" would also hit rows of other chunks — rows of
// other tenants.
const pruneCallArchiveSQL = `DELETE FROM context_call_archive WHERE (id, created_at) IN (
 SELECT a.id, a.created_at FROM context_call_archive a
  WHERE a.scopes && $1::text[]
    AND a.scopes && ARRAY(SELECT ts.scope::text FROM context_tenant_scopes ts WHERE ts.tenant_id = $3::uuid AND ts.scope = ANY($1::text[]))
  LIMIT $2)`

// pruneCallArchive drains the call archive's rows that name one of the
// tenant's scopes, in batches (the prune's pass, after the scope-carried
// tables). A row of several tenants goes with the first of them deleted. A
// schema before migration 204 has no archive. The recorder writes a row only
// under the run gate of every tenant it names (callarchive/record), which the
// prune's first step took exclusively, so nothing arrives after this pass;
// the closing rounds sweep it once more anyway (pruneScopeSweeps).
func pruneCallArchive(ctx context.Context, pool *pgxpool.Pool, tenantID string, scopes []string) error {
	have, err := pruneExisting(ctx, pool, []string{"context_call_archive"})
	if err != nil {
		return err
	}
	if !have["context_call_archive"] {
		return nil
	}
	if err := pruneDrain(ctx, pool, pruneCallArchiveSQL, scopes, tenantID); err != nil {
		return fmt.Errorf("store: prune context_call_archive: %w", err)
	}
	return nil
}
