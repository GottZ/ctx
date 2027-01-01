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
would load it). Where Hermes has the setting it also keeps Hermes' session search to the profile's own sessions
(`session_search.allow_cross_profile: false`), and it sets `auth.inherit_default_logins: false`. It routes members only to a profile that passes the member-profile check below, and asks
Hermes' own toolset resolver what a turn there would get.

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
  Codex app-server runtime, a provider command (`key_cmd`), a speech provider that is not one of Hermes' own (a
  streamer pinned in `tts.streaming.provider` too), a
  terminal backend other than `local` (`terminal.backend`, or its legacy name `terminal.env_type`), phone numbers
  left unmasked, a `browser.user_data_dir` in a folder Hermes hands files out of, or around one (`cache/`, `images/`,
  `attachments/` and the like of any Hermes home, links followed: it holds the logins of the browser on the profile's Bot
  Desktop; a kanban folder you moved with `HERMES_KANBAN_HOME` or `HERMES_KANBAN_ATTACHMENTS_ROOT` in the gateway's
  environment is not seen, keep the browser's folder out of it yourself), more than one level of
  subagents (`delegation.max_spawn_depth`) and an infinite number in `delegation`, anything but a switch or an empty value at
  `approvals.ask_in_local_turns.execute_code` and `approvals.ask_in_local_turns.browser_exec` (whether a turn typed into a local
  session of the profile asks for the whole script: `true` and `false` both pass, and so does a profile without them; members'
  turns read neither),
  `browser.cloud_provider: camofox` and a toolset in `platform_toolsets` or `toolsets` that Hermes
  reads as use of a feature that left its core (`spotify`, `homeassistant`, `hermes-qqbot`, ...; below), a plugin
  other than this one, Hermes'
  platform adapters and the platform plugins Hermes installs into every profile by default (from Hermes 0.24.0 QQ
  Bot and Weixin, recorded in `_default_plugins_installed`: each registers a platform and nothing else, stays idle
  without its credentials, and those stay locked in the `.env`) in `plugins.enabled`, unless it is one of the other
  plugins Hermes installs into every profile by default and `plugins.disabled` names it too (below); and a `${VAR}`
  reference
  anywhere but as the whole value of the
  `api_key` or `base_url` or in the `extra_headers` (one text, or a mapping of header names to values; an item of
  a list is no header) of a provider's entry (`model`, `providers.<name>`, `auxiliary.<task>`,
  `tts.openai`, ...; a key of that name in a mapping at another setting is none, also at one beside the entries of its
  section such as `image_gen.model`; an item of a list is an entry in `custom_providers`, `fallback_providers`,
  `fallback_model` and a task's `fallback_chain` only, and a named block is none there) (Hermes replaces it with a
  value of the `.env` when it loads the file: the check could not see the value Hermes uses, and free text such as a
  system prompt would hand a credential to the model);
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
- **the values the plugin writes are there** (above), and nothing allows them away. One of them,
  `session_search.allow_cross_profile: false`, is asked for only where the running Hermes has that setting (its main branch since
  2026-12-28): after an update to such a Hermes the profile fails until the next Apply has written it, or you have
  (`hermes -p <profile> config set session_search.allow_cross_profile false`, also before the update). The line an Apply wrote stays
  when an older Hermes runs again; what somebody else wrote there an Apply on such a Hermes leaves as it is.
  `auth.inherit_default_logins: false` is asked for in the same way, only where the running Hermes has that setting
  (`hermes -p <profile> config set auth.inherit_default_logins false`); where it does not, any value there passes but a `${...}` reference.
  `check-profile` asks for this value and nothing more: it does not say whether the profile has a login, or whose it is. Write to the
  bot once as a member after the restart;
- **every other key is one you allowed** in the setting `member_profile_keys` (below). Everything else, a key no
  one classified included, is a finding: `hermes ctx-discord-policy check-profile <profile>` names each. An empty value
  (`null`, `""`, `[]`, `{}`) counts there like any other: Hermes puts it in place of the key's default (it ignores only
  `null` over a block of settings, and `{}` changes nothing in one). At a key the list leaves to you on purpose an empty
  value passes where it leaves Hermes' own default standing. A mapping with a key in it is no empty value there, also where
  the key holds nothing, unless the default is a block of settings, whose keys are looked at one by one. A block whose keys the list reads one by one (`agent`,
  `stt`, `stt.openai`, `voice.grok_live`, ...) may only be a block of settings, `{}` or `null`: any other value there
  takes the place of all its defaults, and no entry opens it;
- **the blocks of Hermes' own speech providers are read key by key**: what chooses model, voice, language and quality,
  and the profile's own key for the provider, passes. Left to you, each as an entry of `member_profile_keys`: an address
  in place of the provider's, where the audio members send, or the text of a spoken answer, and the profile's key go
  (`stt.<provider>.base_url`, `tts.<provider>.base_url`, `tts.xai.streaming_url`, `tts.elevenlabs.wss_url`), and a file
  or folder of the host (`tts.gemini.persona_prompt_file`, `tts.neutts.ref_audio`, `tts.neutts.ref_text`,
  `tts.piper.voices_dir`), and the text that can stand in place of the first of these files (`tts.gemini.style`; empty, it
  passes). In the `.env` a name Hermes files as a model provider's endpoint (`GEMINI_BASE_URL`,
  `DEEPINFRA_BASE_URL`, `XAI_BASE_URL`) passes as before (below), also where Hermes' speech code reads it too;
- **its model provider is one that answers there**: since Hermes 1.0.0 Google (`gemini`, `google`, ...) is a plugin
  Hermes installs into every new profile, and no plugin that brings a model provider runs in a member profile (below),
  so Hermes knows no provider of that name there and members would get no answer. The check names a profile whose
  `model.provider` (or `HERMES_INFERENCE_PROVIDER`), or the only credential Hermes could pick a provider by, is for such a
  provider, unless `fallback_providers` names another one (whether that one has a credential is not asked), and a channel
  whose own provider (`discord.channel_overrides.<id>.provider`) is one: name a provider of Hermes' core, or an endpoint
  of the profile's own (`providers`, `custom_providers`). A side route through it (vision, a summary) is no finding: the
  turn still answers;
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
  bounded time** (`config.yaml`, `.env`, `.op.env`, `SOUL.md`, `.managed`, `auth.json`, `gateway.json`,
  `cron/jobs.json`, a saved Weixin login, the manifests under `plugins/`, the files under `skills/`, Hermes' copies of
  `config.yaml` it compares the file with, the locks `auth.lock` and `config.yaml.lock`): the check runs before members' turns, so
  it takes only regular files there and has Hermes read nothing of the home while a FIFO, a device or a folder is in the place of
  one: reading that could fail or wait without end. Hermes
  walks its skill folders with links followed, reads those files whole and parses their YAML (its loader, written in
  C, ends the whole process on a document nested about 50 000 deep on Python 3.11 to 3.13) and expands YAML aliases,
  each without a bound of its own, so the check looks first: more than 10 000 entries under `skills/` (each path a
  link makes counted), `plugins/`, `weixin/accounts/`, the top of the home, its YAML folders and `backups/config/`
  together, folders more than 32 deep or a loop of links under
  `skills/`, a file Hermes reads whole that is larger than 1 MiB, a link from one into `/proc`, `/sys` or `/dev`, such
  files over 32 MiB together, and YAML
  (`config.yaml`, the manifests under `plugins/`, a skill's frontmatter, and the YAML Hermes reads in every routed turn:
  each YAML file at the top of the home and in `status_phrases/`, `locales/`, `skins/` and `proxy/`, and the one copy of
  `config.yaml` under `backups/config/` Hermes can fall back to, the newest good one; the newest of every other reason,
  which Hermes compares the file with, counts by kind and size) nested more than 100 deep or whose
  aliases, and the prefixes of its `%TAG` lines, expand to more than 100 000 values or 4 MiB of text are findings too (a real
  profile holds a few hundred entries
  and values), and so is what was found to cost a reader of the document more than its length: a number of more than 64
  characters (text in quotes is none), more than 1 000 keys that are numbers (put ids in quotes), a list as a key, more
  than 64 values with a tag (`!!str`) or numbers `.nan`, more than 64 merge keys (`<<`) or blocks merged by them, a block
  with the tag of one value, more than 64 `${` with the aliases written out, folded texts (`>`) of more than 1 000 lines, more than 5 000 comment
  lines in a row, more than 64 lines that start with `%` (YAML directives), more than 64 anchors named like another (`&a`)
  or numbers with an exponent and no dot (`1e5`), and blocks with an anchor that come to more than 100 000 values and comment
  lines, a list in one counted once for each of its entries (an anchored list of up to about 300 entries passes); values,
  text and what the loader warns about are counted over all these files of the home together; each as
  either of the two parsers Hermes' loader loads with reads it (ruamel's C parser, and its pure parser where C
  refuses: they do not read every document alike), and so is such a file that starts with more than one byte order
  mark (Hermes' readers drop different numbers of them and read it two ways). State Hermes keeps for itself directly in the
  home, in `cache/`, `bot-desktop/`, `runtime/` and `state/` is looked at by its kind only: a FIFO, a device, a link into
  `/proc`, `/sys` or `/dev` (but `/dev/null`) there is a finding whatever its name, and a JSON file of more than 32 MiB. So
  is a folder of the home the check looks into and cannot list: Hermes opens files there by names it knows, and what is in it
  cannot be looked at. The `.env` and `.op.env` may set 1 000 names in 5 000 lines together, and their values may come to 4 MiB with their
  `${...}` references filled in (Hermes fills them in from the lines before, so a few lines can grow without end), as may the
  references of `config.yaml` with the longest value of the `.env`. Hermes' parser of the file takes the square of each row
  of spaces in it, so a file is named too where the squares of its rows come to more than 4 194 304 together: one row of
  more than 2 048 spaces, or five of 1 000. The
  same holds for every other folder Hermes' skill finder walks for the profile (`skills.external_dirs`, which is locked
  anyway). The check names such a file or folder and asks Hermes nothing about it. An Apply, `plan` and the choice of a
  profile look at `config.yaml` as it would be written, the plugin's own entries in it: a file they would push over one
  of these bounds is not written, and the finding says so. Whatever else fails while one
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
  (`hermes_cli/left_core_migration`) and names each feature it would install with what selects it. Where it cannot read
  from Hermes which features left its core, every member profile fails. The toolset
  `hermes-<platform>` of a platform that Hermes says is not in its core is refused in `toolsets` and in another platform's row
  of `platform_toolsets`, whatever the file rules out (not that of Weixin and WeCom, which Hermes does not count), and where
  the check cannot read from Hermes which these are, every `hermes-<name>` there but `hermes-cli`;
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
profile, on members' messages (`pre_gateway_dispatch`) and turns (`pre_llm_call`) there. It is one function for all of
them (`dsp/managed/examine.py`), so what `/policy`'s preview, a dry run or the choice of a profile passes, an apply and the
running gateway pass as well.

