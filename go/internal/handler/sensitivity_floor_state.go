package handler

import (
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
// /health carries it as sensitivity_floor ("ok" | "unreadable"), name-free
// like blocktype_registry, and folds "unreadable" into degraded, as it does
// for a block-type registry on its builtin fallback and a schema contract
// that needs attention: process-internal state under which part of the
// service does not run (the embed arm, the dream loop, the guard verdicts,
// the topic labels, the audit, the daily report, the query path's backfill).
// The container healthcheck reads services.database alone, so degraded
// restarts nothing. /api/status names the keys (sensitivity_floor, server
// admin only) and the settings API the scopes of the caller's view
// (settingView.Refused). A tenant row that did not take effect stops that
// tenant's sends and the passes over every scope; the build logs it and each
// skipped send logs at ERROR or WARN with the scope. It is not part of the
// server-level state here: no generation of a tenant is built for it.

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

// sensitivityFloorHealthValue is the public /health value for the base
// generation.
func sensitivityFloorHealthValue(base *config.Config) string {
	if len(refusedBoundKeys(base)) > 0 {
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

// sensitivityFloorStatus is the /api/status section of the base generation's
// sensitivity bound keys: each key whose _global row did not take effect,
// with its scope (never the value), and whether the generation is that of a
// start that did not read the settings. Omitted when every row took effect.
type sensitivityFloorStatus struct {
	Refused        []refusedRow `json:"refused"`
	SettingsUnread bool         `json:"settings_unread"`
}

// refusedRow names a settings row that did not take effect: key and scope.
type refusedRow struct {
	Key   string `json:"key"`
	Scope string `json:"scope"`
}

// buildSensitivityFloorStatus is the section for the base generation, nil
// when nothing is refused.
func buildSensitivityFloorStatus(base *config.Config) *sensitivityFloorStatus {
	keys := refusedBoundKeys(base)
	if len(keys) == 0 {
		return nil
	}
	st := &sensitivityFloorStatus{SettingsUnread: settings.SettingsUnread(base)}
	for _, key := range keys {
		st.Refused = append(st.Refused, refusedRow{Key: key, Scope: store.GlobalScope})
	}
	return st
}
