package settings

import (
	"context"
	"maps"
	"slices"
	"strings"
	"sync/atomic"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/config"
	"github.com/GottZ/ctx/internal/store"
)

// The settings of which a row at any scope of a tenant holds for the whole
// tenant. A tenant admin writes at its key's home scope, so a tenant whose
// keys have different home scopes keeps rows at several of its scopes. For
// every other setting such a row is the configuration of its own scope. For
// these keys the reader takes every row of the tenant and the strictest one
// holds:
//
//   - WriteBudgetKey (ReadWriteBudget, issue #597);
//   - ScopeFloorKey (KeyFloor, OwnerFloor, OwnerFloorEveryScope, issue #750);
//   - AuditMinKey (OwnerAuditMin, issue #750);
//   - OptOutKey: true at one scope stops the call archive for the tenant
//     (callarchive/record, optedOutSQL, issue #677).
//
// So the settings API shows the rows of the tenant on them, names the ones
// that keep a written value from holding, and lets the tenant's owner and a
// server-admin address one by its scope (handler.SettingsHandler.level).

// OptOutKey is the registry key of config.ArchiveConfig.OptOut (pinned by
// TestTenantFloorKeysAreTheRegistryKeys).
const OptOutKey = "archive.opt_out"

// tenantWideKeys: a reader that counts a tenant's rows on another key adds it
// here (TestTenantWideKeysAreTheOnesReadPerTenant).
var tenantWideKeys = []string{WriteBudgetKey, ScopeFloorKey, AuditMinKey, OptOutKey}

// TenantWide reports whether a row on key at one scope of a tenant holds for
// the whole tenant.
func TenantWide(key string) bool { return slices.Contains(tenantWideKeys, key) }

// TenantWideKeys lists the keys TenantWide reports.
func TenantWideKeys() []string { return slices.Clone(tenantWideKeys) }

// TenantRow is a row on a TenantWide key at a scope: its value as
// config.RenderValue renders the key (int, config.ScopeFloor, bool, or a
// sensitivity's string).
type TenantRow struct {
	Scope string
	Value any
}

// TenantView is what holds on a TenantWide key at a scope.
type TenantView struct {
	// Config is the scope's generation with the value in effect in place of
	// its own; its source is config.SourceTenant where a row of the tenant
	// changed it, or names a scope the tenant does not own on the scope floor.
	Config *config.Config
	// Rows are the rows beside the _global one that were counted, in scope
	// order.
	Rows []TenantRow
	// Unread are the scopes of the rows that did not take effect, in scope
	// order. On the two floors nothing is sent for the tenant while there is
	// one (RefusedRow), and Config holds the scope's own value.
	Unread []string
}

// ReadTenantView reads key, a TenantWide key other than WriteBudgetKey, as it
// holds at scope: c is the scope's generation, tenantID the tenant that owns
// the scope, whose rows count. With an empty tenantID (a scope no tenant owns,
// or a reader that may not see the owner's rows) the row at scope alone is
// read and c's value stays.
//
// The value is the one the readers of the key apply: the folds of the two
// floors, over every scope of the tenant and, on the scope floor, every scope
// a row of the tenant names (KeyFloor), and the statement of the call
// archive's writer. An error (a failed statement, a generation the folds could
// not read) leaves no value to show. The rows count with the override layer
// switched off (EnvDisable) as well: it takes the _global rows out of the
// base, and neither the folds nor the archive's writer ask it about a tenant's.
func ReadTenantView(ctx context.Context, pool *pgxpool.Pool, gens Generations, c *config.Config, key, tenantID, scope string) (TenantView, error) {
	v := TenantView{Config: c}
	rows, err := store.TenantSettingRows(ctx, pool, key, tenantID, scope)
	if err != nil {
		return v, err
	}
	if key == OptOutKey {
		return optOutView(v, rows), nil
	}
	// Every generation refuses the key while the row at _global cannot be read.
	// That is not about the tenant's rows: each one's value alone decides then.
	// With the override layer off the base has no such row, and the generations
	// of the scopes read it all the same.
	base, _ := gens.SnapshotForTenantResolved(ctx, store.GlobalScope)
	globalUnread := base.RowRefused(key) || slices.ContainsFunc(rows, func(row store.SettingOverride) bool {
		_, ok := rowValue(key, row)
		return row.Scope == store.GlobalScope && !ok
	})
	for _, row := range rows {
		if row.Scope == store.GlobalScope {
			continue
		}
		value, ok := rowValue(key, row)
		if ok && !globalUnread {
			// What the folds read: they send nothing when it refused the row. One
			// that does not build is their error.
			g, _ := gens.SnapshotForTenantResolved(ctx, row.Scope)
			ok = !g.RowRefused(key)
		}
		if ok {
			v.Rows = append(v.Rows, TenantRow{Scope: row.Scope, Value: value})
		} else {
			v.Unread = append(v.Unread, row.Scope)
		}
	}
	if tenantID == "" || len(v.Unread) > 0 || globalUnread {
		return v, nil
	}
	if key == AuditMinKey {
		level, err := OwnerAuditMin(ctx, pool, gens, c.Pool.LLMAuditMinSensitivity, scope)
		if err == nil && level != c.Pool.LLMAuditMinSensitivity {
			v.Config = c.WithValue(key, level, config.SourceTenant)
		}
		return v, err
	}
	scopes, err := store.TenantScopes(ctx, pool, tenantID)
	if err != nil {
		return v, err
	}
	// As a request of a key of the tenant homed at scope reads it: what binds
	// the key, a scope another tenant shares included, and what holds for the
	// tenant's own scopes.
	floor, err := KeyFloor(ctx, pool, gens, c.Pool.ScopeSensitivityFloor, tenantID, scope)
	if err != nil {
		return v, err
	}
	floor, err = OwnerFloor(ctx, pool, gens, floor, scopes)
	if err != nil {
		return v, err
	}
	// A level a row sets for a scope of others is in effect whether or not the
	// operator holds a higher one there, and the source must not tell which.
	others := slices.ContainsFunc(v.Rows, func(row TenantRow) bool {
		for s := range row.Value.(config.ScopeFloor) {
			if !slices.Contains(scopes, s) {
				return true
			}
		}
		return false
	})
	if others || !maps.Equal(floor, c.Pool.ScopeSensitivityFloor) {
		v.Config = c.WithValue(key, floor, config.SourceTenant)
	}
	return v, nil
}

