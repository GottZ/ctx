package settings

import (
	"context"
	"fmt"
	"log/slog"
	"strconv"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/config"
	"github.com/GottZ/ctx/internal/store"
)

// WriteBudgetKey is the registry key of config.QueryConfig.RateLimitWrite
// (pinned by TestTenantFloorKeysAreTheRegistryKeys).
const WriteBudgetKey = "query.rate_limit_write"

// tenantWriteBudget is the write budget of a tenant (issue #597, the owner's
// decision of 2026-12-21: settable per tenant, the stricter value wins).
//
// A tenant admin's setting is a row at its key's home scope, and a request
// reads the generation of its own key's home scope: a limit the owner lowered
// did not reach the tenant's keys with another home scope, those
// keyset-provision creates among them. cfg, the generation built for
// tenantScope, therefore takes the strictest of its own value and of every
// row the tenant keeps on the key at one of its scopes — the rule of
// the two owner floors (tenant_floor.go). It lives in the generation, so every
// reader of the budget gets it: the write surfaces, the blob budget's
// fallback (config.Config.BlobWriteLimit), whoami.rate_limit_write.
//
// Another scope's row only tightens. cfg's own value is what it was: the row
// at tenantScope, else the _global value; a laxer row elsewhere raises
// neither. 0 is no limit, the laxest value (config.StricterWriteLimit).
//
// cfg is returned as it is when no row is stricter. A row whose value cannot
// be read is a WARN and does not count, as in the generation of its own
// scope. A failed read is an error: the overlay's contract, the store answers
// with the base and tries again on the next access.
//
// With the override layer switched off (EnvDisable) no other scope's row is
// read.
//
// A write of the key at any scope drops every cached tenant generation
// (events.SettingsWriteHandler), so the other scopes' generations follow it.
func tenantWriteBudget(ctx context.Context, pool *pgxpool.Pool, cfg *config.Config, tenantScope string) (*config.Config, error) {
	rows, err := TenantWriteBudgetRows(ctx, pool, tenantScope)
	if err != nil {
		return nil, err
	}
	limit := cfg.Query.RateLimitWrite
	for _, row := range rows {
		limit = config.StricterWriteLimit(limit, row.Limit)
	}
	if limit == cfg.Query.RateLimitWrite {
		return cfg, nil
	}
	return cfg.WithWriteLimit(limit), nil
}

// WriteBudgetRow is a row on WriteBudgetKey: its scope and the limit it sets.
type WriteBudgetRow struct {
	Scope string
	Limit int
}

// TenantWriteBudgetRows are the rows tenantWriteBudget counts for scope: those
// on WriteBudgetKey at the scopes of the tenant that owns scope, the one at
// scope included, in scope order. The settings API names them to the tenant's
// owner and admins, who could not tell otherwise which one holds.
func TenantWriteBudgetRows(ctx context.Context, pool *pgxpool.Pool, scope string) ([]WriteBudgetRow, error) {
	if Disabled() {
		return nil, nil
	}
	rows, err := store.TenantSettingRows(ctx, pool, WriteBudgetKey, scope)
	if err != nil {
		return nil, err
	}
	out := make([]WriteBudgetRow, 0, len(rows))
	for _, row := range rows {
		n, err := writeLimitOf(row)
		if err != nil {
			slog.Warn("settings: a tenant's write budget row is not read", "key", WriteBudgetKey, "scope", row.Scope, "error", err)
			continue
		}
		out = append(out, WriteBudgetRow{Scope: row.Scope, Limit: n})
	}
	return out, nil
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
