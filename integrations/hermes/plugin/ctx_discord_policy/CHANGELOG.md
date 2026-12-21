# Changelog — ctx_discord_policy

Changes of the plugin from 3.0.3 on. Earlier versions are described in the commit history of this directory.

## 4.2.6

What Hermes reads of a member profile's home in a member's routed turn is bounded in kind and size, also the state
Hermes keeps there for itself and what the gateway reads while it dispatches a member's message, and so is what the
YAML and the `.env` it loads there cost (#738, points 1 and 2, each as a class). The dry run judges a member profile
as the apply's check of the written file will, and findings and action texts name what happened (#738, points 3, 4,
8, 9 and 10). The class review of the first build found the gateway's dispatch outside the look, the look itself
slower than linear, and more costs of what it passed; the bullets marked *(class review)* are its answers. The second
review of those answers found the question about the registry's lock refusing a healthy gateway under load, a `.env`
of CR lines past the count of its lines, the commands an operator may let members run outside the look, and a cost at
every member's message that grew with the profile's use; the bullets marked *(second review)* are its answers.

### Security

- **What the gateway reads, writes and locks while it dispatches a member's message is bounded, by folder**
  *(class review)*. The gateway opens files of the member profile's home on its event loop, which every server and
  profile of a multiplexing gateway shares: the registry of active sessions at every message that starts a turn
  (`runtime/active_sessions.json`, under a `flock` of `runtime/active_sessions.lock` without a time limit), and the
  index of the bot's sent messages when a member replies to the bot (`state/rich_sent_index.json`). A FIFO at either,
  or the lock held by another process, passed the check and stopped the event loop, every server and operator with
  it (executed on main, 1.0.6 and 0.23.2). The first build's contract test recorded the agent's turn only, built by
  hand, and could not see them. A new contract test (`tests/contract/test_dispatch_reads.py`) now dispatches a
  member's messages on Hermes' own path (a real `GatewayRunner`, the handler it installs on the bot's adapter,
  `_handle_message` in the member profile's scope with the plugin's gate, the session claim, the turn against a
  stand-in for the model, a reply to the bot's answer), records every file the gateway opens, writes by its name or
  locks, puts a candidate at every place it asks about and dispatches again until no new place shows, and fails on a
  folder the look does not sweep or a file it does not name. The rule is the folder: `runtime/`, `state/`,
  `backups/config/` (the gateway writes its next good copy there by a name of the clock), and, for what Hermes reads
  only after its session database failed or with the Nous provider, `sessions/`, `pending_messages/` and
  `rate_limits/` are swept like `cache/` (the folders the look lists only to sweep them take from a budget of their
  own, a million entries, so a profile's request dumps, old session transcripts and logs are no finding, *second
  review*); the files the gateway
  reads whole there and beside them are bounded in size
  (`log_hash_salt`, `ESTOP`, `cache/left-core-notices.jsonl`, which the first build took for a log it only appends to,
  the legacy session index, the Nous rate-limit state, every file of `pending_messages/`, `skills/SKILL.md`, which
  Hermes opens by name also where `skills/` cannot be listed), and the session database and its WAL in kind. An end to
  end test dispatches a member's messages with each of the three spoiled: the plugin's gate refuses them, the dispatch
  ends (the first build: it hung).
- **A lock or a lease another process keeps is named, the gateway's own never** *(class review, second review)*. A
  regular file is all its kind can tell: the look asks the lock of `runtime/active_sessions.lock` without waiting
  (`flock` with `LOCK_NB`, let go at once), at the check and, since a lock changes no signature, again at every
  member's message while a check is reused. The gateway takes that lock itself at every message that starts a turn and
  at the turn's end: a hold of the gateway's own process, or of the live gateway of the profile's root (the plugin's
  `check-profile` and `apply` run beside it), is its claim and never a finding; the kernel's list of locks
  (`/proc/locks`) names the process that holds it, and only the default profile's records name the gateway (the
  member profile's own pid file and state record are written by whoever can write that home: an independent look at
  this answer passed a lock kept by a process named there, and a FIFO there held the question). Any other holder the
  list names is named once the lock has stayed held 5 s (a holder that let it go for 60 ms every 25 s was never named
  by this answer's first build), one the list does not name (another platform, a holder outside the gateway's pid
  namespace) after 30 s; a hold that ends sooner is waited out, and while the same process keeps the lock later
  questions name it at once. The first
  answer to the class review asked five times 20 ms apart: under CPU load Hermes held its own lock 35 to 200 ms at the
  median and 919 ms at most, so the look named it in 0.9 to 19 % of the questions while only the gateway held it,
  dropped the member's message and, at the check, failed the profile for 10 s (the second review, executed in one
  process with Hermes' own registry). Measured for this answer with Hermes' own registry in one process (20 standing
  sessions, turns back to back, every 0.2 s or every 1 s), 0 to 8 threads of CPU work, on two cores and on twelve,
  the host under a load of 8 to 19: 0 of 2.3 million questions at a message (420 000 of them beside CPU work, 84 000
  while the lock was held) and 0 of 770 000 at the check named it, and 0 of 700 000 where the holders could not be
  told; the five tries named it 1 640 times in 2.6 million questions of the same probe. Without a holder named, the
  look saw the lock held without a free moment for 7.9 s at the longest (eight threads of CPU work on two cores, turns
  back to back), Hermes' single holds 0.9 s at most: 30 s is four times that span, and 5 s, for a holder that is
  named and is no gateway, five times Hermes' longest hold. A question takes the lock for a
  moment where it is free: asked about 40 times a second beside four threads of CPU work on two cores, it lengthened
  Hermes' own wait for the lock from 0.02 to 26 ms at the 99th percentile (eight threads: to 138 ms); at a member's
  message it asks once. The look also opens every file Hermes reads whole without blocking, which fails at once where
  a write lease would hold Hermes' open 45 s (executed on main at `SOUL.md`; `F_GETLEASE` cannot tell, it names the
  caller's own lease only). A lock taken between that question and the gateway's own a moment later, and a lease
  taken after the check, stay open ("Not covered").
