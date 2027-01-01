# Changelog — ctx_discord_policy

Changes of the plugin from 3.0.3 on. Earlier versions are described in the commit history of this directory.

## 4.2.30

How much memory the plugin gives the process that makes a picture smaller. This concerns only the second Hermes for members' turns
(`member_second_hermes`), which is off as long as you have not switched it on. No setting changed. As after every update: update the
plugin in each profile, run `check-profile` for each member profile, fix what it finds and run it again until the profile passes,
restart the gateway, then apply.

### Fixed

- **A WebP or a GIF with something transparent in it is given the memory it takes to be made smaller**, also where the file is small for
  its number of pixels, as a logo on a transparent ground is. Whether something is transparent is read from the beginning of the file,
  before anything is unpacked. One for which the second Hermes does not have that much is tried with as much as in 4.2.29.
- A WebP with nothing transparent is given a little more as well: one with much detail in a small file can take it.
- Where only other pictures are in its way, a picture waits for them, as before. A WebP, or a GIF with something transparent, now waits
  for more room, so with many large pictures at the same moment it can take longer, or be missing from that one answer.
- The limit stays one: a picture that takes more than its beginning says, or for which the second Hermes has no room, is left out, and
  whoever sent it reads so below the answer.

## 4.2.29

What the plugin's process says of a second Hermes that was killed, and which pictures count as on their way to the model there. This
concerns only the second Hermes for members' turns (`member_second_hermes`), which is off as long as you have not switched it on. And
where Hermes has the setting `auth.inherit_default_logins`, a member profile passes only with `false` there, and one that names the
toolset of a platform that is not in the running Hermes' core fails (which names, and where: below). No setting of the plugin
changed, and on a Hermes without that setting what passed under 4.2.28 passes, but for a member profile that names such a toolset. On a
Hermes the check cannot read, no member profile passes (below). As after every update: update the plugin in each profile, run
`check-profile` for each member profile, fix what it finds and run it again until the profile passes, restart the gateway, then apply.

### Changed

- **A member profile passes only with `auth.inherit_default_logins: false`, where Hermes has that setting.** No entry of
  `member_profile_keys` lets another value through. A profile without the line fails, and members of a profile that fails get no answer.
  An apply writes the line, and so does `hermes -p <profile> config set auth.inherit_default_logins false`, also before you update
  Hermes: on a Hermes without the setting nothing is asked, and any value there passes but a `${...}` reference. `check-profile` asks
  for this value and nothing more: it does not say whether the profile has a login, or whose it is. Write to the bot once as a member
  after the restart.
- `auth` is read key by key there: a key in it that nobody has read is a finding until you allow it (`member_profile_keys`).
- The finding for a profile that names no `model.provider` and whose only key is for a provider that a plugin of Hermes supplies goes by
  the profile's own files and the administrator's managed `.env`, where Hermes has that setting.
- `browser.chromium_sandbox` is a finding until you allow it (`member_profile_keys`), and the finding says what the key is for. The check
  was compared with the other new defaults of that Hermes: `discord.allow_all_mentions_in_direct_sends` may not be on in a member
  profile, whatever you allow, and `dashboard.hsts` may be there with any value but a `${...}` reference.
- **The member-profile check asks the running Hermes which platforms are not in its core, and refuses the toolset of each.** A member
  profile that names `hermes-<platform>` of such a platform (`hermes-irc` for one) in `toolsets`, or in `platform_toolsets` in the row of
  another platform, is refused, also for a platform this version of the plugin does not know by name. Hermes does not count the
  toolsets of Weixin and WeCom as use of their plugins, so those pass. No entry of `member_profile_keys` allows it: take
  the name out, and with it a `_left_core_used` in the profile's `config.yaml` that names the platform. Where Hermes' core has the
  platform, the name is no finding there.
- **Where the check cannot read from Hermes which features are not in its core, every member profile fails**, whatever it names and
  whatever `member_profile_keys` allows, and the finding says to update the plugin. The same holds where it cannot ask
  Hermes for the administrator's managed `.env`.

### Fixed

- **Where the system's count of those it ended for want of memory cannot be read, that is not taken for a count of 0.** A second Hermes
  that was killed counts in `out_of_memory` (`broker.json`) as ended by the system where two readings of that count say so, also where
  the count began again in between. Where none say so and the count cannot be read when it is killed, or never could be before that, it
  is not counted, and the log of the plugin's process says that the count could not be read. The README says what the number does not
  tell apart ("Memory, processes, processor"). When the next one is started, whether a new folder is tried and what members read does not
  depend on it.
- **A picture is on its way to the model only until there is an answer, or a word from the provider.** Hermes tells the plugin in a
  thread of its own that the model has begun to write, so that can be later. One whose request came to nothing has that held against it
  once, whenever it is told. Where the same request is sent once more, what is told of the first try after that counts for the second. So
  where the word came late and the answer had nothing in it, or the provider refused, members can have the picture in more of the answers
  after it.

## 4.2.28

`out_of_memory` in the state of the plugin's process also counts a second Hermes that ended for want of memory and did not say so
itself. This concerns only the second Hermes for members' turns (`member_second_hermes`), which is off as long as you have not switched
it on. And the member-profile check knows three more toolsets. No setting of the plugin changed, what passed under 4.2.27 passes, but
for a member profile that names one of those three where Hermes' core does not have the platform, and members read the same. As after
every update: update the plugin in each profile, run `check-profile` for each member profile, fix what it finds and run it again until
the profile passes, restart the gateway, then apply.

### Fixed

- **`out_of_memory` in `broker.json` also counts a second Hermes that broke off with its memory full**, by an error or by a signal, as a
  program does that gets no memory where it needs some, and one that the system ended because the machine or the container had no
  memory left. The log of the plugin's process says which it was, with the exit, and so does the state until the next one is up. What
  counts is how much memory the process had left in the last 10 seconds (`member_end_seconds`) before it ended, which is looked at ten
  times a second, not the exit alone: one that breaks off with room left, and had it for that long, is not counted, nor is one that
  somebody else kills. On Linux; the system's own ends where it keeps a count of them (cgroup v2). The README says what the number does
  not tell apart, and that it and the log can be wrong about an end where what they go by cannot be read at a moment or the system's
  count begins again ("Memory, processes, processor").
- It is a number and a word in the log and nothing more: for `member_new_folders` one that breaks off with its memory full counts
  like one that breaks off for another reason.

### Changed

- **The member-profile check knows the toolsets `hermes-raft`, `hermes-simplex` and `hermes-sms`.** Where the running Hermes' own
  table says that the platform is not in its core, a member profile that names its toolset in `toolsets`, or in `platform_toolsets` in
  the row of another platform, is refused, like one that names `hermes-qqbot`. No entry of `member_profile_keys` allows it: take
  the name out, and with it a `_left_core_used` in the profile's `config.yaml` that names the platform. Where Hermes' core has
  the platform, the name is no finding there.

## 4.2.27

The file system is told to set no room aside in the folder of a second Hermes, so that what is weighed there is what was written,
where it can be told (XFS). This concerns only the second Hermes for members' turns (`member_second_hermes`), which is off as long as
you have not switched it on. And the member-profile check knows one more block of settings, `approvals.ask_in_local_turns` of Hermes'
main branch. It asks for nothing there. No setting of the plugin changed, and what passed under 4.2.26 passes, but for two things an entry of
`member_profile_keys` could let through: a value in that block that is neither a switch nor empty, and
something in the place of the block that is neither a block of settings nor `null`. As after every update: update the plugin in each profile, run
`check-profile` for each member profile, fix what it finds and run it again until the profile passes, restart the gateway, then apply.

### Fixed

- **A second Hermes is no longer ended for room that XFS set aside behind the end of its new files.** Some file systems set room
  aside behind the end of a file while it grows (XFS: up to twice as much as was written), and that room was weighed with the folder.
  So a second Hermes could be ended for a folder larger than `member_folder_mb` allows, or pictures be left out, well before that much
  was written. The plugin now has the file system set none aside in this folder, where it can be told (XFS). What one may hold did not
  change: room behind the end of a file still counts where there is some, as in files that were in the folder before this version and
  still grow, or on a file system that sets room aside and cannot be told. Where it cannot be told, the log of the plugin's
  process says so once for each start of a second Hermes, and `status` shows it.

### Changed

- **The member-profile check knows `approvals.ask_in_local_turns`**: two switches, for
  `execute_code` and for `browser_exec`, that say whether a turn typed into a local session of the profile (command line, terminal
  client, Desktop app, editor) asks for the whole script. A member profile passes without them and with `true` or `false` at either:
  members' turns have neither tool and read neither switch. An empty value passes too. Any other value is a finding there,
  which says to write `true` or
  `false` or to take the line out, and no entry of `member_profile_keys` lets it through. The block itself passes only as a block of
  settings or `null`, and another key in it is a finding, as in every block the check reads key by key. The check says the
  same on every supported Hermes.
- The list of settings a member profile may carry was compared with the defaults of Hermes' main branch of 2026-12-30.

## 4.2.26

An apply writes a switch also where the file holds a number, and what it wrote into a member profile for a newer Hermes stays there
when an older one runs again. No setting of the plugin changed, and what passed under 4.2.25 passes. As after every update: update the
plugin in each profile, run `check-profile` for each member profile, fix what it finds and run it again until the profile passes,
restart the gateway, then apply.

### Fixed

- **An apply writes `false` or `true` also where the file holds `0` or `1`** at a switch the plugin sets: the seven in a member profile
  (`gateway.strict`, `gateway.trust_recent_files`, `memory.memory_enabled`, `memory.user_profile_enabled`, `display.credits_notices`,
  `plugins.auto_apply` and, where Hermes has it, `session_search.allow_cross_profile`), and `multiplex_profiles` and
  `discord.history_backfill` in your default profile. `check-profile` names such a number as a finding; until now the apply left it, and
  the profile went on failing. The settings page stores a switch of the plugin over a number too. A number you put in the place of a
  switch the plugin wrote is yours: it stays when the plugin takes its entries back, and the run says so.
- When somebody changed or removed one of the plugin's routes in `config.yaml` and an apply writes it again, the profile it leads to
  counts as one that serves members until the gateway restarts, also when you choose another profile for them meanwhile.

### Changed

- **The second Hermes for members' turns** (`member_second_hermes`; README, "Members' turns in a second Hermes") has been in the
  plugin since 4.2.14 without an entry here, and this version contains the changes made to it since 4.2.25. It is off: as long as
  you have not switched it on, the plugin starts no process, opens no port and writes no profile and no file for it, and members'
  turns run as they always did. Parts of it are still missing, as that section says: leave the setting empty.
- **What an apply wrote for a newer Hermes stays when an older one runs again**: the line `session_search.allow_cross_profile: false`,
  and the toolsets in `agent.disabled_toolsets` that the older one does not know. Until now the next apply took them out, or put back
  the `true` that had stood at the line before, which the check refuses. The profile is right for the newer Hermes when that comes back,
  and turning more off is never wrong in a member profile. The skills an apply turned off (`skills.disabled`) stay off in the same
  way while Hermes cannot list the skills of the profile. `release` and `uninstall` take all of it out, as before.
- The finding for `session_search.allow_cross_profile` says what an apply does there on the running Hermes: it writes the line where Hermes
  has the setting; where Hermes does not have it, it leaves what stands there unless an earlier apply wrote it (a line you had set yourself is yours). A finding for a missing
  value below something that is no block of settings (`memory: off`) says that an apply does not replace that.
- The finding for a FIFO, a device or a folder in the place of a file of the profile's home, and the one for a folder the check cannot
  list, say only what the check does: it takes only regular files there.

## 4.2.25

The member-profile check knows two settings of Hermes' main branch. One of them it asks for: where Hermes has
`session_search.allow_cross_profile`, a member profile passes only with `false` there. And two pieces of a long answer meet as in
Hermes' answer. No setting of the plugin changed. On a Hermes without that setting (1.1.2 and older) what passed under 4.2.24 passes,
but for two things an entry of `member_profile_keys` could let through: a value other than `false` at that key, and a `session_search`
that is no block of settings (a list, a text, a number, `true` or `false`). As after every update: update the plugin in each profile,
run `check-profile` for each member profile, fix what it finds and run it again until the profile passes, restart the gateway, then
apply.

### Changed

- **A member profile keeps Hermes' session search to its own sessions.** On a Hermes that has the setting (its main branch since
  2026-12-28), `check-profile` asks for `session_search.allow_cross_profile: false`. A profile without the line fails, and so does one with
  anything else there: `true`, a text (`"false"` as well), a `${...}` reference, an empty value. No entry of `member_profile_keys` lets it
  through. An apply writes the line, also over another value there, but it leaves a `0` as it is and does not replace a
  `session_search` that is no block of settings. `check-profile` goes on naming these two until you have set the line by hand (a
  `session_search` that is a list comes out first): `hermes -p <profile> config set session_search.allow_cross_profile false`.
  After an update to such a Hermes members get no answer until the line is there. You may write it before that update: a Hermes without
  the setting does not read it (`config set` says so and saves it), and the check passes with the line and without it. There an apply
  writes nothing at that key: what stands there stays as it is, and where `check-profile` names it, set the line by hand.
  Hermes reads the setting for both profiles of a search, so your own profile's session search no longer reads the sessions of the
  member profile. Members' turns have no session search on any Hermes.
- `agent.codex_websocket` passes with any value, as `agent.codex_request_compression` beside it: how the requests of a model of a
  ChatGPT login are carried. A `${...}` reference is a finding there, as everywhere.
- **A word that was cut in two is one word again.** Where the model wrote no white space between two pieces of a long answer, they meet
  as in Hermes' answer: with a new line between them, as before on every release up to 1.1.2, or with nothing, as Hermes' main branch
  joins most of them. This is about the answers that go out only as the model wrote them (beside an opened machine, a home channel or
  another platform).
- **Such an answer also goes out where a piece begins with the text the one in front of it ends with**, and Hermes' answer has that text
  once: after a stream that broke, and with Hermes' main branch also where the model used a tool in between. Until now the member got
  the note to try again.
- The list of settings a member profile may carry was compared with the defaults of Hermes' main branch of 2026-12-29.

## 4.2.24

The member-profile check says more exactly what the entry of a provider is, the one place where a `${...}` reference may stand: an item
of a list, a named block and a setting beside the entries count as one only where they are one. No setting of the plugin changed, and
what passed under 4.2.23 passes but for the four forms below; no entry of `member_profile_keys` lets one of them through. As after every
update: update the plugin in each profile, run `check-profile` for each member profile, fix what it finds and run it again until the
profile passes, restart the gateway, then apply.

### Changed

- **A header in `extra_headers` is an entry of a mapping of names to values.** A `${...}` reference in an item of a list there
  (`extra_headers: ["${TOKEN}"]`) is a finding now, in the entry of every provider; 4.2.23 took the item for a header called `0`. Write
  the header with its name (`extra_headers: {Authorization: "Bearer ${TOKEN}"}`). A header in the mapping passes as before whatever it
  is called, a number included, and so does `extra_headers` as one text.
- **An item of a list is the entry of a provider only in a list of entries**: `custom_providers`, `fallback_providers`, `fallback_model`
  and the `fallback_chain` of a task. A reference in a list at `auxiliary`, `providers`, `model.aliases`, `model_aliases`, `image_gen` or
  `video_gen` (`auxiliary: [{api_key: "${KEY}"}]`) is a finding now; 4.2.23 took the item for an entry called `0`. Write the entry with
  its name (`auxiliary: {vision: {api_key: "${KEY}"}}`).
- **A named block in one of these four lists is no entry.** A reference in one (`custom_providers: {corp: {api_key: "${KEY}"}}`) is a
  finding now, whatever the block is called. Write it as an item of the list (`custom_providers: [{name: corp, api_key: "${KEY}"}]`), or
  under `providers`. The items pass as before, and so does the one entry `custom_providers`, `fallback_providers` or `fallback_model` is
  as a mapping.
- **A setting that stands beside the entries in its section is none**: `free_only`, `openrouter_model`, `stream_only_base_urls` and
  `transient_retries` in `auxiliary`; `backend`, `cloud_provider`, `model`, `provider` and `use_gateway` in `image_gen` and `video_gen`;
  `max_parallel_requests` in `image_gen`. A reference in a mapping at one of them (`image_gen: {model: {api_key: "${KEY}"}}`) is a finding
  whether or not the running Hermes can say its defaults, also where `member_profile_keys` names the section, and so is one in a
  `fallback_chain` in such a mapping. With the defaults at hand 4.2.23 named those in `auxiliary`, but for the `fallback_chain`. The
  entries (`auxiliary.<task>`, `image_gen.<provider>`, `video_gen.<provider>`) pass as before.