// rowValue is the value of a row on key; ok is false when it is none this binary
// reads.
func rowValue(key string, row store.SettingOverride) (value any, ok bool) {
	raw, err := ScalarValue(row.Value)
	if err != nil {
		return nil, false
	}
	if value, err = config.ParseValue(key, raw); err != nil {
		return nil, false
	}
	if level, is := value.(backends.Sensitivity); is {
		return string(level), true
	}
	return value, true
}

// RefusedTenantRows names the rows beside _global on the sensitivity bound keys
// (config.MergeMaxKeys) whose value this binary cannot read: on the two floors
// such a row stops the sends of its tenant and every pass over all scopes
// (RefusedRow), a default sensitivity holds credentials at its scope. Each
// row's value alone decides, as in ReadTenantView; no generation is built for
// it, so a tenant whose rows are withdrawn as a whole (a validation error) is
// not found here.
//
// The anonymous /health asks it, so the values are read and parsed only after a
// write to one of the rows (store.ScopedSettingRowsVersion): any other call is
// one statement over the rows' versions.
func RefusedTenantRows(ctx context.Context, pool *pgxpool.Pool) ([]store.SettingRowRef, error) {
	version, err := store.ScopedSettingRowsVersion(ctx, pool, config.MergeMaxKeys())
	if err != nil {
		return nil, err
	}
	if seen := refusedSeen.Load(); seen != nil && seen.pool == pool && seen.version == version {
		return seen.rows, nil
	}
	rows, err := store.ScopedSettingRows(ctx, pool, config.MergeMaxKeys())
	if err != nil {
		return nil, err
	}
	var out []store.SettingRowRef
	for _, row := range rows {
		if _, ok := rowValue(row.Key, row); !ok {
			out = append(out, store.SettingRowRef{Key: row.Key, Scope: row.Scope})
		}
	}
	// A write between the two reads leaves the older version here, so the next
	// call reads the values again.
	refusedSeen.Store(&refusedRows{pool: pool, version: version, rows: out})
	return out, nil
}

// refusedRows is what RefusedTenantRows found at a version of the rows;
// read-only.
type refusedRows struct {
	pool    *pgxpool.Pool
	version string
	rows    []store.SettingRowRef
}

var refusedSeen atomic.Pointer[refusedRows]

// optOutView is ReadTenantView of OptOutKey over rows, by the rule of the
// call archive's writer (optedOutSQL): the JSON true at _global or at one
// scope of the tenant, and nothing else.
func optOutView(v TenantView, rows []store.SettingOverride) TenantView {
	global, tenant := false, false
	for _, row := range rows {
		on := strings.TrimSpace(string(row.Value)) == "true"
		if row.Scope == store.GlobalScope {
			global = on
			continue
		}
		tenant = tenant || on
		v.Rows = append(v.Rows, TenantRow{Scope: row.Scope, Value: on})
	}
	// The true at _global first: beside it no row of the tenant changes what
	// holds.
	source := v.Config.Source(OptOutKey)
	switch {
	case global:
		source = config.SourceSettings
	case tenant:
		source = config.SourceTenant
	}
	v.Config = v.Config.WithValue(OptOutKey, tenant || global, source)
	return v
}
