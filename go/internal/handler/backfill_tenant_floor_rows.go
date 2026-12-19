package handler

import (
	"context"
	"fmt"

	"github.com/GottZ/ctx/internal/pgxdb"
	"github.com/GottZ/ctx/internal/store"
)

// A tenant's floor is every row it keeps on pool.scope_sensitivity_floor,
// not only the one at its configuration scope. A tenant admin writes a
// setting at its key's home scope (mutationScope), so a tenant whose keys
// have different home scopes can keep floor rows at several of its scopes,
// and the configuration the background resolves for it (its first owned
// scope, _global for the default tenant) need not hold any of them. Read from
// the configuration alone, such a floor held for the keys whose home scope
// holds the row and for no other reader of the scope: not for another key of
// the same tenant, not for a key of another tenant that reads the scope
// through a grant.
//
// The owner fold therefore folds, next to the configuration's floor, the
// floor of every other row the owning tenant keeps on the key, for the scopes
// that tenant owns only (a floor counts for a scope its tenant owns, as
// before). The fold takes the higher level per scope, so two rows that
// disagree hold at the stricter of them, and a row never lowers what the
// configuration or the caller set. A row's floor is read from the generation
// config.Store builds for the row's scope (base rows plus that scope's rows,
// the one a request of a key with that home scope gets): one generation per
// scope that holds a row, cached and dropped by the settings listener on a
// write at that scope, as before. A generation that does not build is an
// error (floorOf), and the request then sends nothing on that floor.

// foldOtherRows folds into scope the floor of every row the tenant that owns
// scope keeps on the key at a scope other than its configuration scope (the
// configuration's own floor is folded by the caller).
func (r *ownerFloors) foldOtherRows(scope string, owner store.ScopeOwnerConfig) error {
	for _, rowScope := range owner.RowScopes {
		if rowScope == owner.ConfigScope {
			continue
		}
		f, err := r.floorOf(rowScope, true)
		if err != nil {
			return err
		}
		if level, ok := f[scope]; ok {
			r.fold(scope, level)
		}
	}
	return nil
}

// foldRowsBesideTheConfigs is foldOtherRows for the arm-off fold, which
// reaches every scope: of rowScopes, the scopes holding a row on the key,
// every one that is not a configuration scope in configs (the configuration
// scopes with a row, to the scopes their tenants own) folds its floor into
// the scopes its tenant owns. That is a row at another scope than the first
// of a tenant, and any row at a scope of the default tenant (whose
// configuration is _global). A row at a scope no tenant owns raises nothing.
// One statement, only when there is such a row.
func (r *ownerFloors) foldRowsBesideTheConfigs(ctx context.Context, db pgxdb.Querier, rowScopes []string, configs map[string][]string) error {
	var others []string
	for _, s := range rowScopes {
		if _, ok := configs[s]; !ok {
			others = append(others, s)
		}
	}
	if len(others) == 0 {
		return nil
	}
	owned, err := store.TenantScopesOf(ctx, db, others)
	if err != nil {
		return fmt.Errorf("backfill floor: %w", err)
	}
	for _, rowScope := range others {
		scopes, ok := owned[rowScope]
		if !ok {
			continue
		}
		f, err := r.floorOf(rowScope, true)
		if err != nil {
			return err
		}
		for _, s := range scopes {
			if level, ok := f[s]; ok {
				r.fold(s, level)
			}
		}
	}
	return nil
}
