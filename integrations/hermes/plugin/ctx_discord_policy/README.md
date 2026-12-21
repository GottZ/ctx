<p align="center"><img src="https://raw.githubusercontent.com/GottZ/ctx/root/integrations/hermes/assets/ctx_discord_policy.webp" alt="ctx discord policy: everyone may talk, only you hold the keys" width="100%"></p>

# ctx_discord_policy

**Everyone may talk. Only you hold the keys.**

`ctx_discord_policy` lets the members of your Discord servers talk to a [Hermes](https://github.com/NousResearch/hermes-agent)
bot while its tools stay yours. Members' messages run in a restricted Hermes profile: no terminal, no files,
no MCP servers, nothing but a tool for the recent messages of the channel. Your own messages keep running in
your profile, with everything you set up there.

The separation is Hermes' own configuration, in the routing pattern Hermes documents for "one person
privileged, everyone else restricted" (`website/docs/user-guide/multi-profile-gateways.md`, section on
`user_id` routes). The plugin writes that configuration for you when you act, and narrows it by itself in one case:
a member profile that loses its `config.yaml` or the plugin has its server's members taken out ("When a member
profile loses the plugin"). Hermes applies the configuration whether the plugin is loaded or not: where members'
messages run, their tools, commands, skills and cards hold through Hermes'
configuration alone. What only the loaded plugin holds back are members' `@` references to the attachments in the
member profile's cache and to Hermes Desktop's pastes in the Hermes root (`composer-pastes`), `@url:`, which has the
host fetch a page, and a member's answer that names a document of a profile's cache, which Hermes attaches
("Without the plugin").
While it is loaded, the plugin also adds each server's guidance, name and reply language to the turns, quotes
linked messages, and keeps a second line of checks.

```
/policy                                                    in a server: activate it, its settings, its status
hermes ctx-discord-policy status                           on the host: servers, member profiles, the gateway
hermes ctx-discord-policy activate <server id> --role everyone --members-profile <profile>
hermes ctx-discord-policy finish <server id>               after a gateway restart: let the members in
```

## How it works

| Who | What Hermes does with the configuration the plugin writes |
|---|---|
| You (the operators) | A route by your Discord user id (`profile_routes[].user_id`) sends your messages to your profile: the default profile, or one you choose per server. Your ids are the only admins of commands (`allow_admin_from`, `group_allow_admin_from`), and in your profiles `approvals.approvers: []` leaves approval and question cards to the person whose message started the turn and to the admins: on Discord, you. |
| Members of a server you activated | Discord's allowlist lets them in through the server's member role (`allowed_roles`; the server's own id is its @everyone role). A route by the server's id sends their messages to a restricted profile, the member profile; where that is the general member profile, the catch-all route below takes them there as well. Their commands are refused (they are no admins). |
| Everyone else Hermes lets in | (other users on Hermes' allowlist, pairing, allowed bots) A catch-all route sends them to the general member profile: in every server and in direct messages. |
| Members of servers you did not activate | No role of theirs is on the allowlist: no turn. |

A member profile is a Hermes profile you create for members. The plugin sets its Discord toolsets to
`[ctx_discord_policy, no_mcp]` (the plugin's own toolset and Hermes' "no MCP server" marker) and turns off every
other toolset Hermes knows or would add for it there (`agent.disabled_toolsets`, "The member-profile check"), turns
on `gateway.strict` and turns off `gateway.trust_recent_files` (files in answers only from Hermes' media caches,
which are those of every profile of the Hermes root, and from no other folder of the host), points `terminal.cwd` at an empty folder of the profile's own (members' `@file:`, `@folder:`, `@diff` and
`@git:` references and the system prompt's context files resolve there instead of in the gateway's home folder),
turns Hermes' built-in memory off there (`MEMORY.md` and `USER.md` stay out of members' system prompt), turns off
Hermes' notices about the provider account in members' chats (`display.credits_notices`) and disables every skill of
the profile (`skills.disabled`, and again for Discord: a member who types `/<skill>` or a skill bundle's `/<name>`
would load it). It routes members only to a profile that passes the member-profile check below, and asks Hermes' own
toolset resolver what a turn there would get.

Members' text and images go to the model endpoints the member profile configures: its model, its `auxiliary.*`
tasks (compression, vision and the like) and its fallback providers. That is the provider access the profile is
for; give it only endpoints you would send members' messages to.

### The member-profile check

The check is an allowlist (`dsp/managed/allowed.py`): what it does not know is a finding, so a key a newer Hermes
adds keeps member profiles closed until it is classified. A profile passes only when

- **every key path of its `config.yaml` is allowed**: keys that only choose the model and provider, shape display,
  timing, cost or compaction, are read from the bot's profile only, or act only with a tool members' turns do not
  have, and your text for members' system prompt (`agent.system_prompt`, `personalities`, `platform_hints`) and
  their spoken turns (`voice.instructions`). Some
  allowed keys refuse values: a context engine other than Hermes' compressor, an external memory provider, a
  Codex app-server runtime, a provider command (`key_cmd`), a speech provider that is not one of Hermes' own, a
  terminal backend other than `local` (`terminal.backend`, or its legacy name `terminal.env_type`), phone numbers
  left unmasked, `browser.cloud_provider: camofox` and a toolset in `platform_toolsets` or `toolsets` that Hermes
  reads as use of a feature that left its core (`spotify`, `homeassistant`, `hermes-qqbot`, ...; below), a plugin
  other than this one, Hermes'
  platform adapters and the platform plugins Hermes installs into every profile by default (from Hermes 0.24.0 QQ
  Bot and Weixin, recorded in `_default_plugins_installed`: each registers a platform and nothing else, stays idle
  without its credentials, and those stay locked in the `.env`) in `plugins.enabled`, unless it is one of the other
  plugins Hermes installs into every profile by default and `plugins.disabled` names it too (below); and a `${VAR}`
  reference
  anywhere but as the whole value of a provider's
  `api_key` or `base_url` or in `extra_headers` (Hermes replaces it with a value of the `.env` when it loads the
  file: the check could not see the value Hermes uses, and free text such as a system prompt would hand a
  credential to the model);
- **the same holds for the configuration as Hermes loads it**: the administrator's managed overlay
  (`HERMES_MANAGED_DIR`, else `/etc/hermes`) laid over every key, `${VAR}` references expanded; a finding only
  there is named by path and reason, never by value;
- **nothing locked is set**, which no setting can allow: `hooks` (but `hooks.output_spill`'s switch and sizes),
  `hooks_auto_accept`, secret managers (`secrets`), `gateway.proxy_url`, `gateway.media_delivery_allow_dirs`, a
  platform block (a bot of the profile's own: Hermes enables a platform plugin whose adapter finds its credentials
  in the block, also without `enabled` or a token) of every platform the running Hermes knows, the platform plugins it
  ships (irc, teams, line, google_chat, ...) and the platforms that left its core included: `platforms.*`,
  `gateway.platforms.*`, `gateway.<platform>` in any case or under a plugin's manifest name (`gateway.Discord`,
  `gateway.irc-platform`), and every key of a top-level `<platform>:` block but `channel_overrides` and the settings
  reviewed for Discord, Slack, Telegram, Matrix and Mattermost; for a name the check does not know (a platform a
  plugin may register), a top-level block's `enabled`, `token` and `api_key` and a `gateway.<name>` block with
  settings (but Hermes' own gateway settings such as `gateway.streaming`),
  `model.codex_bin`,
  `providers.*.key_cmd`, `plugins.host`, the keys under `plugins.entries.*` that widen what a plugin may do,
  the switches and tool filters of plugins' MCP servers (`plugins.mcp_tools`), `security.allow_private_urls` and its
  legacy spelling `browser.allow_private_urls`, `security.fake_ip_ranges`, `skills.inline_shell`, further skill
  sources, speech command providers, and Grok Voice in Discord voice channels (`voice.grok_live.discord`: a live
  voice model of xAI would answer the speakers in a voice channel by itself, outside Hermes' turns and the plugin's
  checks). A mapping at a locked key is read whole, like a list, and passes only while it is empty, except where
  Hermes reads a block of settings (`hooks` and `hooks.output_spill`, `secrets` and each secret manager's block, a
  platform block, `plugins.host`, `plugins.mcp_tools` and each server's block, `plugins.entries.*.llm`,
  `skills.config` itself, the speech providers' blocks): Hermes reads a switch such as `voice.grok_live.discord` with
  `bool()` or its truthy-value test, so `{enabled: false}` there is on, and the keys of a mapping where it expects a
  list, a command or a skill's variable can be what it runs or puts into the turn;
- **the values the plugin writes are there** (above), and nothing allows them away;
- **every other key is one you allowed** in the setting `member_profile_keys` (below). Everything else, a key no
  one classified included, is a finding: `hermes ctx-discord-policy check-profile <profile>` names each;
- **its `.env` sets only names that may reach members' turns** (names are read, values never shown): model
  providers' credentials and endpoints (what Hermes files under `provider`) pass; `GATEWAY_PROXY_URL`,
  `GATEWAY_PROXY_KEY`, `DISCORD_BOT_TOKEN`, every platform adapter's setting or credential (what Hermes files under
  `messaging`, and every name a platform plugin, a platform that left Hermes' core or a default catalog platform
  declares, whatever Hermes files it under: `RAFT_PROFILE`, `QQ_APP_ID`, `HASS_TOKEN`, `MSGRAPH_WEBHOOK_ENABLED`,
  ...), `CAMOFOX_URL` (below), `HERMES_ACCEPT_HOOKS`, `HERMES_ENABLE_PROJECT_PLUGINS`, the environment spellings of
  locked and required keys (`HERMES_ALLOW_PRIVATE_URLS`, `HERMES_MEDIA_DELIVERY_STRICT`,
  `HERMES_MEDIA_TRUST_RECENT_FILES`, `HERMES_MEDIA_ALLOW_DIRS`, `HERMES_LOCAL_STT_COMMAND`,
  `HERMES_IGNORE_USER_CONFIG`; Hermes reads these from the process environment, which a run of Hermes in the member
  profile alone fills from its `.env`) and a `TERMINAL_ENV` other than `local` are locked; any other name passes only
  as `env:<NAME>` in `member_profile_keys`; the same for the administrator's managed `.env`, which Hermes lays over
  every profile's;
- **its home adds nothing**: no cron jobs (`cron/jobs.json`: the gateway runs them in the profile without a
  member's message), no gateway hook handlers (`hooks/`), no skill bundles (`skill-bundles/`, or a folder
  `HERMES_BUNDLES_DIR` of the process names: a member who types `/<bundle>` loads its skills), no `gateway.json`
  with settings (Hermes reads it as the base of the profile's gateway configuration and starts a platform it
  enables), no plugin folder but this plugin's and those default platform plugins, besides Hermes' install records
  (`plugins/`: Hermes loads model-provider plugins from there whatever `plugins.enabled` says), and the other
  plugins Hermes' default installer put there while `plugins.disabled` names them (as written and as Hermes loads
  it): since Hermes 1.0.0 every new profile gets the Google model provider (`google`, code that runs whenever the
  profile is served) and Hermes Mobile (`hermes-mobile-app-connector`, tools for a paired phone and hooks in every
  turn) installed and enabled; Apply names them in the member profile's `plugins.disabled`, which wins over
  `plugins.enabled` in every loader of Hermes, so none of their code runs for members' turns (a plugin placed or
  installed by anyone else stays a finding: remove it), the working
  directory exists and is empty but for its empty git repository, and every skill Hermes finds for the profile is
  in `skills.disabled`, in the file as written and as Hermes loads it (only that list stops Hermes' own skill
  `hermes-agent`, and Hermes' loader reads it with the managed overlay laid over it);
- **every file of its home that the check has Hermes read is a regular file, and the home is one Hermes reads in
  bounded time** (`config.yaml`, `.env`, `.op.env`, `SOUL.md`, `auth.json`, `auth.lock`, `gateway.json`,
  `cron/jobs.json`, a saved Weixin login, the manifests under `plugins/`, the files under `skills/`): Hermes opens them without looking at what they
  are, and a FIFO there would stall its reading and the check with it, which runs before members' turns. Hermes also
  walks its skill folders with links followed, reads those files whole and parses their YAML (its loader, written in
  C, ends the whole process on a document nested about 50 000 deep on Python 3.11 to 3.13) and expands YAML aliases,
  each without a bound of its own, so the check looks first: more than 10 000 entries under `skills/` (each path a
  link makes counted), `plugins/`, `weixin/accounts/`, the top of the home, its YAML folders, `backups/config/`,
  `cache/` and `pending_messages/` together (and more than a million entries in the other folders of Hermes' state
  the check sweeps, below, together), folders more than 32 deep or a loop of links under
  `skills/`, a file Hermes reads whole that is larger than 1 MiB, a link from one into `/proc`, `/sys` or `/dev`, such
  files over 32 MiB together, and YAML
  (`config.yaml`, the manifests under `plugins/`, a skill's frontmatter, and the YAML Hermes reads in every routed turn:
  each YAML file at the top of the home and in `status_phrases/`, `locales/`, `skins/` and `proxy/`, and Hermes' good
  copies of `config.yaml` under `backups/config/`, the newest of which it loads when the file breaks) nested more
  than 100 deep or whose aliases
  expand to more than 100 000 values are findings too (a real profile holds a few hundred entries and values), as
  either of the two parsers Hermes' loader loads with reads it (ruamel's C parser, and its pure parser where C
  refuses: they do not read every document alike), and so is such a file that starts with more than one byte order
  mark (Hermes' readers drop different numbers of them and read it two ways). So is a YAML number of more than 64
  parts separated by colons (`1:00:00:...`, which YAML 1.1 reads as one base-60 number and Hermes' loader computes in
  time that grows with the square of its parts; with an explicit tag, any value with as many colons), more than 64
  keys Hermes reads as numbers with one hash in a document (the hash of a number is not salted, and such a dict costs
  the square of its keys), a document that grows beyond 1 MiB of text with its aliases written out or holds keys of
  more than 1 KiB along one path (Hermes' readers build text from it), a `.env` or `.op.env` whose values grow beyond
  256 KiB each or 1 MiB together once Hermes fills in their `${...}` references (a line may name the lines before it),
  a `.env` and `.op.env` that hold more than 1 024 lines with a value together, or one of them more than 16 384 lines
  (Hermes fills in each line from a copy of every name before it, in time that grows with the lines times the names),
  a text of the language overlay (`locales/`) whose format field asks for a width or precision above 64 or takes one
  from another field, or that holds more than 12 fields or 4 096 characters (Hermes fills it in with `str.format`,
  fills such texts into each other and allocates what they ask for), a `config.yaml` with more than 16 such references, a member profile's `config.yaml` of more than 1 000 values (Hermes loads and copies it
  several times a turn) or an `extra_body` of more than 64, all the YAML the check reads beyond 512 KiB or 25 000
  values together, and YAML that Hermes loads in every routed turn (`config.yaml` and
  the files at the top of the home and in those folders) holding more than 20 000 values or 128 KiB together (Hermes'
  loader takes time for each; the homes of a gateway in use held at most about 600 values and 12 KB). Hermes' own state it reads whole while
  it prepares and runs a member's turn is bounded the same way, never parsed: `.managed`, the models.dev registry
  (`models_dev_cache.json`, and its ETag), the plugins' install record, every `*.json` at the top of the home, every
  file in `cache/` but the logs Hermes appends to (the live plugin catalog among them) and the desktop launcher's state
  in `bot-desktop/`, and what the gateway reads while it dispatches a member's message, several of them on the event
  loop every server and profile shares: the registry of active sessions (`runtime/active_sessions.json`), the index of
  the bot's sent messages (`state/rich_sent_index.json`, at a member's reply to the bot), the salt of its log
  (`log_hash_salt`), the pause sentinel (`ESTOP`), the notices of plugins that left its core
  (`cache/left-core-notices.jsonl`), the legacy session index, the Nous provider's rate-limit state and the messages
  it keeps when its session database fails (`pending_messages/`), and what the commands an operator may let members
  run read (`/suggestions`: `cron/suggestions.json`, `/memory`: `memories/MEMORY.md`, `memories/USER.md` and the
  records of `pending/memory/`, `/skills`: those of `pending/skills/`, `/status`: the egress proxy's
  `proxy/iron-proxy.pid` and `proxy/mappings.json`, `/debug`: `pastes/pending.json`); the models.dev registry and the
  plugin catalog may hold up to 16 MiB each (Hermes keeps them at a few MB), the others 1 MiB. Any entry at the top of
  the home, in `cache/`, `cache/scratch/`, `bot-desktop/`, `logs/`, `telemetry/shared_metrics/`, `runtime/`, `state/`,
  `backups/config/`, `sessions/`, `pending_messages/`, `rate_limits/`, `cron/`, `memories/`, `pending/memory/`,
  `pending/skills/`, `pastes/` or `proxy/` that is a FIFO or a device, or a link into
  `/proc`, `/sys` or `/dev`, is a finding whatever its name (a socket is not: an open of one fails at once; Hermes
  opens files there for reading and for writing): the rule is the folder, and a contract test records every folder in
  which the gateway opens, writes or locks a file while it dispatches a member's message, on Hermes' own dispatch
  path, and fails on one the check does not sweep. So is one of those folders, or a YAML folder of the home, that the
  gateway's user cannot list (Hermes opens files in it by their names), a lock a process other than the gateway keeps
  on the registry of active sessions (`runtime/active_sessions.lock`: the gateway waits for it without a time limit,
  on its event loop; asked at the check and again at every member's message, and named once it has stayed held 5 s,
  or 30 s where the kernel's list of locks names no holder; the gateway's own hold, which it takes at every turn, is
  never a finding), and a lease another process holds on a
  file Hermes reads whole (an open waits 45 s for it). The
  same holds for every other folder Hermes' skill finder walks for the profile (`skills.external_dirs`, which is locked
  anyway). The check names such a file or folder and asks Hermes nothing about it. Whatever else fails while one
  profile is checked fails that profile only: an apply, `/policy`, `status`, the settings page and the runtime hook go
  on with the others;
