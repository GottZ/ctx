# Changelog — ctx_discord_policy

Changes of the plugin from 3.0.3 on. Earlier versions are described in the commit history of this directory.

## 4.1.0

The member-profile check becomes an allowlist: of the keys of a member profile's `config.yaml`, of the names its
`.env` sets and of what its home adds. The plugin writes three more values into member profiles and disables
their skills for Discord. An operator may allow settings the list does not classify, and chooses member profiles
only among those that pass. See the README, "The member-profile check" and "Upgrading from 4.0.0".

### Security

- **What a member could reach under 4.0.0.** Hermes expands `@file:`, `@folder:`, `@diff` and `@git:` in a
  member's message before the turn, whatever the profile's toolsets and admin rights, relative to the member
  profile's working directory; a member profile without `terminal.cwd` resolved them in the home directory of the
  user the gateway runs as (executed on Hermes 0.23.2, 0.23.5 and main: a file there reached the turn). `@url:`
  fetched a page from the host. The context files of that directory (`AGENTS.md`, `CLAUDE.md`, `.hermes.md`,
  `.cursorrules`) and the profile's `MEMORY.md` and `USER.md` (which a clone of the operator's profile copies)
  were in members' system prompt. A member who typed `/<skill>` loaded a skill of the member profile into the turn;
  Hermes asks no admin right for that. The check looked for five known dangers and passed everything else in the
  profile: hooks, a proxy to another Hermes server, secret-manager and provider commands, a Codex app-server
  runtime, further skill sources, cron jobs.
- **What 4.1.0 sets.** In every member profile: `terminal.cwd` on an empty folder of the profile's own (with an
  empty git repository, so Hermes' search for a repository ends there), `memory.memory_enabled: false`,
  `memory.user_profile_enabled: false`, and every skill Hermes finds for the profile in
  `skills.platform_disabled.discord`. With the plugin loaded, `pre_gateway_dispatch` drops a member's message that
  carries an `@` reference Hermes would expand (Hermes' own parser decides) or a skill command of the member
  profile, with a short reply.
- **What 4.1.0 checks.** Every key path of a member profile's `config.yaml` is allowed (harmless, or allowed by the
  operator), locked keys are absent, the values the plugin writes are there; the `.env` sets only names that may
  reach members' turns; the home holds no cron jobs, gateway hook handlers or plugin folder but this plugin's; the
  working directory is the plugin's empty folder; every skill is disabled for Discord; Hermes' own resolver agrees.
  A key no one classified, a key a newer Hermes adds included, is a finding. A contract test checks every key of
  the tested Hermes' `DEFAULT_CONFIG` against the list, and the daily run reports a new one as a security finding.

### Added

- The setting `member_profile_keys`: key paths (a path covers what is below it) and `env:<NAME>` names a member
  profile may carry besides the list; never a locked path or a value the plugin writes, and such an entry counts
  for nothing (`status` and the settings page name it). The settings page edits it (Operators → Member profiles)
  with suggestions: the running Hermes' keys the list does not classify, those the plugin leaves to the operator
  on purpose with the reason, and what the member profiles carry first.
- The settings page chooses a server's members' and operators' profile and the general member profile, from the
  profiles that can be chosen, and records the choice in the policy store only; Hermes' configuration follows
  when an operator applies it.
- `/policy` names the profiles it does not offer with their first finding ("Not offered") and says what to do when
  none can be chosen.

### Changed

- A member profile can be chosen only when it passes the check once the plugin has prepared it: `/policy` and the
  settings page offer only those, and `activate`, `profiles`, `general-profile` and `migrate` refuse another one
  before anything is written, naming the profiles that can be chosen (4.0.0 recorded a refused profile in the
  policy store and refused only the route).
