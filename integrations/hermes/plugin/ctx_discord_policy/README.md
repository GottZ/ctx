<p align="center"><img src="https://raw.githubusercontent.com/GottZ/ctx/root/integrations/hermes/assets/ctx_discord_policy.webp" alt="ctx discord policy: everyone may talk, only you hold the keys" width="100%"></p>

# ctx_discord_policy

**Everyone may talk. Only you hold the keys.**

`ctx_discord_policy` lets the members of your Discord servers talk to a [Hermes](https://github.com/NousResearch/hermes-agent)
bot while its tools stay yours. Members' messages run in a restricted Hermes profile: no terminal, no files,
no MCP servers, nothing but a tool for the recent messages of the channel. Your own messages keep running in
your profile, with everything you set up there.

The separation is Hermes' own configuration, in the routing pattern Hermes documents for "one person
privileged, everyone else restricted" (`website/docs/user-guide/multi-profile-gateways.md`, section on
`user_id` routes). The plugin writes that configuration for you, only when you act, and the protection holds
without the plugin. While it is loaded, the plugin adds each server's guidance, name and reply language to the
turns, quotes linked messages, and keeps a second line of checks.

```
/policy                                                    in a server: activate it, its settings, its status
hermes ctx-discord-policy status                           on the host: servers, member profiles, the gateway
hermes ctx-discord-policy activate <server id> --role everyone --members-profile <profile>
hermes ctx-discord-policy finish <server id>               after a gateway restart: let the members in
```

## How it works

