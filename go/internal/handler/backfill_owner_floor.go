package handler

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/config"
	"github.com/GottZ/ctx/internal/pgxdb"
	"github.com/GottZ/ctx/internal/store"
)

// scopeFloorSettingKey is the registry key of config.PoolConfig's
// ScopeSensitivityFloor (pinned by TestScopeFloorSettingKeyIsTheRegistryKey).
const scopeFloorSettingKey = "pool.scope_sensitivity_floor"

// errOwnerConfigFallback: config.Store answered with its fallback, the base
// generation, for a configuration that has a floor row of its own: the
// overlay's build failed or declined, and the base's floor is not the
// owner's. The store says so from the call that returned the generation
// (SnapshotForTenantResolved); a base read at another time cannot tell, a
// settings reload in between makes the fallback a different base.
var errOwnerConfigFallback = errors.New("backfill floor: an owner's configuration did not build")

// backfillFloor is the sensitivity floor the query path's embed backfill
// applies to the blocks it may pick (issue #253): per scope, the higher of
// the floor the caller's configuration sets (callerFloor, today's rule) and
// the floor the configuration of the tenant that OWNS the scope sets. The
// pick is not bound to the caller's tenant (a read scope another tenant
// granted, and with the background arm off the old end of every scope), and
// pool.scope_sensitivity_floor is tenant-overridable: a floor only the owner
// set was not applied, and the owner's block could reach an embed backend
// below it. The background arm resolves the floor per owner
// (SnapshotForTenant of the iterated tenant); this is the same floor for the
// request path. The caller's own floor stays in the fold so that the change
// only raises: a block the request did not send before it does not send now.
//
// A tenant's configuration is the one the background resolves for it: the
// _global base for the default tenant, its first owned scope for any other
// (store.ScopeOwnerConfigs, the rule of events.backgroundTenantFor); a scope
// no tenant owns takes the base's floor. A configuration without a row of its
// own on the key inherits the base's floor. The owner's floor is that
// configuration's and, next to it, the floor of every other row the tenant
// keeps on the key at one of its scopes (foldOtherRows): a tenant admin's
// write lands at its key's home scope, which need not be the configuration
// scope.
//
// Which scopes are resolved is what the pick can reach. With the background
// arm on (everyScope false) that is readScopes, the caller's read scopes:
// one statement for their owners and the owners' scopes that hold a floor
// row (primary key and tenant index of context_tenant_scopes, unique index on
// key, scope), the size of the key's read scopes plus the owners' row scopes.
// With the arm off (everyScope true) the old end reaches every scope: one
// statement for the settings rows on the key, one for the configurations
// among them and the scopes each of them owns, one for the scopes the tenants
// of the other rows own (only when there is such a row), and the base's
// floor for every scope no configuration with a row covers. A row's floor is
// read for the scopes its tenant owns only, so the cost follows the owners'
// scope lists (each capped by max_scopes), not what a floor map names. The
// snapshots are config.Store's cached generations, one per scope that holds
// a row.
//
// HandleQuery applies the same fold to its candidates before rerank and
// synthesis (annotateSensitivities, issue #372 part 2), over the scopes of
// the candidates (everyScope false): a read scope another tenant granted and
// the scope of a block grant carry the floor their owner set. A candidate of
// a scope the default tenant owns resolves under _global, the base, and
// under the default tenant's rows at its scopes, so a deployment without
// other tenants and without such rows pays the one read of the owners and
// nothing else.
//
// SnapshotForTenantResolved on the request path: the scopes it is called
// with come from the settings table and from context_tenant_scopes, never
// from the request, and only the floor and whether the store fell back to
// the base are read from what it returns (ConfigStore).
//
// An error leaves the caller nothing to apply; backfillPending then skips
// the backfill for the request (fail-closed: no block leaves on a floor that
// could not be read). That includes an owner's configuration that did not
// build (errOwnerConfigFallback) and one that did not build before ctx ended.
//
// ctx bounds the whole resolution, the statements and the wait for an owner's
// configuration (issue #372, part 4): backfillPending passes the request's
// context under its sync budget. A configuration that has to be built is
// built by config.Store on a context of its own and cached, so a wait that
// ends with the budget ends this request's backfill and not the build, and a
// later request finds the configuration built. Only a configuration with a
// floor row of its own is built: one without inherits the base's floor
// (floorOf). The same holds for the generation of every other scope that
// holds a floor row.
func (h *QueryHandler) backfillFloor(ctx context.Context, callerFloor config.ScopeFloor, readScopes []string, everyScope bool) (config.ScopeFloor, error) {
	r := &ownerFloors{cfg: h.cfg, ctx: ctx, floors: map[string]config.ScopeFloor{}, out: maps.Clone(callerFloor)}
	if r.out == nil {
		r.out = config.ScopeFloor{}
	}
	var err error
	if everyScope {
		err = r.foldEveryScope(ctx, h.pool)
	} else {
		err = r.foldReadScopes(ctx, h.pool, readScopes)
	}
	if err != nil {
		return nil, err
	}
	return r.out, nil
}

