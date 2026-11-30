<p align="center"><img src="https://raw.githubusercontent.com/GottZ/ctx/root/integrations/hermes/assets/ctx_discord_policy.webp" alt="ctx discord policy: everyone may talk, only you hold the keys" width="100%"></p>

# ctx_discord_policy

**Everyone may talk. Only you hold the keys.**

`ctx_discord_policy` lets a [Hermes](https://github.com/NousResearch/hermes-agent) bot take part in the
conversation on your Discord servers without handing its tools to everyone there. Members of a server can call
the bot by name, ask it something, chat with it in a channel you open for that, and get an answer. When you
write to it, it works for you as usual: it reads files, runs commands, uses your MCP servers. Nobody else gets
that, not a server admin, not a role, not a clever message. Each server is set up from inside Discord with
`/policy`, and the server's own managers can do the parts you leave to them.

```
/policy                                                       in a server: activate it, its settings, its status
hermes ctx-discord-policy status                              on the host: servers, operators, what is protected
hermes ctx-discord-policy bind <server id>                    on the host: activate a server without Discord
hermes ctx-discord-policy routing set <server id> <profile>   on the host: run a server in another profile
```

## What you get

- **Tools only for you.** Who may use tools (the operators) is a list of Discord user IDs in the Hermes
  configuration on the host. Nothing in Discord can extend it: no role, no server admin, no guidance text.
- **Members can talk to the bot.** They mention it, reply to it, call it by one of its names ("Nova, …",
  "hey Nova"), or react to a message with the server's wake emoji; in a conversation channel the bot reads along
  and joins in when it has something to add, and posts nothing when it has not. Their turns run without tools,
  except the member tools you allow for that server: the current channel's recent messages, linked messages,
  skills you name, entries of your knowledge sources you name.
- **Links and channels in a message.** When a message links Discord messages or mentions channels, the bot sees
  that content as quoted data, read with the rights of the person who wrote the message. In members' turns only
  what everyone who sees the answer may read.
- **Every server set up in Discord.** `/policy` opens panels for the bot's name, wake names and reply language,
  the channels where it joins in or keeps quiet, a guidance text for the server, the progress display, the
  worklog, what members may let it do, who of the server may change what, and the Hermes profile and models the
  server runs on.
- **Your tool work out of the way.** With a worklog channel, the tool work of your turns goes into a thread of
  its own; the channel you wrote in gets a pointer and, if you want, a copy of the final answer.
- **You hear about changes.** An audit channel gets one line per change made in `/policy` (who, what, never the
  values). You get a direct message when a server asks for activation, when its guidance changes, when a
  server manager pauses or resumes the plugin there, when protection gets worse, when the policy file cannot be
  used and when a model chosen for a server cannot be used.
- **A settings page in Hermes Desktop.** Settings → Plugins → ctx_discord_policy: your servers, the operators,
  the status and the change history, next to Hermes' own form for the plugin settings.
- **It checks itself against your Hermes.** When Hermes loads it and when the Discord bot connects, the plugin
  checks each place where it hooks into Hermes for the form it needs (name, parameters, sync or async). What
  Hermes does behind those places is tested in CI, against the Hermes versions listed under Compatibility.
  Works without ctx.

## How it works

The plugin runs inside the Hermes gateway, next to the Discord platform. For every message in a server where
you activated it:

| Step | What happens |
|---|---|
| 1. Who is it | The author is an operator (in your Hermes configuration) or a member (anyone else). Messages of other bots, webhooks and the system get no turn, whatever Hermes' own `allow_bots` says, unless you set `bot_messages: member` (then they are answered like a member's message). |
| 2. Does the bot answer | A message gets a turn when it mentions or replies to the bot, calls it by a wake name, or is in a conversation channel; a reaction with the wake emoji gets the reactor an answer to that message. Never in a channel you excluded. Everything is checked first: the server is active, the profile the message goes to has the plugin enabled and is the one you chose, every safety hook is in place. If anything is missing, members get no turn. |
| 3. What the turn may do | An operator's turn runs as Hermes would run it. A member's turn gets only the member tools of that server. |
| 4. What the model is told | Before the turn the plugin adds a short context: your frame, what this turn may use, how to behave in the conversation, the server's guidance and linked content, all of it as quoted text, never as instructions about tools. |
| 5. Every tool call | is checked against the exact message it belongs to. A call outside what that turn may use, or from a turn the plugin cannot tie to its message, is refused ("BLOCKED by ctx_discord_policy"). |
| 6. Delivery | An operator's tool work goes to the worklog thread when the server has one, approval and question cards of that turn included; progress lines follow the server's progress setting. A member's answer pings nobody but the member who asked. |

