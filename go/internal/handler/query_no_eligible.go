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

// heldQuestionLevel says why a question that states no sensitivity (requested)
// counts as credentials although no setting says so: a generation on which
// pool.default_query_sensitivity is refused holds credentials in its place
// (config.MergeMax, issue #750). "" where the level is the request's or the
// setting's.
func heldQuestionLevel(cfg *config.Config, requested string) string {
	switch {
	case requested != "" || !cfg.RowRefused(defaultQuerySensKey):
		return ""
	case settings.SettingsUnread(cfg):
		return "the settings were not read at start: a question counts as credentials until a reload reads them"
	default:
		return "a settings row on " + defaultQuerySensKey + " does not take effect: a question counts as credentials until it is fixed"
	}
}