// ownerFloors is one backfillFloor call: the configurations' floors read so
// far and the fold of them into the caller's.
type ownerFloors struct {
	cfg    ConfigStore
	ctx    context.Context
	floors map[string]config.ScopeFloor
	out    config.ScopeFloor
}

// floorOf is the floor of the configuration at configScope. hasRow says the
// configuration has a floor row of its own, so it must not resolve to
// config.Store's fallback to the base generation (errOwnerConfigFallback),
// nor to the base because the wait for its build ended with r.ctx. The base
// answering for _global is not a fallback: it is that configuration. A
// configuration without a floor row of its own inherits the base's floor,
// which the base generation holds: it is read there, without building the
// tenant's generation on the request path.
func (r *ownerFloors) floorOf(configScope string, hasRow bool) (config.ScopeFloor, error) {
	if f, ok := r.floors[configScope]; ok {
		return f, nil
	}
	if !hasRow || configScope == store.GlobalScope {
		// The base generation: config.Store answers the reserved _global
		// scope with it at once, without a build.
		base, _ := r.cfg.SnapshotForTenantResolved(r.ctx, store.GlobalScope)
		r.floors[configScope] = base.Pool.ScopeSensitivityFloor
		return r.floors[configScope], nil
	}
	snap, resolved := r.cfg.SnapshotForTenantResolved(r.ctx, configScope)
	if err := r.ctx.Err(); err != nil && !resolved {
		return nil, fmt.Errorf("backfill floor: the wait for %s's configuration ended: %w", configScope, err)
	}
	if !resolved {
		return nil, fmt.Errorf("%w (%s)", errOwnerConfigFallback, configScope)
	}
	r.floors[configScope] = snap.Pool.ScopeSensitivityFloor
	return r.floors[configScope], nil
}

// fold raises the floor of scope to level where level is higher.
func (r *ownerFloors) fold(scope string, level backends.Sensitivity) {
	if mine, ok := r.out[scope]; ok {
		level = backends.MaxSensitivity(mine, level)
	}
	r.out[scope] = level
}

// foldReadScopes folds the owners' floors of the caller's read scopes (the
// arm runs, so the pick reaches nothing else).
func (r *ownerFloors) foldReadScopes(ctx context.Context, db pgxdb.Querier, readScopes []string) error {
	scopes := slices.Clone(readScopes)
	slices.Sort(scopes)
	scopes = slices.Compact(scopes)
	if len(scopes) == 0 {
		return nil
	}
	owners, err := store.ScopeOwnerConfigs(ctx, db, scopeFloorSettingKey, scopes)
	if err != nil {
		return fmt.Errorf("backfill floor: %w", err)
	}
	for _, s := range scopes {
		owner, ok := owners[s]
		if !ok {
			owner.ConfigScope = store.GlobalScope
		}
		f, err := r.floorOf(owner.ConfigScope, slices.Contains(owner.RowScopes, owner.ConfigScope))
		if err != nil {
			return err
		}
		if level, ok := f[s]; ok {
			r.fold(s, level)
		}
		if err := r.foldOtherRows(s, owner); err != nil {
			return err
		}
	}
	return nil
}