- **What the commands an operator may let members run open is bounded** *(second review)*. Hermes lets members run
  `/help` and `/whoami`; an operator may let them run more (`discord.group_user_allowed_commands`,
  `discord.user_allowed_commands`), and the plugin leaves those lists alone. With 37 commands allowed the second review
  found `/suggestions` reading `cron/suggestions.json` and `/memory` reading `memories/MEMORY.md` and `USER.md` on the
  event loop, outside the look: a FIFO there passed the check and stopped the loop (executed on main). Every command
  the gateway knows was then dispatched on main, 1.0.6 and 0.23.2 (63, 63 and 69 an operator may allow): `/memory` and
  `/skills` also read each record of `pending/memory/` and `pending/skills/` whole on the loop, `/status` (in a thread)
  and on 0.23.2 `/egress` (on the loop) the egress proxy's `proxy/iron-proxy.pid` and `proxy/mappings.json`, `/debug`
  its record of pastes. Those folders are swept now (`cron/`, `memories/`, `pending/memory/`, `pending/skills/`,
  `pastes/`, `proxy/`), those files bounded to 1 MiB, each record of the queues too. A new contract test
  (`tests/contract/test_command_reads.py`) dispatches every command the gateway of the Hermes at hand knows, plain,
  with all of them allowed and both queues seeded, records what they open with candidates as for a message, and fails
  on a file the look does not name, a folder it does not sweep, a lock it does not ask, and a FIFO it does not name;
  it does not run `/restart`, `/update`, `/debug` and four commands that reach the network ("Not covered").
