package settings

import (
	"context"
	"maps"
	"slices"
	"strings"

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
//   - ScopeFloorKey (OwnerFloor, OwnerFloorEveryScope, issue #750);
//   - AuditMinKey (OwnerAuditMin, issue #750);
//   - OptOutKey: true at one scope stops the call archive for the tenant
//     (callarchive/record, optedOutSQL, issue #677).
//
// So the settings API shows the rows of the tenant on them, names the ones
// that keep a written value from holding, lets the tenant's owner and a
// server-admin address one by its scope, and refuses a write at a home scope
// another tenant owns (handler.SettingsHandler.level).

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

// beyondHomeKeys are the settings of which a row at a scope counts for more
// than the requests of the keys homed there without holding for the whole
// tenant (tenantWideKeys):
//
//   - the configuration of a tenant's first scope is the one its background
//     runs with (events.backgroundTenantFor): the scopes the dream, the guard's
//     verdicts and the digest read, the scope the daily report, the digest and
//     the sensitivity audit work at, the back-off of the dream, and whether its
//     calls about credentials are stored with their bodies;
//   - webhook.rate_limit counts for the deliveries to the projects of the
//     scope, which carry no key;
//   - pool.default_query_sensitivity counts for the model API's requests of the
//     consumers at the scope as well, whose model keys have no home.
//
// They are on the list for every scope of a tenant: which one is its first
// changes with its scopes, and a row waits there until it is.
// TestBeyondHomeKeysAreTheOnesReadBeyondTheHome holds the list to the readers.
var beyondHomeKeys = []string{
	"scheduler.read_scopes", "scheduler.home_scope", "tenant.devmode",
	"dream.backoff_mode", "dream.backoff_factor", "dream.backoff_grace",
	"dream.backoff_cap", "dream.backoff_min", "dream.backoff_inert_offset",
	"webhook.rate_limit", "pool.default_query_sensitivity",
}

// BeyondHome reports whether a row on key at a scope counts for more than the
// requests of the keys homed there: a key of another tenant homed there neither
// writes nor removes it (handler.SettingsHandler.ownTenantRow).
func BeyondHome(key string) bool { return TenantWide(key) || slices.Contains(beyondHomeKeys, key) }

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
	// changed it.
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
// floors, over every scope of the tenant, and the statement of the call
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
	floor, err := OwnerFloor(ctx, pool, gens, c.Pool.ScopeSensitivityFloor, scopes)
	if err == nil && !maps.Equal(floor, c.Pool.ScopeSensitivityFloor) {
		v.Config = c.WithValue(key, floor, config.SourceTenant)
	}
	return v, err
}

// rowValue is the value of a row on one of the two floors; ok is false when it
// is none this binary reads.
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
	source := v.Config.Source(OptOutKey)
	switch {
	case tenant:
		source = config.SourceTenant
	case global:
		source = config.SourceSettings
	}
	v.Config = v.Config.WithValue(OptOutKey, tenant || global, source)
	return v
}
