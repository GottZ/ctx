package embedmigration

import (
	"context"
	"fmt"

	"github.com/GottZ/ctx/internal/backends"
)

// uncheckedVectorsSQL reads what ClearUncheckedVectors clears, as (block,
// label) pairs. A statement of its own: it takes no lock, PostgreSQL may run
// its scan in parallel, and on a store without such a vector — nearly every
// one — it is the whole cost. That the migration is the only one and that the
// register names no serving model is read in the same snapshot as the vectors:
// a later migration that a confirm took to its end leaves a column in which
// every label is another than this from_model.
const uncheckedVectorsSQL = `
WITH only_one AS (
	SELECT m.from_model FROM context_embed_migrations m
	 WHERE m.id = $1::uuid AND m.status = 'aborted'
	   AND NOT EXISTS (SELECT 1 FROM context_embed_migrations o WHERE o.id <> m.id)
	   AND NOT EXISTS (SELECT 1 FROM context_embed_models WHERE serving)
), own AS (
	SELECT * FROM unnest($2::text[], $3::text[]) AS t(scope, label)
)
SELECT b.id::text, b.embed_model FROM context_blocks b, only_one
 WHERE b.embedding IS NOT NULL AND NOT b.is_archived AND b.embed_model <> only_one.from_model
   AND EXISTS (SELECT 1 FROM context_embed_models r WHERE r.model_key = b.embed_model)
   AND NOT EXISTS (SELECT 1 FROM own WHERE own.scope = b.scope AND own.label = b.embed_model)`

// clearVectorsSQL clears the vectors of the blocks read, as long as they
// still carry the label they were read with, and the backfill memos of the
// blocks: they are pending again with nothing on their books, as after the
// rollback's sweep.
const clearVectorsSQL = `
WITH cleared AS (
	UPDATE context_blocks b SET embedding = NULL, embed_model = NULL
	  FROM unnest($1::uuid[], $2::text[]) AS t(id, label)
	 WHERE b.id = t.id AND b.embed_model = t.label
	RETURNING b.id
), memos AS (
	DELETE FROM context_embed_failures f USING cleared c
	 WHERE f.migration_id IS NULL AND f.block_id = c.id
)
SELECT count(*) FROM cleared`

// ClearUncheckedVectors clears, after the abort of the store's first
// migration (id), the serving vectors of another registered model than
// from_model, and returns how many blocks are pending again for it (issue
// #653, point 5).
//
// A vector write is held to the column's model from the first migration on
// (ServingModel); before it nothing names one, and every model is written. A
// write that looked before the create's commit and commits after the create
// read the labels (checkColumnModel) is seen by neither. While the migration
// runs that is no matter: the block is embedded again with to_model like
// every other. After an abort the column stays from_model's, and the one
// vector of another model stayed in it: a wrong neighbour, and a label for
// which the next create refuses from_model, with no command to embed the
// block again. Ordering the create against the writers instead would hold
// their writes for the length of its label scan.
//
// A write still open when this reads is missed: most commit one statement
// after their check, but the backfill embeds the blocks of a list that failed
// one by one in the transaction that wrote the first of them. Calling this
// again finds such a vector (the abort of an aborted migration does).
//
// It clears what the create would have refused, no more: a label the
// register does not hold stays (an alias of the model), and so does the
// vector of a tenant's scope under the model that an enabled embed row of
// that tenant embeds with — such rows are never held to the column's model.
// It does nothing when the register names the serving model or another
// migration exists. In the first case, and after an earlier migration, the
// writers were held to a model all along; a later migration was created only
// because no such vector was left (checkColumnModel).
func ClearUncheckedVectors(ctx context.Context, q Querier, id string) (int64, error) {
	named, err := ReadServingModel(ctx, q)
	if err != nil || named != "" {
		return 0, err
	}
	scopes, own, err := tenantEmbedLabels(ctx, q)
	if err != nil {
		return 0, err
	}
	rows, err := q.Query(ctx, uncheckedVectorsSQL, id, scopes, own)
	if err != nil {
		return 0, fmt.Errorf("embedmigration: abort: read the vectors of another model: %w", err)
	}
	defer rows.Close()
	var ids, labels []string
	for rows.Next() {
		var block, label string
		if err := rows.Scan(&block, &label); err != nil {
			return 0, fmt.Errorf("embedmigration: abort: read the vectors of another model: %w", err)
		}
		ids, labels = append(ids, block), append(labels, label)
	}
	if err := rows.Err(); err != nil {
		return 0, fmt.Errorf("embedmigration: abort: read the vectors of another model: %w", err)
	}
	rows.Close()
	if len(ids) == 0 {
		return 0, nil
	}
	var n int64
	if err := q.QueryRow(ctx, clearVectorsSQL, ids, labels).Scan(&n); err != nil {
		return 0, fmt.Errorf("embedmigration: abort: clear the vectors of another model: %w", err)
	}
	return n, nil
}

// tenantEmbedLabels is the (scope, model) pairs the enabled embed rows of
// the tenants write their scopes' vectors under, as two parallel lists.
func tenantEmbedLabels(ctx context.Context, q Querier) (scopes, labels []string, err error) {
	roles := []string{backends.RoleEmbed, backends.RoleDreamEmbed}
	rows, err := q.Query(ctx,
		`SELECT name, scope, roles, model_map FROM context_backends WHERE enabled AND scope <> $1 AND roles && $2::text[]`,
		backends.GlobalScope, roles)
	if err != nil {
		return nil, nil, fmt.Errorf("embedmigration: abort: read the tenants' embed rows: %w", err)
	}
	defer rows.Close()
	scopes, labels = []string{}, []string{}
	for rows.Next() {
		var b backends.Backend
		var mm []byte
		if err := rows.Scan(&b.Name, &b.Scope, &b.Roles, &mm); err != nil {
			return nil, nil, fmt.Errorf("embedmigration: abort: read the tenants' embed rows: %w", err)
		}
		if b.ModelMap, err = backends.ReadModelMap(b.Name, mm); err != nil {
			return nil, nil, fmt.Errorf("embedmigration: abort: model_map of the tenant row %q: %w", b.Name, err)
		}
		for _, role := range roles {
			if b.HasRole(role) {
				scopes, labels = append(scopes, b.Scope), append(labels, b.ModelFor(role).Model)
			}
		}
	}
	return scopes, labels, rows.Err()
}