- **Hermes installs no feature that left its core into it by itself**: for a feature that left Hermes' core for a catalog plugin (Camofox,
  Spotify, Home Assistant, GitHub Copilot, Gemini, the agent importers, QQ Bot, Weixin, Feishu, ...), Hermes counts a
  home as using it by its own reading of the home's `config.yaml`, `.env`, `auth.json` and files (a provider in one of
  its model routes, a login, a toolset selected for another platform, `import-sync.json`, ...). It then installs and
  enables that plugin there at the next agent start (a member's turn included) and for every served profile at
  gateway start, before any check of the plugin runs, unless the home's `config.yaml` rules that out: the plugin was
  installed there once before, by this installer (`_left_core_installed`) or by Hermes' default installer
  (`_default_plugins_installed`, which a profile Hermes 1.0 created with its default plugins has for Google), or the
  home never ran the feature in Hermes' core (for the few features with a version they left core at: a config stamped
  at or above it, or for a Hermes Labs feature no stamp). A plugin folder in the home, a failed install or
  `security.allow_lazy_installs` do not count: each can change without the file. The check asks Hermes
  (`hermes_cli/left_core_migration`) and names each feature it would install with what selects it;
- **the plugin itself runs there**: its copy is installed in the member profile's home (`plugins/ctx_discord_policy`
  with its `plugin.yaml` and `__init__.py`, as `hermes -p <profile> plugins install` places it, or a link to such a
  folder) and enabled there (`plugins.enabled` names it exactly as written, `plugins.disabled` does not), in the file
  as written and as Hermes loads it (a plugin list the administrator's managed overlay sets counts too; enabling the
  plugin only there is a finding as well). Hermes asks the plugins of the profile a message is routed to, so without
  that copy nothing of the plugin checks members' messages and turns. The check does not look at the code in that
  folder: whoever can write the profile's home can change it, like every other file there;
- **its toolsets are the plugin's alone**: Hermes reads the Discord list `[ctx_discord_policy, no_mcp]` as complete
  only while it names a toolset registered in the process, and turns toolsets on beside it by itself (`x_search`
  where xAI credentials are present and the plugin's toolset is not registered, every plugin toolset the profile has
  not declined, built-in toolsets it newly ships, a platform's own). So `agent.disabled_toolsets`, which Hermes
  takes off last, on every path and again in the turn, must name every toolset Hermes knows (its toolset table and
  the plugin toolsets) and every one its resolver turns on for the profile beside the list. The plugin writes that
  list on every Apply; nobody names a toolset by hand, and entries of your own stay (they only narrow). A toolset a
  Hermes update or another plugin brings is missing until the next Apply, and the profile fails until then. It must
  be a YAML list, the only form the plugin adds its entries to (Hermes reads a text as one name, or as a list when
  it holds a list literal, as `hermes config set` writes one);
- **Hermes agrees**: where Hermes can be asked, its own resolver gives the profile's Discord turns nothing but the
  plugin's toolset, both as the process sees the profile and as a process would in which the plugin's toolset is not
  registered (the plugin not loaded for the profile, or its tool not registered: the path on which Hermes adds
  `x_search`); a resolver that cannot answer is a finding. A missing or unreadable `config.yaml` is one too.

**Default platform plugins.** A plugin folder counts as one of the platform plugins Hermes installs by default only
when Hermes' own shipped plugin catalog (`plugin-catalog/<name>.yaml` of the running Hermes, read as a file) makes it
a platform default (`category: platform`, a `default` Hermes reads as one on some release: `true` or a version spec
such as `">=0.24.0"`; tier official or verified), Hermes' install record in the
profile's plugins folder names that catalog entry, its repository and a catalog pin (an install with `--ref` off the
pin records none; Hermes' default installer always installs at the pin), and its manifest is a quiet platform plugin
(it declares no tools, hooks or middleware). A name only the profile itself lists in `_default_plugins_installed`, or
a default only Hermes' live catalog knows, stays a finding. The check takes the
name from Hermes, not the code: whoever can write the profile's home can still place other code under such a name.
On a Hermes installed without its shipped catalog (no `plugin-catalog/` folder beside its code) no default counts:
take such plugins out of the member profile (`hermes -p <profile> plugins remove <name>`; Hermes keeps a removed
default removed).

**Additional settings.** `member_profile_keys` (the default profile's
`plugins.entries.ctx_discord_policy.settings`, like `operators`) lists key paths and `env:<NAME>` names a member
profile may carry besides the list: `cron, display.runtime_footer, env:MY_PROVIDER_REGION`. A path covers what is
below it, never a locked path in it or a value the plugin writes. An entry that is locked, set by the plugin or no
key path counts for nothing; `status` and the settings page name it with the reason, and the settings page
refuses to save it. The settings page (Operators → Member profiles) suggests what may be added: the keys of the
running Hermes the list does not classify, those the plugin leaves to you on purpose with the reason, and what
your member profiles carry today first. A setting that cannot be read allows nothing.

**When it runs.** On every operator action that writes Hermes' configuration (before a route into the profile
and before members are let in), when a profile is chosen for members, and, with the plugin loaded in the member
profile, on members' messages (`pre_gateway_dispatch`, in a worker thread beside the gateway's event loop) and
turns (`pre_llm_call`) there. A result is reused while nothing the check reads changed (`check_inputs` in
`dsp/policy/hooks.py`: the profile's home, its `config.yaml`, `.env`, `gateway.json`, `cron/jobs.json`, `hooks/`,
its skill bundles, `plugins/` with each plugin's `plugin.yaml` and Hermes' install records, `skills/`, its working
directory, the default profile's settings, the policy store, the ledger, the gateway's pid file and the fields of
the running gateway's record `gateway_state.json` the check reads: the process it names and the profiles it serves,
not the counters Hermes rewrites the file for whenever a turn starts or ends), and for at most 10 seconds
(`CHECK_TTL`) for what that does not show (Hermes' resolver, the administrator's managed overlay, a skill's text,
Hermes' reading of whether the profile uses a feature that left its core): a
profile widened on the host is checked again by the next message, or counts as checked for up to 10 seconds where
the change is one of those. Hermes' configuration, the first line, does not depend on that; but what the check finds
after an Apply, without the plugin loaded, takes effect ("Without the plugin"). With the plugin loaded in the bot's
profile, the gateway also checks every 30 seconds whether a member profile lost its `config.yaml` or the plugin
("When a member profile loses the plugin").

**Choosing a member profile.** `/policy` (Activate…, Profiles) and the settings page offer only profiles that
pass the check once the plugin has prepared them, and name the others with their first finding; the CLI and every
other setter refuse such a profile before anything is written, naming the ones that can be chosen.

Hermes reads routes and admin lists when the gateway starts; Discord's role allowlist it reads again whenever
`config.yaml` changes. So a server is activated in two steps, and members are never let in before the route
that confines them is in force:

1. **Activate** (`/policy` → **Activate…**, or `hermes ctx-discord-policy activate`): you choose the member role
   (or @everyone) and the member profile and see what will be written. The plugin writes the member profile's
   settings, `approvals.approvers: []` into your profiles, then the routes, the admin lists and the settings
   below into the default profile's `config.yaml`. It refuses, and writes none of Hermes' configuration, when the
   member profile would not pass its check once prepared (also before it is recorded), when one profile is chosen
   both for members and for operators, and on a package-managed Hermes. Where a key it manages in the default profile
   is set in two places, or a new route would lead into a member profile that does not pass its check, it refuses
   after it wrote the member profiles' settings (they only narrow, and the refusal names them); the second refusal
   still writes the default profile's removals: the member roles, conversation channels and wake names of servers the
   run does not let in go, nothing is added, no route changes. The server is *pending*.
2. **Restart the gateway.** A server whose member profile is the general member profile gets no route of its own
   before its members are let in: the catch-all route takes them there. Once that route is in force (the gateway
   restarted after the first activation wrote it), such a server needs no restart; Finish lets its members in at
   once.
3. **Finish** (`/policy` → **Finish activation**, or `hermes ctx-discord-policy finish <server id>`): the plugin
   writes the server's member role (and its conversation channels) only if an operator is configured, a member
   role is chosen, the member profile passes its check, the route that takes the server's members to it is in force
   (its members' route, or the catch-all route for a server on the general member profile; the running gateway
   started after it was written; once Hermes reports that it reloads routes from `config.yaml`, a few seconds
   after it was written), a running gateway multiplexes profiles and serves the member profile, no other Discord
   route could take the server's members into a profile that fails the check, and the environment (the default
   profile's `.env`, the running gateway's process) neither sets `DISCORD_ALLOWED_ROLES`, nor turns
   `DISCORD_HISTORY_BACKFILL` on while Hermes cannot turn the backfill off per route, nor sets
   `GATEWAY_MULTIPLEX_PROFILES` to off (it wins over the plugin's `multiplex_profiles: true`, and Hermes reads it
   like an unset key, so its boot checks decide again whether the gateway multiplexes). Otherwise it says why and
   writes no member role; the server stays marked as
   finished, and Finish (or `apply`) lets the members in once the cause is gone. Other environment overrides
   (`DISCORD_IGNORED_CHANNELS`, `DISCORD_FREE_RESPONSE_CHANNELS`, everyone allowed, `DISCORD_ALLOW_BOTS`) are
   only reported. Roles and users entered by hand in Hermes' Discord allowlist (`allowed_roles`, `allow_from`)
   let people in without any of these checks; the plugin neither reads nor reports them.

