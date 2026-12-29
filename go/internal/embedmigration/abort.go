package embedmigration

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/pgxdb"
)

// UncheckedVectors is what ClearUncheckedVectors found and cleared.
type UncheckedVectors struct {
	// Found is the number of vectors to clear at the first look, more where
	// others came in behind it. Left is what is still to clear at the end:
	// counted again after the last slice, Found without the cleared ones where
	// an error ended the run.
	Found, Left int64
	// Cleared is the number of vectors cleared per model label.
	Cleared map[string]int64
}

// Total is the number of vectors cleared.
func (u UncheckedVectors) Total() (n int64) {
	for _, c := range u.Cleared {
		n += c
	}
	return n
}

// ClearUncheckedVectors clears, after the abort of the store's first
// migration (id), the serving vectors of another space than from_model's, and
// returns what it cleared: those blocks are pending again for the backfill
// (issue #653, point 5).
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
// It clears what the create refuses (judgeLabels), and of that no vector a
// tenant writes into its own scope by right (tenantLabels). So it leaves the
// vectors of from_model, of its aliases — proven, or not registered —, of
// archived blocks, and a tenant's own. It does nothing when the register
// names the serving model or another migration exists: in the first case, and
// after an earlier migration, the writers were held to a model all along; a
// later migration was created only because no such vector was left.
//
// The clearing goes in slices of batch blocks (at least 1), each a transaction
// of its own (clearSlice): what a slice cleared stays when a later one fails
// or the server stops, and calling this again goes on from there. A vector
// whose block another write holds is left out and counted in Left. One that a
// write commits after the look for the labels may be in neither count (the
// backfill embeds the blocks of a list that failed one by one, in the
// transaction that wrote the first of them). Calling this again finds both.
func ClearUncheckedVectors(ctx context.Context, db CreateDB, id string, batch int) (UncheckedVectors, error) {
	u := UncheckedVectors{Cleared: map[string]int64{}}
	fromModel, ok, err := onlyMigrationAborted(ctx, db, id)
	if err != nil || !ok {
		return u, err
	}
	// The look takes no lock, and on a store without such a vector — nearly
	// every one — the one scan for the labels is the whole cost.
	stored, _, err := eligibleBlockLabels(ctx, db)
	if err != nil {
		return u, fmt.Errorf("embedmigration: abort: read the labels of the stored vectors: %w", err)
	}
	f, err := readForeign(ctx, db, fromModel, slices.Sorted(maps.Keys(stored)))
	if err != nil || len(f.labels) == 0 {
		return u, err
	}
	if u.Found, err = f.count(ctx, db); err != nil || u.Found == 0 {
		return u, err
	}
	u.Left = u.Found
	for last := (uuid.UUID{}); ; {
		ids, err := f.page(ctx, db, last, batch)
		if err != nil {
			return u, err
		}
		if len(ids) == 0 {
			break
		}
		last = ids[len(ids)-1]
		u.Found = max(u.Found, u.Total()+int64(len(ids)))
		u.Left = u.Found - u.Total()
		ok, err := clearSlice(ctx, db, id, f.labels, ids, &u)
		if err != nil {
			return u, err
		}
		if !ok {
			u.Left = 0
			return u, nil
		}
		u.Left = u.Found - u.Total()
		slog.Info("embedmigration: abort: vectors of another model cleared so far", "migration_id", id, "cleared", u.Total(), "found", u.Found)
	}
	// What is left is judged by the rows as they are now: a tenant's row that
	// was enabled meanwhile keeps its vectors.
	if f, err = readForeign(ctx, db, fromModel, f.labels); err != nil {
		return u, err
	}
	left, err := f.count(ctx, db)
	if err == nil {
		u.Left = left
	}
	return u, err
}

// onlyMigrationAborted reads the from_model of the migration id; ok is false
// when it is not aborted, when it is not the store's only migration, or when
// the register names the serving model.
func onlyMigrationAborted(ctx context.Context, q Querier, id string) (fromModel string, ok bool, err error) {
	named, err := ReadServingModel(ctx, q)
	if err != nil || named != "" {
		return "", false, err
	}
	err = q.QueryRow(ctx, `SELECT m.from_model FROM context_embed_migrations m
		 WHERE m.id = $1::uuid AND m.status = 'aborted'
		   AND NOT EXISTS (SELECT 1 FROM context_embed_migrations o WHERE o.id <> m.id)`, id).Scan(&fromModel)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return "", false, nil
	case err != nil:
		return "", false, fmt.Errorf("embedmigration: abort: read the migration: %w", err)
	}
	return fromModel, true, nil
}

