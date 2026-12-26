package handler

import (
	"context"
	"log/slog"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/config"
	"github.com/GottZ/ctx/internal/settings"
	"github.com/GottZ/ctx/internal/store"
)

// What the operator sees of the sensitivity bound keys of the base
// generation (issue #750, B4 of the check of #762): the four keys whose
// _global value is every tenant's lower bound (config.MergeMaxKeys). When a
// _global row on one of them did not take effect, or the start did not read
// the settings (settings.SettingsUnread), every reader that applies it as a
// floor sends nothing on it, for every tenant, and a default sensitivity
// holds credentials, until the row is fixed or a reload reads the rows.
// Before, the settings API showed the default, a valid tenant write answered
// without a warning and /health stayed ok while the sends stood.
//
// A tenant's row that cannot be read counts as well (tenantFloorRows): it stops
// that tenant's sends and the passes over every scope (the tenant-less pass of
// the embed arm, the re-embed migration, the query path's backfill with the arm
// off), so part of the service does not run for the others either.
//
// /health carries it as sensitivity_floor ("ok" | "unreadable"), name-free
// like blocktype_registry, and folds "unreadable" into degraded, as it does
// for a block-type registry on its builtin fallback and a schema contract
// that needs attention: process-internal state under which part of the
// service does not run (the embed arm, the dream loop, the guard verdicts,
// the topic labels, the audit, the daily report, the query path's backfill).
// The container healthcheck reads services.database alone, so degraded
// restarts nothing. /api/status names the rows (sensitivity_floor, server
// admin only) and the settings API the scopes of the caller's view
// (settingView.Refused).

// Public /health values of sensitivity_floor.
const (
	sensitivityFloorOK         = "ok"
	sensitivityFloorUnreadable = "unreadable"
)

// refusedBoundKeys lists the MergeMax keys on which a settings row of c did
// not take effect (config.Config.RowRefused), in registry order.
func refusedBoundKeys(c *config.Config) []string {
	if c == nil {
		return nil
	}
	var out []string
	for _, key := range config.MergeMaxKeys() {
		if c.RowRefused(key) {
			out = append(out, key)
		}
	}
	return out
}

// tenantFloorRows is what a health round reads of the rows beside _global on
// the sensitivity bound keys (settings.RefusedTenantRows).
type tenantFloorRows struct {
	refused []store.SettingRowRef
	// unread: the rows could not be read, and neither can a send that folds
	// them.
	unread bool
}

func readTenantFloorRows(ctx context.Context, db *pgxpool.Pool) tenantFloorRows {
	refused, err := settings.RefusedTenantRows(ctx, db)
	if err != nil {
		slog.Debug("health check: the tenants' floor rows could not be read", "error", err)
	}
	return tenantFloorRows{refused: refused, unread: err != nil}
}

// sensitivityFloorHealthValue is the public /health value for the base
// generation and the tenants' rows.
func sensitivityFloorHealthValue(base *config.Config, tenants tenantFloorRows) string {
	if len(refusedBoundKeys(base)) > 0 || len(tenants.refused) > 0 || tenants.unread {
		return sensitivityFloorUnreadable
	}
	return sensitivityFloorOK
}

// foldSensitivityFloorStatus folds sensitivity_floor into an already
// computed health aggregate: "unreadable" makes it at least degraded and
// never lowers an existing "unhealthy" (foldSchemaContractStatus's rule).
func foldSensitivityFloorStatus(status, floor string) string {
	if status == "unhealthy" || floor != sensitivityFloorUnreadable {
		return status
	}
	return "degraded"
}

// sensitivityFloorStatus is the /api/status section of the sensitivity bound
// keys: each row that did not take effect, by key and scope (never the value),
// whether the generation is that of a start that did not read the settings, and
// whether the tenants' rows could not be read now. Omitted when every row took
// effect.
type sensitivityFloorStatus struct {
	Refused        []refusedRow `json:"refused"`
	SettingsUnread bool         `json:"settings_unread"`
	RowsUnread     bool         `json:"rows_unread,omitempty"`
}

// refusedRow names a settings row that did not take effect: key and scope. In a
// start that did not read the settings the base generation refuses its keys
// without a row, and they carry no scope.
type refusedRow struct {
	Key   string `json:"key"`
	Scope string `json:"scope,omitempty"`
}

// buildSensitivityFloorStatus is the section for the base generation and the
// tenants' rows, nil when nothing is refused.
func buildSensitivityFloorStatus(base *config.Config, tenants tenantFloorRows) *sensitivityFloorStatus {
	if sensitivityFloorHealthValue(base, tenants) == sensitivityFloorOK {
		return nil
	}
	st := &sensitivityFloorStatus{Refused: []refusedRow{}, SettingsUnread: settings.SettingsUnread(base), RowsUnread: tenants.unread}
	for _, key := range refusedBoundKeys(base) {
		row := refusedRow{Key: key}
		if !st.SettingsUnread {
			row.Scope = store.GlobalScope
		}
		st.Refused = append(st.Refused, row)
	}
	for _, r := range tenants.refused {
		st.Refused = append(st.Refused, refusedRow{Key: r.Key, Scope: r.Scope})
	}
	return st
}
