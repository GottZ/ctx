package settings

import (
	"context"
	"encoding/json"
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

// The floor of the tenant that owns a scope (issues #253, #747, #750).
//
// A tenant's settings are rows at its scopes: a tenant admin writes at its
// key's home scope (the handler's mutationScope), so a tenant whose keys have
// different home scopes keeps rows at several of its scopes, and the
// configuration the background resolves for it (its first owned scope, the
// _global base for the default tenant) need not hold any of them. For the
// keys that only raise a level, pool.scope_sensitivity_floor and
// pool.llm_audit_min_sensitivity, a tenant's value is therefore the strictest
// of the configuration's and of every other row the tenant keeps on the key
// at one of its scopes. The query path (the embed backfill and the annotation
// of its candidates, handler.backfillFloor) and the background (the embed
// arm, the dream loop and its inline backfill, the guard verdicts, the
// sensitivity audit) read it here, so both apply one rule.
//
// A row's value is read from the generation config.Store builds for the
// row's scope (base rows plus that scope's rows, the one a request of a key
// with that home scope gets): one generation per scope that holds a row,
// cached, and dropped by the settings listener on a write at that scope. A
// generation that does not build is an error, never the base's value in its
// place (ErrOwnerConfigFallback): the caller then sends nothing on that floor.
// So is a generation that builds while a row on the key it was built from did
// not take effect (config.Config.RowRefused, issue #758: an unknown level, a
// value that is not a scalar), the base's included: its value is not the
// row's, and read as is it would count as no floor. A row counts for the
// scopes of its own tenant only, and the fold takes the higher level, so
// nothing here lowers what the caller started from.
//
// The _global value is a lower bound for every scope (issue #750, the owner's
// decision of 2026-12-19), for both keys. The rule lives in the generation:
// config.Build raises a tenant generation's value by the _global value, per
// scope for the floor (config.MergeMax), so the configuration and every row
// generation read here already hold it, and so does every reader of a
// generation that does not come here. The fold states it once more for the
// scopes it answers for, from the base generation it reads anyway: its
// answer does not depend on the overlay that built a generation, nor on a
// settings reload between that build and this read.
//
// A tenant's row counts as it is stored too (ownerFold.now): the statements
// that find the rows read their values, and until the notification of a write
// is through (another instance, a listener that lost its connection) the cached
// generation is the one from before it. So a row that is committed raises from
// the next read on, and one that is lowered or gone from its notification on.

// ScopeFloorKey is the registry key of config.PoolConfig.ScopeSensitivityFloor
// (pinned by TestTenantFloorKeysAreTheRegistryKeys).
const ScopeFloorKey = "pool.scope_sensitivity_floor"

// AuditMinKey is the registry key of config.PoolConfig.LLMAuditMinSensitivity
// (pinned by TestTenantFloorKeysAreTheRegistryKeys).
const AuditMinKey = "pool.llm_audit_min_sensitivity"

// ErrOwnerConfigFallback: config.Store answered with its fallback, the base
// generation, for a configuration that has a row of its own on the key: the
// overlay's build failed or declined, and the base's value is not the
// owner's. The store says so from the call that returned the generation
// (SnapshotForTenantResolved); a base read at another time cannot tell, a
// settings reload in between makes the fallback a different base.
var ErrOwnerConfigFallback = errors.New("owner floor: an owner's configuration is not the one its rows set")

// RefusedRow is the error for a generation g, read for scope, on which a
// settings row on key did not take effect (config.Config.RowRefused, issue
// #758): ErrOwnerConfigFallback, since the value is not the one the settings
// hold. nil when every row on key took effect. A caller that applies key as
// a floor from a generation it reads itself checks it the way the fold does,
// and sends nothing on that floor when it is not nil.
//
// In the generation of a start that did not read the settings
// (SettingsUnread) the key is refused without a row, and the error says so
// instead of naming one: it is what a skipped send logs and what the audit
// stores as last_error.
func RefusedRow(g *config.Config, scope, key string) error {
	if !g.RowRefused(key) {
		return nil
	}
	if SettingsUnread(g) {
		return fmt.Errorf("%w (%s): the settings were not read at start, so the value of %s is not known", ErrOwnerConfigFallback, scope, key)
	}
	return fmt.Errorf("%w (%s): a settings row on %s did not take effect", ErrOwnerConfigFallback, scope, key)
}

// Generations is where the fold reads a configuration from: config.Store
// (handler.ConfigStore and the scheduler's store both are one). The scopes it
// is asked for come from context_settings and context_tenant_scopes, never
// from a request.
type Generations interface {
	SnapshotForTenantResolved(ctx context.Context, tenantScope string) (*config.Config, bool)
}

// KeyFloor returns from, the scope floor of the configuration a request runs
// on, raised by every floor row that binds the key the request runs for,
// whatever scope a row names (issue #750, rule 1 of the owner's decision of
// 2026-12-21): the rows at the scopes of tenantID, the tenant the key is bound
// to, and the row at each of homes, the scopes whose configuration the request
// runs on. A floor is a statement of the tenant and not of one key, so a row
// its admin wrote at one home scope holds for its keys homed elsewhere, also
// for a scope another tenant shares with it. It binds the tenant's keys alone:
// what the scope's owner sets holds for everyone and is OwnerFloor's, which
// every caller folds in on top (it answers for given scopes, this for the
// key), so the stricter of the two holds and neither lowers the other.
//
// from is not enough for the rows at homes either: config.Store answers a
// request whose generation did not build with the base and does not say so. Each
// row is read as the owners' are, from the generation of its scope, with the
// same errors: one that did not build, one ctx did not wait for, and one on
// which the row did not take effect (RefusedRow) leave no floor to apply.
//
// One statement (store.TenantSettingRows: the tenant's scopes and an array
// search on the unique index of the rows), whatever number of scopes the key
// reads, and config.Store's cached generations, one per scope that holds a
// row. Without a tenant and without a home nothing is read.
func KeyFloor(ctx context.Context, db pgxdb.Querier, gens Generations, from config.ScopeFloor, tenantID string, homes ...string) (config.ScopeFloor, error) {
	r := newOwnerFold(ctx, gens, ScopeFloorKey, from)
	homes = slices.DeleteFunc(slices.Clone(homes), func(s string) bool { return s == "" || strings.HasPrefix(s, "_") })
	if tenantID == "" && len(homes) == 0 {
		return r.out, nil
	}
	rows, err := store.TenantSettingRows(ctx, db, ScopeFloorKey, tenantID, homes...)
	if err != nil {
		return nil, fmt.Errorf("key floor: %w", err)
	}
	for _, row := range rows {
		if row.Scope == store.GlobalScope {
			continue // the lower bound every generation holds, and OwnerFloor's
		}
		f, err := r.floorOf(row.Scope, true)
		if err != nil {
			return nil, err
		}
		now, err := r.now(row.Scope, row.Value)
		if err != nil {
			return nil, err
		}
		for _, floor := range []config.ScopeFloor{f, now.(config.ScopeFloor)} {
			for s, level := range floor {
				r.fold(s, level)
			}
		}
	}
	return r.out, nil
}

// OwnerFloor returns from raised, per scope of scopes, by the floor the tenant
// that owns the scope sets: its configuration's floor (a configuration without
// a row of its own on the key inherits the base's) and the floor of every
// other row the tenant keeps on the key (foldOtherRows). The base's floor
// holds for every scope, owned or not, as the lower bound (issue #750). One
// statement (store.ScopeOwnerConfigs) and config.Store's cached generations,
// one per scope that holds a row.
//
// ctx bounds the statement and the wait for a generation that has to be
// built; the build itself runs on config.Store's own context and is cached
// for the next caller. An error (the statement, a generation that did not
// build, ctx ended first) leaves the caller no floor to apply.
func OwnerFloor(ctx context.Context, db pgxdb.Querier, gens Generations, from config.ScopeFloor, scopes []string) (config.ScopeFloor, error) {
	r := newOwnerFold(ctx, gens, ScopeFloorKey, from)
	if err := r.foldScopes(db, scopes); err != nil {
		return nil, err
	}
	return r.out, nil
}

// OwnerFloorEveryScope is OwnerFloor for a pick that reaches every scope (the
// query path's backfill with the background arm off, the background's
// tenant-less pass): the floor of each configuration with a row of its own
// for the scopes its tenant owns, the floor of every other row for the scopes
// of its tenant (foldRowsBesideTheConfigs), and the base's floor for every
// scope, the lower bound of each (issue #750). One statement for the rows on
// the key, one for the configurations among them, one for the tenants of the
// other rows (only when there is such a row).
func OwnerFloorEveryScope(ctx context.Context, db *pgxpool.Pool, gens Generations, from config.ScopeFloor) (config.ScopeFloor, error) {
	r := newOwnerFold(ctx, gens, ScopeFloorKey, from)
	if err := r.foldEveryScope(db); err != nil {
		return nil, err
	}
	return r.out, nil
}

// OwnerAuditMin returns from raised by the pool.llm_audit_min_sensitivity of
// the tenant that owns scope: the higher of its configuration's value and the
// value of every other row the tenant keeps on the key, by the rule of
// OwnerFloor. The base's value holds for every scope, owned or not, as the
// lower bound (issue #750: the key is config.MergeMax, so every generation
// already holds it; the fold states it once more from the base it reads, as
// OwnerFloor does). One statement and the cached generations of the scopes
// that hold a row.
//
// A row that did not take effect is an error as for the scope floor
// (RefusedRow): at the base, at the configuration (the base for a
// configuration without a row of its own) and at every other row.
func OwnerAuditMin(ctx context.Context, db pgxdb.Querier, gens Generations, from backends.Sensitivity, scope string) (backends.Sensitivity, error) {
	owners, err := store.ScopeOwnerConfigs(ctx, db, AuditMinKey, []string{scope})
	if err != nil {
		return "", fmt.Errorf("owner audit floor: %w", err)
	}
	r := newOwnerFold(ctx, gens, AuditMinKey, nil)
	base, err := r.generation(store.GlobalScope, false)
	if err != nil {
		return "", err
	}
	level := backends.MaxSensitivity(from, base.Pool.LLMAuditMinSensitivity)
	owner, ok := owners[scope]
	if !ok {
		return level, nil
	}
	g, err := r.generation(owner.ConfigScope, slices.Contains(owner.RowScopes, owner.ConfigScope))
	if err != nil {
		return "", err
	}
	level = backends.MaxSensitivity(level, g.Pool.LLMAuditMinSensitivity)
	err = r.eachOtherRow(owner, func(g *config.Config) {
		level = backends.MaxSensitivity(level, g.Pool.LLMAuditMinSensitivity)
	})
	if err != nil {
		return "", err
	}
	for i, rowScope := range owner.RowScopes {
		now, err := r.now(rowScope, owner.Values[i])
		if err != nil {
			return "", err
		}
		level = backends.MaxSensitivity(level, backends.Sensitivity(now.(string)))
	}
	return level, nil
}

// ownerFold is one resolution of key: the generations read so far, by scope,
// and the fold of their floors into what the caller started from.
type ownerFold struct {
	ctx  context.Context
	gens Generations
	key  string
	seen map[string]*config.Config
	rows map[string]any // the values of the rows read (now), by scope
	out  config.ScopeFloor
}

func newOwnerFold(ctx context.Context, gens Generations, key string, from config.ScopeFloor) *ownerFold {
	out := maps.Clone(from)
	if out == nil {
		out = config.ScopeFloor{}
	}
	return &ownerFold{ctx: ctx, gens: gens, key: key, seen: map[string]*config.Config{}, rows: map[string]any{}, out: out}
}

// now is the value of the row on the key at scope as a statement of this fold
// read it (rowValue): what the row's generation holds once its notification is
// through. One that cannot be read is an error, as in a generation built from
// it.
func (r *ownerFold) now(scope string, raw json.RawMessage) (any, error) {
	if v, ok := r.rows[scope]; ok {
		return v, nil
	}
	v, ok := rowValue(r.key, store.SettingOverride{Key: r.key, Scope: scope, Value: raw})
	if !ok {
		return nil, fmt.Errorf("%w (%s): a settings row on %s cannot be read", ErrOwnerConfigFallback, scope, r.key)
	}
	r.rows[scope] = v
	return v, nil
}

// foldNow folds into scopes the floor of the row at rowScope as it is stored.
func (r *ownerFold) foldNow(rowScope string, raw json.RawMessage, scopes ...string) error {
	now, err := r.now(rowScope, raw)
	if err != nil {
		return err
	}
	for _, s := range scopes {
		if level, ok := now.(config.ScopeFloor)[s]; ok {
			r.fold(s, level)
		}
	}
	return nil
}

// generation is the configuration at configScope. hasRow says the
// configuration has a row of its own on the key, so it must not resolve to
// config.Store's fallback to the base generation (ErrOwnerConfigFallback),
// nor to the base because the wait for its build ended with r.ctx. The base
// answering for _global is not a fallback: it is that configuration. A
// configuration without a row of its own on the key inherits the base's
// value, which the base generation holds: it is read there, without building
// the tenant's generation. Either way a generation on which a row of the key
// did not take effect is an error (RefusedRow, issue #758).
func (r *ownerFold) generation(configScope string, hasRow bool) (*config.Config, error) {
	if g, ok := r.seen[configScope]; ok {
		return g, nil
	}
	if !hasRow || configScope == store.GlobalScope {
		// The base generation: config.Store answers the reserved _global
		// scope with it at once, without a build.
		base, _ := r.gens.SnapshotForTenantResolved(r.ctx, store.GlobalScope)
		if err := RefusedRow(base, store.GlobalScope, r.key); err != nil {
			return nil, err
		}
		r.seen[configScope] = base
		return base, nil
	}
	snap, resolved := r.gens.SnapshotForTenantResolved(r.ctx, configScope)
	if err := r.ctx.Err(); err != nil && !resolved {
		return nil, fmt.Errorf("owner floor: the wait for %s's configuration ended: %w", configScope, err)
	}
	if !resolved {
		return nil, fmt.Errorf("%w (%s): it did not build", ErrOwnerConfigFallback, configScope)
	}
	if err := RefusedRow(snap, configScope, r.key); err != nil {
		return nil, err
	}
	r.seen[configScope] = snap
	return snap, nil
}

// floorOf is the scope floor of the configuration at configScope (generation).
func (r *ownerFold) floorOf(configScope string, hasRow bool) (config.ScopeFloor, error) {
	g, err := r.generation(configScope, hasRow)
	if err != nil {
		return nil, err
	}
	return g.Pool.ScopeSensitivityFloor, nil
}

// fold raises the floor of scope to level where level is higher.
func (r *ownerFold) fold(scope string, level backends.Sensitivity) {
	if mine, ok := r.out[scope]; ok {
		level = backends.MaxSensitivity(mine, level)
	}
	r.out[scope] = level
}

// foldScopes folds the owners' floors of scopes (OwnerFloor).
func (r *ownerFold) foldScopes(db pgxdb.Querier, scopes []string) error {
	scopes = slices.Clone(scopes)
	slices.Sort(scopes)
	scopes = slices.Compact(scopes)
	if len(scopes) == 0 {
		return nil
	}
	owners, err := store.ScopeOwnerConfigs(r.ctx, db, ScopeFloorKey, scopes)
	if err != nil {
		return fmt.Errorf("owner floor: %w", err)
	}
	baseFloor, err := r.floorOf(store.GlobalScope, false)
	if err != nil {
		return err
	}
	for _, s := range scopes {
		// The lower bound: the base's floor holds for s whatever its owner's
		// rows say (issue #750).
		if level, ok := baseFloor[s]; ok {
			r.fold(s, level)
		}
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
		for i, rowScope := range owner.RowScopes {
			if err := r.foldNow(rowScope, owner.Values[i], s); err != nil {
				return err
			}
		}
	}
	return nil
}

// eachOtherRow calls visit with the generation of every scope other than its
// configuration scope at which owner keeps a row on the key, in scope order.
// A generation that does not build ends the walk with its error: a row whose
// value cannot be read is never skipped.
func (r *ownerFold) eachOtherRow(owner store.ScopeOwnerConfig, visit func(*config.Config)) error {
	for _, rowScope := range owner.RowScopes {
		if rowScope == owner.ConfigScope {
			continue
		}
		g, err := r.generation(rowScope, true)
		if err != nil {
			return err
		}
		visit(g)
	}
	return nil
}

// foldOtherRows folds into scope the floor of every row the tenant that owns
// scope keeps on the key at a scope other than its configuration scope (the
// configuration's own floor is folded by the caller).
func (r *ownerFold) foldOtherRows(scope string, owner store.ScopeOwnerConfig) error {
	return r.eachOtherRow(owner, func(g *config.Config) {
		if level, ok := g.Pool.ScopeSensitivityFloor[scope]; ok {
			r.fold(scope, level)
		}
	})
}

// foldEveryScope folds the owners' floors of every scope
// (OwnerFloorEveryScope).
func (r *ownerFold) foldEveryScope(db *pgxpool.Pool) error {
	rows, err := store.ScopedSettingRows(r.ctx, db, []string{ScopeFloorKey})
	if err != nil {
		return fmt.Errorf("owner floor: settings rows: %w", err)
	}
	rowScopes := make([]string, len(rows))
	values := make(map[string]json.RawMessage, len(rows))
	for i, row := range rows {
		rowScopes[i], values[row.Scope] = row.Scope, row.Value
	}
	owned, err := store.ConfigScopeOwnedScopes(r.ctx, db, rowScopes)
	if err != nil {
		return fmt.Errorf("owner floor: %w", err)
	}
	// The scopes whose owner's configuration has a floor row of its own:
	// that configuration's floor raises the base's for them. Up to issue
	// #750 it replaced the base's, so a tenant row could lower a scope the
	// operator floored, or drop it by leaving it out.
	for configScope, scopes := range owned {
		f, err := r.floorOf(configScope, true)
		if err != nil {
			return err
		}
		for _, s := range scopes {
			if level, ok := f[s]; ok {
				r.fold(s, level)
			}
		}
		if err := r.foldNow(configScope, values[configScope], scopes...); err != nil {
			return err
		}
	}
	if err := r.foldRowsBesideTheConfigs(db, rowScopes, values, owned); err != nil {
		return err
	}
	// The lower bound for every scope (issue #750).
	baseFloor, err := r.floorOf(store.GlobalScope, false)
	if err != nil {
		return err
	}
	for s, level := range baseFloor {
		r.fold(s, level)
	}
	return nil
}

// foldRowsBesideTheConfigs is foldOtherRows for foldEveryScope, which
// reaches every scope: of rowScopes, the scopes holding a row on the key,
// every one that is not a configuration scope in configs (the configuration
// scopes with a row, to the scopes their tenants own) folds its floor into
// the scopes its tenant owns. That is a row at another scope than the first
// of a tenant, and any row at a scope of the default tenant (whose
// configuration is _global). A row at a scope no tenant owns raises nothing.
// One statement, only when there is such a row.
func (r *ownerFold) foldRowsBesideTheConfigs(db pgxdb.Querier, rowScopes []string, values map[string]json.RawMessage, configs map[string][]string) error {
	var others []string
	for _, s := range rowScopes {
		if _, ok := configs[s]; !ok {
			others = append(others, s)
		}
	}
	if len(others) == 0 {
		return nil
	}
	owned, err := store.TenantScopesOf(r.ctx, db, others)
	if err != nil {
		return fmt.Errorf("owner floor: %w", err)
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
		if err := r.foldNow(rowScope, values[rowScope], scopes...); err != nil {
			return err
		}
	}
	return nil
}