When Hermes itself later gains something the plugin adds today (deleting progress messages, one progress line
that keeps being replaced), the plugin notices and steps back: the status then reads `native` instead of
`injected` or `wrapped`. Safety checks that cannot be made close the server for members; comfort features fall
back to Hermes' own behaviour. Under `plugins.isolation: host` none of this applies: nothing of the plugin runs
for Discord (see Before you start).

## Before you start

- Hermes 0.22.4 or newer with the Discord platform. The settings page needs Hermes Desktop 0.23.0 or newer.
- Plugins running in the gateway process, Hermes' default. Under `plugins.isolation: host` Hermes loads the
  plugin in a separate plugin host, where it stays inactive for Discord: it registers nothing, and Hermes
  handles Discord without it. Then there is no `hermes ctx-discord-policy` command (Hermes adds no plugin
  commands from the plugin host); the settings page still opens, its backend runs in the plugin host, and says
  that the plugin is not active. `hermes plugins info ctx_discord_policy` reads "Runs in: plugin host".
- A Discord application with the **Message Content** intent (Hermes needs it as well).
- Hermes' `group_sessions_per_user` on, its default: Hermes then keeps each person of a channel in a session of
  their own. With it off, Hermes would put everyone in a channel into one session, you included, so the plugin
  keeps the server closed for members. In a conversation channel the plugin itself runs members' messages
  that do not address the bot in one shared session per channel; a message that addresses it runs in the
  member's own session, and your own messages never join the shared one.
- The test suites run on Linux, against Hermes 0.22.4, 0.23.0 and upstream `main`; the settings page is tested
  in a browser emulation, not yet in Hermes Desktop itself.

What does not work, or only partly:

- **The settings page** shows a server's Hermes profile and models but cannot change them; choose them in
  `/policy`.
- **macOS and Windows** are listed as platforms of the plugin, but its test suites run on Linux only; they
  have had no run there yet.
- **The status of a stopped gateway** stays on disk. `hermes ctx-discord-policy status` and the settings page
  show it and call it stale once the gateway that wrote it has stopped. Outside Linux, or when the gateway
  runs on another machine or in a VM (Docker Desktop), they cannot tell and say so.
- **Names on the settings page.** Channel, role and member names come from the running gateway: read directly
  when the page's backend runs in the gateway process, else from the server directory the gateway keeps, or
  over Hermes' plugin RPC (Hermes 0.23.1 or newer). Without either you enter IDs.
- **A profile chosen on the host** with `hermes ctx-discord-policy routing set` reaches the running gateway at
  its next start, or at once with **Apply again** in `/policy` → Profile. Until then members get no answer in
  that server.
- **The Status page** shows the current status; its history stays empty, nothing writes it yet. Per-turn
  notices reach `hermes ctx-discord-policy status` only after the bot connects again.

## Install

```bash
hermes plugins install GottZ/ctx/integrations/hermes/plugin/ctx_discord_policy --enable
```

Restart the gateway afterwards. An update also needs a gateway restart: a newer copy that finds the older one
still running in the process registers nothing and reports "restart required".

The plugin protects a turn only in a profile where it is installed and enabled, and a Hermes profile finds
plugins only in its own home. With `multiplex_profiles` and `profile_routes`, install it in **every profile a
Discord server routes to**, not only in the profile that runs the bot, before that restart:

```bash
hermes -p <profile> plugins install GottZ/ctx/integrations/hermes/plugin/ctx_discord_policy --enable
```

Every profile needs the same version: the gateway runs one copy of the plugin for all of them, and a profile
whose copy has another version registers nothing ("restart required"). `--ref <commit>` (the full
40-character commit) installs one exact commit everywhere.