- **Hermes' own state in a member's home is bounded like `SOUL.md`.** Hermes reads files it keeps for itself whole
  while it prepares and runs a member's routed turn, without looking at what they are: `.managed`, the models.dev
  registry (`models_dev_cache.json`, read behind an existence check, so 4.2.5's contract test did not see it), the
  plugins' install record, the JSON under `cache/` (prompt-cache routes, endpoint probes, image token costs, the live
  plugin catalog; on 0.23.2 the tool discovery cache) and the desktop launcher's state under `bot-desktop/`. A FIFO
  at any of them held the turn while the check passed (executed on main, 1.0.6 and 0.23.2), and a link to `/dev/zero`
  ran the turn out of memory (main). Each is bounded in kind, size and link, never parsed: the models.dev registry and
  the plugin catalog up to 16 MiB each (3.2 to 7.1 MB and 6.5 MB in the homes of a gateway in use; Hermes refuses a
  catalog download beyond 16 MiB), every other `*.json` at the top of the home, every other file in `cache/` (logs
  Hermes appends to aside; on 0.23.2 it reads a failed install's marker there) and the named files up to 1 MiB (at
  most 359 KB there), all of them within the 32 MiB Hermes may read whole together. Since Hermes opens files there by
  names that change with the release, for reading and for writing (a FIFO holds a writer too: the logs of a member's
  turn), any entry at the top of the home, in `cache/`, `cache/scratch/`, `bot-desktop/`, `logs/` or beside the shared
  metrics database that is a FIFO or a device, or a link into `/proc`, `/sys` or `/dev`, is a finding whatever its
  name (a socket is not: an open of one fails at once). Hermes opens such files by their names, which a gateway that
  may search a folder and not list it can do: the top of the home, its YAML folders and these folders must be ones the
  check can list (the independent review of this release, executed on main without root's rights: a FIFO in a
  `cache/` of mode 0311 passed and held the turn). The contract test now records, besides every file Hermes opens for
  reading, every file it opens for writing by its name and every place it asks about first (`os.stat`, `os.lstat`,
  `os.access`), puts a candidate there and runs the turn again until no new place shows, and it runs the turn against
  a stand-in for the model; a file a later Hermes opens in such a turn fails it, and the look must name a FIFO, a link
  to `/dev/zero` and an oversized file at every file it found, and every folder holding one that it cannot list. The
  runtime hook's signature carries the kind of every entry of those folders (a FIFO put there is seen by the next
  message; Hermes rewriting its caches costs no new check); a file grown in place is seen within the check's 10 s, as
  before. Not so for `sessions/`, whose request dumps grow with the use of the profile *(second review)*: listed at
  every member's message, 10 000 of them cost a message 30 to 36 ms (4.2.5: 0.4 ms), and beside one thread of CPU work
  in the gateway each entry listed waits for the interpreter lock (6.9 s a message, measured on two cores). The
  signature now takes that folder's own kind and mode and the kind of its legacy index: 0.4 ms a message with none,
  10 000 or 100 000 dumps; a FIFO put among them is named by the next check, at most 10 s later. The sweep takes a
  regular file and a folder from the listing without a call of its own (42 us an entry before, 3.4 s a check with
  100 000 dumps; now 74 ms), and resolves the path of each folder with regular files once.
- **What one YAML scalar costs is bounded.** Hermes' loader reads a YAML 1.1 base-60 integer (`1:00:00:...`) part by
  part with a growing base, in time that grows with the square of its parts: 524 313 bytes in `status_phrases.yaml`
  cost every routed turn 3.8 to 8.5 s (main, 1.0.6, 0.23.2), within every bound of 4.2.5. Of 33 forms measured
  against Hermes' loader and ruamel's pure parser (ints in every base, floats, base-60 floats, timestamps, binary,
  long keys, merge keys, anchors, tags, plain, quoted and block scalars, comments), only that one, plain or with an
  explicit `!!int` tag in any style, grows faster than its size. A plain scalar of digits and colons with more than 64
  parts is a finding wherever the look parses YAML, and so is any tagged scalar with as many colons (the constructor
  reads each part with Python's `int()`, which takes spaces, a sign and every Unicode digit: the independent review of
  this release passed such forms through the first build); the plugin's own readers hand none to Hermes' loader. A
  contract test
  times each form of the measured family at 15 KiB and 120 KiB where the look passes both, with Hermes' loader and
  with the pure parser alone, and fails where the time grows more than 22 times (linear: 8); each size is the shortest
  of five loads taken in turns, and a form over the bound is measured once more (the class review saw one slow run of
  the larger size under load fail a linear form at the first build's 7.5 KiB).
- **What the YAML Hermes loads in every routed turn costs together is bounded.** Hermes' loader takes about 16 us a
  value with its C parser and 44 us with its pure one, and loads `config.yaml`, the status phrases, the language
  overlay and the skin of a member's home in every routed turn: each file within the bound of one document (100 000
  values) cost a turn 1.6 to 4.4 s, and `status_phrases/` holds as many files as the bytes allow. Together they may
  hold 20 000 values now (at most 0.3 s with the C parser, 0.9 s with the pure one; the homes of a gateway in use held
  at most about 600). A file Hermes' loader reads to an error (a list without its closing bracket) counts with what it
  read until then, which Hermes reads in every turn before it fails (the independent review: ten such files passed,
  counted 0 and cost a turn 45 s more). That YAML may hold 128 KiB together (the homes held at most 12 KB): Hermes'
  loader reads a file that fails twice, and comments cost bytes without values.