Pausing a server takes its member role and conversation channels out of Hermes' configuration, and Hermes
applies that at once; its routes stay, except the members' route of a server on the general member profile, which
only traces its member role (it routes as the catch-all route does). Removing it takes them out in the same write
that removes its routes; those (they only narrow) stay in force until the next restart. No run takes the last member
role out where Hermes would then let everyone in: Hermes reads `allow_all_users` (Discord's or the gateway's) and
`allowed_channels` only while no user and no role allowlist is set, so with one of them set and no user allowlist
(`discord.allow_from`) a pause or removal of the last server let in is refused, and so are the removals of a
refused or failed run; the run says so, and with the plugin loaded the members of a server the policy does not let
in are dropped meanwhile. Add a user allowlist or remove that setting, then apply.

**When a member profile loses the plugin.** A member profile whose `config.yaml` is gone or unreadable runs
members' turns with Hermes' default tools, and one without the plugin's copy (not installed, or not in its
`plugins.enabled`) runs them without any of the plugin's checks. With the plugin loaded in the bot's profile and
`withdraw_on_lost_second_line` on (the default), the gateway checks every 30 seconds (and soon after a member's
message) every member profile the members of a let-in server run in — the one the policy names and one the running
gateway still routes them to until it restarts — and takes such a server's member role and conversation channels
out of Hermes' Discord allowlist in one write: those an apply wrote for it (the plugin's record in `managed.json`)
and those the policy names now, which differ after a change whose apply failed (only the plugin's own entries; a
change someone else made to `config.yaml` in the meantime is read again, not written over). The server counts as
taken out only once no member role of the plugin's for it is left in the allowlist. It tells the operators in one direct message (when
`notify_operators` is on), and `status` names the server. Restore the profile, then apply: the members are let in
again once the profile passes its check. Any other finding of the check takes nobody out (the copy in the member
profile refuses those turns itself). Nothing is taken out before an apply of the installed plugin version has run
once, in a gateway that runs that version (update the member profiles first, then the default profile, check each
member profile and fix what it finds, restart the gateway, then apply). Hermes reloads an updated plugin's hooks at once. From Hermes 1.0.4 on, an update that reaches
the running gateway (`hermes plugins update`, Hermes' own auto-update) also wires the bot's platform handler of the
new version, with `/policy`, the message listener and this check's timer (executed with a stand-in plugin:
`gateway/run_plugin_rewire.py:wire_platform_handlers`); on 0.23.2, and after an update that does not reach the
gateway, the old one stays until the restart, and an apply from `/policy` then runs the old version's code. The
apply says so and has to run again after the restart. A timer of the version before stays silent once the new
version's apply has run. Nothing is taken out either while
`withdraw_on_lost_second_line` is off, in a package-managed Hermes (the gateway's log and one direct message name
the server), or under `plugins.isolation: host` (no listener, no timer). `status` says which holds: "on" only while
the running gateway runs this version's check (its timer records version and process in `managed.json`), "on after
the next gateway restart" when the gateway still runs an older version's, and "on from the next apply" before
that; the gateway's log says once that it stands still while servers are let in and no apply of its version has
run. Messages that arrive before the check still run with the lost
profile's settings, and where the lost profile is the general member profile, so does everyone else the catch-all
route takes there (users on Hermes' allowlist, pairing, allowed bots): no member role lets them in. The
last member role is not taken out where Hermes would then let everyone in (`allow_all_users`, allowed channels,
with no user allowlist): the gateway says so instead, and the same when the role stays in the allowlist by an entry
the plugin did not write or when neither the policy store nor the plugin's record names it.

## What the plugin writes into Hermes' configuration

The routing and admission entries when an operator acts in `/policy` or on the CLI, and one narrowing write by
itself: when a member profile loses its `config.yaml` or the plugin's copy, the gateway takes that server's member
role and conversation channels out (above, `withdraw_on_lost_second_line`); the plugin's own settings when someone
signed in to Hermes' dashboard saves them on the settings page. All go through Hermes' own config writer
(`hermes_cli.config.atomic_config_replace`: atomic, comments kept), and each file is read back afterwards. On the
CLI the plugin also reads the result back through Hermes' gateway config loader and says when Hermes reads it
differently.

The plugin's own writes of the default profile outside a full apply (that withdrawal, the removals of a refused or
failed run) read the file again right before Hermes replaces it and start over when someone else wrote it in
between. A write by Hermes' own commands (`hermes config set`, the dashboard) in the moment between that comparison
and the replace can still be lost, and so can one made while an apply runs: do not edit `config.yaml` while an
operator action runs.

| File | Keys | Notes |
|---|---|---|
| default profile `config.yaml` | `profile_routes` entries named `ctx_discord_policy:…` | a catch-all route and one per operator; per server one for its members while they are let in or when its member profile is not the general one, and one per operator when its operators' profile is not `default` |
| | `multiplex_profiles: true` | final for Hermes' boot: without it (or with `false`, which Hermes reads like an unset key) Hermes' boot checks decide, and one that applies starts the gateway standalone, without the routes |
| | `discord.allow_admin_from`, `discord.group_allow_admin_from` | your operator ids |
| | `approvals.approvers: []` | for the whole profile, every platform: a card is answered by the person whose message started the turn, a listed approver or an admin of that chat (on Discord, your operator ids) |
| | `discord.history_backfill: false` | for the whole bot, until Hermes can turn it off per route; then the members' routes get `history_backfill: false` instead |
| | `discord.ignored_channels` | the channels you exclude |
| | `discord.allowed_roles`, `discord.free_response_channels` | after Finish: member roles, conversation channels |
| | `discord.mention_patterns`, `discord.shared_session_channels` | only once Hermes has these keys (below): the wake names of active servers, their conversation channels |
| | `plugins.entries.ctx_discord_policy.settings.*` | the plugin's own settings (operators among them), from the settings page |
| member profile `config.yaml` | `platform_toolsets.discord`, `gateway.strict`, `gateway.trust_recent_files` | members' turns get the plugin's tool and no MCP server; files in answers only from the media caches of the Hermes root's profiles, from no other folder of the host |
| | `terminal.cwd` | the profile's own working directory `<profile home>/ctx_discord_policy/workspace` |
| | `memory.memory_enabled: false`, `memory.user_profile_enabled: false` | the profile's `MEMORY.md` and `USER.md` stay out of members' system prompt |
| | `display.credits_notices: false` | Hermes' notices about the provider account (with a Nous provider: credits used of the cap, a spent grant, depletion) are not sent into members' chats |
| | `plugins.auto_apply: false` | Hermes does not update the profile's plugins by itself: without the key, Hermes 1.0.4 and newer apply each update the gateway's daily check finds for the profile and load the new code into the running gateway. Update the member profile's plugins yourself (`hermes -p <profile> plugins update ctx_discord_policy`, in the order the upgrade notes give) |
| | `skills.disabled`, `skills.platform_disabled.discord` | every skill Hermes finds for the profile (a member who types `/<skill>` or a skill bundle's `/<name>` would load it; only the first list stops Hermes' own skill `hermes-agent`) |
| | `agent.disabled_toolsets` | every toolset Hermes could give a member's Discord turn but the plugin's own: the toolsets Hermes knows and what its resolver adds for the profile (`x_search` with xAI credentials, other plugins' toolsets, newly shipped ones), computed anew on every apply; your own entries stay |
| | `plugins.disabled` | every plugin Hermes' default installer put into the profile that is not a quiet platform plugin (since Hermes 1.0.0 the Google model provider `google` and Hermes Mobile `hermes-mobile-app-connector`, which a new profile gets installed and enabled): Hermes' disable wins over `plugins.enabled`, so none of their code runs for members' turns. Hermes keeps them in `plugins.enabled` and `hermes doctor` notes that both lists name them: in a member profile, do not follow its advice to enable them. A member profile whose model runs through `google` (Gemini since Hermes 1.0.0) then gets no answer from it: give member profiles another provider. Your own entries stay |
| member profile home | the folder `ctx_discord_policy/workspace` with an empty git repository | created before the `config.yaml` that names it, given back by `release` while it is unchanged; Hermes looks for the nearest git repository upwards from there, so a repository your Hermes home lies in stays out of members' turns |
| operators' profile `config.yaml` | `approvals.approvers: []` | for a profile you choose for your own turns in a server (whole profile, as above) |

Entries already there stay the operator's: the plugin records in `plugin-data/ctx_discord_policy/managed.json`
which list entries it added and which single values it changed (with the value before), and changes or removes
only those. A key Hermes reads from several places (`discord:` and `platforms.discord.extra:`, for example) is
managed only where it is set; set in two places, the plugin refuses until you keep one. A package-managed
Hermes (`hermes_cli.config.is_managed()`) gets nothing written: the plugin says so and shows the entries
(`plan`).

A member role that is already in `discord.allowed_roles` (or `DISCORD_ALLOWED_ROLES`) without the plugin having
written it keeps its server pending: remove it there, then finish. While Hermes' allowlist holds a member role of
a known server that the plugin did not write or no longer owns, deactivating or `uninstall` keeps that server's
routes, the catch-all route and `multiplex_profiles`; the report names the role. Remove it by hand, then `apply`.
Never delete `managed.json`: if it is damaged, restore it from a backup or repair its JSON.
Keep the whole directory `plugin-data/ctx_discord_policy/` (`policy.json` with `managed.json`) in your backups:
if it is lost, the plugin's routes that `config.yaml` still holds stay, with the catch-all route and
`multiplex_profiles`, while `discord.allowed_roles` or `DISCORD_ALLOWED_ROLES` holds any entry the plugin did not
write; restore the directory, or take the member roles out by hand, then `apply`.

A member or operators' profile whose `config.yaml` cannot be prepared (unreadable, or a value such as
`approvals: off`), or a member profile whose working directory cannot be created, is left as it is: the servers
that use it stay pending and no new route leads there, while a pause or a removal still takes members out. An apply
writes the member profiles before it decides anything (that only narrows) and checks each again as written, Hermes
asked anew about the home on disk: that check lets their servers in. A member profile whose `config.yaml` cannot be
written (or does not read back as written) fails its check, its servers are not let in, and the run goes on. An
operators' profile whose `config.yaml` cannot be written (or does not read back as written) ends the run
with an error, and the run still writes the default profile's removals instead of its planned file: the servers it
does not let in, and those that depend on a profile it did not write, lose their member roles, conversation
channels and wake names; nothing is added and no route changes. A
member profile whose check ends in an error (a folder of its home that cannot be read) counts as failing it, the
same way, and so does one with a file of its home the check cannot read: not a regular file (a folder, a FIFO),
larger than 1 MiB, or not text where the check needs it (a `HEAD` of the working directory that is not UTF-8). Every
admission also needs the general member profile (the catch-all route's target) to pass its check.

Every action first records the change in the plugin's store (`policy.json`), then writes Hermes'
configuration. When that write fails or is refused (a file that does not parse, a package-managed Hermes, a key
set in two places, a new route into a member profile that fails its check, a member or operators' profile that
cannot be written), the change stays recorded as wanted: `status`, `plan` and `/policy` → Status show the entries
that differ, and **Apply configuration** there (or `hermes ctx-discord-policy apply`) writes them once the cause is
fixed. Such a record never lets members in (a member role is written only as in Finish above). A refused route or
a profile that cannot be written does not hold up a pause or removal (the removals are written, above); but where
the default profile's own file cannot be written (it does not parse, a package-managed Hermes, a key set in two
places), a pause or removal leaves Hermes' configuration, and with it the members, as they were until it is
applied. While the plugin is loaded in the profile Hermes routes their messages to (the member profile, Install),
`pre_gateway_dispatch` already drops the messages of non-operators in a server that the store holds as pending,
paused or removed, and `pre_llm_call` ends their turns there, also one that never passed `pre_gateway_dispatch`;
`/policy` shows who is let in from the plugin's record of the admission entries it wrote into Hermes'
configuration (`managed.json`), not from the store.