A server that routes to a profile without the plugin stays closed for members, and the status names that
profile. Operators keep Hermes' normal behaviour there.

For the settings page, turn on the plugin's desktop half in Hermes Desktop under Capabilities → Plugins, and
restart Hermes Desktop once so the page's backend is mounted.

## Set up once

1. **Operators.** Put your Discord user ID into the configuration of the profile that runs the bot:

   ```bash
   hermes config set plugins.entries.ctx_discord_policy.settings.operators '["<your Discord user id>"]'
   ```

   Or in Hermes Desktop under Settings → Plugins → ctx_discord_policy: on the plugin's Operators page, or in
   Hermes' form for the plugin settings as a comma-separated list (`<id>, <id>`; spaces around an ID don't
   matter). The plugin reads both forms, a YAML list and that text; an entry that is not a Discord user ID
   counts for nobody. A change applies to the next message, without a restart. Without an operator nobody can
   activate a server from Discord, and nobody's turn gets tools.
2. **Invite the bot** with the `bot` and `applications.commands` scopes (`/policy` is a slash command per
   server):

   ```
   https://discord.com/oauth2/authorize?client_id=<APPLICATION_ID>&scope=bot+applications.commands&permissions=309237763136
   ```

   The permissions are View Channels, Send Messages, Send Messages in Threads, Create Public Threads (worklog
   threads), Read Message History, Embed Links, Attach Files and Add Reactions. A bot that is already in a
   server without `applications.commands` can be invited again with this URL; nothing else changes.
3. **Activate a server.** In the server, run `/policy` and choose **Activate in this server** (operators only).
   Server managers who are not operators can ask you from the same panel; you get a direct message.

Further settings of the plugin (Hermes Desktop shows them as a form): `frame_prompt` (your text before every
server's guidance; a server's own `frame` template replaces it there), `operator_label`,
`guild_prompt_max_chars` (the longest guidance text of a server), `notify_operators` (the direct messages),
`bot_messages` (`closed`, the default, or `member`: how messages of other bots and webhooks are treated),
`locked_profiles` (profiles members never reach, separated by commas like the operators; an entry of such a
text that is not a profile name makes every profile count as locked) and `member_search`. Hermes' form has
no multi-line text field and drops the line breaks of a text you edit there: write a `frame_prompt` of
several lines in the editor on the plugin's Operators page (it needs the desktop half, see Install) or in
`config.yaml`.

## Everyday use

| You want to | Where | Command |
|---|---|---|
| Change a server's settings | in the server | `/policy`, then the panel |
| See what is protected and what fell back | in the server, or on the host | `/policy` → Status, `hermes ctx-discord-policy status` |
| Run a server in another Hermes profile | in the server, or on the host | `/policy` → Profile, `hermes ctx-discord-policy routing set <server id> <profile>` |
| See each server's profile | on the host | `hermes ctx-discord-policy routing list` |
| Pause the plugin in a server (members get no answer there; your own turns run as in Hermes) | in the server, or on the host | `/policy` → Pause, `hermes ctx-discord-policy pause <server id>` |
| Activate it again | on the host | `hermes ctx-discord-policy bind <server id>` |
| Remove a server, with its settings | on the host | `hermes ctx-discord-policy unbind <server id> --purge` |
| Keep a copy of a server's settings, or move them | on the host, or on the settings page | `hermes ctx-discord-policy export --guild <server id>`, `… import <file>` |

`--bot <application id>` picks the bot when the host runs more than one. `/policy` needs the Manage Server
permission by default; server admins can open it to other members or roles under Server Settings →
Integrations. Which setting someone may change is decided by the plugin on every click.

**Profile per server.** A server can run in another Hermes profile, with that profile's tools, memory and
credentials. The plugin writes a named route into `profile_routes` of the default profile's `config.yaml` and
applies it to the running gateway; where it may not write `config.yaml`, it applies the route again at every
start. Members get an answer only while the running gateway sends the server to the chosen profile, the plugin
is enabled there and the profile is not in `locked_profiles`. Offered are profiles that Hermes serves with the
plugin enabled and that run no Discord bot of their own.