- **What a member profile's `config.yaml` costs a turn is bounded.** Hermes loads it several times in a routed turn and
  copies it at every load: 2 000 values more in `model.extra_body`, an allowed key, took a turn 8 s more and the check
  2.6 s (main; 5 000: 13 s and 4.5 s). The file may hold 1 000 values (member profiles in use: 163 to 457), and any
  `extra_body` 64 values (Hermes adds it to every model call; real profiles set a few provider options there).
- **Keys of one hash are bounded.** Python's hash of a number is not salted: every multiple of 2^61 - 1 hashes to 0,
  and a dict of such keys is built in time that grows with the square of its keys (ruamel checks each key against those
  before it; Hermes copies the configuration at every load). 9 943 of them in `model.extra_body` held every member's
  turn beyond 150 s and the check 192 s (the independent review, main). Keys Hermes reads as numbers (in any base,
  base-60 too) are counted by hash in each YAML document, also where an alias merges or repeats them and across an
  `!!omap`, and keys that are collections or aliases: more than 64 of one hash is a finding, named as such.
- **Text Hermes builds from YAML is bounded.** Hermes' readers build text from what they load: the status phrases of
  a turn `str()` each item, the language overlay makes a key for each leaf from the keys above it. An alias is one
  value there and its anchor's whole text (the independent review, third round, at Hermes' readers on main: 12 000
  aliases of an 82 KB text took the phrases 3.8 s and 959 MB; a 20 000-character key repeated down 64 levels of
  `locales/en.yaml` gave each leaf a key of 1.28 MB, 4 000 leaves more than 4 GB). A YAML document may grow to 1 MiB
  of text with its aliases written out, and the keys along one path may hold 1 KiB.
- **What a `.env` grows to is bounded.** Hermes fills in `${NAME}` in each value of a profile's `.env` and `.op.env`
  from the lines before it, each time it reads the file, also when the check asks Hermes about the home: 2 498 bytes
  whose lines each named the one before ten times grew to 10^9 characters, took the check 16 to 21 s and 1.2 GB, and
  one line more ended it out of memory (the independent review, fourth round, main). The look bounds what the values
  grow to without building them (256 KiB a value, 1 MiB together; a name the file does not set counted as 32 KiB),
  reading the file with Hermes' own decoder and parser (a quoted value over two lines, a NUL dropped and UTF-16 hid
  such a chain from a reading line by line, the fifth round; two more names outside Hermes' published plugin API,
  `hermes_cli.dotenv_parser.decode_dotenv_bytes` and `parse_dotenv_text`, the README lists them: twenty now), and
  `config.yaml`, whose references Hermes fills in
  from them at every load, may hold 16 references, each counted where an alias repeats it (homes in use: no reference
  in a `.env`, at most 2 in a `config.yaml`).
- **What a `.env` costs to fill in is bounded by its lines** *(class review)*. Hermes fills in each line that carries
  a value from a copy of the environment and of every name set before it, so its reading takes time that grows with
  the lines times the names, an empty value too: 19 349 names with empty values (128 KiB, no reference) passed the look
  and took the check 138 s and a member's turn 281 s more (executed on main); a second look at this answer passed 1 024
  names over 177 249 lines (6.4 s a reading). `.env` and `.op.env` may hold 1 024 lines with a value together (a name
  set again counts again; Hermes knows 333 names, its `.env.example` sets 225; at 1 024 one reading took 14 ms on two
  cores, at 4 096 295 ms), and 16 384 lines each, counted before the look parses the file as Hermes' parser ends
  lines: at CR LF, at LF and at CR, a last line without an end too, and no other character (the second review passed
  500 000 bare names in a mebibyte of CR lines, counted as LF bytes: the check took 158.6 s, a member's turn 148.9 s,
  the look itself 5 to 12 s; it names that file now in 4 ms, and the largest `.env` it passes costs its own reading
  0.26 s on two cores). A contract test fills in the largest `.env` the look passes, of distinct names and of ten names
  again and again, with Hermes' reader in at most 0.1 s, and one checks, for every character that can end a line, in
  UTF-8 and UTF-16, that a file Hermes' parser reads as more lines than the bound is named.
