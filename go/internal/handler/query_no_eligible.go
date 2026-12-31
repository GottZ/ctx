package handler

import (
	"net/http"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/config"
	"github.com/GottZ/ctx/internal/settings"
)

// defaultQuerySensKey is the registry key of
// config.PoolConfig.DefaultQuerySensitivity.
const defaultQuerySensKey = "pool.default_query_sensitivity"

// writeNoEligibleBackend answers a query for which a chain came up empty, at
// the embed step and at the synthesis: role and required sensitivity are
// tenant-own information, the per-backend exclusion reasons (trust, gaming,
// disabled) are topology disclosure and stay in slog/admin. held is
// heldQuestionLevel, and where there is one it is the error's text: the level
// comes from no request and no setting then, and nothing else said so (issue
// #750: a start without settings answered `500 embedding failed`).
func writeNoEligibleBackend(w http.ResponseWriter, e *backends.ErrNoEligibleBackend, held string) {
	body := map[string]any{
		"success": false, "error_code": "no_eligible_backend",
		"role": e.Role, "required_sensitivity": string(e.Required),
	}
	if held != "" {
		body["error"] = held + ", and no " + e.Role + " backend takes that level"
	}
	writeJSON(w, http.StatusServiceUnavailable, body)
}

// questionLevel is the level a question is handled at before its text is
// scanned: pool.default_query_sensitivity, or the level its request names
// (requested) in place of that default. The request's level goes below the
// caller's tenant's default and never below the key's _global value, whatever
// key asks: _global is the operator's lower bound (config.MergeMax). ok is
// false where requested is not a level.
func questionLevel(cfg *config.Config, requested string) (level backends.Sensitivity, ok bool) {
	if requested == "" {
		return cfg.Pool.DefaultQuerySensitivity, true
	}
	if level = backends.Sensitivity(requested); !backends.ValidSensitivity(level) {
		return "", false
	}
	return backends.MaxSensitivity(level, cfg.GlobalSensitivity(defaultQuerySensKey)), true
}

// heldQuestionLevel says why a question counts as credentials (level, before
// its text is scanned) although neither its request (stated) nor a setting
// says so: a generation on which pool.default_query_sensitivity is refused
// holds credentials in its place (config.MergeMax, issue #750). "" where the
// level is the request's or the setting's, also where the _global value makes
// it credentials beside a refused row of the tenant: no repair of that row
// lowers it.
func heldQuestionLevel(cfg *config.Config, level backends.Sensitivity, stated string) string {
	switch {
	case !cfg.RowRefused(defaultQuerySensKey) || level != backends.SensCredentials || stated == string(level):
		return ""
	case !cfg.GlobalRowRefused(defaultQuerySensKey) && cfg.GlobalSensitivity(defaultQuerySensKey) == backends.SensCredentials:
		return ""
	case settings.SettingsUnread(cfg):
		return "the settings were not read at start: a question counts as credentials until a reload reads them"
	default:
		return "a settings row on " + defaultQuerySensKey + " does not take effect: a question counts as credentials until it is fixed"
	}
}