It runs in a process of its own (`dsp/managed/checker.py`), not in the gateway: what a profile's files cost to read, in
time or memory, or by never coming to an end, is that process's to pay. Of all who ask about one profile at once, one starts
the process and the others wait for its answer. A message waits on the gateway's event loop without holding it, or one of
its threads. The process starts Hermes anew, which takes a few seconds (2.2 s on an idle host, measured on copies of six
profiles of a real gateway; the first check after an update of Hermes about 5 s), but only when something changed: an answer
is reused while every file and folder the check looked at has the signature it had (`dsp/managed/seen.py`: kind, inode, size
and times, never the content; 2 ms for an ordinary profile). The checker notes them while it runs, whatever a Hermes version
reads, in the profile, in the default profile or in the administrator's managed folder, so a change anywhere in them is seen
by the next message. Whether the policy or the running gateway's routes make the profile a member profile is asked with
every message.
Hermes' configuration, the first line, does not depend on that; but what the check finds
after an Apply, without the plugin loaded, takes effect ("Without the plugin"). With the plugin loaded in the bot's
profile, the gateway also checks every 30 seconds whether a member profile lost its `config.yaml` or the plugin
("When a member profile loses the plugin").

**Limits of the check.** Two settings of the plugin bound one check, for one profile:

| Setting | Default | What it bounds |
|---|---|---|
| `member_check_seconds` | 120 | the time from the start of the process to its answer |
| `member_check_megabytes` | 512 | the memory the process may take for data, in MiB |

A check that reaches a limit is ended, with every process it started, and the profile has not passed: its members' messages are
dropped, it cannot be chosen, and an apply lets nobody in through it. An apply writes nothing into a profile whose check ended
before the write; where the write was made and what came after it was ended (reading the file back, the check of it), the apply
says so, keeps its record of the file, and the next one goes on from there. The finding says which
limit, what the check was reading, and what to do: take out of the profile what a member profile does not need, or raise the
setting where the host is slow. The defaults are measured (Hermes 1.0.5, Python 3.14): the profiles above took 2.2 to 6.6 s
and up to 16 s on a host with four times more to run than processors, and fit into 144 MiB; the most the check looks at,
4 500 skills, took 15 to 21 s, up to 68 s on a busy host, and fits into 192 MiB. A profile whose check was ended is checked
again when something in it or one of the two settings changes, and otherwise after a pause that starts at the time the check
took and doubles with each try, up to 32 times that. The memory limit is the system's on Linux, and a check that came within a
tenth of it counts as one that reached it; on macOS and Windows the process looks at its own size ten times a second. On
Python 3.12 and newer the check ends at the first allocation the system refuses, whoever would have passed over it; Python 3.11
cannot be watched for that.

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
   both for members and for operators, and on a package-managed Hermes. The member profiles are written before
   anything else is decided (what the plugin writes there only narrows), so what stops a run after that leaves them
   written, and the message names them: a key the plugin manages in the default profile that is set in two places, a
   run that would leave Hermes' Discord allowlist open to everyone, a write that fails, and a new route into a member
   profile that does not pass its check. That last refusal still writes the default profile's removals: the member
   roles, conversation channels and wake names of servers the run does not let in go, nothing is added, no route
   changes. The server is *pending*.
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
`allowed_channels` only while no user and no role is on its list, so with one of them set and no user on the list
a pause or removal of the last server let in is refused, and so are the removals of a
refused or failed run; the run says so, and with the plugin loaded the members of a server the policy does not let
in are dropped meanwhile. Name at least one user by id in `discord.allow_from` (in `DISCORD_ALLOWED_USERS` where `.env` sets
that: Hermes takes it first) or remove that setting, then apply.
Whether anyone is left on the list is for Hermes to say: before a run takes a role out, the plugin has Hermes read the
configuration as it would be, on the way a gateway's start takes, in a process of its own (a few seconds; the limits are those
of "Limits of the check"), and asks Hermes' Discord adapter whether it lets someone in who has no role and is on no list. A
user's name counts for nobody there: Hermes drops a name Discord does not know. It asks for the gateway that runs and for the
one that starts next, and a role goes only where nobody gets in anew by either: a gateway takes `.env` and the top-level values
of `config.yaml` into its environment as it starts and keeps them, so a user you name in one of them later can count for the
next one only. Restart the gateway after such a change. The gateway knows what it has; for the command line and the settings
page it writes that down (`running-gateway.json`, when the bot connects and every 30 seconds where it changed). Without that (an
older version of the plugin runs in the gateway, and in `/policy` with it) a role goes there only where `.env` and
`config.yaml`, yours and the administrator's, were neither written nor replaced since the gateway started: else restart the gateway
first.

Hermes names the running gateway to a command line that can see its process. Where it names none, one may run all the same, and
that one of its files is not there says nothing. None counts as running only where no process holds `gateway.lock` and the last
gateway is over by what it left: by its record (`running-gateway.json`), or without one by Hermes' own `gateway_state.json`, which
says "stopped", or has not changed for two minutes (a gateway that runs writes it about every minute, and anew where it is gone).
Nor does the one Hermes names count as the only one while another has left its record and is not known to have ended: Hermes'
dashboard can start a gateway of its own, without the bot, in a second container. Else no role is taken out, `status` says
`gateway: NOT KNOWN`, and the run says why and what to do: run the command where the gateway runs (with `docker exec` in its
container, not in a second one on the same folder), or use `/policy`. Where a gateway was ended from outside, as `docker stop`
does, and left no record, do it again after two minutes; where a service starts it again and again, stop that first. After the
machine went down without stopping the gateway, start it. **Do not delete `running-gateway.json`:** what it says is known by
nothing else.

A gateway that has stopped is started again with the environment its service or container gives it, which the command line does
not have. What lets people in there is in the record of the last one that had the bot connected: the variables themselves, whether
what `config.yaml` or `.env` names as `${NAME}` was set, which administrator's folder it went by (`HERMES_MANAGED_DIR`), and
whether a secret source gave it something of that. `.env` is read for this by the parser of Hermes' own loader. A line there that takes
`${NAME}` takes it from the environment unless a line above sets it: what the file sets it to below, or by the same line
(`NAME=${NAME:-no}`), changes nothing of that.
Hermes is asked with that, also while a gateway of the dashboard runs, which has no bot. **What the record does not say is not
known, and then the last member role stays**; another one goes, as the one that is left keeps everybody else out (unless what
`.env` or a secret source gives is another here than there: then none goes). That is so where
there is no record, where a version of the plugin before 4.2.17 wrote it, where the gateway could not read its own environment,
where `config.yaml` or `.env` names a variable since it stopped that it did not name before, where one of them is set here
otherwise than there, where a secret source gives something else here, and where the administrator's folder is not the same here,
is there only by now, or cannot be looked at. The run says which it is. No role goes at all where Hermes would read a line of `.env`
that lets people in otherwise once it has written the file anew (save it as UTF-8), or where such a line takes a variable that
`config.yaml` sets at its top level, or one in the administrator's `.env` a variable that is set only after it (write the value itself
into that line). Nor does one where the command runs in another profile than the default one and `NAME` is set for it: what Hermes
gives that line there is not known.
Start the gateway: once its bot is connected, it is known, also after the gateway has stopped again. Where only the command line
differs, set the variable there as well and run the command in the default profile, or run it where the gateway runs. Where the
gateway cannot be started, look at what lets people in, at each place that sets it: `allow_all_users` and the allowed channels in
`config.yaml`, `DISCORD_ALLOW...` and `GATEWAY_ALLOW...` in `.env`, in a secret source and in the gateway's service or container, and
the administrator's files. With no role and no user left on the list, each of these lets everyone in. Only if none does, take the role
out of `discord.allowed_roles` by hand; then the run goes on.

The same holds where a file that decides who gets in cannot be read, the administrator's among them, and where Hermes gives no
answer: the role stays, and the run says why. While Hermes is asked, nothing else of the plugin waits: the configuration lock is
taken again for the write, and what changed meanwhile is asked anew. Not covered: a file changed in the moment between that and
the write, or after it; two gateways with a bot that run on one folder at once; one that is started in two ways in turn (by its
service and from a shell), as the record is the last one's; a line of `.env` that is no proper one and that Hermes takes otherwise than
the plugin (on 0.23.2 a variable set to nothing that stands there again without `=`, or within a value of several lines; a byte order
mark behind a space at the start of the file); what was changed in the environment of a service or container, in an
administrator's folder the command line does not see, or in a secret source, since its gateway started; a
command that runs another installation of Hermes than the gateway, where a `.env` stands beside one of them; and a file the
command's user may read and the gateway's may not.

