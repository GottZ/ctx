# Changelog

## 0.1.8

Follows Hermes v1.1.0. What a handover left out, or could have taken along, on newer versions of Hermes:

- **Cut hook output travels again.** Hermes v1.1.0 saves it beside the long tool results and names it with another
  sentence; the plugin found the file in no folder it knows and left it out without a word. Both forms are read now, on
  every version of Hermes.
- **The originals of shortened tool results travel** (`cache/pruned`). Since v0.23.3 Hermes shortens old tool results in
  the stored conversation and keeps the original only in that folder, so a handover lost them. New too: the full output
  of `execute_code` scripts (`cache/exec`) and of subagents, waited for or in the background (`cache/delegation`). A
  receiving machine with 0.1.7 does not know these kinds, does not place them and names them in its warnings: update
  both sides.
- **Files named by another home's path** are found by their name, where the name is unique: `~/cache/…` in Hermes'
  container image, a path inside a sandbox, or the paths of the first machine when a session moves on to a third.
- A file one of Hermes' markers names in a Hermes home that the plugin cannot place is listed under "Not transferred".
- The note says which folder `~/.hermes` in the conversation means, where `~` leads elsewhere on this machine.
- **Credentials under a second name:** a hard link to a credential file was left out only in a folder without git and
  among the untracked files of a repository. It is now left out, and named, also in the folders of Hermes whose files
  travel with a session (`cache/spillover`, `cache/terminal-output` and the others) and when git tracks its name. The
  same check runs once more on the open file, so a link that takes a file's place after the plan does not travel. An
  ordinary file with two names still travels, and so do the images Hermes v1.1.0 itself gives a second name; what the
  check cannot tell apart is left out and named (see *Unredacted* in [Safety](docs/security.md)).
- **Staged files** are judged as they are staged: a private key that was overwritten or deleted after `git add`, and any
  file staged in a repository that has no commit yet, was not looked at.
- **What stays behind is named:** a single file or session file that is refused or gone when it is packed, a file of a
  folder or an untracked one that is over the size limit or unreadable, and in a folder without git one that is no
  regular file. They were missing without a word.
- A session folder that is a link into `~/.ssh`, the Hermes home or another protected place holds no session files.
- **Credentials of newer versions:** Hermes' `proxy_token` (v1.0.1) and a `.codex` folder in the Hermes home (v1.1.0) are
  on the list. The secrets list knows every copy of a `.env` (`.env-prod`, `.env_backup`), the history files of all
  shells and clients (`.*_history`) and `oauth_creds.json`.
- **Calls on another computer** (`device`, v1.0.0) no longer count as files of this one.
- **Goals:** the cap on a goal's turns is what the receiving machine gives its own goals, not 20. A paused goal that
  wakes itself to check on something outside (v1.0.3) is quiet while the session is handed over, and arrives quiet.
- **Hermes' version** is asked of Hermes. v1.0.7, v1.0.8 and v1.1.0 all carry the same package version, so a difference
  in how they repair a history ended a handover with `verify_failed` instead of a warning.
- When the storage interface of Hermes cannot be loaded, the plugin says so instead of falling back to the old session
  class, which would write past it.
- **After a crash:** the job of a dead process, and the step it was in, are taken over at once where the plugin can see
  that the process is gone (Linux, same PID namespace; not after `docker restart`), not after 60 seconds. A gateway that
  restarts right away now finds its interrupted handover; before, its one clean-up at start looked too early. A git that
  outlives its killed process keeps the step until it ends, and a `/handover resume` typed while the clean-up is at work
  runs after it instead of being lost.
- Restart the gateway after the update, as always: a gateway that still runs 0.1.7 beside a terminal with 0.1.8 does not
  record who runs a step, and the terminal could start a planning step a second time.

Older changes are in the messages of the commits that touch this folder.
