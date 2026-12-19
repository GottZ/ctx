package handler

import (
	"context"
	"fmt"
	"maps"
	"strings"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/config"
	"github.com/GottZ/ctx/internal/pgxdb"
	"github.com/GottZ/ctx/internal/settings"
	"github.com/GottZ/ctx/internal/store"
)

// backfillFloor is the sensitivity floor the query path's embed backfill
// applies to the blocks it may pick (issue #253): per scope, the higher of
// the floor the caller's configuration sets (callerFloor, today's rule) and
// the floor the configuration of the tenant that OWNS the scope sets. The
// pick is not bound to the caller's tenant (a read scope another tenant
// granted, and with the background arm off the old end of every scope), and
// pool.scope_sensitivity_floor is tenant-overridable: a floor only the owner
// set was not applied, and the owner's block could reach an embed backend
// below it. The background resolves the same floor for the tenant it
// iterates (settings.OwnerFloor over the tenant's scopes, issue #750); this
// is that floor for the request path. The caller's own floor stays in the
// fold so that the change only raises: a block the request did not send
// before it does not send now. The fold is settings.OwnerFloor and
// settings.OwnerFloorEveryScope, one rule for both paths.
//
// A tenant's configuration is the one the background resolves for it: the
// _global base for the default tenant, its first owned scope for any other
// (store.ScopeOwnerConfigs, the rule of events.backgroundTenantFor); a scope
// no tenant owns takes the base's floor. A configuration without a row of its
// own on the key inherits the base's floor. The owner's floor is that
// configuration's and, next to it, the floor of every other row the tenant
// keeps on the key at one of its scopes (settings.OwnerFloor): a tenant admin's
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
// build (settings.ErrOwnerConfigFallback) and one that did not build before
// ctx ended.
//
// ctx bounds the whole resolution, the statements and the wait for an owner's
// configuration (issue #372, part 4): backfillPending passes the request's
// context under its sync budget. A configuration that has to be built is
// built by config.Store on a context of its own and cached, so a wait that
// ends with the budget ends this request's backfill and not the build, and a
// later request finds the configuration built. Only a configuration with a
// floor row of its own is built: one without inherits the base's floor. The
// same holds for the generation of every other scope that holds a floor row.
func (h *QueryHandler) backfillFloor(ctx context.Context, callerFloor config.ScopeFloor, readScopes []string, everyScope bool) (config.ScopeFloor, error) {
	if everyScope {
		return settings.OwnerFloorEveryScope(ctx, h.pool, h.cfg, callerFloor)
	}
	return settings.OwnerFloor(ctx, h.pool, h.cfg, callerFloor, readScopes)
}

// searchCeilingFloor is the floor the sensitivity ceiling of POST /api/search
// judges a block with: per read scope the higher of the floor the caller's
// configuration sets (callerFloor, from the request's snapshot) and the floor
// the tenant that owns the scope sets — backfillFloor's fold over the
// caller's read scopes (settings.OwnerFloor), for the same reason: the read
// scopes are not bound to the caller's tenant, and two keys of one tenant
// with different home scopes can resolve different configurations, so a floor
// only the owner set was not applied and a `public` ceiling answered a block
// the owner had raised. The caller's floor stays in the fold, so the result
// only ever raises. The owner's floor is every floor row the owning tenant
// keeps on the key at one of its scopes, the one of its configuration and the
// one at any other scope. The cost is settings.OwnerFloor's: one statement
// for the owners and the owners' scopes that hold a floor row
// (store.ScopeOwnerConfigs), one for the caller's own row (below), and
// config.Store's cached generations, one per scope that holds a row.
//
// callerScope is the scope the request's snapshot was resolved for
// (RequestTenantScope). config.Store answers a request whose tenant
// generation did not build with the base and does not say so
// (SnapshotForRequest), and the owners' fold cannot put back a floor only the
// caller's configuration sets for a scope its tenant does not own (a scope
// another tenant granted): an owner's rows count for the scopes that owner
// owns only. So when the caller's configuration has a floor row of its own,
// its floor is read again through SnapshotForTenantResolved and folded into
// callerFloor (the higher level per scope: a generation newer than the
// request's snapshot does not lower what the snapshot set), and a generation
// that did not build, or whose build the request's context did not wait for,
// is an error (settings.ErrOwnerConfigFallback, the rule the owners' fold has
// for a configuration with a row). Without such a row the caller inherits the
// base's floor, which callerFloor holds either way.
//
// An error leaves the caller no floor to apply (the caller's or an owner's
// configuration that did not build included); the search with a ceiling then
// answers no page.
func searchCeilingFloor(ctx context.Context, cfg ConfigStore, db pgxdb.Querier, callerScope string, callerFloor config.ScopeFloor, readScopes []string) (config.ScopeFloor, error) {
	from, err := callerRowFloor(ctx, cfg, db, callerScope, callerFloor)
	if err != nil {
		return nil, err
	}
	return settings.OwnerFloor(ctx, db, cfg, from, readScopes)
}