`hermes ctx-discord-policy uninstall` takes every server out and gives back the default profile's entries;
after a gateway restart `hermes ctx-discord-policy release` gives back what it wrote into member and operator
profiles (not earlier: a running gateway may still route there). `uninstall` refuses, before it writes anything,
while it would leave the bot more open than it is: when it would take the catch-all route out while Hermes lets in
people without a member role (users on its allowlist who are no operator, `*`, allow-all or the members of allowed
channels where no user or role allowlist is left, other bots, roles the plugin does not manage, pairing), or empty an admin list (Hermes then treats
everyone as an admin of the bot's commands) while Hermes lets in someone besides the operators. Pairing counts
unless no pairing approval is on file and `unauthorized_dm_behavior` is `ignore` or `decline`.
`gateway.require_profile_route` does not count: no released Hermes reads it. `uninstall --yes` goes ahead all the
same; `uninstall --dry-run` shows what it would write and the same findings. The bot-wide
`discord.history_backfill: false` stays in `config.yaml` after `uninstall` (handed over to you, no longer the
plugin's).

## Without the plugin

The plugin can be disabled, removed or fail to load: Hermes keeps applying the configuration. What goes away
with the plugin: the guidance, name and language of each server, the quoted links, the members' channel-history
tool (its toolset is unknown to Hermes then, so it gives nothing), the filter on members' answers (paths and
pings), and the second line of checks. What a member can reach then, in three lists (executed on Hermes 0.23.2,
0.23.5, 0.23.6, 1.0.0, 1.0.4, 1.0.5, 1.0.6 and main unless marked "read"; the contract suite turns red when Hermes
changes one of them):

**Holds without the plugin**, through the configuration the plugin wrote:

- **Routing and admission.** Members are let in by their role and run in the member profile; members of a server
  you did not activate, and direct messages of members, get no turn.
- **Tools, commands and cards.** Members' turns get none of Hermes' own tools; Hermes refuses their commands and
  their answers to your approval and question cards. Without the plugin Hermes no longer knows its toolset and reads
  the member profile's Discord list on another path, on which it adds `x_search` when xAI credentials are present;
  `agent.disabled_toolsets` takes that off, with every other toolset Hermes knew at the last Apply. Condition: an
  Apply after every Hermes update and every plugin you install that brings a toolset Hermes turns on for Discord;
  until then a member's turn can get it (and the check fails, so with the plugin loaded it is closed).
- **Files of the host in answers.** With `gateway.strict` and `gateway.trust_recent_files: false`, an answer to a
  member attaches no file outside Hermes' media caches, one written long ago or just now.
- **The working directory, memory and context files.** `@file:`, `@folder:`, `@diff` and `@git:` with a relative
  path, and the context files of the system prompt (`AGENTS.md`, `CLAUDE.md`, ...), resolve in the profile's own
  empty folder, not in the home folder of the user the gateway runs as or a repository around your Hermes home;
  the profile's `MEMORY.md` and `USER.md` stay out of the system prompt.
- **Skills.** No skill of the prepared profile reaches a member's turn, Hermes' own `hermes-agent` included: not
  by `/<name>`, not behind leading `@image:`/`@FILE:`/`@Url:` lines, not as a stacked command, through a skill
  bundle or while a turn of the session runs. Condition: an Apply after every change of the profile's skills; a
  skill added later can be loaded until then (and makes the check fail, so with the plugin loaded it is closed).
- **The channel history.** With `discord.history_backfill: false`, which the plugin writes for the whole bot,
  no channel history joins a member's turn. The message a member replies to does, whoever wrote it: Hermes quotes
  its text into the turn, and the text of its text attachments (`.txt`, `.md` and the like) as well — on Hermes
  1.0.0 and earlier and on Hermes `main` before 2026-12-09; since NousResearch/hermes-agent#165870 (merged into
  `main` on 2026-12-09) a text file attached to a message someone else wrote is cached and noted by path instead
  of inlined.
- **A broken `config.yaml`.** Hermes serves the last good copy it kept, and an Apply has Hermes write that copy of
  the file it prepared (Hermes 1.0.1 and newer keep none of a file their shared parse cache answers for, which in
  the process that applied is every later load), unless a wider version of the file is loaded later.

**Holds only while the plugin is loaded** (`pre_gateway_dispatch`, `pre_llm_call` and the check at run time), in
the profile a member's message is routed to: Hermes asks that profile's plugins (executed on Hermes 0.23.2, 0.23.4,
0.23.5, 0.23.6, 1.0.0, 1.0.4, 1.0.5, 1.0.6 and main), so for members that is the member profile (Install), and the default profile only for a
message that lands there:

- **`@url:`.** Hermes fetches the page a member names from the host, whatever the member profile says (read:
  with its own check against private addresses, through the web backend it is configured with; Hermes turns `@`
  references off only in its hosted scope, not by a setting of a profile).
- **Other members' attachments.** Besides the working directory, Hermes lets `@file:` and `@folder:` with an
  absolute path into the member profile's staging folders (`cache/` with its documents, images and audio,
  `images`, `attachments`, `composer-pastes`) and, on Hermes 1.0.0 and older, into the `composer-pastes` folder of
  the Hermes root (Desktop pastes at that root; since Hermes 1.0.1 a member's routed turn is refused another
  profile's files, the root's included). There Hermes keeps the attachments of every member routed into that member
  profile.
- **Documents of every profile's cache in answers.** Hermes attaches a file from the media cache of any profile of
  the Hermes root to an answer that names its path, whatever the profile's `gateway.strict` says
  (`gateway/platforms/base.py:validate_media_delivery_path` trusts those caches "regardless of mode"): a `MEDIA:`
  line in a member's answer attaches a document of the member profile's cache, of the default profile's or of
  another profile's. A member gets the paths of the member profile's cache with `@folder:` (above). `@file:` and
  `@folder:` do not reach the default profile's or another profile's cache, and a member's turn has no tool that
  lists them; Hermes names a cached document `doc_<12 random hex digits>_<name>` (read:
  `gateway/platforms/base.py:cache_document_from_bytes`), so a member needs that exact path from elsewhere. With the
  plugin loaded, the answer loses its `MEDIA:` lines and host paths before Hermes reads them (below).
- **What the check finds after an Apply.** An administrator's managed overlay or managed `.env`, a `${VAR}`
  reference out of place, a `gateway.json` with settings, a new skill, a toolset a Hermes update or another plugin
  brings, or any other widening of the member profile made after the Apply: an Apply refuses such a profile (or,
  for a skill or a toolset, turns it off), but without the plugin a change made later takes effect.
- **A member profile that loses its `config.yaml`** (deleted, or broken with no good copy for Hermes to fall
  back to) runs with the platform's default tools: Hermes reads a routed profile's missing config as empty
  (`gateway/run.py:_load_gateway_config`, `hermes_cli/tools_config.py:_get_platform_tools`). With the plugin
  loaded, members' messages routed to a profile that fails its check are dropped, but only until Hermes loads that
  profile's plugins again (a gateway restart): the lost `config.yaml` also enabled the plugin there, so then no copy
  of it runs in that profile and its members' messages are not dropped. `status` reports it either way. With the
  plugin loaded in the bot's profile and `withdraw_on_lost_second_line` on (the default), the gateway takes that
  server's member role out of Hermes' allowlist within about 30 seconds ("When a member profile loses the plugin").
- **Hand edits after activation** (the catch-all route removed, `multiplex_profiles` turned off, a role added by
  hand) take effect without the plugin noticing. With the plugin loaded, a non-operator's message that does not
  land in a checked member profile is dropped where it lands, in the default profile or in another profile the
  plugin is loaded in; `status` shows where the plugin's own entries differ, but a role or user added by hand
  (`allowed_roles`, `allow_from`) it neither reads nor reports.
- **A pause or removal whose write failed**: with the plugin loaded, members of a server the policy store holds as
  pending, paused or removed are dropped, and their turns in the member profile end in `pre_llm_call`.
- **Paths and pings in answers.** With the plugin loaded, `MEDIA:` directives, host paths and pings in a member's
  answer are neutralised before Hermes reads them; in member profiles the plugin registers that filter with
  `hold_stream`, so the answer is sent once, after the filter, instead of streaming.

So **without the plugin a member can read the attachments of other members of the same member profile and, on
Hermes 1.0.0 and older, the Desktop pastes in the Hermes root's `composer-pastes` folder** with `@file:` or
`@folder:` and an absolute path,
**have the host fetch an address** with `@url:`, **and have an answer attach a document of any profile's cache**
whose path they name. The absolute path is no hurdle: the system prompt names the
working directory `<profile home>/ctx_discord_policy/workspace`.
Separate member profiles per server limit what a member reaches of members' attachments to those of that server's
members, as long as a server's member profile is not the general member profile (nor another server's): the catch-all
route takes everyone else Hermes lets in (other users on Hermes' allowlist, pairing, allowed bots) into the general
member profile, in every server and in direct messages, so the members of a server that runs there share their
attachments with all of them. `activate` makes the first server's member profile the general one when none is set;
choose another for the server or for the bot (`/policy`, the settings page, or `hermes ctx-discord-policy profiles`
and `general-profile`). The default profile's and other profiles' attachments are out of reach of `@file:` and
`@folder:`; an answer that names one of their documents still has Hermes attach it (above). On Hermes 1.0.0 and
older they do not close the `composer-pastes` folder of the Hermes root, where Hermes Desktop keeps the large text
pastes of the default profile's sessions: every member profile reaches it there. No setting of the profile moves or closes these folders (read: Hermes fixes
their paths), and the plugin does not shorten how long Hermes keeps attachments there.

How the loaded plugin holds them back: `pre_gateway_dispatch`, in the member profile's copy of the plugin, drops a
non-operator's message when its text, any text Hermes joins to it before it expands references (the channel history
it backfills, the text attachments it inlines, those of the message replied to included, and the sender's display
name as Hermes labels the message with it in a shared session, `[`, `]` and `|` dropped), the text of the message
replied to or the names of attachments carries an `@` reference Hermes' own parser would expand, or when Hermes
reads its command as a skill or skill bundle of the member profile; the member gets a short reply, at most one a
minute per member and chat. `pre_llm_call` in a member profile ends a member's turn whose text carries such a
reference or Hermes' marker of an expansion, every member turn there while the profile fails its check, and every
member turn of a server the policy does not let in (pending, paused, removed): that covers text that never passed
`pre_gateway_dispatch` (a command sent while the session runs a turn, which Hermes handles past that hook, and a turn
Hermes takes from its queue after a restart; a message sent while a turn runs passes it, through Hermes' session
authority) and text Hermes adds after it (an image's description, a voice message's transcript). Since
NousResearch/hermes-agent#165870 (Hermes 1.0.1) Hermes itself expands references only in the text the sender typed
and keeps the rest literal (the label, the history, a description, a transcript); the plugin still drops and ends
these turns on every Hermes, for the releases before.

**Does not hold, even with the plugin loaded:**

- **References Hermes expands before `pre_llm_call`.** For a command sent while the member's session runs a
  turn, and on Hermes 1.0.0 and older for an image's description and a voice message's transcript, Hermes has
  fetched the `@url:` page (with its check against private addresses) and read the file by the time the plugin ends
  the turn; the model and the member do not get the content, the refusal is the answer.