- The finding for a reference also says where in `extra_headers` one may stand: as one text, or in a header of a mapping.

## 4.2.23

The member-profile check knows the speech setting `tts.gemini.style`, a mapping with a key in it no longer counts as an empty value,
and a `${...}` reference passes only in the entry of a provider. No setting of the plugin changed, and what passed under 4.2.22 passes
but for such a mapping and such a reference. As after every update: update the plugin in each profile, run `check-profile` for each
member profile, fix what it finds and run it again until the profile passes, restart the gateway, then apply.

### Security

- **A mapping with a key in it is no empty value, also where the key holds nothing** (`{"a text": ""}`, at any depth). Until now each
  value in it was looked at by itself, and an empty one passes at two kinds of settings; the mapping is a finding there now:
  - at a setting left to you whose default is no block of settings (`agent.environment_hint`, `tts.gemini.persona_prompt_file`,
    `stt.<provider>.base_url`, `mcp_servers`, `quick_commands`, ...). Its entry in `member_profile_keys` lets the mapping through;
  - at a setting that takes only certain values: `context.engine`, `memory.provider`, `plugins.enabled`, `plugins.isolation`,
    `security.redact_phone_numbers`, `stt.provider`, `tts.provider`, `tts.streaming.provider`, `terminal.backend`,
    `terminal.env_type` and `display.skin`. No entry lets it through.

  Where the default is a block of settings (`cron`, `curator`, ...) its keys are looked at one by one, as before; a block in it that
  the running Hermes has no default for is a finding also where all its keys hold nothing.
- **A `${...}` reference passes only as the `api_key`, the `base_url` or a header in `extra_headers` of a provider's entry**: `model`
  and its aliases, `providers.<name>`, `custom_providers`, `fallback_providers`, `fallback_model`, `delegation`, `auxiliary.<task>`
  and its `fallback_chain`, `image_gen.<name>`, `video_gen.<name>`, the blocks of Hermes' own speech providers under `stt` and `tts`,
  and the four live engines under `voice`. A key of that name in a mapping at any other setting is none of them. `check-profile`
  refuses a profile with a reference anywhere else, also in a mapping or a list and as a part of a text, and names the key; no entry of
  `member_profile_keys` lets it through.

### Changed

- **`tts.gemini.style` is left to you in a member profile, as `tts.gemini.persona_prompt_file` beside it is.** An empty value (`""`,
  `null`, `[]`, `{}`) passes now; 4.2.22 named it as a finding. Anything else there stays a finding, which now has a reason of its
  own, and the entry `tts.gemini.style` in `member_profile_keys` lets it through, as before, but for a `${...}` reference.
- The list of settings a member profile may carry was compared with the defaults of Hermes 1.1.2 and of its main branch of
  2026-12-28. Nothing else in them needed a new entry.

## 4.2.22

Where the pieces of a long answer meet, a member reads the new lines, spaces and indentation the model wrote there. No setting
changed, and every answer that passed under 4.2.21 passes. As after every update: update the plugin in each profile, run
`check-profile` for each member profile, fix what it finds and run it again until the profile passes, restart the gateway, then
apply.

### Fixed

- **A long answer that came in pieces keeps its lines and its indentation where two pieces meet.** With 4.2.21 a line of code or of a
  list could land behind the line before it or lose its indentation there, an empty line could be lost, and a space could become a
  new line. That was so only where an answer goes out only if every request of its turn was in the plugin's hands (README, "Safety in
  short"). Where the model wrote no white space between two pieces, one new line stands between them, as before. With a provider
  that does not stream, with `model.streaming: false` and with the Responses API (`codex_responses`) the pieces meet as with 4.2.21.
- Three kinds of such an answer now go out where the member got the note to try again: one in which a thought written into the text
  (`<think>`) begins in one piece and ends in the next one, one with a request that brought nothing and was sent again behind two or
  more pieces, or behind one in a turn where the model also wrote a text beside a tool call, and one with a piece of nothing but
  white space. The first and the last need a provider that streams.

### Changed