// foldEveryScope folds the owners' floors of every scope (the arm is off,
// so the old end of the pick reaches every scope): the floor of each
// configuration with a row of its own for the scopes its tenant owns, and
// the base's for every other scope.
func (r *ownerFloors) foldEveryScope(ctx context.Context, db *pgxpool.Pool) error {
	refs, err := store.SettingRowsForKeys(ctx, db, []string{scopeFloorSettingKey})
	if err != nil {
		return fmt.Errorf("backfill floor: settings rows: %w", err)
	}
	var rowScopes []string
	for _, ref := range refs {
		if ref.Scope != store.GlobalScope {
			rowScopes = append(rowScopes, ref.Scope)
		}
	}
	owned, err := store.ConfigScopeOwnedScopes(ctx, db, rowScopes)
	if err != nil {
		return fmt.Errorf("backfill floor: %w", err)
	}
	// The scopes whose owner's configuration has a floor row of its own:
	// that configuration's floor replaces the base's for them.
	covered := map[string]bool{}
	for configScope, scopes := range owned {
		f, err := r.floorOf(configScope, true)
		if err != nil {
			return err
		}
		for _, s := range scopes {
			covered[s] = true
			if level, ok := f[s]; ok {
				r.fold(s, level)
			}
		}
	}
	if err := r.foldRowsBesideTheConfigs(ctx, db, rowScopes, owned); err != nil {
		return err
	}
	baseFloor, err := r.floorOf(store.GlobalScope, false)
	if err != nil {
		return err
	}
	for s, level := range baseFloor {
		if !covered[s] {
			r.fold(s, level)
		}
	}
	return nil
}

// searchCeilingFloor is the floor the sensitivity ceiling of POST /api/search
// judges a block with: per read scope the higher of the floor the caller's
// configuration sets (callerFloor, from the request's snapshot) and the floor
// the configuration of the tenant that owns the scope sets — backfillFloor's
// fold over the caller's read scopes, for the same reason: the read scopes
// are not bound to the caller's tenant, and two keys of one tenant with
// different home scopes can resolve different configurations, so a floor only
// the owner set was not applied and a `public` ceiling answered a block the
// owner had raised. The caller's floor stays in the fold, so the result only
// ever raises. The owner's floor is backfillFloor's: every floor row the
// owning tenant keeps on the key at one of its scopes, the one of its
// configuration and the one at any other scope (store.ScopeOwnerConfigs,
// foldOtherRows). The cost is backfillFloor's for read scopes: one statement
// for the owners and the owners' scopes that hold a floor row, one for the
// caller's own row (below), and config.Store's cached generations, one per
// scope that holds a row.
//
// callerScope is the scope the request's snapshot was resolved for
// (RequestTenantScope). config.Store answers a request whose tenant
// generation did not build with the base and does not say so
// (SnapshotForRequest), and the owners' fold cannot put back a floor only the
// caller's configuration sets for a scope its tenant does not own (a scope
// another tenant granted): an owner's rows count for the scopes that owner
// owns only. So when the
// caller's configuration has a floor row of its own, its floor is read again
// through SnapshotForTenantResolved and folded into callerFloor (the higher
// level per scope: a generation newer than the request's snapshot does not
// lower what the snapshot set), and a generation that did not build is an
// error (floorOf). Without such a row the
// caller inherits the base's floor, which callerFloor holds either way.
//
// An error leaves the caller no floor to apply (the caller's or an owner's
// configuration that did not build included); the search with a ceiling then
// answers no page.
func searchCeilingFloor(ctx context.Context, cfg ConfigStore, db pgxdb.Querier, callerScope string, callerFloor config.ScopeFloor, readScopes []string) (config.ScopeFloor, error) {
	r := &ownerFloors{cfg: cfg, ctx: ctx, floors: map[string]config.ScopeFloor{}}
	var resolved config.ScopeFloor
	if callerScope != "" && !strings.HasPrefix(callerScope, "_") {
		withRow, err := store.SettingScopesWithRow(ctx, db, scopeFloorSettingKey, []string{callerScope})
		if err != nil {
			return nil, fmt.Errorf("backfill floor: %w", err)
		}
		if withRow[callerScope] {
			if resolved, err = r.floorOf(callerScope, true); err != nil {
				return nil, err
			}
		}
	}
	r.out = maps.Clone(callerFloor)
	if r.out == nil {
		r.out = config.ScopeFloor{}
	}
	for s, level := range resolved {
		r.fold(s, level)
	}
	if err := r.foldReadScopes(ctx, db, readScopes); err != nil {
		return nil, err
	}
	return r.out, nil
}