**When a member profile loses the plugin.** A member profile whose `config.yaml` is gone or unreadable (one beyond a
bound of the check's look counts as unreadable: larger than 1 MiB, nested more than 100 deep, more than 100 000 values
with its aliases expanded, more than one byte order mark, or what costs a reader more than its length; "The
member-profile check") runs
members' turns with Hermes' default tools, and one without the plugin's copy (not installed, or not in its
`plugins.enabled`) runs them without any of the plugin's checks. With the plugin loaded in the bot's profile and
`withdraw_on_lost_second_line` on (the default), the gateway checks every 30 seconds (and soon after a member's
message) every member profile the members of a let-in server run in — the one the policy names and one the running
gateway still routes them to until it restarts — and takes such a server's member role and conversation channels
out of Hermes' Discord allowlist in one write: those an apply wrote for it (the plugin's record in `managed.json`)
and those the policy names now, which differ after a change whose apply failed (only the plugin's own entries; a
change someone else made to `config.yaml` in the meantime is read again, not written over). The server counts as
taken out only once no member role of the plugin's for it is left in the allowlist. It tells the operators in one direct message (when
`notify_operators` is on), and `status` names the server. **Repairing the profile lets nobody back in by itself:** the
timer only takes members out. Repair the profile (cut a `config.yaml` that is too large down, for one), then apply: that
apply lets the members in again when the profile passes its check; the log, the message and `status` say so. Any other finding of the check takes nobody out (the copy in the member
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
run. Where the check itself fails, `status` says "NOT WORKING" and why, until one gets through; the operators get a direct
message when that begins, and the log has the details. It says "NOT KNOWN" where the gateway could not record its last check
in `managed.json` (a full disk, a folder it may not write to), or none ran for two minutes; where the gateway may not even change
the mark of the check before (`withdraw-checked`), `status` says so only once those two minutes have passed. A server whose members it could not take out has a line of its own
in `status`. Messages that arrive before the check still run with the lost
profile's settings, and where the lost profile is the general member profile, so does everyone else the catch-all
route takes there (users on Hermes' allowlist, pairing, allowed bots): no member role lets them in. The
last member role is not taken out where Hermes would then let everyone in (`allow_all_users`, allowed channels,
with no user on the list), or gives no answer: the gateway says so instead, and the same when the role stays in the allowlist
by an entry the plugin did not write, when everyone gets in anyway, or when neither the policy store nor the plugin's record
names the role. Hermes is asked, as before a pause (above): a `${VAR}`, `.env`, and what
the administrator's managed configuration sets over `config.yaml` count as they do for Hermes.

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
| | `session_search.allow_cross_profile: false` | only where Hermes has the setting (its main branch since 2026-12-28): its session search reads no other profile's sessions from the member profile, and none of the member profile's from another, your own profile included. Members' turns have no session search either way |
| | `auth.inherit_default_logins: false` | only where Hermes has the setting; what the check does not say is in "The member-profile check" |
| | `skills.disabled`, `skills.platform_disabled.discord` | every skill Hermes finds for the profile (a member who types `/<skill>` or a skill bundle's `/<name>` would load it; only the first list stops Hermes' own skill `hermes-agent`) |
| | `agent.disabled_toolsets` | every toolset Hermes could give a member's Discord turn but the plugin's own: the toolsets Hermes knows and what its resolver adds for the profile (`x_search` with xAI credentials, other plugins' toolsets, newly shipped ones), computed anew on every apply; an entry stays, also when an older Hermes runs that does not know the toolset, and so do your own |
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
- **`pre_llm_call` has a time limit in Hermes** (executed on Hermes 0.23.2, 1.0.5, 1.0.8 and main): Hermes waits at most
  `plugins.hook_callback_timeout` (30 seconds by default) for a callback of that hook, runs the turn without its
  answer when it takes longer, and then skips that callback for 60 seconds, so a refusal there falls away. A member's
  message is checked before that, in `pre_gateway_dispatch`, which has no such limit. In `pre_llm_call` the plugin waits for a
  check at most half of Hermes' limit, then ends the turn; the member reads "Please try again later", and the next message
  finds the answer. Where that hook did not come to its end in time all the same (a gateway that stood still for that long), the
  model answers, but the turn gets no tool and its answer is not sent: the later hooks ask whether the turn was checked. In
  the minute in which Hermes does not ask `pre_llm_call`, a turn counts as checked by its message, which `pre_gateway_dispatch`
  let pass; one without such a message (a command sent while a turn ran) gets no tool and no answer.
- **The filter of a member's answer has the same time limit** (executed on Hermes 0.23.2, 1.0.5 and main). An answer it does
  not get to in time is not sent: the member reads Hermes' "This reply was withheld", as does everyone the profile answers
  in the 60 seconds after that. Hermes does this because the plugin has a member profile hold its answers until they are
  filtered. A profile that streams its answers would send the text as the model wrote it.

## Before you start

- Hermes 0.23.2 or newer with the Discord platform (Discord's role allowlist follows `config.yaml` from there on).
- One Hermes profile for members: `hermes profile create <name>` (a new one, not a clone of yours), with a model
  it may use (`hermes -p <name> model`). The plugin does not copy credentials; members' turns run with that
  profile's model settings. `hermes profile create` itself copies your default profile's `.env` (without the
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

## Upgrading from 4.2.16

As from 4.2.14 (below). A member profile that passed `check-profile` under 4.2.16 passes; no setting changed. A member role is taken
out in fewer cases than before (CHANGELOG, "Changed"). The restart of the gateway is what makes known what it
is started with: until one has run with 4.2.17 and its bot connected, the command line takes the last member role out only beside
the running gateway, not once it has stopped. To take it out before, do it while the gateway runs, or in `/policy`.

## Upgrading from 4.2.15

As from 4.2.14 (below). What passed under 4.2.15 passes; no setting changed.

## Upgrading from 4.2.14

Update the plugin in every member profile and in the bot's profile, then run `hermes ctx-discord-policy
check-profile <profile>` for each member profile (the CLI runs the installed version). Where it finds something, fix
it and run `check-profile` again, until the profile passes, before you restart. Then restart the gateway, and only
then apply (`/policy` → Apply configuration, or `hermes ctx-discord-policy apply`), also where nothing changes, as
after every update. What passed under 4.2.14 passes; no setting changed.

If you set `allow_all_users` or allowed channels, name at least one user by id in `discord.allow_from` (in
`DISCORD_ALLOWED_USERS` where `.env` sets that), and look whether `discord.allowed_roles` still names a role: without a user or
a role on its list Hermes lets everyone in.

## Upgrading from 4.2.13

Update the plugin in every member profile and in the bot's profile, then run `hermes ctx-discord-policy
check-profile <profile>` for each member profile (the CLI runs the installed version). Where it finds something, fix
it and run `check-profile` again, until the profile passes, before you restart. Then restart the gateway, and only
then apply (`/policy` → Apply configuration, or `hermes ctx-discord-policy apply`), also where nothing changes, as
after every update. What passed under 4.2.13 passes; no setting changed.

Up to 4.2.13 the gateway did not take members out when their member profile lost its `config.yaml` or the plugin ("When a
member profile loses the plugin"). Now it does: where a member profile of yours has lost one of them, its members are out
after that apply, or after the first check that follows it. `hermes ctx-discord-policy status` says after the restart and the
apply whether the check works.

Up to 4.2.13 an apply from `/policy` took the members out again that an apply before it had let in, whether or not the gateway
had been restarted in between. Now it keeps them. If your `config.yaml` sets `allow_all_users` or allowed channels and no `discord.allow_from`, look whether
`discord.allowed_roles` still names a role: without either list Hermes lets everyone in.

## Upgrading from 4.2.12

Update the plugin in every member profile and in the bot's profile, then run `hermes ctx-discord-policy
check-profile <profile>` for each member profile (the CLI runs the installed version). Where it finds something, fix
it and run `check-profile` again, until the profile passes, before you restart. Then restart the gateway, and only
then apply (`/policy` → Apply configuration, or `hermes ctx-discord-policy apply`), also where nothing changes, as
after every update. No setting changed. A member profile that passed under 4.2.12 passes, unless

- its `browser.user_data_dir` names a folder in `cache/`, `downloads/`, `kanban/`, `images/`, `attachments/`,
  `composer-pastes/`, `ctx_discord_policy/` or an older `*_cache/` of a Hermes home, or one that holds such a folder, a link
  into it included. Hermes hands files out of these or of folders in them, and only the loaded plugin keeps such a file out
  of members' answers. Close the browser, move the folder elsewhere and name its new place, or remove the key and sign in
  again (Hermes then uses `bot-desktop/browser-profile`). A kanban folder you moved with `HERMES_KANBAN_HOME` or
  `HERMES_KANBAN_ATTACHMENTS_ROOT` in the gateway's environment is not seen by the check: where you set one of them, see for
  yourself that the browser's folder is not in it;
- it sets `delegation.max_spawn_depth` to more than 1, or a number in `delegation` to `.inf`. Remove the key: a member's turn
  has no use for it.

## Upgrading from 4.2.10

Update the plugin in every member profile and in the bot's profile, then run `hermes ctx-discord-policy
check-profile <profile>` for each member profile (the CLI runs the installed version). Where it finds something, fix
it and run `check-profile` again, until the profile passes, before you restart. Then restart the gateway, and only
then apply (`/policy` → Apply configuration, or `hermes ctx-discord-policy apply`), also where nothing changes, as
after every update. What passed under 4.2.10 passes; the rules of the check are the same.

The check runs in a process of its own, with two new settings, `member_check_seconds` (120) and `member_check_megabytes` (512).
The first message after a restart of the gateway, or after a change in the member profile, waits a few seconds longer for it;
every other one is checked faster than before. `check-profile` and an apply take a few seconds longer. Where the host is short
of memory, count 150 MB for the moment of a check. Should `check-profile` say that the check took too long or too much memory,
its finding names the setting to raise ("Limits of the check").

## Upgrading from 4.2.9

Update the plugin in every member profile and in the bot's profile, then run `hermes ctx-discord-policy
check-profile <profile>` for each member profile (the CLI runs the installed version). Where it finds something, fix
it and run `check-profile` again, until the profile passes, before you restart. Then restart the gateway, and only
then apply (`/policy` → Apply configuration, or `hermes ctx-discord-policy apply`), also where nothing changes, as
after every update. No setting changed. An ordinary member profile that passed under 4.2.9 passes; one fails only where
`.hub/lock.json` (in its home, in `skills/` or below it) or `cache/revoked-skills.json` is no regular file (a link is
followed), leads into `/proc`, `/sys` or `/dev`, or comes to more than 32 MiB with the other files Hermes reads whole. Hermes
main reads them while the check runs. Put an ordinary file in its place; a list of revoked skills you can remove, Hermes
fetches it again. Without the hub's record Hermes no longer knows which skills came from the hub.

Where the policy, or a profile's own `config.yaml`, cannot be read while Hermes loads the plugin in that profile, the
profile's answers come in one piece instead of streaming, on every platform and in an operators' profile too. Repair the
file, then restart the gateway.

## Upgrading from 4.2.8

Update the plugin in every member profile and in the bot's profile, then run `hermes ctx-discord-policy
check-profile <profile>` for each member profile (the CLI runs the installed version). Where it finds something, fix
it and run `check-profile` again, until the profile passes, before you restart. Then restart the gateway, and only
then apply (`/policy` → Apply configuration, or `hermes ctx-discord-policy apply`), also where nothing changes, as
after every update. An ordinary member profile that passed under 4.2.8 passes; one fails only where

1. one of its YAML files (`config.yaml`, a manifest under `plugins/`, a skill's frontmatter, a file at the top of its home
   or in `status_phrases/`, `locales/`, `skins/` or `proxy/`, the newest good copy under `backups/config/`) holds a number of
   more than 64 characters (put it in quotes if it is text), more than 1 000 keys that are numbers (put ids in quotes), a
   list as a key, more than 64 values with a tag (`!!str`: put the texts in quotes) or numbers `.nan`, more than 64 merge
   keys (`<<`) or blocks merged by them, a block with the tag of one value, more than 64 `${`, folded texts (`>`) of
   more than 1 000 lines (write them as `|`), more than 5 000 comment lines in a row, more than 64 lines that start with `%`
   (no file Hermes writes has one), more than 64 anchors named like another (`&a`: give each its own name) or numbers with an
   exponent and no dot (write `1e5` as `1.0e5`), a list with an anchor (`&name`), or in a block with one, of more than about
   300 entries (write it without the anchor), or aliases that make more than 4 MiB of text;
2. its `.managed`, or an entry directly in its home, in `cache/`, `bot-desktop/`, `runtime/` or `state/`, is a FIFO, a
   device or a link into `/proc`, `/sys` or `/dev` (a link to `/dev/null` passes), or a JSON file there holds more than 32
   MiB: remove it (Hermes writes its caches again);
3. the account the gateway runs under cannot list its home, one of those four folders, `plugins/`, `backups/config/`,
   `weixin/accounts/`, `skills/` or a folder below it, or a folder of its YAML files: let it list the folder, or remove the
   folder;
4. its `.env` and `.op.env` set more than 1 000 names or have more than 5 000 lines, `${...}` references in them grow to more
   than 4 MiB, or one of the two files holds a row of more than 2 048 spaces, or shorter ones whose squares come to as much
   together (five rows of 1 000).

The choice of a profile and `plan` also name a feature that left Hermes' core where the profile uses it for another reason
than its Discord row; an apply kept such a profile's servers out before, too. A profile that failed only for what an old or
broken copy under `backups/config/` holds passes now.

## Upgrading from 4.2.6

Update the plugin in every member profile and in the bot's profile, then run `hermes ctx-discord-policy
check-profile <profile>` for each member profile (the CLI runs the installed version). Where it finds something, fix
it and run `check-profile` again, until the profile passes, before you restart. Then restart the gateway, and only
then apply (`/policy` → Apply configuration, or `hermes ctx-discord-policy apply`), also where nothing changes, as
after every update. A member profile that passed under 4.2.6 fails only where

1. it names an address for one of Hermes' own speech providers: `stt.<provider>.base_url` (openai, xai, elevenlabs,
   deepinfra), `tts.<provider>.base_url` (openai, xai, elevenlabs, gemini, mistral, minimax, deepinfra),
   `tts.xai.streaming_url` or `tts.elevenlabs.wss_url`. This is the likely one: a profile created from a bot whose voice
   messages go to a speech server of your own carries it. Where that server is yours, allow the key
   (`hermes config set plugins.entries.ctx_discord_policy.settings.member_profile_keys "stt.openai.base_url"`, beside
   the entries you have, or the settings page → Operators → Member profiles, which offers what your profiles carry);
2. it names a file or folder of the host there: `tts.gemini.persona_prompt_file`, `tts.neutts.ref_audio`,
   `tts.neutts.ref_text`, `tts.piper.voices_dir`. Remove it, or allow the key as above;
3. it carries another key in a speech provider's block, or in `tts.streaming`, that the list does not know (Hermes reads
   none there today), or `tts.streaming.provider` names something other than `auto` or one of Hermes' own providers:
   remove it;
4. it sets a key the list does not know, in any block or at the top of the file, to an empty value (`null`, `""`, `[]`,
   `{}`), or one the list leaves to you on purpose to an empty value that takes the place of a default that is set
   (`security.redact_secrets: ""`): remove it there, or allow the key;
5. it sets a block the list reads key by key (`browser`, `voice`, `stt`, `stt.openai`, `voice.grok_live`,
   `security.website_blocklist`, ...) to anything but a block of settings, `{}` or `null` (`voice: off`,
   `tts.gemini: ""`): remove it there; `member_profile_keys` does not let it through (4.2.6 said so for `approvals`,
   `privacy` and `webapp` only);
6. its model provider is Google's (`model.provider: gemini`) or another one a plugin supplies, or the only credential it
   could pick one by is, or a channel's own provider in `discord.channel_overrides` is: Hermes resolved none there under
   4.2.6 either, and the members (of that channel) got no answer. Name a provider of Hermes' core, or, for the main one,
   one in `fallback_providers`;
7. an apply would push its `config.yaml` over a bound of the check (1 MiB, 100 000 values, 4 MiB of YAML or 32 MiB of
   files together with the rest of its home): make the file smaller.

The last one is about the file itself. The good copy an apply has Hermes make of the file after the write
(`backups/config/` of that profile) is part of the home's 4 MiB of YAML, once: from 4.2.9 on only the newest good one
counts there, which is as large as the file. Under 4.2.7 and 4.2.8 every copy there counted, and several applies that changed a
`config.yaml` of about 700 KB or more could take the profile over that bound.

## Upgrading from 4.2.5

Update the plugin in every member profile and in the bot's profile, then run `hermes ctx-discord-policy
check-profile <profile>` for each member profile (the CLI runs the installed version). Where it finds something, fix
it and run `check-profile` again, until the profile passes, before you restart. Then restart the gateway, and only
then apply (`/policy` → Apply configuration, or `hermes ctx-discord-policy apply`), also where nothing changes, as
after every update. A member profile that passed under 4.2.5 fails only where

1. its `approvals.tools` (Hermes main after 1.0.8) holds a rule that says `allow`, or anything but rules that ask or
   deny: an empty rule (`terminal: ""`, `terminal:`), a rule whose name is blank or no text (`true: ask`), or
   `approvals.tools` set to anything but a mapping or null (`tools: []`). Remove that rule there (a call no rule
   matches runs the same as one an `allow` matches; Hermes refuses every call for the others);
2. it sets `webapp.isolate_listener` (Hermes main after 1.0.8) to anything but `false` or an empty value: remove the
   key there;
3. it carries a key of `approvals`, `privacy` or `webapp` the plugin does not know (one a newer Hermes adds), with any
   value, an empty one (`null`, `""`, `[]`, `{}`) included: in Hermes an empty value can take the place of the key's
   default. Remove it there, or add it to `member_profile_keys` once you know what it does;
4. it sets `approvals`, `privacy` or `webapp` to anything but a block of settings or null (`approvals: off`,
   `approvals: []`): Hermes puts such a value in place of all of the block's defaults. Remove it there;
   `member_profile_keys` does not let it through.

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

## Members' turns in a second Hermes (off unless you switch it on)

By default a member's turn runs inside the gateway. Whoever can write a member profile's files on the host can hold the whole
gateway up with a file that keeps its reader waiting, and the member-profile check has to name each such file in
advance. With this switched on for a member profile, its members' turns run in a second Hermes with a folder of its own
and a time limit on every answer. What goes wrong in it costs that process, and the gateway does not read its files.

**It is new, it is off, and parts of it are missing** (below). While `member_second_hermes` is empty none of the processes,
ports, profiles or files of this section exist on your machine, and members' turns run as they always did.

To switch it on for the member profile `members`:

1. `hermes config set plugins.entries.ctx_discord_policy.settings.member_second_hermes members` (several: separated by
   commas).
2. `hermes ctx-discord-policy check-profile members` until it says `ready`. It names what is missing: a Hermes that cannot
   do it, a `.env` beside Hermes' code, a login the profile uses.
3. `hermes ctx-discord-policy apply`, then restart the gateway, then `apply` again if a server is still pending.

From the moment the setting is written until that restart the members of the profile are told to try again later: once a
profile is named there, no turn of theirs runs in the gateway.

To switch it off, empty the setting, apply and restart; until the restart those members are told to try again later. Your member profile is as you left it: the plugin changes nothing
in it for this. The conversations members had meanwhile stay in the second Hermes' folder.

What happens then:

- **Your member profile holds the settings, and nobody's turn runs in it.** The plugin makes a second profile,
  `members-front`, and members' routes lead there. It holds the plugin and the address Hermes' proxy mode
  (`gateway.proxy_url`) sends its messages to, a port of 127.0.0.1 in the gateway. It has no key of a provider and no
  login, and it names a model at an address where there is none. Do not edit it: a front that is not what the plugin
  wrote lets nobody through, and the gateway writes it again when the bot connects and every half minute.
- **From your member profile the second Hermes gets** its `model`, its providers and fallbacks, `agent`, `auxiliary`,
  `compression` and the like, `SOUL.md`, and the keys in its `.env`, with the administrator's settings (`/etc/hermes`)
  over them. A key written into `config.yaml` itself is handed over like one in `.env`, and so is an address with a
  password in it. A change counts from the next message on; the plugin's process is then started anew for all profiles,
  and answers being worked on are lost.
- **The checks are the same**: the profile's check, the servers you let in, `@` references and skill commands, what is
  taken out of an answer. The guidance of the server and what a message quotes reach the model as before. Where Hermes
  joins messages of several people into one turn, nobody's quoted messages are added and the answer pings nobody.
- **The model has one tool, the channel's recent messages** (`policy_channel_history`), under the same rules as in the
  gateway: only where the server allows it, only what the sender and everyone who sees the answer may read, and only of the
  channel the message was written in. The second Hermes does not load this plugin for it, nor any of yours. The tool is one
  file, which is written into the second Hermes' own folder with its configuration (beside three that look after the pictures
  and the memory); for as long as an answer is worked on,
  the plugin lays the snapshot of that message beside it, under the name of the conversation, and takes it away when the
  answer is there. So nothing of your Hermes folder is opened to the second Hermes, it gets no login of the bot, and it
  connects to nothing for it. Where a turn joins messages of several people, the tool says that there is no history.
- **Pictures reach the model as in the gateway** (PNG, JPEG, GIF, WebP): the plugin opens exactly the files Hermes fetched
  for this message, in the picture cache of the bot's profile (or of the front), and hands them over inside of the request. A model that takes no
  pictures gets a description, if `auxiliary.vision` in your member profile names one that does. Hermes takes 10 pictures and
  10 MB for one request, which is about 7 MB of pictures; what is over that is left out, and the model is told. Turns
  with pictures wait for each other where together they would carry more than one request may; a message without one waits
  for none of them. Hermes keeps each picture with the conversation, in the second Hermes' folder, where it takes up to
  three times its size while its turn runs, and once or twice after that. Pictures get half of
  what it may hold (`member_folder_mb`): once it is that full, pictures are left out, the model is told, the text is
  answered as before, and the operators get a direct message. (Of the least it may be set to, 256 MB, Hermes' own files take
  nearly half: then there are no pictures.) Nothing takes old pictures away yet: they stay as long as their conversation,
  so members can use that half up, and then there are no pictures for anybody until you make room. Of a text file the model
  reads what Hermes quotes in the message (up to 100 KB); of any other file it is told name and type.
- **A picture the model's provider does not take ends no conversation.** Hermes sends the newest pictures of a conversation
  along with each message after them, so one that is refused would make each of them fail. In the second Hermes such a request is
  sent once more without pictures, after what Hermes itself does about a failure: make a picture smaller, try again, ask your
  fallback model. What becomes of the pictures then depends on whether this model has taken them in this conversation before:
  - *One it has never taken* is left out from then on, until somebody sends it again, where, for the message it came with, the
    provider refused the request with it and answered the one without it, nothing was heard until the time limit, or the
    provider's filter ended the answer. Whoever wrote reads that below the answer, once. Which of several new pictures in one
    message it was is not found out: all of them are left out. After any other failure it is tried again, less and less often:
    from the second in a row on it is left out of the next answer, then of the next 3, of 7 and so on.
  - *One it has taken* stays, as the reason can be what somebody wrote. Only the answer that was not to be had with it is
    without it. Where one message after the other of the same person fails with it, it is left out of more and more of the
    answers to that person in the same way, and is then tried again by itself, or sooner if somebody sends it again. Nobody
    else's answers are without it for that: whoever writes what comes to nothing goes without the pictures, not the others. (A
    message that got no answer goes along with the next one, so what comes of that counts for both who wrote.) The same holds
    for a picture that was never taken, for all messages but the one it came with. Only where the provider refuses every
    request that has somebody's older message and the pictures in it is each answer without them, for as long as Hermes
    sends that message along.
  - *What says nothing about a picture* (too many requests, a provider that is overloaded or down, a wrong key, no credit, a
    message or a conversation that is too long for the model) does not even do that to one that was taken before; nor does a
    model that is still writing or thinking at the time limit. (A long call of a tool counts as silence, as Hermes does not
    say that the model writes one, and so does a provider that fails and is asked again until the limit.)

  An answer that is without a picture for one of these reasons, or because the folder has no room for it, says so below, or
  the one before said for how many answers; and the model is told as well. Where a conversation is too long with the pictures,
  the answer comes without them, and Hermes shortens the conversation where it is too long without them too; its summary of the older
  messages holds no pictures. A refusal that reads as if the model took no pictures at all reaches Hermes without its text where
  the model has taken one before or somebody wrote those words: Hermes would send none any more. What the provider said is in the
  log.
- **A picture is made smaller in a process of its own.** Where the provider refuses one as too large, the plugin has Hermes' own
  function make it smaller in another process, one picture at a time. So what a picture takes too much of is about that picture and
  about nobody's answer. How much memory it takes is read from its beginning: of what kind it is, how many pixels it has, and of a WebP
  or a GIF also whether something in it is transparent, which takes more. The process is started where that fits into what the second
  Hermes itself has left, with what others are unpacking at that moment and with room for a message, and gets no more than that. Where
  only other pictures are in its way, it waits for them. A WebP, or a GIF with something transparent in it, that would not fit without
  them either is tried with less, which is enough for many of them, and is left out where that is too little.
  There is no number of pixels in the settings: with more memory (`member_memory_mb`) larger ones fit. A file whose beginning is not
  understood to the last byte does not fit, however small the picture seems to be. All pictures of a request together have half of the
  time that is left of the turn (`member_turn_seconds`), the other half is for the answer; where the turn is over or stopped, so is
  the process. One that cannot be made smaller is left out, whoever sent it reads so below the answer, and the others are there. One
  that others left no room for, for as long as it could wait, is there again with the next message. Where the plugin cannot do it with
  the Hermes that runs, none is made smaller, and the answer comes without them. Each picture costs the start of
  Python and of what Hermes needs for that: measured, half a second to one more with Hermes 0.23.2, and one to two and a half with 1.1.1.
- **What this does not cover:** pictures that Hermes gives to another model to be described (`auxiliary.vision`) do not go through the
  plugin's own process. That is one of the parts that are missing: until it is there, leave `member_second_hermes` empty. And pictures
  that take all of their time keep their room for as long: large pictures of others can be missing in an answer then. Messages and
  answers do not wait for that.
- **What failed turns leave in the second Hermes' folder is taken away** after each turn, every half minute and when the gateway
  starts: the whole request that Hermes writes down when one fails for good (`sessions/request_dump_*`, with every picture in it
  on Hermes before v1.1.1), and copies of pictures it does not read again. And no turn sends more bytes of pictures than the
  folder has room for, as a request that fails would be written there.
- **Anything missing means no answer, not a turn in the gateway**: no process, no port, a changed front, a wrong key, a
  front in which the plugin is not loaded. The member is told to try again later. When the bot connects, the gateway
  writes the front again where it has to and loads the plugin in it, before it takes a message; from then on the plugin
  ends a turn there whatever becomes of the files.

  When Hermes loads the plugins of the front anew, as it does when a plugin is installed, updated or switched on in it, the
  copy that is unloaded writes `config.yaml` and `.env` first if they are gone or changed, so Hermes finds the plugin again.

  One case is left: both files are gone, the gateway cannot write them, as in a folder that no longer belongs to its user,
  and the plugin is not loaded in the front, or Hermes loads its plugins anew. (The same holds where somebody deletes both
  files once more in the very moment between that writing and Hermes' reading; there it lasts half a minute at most.) A
  message then runs in the gateway as in any profile without a configuration: with a login of the default profile, and with
  the tools Hermes gives such a profile, which can run commands and read and write files on your machine. The operators get
  a direct message that says to stop the gateway.

  Where the two files are gone before the gateway starts, Hermes does not serve the front and drops its members' messages
  without an answer. The gateway writes the files, and the next start has them.

  An administrator's managed settings (`/etc/hermes`) that name a model lie over the front's: there only the plugin's
  copy in the front keeps a command or a picture from that model.

Not there yet:

- voice messages, recordings and videos: the answering model is told that something was attached. In the gateway Hermes
  writes down what is said in a voice message;
- pictures in other formats (HEIC, AVIF, BMP and the like), which Hermes converts in the gateway: here the model is told;
- commands, but for `/new`, `/reset`, `/stop`, `/help`, `/commands` and `/whoami`: others can ask a model in the gateway,
  so members of such a profile cannot use them, whatever `group_user_allowed_commands` says;
- logins (OAuth, `auth.json`): the profile needs an API key;
- `/policy` and the settings page do not show the state; `hermes ctx-discord-policy status` does, with every profile
  that is held and every folder that was laid aside, and the operators get a direct message when a profile is held
  (`notify_operators`);
- the members' conversations begin anew when you switch it on, and again when you switch it off.

You need Hermes 0.23.2 or newer, about 0.5 GB of memory for each profile, 236 MB of free disk for the first start of each
and 118 MB more that are kept for the gateway (twice and once `member_disk_free_mb`), and room for `member_processes`
(300) times the profiles, besides the gateway's own, under the container's limit of processes (`pids_limit`). `status` says where one of these does not hold.

What there is on your machine then:

- **Background processes that stay.** One small process of the plugin (about 50 MB), and for each member profile one
  second Hermes (300 to 450 MB) with a small process that watches it. They are started by the gateway and end with it,
  also when the gateway is killed, and with them everything a second Hermes started. (On kernels before 6.12 that is
  not certain for programs that keep starting others faster than they can be ended.) A second Hermes nobody writes to
  for 30 minutes ends (`member_idle_minutes`, 0 keeps it) and starts with the next message, which then waits for the
  start.
- **Local ports.** Two ports of 127.0.0.1 for the plugin, and two for each second Hermes, one in use. The gateway opens the
  plugin's two itself and keeps them as long as it runs, so that a member profile's key and messages reach no other
  program there; while the plugin's process is not running, callers are turned away. The first one, which the front's
  messages go to, is chosen once and stands in `plugin-data/ctx_discord_policy/second_hermes.json`. Before each message
  the plugin asks whether it is the gateway that answers there. If another program has the port when the gateway starts,
  members get no answers until it is free. The second one leads to the plugin's process, and the system picks it when the
  gateway starts. It picks the ports of a second Hermes as well, which stay its own as long as the plugin's process runs,
  also between two starts (Linux). Where another program has the first one all the same, nothing is sent there and the next
  start gets the second, with a new one kept beside it.

  From Linux 6.7 on, and with the filter below, a second Hermes connects neither to the plugin's two ports nor to those two
  of another second Hermes. What it is shut out from is said when it starts: if other programs take one port after the
  other from another second Hermes while this one runs, it can reach the third one that gets, until this one is started
  anew. The kernel does not ask on which machine: a model on another one, at a port that has one of the refused numbers,
  is out of reach until the gateway is started anew, and one at the number of the plugin's first port for good (`port` in
  `second_hermes.json`; for another one stop the gateway, remove that file, apply, and start it again). Without a key all
  of these ports say that they are alive, and nothing else. Nothing listens on an address other machines reach.
- **Where keys go.** The gateway hands the member profile's provider keys to the plugin's process through a pipe, and
  that process puts them into the second Hermes' environment. No key is written to a file or a command line. The second
  Hermes gets none of the gateway's other keys: of the gateway's environment it gets the user's name, search paths,
  language, time zone, certificates and proxy (with the password, if the proxy's address holds one). It does not read
  the settings an administrator made for all of the machine's Hermes (`/etc/hermes`; the plugin puts them into its
  configuration), and no `AGENTS.md` from outside of
  its folder. A `.env` in the folder of Hermes' own code would reach every Hermes on the machine, and there is no switch
  for it: with one there the second Hermes does not run, and the state names the file. Move its lines to the `.env` of
  your Hermes root.
- **What it can reach.** On Linux with Landlock the second Hermes, and all it starts, can write its own folder and read
  the system's programs and Hermes' code with all that lies in that folder. How far it holds depends on the kernel:

  | From kernel | It can not |
  |---|---|
  | 5.13 | read, change or delete other files: not the Hermes root with your configuration and keys |
  | 6.2 | empty other files |
  | 6.7 | open a port of its choice, such as another program's, take more than its share of the ports this machine gives out, and connect to the plugin's two ports or to the second Hermes of another member profile (together with the filter below) |
  | 6.12 | end processes of the gateway's user, the gateway among them |
  | 7.1 | use local sockets of other programs |
  | 7.2 | open a port of its choice for UDP, or all of them |

  On x86-64 and ARM64 a filter on system calls also keeps it from putting limits on the gateway's processes until they
  end, from leaving memory in use that belongs to no process, from closing your files to you or making you wait for
  them (`chmod` and `chown` change nothing in it, on its own files either; what it makes is closed to others from the
  start), from using up the watches on files (`inotify`) that the system gives to one user, from choosing the port a
  connection goes out from, from opening a connection by its first message (TCP Fast Open), which Landlock on many
  kernels before 7.2 does not look at, and from hiding its open files from being counted. Of the internet's protocols it
  has TCP, UDP and ping, and beside those sockets on this machine and to the kernel. The filter is a list of what is
  refused; everything else goes through. Where the gateway
  runs as root, or with some of root's rights, the second Hermes has none of them, and it can make no device in its
  folder.

  Each connection has one of the ports this machine gives out (28 000 by default), often for a minute longer than it lasts,
  and so has each question to a name server while it waits for the answer. The system asks the small process that watches a
  second Hermes for each socket, and that one gives it the ports of a share: a quarter of all for the member profiles
  together, each with a part of its own. The other three quarters are the gateway's and everybody else's, whatever a second
  Hermes does. A second Hermes that opens more connections to one address within a minute than it has ports (7 000 where
  there is one member profile) gets no further ones there until the minute is over. Where you change what the system gives
  out (`net.ipv4.ip_local_port_range`), every second Hermes is ended and started anew with a share of that.

  The state calls it confined only where all of this holds, and else names what is open. By default it runs all the
  same; with `member_confinement_required` it runs only where all of it holds, so not on kernels before 7.2, macOS or
  Windows. On no kernel are its other connections limited: it has to reach its model, and so it also reaches programs that
  listen on this machine. Nor is it kept from the names of your files, from changing
  their times, from locks (`flock`) on files it may read, which make another program wait that asks for the same lock,
  from other things the system gives to a user as a whole (memory for pipes, what `epoll` watches), or from the command
  lines of other processes. Do not pass a key to a program on its command line. Python code that makes a
  `multiprocessing.Lock` does not run in it.
- **Files**, in `plugin-data/ctx_discord_policy/`, readable by you alone: the second Hermes' own folder with the members'
  conversations, its log and the one before, the log and the state of the plugin's process, and `runs.json`: which
  answers are being worked on, so that a conversation goes on after a crash. A member's message stands in it for the
  moment until Hermes has taken it, and stays with a folder that is laid aside in that moment. While an answer is worked
  on, the channel's recent messages lie in the second Hermes' folder for the tool that reads them. A small folder for sockets
  lies in `$XDG_RUNTIME_DIR` or the system's temporary folder while it runs. If these files or folders lose the rights they were made with, they get them back
  before each use and every few seconds. On a processor without the filter a second Hermes could take them away again
  and again, those of other member profiles too, and hold them up for as long as it runs.
- **Room on the disk.** A second Hermes' folder has about 120 MB at first and grows with the conversations. It may
  take a quarter of the space there is, shared between the member profiles, or what `member_folder_mb` says, and a
  quarter of the files the disk has room for, or `member_folder_files`. It is weighed every few seconds, and at once
  when the disk loses much, so what is written in between comes on top. A deleted file that it has open counts with
  it. One that has more is ended. Some file systems set room aside behind the end of a growing file (XFS: up to twice as
  much as was written). Where the file system can be told not to, as XFS can, the plugin does that for this folder and
  all that is made in it (an extent size hint of one block), so what is weighed is what was written. Room that is set
  aside all the same counts for as long as it is taken: behind a file that was there before 4.2.27, or on a file system
  that cannot be told. Where it cannot be told, the log of the plugin's process says so once for each start of a
  second Hermes, and `status` shows it. The logs take 16 MB for each second Hermes and as much for the plugin's
  process (`member_log_mb`).
- **When the disk runs full.** A start needs 118 MB and room for 5 400 files: that is the most a new folder was seen to
  have (`member_disk_free_mb`, `member_disk_free_files`). With less than that left, every second Hermes is ended and none
  is started. There are also ways to keep a file
  on the disk where nobody finds it. So when less space is left than a second Hermes may take, and more than that went
  since it started, it is ended as well, whoever used it; the one that wrote most of it last goes first, also where
  the disk was full only for moments and that was seen twice. Both can end one that had no part in it. The answer it was working on is lost, and the member is asked to try again. The
  conversations are not: its folder stays, and it goes on in it.

  A program that writes as fast as the disk takes it can fill the last gigabyte before anybody has looked. For that the
  plugin keeps 118 MB in reserve, in a file (`reserve` in the plugin's folder) that is there while a second Hermes
  runs. When the disk is full and all of them have ended, the file goes, and the gateway has that room. The member
  profiles are then held (below) until you make room: a start needs those 118 MB again as well. There is no such
  reserve for the number of files a disk has room for.
- **No conversation is removed, and none begins again without you.** The plugin removes no folder of a second Hermes,
  whatever has become of it: nobody else has the conversations in it. Nor does it begin a new one by itself, unless
  you allow it (`member_new_folders`, 0 by default). Where the folder cannot be used, the member profile is **held**:
  nothing is started for it, members are told to try again later, and it goes on by itself once that has changed. That
  is so where the disk is nearly full, where the folder grew too large, and where something in it cannot be read by
  the gateway's user. Where a second Hermes answers nobody, however often, it is started again in the same folder, with
  a pause of up to 300 seconds in between (`member_restart_pause_seconds`): whatever the reason was, the profile goes on
  once it is gone. If the reason is in the folder, that is after you mended it. (One conversation can still begin again
  by itself: where Hermes never lets go of an answer in it that was cut off, as after the member profile's key was
  changed. Else every later message in it would wait forever.)

  What is up to you: the state (`broker.json` in the plugin's folder) names each member profile that is held (`state`,
  `why`, `since`, `folder`) and each folder that was laid aside (`set_aside`: `folder`, `why`, `since`; the one with
  `comes_back` is still needed). `why` can hold names of files that a member made up. For one that is held:

  - *It grew too large.* `why` tells how large. Nothing runs in it, so you can remove from it what is not needed, and
    its conversations go on. Or give it more with `member_folder_mb` or `member_folder_files`.
  - *The disk is nearly full.* Make room, or remove a folder that was laid aside and that you do not need, at any time, as
    a whole: `rm -r <member profile's folder>/set-aside/<time>`.
  - *To begin the conversations again in a new folder,* lay the old one aside:
    `cd <member profile's folder> && mkdir -p set-aside && mkdir set-aside/old && mv runs.json run.limit.json run set-aside/old/`.
    (The two files belong to it, and `run` goes last; `runs.json` is there from the first message on. Where there is an
    `old` already nothing is moved: take another name.) While the profile is held you can do that at any time, else stop
    the gateway first. The next start makes a new one.

  With `member_new_folders` the plugin does the last of these by itself, for as many folders as you say (one that you
  remove counts no more): where the folder grew too large, and where three in a row answered nobody
  (`member_lives_before_new_folder`). In the second case the new folder is on trial: if it does no better, the old one comes
  back. An end counts only where nothing outside of the folder is seen to be the reason. One that breaks off by itself
  counts, with an error or by a signal of its own (SIGABRT, SIGSEGV), also where its memory (`member_memory_mb`) was
  full; so does one that is ended because it stands still. One does not count that somebody else kills (SIGKILL), or the
  system where no memory is left; one that ends itself because its memory is used up; one that is ended because it has
  more processes or open files than it may; and one where a full disk, the number of processes that can be started, the
  processor or its port is seen to have had a part in it.
  What is not seen can still cost a profile its conversations then, and another member profile can be behind it: it can
  fill a disk with little room for moments that fall between two looks. The old conversations are in `set-aside`. Each
  new folder can grow as large as the limit says, so each takes more of the disk; where that has less than twice what a
  start needs, no new one is begun.

  `set-aside` has to stay on the same disk; what was laid aside can be moved anywhere. To take a folder back, stop the
  gateway and swap `run`, `runs.json` and `run.limit.json` in the member profile's folder with those in
  `set-aside/<time>`, and remove `run.on-trial` there if it exists: that ends the trial of what you just swapped out.
  Remove `why.json` in `set-aside/<time>` too: it was about the folder you took back. One that had grown too large needs a
  larger `member_folder_mb` or `member_folder_files` first, else it is held or laid aside again.
- **What one member profile can do to another.** Code that runs in its second Hermes can fill the disk or take the
  processor. This costs the other profile answers, again and again, and holds it for as long as the disk is full, which
  can be until you make room. On kernels before 6.7, or on a processor without the filter, it can also open connections
  to another second Hermes, until that has more than it may and is ended, or to the plugin's process, until that can
  take no more: then no member profile gets answers, until its own second Hermes ends. There it can also keep connections
  open to the plugin's first port, each of which is an open file of the gateway, and take all the ports this machine
  gives out: then no new connection goes out from the same network, the gateway's own to Discord and to its model
  neither, until a minute after that second Hermes has ended. (Between 6.7 and 7.2 the same is possible for UDP alone:
  then no program there finds the address of a name.) The state says so, and names the reason where the system does not let
  the plugin give out a share.

  None of this costs another profile a conversation: none begins again without you. With `member_new_folders` above 0
  that is not certain (above).
- **Memory, processes, processor.** One process of a second Hermes gets a quarter of the memory, 2 to 6 GB
  (`member_memory_mb`); several of them can take more together. Where memory runs out, the system ends a second Hermes
  first. One that has used up what it may have itself, so that it can start no thread or hold no message any more, ends once no
  other answer is being worked on in it: whoever still waits for one is asked to try again, and the next one is started. One that has
  so little left that it cannot even do that may stand still, also for everybody else in it, until the plugin's process ends it
  (`member_silence_seconds`). And one can break off where it gets no memory, in whatever way: with an error, or by a signal. The log
  of that process says which it was, and `out_of_memory` in its `broker.json` counts them all: how many ended themselves for want of
  memory; how many were ended, for their silence or for an answer that did not stop, after they had had less left than a message takes;
  how many broke off within 10 seconds (`member_end_seconds`) after that; and how many the system ended because the machine or the
  container had no memory left. One that somebody else kills is not counted; one that is asked to end (SIGTERM) ends by itself, so it
  is counted where it is full by then. Two others are counted that did not end for want of memory: one that breaks off for another
  reason within those 10 seconds, and one that somebody else kills within 10 seconds after the system ended something else in the same
  container or service because there was no memory left. (All but the first are counted on Linux only, the last where the system keeps
  such a count: cgroup v2. How much one has left is looked at ten times a second: one that is full and gone between two looks is not
  counted, and the log says how it ended. Where what one has left cannot be read at a moment, an end for want of memory can be missing
  in the number. That the system has ended one is told from its count, which has to have grown in those 10 seconds. Where it has not
  been seen to and cannot be read when one is killed, or never could be before that, nobody can say who it was: that end is not
  counted, and the log says that the count could not be read. Where it could not be read for a while, what the system ended meanwhile
  counts from when it can be again: one that somebody else kills within 10 seconds after that is counted, too. The numbers begin
  again with the plugin's process.) It is a number and nothing more:
  one that breaks off with its memory full is started again like one that breaks off for another reason, and where
  `member_new_folders` is above 0 it is one of those in a row after which a new folder is tried (above). What a request leaves in
  memory is taken away after it, so many pictures alone do not bring that about.
  One with more than 300 processes and threads (`member_processes`) or 2000 open files and connections
  (`member_open_files`) is ended, and so is one with a process that does not let itself be looked into. They are
  counted twice a second, and until then it can use up what a container allows the gateway to start (measured with
  room for 400: up to half a second in which the gateway could start nothing). The number is for each member profile:
  two with 300 each can go beyond a limit of 400 together, and none of them is ended for it. Set `member_processes` so
  that all second Hermes and the gateway together stay below that number. For the processor it comes behind the gateway (`member_nice`), but
  many processes at work can still slow the gateway down: `dsp/broker/settings.py` says by how much.
- **Time limits**, each a setting: 300 seconds for an answer (`member_turn_seconds`), 60 for a member to wait for a start
  and for a start to stand still (`member_start_seconds`), 30 without any sign of life (`member_silence_seconds`). An
  answer over its limit is stopped; if it does not stop, the second Hermes is ended and started anew, and other members
  who waited for an answer from it are asked to try again. That is after 30 seconds more, or, while its process computes and answers,
  as when Hermes makes pictures smaller, after as long again as an answer may take. `dsp/broker/settings.py` has all of the settings, with what
  most of them were measured on.

Tested on Linux only.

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
  and listens on nothing of Hermes', with one exception, which is never in your gateway: in a second Hermes
  (`member_second_hermes`, off by default) the files that the plugin puts there stand, for as long as it runs, in the place of
  two of Hermes' functions, `_try_shrink_image_parts_in_messages` of its agent and `agent.image_routing._transcode_to_png`, so that
  a picture is made smaller in a process of its own. Should a later Hermes no longer call these two, the plugin's test suite fails,
  but a second Hermes that runs does not say so yet. It registers through `PluginContext` only: the hooks `pre_gateway_dispatch`,
  `pre_llm_call`, `pre_tool_call` and `transform_llm_output` (each profile's copy all four; Hermes asks the plugins
  of the profile a message is routed to), in every profile but the default one also the `llm_request` middleware and the hooks
  `pre_api_request` and `post_api_request` (next points), in the profiles whose answers it holds until they are whole (a member
  profile's) also the hook `on_stream_end`, which only listens, the tool `policy_channel_history`
  (on Hermes 0.23.2 and 0.23.5, whose `register_tool` has no `default_platforms`, only in a profile whose Discord
  toolsets name it), a CLI command, a Discord platform handler and read-only RPC methods. The platform handler works
  on the discord.py client Hermes hands it, no Hermes object: `/policy` on the bot's command tree with its buttons
  (`add_dynamic_items`), and listeners added with discord.py's `add_listener` for messages (`on_message`), for
  `/policy`'s command sync (`on_ready`, `on_guild_join`, `on_guild_remove`) and for the server directory (`on_ready`
  and the server, channel, role and emoji events); when the bot connects it also starts one thread of the plugin's
  own in the gateway process, the timer of the check that takes members out when a member profile loses the plugin
  (once per process and Hermes root; it reads files and writes `config.yaml` only on a finding, never on the event
  loop). While a member profile is checked, the process that asks (the gateway, the CLI, the dashboard) has one more process
  of the plugin and a few threads that talk to it. That process is its own program run, not a copy of the gateway: it loads
  Hermes and the plugins of the member profile with the gateway's environment, asks Hermes, writes the profile's
  `config.yaml` where an apply orders it, and ends with its answer, at its limit, or with the process that asked. It runs the
  plugin's code as the asking process loaded it. Its entries in `sys.modules` are made by the settings page
  backend (`dashboard/plugin_api.py`): it loads the plugin's own `dsp` package under a private name,
  `ctx_discord_policy_dashboard_<hash>`, so the package's relative imports resolve, as Hermes' loader does for that
  file, and the package's modules it imports are entered under that name too; no Hermes module is replaced, and
  Hermes' core-override lint finds nothing. A hook that fails blocks (`pre_tool_call`), drops
  (`pre_gateway_dispatch`) or withholds the answer (`transform_llm_output`); a failing `pre_llm_call` leaves the
  turn without the plugin's context.
- **Your machines are not told to members.** A member's turn has no tool for the SSH machines you opened to the agent and cannot
  reach them; the loaded plugin also takes the section that lists them, with everything said about them there, and the one about the
  computer you use Hermes Desktop on, out of the system text of each request a member's turn sends to the model (`llm_request`,
  Hermes' own middleware for plugins). A section goes up to the next heading or the end of its list. While a machine is opened, every other
  paragraph that names it by your note, by its user and host or by two different names goes as well, also one of the profile's own
  `SOUL.md` (the log says so once), and so does a text of the profile under one of the headings `## Connected machines` and
  `## User's computer`. While none is opened, the profile's own texts stay. The kind of system the gateway runs on and the paths
  of its folders stay in the prompt, as with every Hermes.
- **The gateway's home channels are not told to members.** The loaded plugin keeps them, the other platforms of the gateway and
  the targets of scheduled tasks out of each request a member's turn sends to the model. The server, the channel and its topic and
  the member's name stay.
- **Beside a machine, a home channel or another platform an answer goes out only if the plugin had every request of its turn.**
  That is so while a machine is opened to the agent, the gateway has a home channel on any platform, or a platform beside
  Discord is connected; `check-profile` says for a member profile whether it is so, and why (by the files, not by the
  running gateway). The answer has to be, word for word, what the model said to one of the requests, or the pieces of a
  long one, and goes out as that text came back, new lines and indentation included (where two pieces of a long one meet the
  plugin has them from `on_stream_end`: with a provider that does not stream, or with `model.streaming: false`, one new line
  stands there, or the white space the second one begins with; where the model wrote none, the two meet as in Hermes' answer,
  with one new line or with nothing in between, and a text the second one repeats from the end of the first stands there once
  where it does so in Hermes' answer); otherwise the member gets a note to
  try again ("This answer could not be completed. ..."), and the log says why. The note comes instead of
  - the summary at the end of a turn that used up its rounds (`agent.max_turns`),
  - every answer of a mixture of agents,
  - an answer cut off several times over,
  - Hermes' own messages: about a failed provider, about an empty answer, and that it stopped after many equal tool calls.

  A turn that is interrupted while the model is asked, as by a restart of the gateway, gets no note: it ends with one
  fixed text, and nothing is sent for it. The same holds in a turn that is resumed after a restart before the first
  message came in. Leave `display.show_reasoning` off in a member profile: the plugin cannot withhold what it shows. Your
  own turns, other platforms' turns and what Hermes stores of a session stay as they are. `check-profile` also names
  opened machines, `display.show_reasoning`, a mixture of agents, and prompt texts set in the gateway's environment. None
  of them makes a profile fail.
- **Guidance and linked content are data.** A server's guidance and quoted messages are marked and quoted in the
  turn; they cannot open tools or change who is an operator. Linked messages, the recent messages of mentioned
  channels (at most two) and an earlier media message pointed at (`^`) are read with the rights of the person
  who wrote the message, from the same server only; in members' turns only what everyone who sees the answer
  may read; in your own turns only where you switch that on (`/policy` → Operator turns → Message links).
- **Members' turns run on your account.** Every message of a member that reaches the bot starts a turn with the
  member profile's model settings, at your cost; the plugin has no rate limit of its own. The member profile's memory is off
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
  environment of the running gateway process (`psutil` returns all of it; the plugin keeps these keys only, and none
  Hermes wrote there itself from `config.yaml`; before it takes a role out it hands all of it to the process in which Hermes
  says who gets in then, in memory only); for
  `uninstall` and the withdrawal, which ask whom Hermes lets in without a member role, also `GATEWAY_ALLOWED_USERS`
  and `DISCORD_ALLOWED_CHANNELS` from both, and for `uninstall` Hermes' pairing approvals for Discord
  (`platforms/pairing/discord-approved.json`, or `pairing/discord-approved.json` of older Hermes; counted, never
  shown); in the gateway process its own
  `DISCORD_REQUIRE_MENTION` and `DISCORD_FREE_RESPONSE_CHANNELS` (whether a message can become a turn); the
  gateway's own record `gateway_state.json`, whether a process holds its `gateway.lock` (`gateway.status`) and whether its
  `gateway.pid` is there; the `config.yaml` of
  member and operators' profiles; the machines Hermes knows (`gateway-connections.json` and `gateway-connection-notes.json` in
  the Hermes root) and the home channels of the running gateway (from the gateway Hermes hands to `pre_gateway_dispatch`), to
  find their names in a member's prompt, never shown; for `check-profile` the gateway's configuration as Hermes loads it, with
  what the default profile's `.env` sets: only the names of the platforms that are connected or have a home channel are shown;
  the names a member profile's `.env` and `.op.env` set (Hermes' `agent.secret_scope.load_env_file` and, for the process
  environment, `hermes_cli.env_loader._parse_dotenv_file`, the only readers that open the file: the plugin itself looks
  at its type, size and access only; the values stay in memory, only names are shown), the same of the administrator's
  managed `.env`, the member profile's configuration as Hermes loads it (the managed
  overlay, `${VAR}` expanded; values stay in memory, only paths are shown), its `cron/jobs.json`, its
  `gateway.json`, the entries of its `hooks/`, `plugins/` and `skill-bundles/` folders (bundle names) and of its
  working directory, Hermes' install records in its `plugins/` folder and the plugin's own copy there (its
  `plugin.yaml`), its skills (Hermes' skill finder), and the YAML Hermes reads in a member's turn (the files at the top
  of its home and in `status_phrases/`, `locales/`, `skins/` and `proxy/`, parsed for their shape only, never kept), and
  what kind of entry, and for JSON what size, Hermes' own state is directly in its home, `cache/`, `bot-desktop/`, `runtime/`
  and `state/` (listed, never opened); Hermes' shipped plugin catalog (`plugin-catalog/<name>.yaml`
  of the running Hermes, as files) for the default platform plugins; the toolsets Hermes knows (below); Hermes' own
  classification of keys and `.env` names
  (`DEFAULT_CONFIG`, `OPTIONAL_ENV_VARS`, `TERMINAL_CONFIG_ENV_MAP`, the platform names), Hermes' parser of `@`
  references and its reading of a command (`MessageEvent.get_command`) for members' messages, Hermes' Discord
  defaults and shipped files (capability probes). The settings page backend
  also reads the bot's token through Hermes' secret scope
  (`agent.secret_scope`) to find server members and user names on Discord when you add an operator
  (`member_search: off` turns that off), and the dashboard's public URL (`HERMES_DASHBOARD_PUBLIC_URL` or
  `dashboard.public_url`) for its origin check.
- **Thirty-four names outside Hermes' published plugin API** (`hermes_cli/data/plugin_api.json`), all in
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
  - `speech.transcription.settings.BUILTIN_STT_PROVIDERS` and `speech.command_provider.BUILTIN_TTS_PROVIDERS`
    (`tools.transcription_common.BUILTIN_STT_PROVIDERS` and `tools.tts_tool.BUILTIN_TTS_PROVIDERS` on 0.23.2):
    Hermes' own speech providers, so a member profile names only one the running Hermes ships; where they cannot be
    read, the plugin's reviewed lists count alone;
  - `hermes_cli.left_core_migration.LEFT_CORE` and `hermes_cli.left_core_migration.feature_in_use`: the features that
    left Hermes' core and Hermes' own reading of whether a home uses one (for such a home Hermes installs the feature's
    plugin by itself), asked for each member profile's home, and the platforms among them; there is no public way to ask
    what Hermes will install into a profile; where it cannot answer, or the plugin cannot read them, that is a finding;
  - `hermes_cli.left_core_migration.migrate` (on 0.23.2 the module above): the records its installer reads before it
    installs (`_read_config`, `_marked`, `_predates_split`, `_INSTALLED_KEY`, `_DEFAULT_INSTALLED_KEY`), so a feature
    Hermes counts as used whose plugin it never installs there is no finding. A record counts only where the
    installer's `_pending` refers to it (only the names its code refers to are read; it is never called, as it
    writes); a name that is missing, or a call that fails, rules nothing out, and the finding stays;
  - `hermes_cli.fallback_config.get_fallback_chain` and
    `hermes_cli.runtime_provider_custom.named_custom_provider_config_path`: which providers a member profile's fallback
    chain names, and whether a provider name is an endpoint of the profile's own, so that a main provider from a plugin
    turned off for members is a finding only where nothing else answers; where either cannot be asked, it counts as no;
  - `gateway.run.load_gateway_config_for_runner`, `gateway.run._profile_runtime_scope` and
    `plugins.platforms.discord.adapter.DiscordAdapter`, only in the process that asks whom Hermes lets in by a
    `config.yaml` that is not written yet: the way of a gateway's start and the adapter's own decision; where one is
    missing or fails, there is no answer and no member role is taken out;
  - what the environment says there, and who put it there: `tui_gateway.launch_profile_policy.owner_secret_scope` and
    `tui_gateway.launch_profile_policy.capture_launch_env` (a profile's own environment, and the one a gateway of several
    profiles froze), `gateway.bridged_env.BRIDGED_ENV_MARKER_PREFIX` with `gateway.bridged_env.bridged_env_digest` and
    `gateway.config_loader.bridged_allow_all_users` (what Hermes wrote there from `config.yaml`),
    `hermes_cli.env_loader.has_nonblank_dotenv_value` and `hermes_cli.env_loader.get_secret_source_values` (what came from
    `.env` or a secret source), and `hermes_cli.managed_scope.get_managed_dir` with
    `hermes_cli.managed_scope._DEFAULT_MANAGED_DIR` (where the administrator's files are);
  - which gateway serves no bot: `gateway.run_sessions_only.running_gateway_is_sessions_only`;
  - to compare a member's answer with what came back in its turn (above): `agent.agent_runtime_helpers.strip_think_blocks`
    (what of a text the model wrote is sent); where it cannot be asked, the text counts as it is;
  - `hermes_cli.plugins._resolve_hook_callback_timeout` (how long Hermes waits for a hook), and
    `hermes_cli.plugins.discover_plugins` with `hermes_cli.plugins.get_plugin_manager` (a member profile's plugins, loaded in
    the checker's process with the call Hermes' gateway makes);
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
  schema migration a copy `policy.json.bak-<schema>-<time>`; while an apply, or the
  choice of a profile, looks at a `config.yaml` of more than about 130 KB as it would be written, a copy of that file in a
  folder `as-written-…`, readable by you alone and removed right after (one a killed process leaves goes with the next);
  such a folder too, with that file and links to the other entries of the profile's home, while Hermes is asked whether the
  profile would still use a feature that left its core once the plugin's Discord row stands in it; and one with the bot
  profile's `config.yaml` and the lines of its `.env` that let people in, while Hermes is asked who gets in once a role is out;
  a file that cannot be used is kept as
  `policy.json.corrupt-<hash>`) and its lock file `policy.json.lock`, `managed.json` (what the plugin wrote into
  `config.yaml`, the member profiles a replaced route led to until the gateway restarts, the servers it took out by
  itself, the member roles and conversation channels an apply wrote for each server, the version whose apply turned
  that on, and the version and process of the gateway whose timer runs the check) and its lock file, `withdraw-checked`
  (empty; its time is that of the timer's last check), `running-gateway.json` (readable by you alone: the variables of the
  running gateway that let people in, as `DISCORD_ALLOWED_USERS`, those of the environment it was started with, and of others that
  `config.yaml` or `.env` names in such a setting a salted hash; how its environment names the administrator's folder, and a salted hash of what a secret source gave of it; which process it is, by its number, its start, the id Linux gives this start of the machine and the number of the
  file it holds as `gateway.lock`; for the command line and the settings page),
  `checker-bytecode/` (Hermes' modules as Python compiled them, about 26 MB; only where the gateway runs with
  `PYTHONDONTWRITEBYTECODE`, as Hermes' container images do, where every process would compile Hermes anew; it can be removed
  at any time), `bot.json` (the bot's application id), `facts/` (one file per message that can become a turn in a server that is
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
- **What only Hermes reads of a member profile's home.** The check looks at every file it has Hermes read, and at Hermes'
  own state by its kind ("The member-profile check"). What Hermes reads elsewhere there (its sessions and logs), a lock
  another process keeps, and what Hermes reads of a served
  profile while the gateway starts, before it asks any plugin (`SOUL.md` among it), can still keep that profile's turns, or
  the gateway, waiting. It takes someone who can write that home, who can change the plugin's copy there as well; a member
  cannot. Where a gateway does not come up, `hermes ctx-discord-policy check-profile <profile>` names what the check would
  find in a member profile. A `SOUL.md` that is a link to a regular file elsewhere is read as Hermes reads it, on purpose:
  its text is part of members' system prompt.
- **The settings page** shows servers, member profiles and what is pending, edits the plugin's settings and
  each server's plain settings, and records the choice of profiles in the policy store (an operator applies it);
  activation, Finish, pause, member role and channels are in `/policy` and on the CLI.
- **macOS and Windows** are listed as platforms, but the test suites run on Linux only.

## Compatibility

| Hermes | Tested | Notes |
|---|---|---|
| `main` | daily, and on every change (reported there, it does not block) | the daily run reports drift as an issue in [GottZ/ctx](https://github.com/GottZ/ctx/issues?q=label%3Actx_discord_policy) with the label `ctx_discord_policy` |
| latest three releases | daily | a security or infrastructure finding turns the run red |
| v1.0.6 | on every change | a release pinned in the workflow; the newest ones are in the daily run |
| v0.23.2 | on every change | oldest supported version |

**A line in the log you can ignore.** Hermes before 1.1.0 writes, as it loads the plugin in a profile, `Plugin
ctx_discord_policy: unknown manifest field(s) ignored: provides_middleware (newer manifest schema or typo; plugin still loads)`.
The field names what the plugin registers for the requests of members' turns. What it names works with the line as without it, and
the contract suite holds that on every Hermes above.

## License

MPL-2.0, see [LICENSE](LICENSE). Part of [ctx](https://github.com/GottZ/ctx); ctx is a separate knowledge store,
and this plugin works without it.
