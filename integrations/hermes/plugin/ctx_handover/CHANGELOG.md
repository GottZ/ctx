# Changelog

## 0.1.8

Follows Hermes v1.1.0. What a handover left out, or could have taken along, on newer versions of Hermes:

- **Cut hook output travels again.** Hermes v1.1.0 saves it beside the long tool results and names it with another
  sentence; the plugin found the file in no folder it knows and left it out without a word. Both forms are read now, on
  every version of Hermes.
- **The originals of shortened tool results travel** (`cache/pruned`). Since v0.23.3 Hermes shortens old tool results in
  the stored conversation and keeps the original only in that folder, so a handover lost them. New too: the full output
  of `execute_code` scripts (`cache/exec`) and of subagents (`cache/delegation`). A receiving machine with 0.1.7 does
  not know these kinds, does not place them and names them in its warnings: update both sides.
- A file the conversation points at in the Hermes home outside the known folders is named under "Not transferred".
- **Credentials:** a hard link to Hermes' `proxy_token` (v1.0.1) or to a `.codex` folder in the Hermes home (v1.1.0) is
  left out like the file itself; `~/.codex` is no destination. The secrets list knows every copy of a `.env`
  (`.env-prod`, `.env_backup`), the history files of all shells and clients (`.*_history`) and `oauth_creds.json`.
- **Calls on another computer** (`device`, v1.0.0) no longer count as files of this one.
- **Goals:** the cap on a goal's turns is what the receiving machine gives its own goals, not 20. A paused goal that
  wakes itself to check on something outside (v1.0.3) is quiet while the session is handed over, and arrives quiet.
- **Hermes' version** is asked of Hermes. v1.0.7, v1.0.8 and v1.1.0 all carry the same package version, so a difference
  in how they repair a history ended a handover with `verify_failed` instead of a warning.
- When the storage interface of Hermes cannot be loaded, the plugin says so instead of falling back to the old session
  class, which would write past it.
- **After a crash:** the job of a dead process, and the step it was in, are taken over at once where the plugin can see
  that the process is gone (same machine and container), not after 60 seconds. A gateway that restarts right away now
  finds its interrupted handover; before, its one clean-up at start looked too early.

Older changes are in the messages of the commits that touch this folder.