// foreignVectors is the vectors to clear: those of live blocks under labels,
// without the pairs (scopes[i], own[i]) of the tenants.
type foreignVectors struct {
	labels      []string
	scopes, own []string
}

// readForeign judges keys, labels of stored vectors, by the register and the
// backend rows as q reads them.
func readForeign(ctx context.Context, q Querier, fromModel string, keys []string) (foreignVectors, error) {
	l, err := judgeLabels(ctx, q, fromModel, keys)
	if err != nil || len(l.foreign) == 0 {
		return foreignVectors{}, err
	}
	f := foreignVectors{labels: l.foreign}
	f.scopes, f.own, err = l.tenantLabels(ctx, q)
	return f, err
}

// foreignSQL is the predicate of foreignVectors over context_blocks b, with
// its three lists as $1 to $3. The tenants' pairs are a hashed lookup per row,
// not a join: a page stays an ordered walk along the primary key, whatever the
// number of tenants.
const foreignSQL = `b.embedding IS NOT NULL AND NOT b.is_archived AND b.embed_model = ANY($1::text[])
	AND (b.scope, b.embed_model) NOT IN (SELECT t.scope, t.label FROM unnest($2::text[], $3::text[]) AS t(scope, label))`

func (f foreignVectors) count(ctx context.Context, q Querier) (n int64, err error) {
	if err := q.QueryRow(ctx, `SELECT count(*) FROM context_blocks b WHERE `+foreignSQL, f.labels, f.scopes, f.own).Scan(&n); err != nil {
		return 0, fmt.Errorf("embedmigration: abort: count the vectors of another model: %w", err)
	}
	return n, nil
}

