package main

import (
	"context"
	"log/slog"

	"github.com/GottZ/ctx/internal/config"
	"github.com/GottZ/ctx/internal/pgxdb"
	"github.com/GottZ/ctx/internal/settings"
	"github.com/GottZ/ctx/internal/store"
)

// bootInstallDefaults hands the installation's defaults (dream.enabled:
// migration 192, issue #492; search.leave_out_never_ranked: migration 218,
// issue #342) to the config loader and returns the env layer the boot
// continues with. The env layer cc was parsed before the pool existed, so it
// carries the built-in defaults of these keys; when the database says it was
// installed with one of them on and the environment left that key unset, the
// layer is parsed again — every later generation parses it the same way,
// because config.FromEnv reads the defaults this sets.
//
// Never fatal: a failed read keeps the built-in default, for dream.enabled the
// direction that orders no background chat calls, for
// search.leave_out_never_ranked the one that leaves nothing out, and says so.
func bootInstallDefaults(ctx context.Context, q pgxdb.Rower, cc *config.Config, issues []config.Issue) (*config.Config, []config.Issue) {
	reparse := false
	if on, err := store.LoadDreamInstallDefault(ctx, q); err != nil {
		slog.Warn("config: reading the installation's defaults failed — dream.enabled keeps its built-in default (false) unless CTX_DREAM_ENABLED is set", "error", err)
	} else {
		config.SetDreamInstallDefault(on)
		reparse = on && cc.Source("dream.enabled") == "default"
	}
	if on, err := store.LoadSearchInstallDefault(ctx, q); err != nil {
		slog.Warn("config: reading the installation's defaults failed — search.leave_out_never_ranked keeps its built-in default (false) unless CTX_SEARCH_LEAVE_OUT_NEVER_RANKED or a settings row sets it", "error", err)
	} else {
		config.SetSearchInstallDefault(on)
		reparse = reparse || on && cc.Source(leaveOutNeverRankedKey) == "default"
	}
	if !reparse {
		return cc, issues
	}
	env, envIssues := config.FromEnv()
	return env, append(envIssues, config.Validate(env)...)
}

// dreamFirstRunNotice is what the boot says when Dream runs because the
// installation's default switched it on, not because CTX_DREAM_ENABLED did:
// that Dream is on, what it does with the chat backend, and the two ways to
// slow it or switch it off. Logged on every such boot — the operator who set
// nothing reads it on the first one.
const dreamFirstRunNotice = "dream: on by default on this new installation — it calls the chat model of the backend pool " +
	"(role dream) in the background, one block after another, for as long as ctxd runs; on a metered backend that is " +
	"cost. Slow it with `ctx dream throttle`, stop it until the next restart with `ctx dream off`, " +
	"switch it off for good with CTX_DREAM_ENABLED=false in .env and a restart (docs/operations.md, \"Dream on a new installation\")"

// logDreamInstallDefault logs dreamFirstRunNotice when the effective config
// takes dream.enabled from the installation's default.
func logDreamInstallDefault(c *config.Config) {
	if c.Dream.Enabled && c.Source("dream.enabled") == config.SourceInstall {
		slog.Info(dreamFirstRunNotice)
	}
}

const leaveOutNeverRankedKey = "search.leave_out_never_ranked"

// searchDefaultUnchosenNotice is what the boot says while
// search.leave_out_never_ranked is off and nobody chose that (issue #342): an
// installation of a release before migration 218 keeps the old answer of a text
// search until its operator decides. It names what the key does, the one
// condition, and the command for each of the two choices; either one ends the
// notice.
const searchDefaultUnchosenNotice = "search: search.leave_out_never_ranked is off on this installation, and nobody has chosen that — with it on, " +
	"a text search that names no type leaves out the types query never ranks (checkpoint transcripts among them) and is much faster; " +
	"new installations have it on. It needs the plugin ctx_checkpoint 0.16.0 or later where that plugin is used. " +
	"Switch it on with `ctx settings set search.leave_out_never_ranked true`, or keep it off and end this notice with " +
	"`ctx settings set search.leave_out_never_ranked false` (docs/operations.md, \"Full-text search and the never-ranked types\")"

// logSearchDefaultUnchosen logs searchDefaultUnchosenNotice when the effective
// config has the key off by the built-in default: the environment, a settings
// row and the installation's default all report a source of their own. It says
// nothing where the settings rows are not in c (CTX_SETTINGS_DISABLE=1, a start
// that could not read them, a row the build refused): one of them may hold the
// operator's choice.
func logSearchDefaultUnchosen(c *config.Config) {
	if c.Search.LeaveOutNeverRanked || c.Source(leaveOutNeverRankedKey) != "default" ||
		settings.Disabled() || settings.SettingsUnread(c) || c.RowRefused(leaveOutNeverRankedKey) {
		return
	}
	slog.Info(searchDefaultUnchosenNotice)
}