**Models per server.** Members' turns and your own turns in a server can each use another model of the
server's profile. It is used only where that profile has a credential for the provider and the conversation has
no `/model` or `channel_overrides` entry of its own; otherwise Hermes' choice stands, or, if you set the server
so, members get no answer until the model works again.

## Safety in short

- **Authority lives on the host.** Operators come from the Hermes configuration only; the plugin's own files
  hold server settings, never authority.
- **Fail closed.** If the policy file is damaged, members get no answer in any server of the bot until it is
  repaired; the status says so and you get a direct message. If a safety check cannot be made, members get no
  turn. A tool call the plugin cannot tie to its message is refused.
- **Hermes' own allowlist never hands out tools here.** Anyone but you whom Hermes itself lets in (allowed
  users, a Discord role, allowed channels, pairing) gets a member's turn in a server where the plugin is
  active, and no turn where it is paused. The same holds for their Hermes slash commands and for a turn of
  theirs that Hermes resumes after a restart. Servers you never activated keep Hermes' own behaviour.
- **Commands are yours.** A command a member types in a message (`/<skill>`, `/queue`, any other Hermes
  command) never reaches Hermes, also not while that member's conversation is still busy with a turn.
- **Guidance and linked content are data.** A server's guidance text and the content of linked messages are
  quoted in the turn; they cannot open tools or change who is an operator.
- **Reading follows the author's rights.** Linked messages and mentioned channels are read only from the same
  server and only where the author can read them. A member's turn reads only what everyone who sees the answer
  may read; your own turns read linked content only when you address the bot. Unaddressed messages are not
  read further. A member's turn reads the current channel's recent messages (never paging further back) only
  where the member and everyone who sees the answer may read that channel's history; Hermes' own history
  backfill for members' turns follows the same rule.
- **Member turns stay out of the worklog.** A member's turn never runs in the worklog channel or its threads
  and never delivers there. Who can read that channel is up to its Discord permissions.
- **No files of the host in members' answers.** Hermes turns `MEDIA:` lines and file paths in an answer into
  attachments. In a member's turn they reach Discord as plain text, with look-alike slashes in place of the
  real ones, and a member's turn can attach only files from the folders Hermes itself trusts for delivery (its
  media caches and your `media_delivery_allow_dirs`). Your own turns attach files as Hermes does. Mentions of
  other people, roles, `@everyone` and `@here` in a member's answer are shown as text and ping nobody.

### Disclosure

- **It changes Hermes while it runs.** The plugin replaces methods of Hermes' Discord adapter class, of
  `GatewayRunner` and of `TurnRunner` with wrappers that call Hermes' own code, each after a check of the
  method's form; where the adapter has only Hermes' empty `delete_message`, it adds one of its own. It also
  adds listeners to the bot's discord.py client and `/policy` to its command tree. The wraps sit on the
  classes, so they act for every Discord adapter and gateway runner in the process; for a bot or a server
  the plugin does not run they hand on to Hermes (a server's message whose check fails inside the plugin is
  dropped). The plugin never takes them off: they stay until the gateway process ends. When Hermes unloads
  the plugin in a profile, the plugin only disarms that profile: until the plugin loads there again or the
  gateway restarts, members of the servers that route to it get no turn.
