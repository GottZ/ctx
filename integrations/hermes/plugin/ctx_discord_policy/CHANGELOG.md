# Changelog — ctx_discord_policy

Changes of the plugin from 3.0.3 on. Earlier versions are described in the commit history of this directory.

## 4.0.0

Members are kept apart by Hermes' own configuration, in the routing pattern Hermes documents, instead of by
replacing Hermes methods. The plugin writes that configuration when an operator acts and adds comfort through
public hooks; the protection holds without it. See the README, "How it works" and "Without the plugin".

### Added

- A configuration manager (`/policy` → Activate/Finish, `hermes ctx-discord-policy activate|finish|apply|…`):
  routes by user id for the operators, a members' route per server and a catch-all route into restricted member
  profiles, `multiplex_profiles`, admin lists for commands, `approvals.approvers: []` in the operators' profiles,
  Discord's history backfill off, excluded channels, and, after a gateway restart, the server's member role
  (`@everyone` or a role) and conversation channels. Only the plugin's own entries change (a ledger records
  them), each write is atomic and read back, `plan`/`--dry-run` show it first, `uninstall` and `release` give
  it back.
- A check of member profiles: Discord toolsets `[ctx_discord_policy, no_mcp]`, strict file delivery, no other
  plugin, memory provider, context engine, extra media folder or Discord bot of their own, a readable
  `config.yaml`, and Hermes' own resolver agreeing. Members are let in only to profiles that pass, and only
  once the running gateway started after their route was written, multiplexes and serves the profile.
- Hooks: `pre_gateway_dispatch` drops a non-operator's message routed anywhere but a checked member profile;
  `pre_llm_call` adds the turn context and ends a non-operator's turn that reached an operators' profile;
  `pre_tool_call` allows only the plugin's tool in member profiles; `transform_llm_output` neutralises paths,
  `MEDIA:` directives and pings in members' answers.
- The tool `policy_channel_history` (toolset `ctx_discord_policy`): the recent messages of the channel for a
  member's turn, where the member and everyone who sees the answer may read them.
- Capability probes for the Hermes changes the plugin waits on (README, "Waiting on Hermes").
- `hermes ctx-discord-policy migrate [--dry-run]` takes over a 3.x installation and reports what goes.

### Removed

- Every replacement of Hermes methods (Discord adapter, `GatewayRunner`, `TurnRunner`) and the runtime anchor in
  `sys.modules`; every import of a private Hermes module but two read-only probes (README, "Disclosure").
- Members outside Hermes' allowlist (they come in through the server's member role now).
- The worklog thread for the operators' tool work, deleting moved messages, hidden processing reactions.
- The progress display per server (the profile's own display settings apply).
- The wake reaction and wake greetings; wake names wake nobody until Hermes has `discord.mention_patterns`.
- Server models (each profile's own model applies; choose a profile per server instead).
- The skill and knowledge lanes for members (they relied on filtering Hermes' own tools per call).
- Switching a server's profile without a restart.
- One shared session per conversation channel (until Hermes has `discord.shared_session_channels`) and staying
  silent there (until Hermes lets unaddressed messages end in silence).
- History backfill for the operators' turns (off for the whole bot until routes can turn it off).
- Several bots per store: the plugin manages the default profile's bot.
- The settings `bot_messages` (other bots Hermes admits run in the member profile) and `locked_profiles`
  (members are routed only to profiles that pass the member-profile check).
- Pausing by server managers who are not operators (changes to Hermes' configuration are for operators).
- Linked messages in operator turns are opt-in now.

### Upgrading from 3.x

The policy store moves to schema 2 on the first write (a copy of the 3.x file is kept): an active server
becomes pending, its 3.x profile becomes the profile of the operators' turns there, members need a member
profile. Run `hermes ctx-discord-policy migrate --members-profile <name> --role everyone --dry-run`, then without
`--dry-run`, restart the gateway, `finish`. README, "Upgrading from 3.x".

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