// page reads the next batch blocks of f after last, in the order of their ids.
func (f foreignVectors) page(ctx context.Context, q Querier, last uuid.UUID, batch int) ([]uuid.UUID, error) {
	rows, err := q.Query(ctx, `SELECT b.id FROM context_blocks b WHERE b.id > $4 AND `+foreignSQL+` ORDER BY b.id LIMIT $5`,
		f.labels, f.scopes, f.own, last, batch)
	if err != nil {
		return nil, fmt.Errorf("embedmigration: abort: read the vectors of another model: %w", err)
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
	if err != nil {
		return nil, fmt.Errorf("embedmigration: abort: read the vectors of another model: %w", err)
	}
	return ids, nil
}

// clearSliceSQL clears the vectors of the blocks $4 that are still foreign,
// and the backfill memos of those blocks: they are pending again with nothing
// on their books, as after the rollback's sweep. A block another write holds
// is passed over: waiting for it would hold the lock of the slice, and with it
// every backend write, for as long as that write takes.
const clearSliceSQL = `
WITH hit AS MATERIALIZED (
	SELECT b.id, b.embed_model AS label FROM context_blocks b WHERE b.id = ANY($4::uuid[]) AND ` + foreignSQL + `
	   FOR NO KEY UPDATE SKIP LOCKED
), cleared AS (
	UPDATE context_blocks b SET embedding = NULL, embed_model = NULL FROM hit WHERE b.id = hit.id
	RETURNING hit.id, hit.label
), memos AS (
	DELETE FROM context_embed_failures f USING cleared c WHERE f.migration_id IS NULL AND f.block_id = c.id
)
SELECT label, count(*) FROM cleared GROUP BY label`

// clearSlice clears those of the blocks ids whose vector is still to clear,
// in one transaction, and books them in u. ok is false when nothing is to be
// cleared any more: the store has another migration or a named serving model
// by now.
//
// The transaction decides again, under LOCK TABLE context_backends IN SHARE
// ROW EXCLUSIVE MODE, the lock the create, the swap of a confirm and of a
// rollback, the naming of a serving model and the register take: none of them
// commits between this look and the clearing, nor does a write that enables a
// tenant's embed row or proves an alias, and a second abort waits its turn.
// What they committed before is seen: every statement has a snapshot of its
// own, taken after the lock.
func clearSlice(ctx context.Context, db pgxdb.Beginner, id string, labels []string, ids []uuid.UUID, u *UncheckedVectors) (ok bool, err error) {
	cleared := map[string]int64{}
	err = pgxdb.Write(ctx, db, pgxdb.At("embedmigration: abort"), func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SET LOCAL lock_timeout = '5s'`); err != nil {
			return fmt.Errorf("embedmigration: abort: set lock_timeout: %w", err)
		}
		if _, err := tx.Exec(ctx, `LOCK TABLE context_backends IN SHARE ROW EXCLUSIVE MODE`); err != nil {
			return fmt.Errorf("embedmigration: abort: lock context_backends: %w", err)
		}
		fromModel, still, err := onlyMigrationAborted(ctx, tx, id)
		if err != nil || !still {
			return err
		}
		ok = true
		f, err := readForeign(ctx, tx, fromModel, labels)
		if err != nil || len(f.labels) == 0 {
			return err
		}
		rows, err := tx.Query(ctx, clearSliceSQL, f.labels, f.scopes, f.own, ids)
		if err != nil {
			return fmt.Errorf("embedmigration: abort: clear the vectors of another model: %w", err)
		}
		var label string
		var n int64
		if _, err := pgx.ForEachRow(rows, []any{&label, &n}, func() error { cleared[label] = n; return nil }); err != nil {
			return fmt.Errorf("embedmigration: abort: clear the vectors of another model: %w", err)
		}
		return nil
	})
	if err != nil {
		return false, err
	}
	for label, n := range cleared {
		u.Cleared[label] += n
	}
	return ok, nil
}

// tenantLabels is the (scope, label) pairs of the vectors the tenants keep, as
// two parallel lists: the models the enabled embed rows of a tenant write its
// blocks' vectors under — such rows are never held to the column's model —,
// and the labels a proof on one of its rows, enabled or not, measured to be
// from_model; each in every scope whose blocks a row at that place writes
// (ScopesWrittenFrom).
func (l spaceLabels) tenantLabels(ctx context.Context, q Querier) (scopes, labels []string, err error) {
	own := l.proven
	for i := range l.rows {
		r := &l.rows[i]
		if !r.Enabled || r.Scope == backends.GlobalScope {
			continue
		}
		if r.ModelMap, err = backends.ReadModelMap(r.Name, r.modelMap); err != nil {
			return nil, nil, fmt.Errorf("embedmigration: model_map of the tenant row %q: %w", r.Name, err)
		}
		for _, role := range []string{backends.RoleEmbed, backends.RoleDreamEmbed} {
			if r.HasRole(role) {
				if own[r.Scope] == nil {
					own[r.Scope] = map[string]bool{}
				}
				own[r.Scope][r.ModelFor(role).Model] = true
			}
		}
	}
	scopes, labels = []string{}, []string{}
	delete(own, backends.GlobalScope)
	if len(own) == 0 {
		return scopes, labels, nil
	}
	written, err := ScopesWrittenFrom(ctx, q, slices.Collect(maps.Keys(own)))
	if err != nil {
		return nil, nil, err
	}
	for scope, set := range own {
		for label := range set {
			for _, s := range written[scope] {
				scopes, labels = append(scopes, s), append(labels, label)
			}
		}
	}
	return scopes, labels, nil
}

// defaultTenantID is store.DefaultTenantID, which this package cannot import;
// events.TestBackgroundTenantRuleIsTheScopeOwnerRule holds the rule below
// against the scheduler, the default tenant's case included.
const defaultTenantID = "00000000-0000-0000-0000-0000000d3fa0"

// ScopesWrittenFrom is, for each of scopes, the scopes whose blocks an embed
// row homed there writes the vectors of. The backfill of a request picks the
// chain by the block's own scope (handler.backfillPending), so a row writes
// the blocks of its scope. The background arms run once per tenant and pick
// the chain by one scope of it, its first in scope order, for the blocks of
// every scope it owns (events.backgroundTenantFor): a row homed there writes
// them all. The default tenant's background runs under _global and reaches no
// row of a tenant scope.
func ScopesWrittenFrom(ctx context.Context, q Querier, scopes []string) (map[string][]string, error) {
	rows, err := q.Query(ctx, `SELECT s.scope, COALESCE(array_agg(o.scope::text ORDER BY o.scope) FILTER (WHERE o.scope IS NOT NULL), ARRAY[s.scope])
		  FROM unnest($1::text[]) AS s(scope)
		  LEFT JOIN context_tenant_scopes a ON a.scope = s.scope AND a.tenant_id <> $2::uuid
		       AND a.scope = (SELECT min(f.scope) FROM context_tenant_scopes f WHERE f.tenant_id = a.tenant_id)
		  LEFT JOIN context_tenant_scopes o ON o.tenant_id = a.tenant_id
		 GROUP BY s.scope`, scopes, defaultTenantID)
	if err != nil {
		return nil, fmt.Errorf("embedmigration: read the scopes of the tenants: %w", err)
	}
	out := map[string][]string{}
	var scope string
	var written []string
	if _, err := pgx.ForEachRow(rows, []any{&scope, &written}, func() error { out[scope] = slices.Clone(written); return nil }); err != nil {
		return nil, fmt.Errorf("embedmigration: read the scopes of the tenants: %w", err)
	}
	return out, nil
}
