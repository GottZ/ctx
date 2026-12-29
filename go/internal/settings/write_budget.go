package settings

import (
	"context"
	"fmt"
	"log/slog"
	"strconv"
	"sync"

	"github.com/GottZ/ctx/internal/config"
	"github.com/GottZ/ctx/internal/pgxdb"
	"github.com/GottZ/ctx/internal/store"
)

// WriteBudgetKey is the registry key of config.QueryConfig.RateLimitWrite
// (pinned by TestTenantFloorKeysAreTheRegistryKeys).
const WriteBudgetKey = "query.rate_limit_write"

// WriteBudget is the write budget of a key: query.rate_limit_write after the
// rule of ReadWriteBudget.
type WriteBudget struct {
	// Limit is the value in effect, 0 = no limit.
	Limit int
	// Source is where Limit comes from: config.SourceTenant for a row at a
	// scope of the tenant or at the key's home scope, config.SourceSettings
	// for the row at _global, else the source of the base generation's value.
	Source string
	// Rows are the rows counted beside the _global one, in scope order.
	Rows []WriteBudgetRow
}

// WriteBudgetRow is a row on WriteBudgetKey: its scope and the limit it sets.
type WriteBudgetRow struct {
	Scope string
	Limit int
}

// budgetRowsUnread are the rows whose value was no limit and was said so, by
// scope and value. Only an edit in SQL writes one (the settings API refuses
// it), and the budget is read on every write.
var budgetRowsUnread sync.Map

// ReadWriteBudget reads the write budget of a key bound to tenantID with the
// home scope homeScope (issue #597, the owner's decision of 2026-12-21:
// settable per tenant, the stricter value wins). It is the strictest of
//
//   - the value of the key's configuration, as for every other setting: the
//     row at homeScope, else the row at _global, else the environment's value
//     or the default (base's, unless base still holds a row at _global that is
//     gone: a reload has yet to follow);
//   - every row at a scope of tenantID.
//
// So the value an owner sets at its home scope holds for the tenant's keys
// with another home scope, those keyset-provision creates among them. A row
// at another scope only tightens, and 0 is no limit, the laxest value
// (config.StricterWriteLimit). The tenant is the one the key is bound to, not
// the owner of its home scope: of the rows of another tenant, in one of
// whose scopes a key is homed, the one at that scope alone counts for it, as
// for its other settings.
//
// The rows are read here, on every call, and are not part of the tenant's
// cached generation (config.Store). What a budget depends on is wider than
// the scope a generation is kept for: the rows at every scope of the tenant
// and the tenant's list of scopes. A scope that gets an owner sends no
// notification, one that changes its owner sends none to the configuration
// cache, and a row renamed or moved to another scope names only what it is
// now (notify_settings_write). A cached budget outlived each of them on every
// instance. Its readers are writes, which read the database for their count
// anyway.
//
// A failed read is an error and no limit: the caller refuses what the budget
// admits (handler.requestWriteLimit) and shows no value. A row whose value
// is no limit does not count, as in the generation of its own scope, and is a
// WARN once per process. With the override layer switched off (EnvDisable) it is base's value
// and nothing is read.
func ReadWriteBudget(ctx context.Context, db pgxdb.Querier, base *config.Config, tenantID, homeScope string) (WriteBudget, error) {
	b := WriteBudget{Limit: base.Query.RateLimitWrite, Source: base.Source(WriteBudgetKey)}
	if Disabled() {
		return b, nil
	}
	rows, err := store.TenantSettingRows(ctx, db, WriteBudgetKey, tenantID, homeScope)
	if err != nil {
		return WriteBudget{}, err
	}
	global, home := -1, -1
	for _, row := range rows {
		n, err := writeLimitOf(row)
		if err != nil {
			if _, said := budgetRowsUnread.LoadOrStore(row.Scope+"="+string(row.Value), true); !said {
				slog.Warn("settings: a write budget row is not read", "key", WriteBudgetKey, "scope", row.Scope, "error", err)
			}
			continue
		}
		if row.Scope == store.GlobalScope {
			global = n
			continue
		}
		if row.Scope == homeScope {
			home = n
		}
		b.Rows = append(b.Rows, WriteBudgetRow{Scope: row.Scope, Limit: n})
	}
	switch {
	case home >= 0:
		b.Limit, b.Source = home, config.SourceTenant
	case global >= 0:
		b.Limit, b.Source = global, config.SourceSettings
	case b.Source == config.SourceSettings:
		env, _ := config.FromEnv()
		b.Limit, b.Source = env.Query.RateLimitWrite, env.Source(WriteBudgetKey)
	}
	for _, row := range b.Rows {
		if n := config.StricterWriteLimit(b.Limit, row.Limit); n != b.Limit {
			b.Limit, b.Source = n, config.SourceTenant
		}
	}
	return b, nil
}

// writeLimitOf is the limit a row on WriteBudgetKey sets. The error names no
// value.
func writeLimitOf(row store.SettingOverride) (int, error) {
	raw, err := ScalarValue(row.Value)
	if err != nil {
		return 0, err
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 0 {
		return 0, fmt.Errorf("not a limit of 0 or more")
	}
	return n, nil
}