// callerRowFloor is callerFloor, the floor of the request's own
// configuration, with the caller's floor row read again from a generation
// that says it was resolved (searchCeilingFloor's reason, which holds for
// every request path that folds the owners' floors into the caller's): when
// callerScope holds a floor row, its generation is read through
// SnapshotForTenantResolved and its floor folded into callerFloor (the higher
// level per scope), and a generation that did not build, whose build ctx did
// not wait for, or on which the row did not take effect (issue #758) is an
// error. Without such a row callerFloor is returned as it is: the caller
// inherits the base's floor, which the owners' fold reads and checks. One
// statement (store.SettingScopesWithRow, the unique index on key and scope)
// and config.Store's cached generation.
func callerRowFloor(ctx context.Context, cfg ConfigStore, db pgxdb.Querier, callerScope string, callerFloor config.ScopeFloor) (config.ScopeFloor, error) {
	from := maps.Clone(callerFloor)
	if from == nil {
		from = config.ScopeFloor{}
	}
	if callerScope == "" || strings.HasPrefix(callerScope, "_") {
		return from, nil
	}
	withRow, err := store.SettingScopesWithRow(ctx, db, settings.ScopeFloorKey, []string{callerScope})
	if err != nil {
		return nil, fmt.Errorf("caller floor: %w", err)
	}
	if !withRow[callerScope] {
		return from, nil
	}
	snap, resolved := cfg.SnapshotForTenantResolved(ctx, callerScope)
	if err := ctx.Err(); err != nil && !resolved {
		return nil, fmt.Errorf("owner floor: the wait for %s's configuration ended: %w", callerScope, err)
	}
	if !resolved {
		return nil, fmt.Errorf("%w (%s)", settings.ErrOwnerConfigFallback, callerScope)
	}
	// A row there that did not take effect leaves snap's floor short of it
	// (issue #758); the owners' fold does not read it for a scope its tenant
	// does not own, nor at all when no tenant owns callerScope.
	if err := settings.RefusedRow(snap, callerScope, settings.ScopeFloorKey); err != nil {
		return nil, err
	}
	for s, level := range snap.Pool.ScopeSensitivityFloor {
		if mine, ok := from[s]; ok {
			level = backends.MaxSensitivity(mine, level)
		}
		from[s] = level
	}
	return from, nil
}

// callerFloor is the floor of a request's own configuration cfg (its
// SnapshotForRequest), floor, as every request path folds the owners' floors
// into it: the query path (its backfill, the annotation of its candidates and
// the grantee floor), the daily report (dailyFloor) and the web chat's tool
// results and ctx_update card (toolFloor). The owners' fold reads a row for
// the scopes of the row's tenant only, so a row the caller keeps at its home
// scope holds for a scope another tenant granted it, or for any scope when no
// tenant owns the home, in cfg alone. Two ways cfg is short of that row are
// errors, and the caller sends nothing on the floor:
//
//   - a floor row of cfg that did not take effect (config.Config.RowRefused,
//     issue #758);
//   - cfg is config.Store's fallback to the base for a home whose generation
//     did not build, which SnapshotForRequest does not say: callerRowFloor
//     reads the row again, for the scope cfg was resolved for
//     (RequestTenantScope), from a generation that says it was resolved (B1
//     of the check of #760; the rule searchCeilingFloor has since #744).
func callerFloor(ctx context.Context, cs ConfigStore, db pgxdb.Querier, cfg *config.Config, floor config.ScopeFloor) (config.ScopeFloor, error) {
	if err := settings.RefusedRow(cfg, "the request's configuration", settings.ScopeFloorKey); err != nil {
		return nil, err
	}
	return callerRowFloor(ctx, cs, db, RequestTenantScope(ctx), floor)
}

// callerBackfillFloor is backfillFloor for a request whose own floor,
// callerFloor, is cfg's (HandleQuery: the request's generation), read by
// callerFloor first: a floor row of cfg that did not take effect, or a
// fallback to the base in cfg's place, is an error like an owner's, and the
// caller sends nothing on the floor.
func (h *QueryHandler) callerBackfillFloor(ctx context.Context, cfg *config.Config, floor config.ScopeFloor, readScopes []string, everyScope bool) (config.ScopeFloor, error) {
	from, err := callerFloor(ctx, h.cfg, h.pool, cfg, floor)
	if err != nil {
		return nil, err
	}
	return h.backfillFloor(ctx, from, readScopes, everyScope)
}