- In the profiles whose answers the plugin holds until they are whole (a member profile's) it also registers the hook
  `on_stream_end`. It only listens: it notes, for a member's turn in which there is something to keep back, what the model wrote for
  a request. In your own profiles nothing is registered for it. In a member's turn a few progress lines ("Requesting continuation
  ...") are no longer printed on the gateway's console, and the last request of a mixture of agents is streamed to the gateway; what
  is sent to Discord is the same.

## 4.2.21

A turn that is interrupted ends with one fixed text and no note to try again, a long answer is no longer held back for a tool call
between its pieces, and the texts say in full when the note comes. No setting changed, and what passed under 4.2.20 passes. As after
every update: update the plugin in each profile, run `check-profile` for each member profile, fix what it finds and run it again until
the profile passes, restart the gateway, then apply.

### Fixed

- **A turn that is interrupted while the model is asked ends with one fixed text, and nothing is sent for it.** Where a restart of
  the gateway came into a member's turn, the member was told "This answer could not be completed", although the turn can go on after
  the restart.
- **A long answer goes out also where the model used a tool between two pieces of it** and wrote something beside the call. The
  pieces are compared with the answer as one text.
- Comparing an answer with what came back in its turn is faster: for 300 texts with thoughts in them it took 2 seconds or more, and
  takes less than 50 milliseconds.

### Changed

- `check-profile` says for a member profile whether an answer goes out only if every request of its turn was in the plugin's hands,
  and why: an opened machine, a home channel (by the name of its platform), or a platform beside Discord. It goes by the files, not
  by the running gateway, and shows no id.
- An answer that goes out under that rule is the text as it came back, white space included. The pieces of a long one are joined
  without the white space at the ends of those that were cut off: a new line stands between two of them, or the white space the last
  one begins with (4.2.22 keeps all of it).
- What 4.2.20 said of that rule was not all: it also applies while a platform beside Discord is connected, and the note also comes
  instead of Hermes' message that it stopped after many equal tool calls. README, "Safety in short", and the entry below say so now.
- README, "Compatibility", names a line about `provides_middleware` in the log that can be ignored: the plugin works with it as
  without it.

## 4.2.20

A member's turn is not told the gateway's home channels, and beside a home channel, an opened machine or another platform an answer
goes out only if every request of its turn was in the plugin's hands. No setting changed, and what passed under 4.2.19 passes. As
after every update: update the plugin in each profile, run `check-profile` for each member profile, fix what it finds and run it again until the profile passes, restart the gateway, then
apply.

### Security

- **A member's turn is not told the gateway's home channels.** Where the member writes (server, channel, topic, name) stays. README,
  "Safety in short". Your own turns are what they were.
- **An answer goes out only if every request of its turn was in the plugin's hands.** Otherwise the member gets a note to try again,
  and the log says why. This holds while a machine is opened to the agent, the gateway has a home channel, or a platform beside
  Discord is connected.
- What names a machine opened to the agent goes wherever it stands in the prompt.

### Changed

- With a home channel set or a platform beside Discord connected, a member gets the note to try again where 4.2.19 gave it only
  beside an opened machine: instead of the summary of a turn that used up its rounds (`agent.max_turns`), an answer cut off several
  times over, and Hermes' messages about a failed provider, an empty answer or many equal tool calls. A member profile whose model is
  a mixture of agents gives no answers then.
- A text that is cleaned before it is sent (an unclosed thought, a tool call written as text) no longer holds the answer back.
- Short or ordinary names of a machine (`home`, `dev`) no longer take other paragraphs along: a name counts as a word of its own, and
  two spellings of one name count once.
- While no machine is opened, a paragraph of the profile's own `SOUL.md` stays, whatever its heading is.
- `check-profile` prints notes about `display.show_reasoning`, a mixture of agents, and prompt texts set in the gateway's
  environment. None of them is a finding.
- The plugin registers the hook `pre_api_request`, in every profile but the default one.

## 4.2.19

A member's turn is no longer told about the machines you opened to the agent. No setting changed, and what passed under 4.2.18
passes. As after every update: update the plugin in each profile, run `check-profile` for each member profile, fix what it finds and
run it again until the profile passes, restart the gateway, then apply.

### Security

- **The SSH machines you opened to the agent stay out of members' turns**, and so does what you noted about them. A member's turn has no
  tool to reach one; the loaded plugin now also takes the section that lists them out of every request such a turn sends to the model,
  and withholds an answer that comes from a request it did not have. Under any other heading, what names one of the machines goes.
  README, "Safety in short". Your own turns are what they were.

### Changed

- While a machine is opened to the agent, a member gets a note to try again instead of the summary of a turn that used up its
  rounds (`agent.max_turns`), an answer cut off several times over, and Hermes' message about a failed provider; a member profile
  whose model is a mixture of agents gives no answers then.
- `check-profile` names it when machines are opened to the agent. That is no finding: the profile passes as before.
- The plugin registers the middleware `llm_request` and the hook `post_api_request`, in every profile but the default one.

## 4.2.18

What Hermes main added since 1.1.1 is taken in. No setting of the plugin changed, and what passed under 4.2.17 passes. As after
every update: update the plugin in each profile, run `check-profile` for each member profile, fix what it finds and run it
again until the profile passes, restart the gateway, then apply.

### Changed

- **`dashboard.replay_coalesce_deltas` was read and stays allowed in a member profile**, with the block it is in. Hermes main
  (03c5a0cdb689) has the new setting. It says how Hermes keeps a text its dashboard, Desktop app or terminal client missed while
  the connection was away: its pieces as one entry, which is the default and what every value but `false` means, or each piece
  on its own. The memory for it has the same limits either way. The gateway takes the setting once, as it starts, from the
  profile it was started with; that of a member profile counts only for a gateway or dashboard you start in that profile. A
  contract test pins that a turn of Hermes' agent in a member profile asks for no setting of the `dashboard` block and changes
  nothing about what the gateway took.

## 4.2.17

What is not known of the gateway that starts next no longer counts as a sign that nobody would get in. No setting changed, and a member
profile that passed `check-profile` under 4.2.16 passes; a member role is taken out in fewer cases than before ("Changed", below). As
after every update: update the plugin in each profile, run `check-profile` for each member profile, fix what it finds and run it again
until the profile passes, restart the gateway, then apply.

### Security

- **The last role stays where it is not known what the next gateway is started with.** With the gateway stopped, only the record of
  the last one (`running-gateway.json`) says what its service or container gives it. 4.2.16 asked Hermes with that, and took what the
  record did not say for "not set": where there was none, or an older one, where the gateway could not read its own environment, and
  for a variable `config.yaml` named only since. Now the last member role stays then, and the run says why and what to do. A role goes
  as before where another one stays on the list, which keeps everybody else out.
- **What the last gateway was started with counts also beside a gateway without a bot.** Where Hermes' dashboard ran one for its
  sessions, 4.2.16 asked with the environment of that one alone.
- **A `${NAME}` in `.env` counts as one in `config.yaml` does,** also where it is named by way of another variable, and also where the
  file sets that name itself below, or by the same line (`NAME=${NAME:-no}`): there Hermes takes what the environment gives. `.env` is
  read for this by the parser of Hermes' own loader, as it stands and as a gateway that starts leaves it, so a byte order mark or
  another encoding hides no line. Where the two differ in what lets people in, or where that parser gives no answer, no role goes.
- **`.op.env` is read by both of Hermes' readers,** which differ on Hermes 0.23.2, and what the administrator's `config.yaml` sets at its
  top level counts like what the profile's own does.
- **Hermes' answer no longer hangs on how old `config.yaml` is while it is asked.** Hermes read its lists again in the middle of the
  question where the file grew two seconds old just then, and a name on the users' list that Discord does not know counted once more:
  the answer was that nobody gets in, and the last role could go. This is so since 4.2.15.
- **What only the shell of the command line sets no longer counts for the gateway its service starts,** as a user it lets in.
- **The administrator's folder is the one the gateway goes by.** Where only its service names it, where it is another one here, or
  where this user may not look at it, 4.2.16 went on as if there were none. A role that only such a folder of the command line sets
  is no other role that stays.
- **What a secret source or `.op.env` gives is not taken for granted.** Where a source gives the gateway or this process alone
  something that lets people in, and where `.op.env` sets a variable that `config.yaml` or `.env` names there, no role goes.
- **On Hermes 0.23.2, a line of `.env` that one of its two readers finds and the other does not** is named, and no role goes.
- **Files that are no files hold nothing up:** the record, Hermes' `gateway_state.json` and its pairing approvals are read without
  waiting for what a pipe in their place would bring.

### Changed

- No message says any more that `running-gateway.json` can be deleted: what the gateway was started with stands nowhere else. A
  refused run names what leads out of it: to start the gateway, to run the command where the gateway runs, to set a variable here as
  there, or to look at each place that lets people in and take the role out by hand.
- With the gateway stopped and no record of 4.2.17, the last member role stays also where `discord.allow_from` names a user: what the
  next gateway is started with can take a user off the list.
- Beside a gateway of the dashboard, a stopped bot no longer has to be started first where nothing lets everyone in.
- A gateway that was stopped counts as stopped also after the machine was started anew.
- Where this process sets a variable otherwise than the gateway, and `.env` names it where it lets people in, no role goes, also
  where another one stays: what `.env` says could not be read as the gateway reads it. Set the variable here as there. A command that
  runs in another profile than the default one takes no role out as soon as that variable is set for it or for the gateway, be it by
  the `.env` of that profile: what Hermes gives such a line there is not known. Run it in the default profile.
- Where a line of `.env` that lets people in takes a variable `config.yaml` sets at its top level, no role goes: Hermes has that value
  only once it has read the line, and takes it when it reads `.env` again. Write the value itself into that line. The same holds where
  such a line of the administrator's `.env`, or of the one in Hermes' own folder, takes a variable that is set only after it.

### Corrected

- 4.2.16 said more than it did. "The next gateway is asked with what the last one was started with" held only with a record of 4.2.16,
  without a gateway of the dashboard, and for variables `config.yaml` named by then; "where the administrator's `config.yaml` cannot be
  read, the last role stays" only where the folder itself was known here and could be looked at.

### Not covered

- A file changed in the moment between Hermes' answer and the write, or after it; two gateways with a bot that run on one folder at
  once; one that is started in two ways in turn (by its service and from a shell): the record is the last one's.
- What was changed in the environment of a service or container, in an administrator's folder the command line does not see, or in a
  secret source, since its gateway started.
- A command that runs another installation of Hermes than the gateway, where a `.env` stands beside one of them.
- A file that decides who gets in, which the user of the command may read and the gateway's may not.
- Lines of `.env` that are no proper ones and that Hermes and the plugin take differently: on Hermes 0.23.2, a variable that is set to
  nothing and stands there again without `=`, or that is set to nothing within a value of several lines; on every version, a byte order
  mark behind a space at the start of a file written since the gateway started.

## 4.2.16

That a file of the gateway is missing no longer counts as a sign that none runs. No setting changed, and what passed under 4.2.15
passes. As after every update: update the plugin in each profile, run `check-profile` for each member profile, fix what it finds and
run it again until the profile passes, restart the gateway, then apply.

### Security

- **The last role stays where the files of a running gateway are missing.** Outside the gateway's container, the command line knows
  of it only by its files. Where its `gateway.lock` and its record (`running-gateway.json`) were both missing, or another file stood
  in place of the lock, 4.2.15 took it for stopped, said so in `status`, and asked Hermes only for the gateway that starts next: a
  role could go that alone kept the running one from letting everyone in. It takes a folder two containers share and files removed or
  put back by hand while the gateway runs. Now none counts as running only where something says so: the record the last one left,
  Hermes' `gateway_state.json` with "stopped" in it, or that file unchanged for two minutes, which a running gateway writes about
  every minute. Else the role stays, and `status` and the run say `NOT KNOWN` and why.
- **A gateway without a bot does not hide the bot's.** Where nobody held the lock that is there, Hermes' dashboard in another container
  starts a gateway for its own sessions, and Hermes names that one. The plugin then asked for that one alone. Now it is not known
  which run while another has left its record and nothing says that it has ended.
- **The next gateway is asked with what the last one was started with.** A service or a container can set `DISCORD_ALLOW_ALL_USERS` or
  `GATEWAY_ALLOW_ALL_USERS`, and the command line does not have it. With the gateway stopped, a pause there took the last role out, and
  the next start let everyone in. The gateway now records what lets people in of the environment it was started with, and Hermes is
  asked with that as well.
- **A file that cannot be read is no empty one.** Where the administrator's `config.yaml` or `.env`, or Hermes' own `.env`, cannot
  be read on the command line, the last role stays, too: the gateway may read it, as another user. Hermes' pairing approvals
  count as somebody approved then, also on Python 3.14, where they were passed over.

### Changed

- After a gateway was ended from outside (`docker stop`) and left no record, because an older version of the plugin ran in it or its
  bot had not connected, a run that takes the last role out is refused for two minutes; the message says to do it again then, and to
  stop a service that keeps starting it first. With a record, or after `hermes gateway stop`, it goes on at once as before.
- Where the command line cannot read the environment of the running gateway (it runs as another user), an apply says that it names
  nothing of what is set only there. Before, it was silent about it.
- On a Hermes that takes changed routes over without a restart (none released does), a server is let in only by a gateway that is
  known to run and to serve its member profile.

### Fixed

- `status` no longer gives the reason of an earlier check as the last one's, where the last could not be recorded: it says "NOT
  KNOWN", and names the earlier reason as that.
- The report of an apply or a pause names the working directory it made for a member profile also where the profile's file needed no
  change.
- `status` says "no running gateway is known" of a second Hermes where it said that the gateway is not running.

### Not covered

- A file changed in the moment between Hermes' answer and the write, or after it; two gateways with a bot that run on one folder at
  once, or one that left no record beside one without a bot.
- A gateway without a record whose lock was taken away or replaced by hand while its housekeeping hangs, or takes longer than two
  minutes.
- What only the environment of a service or container sets, for a gateway that has stopped and left no record, or one of 4.2.15.
- Where the gateway may neither write its record of the checks nor change the mark of the last one, `status` says so only two minutes
  after that one.

## 4.2.15

Whether taking a member role out would let everyone in is asked of Hermes, no longer worked out by the plugin. No setting changed,
and what passed under 4.2.14 passes. As after every update: update the plugin in each profile, run `check-profile` for each member
profile, fix what it finds and run it again until the profile passes, restart the gateway, then apply.

### Security

- **Taking members out does not let everyone in.** With `allow_all_users` or allowed channels set, Hermes lets everyone in once no
  user and no role is on its list, so the plugin leaves the last role there and says so. It told by rules of its own whether
  anyone else was on the list, and in some configurations Hermes counted nobody where the plugin still counted someone. Since
  4.2.14 the gateway takes the members of a damaged member profile out by itself, so this could happen without anyone applying
  anything. Affected is a bot with one of the two settings and no user id on the list Hermes goes by: `DISCORD_ALLOWED_USERS`
  where the environment or `.env` sets it, else `discord.allow_from`, the administrator's before yours. Look whether
  `discord.allowed_roles` still names a role, and name a user by id. Now the plugin has Hermes load the configuration as it would
  be, in a process of its own, and asks Hermes' Discord adapter whether someone without a role gets in: for the gateway that runs,
  by the environment that one has, and for the one that starts next. Where the two differ, the role goes only if nobody gets in anew
  by either; where Hermes gives no answer, or it is not known whether a gateway runs or what it has, it stays. The apply, the message
  to the operators and `status` say why. The withdrawal, an apply, a pause, the removals of a refused run and `uninstall` all ask this
  way; `uninstall --yes` goes ahead all the same and names what follows.
  The contract suite takes the members out in a running gateway in the configurations found, on every Hermes version it tests.
- **Members are called taken out only when they are.** Where everyone gets in anyway, or an allowed channel lets them in, the
  gateway says that instead.

### Fixed

- **`status` no longer says "on" while the gateway cannot record its checks.** On a full disk, or with a folder the gateway may not
  write to, `managed.json` kept what the last good check had left there. `status` says "NOT KNOWN" then, and likewise when no
  check has run for two minutes.
- The texts to 4.2.14 named one of its faults too narrowly: an apply from `/policy` took the members out also in a gateway that had
  not been restarted since they were let in. The entry below and the README say so now.

### Changed

- An apply, a pause or a removal that takes a role out takes a few seconds longer: it asks Hermes without holding the plugin's
  configuration lock, then starts again under it. Other writers do not wait for Hermes, also where it hangs.
- The gateway writes down which of its variables let people in (`running-gateway.json` in the plugin's data folder, readable by you
  alone), because nothing outside it can read them. On the command line and the settings page a run that takes a role out goes by
  that. While an older version of the plugin runs in the gateway (and in `/policy` with it), such a run is refused there if `.env`
  or `config.yaml`, yours or the administrator's, was written or replaced since the gateway started: restart the gateway first.
- That Hermes names no running gateway no longer counts as proof that none runs. While a process holds `gateway.lock`, or a gateway
  has left its record and it is not known that it has ended, a run that takes a role out is refused, `release` waits, and `status` says
  `gateway: NOT KNOWN` with the reason. Run the command line where the gateway runs (in its container), or use `/policy`. Once the
  gateway has stopped, the command line goes on as before.
- User names alone in `discord.allow_from` do not count as a list, because Hermes drops a name Discord does not know. Where
  `allow_all_users` or allowed channels are set beside them, the last role stays.

### Not covered

- A file changed in the moment between Hermes' answer and the write, or after it: a user taken off the list later, or a gateway
  started with another environment than the one that ran.
- Two gateways that run on one folder at once.

## 4.2.14

What the plugin reads from the environment while the gateway runs is right again in a gateway that serves several profiles, which
is every gateway with a member profile. No setting changed, and what passed under 4.2.13 passes. As after every update: update the
plugin in each profile, run `check-profile` for each member profile, fix what it finds and run it again until the profile passes,
restart the gateway, then apply.

### Security

- **Members are taken out when their member profile loses its `config.yaml` or the plugin.** The check that does it
  (`withdraw_on_lost_second_line`, on by default) failed each time in a gateway that serves several profiles: it asked Hermes for
  the environment's allowlists outside of any profile, which Hermes refuses there. The members of such a server kept their access,
  in a profile without the plugin's checks or with Hermes' default tools. Affected is a bot whose member profile lost one of the
  two while the gateway ran; the gateway's log then names `UnscopedSecretError` every 30 seconds. The plugin now asks for the
  environment of a profile by its name, wherever it decides who is let in. The contract suite runs this in a gateway process that
  Hermes itself set up for several profiles, on every Hermes version it tests.
- **An apply from `/policy` no longer takes the last role out where that lets everybody in.** Where `allow_all_users` or allowed
  channels are set and no user allowlist is, Hermes lets everyone in once the last role is off its list. The plugin refuses to write
  that; in the running gateway it did not notice, because Hermes keeps a copy of the list in its own environment (below). If you
  have such a setting and applied, paused or removed a server from Discord, look whether `discord.allowed_roles` still names a role,
  and set `discord.allow_from`. The same guard now also sees such a setting, or a role, that comes from a `${VAR}` in `config.yaml`
  or from the administrator's managed configuration.
- **A check that fails is no longer silent.** `status` says "NOT WORKING" and why, until a check gets through, and it names each
  server whose members could not be taken out, with the reason. The operators get a direct message when it begins. Before, only the
  gateway's log said so, and `status` said "on".

### Fixed

- **An apply from `/policy` keeps the members it had let in.** Hermes writes `discord.allowed_roles` from `config.yaml` into its own
  environment as `DISCORD_ALLOWED_ROLES`, when it starts and each time the file changes. The plugin, asked in the running gateway, took that for a variable the operator had set,
  said that it "wins over config.yaml", and took the members of every server out; an apply on the command line let them in again.
  What Hermes wrote there from `config.yaml` no longer counts as set in the environment. A variable you set in `.env`, or in the
  environment of the service or container, counts as before.

## 4.2.13

Two settings Hermes main added since 4.2.12 are taken in, and three kinds of value are refused that passed before. No setting of
the plugin changed. As after every update: update the plugin in each profile, run `check-profile` for each member profile, fix
what it finds and run it again until the profile passes, restart the gateway, then apply.

### Security

- **`browser.user_data_dir` is refused in a folder Hermes hands files out of.** The folder it names holds the logins of the
  browser on the profile's Bot Desktop, which a person opens and signs in with where the profile has no browser tool. Hermes
  attaches a file from its media caches to an answer that names it, whatever `gateway.strict` says, and reads a member's
  `@file:` line from the member profile's own folders; only the loaded plugin holds such an answer or line back. A folder there
  (`cache/documents/browser`, say) passed the check. It is a finding now in `cache/`, `downloads/`, `kanban/`, `images/`,
  `attachments/`, `composer-pastes/`, `ctx_discord_policy/` and the older `image_cache/`, `document_cache/` and the like of the
  profile's home, of the Hermes root and of every other profile, also where one of them is a link to another disk or into the
  browser's folder. `cache/`, `downloads/` and `kanban/` count whole, though Hermes hands out only some of what is in them.
  Name a folder elsewhere, or remove the key: Hermes' own choice, `bot-desktop/browser-profile`, is not handed out. Not seen
  is a kanban folder moved with `HERMES_KANBAN_HOME` or `HERMES_KANBAN_ATTACHMENTS_ROOT` in the gateway's environment: where
  you set one of them, see for yourself that the browser's folder is not in it.
- **`delegation.max_spawn_depth` over 1 is refused.** A member's turn has no `delegate_task`, but `/review` starts a subagent
  without it, where your `user_allowed_commands` lets members run that command. Over 1, Hermes gives that subagent the tool,
  whatever toolsets the profile turns off, and it starts more at your cost. At 1, Hermes' default, it starts none.
- **An infinite number (`.inf`) in `delegation` is refused.** With `delegation.max_concurrent_children: .inf` Hermes failed in
  each round of tool calls of a member's turn and asked the model again and again before it gave up.

### Changed

- **`delegation.max_tasks_per_call` and `delegation.max_cost_usd_per_call` were read and stay allowed in a member profile**, with
  the block they are in. Hermes main (ce69b19d5a11) has the two new settings: how many tasks one `delegate_task` call may list,
  and how much its subagents may spend before Hermes starts no more of them; `0`, the default, is no longer list than
  `delegation.max_concurrent_children`, and no ceiling. No value of them costs you anything in a member's conversation: a turn
  has no `delegate_task`, Hermes refuses a call the model makes all the same, and the subagent of a `/review` starts no other.
  Contract tests pin that, and which settings of the block a turn asks for. Without `agent.disabled_toolsets` and
  `platform_toolsets.discord`, which every member profile must hold, Hermes gives the turn the tool, and the check refuses the
  profile.

## 4.2.12

What Hermes main added since 1.1.0 is taken in. No setting of the plugin changed, and what passed under 4.2.11 passes. As after
every update: update the plugin in each profile, run `check-profile` for each member profile, fix what it finds and run it
again until the profile passes, restart the gateway, then apply.

### Changed

- **`browser.real_profile_browser` is allowed in a member profile.** Hermes main (ccf7a54a5d31) has the new setting. It names
  the browser on the host (Chrome, Chromium, Brave, Brave Origin or Edge) whose profile Hermes' browser tools work on a copy
  of, with its logins, while `browser.use_real_profile` is on; `browser.real_profile_pin` names the profile in it. On its own
  it turns nothing on, and like the other two it is read by the browser tools, the command line, the Desktop app and the
  dashboard only. A member's turn has none of these tools: `agent.disabled_toolsets` and `platform_toolsets.discord`, which
  every member profile must hold, keep them out. A contract test pins that for a member profile that names such a browser:
  its members' turn gets no browser tool and reads none of the three settings. Without the two lists Hermes gives the turn
  its browser tools, and the check refuses the profile. Until now the setting was a finding, even with Hermes' own empty
  default.

## 4.2.11

The first layer of #738's rebuild: the check of a member profile no longer runs in the gateway. As after every update: update
the plugin in each profile, run `check-profile` for each member profile, fix what it finds and run it again until the profile
passes, restart the gateway, then apply. The rules a profile has to pass are the same.

### Security

- **The check runs in a process of its own, with a limit of time and one of memory.** Whoever can write into a member
  profile's home could make the check, and with it the gateway, read for minutes or hold a gigabyte. Each release since
  4.2.4 named more of the files that do; what none of them named was the gateway's to pay. Now the checker's process pays, and
  at a limit it is ended and the profile has not passed. The limits are settings, `member_check_seconds` and
  `member_check_megabytes`, with measured defaults (README, "Limits of the check"). The bounds of 4.2.4 to 4.2.10 stay.
- **A turn never runs unchecked, also where the check takes longer than Hermes waits for a hook.** Hermes runs a turn whose
  `pre_llm_call` exceeds `plugins.hook_callback_timeout` (30 seconds), and skips that hook for a minute after. The check ran
  in it. The plugin waits half of that time at most now, then ends the turn. A turn whose hook did not come to its end in time
  all the same gets no tool, and its answer is not sent; one Hermes did not ask the hook about counts by its message, which was
  checked before.
- **A check that ran out of memory does not pass.** Hermes' readers take an error of one file for "nothing there": a skill
  they could not read for want of memory would have been missing from what the profile must turn off.
- A change of what the check reads outside the profile (the administrator's managed folder, a skill's text, a skill deeper than
  one folder) is seen by the next message. It counted as checked for up to ten seconds.

### Changed

- **One function answers for the choice of a profile, `/policy`'s preview, a dry run, an apply, `check-profile` and a member's
  message** (`dsp/managed/examine.py`). An apply has the checker write a member profile's `config.yaml`, and only while the
  file, and what the plugin would write, are what the run recorded before; it used to write over a change made in between.
- **One check at a time for a profile.** Everyone who asks meanwhile gets its answer. Two messages at once ran two.
- An unchanged profile is not checked again. It was every ten seconds. The answer is reused while everything the check looked
  at is as it was; the checker notes what that is (`dsp/managed/seen.py`), in place of a list kept by hand.
- A message that waits for a check holds no thread of the gateway.
- Until the gateway restarts after an update, members are checked by the version that runs, not by the one on disk.
- `/policy` and the settings page name a profile Hermes does not know, or the default profile, without starting a check.

### Added

- Settings `member_check_seconds` (120) and `member_check_megabytes` (512), on the settings page too.

## 4.2.10

What the review of 4.2.9 left open (#738). None of it needs a member of a server: each point takes a damaged file, a full
disk or someone who edits the files on the host. As after every update: update the plugin in each profile, run
`check-profile` for each member profile, fix what it finds and run it again until the profile passes, restart the gateway,
then apply.

### Security

- **A profile nobody can say is for members holds its answers until they are filtered.** Hermes asks for that once, when it
  loads a profile's plugins, and the plugin took "the policy cannot be read" for "no", and a `config.yaml` that is there and
  cannot be read for one without its Discord row. A member profile whose Discord row was edited by hand, loaded while the
  policy was damaged, was not held. The hold is also what makes Hermes withhold an answer whose filter fails or takes longer
  than `plugins.hook_callback_timeout`; without it the text goes out as the model wrote it. A contract test runs a filter
  past that limit. The price: an operators' profile loaded in such a moment answers in one piece, on every platform, until
  the gateway restarts.

### Fixed

- **A full disk no longer ends an apply with a bare error of the system.** The plugin's record of what it wrote
  (`managed.json`) could not be saved, and nothing said which profiles were written before. The error names them now, on the
  command line and in `/policy`, with what is left to do. `release` names those it gave back, and those it could not.
- A refused run that took members out of Hermes' allowlist and then could not save that record said that the removals could
  not be written. It says that they are written, and that the record is not saved.
- A damaged policy is one traceback in the log for each tool call, not two.
- What Hermes main added since (a223631c1d15) is taken in: `plugins.system_prompt_sections_max_chars` is allowed in a member
  profile, and `cron.proactive` falls under `cron`, which stays with the operator. Hermes asks for each skill whether it was
  revoked, so the look lists the two files it reads for that (`cache/revoked-skills.json` and the skills hub's
  `.hub/lock.json`) before Hermes is asked. A member profile fails for one that is no regular file, or that comes to more
  than 32 MiB with the other files Hermes reads whole; 4.2.9 passed most of these.
- README: what the look allows of spaces in a `.env` is a sum over the file. One row of more than 2 048 is named, and so are
  five of 1 000.

## 4.2.9

What was left of #738, the list of points the checks of 4.2.5 to 4.2.8 did not settle. A member of a server reaches none of
them: each takes someone who can write the member profile's files on the host. Run against Hermes 0.23.2, 1.0.6 to 1.0.8
and main (0f69cbb382cc).

### Security

- **What the plugin has Hermes read of a profile's configuration is looked at first.** Hermes opens its files without
  looking at what they are, and one that is no regular file keeps the reader waiting. The look of the member-profile check
  lists `.managed` now (Hermes reads it when it first loads a home's configuration, and whenever it writes it: an apply
  waited there with the plugin's configuration lock held), and the plugin refuses such a file, and one far too large,
  wherever it has Hermes read or write a profile's configuration without that look: an operators' profile, the profiles
  `release` gives back, the timer that takes members out, and the `.managed` of the bot's own home, by which Hermes says
  whether a package manager owns it. A contract test records every file Hermes opens for the check,
  an apply and a release, those it only asks about too, also with a `config.yaml` that does not parse.
- **State Hermes keeps for itself is looked at by its kind.** An entry directly in a member profile's home, or in its
  `cache/`, `bot-desktop/`, `runtime/` and `state/`, that is a FIFO, a device or a link into `/proc`, `/sys` or `/dev` is a
  finding, whatever its name (a link to `/dev/null` is none), and so is a JSON file there of more than 32 MiB. The plugin
  opens none of them. What Hermes reads elsewhere is not looked at (README, "What does not work").
- **A folder of a member profile's home the check cannot list is a finding** where Hermes opens files in it by names it
  knows: what is there cannot be looked at, and a process may open a file by its name in a folder it cannot list. 4.2.5 had
  that for the saved Weixin logins; it holds for the home itself, the four folders above, the folders of Hermes' YAML files,
  `plugins/`, `backups/config/`, `skills/` and what is below it now. A folder of skill bundles that cannot be listed (`HERMES_BUNDLES_DIR`) no longer
  counts as one without bundles.
- **What was found to cost the readers of a YAML document more than its length is a finding.** Hermes' loader, its reading
  of `${...}` references, its reader and writer that keep comments, and the check itself took time that grew with the
  square of some documents. Named are a number of more than 64 characters (YAML 1.1 also reads `1:20:30` as one), more than
  1 000 keys that are numbers, a list as a key, more than 64 values with a tag (`!!str`) or numbers `.nan`, more than 64
  merge keys or blocks merged by them, a block with the tag of one value, more than 64 `${` in a document, folded texts (`>`) of
  more than 1 000 lines, more than 5 000 comment lines in a row, and more than 4 MiB of text once the aliases are written
  out. Text in quotes is no number.
- **So is what a YAML document costs outside of its values.** A parser reads the directives of a document before the plugin
  sees anything of it, writes the prefix of a `%TAG` line out at each tag, and Hermes' loader writes several lines to the
  log about single values. Named are more than 64 lines that start with `%`, tags that come to more than 4 MiB of text with
  the texts, and more than 64 anchors named like another or numbers with an exponent and no dot (`1e5`). And Hermes' writer
  copies each block that has an anchor before it changes it, a list in one, and the comments in it, once for each of its
  entries: blocks with an anchor may come to 100 000 values and comment lines that way, which is one list of about 300
  entries. Values, text and warnings are counted over all YAML files of a home that Hermes reads, together.
- **The `.env` of a member profile is bounded by what it comes to**, not only by its size: 1 000 names in 5 000 lines, and 4
  MiB once Hermes has filled in its `${...}` references, counted over the values Hermes' own parser gives. Each line may name
  the one before it twice, so thirty short lines could take the gateway's memory; until now the README named that as not
  looked at. What that parser takes the square of a value for, a long row of spaces and references nothing closes, is a
  finding before it is asked.
- The two points above were searched for over about 5 900 forms of scalars, keys and documents and about 5 200 more made from
  YAML's grammar, each at two lengths, a part of them up to the 1 MiB the check lets a file have, and by independent
  readers, the last two of whom found the comments in an anchored block, the blocks of one merge key, the files counted one by
  one and the `.env`; 4.2.8 passed all of what is named. It is a search, not a proof. The bot's own `config.yaml` is read as before.
- **Where the policy cannot be read, every turn but an operator's is held to a member's rules** in each profile but the bot's
  own, and gets no tool. A damaged `policy.json` reads as an empty one, so no profile counted as one for members: a turn
  without a sender got every tool, and an answer went out as the model wrote it, where the hook before the turn had not ended
  it already. And with the plugin's record lost, a `config.yaml` of the bot that cannot be read no longer counts as one
  without the plugin's routes.
- A finding shows a path shortened where its keys are very long. Every finding below such a key held it in full, and the
  check of one file could take gigabytes of memory.
- A check that takes longer than its result is reused for (10 seconds) no longer runs anew for every message.

### Fixes

- **The choice of a member profile, `plan` and the preview of `/policy` judge a profile as the apply will.** Two cases
  passed there and were then kept out by the apply. A feature that left Hermes' core and that the profile's Discord row
  names (`spotify`) counted as repaired by the apply, also where Hermes counts the profile as using it for another reason,
  such as a login; Hermes is now asked about the home as the apply will leave it. And the choice prepared the file without
  the plugin's record of what it wrote there before; both prepare it from that record now. While the record
  (`managed.json`) cannot be read no profile can be chosen, as no apply runs then.
- **After the member profiles are written, a run says what it did.** An apply writes them before it decides anything else
  (since 4.2.5). Whatever stops it after that now names the profiles written before; `/policy` → Activate no longer says
  that the routes are written where a member profile could not be and its routes were left out; Apply configuration names
  what the run did not do; and a change that was not written is not counted as one.
- **An error of Hermes' writer is no longer taken as proof that nothing was written.** Where a file cannot be replaced by a
  rename, Hermes copies the new content over it and can fail after that. The plugin's record gives up what it claims in a
  file only where the file is byte for byte the one from before, and a server counts as let in where a failed write left
  the default profile's file changed; `release` says whether the file was changed all the same.
- `release` gives back every profile it can, names the one it cannot, keeps the record of that one and ends with exit code 1
  as before. Such a profile ended the release where it stood, and what had been given back by then was not recorded.
- **Findings say what is wrong and what helps.** Two keys of one mapping that read as one (`1` and `'1'`) are named as
  that, without the guess that the plugin is not enabled. A name of the `.env` or `.op.env` that may be allowed comes with
  its entry (`env:<NAME>` in `member_profile_keys`). Of the copies Hermes keeps of `config.yaml` it loads one, the newest
  good one, and compares the file with the newest one of each reason: those are looked at, the first for what it holds, the
  others for kind and size, and the remedy is to remove them. What another copy holds no longer fails a profile, and older
  ones no longer count toward the 4 MiB of YAML, which several applies to a large `config.yaml` could pass (4.2.7).
- A `${...}` reference's finding no longer hides the finding of another key whose path reads the same (one that holds a
  quotation mark, and one that holds a dot).

### Correction to 4.2.5

Two of the plugin's own readers of a member profile's file take one with two keys that read as one, as they do for the
bot's own file: the one that decides whether the profile's answers may stream, and the one that decides whether the history
tool is registered on Hermes 0.23. The first would open the stream if it read nothing. The check refuses such a profile
either way.

### Tests

- The search for documents a reader takes too long over is a test: 173 forms made from YAML's grammar
  (`tests/fakes/yaml_forms.py`), each through the look and Hermes' own readers. A form that costs more than its length and
  that the look does not name turns it red.
- The search for text a reader takes too long over (`tests/fakes/text_cost.py`, 4.2.8) also uses texts in which every piece
  is another one: a list in the place of a table in the check for references passed before.
- `tests/unit/test_look_costs.py` and `tests/contract/test_look_costs.py`: the costly documents, ordinary ones beside them,
  and with Hermes' own readers that the look leaves none. `test_waiting_reads.py` in both suites; `test_after_first_writes.py`
  and `test_findings_texts.py` in the unit suite.

### For operators: what you see after the update

As after every update: before the restart, check each member profile with the installed version (`hermes ctx-discord-policy
check-profile <profile>`) and fix what it finds, then check again until it passes. Then restart the gateway, then apply
once. "Upgrading from 4.2.8" in the README lists what a profile that passed before can fail on; an ordinary profile has
none of it.

## 4.2.8

What the plugin does with a text a member or the model wrote takes time that grows with the length of the text and not
faster, whatever the text consists of (part of #738). Nothing the plugin held back or rewrote before is let through now.
Run against Hermes 0.23.2, 1.0.6 to 1.0.8 and main (7945d567ccb).

Hermes gives a plugin's hook 30 seconds (`plugins.hook_callback_timeout`) and then goes on without it for a minute, for
every member of the profile. A text that takes the plugin that long is therefore everyone's: answers are withheld for
that minute, and a turn runs without the refusal of `pre_llm_call`.

### Security

- **The answer filter goes over an answer once** (`dsp/turn/answer.py`). It went over the same parts again and again, so
  a single answer could outlast Hermes' time limit; Hermes then withheld it (nothing left unfiltered) and those of the
  profile's other members for a minute. What the filter rewrites is unchanged, byte for byte: 8.9 million generated texts,
  6.1 million of them every combination of the parts its patterns look for up to a given length, gave the same answer in
  4.2.7 and now, and a test holds the filter to its rule written down plainly.
- **The check for `@` references asks Hermes' parser about each start of a reference by itself** (`dsp/policy/hooks.py`),
  and about the whole text only where it finds none that way, so what the check costs no longer depends on what the text
  consists of. A form of reference only a newer Hermes knows is found as before; where the parser fails, what looks like a
  reference counts as one, as before. A little more is held back: a reference kind a plugin registered, inside the value
  of an `@name:` that none registered.

### Fixes

- The unknown `{fields}` of a server's guidance are collected in time that grows with its length (`dsp/prompts`). The
  store's limit of 20 000 characters kept that to a tenth of a second.
- The note of an apply that runs beside a newer installed version says to go on with `check-profile` until it passes,
  as the README and the gateway's log line do: a finding can hide another one.

### Tests

- `tests/unit/test_text_cost.py` compares, for the readers of the answer, the message and the quoted history, the CPU
  time for two lengths a factor of 16 apart (47 pieces of text, in six settings each); the contract suite does the same
  with Hermes' own parser behind the check for references. The growth is judged, never the speed of the machine.

### For operators: what you see after the update

Nothing to change: no key, no default and no finding of the member-profile check is new. As after every update, and
before the restart, check each member profile with the installed version (`hermes ctx-discord-policy check-profile
<profile>`) and fix what it finds, then check again until it passes. Then restart the gateway, then apply once.

## 4.2.7

The blocks of Hermes' own speech providers are read key by key, and what 4.2.6 made of an empty value in `approvals`,
`privacy` and `webapp` holds in every block the allowlist reads key by key (#672); with three open points of the bounds
4.2.4 and 4.2.5 added (#731, points 2 to 4). Run against Hermes
0.23.2, 1.0.6 to 1.0.8 and main (7945d567ccb).

### Security

- **The blocks of Hermes' own speech providers are read key by key** (#672, point 2). A rule per provider allowed each
  block whole, and with it keys Hermes reads there and does not list in its `DEFAULT_CONFIG`, so no comparison of
  defaults named them. What chooses model, voice, language and quality, and the profile's own key for the provider, stays
  allowed. Left to the operator (`member_profile_keys`), each with its reason: an address in place of the provider's,
  where the audio members send, or the text of a spoken answer, and the profile's key go (`stt.<provider>.base_url` for
  openai, xai, elevenlabs and deepinfra, as `stt.gemini.base_url` since 4.2.1; `tts.<provider>.base_url`,
  `tts.xai.streaming_url`, `tts.elevenlabs.wss_url`), and a file or folder of the host Hermes reads or fills for a spoken
  answer (`tts.gemini.persona_prompt_file`, whose text goes into the speech instruction, `tts.neutts.ref_audio`,
  `tts.neutts.ref_text`, `tts.piper.voices_dir`). `tts.streaming.provider` pins `auto` or one of Hermes' own providers,
  as `tts.provider` names one.
- **An empty value counts everywhere as Hermes merges it.** Hermes lays a profile's file over its defaults key by key:
  `null` over a block of settings is ignored and `{}` changes nothing in one, any other value there takes the place of
  the whole block, and an empty value at a key whose default is no block takes the place of that default. 4.2.6 read
  `approvals`, `privacy` and `webapp` that way; now every block read key by key is (`browser` and `voice`, the open point
  of 4.2.6, `agent`, `context`, `display`, `gateway`, `memory`, `plugins`, `providers`, `security`, `skills`, `stt`,
  `telemetry`, `terminal`, `tts`, each speech provider's and live voice engine's block, `security.website_blocklist`) and
  the top of the file: a key no rule reads is a finding with an empty value too, and such a block passes only as a block
  of settings, `{}` or `null`, whatever the operator allows. At a key the plugin leaves to the operator on purpose an
  empty value passes where it leaves Hermes' default standing, asked of the running Hermes: `cron: {}` does,
  `security.redact_secrets: ""` does not (it turned the redaction of the profile's logs off). A contract test asks
  Hermes' own merge about every key of its defaults.

### Fixes

- **A member profile whose model provider is a plugin turned off for members is a finding** (#672, point 1). Since
  Hermes 1.0.0 Google is a plugin Hermes installs into every new profile, and 4.2.1 turns it off in a member profile:
  a profile set to `gemini` passed, its members were let in and got no answer. The check names it, by Hermes' own table of
  the providers that left its core, where neither a fallback nor an endpoint of the profile's own is named; the same where
  the profile names no provider and the only credential Hermes could pick one by is Google's, and for a channel's own
  provider (`discord.channel_overrides.<id>.provider`), for which Hermes has no fallback.
- **An apply does not push a member profile's `config.yaml` over a bound of the check's look** (#731, point 2). The look
  read the file on disk and the check the prepared data, so a file just under 1 MiB (or under 100 000 values, or, with
  the other files of the home, under 4 MiB of YAML or 32 MiB) was written beyond the bound with the plugin's own entries, and the profile
  then failed every check until someone cut the file down. The choice of a profile, `plan` and the apply now look at the
  file as Hermes' writer would leave it; nothing is written there, and the finding says why. The good copy an apply has
  Hermes make of the file after the write (`backups/config/`) is not counted before it, but it is part of the home's
  4 MiB of YAML (since 4.2.5): with a `config.yaml` of about 700 KB or more, several applies that change it can still
  take the profile over that bound. The next check then refuses the profile until older copies there are removed.
- **The withdrawal says that an apply brings the members back** (#731, point 3). When a member profile loses its
  `config.yaml` (one beyond a bound of the look counts as lost), the timer takes the members out, and repairing the file
  alone lets nobody in. The log line named only the reason, and `status` did not say that the repair is not enough; the
  log, the message to the operators, `status` and the README do now, and name the bound the file passed.
- A key that holds a dot (`approvals: {"a.b": 1}`) has a finding path of its own (`approvals."a.b"`). It read as the
  nested key `approvals.a.b`, so the settings page offered an entry that opened nothing; no entry can name such a key, and
  the finding says to remove it. The same for a key that is empty, `*` or padded with spaces, and one that reads as a
  variable of the `.env` (`env:FOO`). A finding at a key left to the operator says why it is and that it may be allowed.

### Tests

- The contract run names a key Hermes adds to a block read key by key at any depth (`stt.openai`, `voice.grok_live`), not
  only in the first two levels (#672, point 3), and one a speech module of Hermes reads in a provider's block that the
  plugin does not know. A key added inside a block the list admits as a whole was named since 4.2.3; a test now holds that
  for every block of the tested Hermes.
- The child process of `test_plugin_rewire.py` writes no bytecode cache (#731, point 4): version 2 of its stand-in has
  the size and the timestamp of version 1.

### For operators: what you see after the update

After the update, and before the restart, check each member profile with the installed version (`hermes
ctx-discord-policy check-profile <profile>`) and fix what it finds, then check again until it passes. Then restart the
gateway, then apply once, as after every update. A member profile that passed under 4.2.6 fails only for one of the seven
reasons "Upgrading from 4.2.6" in the README lists; the likely one is `stt.openai.base_url` or `tts.openai.base_url` of a
speech server of your own, which one entry of `member_profile_keys` allows.

## 4.2.6

The plugin follows Hermes 1.0.8 and Hermes main again (the daily compatibility run of 2026-12-21, #765): every key and
default value the two added to `DEFAULT_CONFIG` was read in Hermes' code and classified. Run against Hermes 1.0.8
(a6a705983d) and main (77ab3783930).

### Security

- **Four keys Hermes main added after 1.0.8 decide approvals, account detail and the Webapp's listener. Each has a
  rule of its own; Hermes' default passes, and nothing that would let a member profile carry more than it.**
  - `approvals.tools` (tool rule -> `allow`, `ask` or `deny`, checked at Hermes' tool dispatch): rules that say `deny`
    or `ask` pass, they only narrow a member's tools, and so does no rule at all (`{}`, null or absent). Every other
    verb or value is refused, whatever the operator allows. `allow`: Hermes runs such a call as one no rule matches
    (the strictest matching rule decides), so it adds nothing today. Any other verb, an empty rule (`""`, null, `[]`,
    `{}`), a rule whose name is blank or no text (`true: ask`), or `approvals.tools` as anything but a mapping or null
    (`[]`, `""`, a text, a list): Hermes refuses every call for it today, and a newer Hermes may read it. The check does
    not parse the form of a rule's name (`tool` or `tool(argument=glob)`); Hermes refuses every call for one it cannot
    parse. The more open choice, every rule, would let an `allow` through, which would matter once a Hermes gives
    `allow` a meaning of its own (waiving another guard), and a verb a newer Hermes adds.
  - `webapp.isolate_listener` passes only as `false`, empty or absent (Hermes' default is `false`), and no entry
    opens it: `true`, for a gateway started in that profile with the Webapp on, holds the Webapp's socket in an accept
    process of the gateway's own and makes `hermes update` stop rather than update Hermes while that gateway does not
    confirm its pause. No routed member turn reads the key. The more open choice, every value, would let a member
    profile carry that.
  - `approvals.shared_chat_always` (default `true`) and `privacy.private_account_usage` (default `false`) pass with
    every value: Hermes' default is the widest each has. Only `false` changes the first (it withholds the Always answer
    from an exec approval in a shared chat whose approvers are narrowed); `true` or any value that is no boolean
    changes the second (account plan, spend and resets stay out of `/usage` and `/billing` outside the owner's private
    chat, and a member runs neither under the plugin's admin list unless `user_allowed_commands` names it). The tighter
    choice for either would be a value the plugin writes into every member profile; it is not made here.
- **`approvals`, `privacy` and `webapp` are read key by key**, as `browser` and `voice` since 4.2.3. A rule allowed
  each block whole before; now a key Hermes adds to one of them is a finding until it is read, with any value, an
  empty one included (in Hermes an empty value can take the place of the key's default): `check-profile` names it, and
  the operator may allow it. A value at `approvals`, `privacy` or `webapp` that is neither a block of settings nor
  null (`approvals: off`, `approvals: []`) is a finding no operator entry opens: Hermes puts it in place of all of the
  block's defaults. The keys Hermes 0.23.2 to main had keep their class.
- **The other new defaults, each read in Hermes' code**, keep the class of their block:
  `compression.context_hard_ceiling_seconds` (Hermes 1.0.8: an opt-in outer limit on the wait for a compaction, `0` =
  off); `lsp.enabled`, `false` from Hermes 1.0.8 on (its schema 60 turns language servers off once, with
  `lsp.install_strategy: manual`; the `lsp` block acts only with a file tool a member's turn does not have);
  `voice.gpt_live.model`, unset on main (schema 61: the model follows the credential; the Desktop's live voice, which
  no member's turn starts); `_config_version` 60 and 61, Hermes' schema stamp.

### For operators: what you see after the update

After the update, and before the restart, check each member profile with the installed version (`hermes
ctx-discord-policy check-profile <profile>`) and fix what it finds, then check again until it passes. Then restart the
gateway, then apply once, as after every update. A member profile that passed under 4.2.5 fails only where its
`approvals.tools` holds anything but rules that ask or deny for a tool named in text (or is neither a mapping nor
null), where it sets
`webapp.isolate_listener` to anything but `false` or an empty value, where it carries a key of `approvals`, `privacy`
or `webapp` the plugin does not know (also with an empty value), or where one of those three is neither a block of
settings nor null; each finding names the key.

## 4.2.5

The look at a member profile's home reads each file as Hermes' readers read it, or refuses it (#731, point 1, as a
class), and an apply repairs a member profile whose Discord row names a toolset of a feature that left Hermes' core
(#730).

### Security

- **What either of Hermes' YAML parsers reads is counted.** Hermes loads every YAML file of a home with
  `hermes_yaml.safe_load`: ruamel's C parser first, its pure parser where C raises a YAML error. The look took its
  events from the pure parser alone, and where that stopped it counted brackets. The two parsers do not read the same
  documents alike: a tab after a key's colon stops the pure parser, the C parser reads on, and 380 bytes of aliases
  that Hermes' loader expands to 10^8 values passed the check (the review bot on PR #714, executed on Hermes main). A
  differential run of Hermes' loader and the look over 1 500 generated documents found 472 that Hermes loads beyond
  the bound, 342 of them read by the C parser only; 4.2.4's look passed 337 of them. The look now counts the events of
  both parsers, each up to where it stops, and names what either reads beyond 100 000 values or 100 levels; the
  plugin's own YAML readers hand Hermes' loader no document nested that deep by either parser's reading. The same run
  is a contract test now.
- **A YAML file Hermes' readers read two ways is a finding.** Hermes' readers do not drop the same byte order marks:
  config.yaml is read as UTF-8 with one dropped and as plain UTF-8 (`read_config_doc_readonly`), a skill's
  frontmatter with two dropped, and ruamel's C parser drops two more where its pure parser drops one. A `config.yaml`,
  manifest or `SKILL.md` that starts with two byte order marks is read with its first key renamed by one reader and
  not by another (executed on main), and a `SKILL.md` with two hid its frontmatter, aliases and all, from 4.2.4's look
  while Hermes' skill finder loaded it. Such a file fails the check; one mark reads alike everywhere. The plugin's own
  readers of manifests and of the runtime hook's `config.yaml` decode as Hermes' readers do (one mark dropped,
  universal newlines).
- **The YAML Hermes reads in every routed turn is bounded too.** Hermes resolves the status phrases of every routed
  turn from `status_phrases.yaml` and `status_phrases/` of the member profile's home and reads its language overlay
  (`locales/`), `profile.yaml` and its context-length cache; 1 153 bytes of aliases in `status_phrases.yaml` held every
  routed turn 97 s on main, and the look read none of it (the independent review of this round, executed on 0.23.2,
  1.0.6 and main). A second round of that review found the skin: Hermes loads `skins/<name>.yaml` of the home at the
  first tool of a member's turn, the default skin's too, and `display.skin: ../cache/x/b` made it read a YAML file
  elsewhere in the home (an absolute name reaches any file of the host). The look now bounds every YAML file at the
  top of the home and in `status_phrases/`, `locales/`, `skins/` and `proxy/` like `config.yaml`, and the runtime
  hook's signature covers those Hermes reads in every turn (a change to another is seen within the check's 10 s). `display.skin` must be a plain name, and the `path` and `paths` of a `display` status
  phrase section (also per platform, also `generic_status_phrases`), which name further such files, are locked; the
  phrases themselves stay allowed.
- **More of what Hermes reads of the home to prepare a member's turn is looked at.** A third round of that review found
  `SOUL.md`, which Hermes reads whole when a process first loads the home's configuration (the check's own process
  included, without a time limit) and in every routed Discord turn: 64 MiB took a turn's prompt 52 to 84 s, a link to
  `/dev/zero` ended the process out of memory, a FIFO held the check (executed on 0.23.2, 1.0.6 and main). It is
  bounded like every file Hermes reads whole. A contract test now records every file of the member home Hermes opens
  for reading while it prepares a routed Discord turn (its configuration, status phrases, agent, system prompt, skin)
  and fails on one the look does not bound; it found `.op.env`, a second dotenv layer Hermes reads beside `.env`
  (its names are now checked like those of `.env`), and Hermes' copies of `config.yaml` under `backups/config/`, the
  newest good one of which Hermes loads with its YAML loader when the file breaks (bounded like `config.yaml`). Left
  out on purpose: the plugin's own copy (its code) and the JSON Hermes keeps for itself under `cache/` and
  `bot-desktop/`.
- **Not bounded yet** (the independent check of this release's pull request, executed on main). Hermes also reads
  `models_dev_cache.json` at the top of the home, which the contract test did not see: it records the files Hermes
  opens, and Hermes opens that one only where it exists. The look bounds neither it nor the JSON under `cache/` and
  `bot-desktop/` in kind or size: a FIFO in place of one of them holds a member's turn while the check passes. The
  look counts the values and the nesting of a YAML file, not the cost of one scalar: a YAML 1.1 base-60 integer of
  512 KiB in `status_phrases.yaml` passes and costs Hermes' loader 4 to 8 s in every routed turn. Both need a writer
  of the member profile's home, as every finding of this round does, and both are next.
- **A manifest's hooks under their older spelling count.** Hermes' manifest reader takes `hooks:` for
  `provides_hooks` where that is not there; a plugin Hermes installed by default that declares hooks so counted as a
  quiet platform plugin. It no longer does, and the plugin turns it off in member profiles like any other default.
- **Two keys Hermes keeps apart are no copy the check compares.** The check compares a plain copy of the file in which
  every key is text: `1` and `"1"` of one mapping were one key there, and the check saw one of two values Hermes keeps.
  Such a member profile's file now counts as one the check cannot read; readers of the default profile's own file take
  it as before.
- **A `.env` as both of Hermes' readers read it.** On Hermes 0.23.2 the secret scope's reader and the loader of a
  process's environment (python-dotenv) are two tokenizers: `'DISCORD_BOT_TOKEN'=x`, `export<TAB>DISCORD_BOT_TOKEN=x`
  or two byte order marks set `DISCORD_BOT_TOKEN` for the loader and another name for the secret scope (executed), so
  an operator's entry for the odd name passed the platform's credential. The check takes the findings of both
  readings (from Hermes 1.0.4 on both read through one tokenizer). It reads one more name outside Hermes' published
  plugin API for that, `hermes_cli.env_loader._parse_dotenv_file`; the README lists it.

### Changed

- **Apply writes the member profiles first, asks Hermes again, then admits** (#730). A member profile whose
  `platform_toolsets.discord` on disk names a toolset of a feature that left Hermes' core (`[spotify]`) failed its
  check, since Hermes installs that feature's plugin there at its next start, and 4.2.4's first apply refused before
  it wrote anything: the operator had to take the name out by hand. An apply now writes every member profile before
  it decides anything (that only narrows), checks each again as it is on disk, Hermes asked anew, and only that check
  lets members in and routes there; a server let in before keeps its members where the written profile passes. Such a
  profile can be chosen for members, and `plan` and the preview of `/policy` judge it as the apply's check of the
  written file will (the plugin's row in place); `check-profile` names the row on disk until an apply has written it.
  Where Hermes counts the profile as using such a feature for another reason too, only the check of the written file
  names it, and nobody is let in: `plan` and the preview pass such a profile before.
  A member profile whose write fails or does not read back now fails its check and the run goes on, so the default
  profile's file takes the members of its servers out; before, the run ended with the error after writing those
  removals. Hermes installing such a plugin while the apply runs (its marker `cache/left-core.installing-*`) stays open
  by design: the plugin's copy in the member profile then names the plugin's folder, and members' turns are refused.

### For operators: what you see after the update

After the update, and before the restart, check each member profile with the installed version (`hermes
ctx-discord-policy check-profile <profile>`) and fix what it finds, then check again until it passes; a member profile
whose Discord row names `spotify` or another toolset that left Hermes' core is repaired by `hermes ctx-discord-policy
apply` (the CLI runs the installed version), which must happen before the restart, since the gateway's start installs
that plugin. Then restart the gateway, then apply once, as after every update. A member profile that passed under
4.2.4 fails only where one of its YAML files holds aliases or nesting only the C parser reads beyond the bound, starts
with two byte order marks, or holds two keys that read as one, where a YAML file at the top of its home or in
`status_phrases/`, `locales/`, `skins/` or `proxy/` is beyond the bound, where a `display` section names status
phrase files (`path`, `paths`), where `display.skin` is no plain name, where its `SOUL.md` is no regular file, larger
than 1 MiB or a link into `/proc`, `/sys` or `/dev`, where its `.op.env` sets a name its `.env` may not, where a copy
of its `config.yaml` under `backups/config/` is beyond the bound, or where on Hermes 0.23.2 its `.env` sets a name one of Hermes' two readers reads otherwise; each finding
names the file, the key or the name.

## 4.2.4

Three gaps the independent review of 4.2.3 named, each closed as a class: the member-profile check now knows every
platform the running Hermes takes and every key it reads a platform block under; it refuses what makes Hermes install
the plugin of a feature that left its core into a member profile by itself; and it locks the `.env` names that switch
a platform on or stand for a locked key.

### Security

- **Every platform Hermes takes, by every key it reads.** The check took its platform names from Hermes' `Platform`
  members. From Hermes 1.0 on these lack every platform plugin Hermes ships (irc, teams, line, google_chat, a2a, buzz,
  ntfy, photon, raft, simplex) and the platforms that left its core, while `Platform(key)` takes them, also by their
  manifest names (`irc-platform`) and in any case. So `irc.enabled` or `gateway.irc` were not classified, and an
  entry in `member_profile_keys` let them through; `gateway.Discord: {enabled: true}` passed the same way and switched
  Discord on in the member profile (executed on Hermes main). The names now come from every source Hermes reads
  (members, its shipped platform plugins by folder and manifest name, the platforms that left core and their old keys,
  the platform registry), with the plugin's reviewed list beside them, and `gateway.<key>` is compared as Hermes does.
  A top-level platform block is locked as a whole, but for `channel_overrides` and the reviewed settings of Discord,
  Slack, Telegram, Matrix and Mattermost: Hermes switches a platform plugin on when its adapter finds its credentials
  in the block, without `enabled` or a token (`teams: {client_id, client_secret, tenant_id}` switched Teams on in the
  gateway configuration Hermes loads for the profile, executed). For a name nobody knows at check time (a platform a
  plugin may register later), a top-level block's `enabled`, `token` and `api_key` and a `gateway.<name>` block with
  settings are locked; Hermes' own gateway settings (`gateway.streaming`, `gateway.stt`, ...) keep their class.
- **Nothing that makes Hermes install a plugin into a member profile by itself.** For a feature that left Hermes'
  core for a catalog plugin, Hermes reads each home and, when it counts the home as using the feature, installs and
  enables the plugin there at the next agent start (a member's routed turn included) and for every served profile at
  gateway start (`hermes_cli/left_core_migration`, on 0.23.2, 1.0.4 to 1.0.6 and main), before any check of the
  plugin runs. It does so unless the home's `config.yaml` rules it out: the plugin was installed there once before,
  by this installer (`_left_core_installed`) or by Hermes' default installer (`_default_plugins_installed`; not on
  0.23.2), or the home never ran the feature in core (a stamp at or above the feature's `left_at`; only Camofox,
  DingTalk and WeCom have one). Before 4.2.4 the check allowed most of what counts as use: `browser.cloud_provider: camofox` (in a home
  without a config stamp or one below 52), `CAMOFOX_URL` with an operator's entry, a toolset of such a feature in
  another platform's `platform_toolsets` row or in `toolsets` (`spotify`, `homeassistant`, `hermes-qqbot`, ...), the
  credentials of a platform that left core with an entry, a Spotify login in `auth.json`, `import-sync.json`, and a
  GitHub Copilot or Gemini provider in a model route. Those config keys are refused now, the `.env` names locked, and
  the check asks Hermes' own predicate for the home (`feature_in_use`, read-only) and names every feature Hermes
  counts as used where the records its installer reads (`migrate.py:_pending`) do not rule the install out, also one
  a later Hermes moves out of its core. A record counts only where `_pending`'s code refers to it; otherwise, and
  where a read fails, the finding stays. A member profile as the plugin prepares it uses none (executed on Hermes
  main). A profile Hermes 1.0 created with its default plugins has Google recorded by the default installer: a Google
  key without a pinned main provider, or a Gemini side route, is no finding there, as under 4.2.3 (executed on 1.0.5: Hermes' installer
  installs nothing there).
- **`.env` names that switch a platform on or stand for a locked key are locked.** Every name a platform plugin, a
  platform that left core or a default catalog platform declares is locked like a platform's credential, whatever
  Hermes' own list files it under (`RAFT_PROFILE` is a setting there; the platforms that left core list none);
  `MSGRAPH_WEBHOOK_ENABLED`, read through the member profile's secret scope, switched the Microsoft Graph webhook on
  for the member profile (executed). The environment spellings of locked and required keys are locked like
  `HERMES_ACCEPT_HOOKS`: `HERMES_ALLOW_PRIVATE_URLS`, `HERMES_MEDIA_DELIVERY_STRICT`, `HERMES_MEDIA_TRUST_RECENT_FILES`,
  `HERMES_MEDIA_ALLOW_DIRS`, `HERMES_LOCAL_STT_COMMAND`, `HERMES_IGNORE_USER_CONFIG`. Hermes reads these from the
  process environment, which a member's routed turn does not take from the member profile's `.env` (executed for
  `HERMES_ALLOW_PRIVATE_URLS`: off in the routed scope); a run of Hermes in the member profile alone loads that file
  into the process environment.

### For operators: what you see after the update

After the update, and before the restart, check each member profile with the installed version (`hermes
ctx-discord-policy check-profile <profile>`; the CLI runs it) and fix what it finds, then check again until it passes:
the gateway's start acts on some of what a finding names (with `platform_toolsets.discord: [spotify]` in a member
profile, Hermes installs the Spotify plugin into it as the gateway starts, before an apply can refuse the profile).
Then restart the gateway, then apply once, also where every member profile passes and nothing changes:
the check that takes a server's members out when their member profile loses the plugin acts only once an apply of
the running version has completed, and only in a gateway that runs that version's check. Until then it is off;
`status` says so, and from 4.2.4 on the gateway's log says so once. This holds after every update of the plugin, in
this order: an apply from `/policy` before the restart can run 4.2.3's code (on Hermes 0.23.2, or after an update
that did not reach the running gateway), and what it records does not hold for 4.2.4; then apply again after the
restart. `hermes ctx-discord-policy apply` runs the installed version.
The apply writes nothing new for 4.2.4 into the member profiles. A member profile that passed under 4.2.3
fails its check only where it carries one of the above, also where an entry in `member_profile_keys` allowed it:
a key of a platform block that is not a reviewed setting, a platform the plugin did not count before, a
`gateway.<name>` block under another case or name, `browser.cloud_provider: camofox`, a toolset of a feature that
left Hermes' core, one of the `.env` names above, or anything Hermes counts as use of such a feature where it would
install the plugin (the finding names it with what selects it). Remove it from the member profile and check again,
before the restart; for a Google key Hermes picks by itself because no main provider is set, set `model.provider` to
the main provider (not `auto`). If Hermes already installed such a plugin, remove its folder too (`hermes -p <profile>
plugins remove <name>`). A profile Hermes creates passes, on Hermes main, 0.23.2 and 1.0.6 (executed).

### Changed

- The gateway's log says once per process when the check that takes members out stands still because no apply of
  the running version has completed (after an update of the plugin without an apply), and again only after it acted
  in between. Before, only `status` said so.
- An apply in a process that loaded the plugin before an update (a gateway that has not restarted, on Hermes 0.23.2
  or after an update that did not reach it) says so in its first note, also in `/policy`'s preview and in the notice
  of Apply configuration: it runs the old version's code, and after the restart the installed version takes nobody
  out until it has applied; check the member profiles with the installed version and fix what it finds until they
  pass, restart the gateway, then apply. The apply still goes ahead and records the running
  version, whose check runs in that process until the restart. From Hermes 1.0.4 on, an update that reaches the
  running gateway also wires the new version's `/policy` (executed with a stand-in plugin), so there it applies the
  new version.
- A manifest of a platform plugin Hermes ships is read as Hermes reads it, `plugin.yaml`, else `plugin.yml`, by every
  reader of the check: the platform names, the `.env` names the plugin declares (locked) and the adapters a member
  profile may enable. Two of them read `plugin.yaml` only, so the `.env` names of a plugin with a `plugin.yml` would
  not have been locked; no Hermes release ships one today (0.23.2, 1.0.4 to 1.0.6, main).
- Where Hermes cannot say what it would install into a member profile, the finding says why: its left-core migration
  does not fit this plugin version (a name or signature the plugin reads is missing or changed), or it failed reading
  the home. The log has the exception with its traceback, once per process and cause. The profile still fails.
- A toolset list saved as text (`platform_toolsets.<platform>`, `toolsets`) is read as Hermes reads it, a Python
  literal with adjacent literals joined and escapes decoded, together with every name-like part of the text:
  `'["spot" "ify"]'` names Spotify. Text Hermes' parser fails on otherwise than with "no list" is refused as a whole.
  Before, the key's rule found only the name-like parts; Hermes' own reading of the home refused the profile anyway.
- The `.env` names of Hermes' default catalog platforms are read again for each catalog file whose signature
  changed (modification and change time, size, inode), as Hermes reads its catalog, not only when the catalog
  folder's modification time changes: a file rewritten in place is seen at the next check. The cost is one `stat` per
  catalog file and check, about 9 ms for the 3171 files of Hermes 1.0.5.
- An entry of Hermes' shipped catalog is read as Hermes reads it: the whole file parsed with Hermes' YAML loader, its
  category taken from the parsed mapping. Before, the check parsed only an entry with a raw line `category:
  platform`. Hermes loads `"category": platform`, a flow mapping, an alias or an escaped value as a platform default
  all the same, and the `.env` names of such an entry were not locked: an `env:<NAME>` entry let them through. The
  manifests of the platform plugins Hermes ships are parsed the same way for the names a member profile may enable
  them by (a raw line `name:` was taken before). The first check of a process parses about 500 of the 3171 catalog
  files of Hermes 1.0.5 (about 0.3 s, 0.2 s before); a file that cannot hold the category `platform` is not parsed.
- A catalog platform is a default for the check only with a `default` Hermes reads as one (the boolean `true`, or a
  version spec every clause of which is `<operator><version>`: `plugin_catalog._default_here`, mirrored, a private
  name the plugin does not read) and in tier official or verified. Before, any truthy `default` in any tier counted:
  `default: 1`, `"true"` or a community entry locked `.env` names of a platform Hermes never installs from that entry.
  A version spec counts whatever the running version: Hermes judges the spec of the catalog it reads, its live
  catalog or the cached copy where it has one, and that can differ from the shipped file. The default plugins a member
  profile's plugins folder may hold count by the same reading of `default`, with tier and category compared exactly
  as Hermes compares them; an entry whose category is none of Hermes' does not count.
- The platform adapters Hermes ships that a member profile may enable, and the file the `ambient_silence` probe looks
  for, are read in Hermes' bundled plugins folder where Hermes finds it, `HERMES_BUNDLED_PLUGINS` included (a Nix
  wrapper, a packaged install), as the platform names and their `.env` names already were. Before, they were read
  beside Hermes' code only: there a member profile that enabled a shipped adapter failed its check.
- A file of the member profile's home that the check has Hermes open (`config.yaml`, `gateway.json`, `.env`,
  `auth.json`, `auth.lock`, `cron/jobs.json`, a saved Weixin login, the manifests under `plugins/`, every file under
  `skills/`) and that is no regular file is the profile's only finding, and Hermes is asked nothing about the profile;
  an apply leaves such a profile unprepared. Hermes opens these files without looking at what they are: a FIFO
  without a writer stalled its left-core reading, its toolset resolver (xAI credentials in `.env` and `auth.json`)
  and its skill finder, and with them the member-profile check, which runs before members' turns (executed on 1.0.5).
  The contract suite records every file the whole check opens and fails on one it does not look at first.
- **What a member profile's home holds fails that profile, never the run.** On Python 3.11 a `skills/` tree deeper than
  the interpreter's recursion limit ended the look at the home with RecursionError, outside the apply's handling of one
  profile: the whole apply ended before the default profile's file took out the members of a paused server (the review
  bot on PR #714; executed). Swept as a class: the look at the home needs no recursion and is bounded (10 000 entries
  under `skills/` with each path a link makes counted, `plugins/` and `weixin/accounts/` together; 32 folders below
  `skills/`; a loop of links there is a finding, since Hermes 0.23.2 walks one without end, and from 1.0.4 on Hermes
  walks links that fan out without end, executed); the same for every other folder Hermes' skill finder walks for the
  profile (`skills.external_dirs`, locked anyway, held the check and an apply before). A file Hermes reads whole that is
  larger than 1 MiB or that a link takes into `/proc`, `/sys` or `/dev`, such files over 32 MiB together, and YAML of
  `config.yaml`, of the manifests under `plugins/` or of a skill's frontmatter whose aliases expand to more than 100 000
  values (400 bytes of aliases took Hermes' load of `config.yaml` 8.4 s, tenfold per level; a skill's frontmatter held
  Hermes' skill finder 20 s and more, executed) or that is nested more than 100 deep (Hermes' YAML loader, written in C,
  ends the whole process on a document nested 50 000 deep on Python 3.11 to 3.13, executed) are findings before Hermes
  is asked; the plugin's own YAML readers hand no such document to that loader either. A `config.yaml` that holds itself
  through an alias ended the whole apply with RecursionError on every interpreter, and `gateway.json` or
  `cron/jobs.json` nested too deep ended the check: both are findings now. Whatever else fails while one profile is read
  or checked fails that profile only: an apply leaves it unprepared and goes on to the default profile's removals, and
  `/policy`, `status`, the settings page and the runtime hook get a failed check for it. A file name that is no UTF-8 is
  shown as `\xNN` in findings: printed as it was, it ended the CLI under a UTF-8 locale such as `en_US.UTF-8`
  (executed). Only an operator, or a process that can write the profile's home, can make any of these: a member's turn
  has no tool that writes there.
- A feature that left Hermes' core selected by the member profile's own `platform_toolsets.discord` on disk
  (`[spotify]`): the finding now says to take the name out of that list by hand. Apply would replace the list, but the
  check reads the home as it is on disk, where Hermes would install the plugin at its next start (executed on 1.0.5:
  Hermes' installer installs Spotify there before any apply), so the first apply refuses before it writes anything.
  Once the name is out, Hermes installs nothing and the apply lets the members in (executed).
- The check reads four more names outside Hermes' published plugin API, all from `hermes_cli.left_core_migration`:
  `LEFT_CORE`, `feature_in_use`, `retired_platform_keys`, and its installer module `migrate` (the records it reads
  before it installs); the README lists them.
- The contract suite reports a platform name Hermes takes that the plugin's list lacks, and a toolset Hermes counts
  as use of a feature that left its core that the allowlist does not refuse.
- The contract suite pins that Hermes reads a top-level platform block only under the platform's own key, exactly as
  written: a block under another case, with spaces or under a manifest name (`Teams:`, `TEAMS:`, ` teams `,
  `teams-platform:`, `Teams-Platform:`, `Discord:`, and such a spelling of every platform name) switches no platform
  on, in the member profile's routed scope and in a run of the profile alone, and Hermes' reader of saved blocks finds
  none; should a Hermes read one, the suite fails. The check lets a block through only under a key no rule knows
  (`Teams:`, `TEAMS:`, `Teams-Platform:`, `Discord:`) and only with an operator's entry for that key, and even then
  not its `enabled`, `token` or `api_key`. A manifest name as written (`teams-platform:`) is a platform's key to the
  check and locked as a whole. A key with spaces (` teams `) stays not classified: an operator's entry is trimmed
  before it is compared, so none names it.

## 4.2.3

The review of Hermes' `DEFAULT_CONFIG` between the commit the allowlist was built on (Hermes main 1c995639) and
Hermes main 6e1207a8890 is complete: each of the 44 keys Hermes added and each of the 13 defaults it changed was read
at Hermes' code. Two change what a member profile does and are now held by the plugin; the voice block is read key by
key; and the daily compatibility run now also reports a key Hermes adds below a rule and a changed default.

### Security

- **A member profile no longer updates its plugins by itself.** Since Hermes 1.0.4 (3250cf5eae1,
  NousResearch/hermes-agent#169001) `plugins.auto_apply` is on for a profile without the key: the gateway's daily
  plugin check runs once per served profile, applies the updates it finds (the plugin's own copy, the other plugins
  installed there) and loads the new code into the running gateway (`gateway/run.py:4209-4212`,
  `hermes_cli/plugins_cadence.py:122-130,385-390`, `hermes_cli/plugins_auto_update.py:95-114`). Members' turns then
  ran plugin code no operator moved there, outside the order the upgrade notes give. 4.2.2 listed the key as not
  classified, which let it pass while it was absent. The plugin now writes `plugins.auto_apply: false` into every
  member profile, and the check requires exactly that value; no entry of the operator opens it. Executed on Hermes
  main: Hermes' own switch, read in a member's routed scope, is off with the prepared file and on without the key.
  Hermes refuses an unattended update that adds tools, hooks or capabilities (`unattended_gate`), so no tool reached
  members' turns that way.
- **Grok Voice in Discord voice channels is locked in a member profile.** `voice.grok_live.discord` (Hermes 1.0.3)
  makes a `/voice join` start a live voice model of xAI in the voice channel: it hears the channel's speakers, sends
  their speech to xAI with the profile's xAI credential and answers them itself, outside Hermes' turns and the
  plugin's checks of them; only its hand-offs become Hermes turns (`gateway/voice_realtime/calls.py:51-59,93-124`).
  The join reads the profile the message is routed to (`plugins/platforms/discord/adapter.py:3123-3137`), so a
  member's `/voice join` read the member profile's switch. Members can run `/voice` only where the operator names it
  in `user_allowed_commands`; the switch is locked either way, and only off passes. Executed on Hermes main.
- **A locked key holds for the value Hermes reads, a mapping included.** The check read a mapping key by key
  everywhere, so below a locked key `{enabled: false}` or `{x: null}` passed while every value in it was off. Hermes
  reads most locked keys as one value: a switch with `bool()` or `is_truthy_value`, where a non-empty mapping is on,
  or a list or command, where it takes the mapping's keys. Executed on Hermes main: `voice.grok_live.discord:
  {enabled: false}` starts Grok Voice in a member's `/voice join`; the same form turns on `skills.inline_shell` (the
  shell lines of a skill run), `security.allow_private_urls`, a platform's `enabled` (also inside `platforms`,
  `gateway.platforms` and `gateway.<platform>`), each secret manager's `enabled` in `secrets` and the deprecated
  `allow_*` capability switches under `plugins.entries`; `plugins.host.launcher` takes the mapping's keys as its
  argv; and the text of a mapping at `providers.*.key_cmd` runs through a shell when Hermes mints a declared
  provider's key. A mapping below a locked key is now read whole, like a list, except where Hermes reads a block of
  settings (`hooks`, `secrets` and each manager's block, a platform block, `plugins.mcp_tools` and its servers,
  `plugins.host`, `plugins.entries.*.llm`, `skills.config` itself, the speech providers): only an empty one passes,
  and the finding names the key. A skill's variable below `skills.config` is read whole too: a skill reads it at
  whatever depth it names, and a mapping there reaches the skill's message as text, keys included. A profile that
  carries such a mapping fails its check.
- **`browser.allow_private_urls` is locked, and the browser block is read key by key.** Hermes' guard reads it as
  `security.allow_private_urls` (its legacy spelling, every release since 0.23.2): either one lets the gateway fetch
  private addresses for the profile. It was allowed with the rest of `browser` as a block only browser tools read.
  The other keys Hermes has there (and `cloud_provider`, `use_gateway`) are read by its browser tools' sessions, the
  CLI and the dashboard, and stay allowed one by one; a key Hermes adds to the block is a finding until it is read,
  as in `voice`.
- **The voice block is read key by key.** It was allowed as a whole, as a block only the CLI, TUI and Desktop read.
  Hermes 1.0.3 added a Discord switch to it, and Hermes now also reads `voice.concise_responses` and
  `voice.instructions` in a member's spoken turn (`agent/voice_turn_route.py:207-231`, the brief-reply guidance and
  your text). Every key of the block that Hermes 0.23.2, 1.0.4 to 1.0.6 and main have is allowed one by one, with the
  credential keys Hermes' comments name for the live engines; a key Hermes adds there, also below a live engine, is
  a finding until it is read. The live engines of the Desktop (`gpt_live`, `gemini_live`, `elevenlabs_live`) are
  allowed: no member's turn starts one.
- **The other new keys and changed defaults keep their class**, each read at Hermes' code (the pull request lists
  them with their source lines). None of the other changed defaults widens what a member's turn reaches when the key
  is absent: `compression.prepare_ahead: true` runs the same summariser earlier, `compression.codex_responses_native:
  auto` compacts on the Codex route's own provider, the MoA preset swaps a model of the same provider, and
  `tts.openai.voice`, `voice.voice_chat_mode`, `goals.max_turns`, `delegation.max_iterations`,
  `tools.tool_search.defer` and `model_catalog.url` act only where members have no tool or surface.

### Tests

- **The contract suite reports drift below a rule.** `tests/contract/hermes_defaults.json` holds every key and default
  value of Hermes `DEFAULT_CONFIG` the allowlist was checked against (Hermes main 1c995639 and 6e1207a8890, 0.23.2,
  1.0.4, 1.0.5, 1.0.6). A key of the tested Hermes that is not in it, or a default that is none of the values in it,
  turns `test_every_default_of_hermes_is_one_the_allowlist_was_checked_against` red with the list; the daily run
  reports that as a security finding, like a key the allowlist does not classify. A key Hermes drops is not listed
  (it narrows; a renamed key shows up under its new name). Against the file as it stood for 1c995639 alone, the test
  lists the 57 entries this review read.
- **The private-value scan skips its two generic id rules for that file only.** Hermes ships an id among its defaults
  (`tts.mistral.voice_id`), which the rules for any UUID and shortened id would report there and in every earlier
  version of the file. The keyed rules, private UUIDs among them, and the path rules still read it.
- **The scan's exemptions hold for the plugin's own files only.** They were looked up by the file's path as the scan
  labels it, which for a file added with `--also` is its path from the repository top: a file named
  `tests/contract/hermes_defaults.json`, `ci/private_scan.py` or `ci/private_patterns.txt` at the top of the
  repository got the plugin file's exemption, in the tree and in its earlier versions, and the plugin's own fixture
  lost it when `--also` named it. Each file is now looked up by its path inside the plugin. An earlier version is
  named once, by the first path git's walk finds it under.

## 4.2.2

The plugin follows Hermes main again (the daily compatibility run of 2026-12-18): the two keys Hermes main added to
`DEFAULT_CONFIG` after 1.0.6 are classified, and the legacy name of the terminal backend is held to `local` like
the backend. Run against Hermes main (6e1207a8890).

### Security

- **`terminal.env_type` is held to `local`, whatever the operator allows.** Hermes (main 6e1207a8890) reads this
  legacy name of `terminal.backend` as the backend when `terminal.backend` is absent
  (`hermes_cli/terminal_env.py:81-88`). The
  allowlist did not classify it, so an operator's `member_profile_keys` entry for it, or for the whole `terminal`
  block, let `env_type: ssh` (or any other backend) through. It now has the rule of `terminal.backend`: only `local`
  passes, and no entry opens another value. A value other than `local` is refused also beside `terminal.backend`,
  where Hermes would take `terminal.backend`.

- **New keys of Hermes' `DEFAULT_CONFIG`, each read at Hermes' code (Hermes 9b57a85c8ff,
  NousResearch/hermes-agent#172209):** allowed, with either value, are `terminal.ssh_sync_files` (whether an SSH
  terminal uploads the profile's skills, credential files and caches to the SSH host and copies changes back) and
  `terminal.ssh_passthrough_env` (whether it forwards the variables a skill or `terminal.env_passthrough` names to
  that host), in `config.yaml` and, on a Hermes that maps them onto these keys (main after 1.0.6), as
  `TERMINAL_SSH_SYNC_FILES` and `TERMINAL_SSH_PASSTHROUGH_ENV` in the profile's `.env`; on an older Hermes, which
  does not read them, those names stay findings. Hermes acts on the keys only when it builds an SSH terminal, which a
  member profile never does: its terminal backend must be `local`, which the check still requires. Neither key names
  a host; both default to `true`, which is what Hermes did before they existed, and `false` only narrows.

## 4.2.1

The plugin follows Hermes 1.0.x and Hermes main again (GitHub issue #602, the daily compatibility run): a profile
Hermes 1.0.0 or newer creates can be a member profile once more, the keys Hermes 1.0.1 to 1.0.4 and main added are
classified, a broken member `config.yaml` falls back to the prepared file again, and the contract suite states per
Hermes release what Hermes now closes itself. Run against Hermes 0.23.2, 0.23.6, 1.0.0, 1.0.4, 1.0.5, 1.0.6 and
main.

### Security

- **The plugins Hermes installs into every new profile are turned off in a member profile.** Since Hermes 1.0.0
  (catalog commits 47798b5f76c and 47f0cf8b44d) every new home gets Hermes Mobile (`hermes-mobile-app-connector`:
  tools for a paired phone, hooks in every turn) and the Google model provider (`google`: code that runs whenever the
  profile is served) installed and enabled. 4.2.0 refused such a profile, so no profile Hermes 1.0.x creates could
  be chosen for members until an operator removed both by hand. Apply now names each plugin Hermes' default
  installer put into a member profile that is no quiet platform plugin in that profile's `plugins.disabled`, which
  wins over `plugins.enabled` in every loader of Hermes (`hermes_cli/plugins_discovery.py:gate_manifest`,
  `providers/__init__.py:_plugin_disabled`). The check accepts such a plugin in `plugins.enabled` and its folder
  only while `plugins.disabled` names it, in the file as written and as Hermes loads it, and only where Hermes'
  shipped catalog makes it a default and Hermes' install record ties the folder to that entry; a plugin placed or
  installed by anyone else stays a finding. Only member profiles are written; the plugin keeps an entry it wrote
  while the folder is there, and gives its entries back like every other (`release`, `uninstall`). A member profile
  whose model runs through `google` (Gemini, which left Hermes' core in 1.0.0) gets no answer from it then; 4.2.0
  refused such a profile. `hermes doctor` notes that both plugin lists name them, which is meant. Executed: no
  tool of theirs reaches a member's turn, none of their hooks runs for it, Hermes' provider loader skips their
  folders; without the entries their hooks run in a member's turn (red twin).
- **A broken member `config.yaml` falls back to the prepared file again.** A process that finds the file broken
  serves Hermes' newest good copy of it. Since Hermes 1.0.1 (6dde8a83c84, its skill readers fill the shared parse
  cache) Hermes writes no good copy of a file that cache answers for, and in the process that applied that is every
  later load: the newest copy stayed the file from before the plugin prepared it, and a fresh process gave members
  the platform's default tools. Apply now has Hermes write that copy of every member profile's file it prepared
  that parses (`hermes_cli/config_backups.backup_config`), and notes it when the copy is not the file. It reads the
  file once, parses those bytes and compares Hermes' copy with them: a version saved in between that parses is
  named in the report, and one that does not parse is followed by the file as soon as that parses, or named.
- **New keys of Hermes' `DEFAULT_CONFIG`, each read at Hermes' code:** allowed are `agent.audio_input_mode` and
  `agent.video_input_mode` (the member's own audio and video attachments as media or as a note, as
  `agent.image_input_mode`), `display.answer_wrap` (CLI only), `display.prompt_suggestions` (composers of the CLI,
  TUI and Desktop, not Discord), `security.require_https_downloads` (only narrows Hermes' package downloads),
  `worktree_min_free_gb` (no member's turn creates a worktree) and `stt.gemini` with its `model`, `language` and
  `mode`; `stt.gemini.base_url`, where the member's audio and the profile's Google key would go, is not classified
  (the operator may allow it). `gateway.api_port` is locked: only Hermes' default, an ephemeral port, passes.
- **Speech providers count only where the running Hermes ships them.** `gemini` is Hermes' own speech-to-text
  provider since 1.0.3 and is on the plugin's reviewed list; a reviewed name the running Hermes does not ship as its
  own is refused (on such a Hermes the name would be looked up as a command or a plugin), and a provider a newer
  Hermes adds stays refused until it is reviewed.

### Changed

- The contract suite states per Hermes release what Hermes 1.0.1 and newer close themselves, read at Hermes' own
  objects instead of version numbers: Hermes expands `@` references only in the sender's own text
  (NousResearch/hermes-agent#165870), refuses a member's routed turn another profile's files, the root's Desktop
  pastes included (3ca143154a4), and refuses `@diff` from a repository that holds other profiles (da54787ac75). The
  `@diff` tests also cover a repository that holds only the member profile's home, which Hermes lets through on
  every release and only the plugin's empty repository keeps out. The plugin's hooks still drop and end those
  messages on every Hermes.
- The workflow of the plugin's own suites tests the latest release v1.0.6 instead of v0.23.6.
- README: what Hermes 1.0.1 changed (above), `plugins.disabled` among the keys the plugin writes, the Hermes
  releases the contract suite was run on.

## 4.2.0

Taking members out always works, and the plugin does it by itself when a member profile loses what holds its
members back: a run that cannot write a member profile still writes the removals (GitHub issue #588), the gateway
takes a server's members out when their member profile loses its `config.yaml` or the plugin (new setting
`withdraw_on_lost_second_line`, on by default), and `uninstall` no longer leaves the bot more open than it is. The
member-profile check requires the plugin's own copy in the member profile and takes default platform plugins from
Hermes' catalog only. At 1 000 servers `pre_gateway_dispatch` no longer holds the gateway's event loop, the policy
store is parsed once per change, and the route table no longer grows with a route per server and operator. See the README, "When a member profile loses the plugin", "The member-profile check"
and "Upgrading from 4.1.x".

### Security

- **The gateway takes a server's members out when their member profile loses the plugin's second line.** A member
  profile whose `config.yaml` is gone or unreadable runs members' turns with Hermes' default tools, and one without
  the plugin's copy runs them without any of the plugin's checks; until now that held until an operator acted. With
  the plugin loaded in the bot's profile, a timer in the gateway process checks every 30 seconds (and soon after a
  member's message) every member profile the members of a let-in server run in, the one the policy names and one the
  running gateway still routes them to, and takes such a server's member role and conversation channels out of
  Hermes' Discord allowlist in one write of the plugin's own entries, from a fresh read that is compared again right
  before Hermes replaces the file: those an apply wrote for the server (recorded in `managed.json`) and those the
  policy names now, which differ after a change whose apply failed. A server counts as taken out only once no member
  role of the plugin's for it is left. The check reads its setting again under the configuration lock, so turning
  it off on the settings page while a check waits stops that check. The operators get one direct message (with `notify_operators`), `status` names the
  server, and an apply lets the members in again once the profile passes its check. It takes nothing out before an
  apply of the installed version has run once and the gateway restarted with it, while the setting is off, in a package-managed Hermes, under
  `plugins.isolation: host`, or where taking the last member role out would have Hermes let everyone in
  (`allow_all_users` or allowed channels with no user allowlist).
- **The member-profile check requires the plugin's own copy in the member profile**: installed in its home and
  enabled there, in the file as written and as Hermes loads it (`plugins.disabled` naming it counts as not enabled).
  Without it nothing of the plugin checked members' messages and turns there, and the check did not say so.
- **A platform plugin in a member profile counts as one Hermes installed by default only when Hermes' shipped
  catalog makes it a platform default** and Hermes' install record ties its folder to that entry, its repository and
  a catalog pin; before, the name came from the checked profile's own `_default_plugins_installed`. On a Hermes
  installed without its shipped catalog no default counts.
- **`pre_llm_call` ends a member's turn in a server the policy does not let in** (pending, paused, removed), also a
  turn that never passed `pre_gateway_dispatch`: a command sent while the session runs a turn, a turn Hermes takes
  from its queue after a restart.
- **`uninstall` refuses while it would leave the bot more open than it is**: when it would take the catch-all route
  out while Hermes lets in people without a member role (users on its allowlist who are no operator, `*`, allow-all
  or the members of allowed channels where no user or role allowlist is left, as Hermes reads them, other bots, roles
  the plugin does not manage, pairing), or empty an admin list (Hermes
  then treats everyone as an admin of the bot's commands) while Hermes lets in someone besides the operators. It
  refuses before it writes anything; `uninstall --yes` goes ahead. It hands the bot-wide
  `discord.history_backfill: false` over instead of giving it back.

### Fixed

- **A run that could not write a member or operators' profile, or refused a route into a member profile that fails
  its check, wrote nothing at all** (issue #588): a pause or a removal in the same run did not take members out. Such
  a run now writes the default profile's removals: the member roles, conversation channels and wake names of the
  servers it does not let in, and of those that depend on a profile it did not write. Nothing is added and no route
  changes in that write; the run's error names what it took out.
- **A pause or removal could let everyone in** (also in 4.1.2): Hermes reads `allow_all_users` and
  `allowed_channels` only while no user and no role allowlist is set, so taking the last member role out with one of
  them set and no user allowlist opened the bot to everyone. Such a run is refused now, and so are such removals of
  a refused or failed run; the ledger keeps the server let in and the run says why.
- The texts about `GATEWAY_MULTIPLEX_PROFILES` no longer say it turns multiplexing off: on every supported Hermes it
  wins over the plugin's `multiplex_profiles: true` and is read like an unset key, so Hermes' boot checks decide
  again. The plugin still lets no members in while it is set to off (issue #584, point 1). The README no longer says
  Hermes ignores every route without `multiplex_profiles`.
- The settings page no longer carries a branch for an "approximate" capability lane, which the backend never sends
  (issue #584, point 3).
- "Waiting on Hermes" names hermes-agent#151983, the open request for shared sessions in conversation channels,
  instead of the closed #151982.

### Changed

- **`pre_gateway_dispatch` decides in a worker thread**; the gateway's event loop goes on meanwhile. A member
  profile's check result is reused while nothing the check reads changed, and for at most 10 seconds as before for
  what that does not show (Hermes' resolver, the managed overlay, a skill's text): a widening the check can see is
  checked again by the next message. Of the running gateway's record `gateway_state.json` only the fields the check
  reads count (the process it names, the profiles it serves): Hermes rewrites the file whenever a turn starts or ends,
  and that alone runs no check again. A warm call reads and parses the record (about 0.2 ms measured, 0.13 ms
  before).
- **The policy store is parsed once per change of its file and process**, not on every read. With the worker thread
  above, a member's message at 1 000 servers took 257 to 287 ms in `pre_gateway_dispatch` before (the event loop
  held all that time) and 1.4 to 1.6 ms now (measured against the test fakes of Hermes, the profile's check
  cached).
- **Facts files only for messages that can become a turn**: addressed to the bot, in a conversation channel or a
  thread, or where Hermes answers without a mention (`require_mention` off, a free-response channel named by its id
  or name or its thread's parent). A turn Hermes answers unaddressed for another reason (a free-response category,
  a text channel linked to active voice, another bot's continuation) waits up to 2 seconds and runs without facts.
- **A server gets routes of its own only where they differ**: a server whose operators run in `default` gets no
  operator routes of its own, and a server on the general member profile a members' route only while its members are
  let in (it traces their member role and routes as the catch-all route does, so adding or removing it needs no
  restart). At 1 000 servers and three operators that is 1 004 routes instead of 4 004. A further server on the
  general member profile is let in by Finish without a gateway restart once the catch-all route is in force.
- `uninstall --dry-run` shows what `uninstall` would write, with its findings (before, the plan of the store as it
  is).

### Added

- Setting `withdraw_on_lost_second_line` (default `true`), in the plugin's settings form and on the settings page.
- `uninstall --yes`.
- `status` says whether the withdrawal is on, whether the running gateway runs this version's check or still an
  older one's (then: on after the next gateway restart), and names each server it took out. The check's timer
  records its version and process in `managed.json` (`running_check`).

### Upgrading from 4.1.2

Install or update the plugin in every member profile first (a member profile without the plugin's copy fails its
check from now on), then update the default profile, apply and restart the gateway: the withdrawal runs once an
apply of this version has run and the gateway restarted with it (its timer belongs to the bot's platform handler,
which Hermes wires once per connection), and the apply takes out the routes that only repeat what the catch-all and
the operators' routes do. Restart the gateway after every later update of the plugin in the default profile too.
README, "Upgrading from 4.1.x".

## 4.1.2

Ready for Hermes' plugin catalog: a key Hermes main added is classified, the daily compatibility run no longer
reports tests that have nothing to test on a Hermes release as findings, a banner in the catalog's format, and the
README says what holds on the paths no Discord message takes (GitHub issue #591). It corrects two claims of 4.0.0
to 4.1.1: file delivery to members does not hold without the plugin, and `pre_gateway_dispatch` did not run for a
member's message routed to a member profile (it does now).

### Security

- **`plugins.mcp_tools` is locked in member profiles.** Hermes main reads `enabled`, `include` and `exclude` per MCP
  server of a profile's plugins there (`hermes_cli/mcp_config.py:apply_portable_server_overrides`, laid over the
  servers in each served profile's MCP discovery). 4.1.1 did not classify the key: a member profile that carried it
  failed the check, but `member_profile_keys` could allow it. Executed on Hermes main: in a prepared member profile
  the widest value starts no MCP server (no plugin a member profile may enable brings one). The key is locked anyway,
  as it switches plugins' MCP servers and chooses their tools; `false` (a server turned off) and empty values
  pass.
- **Correction: file delivery to members does not hold without the plugin**, as the README and the manifest of
  4.0.0 to 4.1.1 said. With the member profile's `gateway.strict: true` and `gateway.trust_recent_files: false`,
  Hermes attaches no file outside its media caches to a member's answer, but it trusts the caches of every profile
  of the Hermes root whatever `gateway.strict` says (`gateway/platforms/base.py:validate_media_delivery_path`): a
  `MEDIA:` line in a member's answer attaches a document of the member profile's cache, the default profile's or
  any other profile's (executed on Hermes 0.23.2 and main in a process started on the test's Hermes root, as a
  gateway is). A member lists the member profile's cache with `@folder:`; the other profiles' caches only by a path
  they know from elsewhere. With the plugin loaded, the member's answer loses its `MEDIA:` lines and host paths
  before Hermes reads it, and Hermes holds the answer until then (`hold_stream`). No setting of a profile closes
  the caches; the README lists it under "Waiting on Hermes". The contract test that claimed the opposite read
  Hermes' delivery check in the test process, whose Hermes root was fixed at its first import, and passed for that
  reason; it is replaced by one that runs the check in a process of its own, and a test of the plugin's filter
  follows a member's answer through Hermes' held transform to Hermes' extraction of attachments.
- **Correction: `pre_gateway_dispatch` did not run for a member's message routed to a member profile** (4.0.0 to
  4.1.1). Hermes runs the hook with the plugins of the profile a message is routed to; the plugin registered it in
  the default profile only. Executed on Hermes main, 0.23.6, 0.23.5, 0.23.4 and 0.23.2 through the handler Hermes
  installs on the bot's adapter: a member's message routed to the member profile, also one sent while their
  session runs a turn (Hermes' session authority takes it through the same handler), is asked in the member
  profile; only a message that lands in the default profile (the plugin's routes not in force, an operator's)
  reached the plugin's hook. What that meant for members routed to a member profile: Hermes read the file, listed
  the folder or fetched the page an `@` reference names before the member profile's `pre_llm_call` ended the turn
  (the content reached neither the model nor the member; read: Hermes keeps the prepared text with the ended
  turn, "What Hermes keeps of an ended turn"); a skill command went on to Hermes, whose `skills.disabled` refuses
  the skills the plugin disabled; and a pause or removal whose write failed did not keep members out: Hermes still
  admitted them and routed them to the member profile. Every profile's copy now registers the hook, and Hermes
  asks the member profile's copy, which drops such a message before Hermes reads anything, with one short reply.
  The plugin must be installed in the member profile for that (Install). A member profile whose `config.yaml` is
  lost has no copy of the plugin once Hermes loads that profile's plugins again (a gateway restart): the file
  enabled it there, so its members' messages are no longer dropped then. The contract tests called the runner's
  hook method outside any profile scope, where the default profile's plugins answer, and passed for that reason;
  they now send each message through Hermes' own ingress.

### Fixed

- **The daily compatibility run reported eight security findings for Hermes 0.23.4 and 0.23.5** that were none:
  four tests of the platform plugins Hermes 0.24.0 installs into every profile skipped themselves there, and the run
  counts every skipped contract test as a finding. Where the tested Hermes still ships QQ Bot and Weixin in its
  core and installs neither as a plugin, the tests now assert that and pass; a Hermes whose catalog does not name
  the plugins while its core no longer ships the platforms fails them, and every other skip stays a finding.
- **A key Hermes adds counted twice in the daily run**: the red test of the key check compared its whole result with
  its own made-up keys, so it failed beside the test that names the new key. It compares only what it adds.

### Added

- `integrations/hermes/assets/ctx_discord_policy_card.webp`: the banner in the catalog's 2:1 format, 1200 by 600.

### Changed

- The plugin's workflow tests Hermes v0.23.6, the latest release, on every change instead of v0.23.5; the README's
  compatibility table says so.
- The README's "Safety in short" says what holds for sessions no Discord message starts (the API server, cron jobs,
  local CLI, TUI and Desktop sessions): the plugin's hooks act on Discord turns only, so there Hermes' own rules apply.
- **A profile's `.env` is read by Hermes' reader only** (`agent.secret_scope.load_env_file`), as the catalog's rule
  for credential stores asks. The plugin looks at the file's type, size and access, never at its content, and has
  no reader of its own any more: where Hermes' reader cannot be imported, a member profile's `.env` counts as
  unreadable and the profile fails its check, as for any file of its home the check cannot read. An unused helper
  that read the file directly (`dotenv_has_value`) is gone.
- The README and the check's messages no longer say that Hermes reads `agent.disabled_toolsets` written as text as
  one name: Hermes reads a text that holds a list literal (what `hermes config set` writes) as that list. The
  check still asks for a YAML list, the only form the plugin adds its entries to.

### Upgrading from 4.1.1

Nothing to do. A member profile that carries `plugins.mcp_tools` with a value other than `false` or an empty one
(`enabled: true`, a non-empty `include` or `exclude`), allowed by an entry of `member_profile_keys`, fails its check
from now on: remove the key from that profile.

## 4.1.1

Two fixes found while taking 4.1.0 into use (GitHub issue #589). The toolsets of a member profile become an
allowlist that the plugin keeps itself; nobody has to name a toolset by hand. The members' channel-history tool
is registered on Hermes 0.23.2 and 0.23.5 again. See the README, "The member-profile check", "Without the plugin"
and "Upgrading from 4.1.0".

### Fixed

- **Hermes could give a member's Discord turn a toolset beside the plugin's.** Hermes reads
  `platform_toolsets.discord` as a complete list only while it names a configurable or a registered plugin toolset
  (`hermes_cli/tools_config.py:_get_platform_tools`). Where the plugin is not loaded for the member profile, or its
  tool did not register (below), `[ctx_discord_policy, no_mcp]` names neither: Hermes then adds `x_search` when xAI
  credentials are present, and on either path every plugin toolset the profile has not declined and every built-in
  toolset it newly ships. On a host with xAI credentials 4.1.0's check refused every member profile ("Hermes
  resolves these Discord toolsets for the profile: x_search"), and without the plugin a member's turn would have
  had `x_search`. The plugin now writes every toolset Hermes could give a member's Discord turn but its own into
  the member profile's `agent.disabled_toolsets`, which Hermes takes off last, on every path and in the turn
  (executed on Hermes 0.23.2, 0.23.5 and main: with xAI credentials and the plugin not loaded, another plugin's
  toolset or a newly shipped one, a member's turn gets no tool but the plugin's). The list is the toolsets Hermes
  knows and what its resolver turns on for the profile, computed anew on every Apply; entries already there stay
  yours, and `release` gives back only what the plugin added. The check requires the list (a new toolset after a
  Hermes update or another plugin's install makes the profile fail until the next Apply) and asks Hermes' resolver
  on both paths: as the process sees the profile, and as a process would that has not registered the plugin's
  toolset. A list written as text (`hermes config set` does that) is not added to: Hermes reads a text as one name;
  write it as a YAML list.
- **`policy_channel_history` was not registered on Hermes 0.23.2 and 0.23.5.** `register_tool` takes
  `default_platforms` only on Hermes after 0.23.5; the plugin passed it everywhere, and on 0.23.x the registration
  failed (the plugin logged "registering the channel-history tool failed" and went on without the tool). The plugin
  now reads the parameter off `register_tool`'s signature. Where Hermes lacks it, it turns a plugin toolset on for
  every platform of every profile, so the plugin registers the tool there only in a profile whose own Discord
  toolsets name it (a member profile the plugin prepared); your own profiles do not get it.

### Upgrading from 4.1.0

A member profile prepared by 4.1.0 fails the check until an Apply writes `agent.disabled_toolsets`; members get no
answer until then. Update the plugin in the default profile, run **Apply configuration** (`/policy` →
Status) or `hermes ctx-discord-policy apply` right away, then update it in the member profiles and your other
profiles (`hermes plugins update` reloads the plugin in a running gateway at once). A list you set by hand
(`agent.disabled_toolsets: [x_search]`) stays; the Apply adds the rest. No gateway restart is needed for the
protection; README, "Upgrading from 4.1.0".

## 4.1.0

The member-profile check becomes an allowlist: of the keys of a member profile's `config.yaml` (as written and as
Hermes loads it), of the names its `.env` sets and of what its home adds. The plugin writes more values into
member profiles, disables their skills, and with the plugin loaded holds back members' `@` references and skill
commands. An operator may allow settings the list does not classify, and chooses member profiles only among those
that pass. See the README, "The member-profile check", "Without the plugin" and "Upgrading from 4.0.0".

### Security

- **What a member could reach under 4.0.0.** Hermes expands `@file:`, `@folder:`, `@diff` and `@git:` in a
  member's message before the turn, whatever the profile's toolsets and admin rights, relative to the member
  profile's working directory; a member profile without `terminal.cwd` resolved them in the home directory of the
  user the gateway runs as (executed on Hermes 0.23.2, 0.23.5 and main: a file there reached the turn). With an
  absolute path, `@file:` and `@folder:` also reach the member profile's cache of attachments: the attachments of
  every member routed into that profile, and the `composer-pastes` folder of the Hermes root, where Hermes Desktop
  keeps the large text pastes of the default profile's sessions, from every member profile. `@url:` had the host
  fetch a page. The context files of the working
  directory (`AGENTS.md`, `CLAUDE.md`, `.hermes.md`, `.cursorrules`) and the profile's `MEMORY.md` and `USER.md`
  (which a clone of the operator's profile copies) were in members' system prompt. A member who typed `/<skill>`
  or a skill bundle's `/<name>` loaded a skill of the member profile into the turn; Hermes asks no admin right for
  that, and its own skill `hermes-agent` stays loadable when only the per-platform list disables it. With a Nous
  provider, Hermes emitted its notices about the account in members' turns (credits used of the cap, with the
  amounts), which the gateway sends into the turn's chat. The
  check looked for five known dangers and passed everything else in the profile: hooks, a proxy to another Hermes
  server, secret-manager and provider commands, a Codex app-server runtime, further skill sources, cron jobs,
  skill bundles, a `gateway.json` that starts a bot of the profile's own, an administrator's managed overlay or
  `.env`, a `${VAR}` reference that hands a credential to the model.
- **What 4.1.0 closes in Hermes' configuration (the first line, also without the plugin).** In every member
  profile: `terminal.cwd` on an empty folder of the profile's own (with an empty git repository, so Hermes'
  search for a repository ends there), `memory.memory_enabled: false`, `memory.user_profile_enabled: false`,
  `display.credits_notices: false`, and every skill Hermes finds for the profile in `skills.disabled` (only that
  list stops `hermes-agent`) and in `skills.platform_disabled.discord`. Executed on 0.23.2, 0.23.5 and main:
  relative references and context files stay in the empty folder, memory files out of the prompt, no skill of the
  profile reaches a member's turn (by `/<name>`, behind attachment lines, stacked, through a bundle, while a turn
  runs), no account notice is emitted.
- **What only the loaded plugin closes (the second line).** `@url:`, and `@file:`/`@folder:` with an absolute path
  into the member profile's staging folders and the Hermes root's Desktop pastes: no setting of a profile closes
  them. `pre_gateway_dispatch` drops a member's message when its text, any text Hermes joins to it before it
  expands references (the channel history, inlined text attachments, those of the message replied to included,
  the sender's display name as Hermes labels the message with it), the text of the message replied to or the names
  of attachments carries an `@` reference Hermes' own parser would expand, or when Hermes reads its command
  (`MessageEvent.get_command`) as a skill or skill bundle of the member profile; the member gets a short reply, at
  most one a minute per member and chat. `pre_llm_call` in a member profile ends a member's turn whose text carries
  a reference or Hermes' marker of an expansion, or while the profile fails its check: a follow-up Hermes queues
  past `pre_gateway_dispatch` while the session runs a turn, an image's description, a voice message's
  transcript. For those, Hermes has fetched or read the content before the plugin ends the turn; the model and the
  member do not get it (Hermes keeps the prepared text in the member profile's session database, shown in the
  transcript view). `discord.history_backfill: false` keeps the channel history out of members' turns, not the
  message a member replies to: Hermes quotes it, and the text of its text attachments, into the turn.
- **What 4.1.0 checks.** Every key path of a member profile's `config.yaml` is allowed (harmless, or allowed by the
  operator), locked keys are absent, the values the plugin writes are there, and a `${VAR}` reference stands only
  as a provider's whole `api_key` or `base_url` or in `extra_headers`; the same for the configuration as Hermes
  loads it (the managed overlay, `${VAR}` expanded); the `.env` and the administrator's managed `.env` set only
  names that may reach members' turns; the home holds no cron jobs, gateway hook handlers, skill bundles,
  `gateway.json` with settings or plugin folder but this plugin's (Hermes' install records and the platform plugins
  Hermes 0.24.0 and newer installs into every profile by default, QQ Bot and Weixin, pass: they register a platform
  and nothing else, and their credentials stay locked); the working directory is the plugin's empty
  folder; every skill is in `skills.disabled`, as written and as Hermes loads it; Hermes' own resolver agrees.
  A key no one classified, a key a newer Hermes adds included, is a finding. A contract test checks every key of
  the tested Hermes' `DEFAULT_CONFIG` against the list, and the daily run reports a new one as a security finding.
- **The claim "the protection holds without the plugin"** (README and manifest of 4.0.0) did not hold for `@`
  references; it is narrowed to what holds through Hermes' configuration alone, and the README lists what holds
  without the plugin, what only with it, and what not even with it.

### Added

- The setting `member_profile_keys`: key paths (a path covers what is below it) and `env:<NAME>` names a member
  profile may carry besides the list; never a locked path or a value the plugin writes, and such an entry counts
  for nothing (`status` and the settings page name it). Every reader of the check takes it, for the file as
  written and as Hermes loads it. The settings page edits it (Operators → Member profiles) with suggestions: the
  running Hermes' keys the list does not classify, those the plugin leaves to the operator on purpose with the
  reason, and first what the member profiles carry that an entry would open.
- The settings page chooses a server's members' and operators' profile and the general member profile, from the
  profiles that can be chosen, and records the choice in the policy store only; Hermes' configuration follows
  when an operator applies it.
- `/policy` names the profiles it does not offer with their first finding ("Not offered") and says what to do when
  none can be chosen.

### Changed

- A member profile can be chosen only when it passes the check once the plugin has prepared it: `/policy` and the
  settings page offer only those, and `activate`, `profiles`, `general-profile` and `migrate` refuse another one
  before anything is written, naming the profiles that can be chosen (4.0.0 recorded a refused profile in the
  policy store and refused only the route). Executed on 0.23.2, 0.23.5 and main: what is offered passes after the
  real preparation, and what is not still fails then.
- `terminal.cwd`, the memory settings and `display.credits_notices` ask for a gateway restart in the report, as
  routes do: the gateway keeps a member session that is running with the system prompt it was built with until it
  restarts, and `hermes sessions refresh-prompts` leaves the memory files in it (executed on 0.23.2, 0.23.5 and
  main).
- The settings page's schema lists the profiles under `store_only` instead of `readonly`; forms, resets and
  imports still never write them.
- The README's disclosure names five reads outside Hermes' published plugin API (two new:
  `hermes_cli.config_effective._effective`, `hermes_cli.managed_scope.load_managed_env`).

### Fixed

- After a change of a server's member profile or of the general member profile, the plugin dropped the messages
  of members whom the running gateway still routed to the former profile, until the gateway restarted: its
  checks asked the policy store which profiles are member profiles, while Hermes reads routes at its start. They
  now also count the profiles the plugin's routes in force lead to and, until the restart, the former targets of
  routes it replaced (recorded in `managed.json`); such a profile still has to pass its check. A choice made in
  `/policy`, on the CLI or on the settings page reaches running members the same way, in `pre_gateway_dispatch`
  and in `pre_llm_call`. While such a former profile fails its check, each Apply keeps the server's members out of
  Hermes' allowlist, as it does when the profile chosen now fails; that ends when the gateway restarts or when a
  later Apply finds the former profile passing, and the other conditions for letting members in still apply.

### Upgrading from 4.0.0

Members get no answer until an operator runs **Apply configuration** (`/policy` → Status) or
`hermes ctx-discord-policy apply`, which writes the new values, and the member profile passes the stricter check;
`hermes ctx-discord-policy status` names what fails, to be removed or, where not locked, allowed with
`member_profile_keys`. Then restart the gateway: a member session that is running keeps its system prompt, with
the memory and context files, until then. README, "Upgrading from 4.0.0".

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