- **A reply that quotes a message with `@` reference text** is dropped as well (closed on purpose; a false alarm
  is possible). A reply to a message that contains `--- Attached Context ---` or `--- Context Warnings ---`
  (Hermes' marks of an expansion) is ended by `pre_llm_call`: anyone can have members' replies to their message
  refused by writing one of them into it.
- **What Hermes keeps of an ended turn** (read): when `pre_llm_call` ends a member's turn, Hermes stores the text it
  had prepared, expanded content included (another member's attachment, a fetched page), in the member profile's
  session database as what the member typed (`state.db`, `display_metadata`, `withheld_prompt`). It does not reach
  the model, in that turn or a later one; your transcript view shows it, and it stays as long as the session does,
  whatever Hermes clears from its attachment cache.
- **A member session that runs across a change** of `terminal.cwd`, the memory settings or
  `display.credits_notices` (the upgrade to 4.1.0 is one) keeps the agent the gateway holds for it, with the
  system prompt it was built with, until the gateway restarts ("Upgrading from 4.0.0").
- **A widening the check's inputs do not show** (Hermes' resolver, the administrator's managed overlay, a skill's
  text) counts as checked for up to 10 seconds at run time (`CHECK_TTL`, "When it runs").
- **`pre_llm_call` has a time limit in Hermes** (read on Hermes 0.23.2 and main): Hermes waits at most
  `plugins.hook_callback_timeout` (30 seconds by default) for a callback of that hook, runs the turn without its
  answer when it takes longer, and then skips that callback for 60 seconds, so a refusal there falls away. The
  plugin's checks in that hook take far less than a second; keep that setting well above one.

## Before you start

- Hermes 0.23.2 or newer with the Discord platform (Discord's role allowlist follows `config.yaml` from there on).
- One Hermes profile for members: `hermes profile create <name>` (a new one, not a clone of yours), with a model
  it may use (`hermes -p <name> model`). The plugin does not copy credentials; members' turns run on that
  profile's provider and bill. `hermes profile create` itself copies your default profile's `.env` (without the
  bot's tokens), its `auth.json` and its `stt`, `tts` and `voice` settings into the new profile (read:
  `hermes_cli/profile_provision.py`, `mirror_launch_credentials`): expect the check to name what of that a member
  profile may not carry, such as a speech provider that is a command or a key that is not a model provider's, and
  remove it there or allow it ("The member-profile check").
- Plugins running in the gateway process, Hermes' default. Under `plugins.isolation: host` Hermes loads the
  plugin in a plugin host: there is no `hermes ctx-discord-policy` command (Hermes adds no plugin commands from
  the plugin host), `/policy`, the message listener and the check that takes members out when a member profile
  loses the plugin are not active (Hermes runs no Discord platform handler there), the settings page still opens, and `hermes plugins info ctx_discord_policy` reads "Runs in: plugin
  host". The configuration the plugin wrote earlier keeps protecting.
- A Discord application with the **Message Content** and **Server Members** intents, as Hermes asks for
  (Hermes requests the Server Members intent when it connects with a role on its allowlist).

## Install

```bash
hermes plugins install GottZ/ctx/integrations/hermes/plugin/ctx_discord_policy --enable
```

Install it in the member profile too, and in every profile your own turns run in. The member-profile check requires
the member profile's copy (installed and enabled), and a member profile without it is not let in: Hermes asks the
plugins of the profile a message is routed to, so the second line on members' messages (`pre_gateway_dispatch`) and
turns (`pre_llm_call`), the guidance, the history tool and the answer filter all run in the member profile's copy:

```bash
hermes -p <profile> plugins install GottZ/ctx/integrations/hermes/plugin/ctx_discord_policy --enable
```

`--ref <commit>` (the full 40-character commit) installs one exact commit everywhere. Restart the gateway
afterwards. After every update of the plugin, check each member profile with the installed version first (`hermes
ctx-discord-policy check-profile <profile>`) and fix what it finds until it passes, since the gateway's start acts on
some of it (Hermes installs a feature that left its core into a profile that uses it); then restart the gateway,
then apply once (`/policy` → Apply configuration, or `hermes ctx-discord-policy apply`), also when nothing else
changes: the check of "When a member
profile loses the plugin" stays off until an apply of the installed version has run in a gateway that runs it
(`status` and the gateway's log say so). An apply from `/policy` in a gateway that still runs the version before the
update runs that version's code; it says so, and its stamp does not hold after the restart. The CLI runs the
installed version. `hermes plugins install` (and `hermes plugins update`) also has a running
gateway reload the profile's
plugins at once (read: `hermes_cli/plugins_activation.py`, `gateway/run_plugin_rewire.py`): the plugin's hooks are
active from then on, before the restart. From Hermes 1.0.4 on the reload also wires the bot's platform handler of
the new version (`/policy`, the message listener, the timer of "When a member profile loses the plugin"); on 0.23.2,
and where the update does not reach the running gateway, that handler starts with the restart
(`gateway/platforms/base.py:_wire_plugin_handlers`).
For the settings page, turn on the plugin's desktop half in Hermes Desktop.

## Set up once

1. **Operators.** Put your Discord user id into the default profile's configuration:

   ```bash
   hermes config set plugins.entries.ctx_discord_policy.settings.operators '["<your Discord user id>"]'
   ```

   Hermes Desktop has the same setting under Settings → Plugins → ctx_discord_policy, and the plugin's settings
   page edits it too. `/policy` reads the list on every click; routes and admin lists follow a change once an
   operator applies it (`hermes ctx-discord-policy apply`, or any action in `/policy` that writes the
   configuration) and the gateway restarts. Without an operator no server's members are let in (an empty admin
   list would turn Hermes' command gating off).
2. **Invite the bot** with the `bot` and `applications.commands` scopes (`/policy` is a slash command per
   server):

   ```
   https://discord.com/oauth2/authorize?client_id=<APPLICATION_ID>&scope=bot+applications.commands&permissions=309237763136
   ```

   The permissions are View Channels, Send Messages, Send Messages in Threads, Create Public Threads, Read
   Message History, Embed Links, Attach Files and Add Reactions (Hermes uses threads and reactions itself; the
   plugin reads linked messages and the channel's recent messages).
3. **Activate a server**: in the server, `/policy` → **Activate…** (operators only; it asks for the member role
   and the member profile, shows what will be written, **Activate** writes it), restart the gateway, then
   `/policy` → **Finish activation**. On the host:

   ```bash
   hermes ctx-discord-policy activate <server id> --role everyone --members-profile <profile>
   hermes ctx-discord-policy finish <server id>
   ```

   (restart the gateway between the two). Server managers who are not operators can ask you from the same panel
   (**Ask the operator to activate**); you get a direct message.

## Everyday use

| You want to | In Discord | On the host |
|---|---|---|
| See servers, member profiles, the gateway, what is pending | `/policy` → Status | `hermes ctx-discord-policy status` |
| See what `apply` would change | `/policy` → Status (entries that differ) | `hermes ctx-discord-policy plan` |
| Bring Hermes' configuration to the plugin's state (after a hand edit, a changed operator list, a failed write) | `/policy` → Status → Apply configuration | `hermes ctx-discord-policy apply` |
| Check a profile for members | `/policy` → Profiles (only profiles that pass once prepared are offered; the others are listed with their first finding) | `hermes ctx-discord-policy check-profile <profile>` |
| Allow a setting the plugin's list does not classify in member profiles | the settings page → Operators → Member profiles | `hermes config set plugins.entries.ctx_discord_policy.settings.member_profile_keys "cron, env:MY_PROVIDER_REGION"` |
| Change a server's member role | `/policy` → Member role | `hermes ctx-discord-policy role <server id> everyone` |
| Run a server's members or your own turns there in another profile | `/policy` → Profiles, or the settings page → the server → Choose profiles (then Apply configuration) | `hermes ctx-discord-policy profiles <server id> --members <profile> --operators <profile>` |
| The member profile of the catch-all route | `/policy` → Profiles → General member profile…, or the settings page (then Apply configuration) | `hermes ctx-discord-policy general-profile <profile>` |
| Conversation and excluded channels | `/policy` → Channels | |
| Keep members out, and let them in again | `/policy` → Pause, Resume | `hermes ctx-discord-policy pause <server id>`, `hermes ctx-discord-policy resume <server id>` |
| Take a server out, with its settings | `/policy` → Remove… | `hermes ctx-discord-policy deactivate <server id> --purge` |
| Keep or move a server's settings | the settings page | `hermes ctx-discord-policy export --guild <server id>`, `hermes ctx-discord-policy import <file> --guild <server id>` |
| Remove the plugin's entries from Hermes' configuration | | `hermes ctx-discord-policy uninstall` (it refuses while that would leave the bot more open; `--yes` goes ahead), then after a restart `hermes ctx-discord-policy release` |

`hermes ctx-discord-policy --bot <application id> …` picks the bot when the policy store knows several. `/policy`
needs the Manage Server permission by default; server admins can open it to other members or roles under Server
Settings → Integrations. Whatever changes Hermes' configuration (Activate…, Finish activation, Pause, Resume,
Remove…, Member role, Profiles, Channels, Apply configuration) is for operators; server managers can change the
bot's name, reply language and guidance (Identity, Guidance) and ask for activation; wake names reach Hermes'
mention patterns, so operators set them (Identity → Wake words…). A changed
profile or operator list reaches the routes after the next gateway restart; until then members keep running in
the profile the running gateway routes them to, and the plugin's checks follow that profile too.

The settings page (Hermes Desktop: Settings → Plugins → ctx_discord_policy) is behind Hermes' own dashboard
sign-in. It edits the plugin's settings (operators and the additional settings of member profiles among them) and
each server's settings that stay inside the plugin: name and reply language, guidance, members' lanes, operator
turns, who manages the server, template overrides. It chooses a server's members' and operators' profile and the
general member profile from the profiles that can be chosen (as `/policy` offers them, refused where an apply
would refuse) and records the choice in the policy store only: Hermes' configuration follows when an operator
applies it (`/policy` → Apply configuration, or `hermes ctx-discord-policy apply`). What else reaches Hermes'
configuration (a server's state, member role, channels, wake names) it shows read-only, and its import leaves the
profiles and those out; activating, finishing and pausing are in `/policy` and on the CLI. The page never writes
Hermes' configuration beyond the plugin's own settings.

## Upgrading from 4.2.5

Update the plugin in every member profile and in the bot's profile, then run `hermes ctx-discord-policy
check-profile <profile>` for each member profile (the CLI runs the installed version). Where it finds something, fix
it and run `check-profile` again, until the profile passes, before you restart. Then restart the gateway, and only
then apply (`/policy` → Apply configuration, or `hermes ctx-discord-policy apply`), also where nothing changes, as
after every update. A member profile that passed under 4.2.5 fails only where

1. an entry at the top of its home, in `cache/`, `cache/scratch/`, `bot-desktop/`, `logs/`,
   `telemetry/shared_metrics/`, `runtime/`, `state/`, `backups/config/`, `sessions/`, `pending_messages/`,
   `rate_limits/`, `cron/`, `memories/`, `pending/memory/`, `pending/skills/`, `pastes/` or `proxy/` is a FIFO or a
   device, or a link into `/proc`, `/sys` or `/dev` (Hermes opens files there in a member's dispatch and turn, and in
   the commands an operator may let members run, without looking at what they are): remove it; or one of those
   folders, or `skins/`,
   `locales/`, `status_phrases/` or `proxy/`, cannot be listed by the gateway's user: let it list the folder; or
   a process other than the gateway has kept the lock of `runtime/active_sessions.lock` for 5 s (30 s where the
   kernel's list of locks names no holder), or holds a lease on
   a file Hermes reads: end that process (`fuser -v runtime/active_sessions.lock` in the profile's home names it); or
   those folders hold more than a million entries together: remove old entries (the request dumps Hermes writes to
   `sessions/` at every failed model call, `request_dump_*.json`, and keeps unless `sessions.auto_prune` is on; old
   session transcripts, rotated logs);
2. a file of Hermes' own state it reads whole in a member's dispatch or turn is too large: `models_dev_cache.json` or
   `cache/plugin-catalog.json` above 16 MiB, or `.managed`, `models_dev_cache.etag`, `plugins/.install-metadata.json`,
   a file of `bot-desktop/` Hermes reads (`launcher.pid`, `lease.json`, `sandbox.json`), `runtime/active_sessions.json`,
   `state/rich_sent_index.json`, `log_hash_salt`, `ESTOP`, `cache/left-core-notices.jsonl`, `sessions/sessions.json`,
   `rate_limits/nous.json`, `skills/SKILL.md`, `cron/suggestions.json`, `memories/MEMORY.md`, `memories/USER.md`, a
   record of `pending/memory/` or `pending/skills/`, `proxy/iron-proxy.pid`, `proxy/mappings.json`,
   `pastes/pending.json`, any other `*.json` at the top of the home or any other file in `cache/` (but a `*.jsonl` or
   `*.log`) above 1 MiB, or all the files Hermes reads whole above 32 MiB together: remove it (Hermes fetches its
   caches again; Hermes keeps the memory files far smaller, a few KB); a file of `pending_messages/` above 1 MiB: those are messages Hermes
   keeps while its session database fails, each far smaller, so one that large is none Hermes wrote: move it out of
   the folder (do not delete the others: Hermes writes them back to the session database once it works again);
3. one of its YAML files holds a number of more than 64 parts separated by colons (`1:00:00:...`, or any value with
   as many colons under an explicit tag), more than 64 keys of one hash (numbers chosen so), more than 1 MiB of text
   once its aliases are written out, or keys of more than 1 KiB along one path: write the value as a plain number,
   the keys as text, the file without such aliases; or a value of its `.env` or `.op.env` grows beyond 256 KiB with
   its `${...}` references filled in (1 MiB together), or its `config.yaml` holds more than 16 references: write the
   values out; or its `.env` and `.op.env` hold more than 1 024 lines with a value together (a name set again counts
   again), or one of them more than 16 384 lines (as Hermes' parser ends a line: at CR LF, at LF and at CR): take out
   the lines a member profile does not need; or a text of its
   language overlay (`locales/`) has a format field of a width or precision above 64, or one taken from another
   field, or more than 12 fields or 4 096 characters: write the text without it;
4. `config.yaml` and the YAML at the top of its home and in `status_phrases/`, `locales/`, `skins/` and `proxy/` hold
   more than 20 000 values or 128 KiB together (a file that does not parse to its end counts with what it holds up to
   there), its `config.yaml` more than 1 000 values or an `extra_body` there more than 64, or all YAML the check reads
   (with the good copies of `config.yaml`, the plugins' manifests and the skills' frontmatter) more than 512 KiB or
   25 000 values: take out what a member profile does not need. The preview (`plan`, `/policy`, the choice of a member
   profile) judges `config.yaml` as the plugin is about to write it, with these bounds: a profile of very many skills
   (each is named twice there, about 450 skills reach 1 000 values) fails the preview now, as it failed the apply's
   check of the written file under 4.2.5 and the first build of 4.2.6.

The withdrawal's timer reads a member's `config.yaml` as under 4.2.5 (up to 1 MiB, 100 000 values with its aliases
written out): the bounds of what a member's turn may load are the check's, which refuses such a profile, not a lost
second line. What Hermes' reader builds in more than linear time (a number of many colons, keys of one hash, text
that grows with its aliases) counts as a file it cannot read, as for the check.

The other way round, a copy of `config.yaml` Hermes never loads (one under `backups/config/` of another kind than
`good`, or one beside the file) no longer fails a profile. Two findings read otherwise: a `config.yaml` with two keys
of one mapping that read as one text is named as such (before: "missing or cannot be read", with "not in
plugins.enabled" beside it), and a name of `.env` or `.op.env` that is not on the plugin's list names the entry that
allows it (`env:<NAME>` in `member_profile_keys`; `OP_SERVICE_ACCOUNT_TOKEN` in `.op.env`, Hermes' 1Password path,
is one such name).

## Upgrading from 4.2.4

Update the plugin in every member profile and in the bot's profile, then run `hermes ctx-discord-policy
check-profile <profile>` for each member profile (the CLI runs the installed version). Where it finds something, fix
it and run `check-profile` again, until the profile passes, before you restart. A member profile whose
`platform_toolsets.discord` names `spotify` or another toolset of a feature that left Hermes' core is fixed by `hermes
ctx-discord-policy apply`, which from 4.2.5 on writes the member profiles first and asks Hermes again before it lets
anyone in; run it before the restart, since the gateway's start installs that feature's plugin into the profile. Then
restart the gateway, and only then apply (`/policy` → Apply configuration, or `hermes ctx-discord-policy apply`), also
where nothing changes, as after every update. A member profile that passed under 4.2.4 fails only where

1. one of its YAML files (`config.yaml`, a manifest under `plugins/`, a skill's frontmatter) holds aliases that expand
   beyond 100 000 values, or nesting deeper than 100, as only ruamel's C parser reads it (a tab after a key's colon,
   for one): Hermes' loader reads it that way;
2. one of those files starts with more than one byte order mark: save it as UTF-8 with one at most;
3. its `config.yaml` holds two keys of one mapping that read as one text (`1` and `"1"`);
4. on Hermes 0.23.2, its `.env` sets a name one of Hermes' two readers of the file reads otherwise
   (`'DISCORD_BOT_TOKEN'=x`); the finding names it as the other reader reads it;
5. a YAML file at the top of its home or in `status_phrases/`, `locales/`, `skins/` or `proxy/` (Hermes reads them
   in a routed turn: status phrases, the language overlay, the skin, `profile.yaml`) holds aliases beyond 100 000
   values or nesting deeper than 100;
6. a `display` status phrase section names files (`display.status_phrases.path` or `paths`, also per platform and as
   `generic_status_phrases`): write the phrases into the section instead; or `display.skin` is no plain name (a
   path): put the skin into the profile's `skins/` and name it;
7. its `SOUL.md` (Hermes reads it whole in every routed turn) is no regular file, larger than 1 MiB or a link into
   `/proc`, `/sys` or `/dev`; its `.op.env` (a second dotenv layer Hermes reads beside `.env`) sets a name `.env` may
   not; or a copy of its `config.yaml` under `backups/config/` is beyond the YAML bound.

## Upgrading from 4.2.3

Update the plugin in every member profile and in the bot's profile, then run `hermes ctx-discord-policy
check-profile <profile>` for each member profile (the CLI runs the installed version; so does `hermes
ctx-discord-policy status`). Where it finds something (the list below), fix it and run `check-profile` again, until
the profile passes, before you restart: the gateway's start acts on some of what a finding names. A member profile
whose `platform_toolsets.discord` names `spotify`, for one, gets the Spotify plugin installed into it by Hermes when
the gateway starts, before an apply can refuse the profile (item 2). Then restart the gateway, and only then apply
(`/policy` → Apply configuration, or `hermes ctx-discord-policy apply`), also where every member profile passed and
nothing changes: the check that takes
members out when their member profile loses the plugin acts only after an apply of the installed version, in a
gateway that runs it ("When a member profile loses the plugin"); until then it is off, and `status` and the
gateway's log say so. An apply from `/policy` before the restart can run 4.2.3's code (Hermes 0.23.2, or an update
that did not reach the running gateway), which records 4.2.3 and does not say so: apply again after the restart. The apply writes nothing new for 4.2.4 into the member profiles, so a member profile that passed before fails
only where it carries one of the following; each finding names the key or the feature. Remove it there and check the
profile again (before the restart, as above):

1. A key in a platform block of the member profile that is not one of the reviewed settings (for Discord, Slack,
   Telegram, Matrix and Mattermost) or `channel_overrides`, or any key of the block of a platform the plugin did not
   count as one before (irc, teams, line, google_chat, a2a, buzz, ntfy, photon, raft, simplex, homeassistant,
   yuanbao), and a `gateway.<name>` block under another case or a manifest name (`gateway.Discord`). An entry in
   `member_profile_keys` no longer opens one: Hermes switches such a platform on from its credentials there.
2. `browser.cloud_provider: camofox`, `CAMOFOX_URL` in the `.env`, or a toolset Hermes reads as use of a feature that
   left its core in `platform_toolsets` or `toolsets`. Also in the member profile's own `platform_toolsets.discord`,
   which an apply replaces with the plugin's list: while that list is on disk Hermes would install the feature's
   plugin at its next start. 4.2.4's apply refused such a profile before it wrote anything, and the name had to come out
   of that list by hand; from 4.2.5 on `hermes ctx-discord-policy apply` writes the plugin's list there first (before
   the restart, as above).
3. A `.env` name that switches a platform on (`RAFT_PROFILE`, `QQ_APP_ID`, `HASS_TOKEN`, `MSGRAPH_WEBHOOK_ENABLED`,
   ...) or an environment spelling of a locked or required key (`HERMES_ALLOW_PRIVATE_URLS`, ...), even where an
   `env:<NAME>` entry allowed it before.
4. Anything Hermes counts as use of a feature that left its core (a Copilot or Gemini provider in a model route, a
   Spotify login in `auth.json`, `import-sync.json`, ...), where the profile's `config.yaml` does not rule out that
   Hermes installs the feature's plugin (Hermes installs it once per home: a profile Hermes 1.0 created with its
   default plugins records Google as installed, so a Google key or a Gemini side route there is no finding). Hermes
   would install that plugin into the profile by itself. For a Google key Hermes picks by itself because no main
   provider is set, set `model.provider` to the main provider (not `auto`). If Hermes already installed such a plugin, its folder is a finding as well:
   `hermes -p <profile> plugins remove <name>`.

## Upgrading from 4.2.2

1. **Update the plugin in every member profile first, then in the bot's profile, and apply at once** (`/policy` →
   Apply configuration, or `hermes ctx-discord-policy apply`):

   ```bash
   hermes -p <profile> plugins update ctx_discord_policy
   hermes plugins update ctx_discord_policy
   hermes ctx-discord-policy apply
   ```

   A member profile prepared by 4.2.2 fails the check until the apply has written `plugins.auto_apply: false`, and
   members get no answer until then. On Hermes 1.0.4 and newer Hermes may install this version by itself (its
   auto-update is on wherever `plugins.auto_apply` is not set, member profiles prepared by 4.2.2 included): then
   members get no answer from the moment their profile runs 4.2.3 until you apply. From then on Hermes no longer
   updates a member profile's plugins by itself: update them yourself, in this order, whenever you update the
   plugin.
2. A member profile that sets `voice.grok_live.discord: true` (for example because `hermes profile create` copied
   your `voice` settings into it) fails its check: remove the key there or set it to `false`. A `voice` key the
   plugin does not know (one a newer Hermes adds) is a finding now, as everywhere else; `check-profile` names it.
3. A member profile that sets `browser.allow_private_urls` to anything but `false`, or a mapping at a locked key
   (`skills.inline_shell: {…}`, `secrets.<manager>.enabled: {…}`), fails its check too: remove the key there. A
   `browser` key the plugin does not know is a finding now, as in `voice`.

## Upgrading from 4.2.1

Update the plugin in every member profile and in the bot's profile. A member profile that sets
`terminal.ssh_sync_files` or `terminal.ssh_passthrough_env` (Hermes main after 1.0.6) passes its check now; 4.2.1
named both as not classified. Where that kept a server's members out, an apply lets them in (`/policy` → Apply
configuration, or `hermes ctx-discord-policy apply`). `terminal.env_type`, which Hermes reads as the backend when
`terminal.backend` is absent, now passes only as `local`: an entry for it (or for `terminal`) in
`member_profile_keys` no longer lets another value through, and a member profile that carries one fails its check.

## Upgrading from 4.2.0

Update the plugin in every member profile and in the bot's profile, then apply (`/policy` → Apply configuration, or
`hermes ctx-discord-policy apply`). On Hermes 1.0.0 and newer the apply names the plugins Hermes installed into a
member profile by default that are no quiet platform plugin (`google`, `hermes-mobile-app-connector`) in its
`plugins.disabled`, so a member profile Hermes created that 4.2.0 refused passes now; `hermes doctor` then notes
that both of the profile's plugin lists name them, which is meant (do not enable them there). A member profile whose
model runs through `google` (Gemini) gets no answer from it then: give member profiles another provider. Each apply
also has Hermes write a good copy of every member profile's `config.yaml` (Hermes' `backups/config/` of that
profile).

## Upgrading from 4.1.x

From 4.1.0 this also does what "Upgrading from 4.1.0" below describes; follow the order here.

1. **Install or update the plugin in every member profile first**, and in the profiles your own turns run in. From
   this version on a member profile without the plugin's copy (installed and enabled) fails its check, and the next
   apply keeps its members out until the copy is there; `hermes ctx-discord-policy status` names each member
   profile without it, with the command.

   ```bash
   hermes -p <profile> plugins install GottZ/ctx/integrations/hermes/plugin/ctx_discord_policy --enable
   hermes -p <profile> plugins update ctx_discord_policy
   ```

   (the first where the copy is missing, the second where it is there).
2. **Then update the default profile, apply, and restart the gateway:**

   ```bash
   hermes plugins update ctx_discord_policy
   hermes ctx-discord-policy apply
   hermes gateway restart
   ```

   The apply and the restart turn on the new check that takes a server's members out when their member profile
   loses its `config.yaml` or the plugin ("When a member profile loses the plugin": nothing is taken out before an
   apply of this version has run once and the gateway runs this version's platform handler, which starts with the
   restart). To keep the plugin from writing without an operator, set `withdraw_on_lost_second_line` to false first
   (the settings page, Hermes Desktop's plugin settings, or
   `hermes config set plugins.entries.ctx_discord_policy.settings.withdraw_on_lost_second_line false`). The apply
   also takes out the plugin's routes that only repeat what the catch-all route and the operators' routes already
   do: a server's operator routes where its operators run in `default`, and the members' route of a server on the
   general member profile whose members are not let in. With the plugin's routes alone, who runs where does not
   change; the apply's report may ask for a restart all the same. Do the same restart after every later update of
   the plugin in the default profile.
3. `uninstall` now refuses while it would leave the bot more open than it is (What the plugin writes into Hermes'
   configuration); `uninstall --yes` goes ahead.

## Upgrading from 4.1.0

1. **Update the default profile first, then apply at once.** The update reaches a running gateway right away
   (Install, above), and with it the stricter check: a member profile prepared by 4.1.0 fails it until an Apply has
   written `agent.disabled_toolsets`, and members get no answer until then.

   ```bash
   hermes plugins update ctx_discord_policy
   hermes ctx-discord-policy apply
   ```

   With a pinned commit, `hermes plugins install GottZ/ctx/integrations/hermes/plugin/ctx_discord_policy --force
   --ref <commit> --enable` moves the pin instead of the update. **Apply configuration** (`/policy` → Status) does the
   same as `apply`. A list you set by hand (`agent.disabled_toolsets: [x_search]`, the way around 4.1.0's refusal on
   a host with xAI credentials) stays as it is; the Apply adds the rest, and `release` later gives back only what
   the plugin added. A list set with `hermes config set` is text (Hermes reads it as a list), which the plugin does
   not add to: write it as a YAML list in the member profile's `config.yaml`, then apply.
2. **Then update the member profiles and the profiles your own turns run in:**

   ```bash
   hermes -p <profile> plugins update ctx_discord_policy
   ```

   On Hermes 0.23.2 and 0.23.5 the members' channel-history tool is registered from then on (4.1.0 lost it there);
   new member sessions get it, a member session that is running gets it after a gateway restart (read: Hermes
   defers a plugin's tools loaded at run time to the next session, `gateway/run_plugin_rewire.py`).
   From 4.1.2 on, the member profile's copy also drops members' messages with an `@` reference or a skill command
   before Hermes reads them (up to 4.1.1 the hook did not run for a message routed to a member profile, CHANGELOG).
3. **No gateway restart is needed for the protection**: wherever 4.1.0 let members in, their turns got nothing but
   the plugin's toolset already; the Apply writes down what keeps it so without the plugin.

## Upgrading from 4.0.0

1. **Members get no answer until an operator applies the configuration** and the member profile passes the
   stricter check. With 4.1.0 loaded, the plugin checks member profiles against an allowlist and requires values
   4.0.0 did not write (`terminal.cwd`, `memory.memory_enabled`, `memory.user_profile_enabled`,
   `display.credits_notices`, every skill of the profile in `skills.disabled`, and from 4.1.1
   `agent.disabled_toolsets`); a profile prepared by 4.0.0 fails
   that, and the plugin drops members' messages routed there and ends their turns. Run **Apply configuration**
   (`/policy` → Status) or `hermes ctx-discord-policy apply`: the plugin writes those values and creates the
   working directory. Then `hermes ctx-discord-policy status` (or `check-profile <profile>`) names what still
   fails: remove those settings from the member profile, or allow the ones that are not locked
   (`member_profile_keys`, "The member-profile check"); a later Apply configuration lets members in again.
2. **Then restart the gateway** (`hermes gateway restart` for Hermes' gateway service). Members' `@` references
   resolve in the new working directory from their next turn on, also in a session that is running, and new
   sessions get a system prompt without the memory and context files. But the gateway keeps the agent of a member
   session that is running, and with it the system prompt that session was built with: the context files of the
   gateway's home folder and the profile's `MEMORY.md` and `USER.md` stay in it until the gateway restarts. After
   the restart, the session's next turn rebuilds its prompt, because the working directory the stored prompt names
   changed. `hermes sessions refresh-prompts` is not enough: it rebuilds a running agent's prompt without the
   context files, but with the memory files the agent read when it was built (all executed on Hermes 0.23.2,
   0.23.5 and main). The report of the Apply asks for the restart.
3. Changing a member profile no longer drops the members the running gateway still routes to the former one
   until it restarts, while the former one passes its check. While it fails, each Apply keeps the server's members
   out of Hermes' allowlist; that ends when the gateway restarts or when a later Apply finds the former profile
   passing, and the other conditions for letting members in (a route in force among them) still apply. `/policy`,
   the settings page and the CLI offer and accept only profiles that pass the check once prepared.
4. The settings page can choose profiles (the policy store only) and edit `member_profile_keys`.

## Upgrading from 3.x

3.x protected members by replacing methods of Hermes' Discord adapter, `GatewayRunner` and `TurnRunner`. 4.0
replaces none: after the upgrade, members are only let in once you have chosen a member profile and finished
the activation. Do steps 1 to 3 before you restart the gateway:

1. Create a member profile (`hermes profile create <name>`, a model for it) and install 4.0 in it, in the
   default profile and in every profile your own turns run in (Install).
2. See what the migration does:

   ```bash
   hermes ctx-discord-policy migrate --members-profile <profile> --role everyone --dry-run
   ```

   It lists per server what 4.0 drops (worklog, progress display, wake reaction and greetings, server models,
   the skill and knowledge lanes) and changes (an active server becomes pending; its 3.x profile becomes the
   profile of your own turns there; linked messages are no longer quoted into your own turns until you switch
   that on in `/policy` → Operator turns; the 3.x route is replaced), and what it would write. `--role` takes
   `everyone` or a role id and applies to every server of the bot it acts for (`--bot`, above);
   `--members-profile` becomes the general member profile. Change a single server later with `role` and
   `profiles`.
3. Run it without `--dry-run`: the store moves to schema 2 (a copy of the 3.x file is kept next to it as
   `policy.json.bak-1-<time>`). With a general member profile (`--members-profile`), 4.0's routes replace the 3.x
   route; without one the run removes the 3.x route and writes no route of 4.0 until you set one
   (`hermes ctx-discord-policy general-profile <profile>`).
4. Restart the gateway, then `hermes ctx-discord-policy finish <server id>` (or `/policy` → Finish activation)
   for each server.

Until a server is finished its members get no turn: Hermes does not admit those whom only 3.x let in (outside
Hermes' allowlist), and the 4.0 plugin in the bot's profile drops every non-operator's Discord message that
Hermes does not route to a member profile that passes its check, so the 3.x route hands nobody the profile it
led to. The settings `bot_messages` and `locked_profiles` are no longer read (CHANGELOG).

## Waiting on Hermes

Some 3.x behaviour needs Hermes changes ([NousResearch/hermes-agent#155908](https://github.com/NousResearch/hermes-agent/issues/155908)
and open pull requests). The plugin probes for each and uses it once Hermes has it, without a version check:

| Until Hermes has | The plugin | Probe |
|---|---|---|
| `profile_routes[].history_backfill` (#155908, ask 1) | turns Discord's history backfill off for the whole bot, your turns included: members would otherwise get the channel's recent messages, also ones they cannot read | a `history_backfill` field on Hermes' `ProfileRoute` |
| routes that follow `config.yaml` (#155908, ask 2) | asks for a gateway restart after a route changes (activation, profiles, operators) | `ROUTES_FOLLOW_CONFIG` in `gateway.profile_routing` |
| silence for unaddressed messages in conversation channels (#160365) | tells the model to answer every message in a conversation channel briefly (a silence marker would draw Hermes' notice) | Hermes ships `plugins/platforms/discord/reply_policy.py` |
| `discord.shared_session_channels` (#151983) | runs each member of a conversation channel in their own session | the key in Hermes' Discord defaults |
| `discord.mention_patterns` (#66836) | keeps a server's wake names for the context only; members address the bot by mention or reply | the key in Hermes' Discord defaults |

Hermes has no toolset list per platform that it reads as complete whatever is registered: until it has one, the
plugin turns off every other toolset Hermes knows in each member profile (`agent.disabled_toolsets`), and a toolset
that a Hermes update or another plugin brings reaches members' turns without the plugin until the next Apply.

`hermes ctx-discord-policy status` lists what the running Hermes has.

Not in Hermes, and not probed: a setting that turns members' `@` references off for a profile, `@file:` and
`@folder:` limited to the attachments of the member's own turn in a profile's staging folders, and a setting that
keeps a profile's answers from attaching files of the media caches (Hermes trusts the caches of every profile of the
Hermes root whatever `gateway.strict` says; the only other switch, its host feature `media_delivery`, is off in a
hosted scope alone, not by a setting of a profile). Until then only the loaded plugin holds those back ("Without
the plugin").

## Safety in short

- **The boundary is Hermes' configuration**, in a pattern Hermes documents. It is not a tenant boundary:
  members the bot admits are inside Hermes' trust envelope (`SECURITY.md` of Hermes) and get what the member
  profile gives them. Give it nothing you would not give them. Members' `@` references to the attachments in the
  member profile's cache and to the Desktop pastes in the Hermes root's `composer-pastes` folder, `@url:`, and a
  member's answer that names a document of any profile's cache (Hermes attaches it, `gateway.strict` or not), only
  the loaded plugin holds back ("Without the plugin"); one member profile per server, other than the general member
  profile, keeps members of different servers from reading each other's attachments with `@file:` and `@folder:`
  either way (a server whose members run in the general member profile shares them with everyone the catch-all
  route takes), but not from those pastes, which every member profile reaches, and without the plugin not from an
  answer that names one of those documents.
- **Sessions that no Discord message starts.** `pre_gateway_dispatch` sees what Hermes' platform adapters hand the
  gateway. The API server's sessions, cron jobs and local CLI, TUI and Desktop sessions take their input from the
  API client, the job's own prompt or the person at the host, in the profile the request names (`/p/<profile>/`),
  the job belongs to (a member profile that passes its check has no cron jobs) or that person starts. A member's text
  reaches such a turn when someone continues a member's session there, as its
  history (on the API server only with its key, `X-Hermes-Session-Id`). The plugin's hooks act on Discord turns only:
  on these paths Hermes' own rules apply, and the plugin does nothing. A command a member sends while their
  session runs a turn, which Hermes handles past `pre_gateway_dispatch`, and what holds while the plugin is not
  loaded: "Without the plugin".
- **Authority lives on the host.** Operators come from the Hermes configuration only; the plugin's own files
  hold server settings, never authority. The member role says who may talk; it never grants tools.
- **No Hermes code is changed.** The plugin wraps no Hermes function, assigns nothing to a Hermes class or module,
  and listens on nothing of Hermes'. It registers through `PluginContext` only: the hooks `pre_gateway_dispatch`,
  `pre_llm_call`, `pre_tool_call` and `transform_llm_output` (each profile's copy all four; Hermes asks the plugins
  of the profile a message is routed to), the tool `policy_channel_history`
  (on Hermes 0.23.2 and 0.23.5, whose `register_tool` has no `default_platforms`, only in a profile whose Discord
  toolsets name it), a CLI command, a Discord platform handler and read-only RPC methods. The platform handler works
  on the discord.py client Hermes hands it, no Hermes object: `/policy` on the bot's command tree with its buttons
  (`add_dynamic_items`), and listeners added with discord.py's `add_listener` for messages (`on_message`), for
  `/policy`'s command sync (`on_ready`, `on_guild_join`, `on_guild_remove`) and for the server directory (`on_ready`
  and the server, channel, role and emoji events); when the bot connects it also starts one thread of the plugin's
  own in the gateway process, the timer of the check that takes members out when a member profile loses the plugin
  (once per process and Hermes root; it reads files and writes `config.yaml` only on a finding, never on the event
  loop). Its entries in `sys.modules` are made by the settings page
  backend (`dashboard/plugin_api.py`): it loads the plugin's own `dsp` package under a private name,
  `ctx_discord_policy_dashboard_<hash>`, so the package's relative imports resolve, as Hermes' loader does for that
  file, and the package's modules it imports are entered under that name too; no Hermes module is replaced, and
  Hermes' core-override lint finds nothing. A hook that fails blocks (`pre_tool_call`), drops
  (`pre_gateway_dispatch`) or withholds the answer (`transform_llm_output`); a failing `pre_llm_call` leaves the
  turn without the plugin's context.
- **Guidance and linked content are data.** A server's guidance and quoted messages are marked and quoted in the
  turn; they cannot open tools or change who is an operator. Linked messages, the recent messages of mentioned
  channels (at most two) and an earlier media message pointed at (`^`) are read with the rights of the person
  who wrote the message, from the same server only; in members' turns only what everyone who sees the answer
  may read; in your own turns only where you switch that on (`/policy` → Operator turns → Message links).
- **Members' turns run on your account.** Every message of a member that reaches the bot starts a turn on the
  member profile's provider and bill; the plugin has no rate limit of its own. The member profile's memory is off
  for members' turns (`memory.memory_enabled` and `memory.user_profile_enabled` are false there, so its
  `MEMORY.md` and `USER.md`, which a clone of your profile would carry, are not in their system prompt); an
  external memory provider is refused there. Hermes' notices about the provider account (with a Nous provider: the
  credits used of your cap, a spent grant, depletion) are off there, so they do not reach members' chats.
- **Members' text reaches your turns** only where you let it: the message you reply to, and, if you switch
  message links on, linked messages, the recent messages of channels you mention and a media message you point
  at. Hermes' history backfill is off for the bot (above).
- **Commands and cards.** Members are no admins: Hermes refuses their commands (except `/help` and `/whoami`)
  and your approval and question cards. Other users on Hermes' allowlist are no admins either.

### Disclosure

- **Reads:** the default profile's `config.yaml` and `.env` (Hermes' readers; from `.env` only the values of
  the keys that win over what the plugin writes: `DISCORD_ALLOWED_ROLES`, `DISCORD_HISTORY_BACKFILL`,
  `GATEWAY_MULTIPLEX_PROFILES`, `DISCORD_ALLOWED_USERS`, `DISCORD_ALLOW_ALL_USERS`, `GATEWAY_ALLOW_ALL_USERS`,
  `DISCORD_IGNORED_CHANNELS`, `DISCORD_FREE_RESPONSE_CHANNELS`, `DISCORD_ALLOW_BOTS`); the same keys from the
  environment of the running gateway process (`psutil` returns all of it; the plugin keeps these keys only); for
  `uninstall` and the withdrawal, which ask whom Hermes lets in without a member role, also `GATEWAY_ALLOWED_USERS`
  and `DISCORD_ALLOWED_CHANNELS` from both, and for `uninstall` Hermes' pairing approvals for Discord
  (`platforms/pairing/discord-approved.json`, or `pairing/discord-approved.json` of older Hermes; counted, never
  shown); in the gateway process its own
  `DISCORD_REQUIRE_MENTION` and `DISCORD_FREE_RESPONSE_CHANNELS` (whether a message can become a turn); the
  gateway's own record `gateway_state.json` (`gateway.status`); the `config.yaml` of member and operators' profiles;
  the names a member profile's `.env` and `.op.env` set (Hermes' `agent.secret_scope.load_env_file` and, for the process
  environment, `hermes_cli.env_loader._parse_dotenv_file`, the only readers that open the file: the plugin itself looks
  at its type, size and access only; the values stay in memory, only names are shown), the same of the administrator's
  managed `.env`, the member profile's configuration as Hermes loads it (the managed
  overlay, `${VAR}` expanded; values stay in memory, only paths are shown), its `cron/jobs.json`, its
  `gateway.json`, the entries of its `hooks/`, `plugins/` and `skill-bundles/` folders (bundle names) and of its
  working directory, Hermes' install records in its `plugins/` folder and the plugin's own copy there (its
  `plugin.yaml`), its skills (Hermes' skill finder), and the YAML Hermes reads in a member's turn (the files at the top
  of its home and in `status_phrases/`, `locales/`, `skins/` and `proxy/`, parsed for their shape only, never kept); Hermes' shipped plugin catalog (`plugin-catalog/<name>.yaml`
  of the running Hermes, as files) for the default platform plugins; the toolsets Hermes knows (below); Hermes' own
  classification of keys and `.env` names
  (`DEFAULT_CONFIG`, `OPTIONAL_ENV_VARS`, `TERMINAL_CONFIG_ENV_MAP`, the platform names), Hermes' parser of `@`
  references and its reading of a command (`MessageEvent.get_command`) for members' messages, Hermes' Discord
  defaults and shipped files (capability probes). The settings page backend
  also reads the bot's token through Hermes' secret scope
  (`agent.secret_scope`) to find server members and user names on Discord when you add an operator
  (`member_search: off` turns that off), and the dashboard's public URL (`HERMES_DASHBOARD_PUBLIC_URL` or
  `dashboard.public_url`) for its origin check.
- **Twenty names outside Hermes' published plugin API** (`hermes_cli/data/plugin_api.json`), all in
  `dsp/hermes_api.py` and all read-only but the two of one write; `hermes plugins validate` lists them as warnings:
  - `gateway.profile_routing`: the field list of its `ProfileRoute` and its `ROUTES_FOLLOW_CONFIG` flag
    (capability probe): the plugin uses a route's `history_backfill` field and live route reloading as soon as
    Hermes has them, without comparing version numbers; any failure reads as "not available";
  - `hermes_cli.config_effective.load_user_config_effective` with `hermes_cli.tools_config._get_platform_tools`
    (what Hermes resolves for a member profile's Discord turns, managed overlay included, asked as the process
    sees the profile and with the plugin's toolset replaced in the Discord list by a name no toolset has, the path
    of a process that has not registered it; the registry is not touched): there is no public way to ask what a
    profile's turn would get, and the member-profile check must not guess it; where Hermes is there and cannot
    answer, that is a finding;
  - `toolsets.TOOLSETS` with `hermes_cli.tools_config._get_plugin_toolset_keys` (the toolsets Hermes knows: its
    toolset table without bundles, compositions and postures, and the plugin toolsets as its resolver sees them),
    for the member profile's `agent.disabled_toolsets`: there is no public list of what a profile's turn could get;
    where it cannot be read, the check fails and an Apply keeps the entries it wrote before;
  - `hermes_cli.config_effective._effective` (the member profile's configuration as Hermes loads it for a routed
    turn: the managed overlay laid over it, `${VAR}` expanded), applied to the file in memory, without reading it
    again, its last-good recovery or the backup Hermes writes: there is no public way to ask what Hermes makes of
    a profile's file; where it fails, the check reports that it cannot know what a member's turn gets;
  - `hermes_cli.managed_scope.load_managed_env` (the administrator's managed `.env`, which Hermes lays over every
    profile's): its names are checked like the member profile's own; where it cannot be read, that is a finding;
  - `hermes_cli.env_loader._parse_dotenv_file` (a member profile's `.env` as Hermes' loader of a process's environment
    reads it): on Hermes 0.23.2 that loader and the secret scope's reader are two tokenizers, which read some lines as
    two different names, so the check takes the findings of both readings; where it is there and fails, that is a
    finding;
  - `hermes_cli.dotenv_parser.decode_dotenv_bytes` and `hermes_cli.dotenv_parser.parse_dotenv_text` (a member
    profile's `.env` and `.op.env` decoded and parsed as Hermes does before it fills in their `${...}` references,
    uninterpolated; Hermes 1.0.4 and newer, python-dotenv's parser on 0.23.2): the look bounds what the values grow to
    without building them, and a reading other than Hermes' hid what they grow to; where they are missing, the look
    reads the file with the same rules itself;
  - `speech.transcription.settings.BUILTIN_STT_PROVIDERS` and `speech.command_provider.BUILTIN_TTS_PROVIDERS`
    (`tools.transcription_common.BUILTIN_STT_PROVIDERS` and `tools.tts_tool.BUILTIN_TTS_PROVIDERS` on 0.23.2):
    Hermes' own speech providers, so a member profile names only one the running Hermes ships; where they cannot be
    read, the plugin's reviewed lists count alone;
  - `hermes_cli.left_core_migration.LEFT_CORE`, `hermes_cli.left_core_migration.feature_in_use` and
    `hermes_cli.left_core_migration.retired_platform_keys`: the features that left Hermes' core and Hermes' own reading
    of whether a home uses one (for such a home Hermes installs the feature's plugin by itself), asked for each member
    profile's home, and the platforms among them; there is no public way to ask what Hermes will install into a
    profile; where it cannot answer, that is a finding;
  - `hermes_cli.left_core_migration.migrate` (on 0.23.2 the module above): the records its installer reads before it
    installs (`_read_config`, `_marked`, `_predates_split`, `_INSTALLED_KEY`, `_DEFAULT_INSTALLED_KEY`), so a feature
    Hermes counts as used whose plugin it never installs there is no finding. A record counts only where the
    installer's `_pending` refers to it (only the names its code refers to are read; it is never called, as it
    writes); a name that is missing, or a call that fails, rules nothing out, and the finding stays;
  - the write: `hermes_cli.config_backups.backup_config` with `hermes_cli.config_backups.list_config_backups`,
    after an apply wrote a member
    profile's `config.yaml` (of a file that parses only): the good copy Hermes falls back to when the file breaks,
    which Hermes 1.0.1 and newer do not write in the process that applied ("Holds without the plugin"). Hermes'
    writer does there what it does for its own copies (it moves older backup files of the profile into
    `backups/config/` and keeps the newest copies); the plugin writes nothing else there.
- **Writes:** the `config.yaml` keys above, the plugin's own settings among them
  (`plugins.entries.ctx_discord_policy.settings.*` in the default profile's `config.yaml`, from the settings
  page), each file it writes left readable by its owner only; in each member profile's home its working directory
  `ctx_discord_policy/workspace` with an empty git repository; `plugin-data/ctx_discord_policy/` of the default
  profile: `policy.json` (server settings, readable by you alone, with the last 500 changes as hashes; before a
  schema migration a copy `policy.json.bak-<schema>-<time>`; a file that cannot be used is kept as
  `policy.json.corrupt-<hash>`) and its lock file `policy.json.lock`, `managed.json` (what the plugin wrote into
  `config.yaml`, the member profiles a replaced route led to until the gateway restarts, the servers it took out by
  itself, the member roles and conversation channels an apply wrote for each server, the version whose apply turned
  that on, and the version and process of the gateway whose timer runs the check) and its lock file,
  `bot.json` (the bot's application id), `facts/` (one file per message that can become a turn in a server that is
  active, pending or paused: addressed to the bot, in a conversation channel or a thread, or where Hermes answers
  without a mention, `require_mention` off or a free-response channel named by its id or name or its thread's
  parent ("What does not work" names the gaps); its author, whether the author is an
  operator, whether the bot is addressed, quoted linked content and, for members' turns where allowed, the
  channel's recent messages for the history tool. A turn reads a file for at most 15 minutes; a later write
  deletes the expired ones), `directory/` (names of the bot's servers,
  channels, roles and emojis for the settings page, never members), and the state of `/policy`
  (`command-sync.json`, `activation-requests.json`, `notify-state.json`).
- **Network:** the plugin itself talks only to Discord: through the bot client Hermes runs (`/policy`, the
  audit channel you choose, direct messages to operators, linked messages, the channel's recent messages), and
  from the settings page backend to Discord's REST API with the bot's token (member search and names). No
  telemetry, no update checks.
- **Inbound:** the settings page's routes under `/api/plugins/ctx_discord_policy/`, behind the dashboard
  sign-in of Hermes, and the read-only plugin RPC methods `directory.guilds`, `directory.guild`,
  `members.search` and `users.resolve`, which the gateway serves to the clients it authenticated.

## What does not work, or only partly

- **One bot**: the plugin manages the Discord bot of the default profile. With `--bot` the CLI acts for one bot
  of a store that knows several, and Hermes' configuration then holds that bot's servers only.
- **A route change needs a gateway restart** (until #155908 ask 2): activating a server (but not one on the general
  member profile once the catch-all route is in force), changing its profiles, the general member profile or the
  operator list. Until the restart a removed operator keeps the admin commands
  and the route into your profile, and a server's members keep running in the member profile they had (with the
  plugin loaded too, as long as that profile passes its check).
- **A member session that is running keeps its system prompt** after an `apply` that changes a member profile's
  `terminal.cwd`, memory settings or `display.credits_notices` (the upgrade to 4.1.0 does): the gateway keeps the
  session's agent, and only a gateway restart renews it; the session's next turn after the restart rebuilds the
  prompt, as the working directory it names changed. `hermes sessions refresh-prompts` leaves the memory files in
  it ("Upgrading from 4.0.0"). The plugin's report asks for the restart for these keys.
- **`HERMES_LOCAL_STT_COMMAND`** is read by Hermes from the gateway process's environment
  (`speech/transcription/local.py`), not from a profile; the member-profile check does not cover it.
- **Conversation channels** (until #160365, #151983, #66836): the bot answers every message there, briefly, each
  member talks in their own session, and wake names do not wake the bot.
- **Unaddressed turns the listener does not foresee** get no facts file: a channel Hermes treats as free-response
  through its category (an entry naming the category's id or name), a text channel linked to an active voice
  channel, and another bot's continuation messages. Such a turn waits up to 2 seconds for the facts and runs without
  them: no quoted links, no channel history, and the server's mode from its settings.
- **Hermes' history backfill** is off for the whole bot, your turns included (until #155908 ask 1).
- **Without the plugin loaded**, a member can read the attachments of other members of the same member profile
  with `@file:` or `@folder:` and an absolute path, have the host fetch an address with `@url:`, and have an answer
  attach a document of any profile's cache whose path they name; a member
  profile that lost its `config.yaml` after activation runs with Hermes' default Discord tools ("Without the
  plugin").
- **A write of the default profile that fails** stays recorded, not applied: without the plugin loaded, a pause or
  removal then takes effect only once **Apply configuration** or `apply` succeeds ("What the plugin writes into
  Hermes' configuration"); with it loaded in the member profile, `pre_gateway_dispatch` drops those members'
  messages and `pre_llm_call` ends their turns meanwhile. A refused route or a member or operators' profile that
  cannot be written does not hold a pause or removal up.
- **`plugins.isolation: host`**: no `/policy`, no CLI, and no check that takes members out when a member profile
  loses the plugin ("Before you start").
- **The settings page** shows servers, member profiles and what is pending, edits the plugin's settings and
  each server's plain settings, and records the choice of profiles in the policy store (an operator applies it);
  activation, Finish, pause, member role and channels are in `/policy` and on the CLI.
- **macOS and Windows** are listed as platforms, but the test suites run on Linux only.
- **A lock or a lease taken after the plugin looked**: the gateway takes the lock of `runtime/active_sessions.lock`
  without a time limit on its event loop, and opens the files of a turn without a time limit for a lease. The plugin
  asks both without waiting, the lock at every member's message and at the check. A hold of the gateway's own process,
  or of the live gateway of the default profile (its records, not the member profile's), is the gateway's claim (the
  kernel's list of locks names the holder); any other holder that list names is a finding once the lock has stayed
  held 5 s, one it does not name (on a platform without `/proc/locks`, or a holder outside the gateway's pid
  namespace) after 30 s, and the first member's message waits that long in the gateway's thread pool (later ones are
  refused at once while the same process holds it). A process that keeps the lock less than 5 s at a time and lets it
  go between is not named, and each of the gateway's claims waits for it as long. A lock
  another process takes between that question and the gateway's own claim a moment later, or a lease taken after a
  check (seen at the next check, at most 10 s later), holds the gateway until it is let go (a lease: 45 s at a time);
  so does a lock left by a process that ended, under the pid the gateway has now (the kernel's list names the pid
  that took the lock). Only a process that can open the file can take either (a lease needs its owner's account or
  `CAP_LEASE`); such a process can change the plugin's copy there too. Let no account but the gateway's own open a
  member profile's home, and where the gateway stops answering, end the process that holds the lock (`fuser -v
  runtime/active_sessions.lock` in the member profile's home names it); a time limit on that lock belongs in Hermes.
  A read lease, which holds Hermes' writes (its logs) and not its reads, is not looked at.
- **The check's cost under CPU load in the gateway**: each entry the check lists in a member profile's home waits for
  Python's interpreter lock while other threads of the gateway compute (beside one thread of CPU work, 10 000 entries
  listed took 6.3 s, measured; 100 000 request dumps cost a check 0.09 s alone and 46.6 s beside one thread of CPU
  work). The runtime hook's signature at a member's message lists no folder that grows with the use of the profile
  (request dumps in `sessions/`); the check lists them all, every 10 s while members write and once for each message
  that arrives while no result is held (checks of one profile run side by side). Keep `sessions.auto_prune` on in a
  member profile, or remove old request dumps. A check in a process of its own would not wait so; it is not built.
- **Commands you let members run**: Hermes lets members run `/help` and `/whoami`; what you add in
  `discord.group_user_allowed_commands` or `discord.user_allowed_commands` (the plugin leaves both lists to you) runs
  with the member profile's home. A contract test runs every command the gateway knows (63 on main and 1.0.6, 69 on
  0.23.2, with all of them allowed) and the check bounds what they open, but for those it does not run: `/restart`,
  `/update`, `/debug` (`/debug upload` uploads the profile's logs to a paste service, reading `logs/agent.log`,
  `logs/errors.log` and `.install_method` whole), `/billing`, `/topup`, `/login` and `/moa` (they reach the network).
  `/curator pin` and `unpin` take a lock of `skills/.usage.json.lock` without a time limit, on the curator's thread.
  And some commands change the member profile for every member: `/footer`, `/reasoning <level> --global` and
  `/sethome` write keys into its `config.yaml` (and `/sethome` into its `.env`) that the check refuses, so after one
  member ran one of them the profile fails its check and its members are refused until you take the key out again;
  `/pause` writes `ESTOP` and pauses every member's turn; `/memory approve|reject` and `/skills approve|reject` apply
  or drop what waits in the approval queues; `/autoprune`, `/busy`, `/memory approval`, `/model ... --global`,
  `/personality`, `/reasoning show|hide` and `/verbose` change its settings for all of them. Let members run none of
  these (recorded on main, 1.0.6 and 0.23.2). The contract test runs each command without arguments; the forms with
  arguments were recorded once, by hand, and opened the same files.
- **Work Hermes does in a member profile's home outside a member's message**: its housekeeping for every served
  profile (the curator, the session database's upkeep, the plugin update checks with their locks under
  `cache/plugin-update-locks/` and `git` in `plugins/<name>/`), on its own thread. The check bounds what a member's
  dispatch and turn open, not that thread.
- **Files Hermes reads only under a condition the contract test does not bring about**: an attachment whose content
  Hermes keeps already (`cache/documents/native-inputs/<hash>/<name>`, read back by the hash of the attachment; the
  folder grows with every attachment, and the check does not walk it), the media folders of `cache/` (Hermes writes
  new names there and reads back what it wrote), and a file system other than `/proc`, `/sys` and `/dev` whose files
  look regular and read without end (a FUSE mount a link leads into).

## Compatibility

| Hermes | Tested | Notes |
|---|---|---|
| `main` | daily, and on every change (reported there, it does not block) | the daily run reports drift as an issue in [GottZ/ctx](https://github.com/GottZ/ctx/issues?q=label%3Actx_discord_policy) with the label `ctx_discord_policy` |
| latest three releases | daily | a security or infrastructure finding turns the run red |
| v1.0.6 | on every change | the latest release |
| v0.23.2 | on every change | oldest supported version |

## License

MPL-2.0, see [LICENSE](LICENSE). Part of [ctx](https://github.com/GottZ/ctx); ctx is a separate knowledge store,
and this plugin works without it.