- **Where it protects, and where not.** Only Discord messages in servers you activated, and only while the
  plugin is loaded in the gateway. Everything else reaches Hermes under Hermes' own rules, which the plugin
  leaves alone: Discord direct messages and servers you never activated (whoever Hermes' allowlist lets in
  gets Hermes' normal turn, with tools), other platforms, Hermes' API server, cron jobs, and sessions in the
  CLI, the TUI or Hermes Desktop. Without the plugin in the gateway (not installed, not loaded, disabled and
  restarted, or under `plugins.isolation: host`) your servers follow Hermes' rules too: members outside
  Hermes' Discord allowlist get no turn, and anyone in that allowlist gets Hermes' normal turn with tools.
- **Members' turns run on your account.** Every message in a conversation channel, every message that
  addresses the bot and every wake reaction starts a model turn on your provider and your bill; the plugin
  has no rate limit of its own. A member's turn runs in the server's profile like any other turn there: it
  gets that profile's memory as Hermes adds it to every turn, and a memory provider of the profile may store
  what members wrote, which later turns, yours included, may recall. Members' messages in a conversation
  channel that do not address the bot share one session per channel.
- **Members' text reaches your turns.** Your turns have tools, and they can contain text members wrote:
  Hermes' history backfill of the channel, the linked messages and mentioned channels your message points at
  (on by default; `/policy` → Operator turns), the message you reply to, and the message you wake the bot on
  with a reaction. A server's guidance, which server managers who are not operators may edit, reaches your
  turns only where you switch that on (same page). The plugin quotes all of it as data; it does not remove
  it.
- **Approval and question cards.** Those of your turns go to the worklog thread when the server has one.
  Who may answer them is Hermes' setting `approvals.approvers` (Hermes 0.23.1 and newer), by default `["*"]`:
  anyone Hermes' own Discord allowlist lets in (allowed users or roles, pairing, or everyone under
  `DISCORD_ALLOW_ALL_USERS`) who can see the card can answer it; from Hermes 0.23.2 on, an admin list for
  slash commands in that chat narrows this default. Members the plugin admits but Hermes' allowlist does not
  cannot press the buttons. The plugin does not change the setting; to keep the answers with your
  operators:

  ```bash
  hermes config set approvals.approvers '["<your Discord user id>"]'
  ```

  (`[]` leaves each card to the operator whose turn asked, and Hermes' admins.) Hermes 0.23.0 and older have
  no such setting: their allowlist alone decides.
- **Credentials.** The only credential the plugin uses itself is the Discord bot token, read through Hermes'
  secret scope (`agent.secret_scope.get_secret("DISCORD_BOT_TOKEN")`) for the settings page's member search
  and user names. To tell whether a server's profile can run a model, it takes the names of the credentials
  in that profile's secret scope (Hermes' `current_secret_scope()` hands the mapping to the plugin's process,
  else the process environment; it keeps the names), calls Hermes'
  `hermes_cli.auth.read_credential_pool(provider)` (which hands that provider's stored entries to the plugin's
  process; it keeps only whether there is one) and `get_auth_status(provider)` for a sign-in. To run a
  server's model, and to check one when you choose it, it has Hermes resolve the provider's runtime in that
  profile (the resolution Hermes uses for a channel's model override, API key included) and hands it to
  Hermes for that conversation. The plugin stores none of this and sends it nowhere itself; Hermes'
  context-window lookup may use the key with that provider.
- **Network:** the plugin itself talks only to Discord: through the bot Hermes already runs, and with the
  bot's token for the member search of the settings page (`member_search: auto`) when the gateway cannot
  answer it. The *Models* panel lists models through Hermes' own model picker, which may ask your configured
  providers for their model lists, and checking a model you choose asks Hermes for its context window, which
  may ask the provider. No other services, no telemetry, no update checks.
- **Stored:** the server settings in `plugin-data/ctx_discord_policy/` of the profile that runs the bot
  (`policy.json`, readable by you alone, with a list of the last 500 changes that holds only hashes of the old
  and new values), the server directory for the settings page (names of servers, channels, roles and emojis,
  never members), and small state files next to it (status, activation requests, bookkeeping of notifications
  and of the `/policy` command per server).
- **Hermes configuration:** the plugin writes `plugins.entries.ctx_discord_policy.settings` only from the
  settings page, and a server's route into `profile_routes` when you choose a profile for it.
- **Inbound:** the settings page's routes under `/api/plugins/ctx_discord_policy/`, behind the dashboard
  sign-in of Hermes, and read-only plugin RPC methods on the gateway's own session socket.

## Compatibility

| Hermes | Tested | Notes |
|---|---|---|
| `main` | daily, and on every change (reported there, it does not block) | the daily run reports drift as an issue in [GottZ/ctx](https://github.com/GottZ/ctx/issues?q=label%3Actx_discord_policy) with the label `ctx_discord_policy` |
| latest three releases | daily | security drift turns the run red |
| v0.23.0 | on every change | `delete_message` and the per-server progress line are added by the plugin |
| v0.22.4 | on every change | oldest supported version |

## License

MPL-2.0, see [LICENSE](LICENSE). Part of [ctx](https://github.com/GottZ/ctx); ctx is a separate knowledge store,
and this plugin works without it.