| Who | What Hermes does with the configuration the plugin writes |
|---|---|
| You (the operators) | A route by your Discord user id (`profile_routes[].user_id`) sends your messages to your profile: the default profile, or one you choose per server. Your ids are the only admins of commands (`allow_admin_from`, `group_allow_admin_from`), and in your profiles `approvals.approvers: []` leaves approval and question cards to you. |
| Members of a server you activated | Discord's allowlist lets them in through the server's member role (`allowed_roles`; the server's own id is its @everyone role). A route by the server's id sends their messages to a restricted profile, the member profile. Their commands are refused (they are no admins). |
| Everyone else Hermes lets in | (other users on Hermes' allowlist, pairing, allowed bots) A catch-all route sends them to the general member profile: in every server and in direct messages. |
| Members of servers you did not activate | No role of theirs is on the allowlist: no turn. |

A member profile is a Hermes profile you create for members. The plugin sets its Discord toolsets to
`[ctx_discord_policy, no_mcp]` (the plugin's own toolset and Hermes' "no MCP server" marker), turns on
`gateway.strict` and turns off `gateway.trust_recent_files` (files in answers only from Hermes' own trusted
folders), and refuses to route members to it while anything else in it could reach them: another plugin, an
external memory provider, a context engine, extra media folders, a Discord bot of its own, a missing or
unreadable `config.yaml`. It asks Hermes' own toolset resolver what a turn there would get.

Hermes reads routes and admin lists when the gateway starts; Discord's role allowlist it reads again whenever
`config.yaml` changes. So a server is activated in two steps, and members are never let in before the route
that confines them is in force:

1. **Activate** (`/policy` → Activate, or `hermes ctx-discord-policy activate`): the plugin writes the member
   profile's settings, `approvals.approvers: []` into your profiles, then the routes, the admin lists and the
   settings below into the default profile's `config.yaml`. The server is *pending*.
2. **Restart the gateway.**
3. **Finish** (`/policy` → Finish, or `hermes ctx-discord-policy finish <server id>`): the plugin writes the
   server's member role (and its conversation channels) only if the running gateway started after the route was
   written, multiplexes profiles and serves the member profile, and nothing in the environment overrides what
   the plugin wrote. Otherwise it says why and writes nothing.

Pausing or deactivating takes the member role out first; that applies at once.

## What the plugin writes into Hermes' configuration

Only when an operator acts in `/policy` or on the CLI, through Hermes' own config writer
(`hermes_cli.config.atomic_config_replace`: atomic, comments kept), and each file read back afterwards. On the
CLI the plugin also reads the result back through Hermes' gateway config loader and says when Hermes reads it
differently.

| File | Keys | Notes |
|---|---|---|
| default profile `config.yaml` | `profile_routes` entries named `ctx_discord_policy:…` | catch-all, one per operator, two per server (members, operators) |
| | `multiplex_profiles: true` | Hermes ignores every route without it |
| | `discord.allow_admin_from`, `discord.group_allow_admin_from` | your operator ids |
| | `approvals.approvers: []` | |
| | `discord.history_backfill: false` | for the whole bot, until Hermes can turn it off per route (below) |
| | `discord.ignored_channels` | the channels you exclude |
| | `discord.allowed_roles`, `discord.free_response_channels` | after Finish: member roles, conversation channels |
| member profile `config.yaml` | `platform_toolsets.discord`, `gateway.strict`, `gateway.trust_recent_files` | |
| operators' profile `config.yaml` | `approvals.approvers: []` | for a profile you choose for your own turns in a server |

Entries already there stay the operator's: the plugin records in `plugin-data/ctx_discord_policy/managed.json`
which list entries it added and which single values it changed (with the value before), and changes or removes
only those. A key Hermes reads from several places (`discord:` and `platforms.discord.extra:`, for example) is
managed only where it is set; set in two places, the plugin refuses until you keep one. A package-managed
Hermes (`hermes_cli.config.is_managed()`) gets nothing written: the plugin says so and shows the entries
(`plan`).

`hermes ctx-discord-policy uninstall` takes every server out and gives back the default profile's entries;
after a gateway restart `hermes ctx-discord-policy release` gives back what it wrote into member and operator
profiles (not earlier: a running gateway may still route there).

## Without the plugin

The plugin can be disabled, removed or fail to load: Hermes keeps applying the configuration. Members are let
in by their role, routed to the member profile, get its tools (none of Hermes' own), its file delivery rules,
no commands and no cards. What goes away with the plugin: the guidance, name and language of each server, the
quoted links, the members' channel-history tool (its toolset is unknown to Hermes then, so it gives nothing),
the filter on members' answers (paths and pings), and the second line of checks.

What the configuration alone cannot cover, and the plugin does while loaded:

- **A member profile that loses its `config.yaml`** (deleted, or broken with no good copy for Hermes to fall
  back to) runs with the platform's default tools: Hermes reads a routed profile's missing config as empty
  (`gateway/run.py:_load_gateway_config`, `hermes_cli/tools_config.py:_get_platform_tools`). With the plugin
  loaded, `pre_gateway_dispatch` drops members' messages routed to a profile that fails its check; `status`
  reports it either way.
- **Hand edits after activation** (the catch-all route removed, `multiplex_profiles` turned off, a role added by
  hand) take effect without the plugin noticing. With the plugin loaded, a non-operator's message that does not
  land in a checked member profile is dropped; `status` reports the drift.
- **File delivery**: `gateway.strict` limits attachments to Hermes' trusted folders, and those include the
  media caches of every profile. With the plugin loaded, `MEDIA:` directives, host paths and pings in a member's
  answer are neutralised before Hermes reads them; in member profiles the plugin registers that filter with
  `hold_stream`, so the answer is sent once, after the filter, instead of streaming.

## Before you start

- Hermes 0.23.2 or newer with the Discord platform (Discord's role allowlist follows `config.yaml` from there on).
- One Hermes profile for members: `hermes profile create <name>` (a new one, not a clone of yours), with a model
  it may use (`hermes -p <name> model`). The plugin does not copy credentials; members' turns run on that
  profile's provider and bill.
- Plugins running in the gateway process, Hermes' default. Under `plugins.isolation: host` Hermes loads the
  plugin in a plugin host: there is no `hermes ctx-discord-policy` command (Hermes adds no plugin commands from
  the plugin host), the settings page still opens and says the plugin is not active there, and
  `hermes plugins info ctx_discord_policy` reads "Runs in: plugin host". The configuration the plugin wrote
  earlier keeps protecting.
- A Discord application with the **Message Content** and **Server Members** intents, as Hermes asks for
  (Hermes turns on the Server Members intent itself once a role is on its allowlist).

## Install

```bash
hermes plugins install GottZ/ctx/integrations/hermes/plugin/ctx_discord_policy --enable
```

Install it in the member profile too (for the guidance, the history tool and the answer filter there), and in
every profile your own turns run in:

```bash
hermes -p <profile> plugins install GottZ/ctx/integrations/hermes/plugin/ctx_discord_policy --enable
```

`--ref <commit>` (the full 40-character commit) installs one exact commit everywhere. Restart the gateway
afterwards.

## Set up once

1. **Operators.** Put your Discord user id into the default profile's configuration:

   ```bash
   hermes config set plugins.entries.ctx_discord_policy.settings.operators '["<your Discord user id>"]'
   ```

   Hermes Desktop has the same setting under Settings → Plugins → ctx_discord_policy. Without an operator no
   server's members are let in (an empty admin list would turn Hermes' command gating off).
2. **Invite the bot** with the `bot` and `applications.commands` scopes (`/policy` is a slash command per
   server):

   ```
   https://discord.com/oauth2/authorize?client_id=<APPLICATION_ID>&scope=bot+applications.commands&permissions=309237763136
   ```

   The permissions are View Channels, Send Messages, Send Messages in Threads, Create Public Threads, Read
   Message History, Embed Links, Attach Files and Add Reactions (Hermes uses threads and reactions itself; the
   plugin reads linked messages and the channel's recent messages).
3. **Activate a server**: in the server, `/policy` → Activate (operators only; the panel asks for the member role
   and the member profile, shows what will change, then asks you to restart the gateway and Finish). On the
   host:

   ```bash
   hermes ctx-discord-policy activate <server id> --role everyone --members-profile <profile>
   hermes ctx-discord-policy finish <server id>
   ```

   (restart the gateway between the two). Server managers who are not operators can ask you from the same panel;
   you get a direct message.

## Everyday use

| You want to | Command |
|---|---|
| See servers, member profiles, the gateway, what is pending | `hermes ctx-discord-policy status` |
| See what `apply` would change | `hermes ctx-discord-policy plan` |
| Bring Hermes' configuration back to the plugin's state (after an edit, a new operator) | `hermes ctx-discord-policy apply` |
| Check a profile for members | `hermes ctx-discord-policy check-profile <profile>` |
| Change a server's member role | `hermes ctx-discord-policy role <server id> everyone` |
| Run a server's members or your own turns there in another profile | `hermes ctx-discord-policy profiles <server id> --members <profile> --operators <profile>` |
| The member profile of the catch-all route | `hermes ctx-discord-policy general-profile <profile>` |
| Keep members out, and let them in again | `hermes ctx-discord-policy pause <server id>`, `hermes ctx-discord-policy resume <server id>` |
| Take a server out, with its settings | `hermes ctx-discord-policy deactivate <server id> --purge` |
| Keep or move a server's settings | `hermes ctx-discord-policy export --guild <server id>`, `hermes ctx-discord-policy import <file> --guild <server id>` |
| Remove the plugin's entries from Hermes' configuration | `hermes ctx-discord-policy uninstall`, then after a restart `hermes ctx-discord-policy release` |

`--bot <application id>` picks the bot when the store knows several. `/policy` needs the Manage Server
permission by default; server admins can open it to other members or roles under Server Settings →
Integrations. Settings that change Hermes' configuration (activation, pause, member role, profiles, channels)
are for operators; server managers can change the bot's name, reply language, guidance, the members' history
tool and who manages the server. A changed operator list, profile or channel takes effect in Hermes when you
apply it (`/policy` does that for you), and routes and admin lists after the next gateway restart.

## Upgrading from 3.x

3.x protected members by replacing methods of Hermes' Discord adapter, `GatewayRunner` and `TurnRunner`. 4.0
replaces none: after the upgrade, members are only let in once you have chosen a member profile and finished
the activation. Do this before the restart that loads 4.0:

1. Create a member profile (`hermes profile create <name>`, a model for it) and install the plugin there.
2. `hermes ctx-discord-policy migrate --members-profile <name> --role everyone --dry-run`: what 4.0 keeps, drops (worklog, progress display, wake
   reaction and greetings, server models, the skill and knowledge lanes) and changes (an active server becomes
   pending; its 3.x profile becomes the profile of your own turns there; the 3.x route is replaced), and what it
   would write.
3. `hermes ctx-discord-policy migrate --members-profile <name> --role everyone` (or `--role <role id>`): the
   store moves to schema 2 (a copy of the 3.x file is kept), the 3.x route is replaced by 4.0's routes.
4. Restart the gateway, then `hermes ctx-discord-policy finish <server id>`.

Until then a 4.0 plugin in the gateway drops non-operators' messages in servers it knows (pending servers
included), so the 3.x route cannot hand them the profile it led to.

## Waiting on Hermes

Some 3.x behaviour needs Hermes changes ([NousResearch/hermes-agent#155908](https://github.com/NousResearch/hermes-agent/issues/155908)
and open pull requests). The plugin probes for each and uses it once Hermes has it, without a version check:

| Until Hermes has | The plugin | Probe |
|---|---|---|
| `profile_routes[].history_backfill` (#155908, ask 1) | turns Discord's history backfill off for the whole bot, your turns included: members would otherwise get the channel's recent messages, also ones they cannot read | a `history_backfill` field on Hermes' `ProfileRoute` |
| routes that follow `config.yaml` (#155908, ask 2) | asks for a gateway restart after a route changes (activation, profiles, operators) | `ROUTES_FOLLOW_CONFIG` in `gateway.profile_routing` |
| silence for unaddressed messages in conversation channels (#160365) | tells the model to answer every message in a conversation channel briefly (a silence marker would draw Hermes' notice) | Hermes ships `plugins/platforms/discord/reply_policy.py` |
| `discord.shared_session_channels` (#151982) | runs each member of a conversation channel in their own session | the key in Hermes' Discord defaults |
| `discord.mention_patterns` (#66836) | keeps a server's wake names for the context only; members address the bot by mention or reply | the key in Hermes' Discord defaults |

`hermes ctx-discord-policy status` lists what the running Hermes has.

## Safety in short

- **The boundary is Hermes' configuration**, in a pattern Hermes documents. It is not a tenant boundary:
  members the bot admits are inside Hermes' trust envelope (`SECURITY.md` of Hermes) and get what the member
  profile gives them. Give it nothing you would not give them.
- **Authority lives on the host.** Operators come from the Hermes configuration only; the plugin's own files
  hold server settings, never authority. The member role says who may talk; it never grants tools.
- **No Hermes code is changed.** The plugin replaces no method, assigns nothing to a Hermes class or module, does
  not touch `sys.modules`, and listens on nothing of Hermes'. It registers through `PluginContext` only: the hooks
  `pre_gateway_dispatch` (the bot's profile), `pre_llm_call`, `pre_tool_call` and `transform_llm_output`, the
  tool `policy_channel_history`, a CLI command, a Discord platform handler (`/policy` on the bot's command tree
  and an `on_message` listener on the discord.py client Hermes hands it) and read-only RPC methods. A hook that
  fails blocks (`pre_tool_call`) or drops (`pre_gateway_dispatch`).
- **Guidance and linked content are data.** A server's guidance and quoted messages are marked and quoted in the
  turn; they cannot open tools or change who is an operator. Linked messages are read with the rights of the
  person who wrote the message, from the same server only; in members' turns only what everyone who sees the
  answer may read; in your own turns only where you switch that on (`/policy` → Operator turns).
- **Members' turns run on your account.** Every message of a member that reaches the bot starts a turn on the
  member profile's provider and bill; the plugin has no rate limit of its own. A member's turn sees the member
  profile's memory as Hermes adds it, and that profile's built-in memory may keep what members wrote; an
  external memory provider is refused there.
- **Members' text reaches your turns** only where you let it: the message you reply to, and linked messages if
  you switch quoting on. Hermes' history backfill is off for the bot (above).
- **Commands and cards.** Members are no admins: Hermes refuses their commands (except `/help` and `/whoami`)
  and your approval and question cards. Other users on Hermes' allowlist are no admins either.

### Disclosure

- **Reads:** the default profile's `config.yaml` and `.env` (Hermes' readers; from `.env` only the values of
  the keys that win over what the plugin writes: `DISCORD_ALLOWED_ROLES`, `DISCORD_HISTORY_BACKFILL`,
  `GATEWAY_MULTIPLEX_PROFILES`, `DISCORD_ALLOWED_USERS`, `DISCORD_ALLOW_ALL_USERS`, `GATEWAY_ALLOW_ALL_USERS`,
  `DISCORD_IGNORED_CHANNELS`, `DISCORD_FREE_RESPONSE_CHANNELS`, `DISCORD_ALLOW_BOTS`); the same keys from the
  environment of the running gateway process (`psutil`); the gateway's own record `gateway_state.json`
  (`gateway.status`); the `config.yaml` of member and operators' profiles; whether a member profile's `.env`
  has a non-empty `DISCORD_BOT_TOKEN` (only that); Hermes' Discord defaults and shipped files (capability
  probes).
- **Two reads outside Hermes' published plugin API**, both read-only: the field list of
  `gateway.profile_routing.ProfileRoute` and its `ROUTES_FOLLOW_CONFIG` flag (capability probe), and
  `hermes_cli.config_effective.load_user_config_effective` with `hermes_cli.tools_config._get_platform_tools`
  (what Hermes resolves for a member profile's Discord turns). `hermes plugins validate` lists them as
  warnings.
- **Writes:** the `config.yaml` keys above; `plugin-data/ctx_discord_policy/` of the default profile:
  `policy.json` (server settings, readable by you alone, with the last 500 changes as hashes), `managed.json`
  (what the plugin wrote into `config.yaml`), `bot.json` (the bot's application id), `facts/` (per message, for
  at most 15 minutes: quoted linked content and, for members' turns where allowed, the channel's recent messages
  for the history tool), the server directory for the settings page.
- **Network:** the plugin itself talks only to Discord, through the bot Hermes runs. No telemetry, no update
  checks.
- **Inbound:** the settings page's routes under `/api/plugins/ctx_discord_policy/`, behind the dashboard
  sign-in of Hermes, and read-only plugin RPC methods on the gateway's own session socket.

## What does not work, or only partly

- **One bot**: the plugin manages the Discord bot of the default profile.
- **macOS and Windows** are listed as platforms, but the test suites run on Linux only.
- **The settings page** shows servers, member profiles and what is pending, and edits server settings and
  operators; activation, Finish and profiles are in `/policy` and on the CLI.

## Compatibility

| Hermes | Tested | Notes |
|---|---|---|
| `main` | daily, and on every change (reported there, it does not block) | the daily run reports drift as an issue in [GottZ/ctx](https://github.com/GottZ/ctx/issues?q=label%3Actx_discord_policy) with the label `ctx_discord_policy` |
| latest three releases | daily | a failing protection test turns the run red |
| v0.23.5 | on every change | |
| v0.23.2 | on every change | oldest supported version |

## License

MPL-2.0, see [LICENSE](LICENSE). Part of [ctx](https://github.com/GottZ/ctx); ctx is a separate knowledge store,
and this plugin works without it.