- `terminal.cwd`, `memory.memory_enabled` and `memory.user_profile_enabled` ask for a gateway restart in the
  report, as routes do: a continuing session keeps the system prompt it was built with (README, "What does not
  work, or only partly": `hermes -p <member profile> sessions refresh-prompts`).
- The settings page's schema lists the profiles under `store_only` instead of `readonly`; forms, resets and
  imports still never write them.

### Fixed

- After a change of a server's member profile or of the general member profile, the plugin dropped the messages
  of members whom the running gateway still routed to the former profile, until the gateway restarted: its
  checks asked the policy store which profiles are member profiles, while Hermes reads routes at its start. They
  now also count the profiles the plugin's routes in force lead to and, until the restart, the former targets of
  routes it replaced (recorded in `managed.json`); such a profile still has to pass its check. A choice made in
  `/policy`, on the CLI or on the settings page reaches running members the same way.

### Upgrading from 4.0.0

Members get no answer until an operator runs **Apply configuration** (`/policy` → Status) or
`hermes ctx-discord-policy apply`, which writes the new values, and the member profile passes the stricter check;
`hermes ctx-discord-policy status` names what fails, to be removed or, where not locked, allowed with
`member_profile_keys`. No restart is needed for the values themselves; run `hermes -p <member profile> sessions
refresh-prompts` so that continuing sessions rebuild their system prompt. README, "Upgrading from 4.0.0".

## 4.0.0

Members are kept apart by Hermes' own configuration, in the routing pattern Hermes documents, instead of by
replacing Hermes methods. The plugin writes that configuration when an operator acts and adds comfort through
public hooks; the protection holds without it. See the README, "How it works" and "Without the plugin".

### Added

- A configuration manager (`/policy` → Activate…, Finish activation; `hermes ctx-discord-policy
  activate|finish|apply|…`): routes by user id for the operators, a members' route per server and a catch-all
  route into restricted member profiles, `multiplex_profiles`, admin lists for commands, `approvals.approvers: []`
  in the operators' profiles, Discord's history backfill off, excluded channels, and, after a gateway restart,
  the server's member role (`@everyone` or a role) and conversation channels. Only the plugin's own entries
  change (a ledger records them), each write is atomic and read back, `plan` shows it first, `uninstall` and
  `release` give it back; two operator actions at once write in the order they read the policy store.
- A check of member profiles: Discord toolsets `[ctx_discord_policy, no_mcp]`, strict file delivery, no other
  plugin, memory provider, context engine, extra media folder or Discord bot of their own, a readable
  `config.yaml`, and Hermes' own resolver agreeing. Members are let in only to profiles that pass, and only
  once the running gateway started after their route was written (or, when Hermes reports that it reloads
  routes from `config.yaml`, a few seconds after the write), multiplexes and serves the profile.
- Hooks: `pre_gateway_dispatch` drops a non-operator's message routed anywhere but a checked member profile,
  and in a server the store holds as pending, paused or removed;
  `pre_llm_call` adds the turn context and ends a non-operator's turn that reached an operators' profile;
  `pre_tool_call` allows only the plugin's tool in member profiles and no tool for a non-operator's turn in an
  operators' profile; `transform_llm_output` neutralises paths, `MEDIA:` directives and pings in members'
  answers.
- The tool `policy_channel_history` (toolset `ctx_discord_policy`): the recent messages of the channel for a
  member's turn, where the member and everyone who sees the answer may read them.
- `/policy`: the pages Member role and Profiles (the members', the operators' and the general member profile),
  Finish activation, and on Status the entries in which Hermes' configuration differs from the policy, with
  Apply configuration.
- Capability probes for the Hermes changes the plugin waits on (README, "Waiting on Hermes").
- `hermes ctx-discord-policy migrate [--members-profile <profile>] [--role <role id or everyone>] [--dry-run]`
  takes over a 3.x installation and reports what goes.

### Changed

- Hermes 0.23.2 or newer (was 0.22.4): Discord's role allowlist follows `config.yaml` from there on.
- Everyone else Hermes admits (other users on its allowlist, pairing, allowed bots) runs in the general member
  profile, in every server and in direct messages, from the first Activate on (3.x left servers it was not
  active in to Hermes' own behaviour).
- Members' commands: Hermes refuses them because members are no admins (`/help` and `/whoami` still run).
- Members' answers are filtered by `transform_llm_output` and sent once, after the filter, in member profiles;
  attachments follow the member profile's `gateway.strict`.
- A changed operator list reaches Hermes' routes and admin lists after `apply` and a gateway restart; `/policy`
  reads it on every click.
- Under `plugins.isolation: host` the protection holds (it is Hermes' configuration); `/policy` and the CLI are
  not available there.
- Linked messages in operator turns are opt-in (`/policy` → Operator turns, Message links in my turns; it was
  Channel context and on by default).
- The CLI: `bind` is `activate`, `unbind` is `deactivate`, the `routing` commands are `profiles`,
  `general-profile` and `status`; `--bot` comes before the command; `import` needs `--guild` and leaves a
  server's state, member role and profiles as they are.
- `/policy`: Activate in this server → Activate…, Unbind… → Remove…, Member tools → Member lanes, Profile →
  Profiles; on Channels, Reads along in → Conversation channels and Never responds in → Excluded channels.
- The settings page edits the plugin's settings and each server's settings that stay inside the plugin; what
  reaches Hermes' configuration (state, member role, profiles, channels, wake names) it shows read-only and leaves
  out of an import. It reads the server directory the bot keeps and asks Discord's REST API or the plugin's
  read-only RPC methods for live data.
- The policy store has schema 2; `migrate` or the first write moves a 3.x store, after a copy of the file.

### Removed

- Every replacement of Hermes methods (Discord adapter, `GatewayRunner`, `TurnRunner`), the runtime anchor in
  `sys.modules`, the hooks `on_session_end`, `on_session_reset` and `on_session_finalize`, and the protection
  status built on them (interventions, `native`/`injected`/`wrapped`); every import of a private Hermes module but
  three read-only ones (README, "Disclosure").
- Members outside Hermes' allowlist (they come in through the server's member role now).
- The worklog thread for the operators' tool work and cards, deleting the messages moved there from their
  channel, and hidden processing reactions in conversation channels. The guidance placeholder
  `{worklog_channel}` is no longer filled; `migrate` names guidance that uses it.
- The progress display per server (the profile's own display settings apply).
- The wake reaction (wake emoji) and wake greetings.
- Wake names that wake the bot, until Hermes has `discord.mention_patterns` (#66836); they stay in the turn
  context.
- One shared session per conversation channel, until Hermes has `discord.shared_session_channels` (#151982).
- Staying silent in a conversation channel, until Hermes lets unaddressed messages end in silence (#160365):
  the bot answers every message there briefly.
- Server models (each profile's own model applies; choose the members' and the operators' profile per server
  instead).
- The skill and knowledge lanes for members (they relied on filtering Hermes' own tools per call).
- Switching a server's profile without a restart (until #155908 ask 2), and applying a route to the running
  gateway.
- History backfill for the operators' turns (off for the whole bot until #155908 ask 1).
- Several bots: the plugin manages the default profile's bot.
- The settings `bot_messages` (Hermes' `allow_bots` decides; bots it admits run in the general member profile)
  and `locked_profiles` (members are routed only to profiles that pass the member-profile check).
- Pausing, resuming, changing channels and changing wake names by server managers who are not operators
  (changes to Hermes' configuration are for operators).
- Direct messages about a server manager's pause, a worse protection status, a policy file that cannot be used
  and a server model that cannot be used; activation requests and guidance changes remain.
- In `/policy`: the pages Worklog, Progress and Models; on the profile page Take over, Apply again, Use
  ‹profile›, Why not others? and Route as YAML.
- On the settings page: the status page and its history, activating, pausing, resuming and unbinding a server,
  the choice of profile and models, worklog, progress, wake emoji, greetings, the skill and knowledge lanes, and
  the live data from the gateway's private client.
- In the CLI: `routing list|set|clear|adopt`, `bind`, `unbind` and `status --json`.

### Upgrading from 3.x

Before the gateway restarts with 4.0: create a member profile and install the plugin there, then run

```bash
hermes ctx-discord-policy migrate --members-profile <profile> --role everyone --dry-run
```

It lists per server what goes and what changes (an active server becomes pending, its 3.x profile becomes the
profile of the operators' turns there) and what would be written. Without `--dry-run` the store moves to schema
2 (a copy of the 3.x file is kept), `--members-profile` becomes the general member profile, `--role` (`everyone`
or a role id) the member role of every server of the bot, and, with a general member profile, 4.0's routes
replace the 3.x route; without one the run removes the 3.x route and writes no route of 4.0. Then restart the
gateway and run `hermes ctx-discord-policy finish <server id>` for each server (or `/policy` → Finish
activation); until then its members get no turn. README, "Upgrading from 3.x".

## 3.0.3

- **Allowlist changes stay in force.** The admission wrap (A5) puts a copy of the adapter's user allowlist
  plus the member on the adapter for one call of Hermes' message admission and then puts Hermes' list back.
  Two changes Hermes made to its list during that call were lost: since Hermes 0.23.2 the adapter re-reads
  `DISCORD_ALLOWED_USERS` (`discord.allow_from`) there when `config.yaml` changed and assigns a new list, and
  a pairing revoke from another thread removes the user from whatever list the adapter holds. The adapter
  then kept the old list until it connected again, or until a later edit was first read outside such a call:
  a removed user's messages were still admitted (with `DISCORD_ALLOWED_ROLES` set, the runner then
  authorized them too) and an added user's were not. Now a list Hermes assigned during the call stays, and a
  removal Hermes makes from the wrap's copy is made to Hermes' list as well (additions never are).
- **`hermes plugins validate` passes.** When Hermes did not confirm a hook registration with a handle (only
  after it gave up on a load that ran too long, and always in the validator's capability probe), `register()`
  raised. It now leaves the profile unarmed and returns, as it does under `plugins.isolation: host`: members of
  servers routed to that profile still get no turn.
- **The README discloses more**: how the plugin changes Hermes at runtime and for how long, which paths it
  leaves to Hermes, what members' turns cost and which memory they see, how members' text reaches your own
  turns, who answers approval cards by default and the setting that keeps them with the operators, and the
  credential calls. It no longer says "one session per member": members' messages in a conversation channel
  that do not address the bot share one session.