- **What a text of the language overlay grows to is bounded** *(class review)*. Hermes fills in the texts of
  `locales/<lang>.yaml` with `str.format` and catches no `MemoryError`: `{minutes:>1000000000}` made the progress
  notice of a long turn 1 GB, 4 * 10^9 ended the process (executed on main). Of the 97 calls of `format` and
  `format_map` on main whose template is no literal, this is the only one whose template comes from a home's file.
  Hermes also fills one text into another (the busy notice: a tool's line, its wrap, the notice), so a second look at
  this answer made 24 characters 1.18 * 10^9 with two texts of 7 000 fields each. A field asking for a width or
  precision above 64 (Hermes' own locales ask for 9 at most), or for one taken from another field, a text of more than
  12 fields or more than 4 096 characters (Hermes' own: 7 and 1 110 at most) is a finding; the busy notice's texts at
  those bounds, filled into each other, stay under 32 MiB (contract test).
- **The check itself is bounded in time.** The look's own count of key hashes replayed every key of an anchor at each
  of its aliases, also of an anchor of an earlier document, and counted a file's values only after the file: 127 KB at
  the top of a member's home took the look 515 s before it named the file (4.2.5: 1.2 s; the class review, executed on
  main). An anchor now counts in its own document only (as Hermes' composer reads it), an alias adds its anchor's key
  hashes once per hash and only after its values passed the bound of one document, and the count of a file stops
  after the document where the YAML passes the values the look lets Hermes load (the plugin's own readers, which ask
  without a bound, stop after one document's bound: Hermes' loader reads one document); a key hash costs the same at
  any depth of anchored collections (a second look at this answer: 97 levels made 12 KB cost the look 1.77 s). Unit
  and contract tests hold the look's time at each form within four times its time for a plain list of the same size. It reads all YAML of the home
  with both parsers before members' messages:
  good copies of many documents took it 106 s (the review). The YAML it reads may hold 512 KiB (4 MiB before; homes in
  use held 43 to 139 KB) and 25 000 values together (homes in use: 2 700 to 7 900); within one check it is read once,
  not twice; and the runtime hook stamps a check when it is done, so one that took longer than its reuse of 10 s is
  reused like any other (stamped before it, it was never reused).

### Changed

- **The withdrawal's timer reads a member's `config.yaml` as 4.2.5 did** *(class review)*: up to 1 MiB and 100 000
  values with its aliases written out, the bounds of its own read. The first build gave it the bounds of what a
  member's turn may load (128 KiB, 20 000 values, 1 000 in `config.yaml`): a member's `config.yaml` of 130 KiB then
  counted as a lost second line and the timer withdrew the server, although Hermes reads the file and the plugin's copy
  there; the check refuses such a profile, and that refusal holds members out. What Hermes' reader builds in more than
  linear time (a number of many colons, keys of one hash, text that grows with its aliases) counts as a file it cannot
  read, for the timer as for the check, and so does a `config.yaml` under a write lease of another process (Hermes'
  reader would wait 45 s for it at every interval).

### Fixed

- **The preview judges `config.yaml` as the plugin will write it, by the look's bounds** *(class review)*. `plan`,
  the preview of `/policy` and the choice of a member profile judged the file on disk by the look and the prepared file
  only by the allowlist: with 480 skills the preview passed, the file the apply wrote held 1 037 values (the plugin
  names each skill twice), and the apply's check after the write refused the profile (executed on main). The preview
  now judges the prepared file in place of the one on disk and says that the plugin's own lists made it so.
- **The dry run judges a profile as the apply's check of the written file will** (point 3). `plan`, the preview of
  `/policy` and the choice of a member profile dropped a left-core feature that the profile's Discord row names, also
  where Hermes counts the profile as using it for a second reason (a Spotify login in `auth.json`), and so passed a
  profile the apply then kept out. Hermes gives no reasons with its answer and reads the home's files only, so it is
  now asked about a stand-in home whose `config.yaml` is the file the apply would write and whose other entries are
  links to the home's: the feature stays a finding exactly where the apply's check names it.
- **Findings name their cause** (point 4). A member profile's `config.yaml` with two keys of one mapping that read as one
  text is named as such; 4.2.5 said the file was missing or could not be read and added that the plugin was not in
  `plugins.enabled`, while Hermes reads the file and the plugin is enabled. A name of `.env` or `.op.env` that is not
  on the plugin's list now names the entry that allows it (`env:<NAME>` in `member_profile_keys`), such as
  `OP_SERVICE_ACCOUNT_TOKEN` in `.op.env` (Hermes' 1Password path). Hermes parses one copy of `config.yaml`, its
  newest good one under `backups/config/`, and no other (0.23.2, 1.0.6 and main): the look bounds the good copies
  only, so a broken `corrupt` or `pre-setup` copy no longer fails a profile, and a good copy beyond a bound is named
  with the remedy to remove it instead of rewriting a file Hermes wrote.
- **An action says what the run did** (point 8). Since 4.2.5 a member profile whose write fails leaves the run going
  without the route into it: `/policy` → Activate said "Hermes' configuration has the routes of this server" all the
  same, and Apply configuration said "written" without the problems. Activate says now that the routes are not written
  yet and what to do, and Apply configuration names what was not done.
- **A refusal after the member profiles are written says so** (point 9). A key of the default profile set in two places,
  a run that would open Hermes' allowlist and a new route into a profile that fails its check refuse after the member
  profiles were written (their writes only narrow); the refusal names the member profiles written before.
- **A write of Hermes' that raises after it replaced the file keeps the ledger's claim** (point 10). Hermes' writer
  copies the file in place where a rename cannot be used (another device, a busy file) and its cleanup can raise after
  that (`utils/files.py:_copy_fallback`, 0.23.2, 1.0.6 and main); the apply then dropped its claim to what was on
  disk, which `release` would not have given back. The claim is dropped now only where the file is as it was.
- **4.2.5's note on keys that read as one was narrower than the code** (point 6): besides the default profile's own
  readers, the runtime hooks' readers of a profile's own Discord row (the history tool, whether an answer is held
  back) take such a file as before; without effect, since the check fails such a member profile and its turns are
  refused.

### Not covered

- `SOUL.md` as a link to a small regular file outside the home passes the look, and its text reaches members' system
  prompt (executed on main). Whoever can write the home can also change the plugin's copy there, which runs with the
  gateway's rights, so this reaches nothing new under the model the check documents.
- A file that changes between the look and Hermes' own read, and turns with tool calls, compaction or titles: not
  recorded by the contract tests, which dispatch two plain messages (the second a reply to the bot).
- A lock of `runtime/active_sessions.lock` another process takes between the runtime hook's question (at every
  member's message) and the gateway's own claim a moment later, and a lease taken after the check (seen at the next
  check, at most 10 s later), hold the gateway until let go (a lease: 45 s at a time). The lock has no time limit in
  Hermes, on its event loop; the plugin cannot add one *(class review)*. A read lease, which holds Hermes' writes and not
  its reads, is not looked at. A lock left by a process that ended, under the pid the gateway has now, reads as the
  gateway's own (the kernel's list names the pid that took a lock); where the list names no holder, the first
  member's message waits 30 s before the lock is named, else 5 s; a process that keeps the lock less than 5 s at a
  time, and lets it go between, is not named, and each of the gateway's claims waits for it as long *(second review)*.
  A device bind-mounted over a file of a swept folder reads as the file the listing names (it needs the right to
  mount, which reaches anything). Where a file system reports another device to `stat` than the kernel's list of
  locks (btrfs subvolumes may; not run here), no holder is found and the gateway's own holds count by time (30 s).
- Commands an operator lets members run that the contract test does not run (`/restart`, `/update`, `/debug`, whose
  `upload` reads the profile's logs whole and sends them to a paste service, `/billing`, `/topup`, `/login`, `/moa`),
  the lock `/curator pin` and `unpin` take without a time limit on the curator's thread (`skills/.usage.json.lock`),
  and commands that change the member profile for every member: `/footer`, `/reasoning <level> --global` and
  `/sethome` write keys the check refuses (one member's command then refuses them all until the operator takes the key
  out), `/pause` writes `ESTOP`, `/memory approve|reject` and `/skills approve|reject` apply or drop what waits in
  the approval queues, and `/autoprune`, `/busy`, `/memory approval`, `/model ... --global`, `/personality`,
  `/reasoning show|hide` and `/verbose` change its settings (recorded on main, 1.0.6 and 0.23.2). The contract test
  runs each command without arguments; the forms with arguments were recorded once, by hand, and opened the same
  files. The README says to let members run none of these *(second review)*.
- Under CPU load in the gateway's process each entry the check lists waits for Python's interpreter lock (beside one
  thread of CPU work: 10 000 entries in 6.3 s, measured; an independent look measured a check of 100 000 request dumps
  at 0.09 s alone and 46.6 s beside one thread of CPU work), so a check of a home with many request dumps takes
  seconds to minutes there, at every check (every 10 s while members write, and once for each message that arrives
  while no result is held: checks run side by side); the signature at each message lists none of them. A check in a
  process of its own would not wait so; not built *(second review)*.
- What Hermes reads only under a condition the contract tests do not bring about: an attachment whose content it
  keeps already (`cache/documents/native-inputs/`, not walked: it grows with every attachment), the media folders of
  `cache/` (new names, read back by Hermes itself), a file system other than `/proc`, `/sys` and `/dev` whose files
  look regular and read without end (a FUSE mount a link leads into), and Hermes' housekeeping of a served profile on
  its own thread (the curator, the session database's upkeep, the plugin update checks under
  `cache/plugin-update-locks/` and `git` in `plugins/<name>/`) *(class review)*.

### For operators: what you see after the update

After the update, and before the restart, check each member profile with the installed version (`hermes
ctx-discord-policy check-profile <profile>`) and fix what it finds, then check again until it passes. Then restart the
gateway, then apply once, as after every update. A member profile that passed under 4.2.5 fails only where an entry at
the top of its home, in `cache/`, `cache/scratch/`, `bot-desktop/`, `logs/`, `telemetry/shared_metrics/`, `runtime/`,
`state/`, `backups/config/`, `sessions/`, `pending_messages/`, `rate_limits/`, `cron/`, `memories/`, `pending/memory/`,
`pending/skills/`, `pastes/` or `proxy/` is a FIFO, a device or a link into
`/proc`, `/sys` or `/dev`, where one of those folders or a YAML folder of the home cannot be listed by the gateway's
user, where those folders hold more than a million entries together (request dumps Hermes keeps in `sessions/`
without `sessions.auto_prune`), where a process other than the gateway has kept the lock of
`runtime/active_sessions.lock` for 5 s (30 s where the kernel's list of locks names no holder) or holds a lease on a
file Hermes reads, where a
file of Hermes' own state is beyond its bound (`models_dev_cache.json` or `cache/plugin-catalog.json` above 16 MiB,
`.managed`, the install record, the launcher's files, the gateway's registry of active sessions, its index of sent
messages, `log_hash_salt`, `ESTOP`, `cache/left-core-notices.jsonl`, a file of `pending_messages/`, the files the
commands an operator may allow read (`cron/suggestions.json`, the memory files, a record of `pending/memory/` or
`pending/skills/`, the egress proxy's pid and mappings, `pastes/pending.json`), another `*.json`
at the top of the home or another file in `cache/` above 1 MiB), where its `.env` and `.op.env` hold more than 1 024
lines with a value together (or one of them more than 16 384 lines, ended at CR LF, LF or CR), where a text of its language overlay asks for a
format width above 64 or holds more than 12 fields or 4 096 characters, where a YAML file holds a number of more than 64 parts
separated by colons or more than 64 keys of one hash, where a YAML file grows beyond 1 MiB of text with its aliases
written out or holds keys of more than 1 KiB along one path, where a value of its `.env` or `.op.env` grows beyond
256 KiB with its `${...}` references filled in (1 MiB together) or its `config.yaml` holds more than 16 such
references, where its `config.yaml` holds more than 1 000 values or an
`extra_body` more than 64, where `config.yaml` and the YAML Hermes loads in every routed turn hold more than 20 000
values or 128 KiB together, or where all YAML the check reads holds more than 512 KiB or 25 000 values; each finding
names the file, folder or key. A copy of `config.yaml` Hermes never loads no longer fails a profile. The preview
(`plan`, `/policy`, the choice of a member profile) now fails a profile whose `config.yaml`, as the plugin would write
it, holds more than 1 000 values (about 450 skills), which the apply's check of the written file refused before too.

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
