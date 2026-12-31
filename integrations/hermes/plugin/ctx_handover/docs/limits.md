# Limits

[← ctx_handover](../README.md)

Everything this version does not do, or does only partly. Words such as *dialer*, *bundle* or *gate* are explained in the [Reference](reference.md#words-used-in-these-docs).

- **Which connections work online.** The device that starts a handover (the *dialer*, usually the laptop) talks
  to the other gateway's dashboard over HTTP(S) with a credential this plugin can hold:
  - a gateway or `hermes serve` that runs with a fixed dashboard token (`HERMES_DASHBOARD_SESSION_TOKEN`) —
    gate mode `session_token` (default) or `bearer`;
  - a `hermes serve` / standalone dashboard with the Basic login provider — gate mode `basic_login`
    (user name and password; not the gateway *Webapp*, which accepts only native-app sign-ins there — use its
    session token instead);
  - a reverse proxy in front of either, with extra headers of its own (`peer_extra_headers`).

  **Gateways that Hermes Desktop reaches only through an SSH tunnel, an OAuth/Nous sign-in or Hermes Cloud have no
  credential a plugin can hold. For them this version offers the bundle path only** (`/handover export` → copy the
  file → `/handover import`). A Desktop-side conductor that uses Desktop's own connections is planned, not built.
- The laptop always dials the server (works behind NAT). A gateway that nobody can dial (a home machine behind NAT
  while the laptop sleeps) is reached by bundle only.
- **Not moved:** running processes, subagents/delegations and cron jobs. The note on the other side names them,
  with the command to pause a cron job that is still attached to the old session.
- Two copies that both went on are never merged.
- After a pull, the target learns of a reclaim on the source only while the job runs; after it finished,
  `/handover status` on the target does not show it. A `reclaim` after a finished handover makes two independent
  copies: a reachable target of a push is told; after a pull, or when the target cannot be reached, the copy there
  stays active and is not told — the `reclaim` output says so.
- No Desktop UI of its own yet: everything runs through `/handover …` in any Hermes chat (CLI, TUI, Desktop) and
  `hermes handover …` in a terminal.
- Workspaces of remote terminal backends (docker, ssh, modal …) are not sources; the plugin moves files of the
  machine the gateway runs on.
- **Long tool results named by another home's path.** With a remote terminal backend Hermes names a session's side
  files by their path inside the sandbox, and a session that came from one machine and moves on to a third still names
  the first one's paths. The plugin finds such a file by its name where the name is unique. A long tool result
  (`cache/spillover`) is named after the provider's call id, which some providers count from 0 in every conversation;
  it stays behind then and is listed under "Not transferred". When both homes have the same path, the plugin cannot
  tell and takes the file that lies there.
- Screenshots' element lists (`cache/computer_use`), live logs of subagents and documents a chat platform delivered
  (`cache/documents`, except images Hermes keeps for replay) stay behind.
- What the agent did on another computer (the `device` of a tool call, Hermes v1.0.0 and later: your own computer
  through Desktop, or an SSH machine) stays there; the note does not list those files.
- The stored full text of long web pages (`cache/web`) stays behind: Hermes answers later requests for the same address
  from that folder, so another machine may not write there. The part of the page the agent saw is in the conversation.
- A session you put into a project of the Hermes sidebar by hand (v1.0.0 and later) is sorted by its folder on the
  other machine: the project's id means nothing there.
- Files the agent wrote through other tools than `write_file`, `patch` and `terminal` (inside `execute_code`, or
  `apply_patch` of the Codex runtime) are found only where the project folder travels or a later call names them.
- Images attached before the handover replay only when their absolute path is identical on the other machine.
- `git` 2.38 or newer is needed on both sides for repositories (`/handover doctor` checks it).
- Hermes 0.22.6 or newer. Tested on Linux; the macOS and Windows code paths exist but have no end-to-end runs yet.
- On Hermes v0.23.3 and later the plugin reaches sessions through Hermes' storage interface (before that, through the
  `SessionDB` class); suites run in CI against one Hermes version of each kind, and every day against Hermes' latest
  release and its main branch. Two things differ there, because the
  interface offers no public way to do them as before:
  - A `/handover reclaim` removes the blocked attempts from the session history by Hermes' own turn rule. When the
    first blocked attempt came right after a message of yours that never got an answer, Hermes counts both as one
    turn, and removing the attempt would remove your message too: the attempts then stay in the history, the
    `reclaim` output says so and lists their typed text as withheld, as it does for attempts a compaction moved
    out of reach.
  - An import that fails or is cancelled removes the sessions it created through the store's delete; Hermes'
    `on_session_delete` hook for other plugins and its transcript-file clean-up do not run for them (they sit in
    Hermes' private session-retention module). Those sessions were hidden and never resumed, so no transcript file
    or plugin state refers to them.
- A message typed into the paused source while a long transfer runs is not answered there: its turn waits at most
  30 minutes for the session (then Hermes reports it as not processed) and otherwise meets the lock. When the chat
  stored the message on submit (TUI and Desktop do), it travels along as the session's last message, and the note
  on the other side says it is waiting there.
- Under `plugins.isolation: host` Hermes runs this plugin in its plugin host, and the ctx_handover routes are
  reachable only through `hermes serve`: `hermes serve` forwards the ctx_handover routes there (each request and
  answer buffered; in the Hermes source this was built against, a forwarded request gets 504 after 60 s), and the
  gateway's own listener does not serve them — other devices use the `hermes serve` address. Run end to end under
  `host`: a paired device pulling a session from such a gateway through its `hermes serve` address (four of five lab
  runs; the fifth, right after `hermes serve` had restarted, was refused as `listener_missing`, cause not
  established), and `take` started on such a gateway. **Not verified** under `host`: pushes and offers to such a
  gateway, `--continue` there, and `to`, `export` or `import` started there — `in_process` (the default isolation)
  is the verified setup for these. `/handover doctor` lists the same. A gateway under `host` also has no
  `hermes handover` CLI (use the slash form) and no progress notice (`/handover status` shows progress), and Hermes
  buffers request bodies before this plugin's size limit applies.
- **Continuation and approvals.** A continuation (`--continue`, `allow_remote_continue`) never starts while
  approvals are off — `approvals.mode: off`, an approving `approvals.single_query_mode`, or a gateway running with
  `--yolo`/`HERMES_YOLO_MODE` — as far as the process that starts it can tell. The turn runs in the gateway. Inside
  it (`/handover` in its chats, routes on its own listener, its plugin host) the plugin sees all of that. A separate
  `hermes serve` or `hermes dashboard` serving the routes, and `hermes handover take|import --continue` in a
  terminal, read the config and identify the gateway through Hermes' own records; where they can identify the
  gateway they see the gateway's command line (its `--yolo`) but not its environment: a gateway given
  `HERMES_YOLO_MODE` only in its environment (for instance in a service unit) is not seen there, and the
  continuation is not refused — it starts, and the process that starts it logs a warning that approvals were not
  checked; leave `allow_remote_continue` off on such a gateway. Where they cannot identify the gateway — it runs in
  another container or PID namespace (Hermes' own `docker-compose.yml` runs gateway and dashboard as separate
  containers), or Hermes' gateway status cannot be read — no continuation starts (a `--yolo` in that gateway's own
  runtime record still counts as approvals off): the final message says why and names the command that starts the
  turn there by hand, `hermes chat --resume <id>` (or open the session there and send a message). `/handover
  doctor` says per process what it could check ("not checked" where it could not, and whether a continuation
  started there is refused).
- **Secret names are matched broadly, on purpose.** The secrets list counts wherever a name lies, also inside a project:
  a folder named like a secret file (`credentials`, for instance a Go package of that name) and every credential folder
  name (`.ssh`, `.aws`, `.gnupg`, `.kube`, `.docker`, `.azure` and the others of `policy.SOURCE_DENY_DIRS`) with
  everything below it. In a workspace without git such a folder stays here as a whole, and you learn it from the final
  message ("Secrets left out") and the note, not from the summary before the handover. In a git workspace a folder named
  like a secret file travels like any other, and the tracked files below a credential folder name are listed before the
  handover ("Tracked files on the secrets list", see **Unredacted**). To send such a folder anyway, name it with
  `--include-secret <path>` — below a credential folder name each file as well. A folder that only the running Hermes
  lists counts below your home and below a Hermes home, and nowhere else: `~/.codex`, when it is on that list, stays
  here with everything in it, a project in it too; the `.codex` of a project travels.
- **A link counts by where it leads.** A credential folder of your home (`~/.aws`), a folder or a file in one
  (`~/.ssh/config.d`, `~/.config/gh/hosts.yml`) and a secret file at the top of your home or in `~/.config` (`~/.netrc`)
  can be links. What they lead to stays here and is named, in a project with git and in one without, and
  `--include-secret` releases it file by file. A project that lies where such a folder leads stays here as a whole; the
  plugin asks before it hands the session over without it. The same goes for a credential file or folder of a Hermes
  home that is a link, and for a file in such a folder; nothing releases those. A folder in one that is a link itself
  (`mcp-tokens/x`) does not count. You can name such a file by the link or by where it lies. A credential folder that is
  a link to your home, or to a folder above it, is read there: files the conversation read, and those of a project
  without git, stay here then, ordinary ones too, and so do the session files of a Hermes home there. When there is more
  than the check compares (see below), that goes for every file the plugin reads itself, wherever it lies, the session
  files, too, and the first message of the handover names the link. The summary before the handover does not count those
  of a project without git; the final message names them. `--include-secret` releases them file by file (naming the
  folder is not enough), unless the link lies in a Hermes home. A git project travels, but for new and changed files
  with a second name (hard link). For a credential folder of a Hermes home, a link to a Hermes home or above it is the
  same. In short: while a credential folder such as `~/.kube` is a link to your home, a handover takes the conversation
  and git projects, and little else. Notes, downloads and folders without git stay here. To take them along, remove the
  link first. Remove the link, and what lies there counts by its own name, content and place. A folder in a credential
  folder that is such a link (`~/.ssh/x`) does not count. Three things travel all the same. What git has stored of such
  a file goes with the project: committed, stashed, or in the index when the file itself is gone; of a file git tracks,
  the version of the last commit travels and your changes stay. A folder in `~/.codex` that is a link
  (`~/.codex/skills/x`) says nothing about the project it leads to; a file in there that is one counts. And a link has
  to be seen: the plugin reads the credential folders of your home and of every Hermes profile to their end for links,
  with the folders that links in those of your home lead to, but only folders Hermes may read and whose path the system
  can open (4096 characters on Linux). With hundreds of thousands of files in there that can take a while the first time
  after the machine has started; the progress line says so and counts the folders, in a chat only while the files are
  packed. It says so between two folders, and a cancel while the files are packed is seen there, too: a single folder
  with very many files is read to its end first. Which file is which it asks for at most 4096 entries of these places,
  the top of your home and `~/.config` among them, and not more than eight levels deep (see **Unredacted**). When one of
  these folders is a link to your home or to a folder above it, what is there counts toward the 4096, too, once for each
  such link. When 4096 entries are not enough for all of these places, a file with a second name (hard link) that the
  check cannot compare stays here and the final message names it, an ordinary one, too; `--include-secret` releases it
  once all of Hermes' places were compared. When they are not enough, a changed file that git tracks travels, and the
  final message names it with a warning, unless a credential folder is a link to a home that was not read to its end:
  then it stays, too. The folders that links in your home's credential folders lead to, and those that only the running
  Hermes lists, are compared after that, with 4096 entries of their own and as many again for each further round of
  folders that was found past a bound. When these are not enough, a file with a second name of something in there that
  the check did not come to travels, and nothing names it, unless one of these folders is a link to a home that was not
  read to its end: then it stays. When you have such a link, let git ignore the file, or hand the session over with
  `--no-workspace`. Ignoring does not take back what git has stored: drop the stash entry (`git stash drop`) or unstage
  the file (`git rm --cached <path>`) first.
- **A pairing code is all a pairing needs.** Redeeming a code does not prove that the device holds the private key of
  the public key it registers: whoever has a valid, unused pairing code can pair a public key that is not theirs
  (public keys are no secret — every bundle names its exporter's). That pairing gets no access, because every later
  request must be signed with the private key of that key; but it replaces the earlier pairing of that key here: that
  device is unpaired here (it pairs again) and its open handovers here are aborted, unless a session is already
  prepared to leave or an arrival is already being committed here; those go on. Treat a pairing code like a password
  until it is used or expires (10 minutes by default).
- **Sessions from older Hermes builds.** Messages written before Hermes stamped message and tool-call identities
  get stable identities derived from the original rows during the transfer; the source session is not modified.
  If Hermes backfills those identities on the source while a handover is running, the target refuses the late
  changes (`verify_failed`) and the handover starts over from a fresh export when you start it again: the failed run
  ends before anything is committed and leaves the source session usable and unlocked — nothing is accepted
  silently.
- **Messages typed into a handed-over session.** While ctx_handover is loaded, every message sent in the
  handed-over session is withheld (no model call) and answered with a notice where the session continues.
  `/handover reclaim` removes these attempts from the end of the conversation and lists their text. Attempts that
  a context compaction moved into an earlier part of the session stay in its history, because Hermes allows no
  changes there; reclaim still lists their text and says how many remain.
- **Display after an undone message.** If a message that a compaction carried forward was later undone on the
  source, the target's chat display shows the earlier copy of that message again. What the model sees is
  identical on both sides; undone messages themselves are not transferred.
- **Pulling from a machine that goes quiet.** When a pull stops talking to the source for
  `participant_idle_timeout_min` (15 minutes by default), the source releases its locks and the session there is
  usable again; `/handover resume` locks it again and continues.
- **After a crash.** The plugin looks at unfinished handovers at its first use in a Hermes process and before each new
  handover. One whose process is known to be gone is taken over then. Where the plugin cannot tell (the new process runs
  in another container or PID namespace, as after `docker restart`, or on Windows or macOS) it must have been silent for
  60 seconds: when Hermes is back sooner, the handover waits for the next start, the next handover or your
  `/handover resume`. A
  handover that was still planning, or was just being prepared on the two machines, ends: the session here is unlocked
  and usable, and you start the handover again. One that was transferring is suspended; `/handover resume` continues
  it. One the other machine was already taking over is finished.
- **A git command that died mid-way.** A git process killed in the middle of a command in a destination
  repository (power loss, killed process) can leave `.git/index.lock` behind. The plugin never removes it (it may
  belong to another git process): the step that resumes the handover refuses that repository and the handover
  ends marked `needs_attention`. Remove the lock once no git process runs there, then hand over again.
- **What a handover takes away in a folder that is already there.** A project that returns to its folder, or a later
  handover into the same folder, deletes a file there only when the other machine deleted it. Everything the other
  machine still has and did not send stays here as it was: too large, held back as a possible secret, ignored there, no
  regular file, unreadable, inside a repository of its own, hidden from git, in a stash entry that was held back,
  changed while it was read. The final
  message and `/handover status` name it ("kept here, the other machine did not send it"); the newer content is only on
  the other machine. In detail:
  - *Repositories.* Uncommitted and staged changes of a tracked file stay when the other machine held back its changes
    to that file. A file it took out of the repository and kept (`git rm --cached`) stays as an untracked one; the
    repository then counts as changed here until you ignore, commit or delete that file, and a later handover into it
    goes to a new folder. Branches, tags and stash entries are never deleted.
  - *What never arrived there.* A repository with one name that is not valid on the other machine (a control character;
    on Windows `<>:"|?*`, `aux.txt` and others) arrives without any of its files: only the history, and the note to the
    agent says so. When it comes back it goes to a new folder, also when somebody checked it out or committed there
    meanwhile. This machine knows it from the answer the other one gave when it received the project, whichever versions
    ran then. Where that answer is missing (the project reaches this machine by way of a third one that does not know it
    either), such a name in the repository here is enough for a new folder as soon as a file is missing. Without git only that
    file is missing there; it stays here and is named ("its name may not have been accepted there"), also when it was
    really deleted there. So does a link that leads through such a link, and a file whose name comes back in another
    Unicode form (then both are here).
  - *Upper and lower case.* Of two names that differ only in case, or a file `build` and a folder `Build`, the other
    machine may have had only one: a repository in which one of them changed or is missing goes to a new folder. Without
    git both stay when one is missing, and the project goes to a new folder when one of them changed and the other did
    not come back. Without git, two such folders become one there; their files come back in that one and stay here in the
    other too.
  - *One folder handed over more than once.* When its copy there has changes, the next one lands beside it. Each copy is
    compared with what went into it. The one that does not fit what lies here now goes to a new folder. The other machine
    also says whether its folder is the one that got the project, or that it came from. When somebody put another copy or
    a new clone in its place, the project goes to a new folder, and the final message says why. The same when it cannot
    say: after its ledger came back from a backup or its folder was made anew from one, after a handover of the same
    folder by another way (a handover file between two online ones), and once for each project that 0.1.9 or older handed
    over there before the update. A folder whose files were put back in place, from a backup or with git, is still the
    same one: what is missing in it then counts as deleted. It goes by the number of the folder: its file system, its inode, and the generation of
    that inode or the time the folder was made. A file system that does not tell an id of its own (some network and
    FUSE file systems, xfs before Linux 6.9, macOS) counts by its device number: when a new mount or a restart changes
    it, the next handover goes to a new folder. A file
    system that has neither a generation nor that time and gives a new folder the number of a deleted one hides the
    change; then what the new folder lacks counts as deleted. A handover file names its folder too, also from a machine
    that is not paired, and one that was packed before what is here already goes to a new folder. Which of two files is
    the earlier one says the clock of the machine that wrote them: when it was set back between the two and the later
    file is imported first, the earlier one puts its older state in place. A repository that lies
    at the destination without any record of a handover, has the same history and no uncommitted changes is updated in
    place: what goes there is in its last commit. 0.1.8 and older say nothing of this: what comes from there is taken for the copy that went there.
    Before anything moves only the path is known, so a later copy with other content is always enough for a new folder.
  - *Names count, not contents.* A file renamed there is deleted here under its old name. When the new name does not
    travel (`.env`, an ignored folder), nothing arrives for it.
  - *No proof, no deletion.* A machine with 0.1.8 or older does not say what it still has; the plan names a machine with
    such a version ("has ctx_handover 0.1.8: …"). From a folder without git its
    lists of files not sent stand in, unless one is full (1000 names). In a repository only git's own record counts: an
    untracked file that was really deleted there stays here and is named ("… and did not say that it deleted it");
    delete it yourself. A file a commit there took out of the repository goes when it has no changes here, also when
    that machine still has it as an ignored file; the history keeps it. When that machine held back a stash entry, the
    message names the files with uncommitted changes that were replaced here. The same holds when the list cannot be
    read. A folder without git that 0.1.8 or older handed over goes to a new folder when a file in it was saved, moved or
    given other rights after the handover had begun: that version did not notice when an older one had travelled.
  - *A new folder* takes the project where the plugin cannot decide: a link or a repository of its own has the place of a
    folder with uncommitted files, or anything the place of a submodule that has files here; without git, a file has the
    place of a folder or the reverse; the folder of a database comes back where a file or a link is here; the other
    machine sends a version of a file, holds back other changes to it, and the file has uncommitted changes here; what arrives would
    replace changes here that were not handed over; the branch checked out there has other commits here.
  - *Held back in a folder without git.* What stayed here when the folder was packed (a `.env`, `node_modules`, a file
    over `max_file_mb`) is no change, whatever became of it since. It goes by the name, and the name of a folder stands
    for everything in it. The project still goes to a new folder, and the final message names the entry, when
    something lies here that was not there at the last handover, also of that kind (the first `.env`, `node_modules`
    after the first install; in a copy that arrived here all of it is new until the copy is handed back once); when the
    other machine sends something that has the place of such an entry or belongs into it, also with the same content (a
    `.env` released with `--include-secret`); and when 0.1.10 or older handed the folder over from here and held
    something back.
  - *A database and its log.* Some programs keep what they wrote last in a file beside the database: SQLite
    (`app.db-wal`, `app.db-journal`), DuckDB (`sales.duckdb.wal`), LevelDB, RocksDB and Pebble (`000003.log` in the
    folder that is the database). Most projects ignore these files, so they stay behind. When such a file lies here that
    the other machine does not have like that, also one that was written after the handover, and what comes back changes
    or deletes its database (or the reverse), the project goes to a new folder. The final message names both files, and
    the folder here stays as it is. An empty log or one that cannot be read counts too, because a program can be at work
    beside it. Only the journal of a SQLite transaction that is over changes nothing (`journal_mode` `TRUNCATE` and
    `PERSIST` leave one: empty, or with zeros where its header was).
    The same holds while a program here is at work with a SQLite database, also when all of its files travelled: it has
    the database open in WAL mode (`app.db-shm` lies beside `app.db-wal`), or it is in the middle of a transaction that
    has changed something (`app.db-journal`). What a crash left behind looks the same. On Linux the plugin also asks
    which locks other programs hold. That shows a SQLite database with `locking_mode=exclusive`, in every
    `journal_mode`, and a DuckDB, LevelDB or RocksDB database that is open. It also sees a database that only lies open,
    also when the program has not read from it yet. In a container without the capability `LEASE` (Docker does not give
    it) the system answers that last question only for files of the user Hermes runs as, and for nobody else's. Other
    systems do not say either: there the journal of a program with `locking_mode=exclusive` looks like one of a
    transaction that is over, and says nothing.
    And it holds when the other machine sent a SQLite database that cannot be read without the log it kept: in the
    middle of a transaction that had reached the database, or with a part of the log copied back, or when nothing there
    says how much of it was. That last one needs 0.1.12 on both machines, the others on the one the project comes back
    to.
    In a repository a database and its log travel together or not at all (since 0.1.16 on the machine that hands over).
    When git tracks one of them and it is held back, because git is told not to look at it or for its name, the other
    one is held back with it, and the final message names both; what the program wrote there since the last commit stays
    there. The same for a log whose database is held back (too large, for example). From 0.1.15 such a pair goes to a new
    folder here, and there the two do not fit each other. A machine with 0.1.14 or older does not say what it held back:
    from there the two can still arrive in place as a mixture, whatever version is here. Both machines have to be up to
    date. A log that git ignores still stays behind while its database travels.
    The plugin looks once more at the last step, when the old files have gone from their place and the new ones are not
    there yet, also when Hermes was stopped in between. The database goes first and comes last, so a program that opens
    it in that moment finds all of it or nothing (since 0.1.13; since 0.1.14 also when Hermes was stopped in that
    moment and starts again while the program is still at work). Two cases are not covered. When Hermes was stopped
    twice in such a moment and two programs work with two versions of one database, what the one whose version was away
    writes from then on is not kept. And a program that makes a new LevelDB database while the `CURRENT` file of the
    old one is away writes into files that still lie there: the new one cannot be read after that, and in a folder
    without git the old one may be gone too. The return ends with a message then. A program that has the old version
    open, or wrote to it until then, keeps it: the handover stops, everything here is as it was, and you start it
    again. A program that opens the database once the new version is there works with that one, and the return goes on.
    A program that makes a new database when it finds none may do that in this moment. (One you copy there by hand is
    not safe until Hermes has started again: when Hermes was stopped in that very moment, a log can lie there alone,
    and the first program that opens your copy reads it.) The new one stays then, and so it does when a later step
    fails, the return is taken back and a program has worked with the version that had arrived. The message names all
    files of the version from before: they are one database, keep them together. Where the system does not say who has
    a file open (see above), a program that opened the old version but reads it for the first time after the change
    puts its log beside the new one. What the plugin cannot see: where the system does not say who has a file open, a
    program that has a database open and keeps neither such a file beside it nor a lock at that moment; on Windows and
    macOS a program that has a DuckDB or LevelDB database open, or a SQLite database with `locking_mode=exclusive`,
    when all of its files travelled; and other programs whose files belong together (Berkeley DB, HSQLDB, the data
    folder of a database server) when only a part of them travels. And a database whose log stayed behind arrives
    without what is only in the log. So close the program that uses a database before you hand over, on either machine.
  - *Two folders of one handover, one in the other* (the conversation used `~/data` and `~/data/raw`): only one of them
    goes back to its place, the other one into a new folder. A repository goes first, then the folder the plan names
    first.
  - *Permissions.* A file that is replaced keeps the permissions it has here, and its owner when Hermes runs as root
    (not on Windows). Of those on the other machine only one thing travels: whether the file can be executed. A file
    that is new here gets the usual ones, also when only you could read it there.
  - *What counts as a change.* Without git a file counts as unchanged when its size and its modification time are. A
    program that keeps both while it changes the content (some tag editors) goes unnoticed, and the file is replaced.
  - *The way there again.* The machine that held a file back keeps its own version when the project comes the next time
    and the other machine still has the one from before ("kept here as this machine has it"). In a folder without git,
    and when both changed the file, the project goes to a new folder.
  - Without git, folders that are empty afterwards stay.
  - **A receiving machine with 0.1.8 or older deletes** what the sender does not send, whatever version the sender has.
    Update the machine that gets a project back first. Until then, hand back with `--no-workspace` and copy the files
    yourself when something in the project is on the secrets list, over `max_file_mb` or ignored only on this machine.
- **After an interrupted return** a file that holds something neither machine sent (you edited it since, or it never
  was part of the handover) is left alone and the rest goes back to what it was. When its version from before was not
  committed, or when it is a database, the handover ends marked `needs_attention` and the message says where that
  version lies. The same when you put something in the place of a folder since, a file or a link, wherever it leads: it
  stays, nothing is written through it, and the message asks you to move it away. Do not move or rename the project, or
  a folder in it, before Hermes has finished. The return stops when the project is not there: move it back and try
  again. In a folder without git it also stops when another folder has its name by now. It knows the folder by its
  inode and by the files of the return, so it cannot tell when all the other machine did was to delete files, nor when
  the return was prepared by 0.1.16 or older: then the files from before go into the new folder. The same when you
  deleted the project instead of moving it: the file system may give the inode to the next folder that is made, and
  that one counts as the project then. In a folder without git, a folder in the project that is gone is made anew for
  the files from before, and the message says where; what else was in it stays where you moved it. If you have made a
  new one of that name, they go into that one without a message; a database that lies there stays, and the message
  names the one from before. In both kinds of project a warning says so when a second name of a database may be in the
  folder you moved. The same mark, and nothing is changed, when you committed, checked out another branch or started a
  merge in the meantime. The staging folder of such a handover stays. `/handover gc --all` passes over it and names the
  files (the first 20; `--json` has all of them), `/handover gc --job <id>` refuses it while they are in there, and
  `/handover gc --job <id> --force` deletes them, or says which it could not delete.
- **What an undo takes back in a folder without git** is what it can show to be the file the return put there: the very
  same file, by its inode and, where the file system says it, by the time it was made, with what came in it. The log of
  a database also counts as a copy, beside the database that came with it or while that one has not followed yet (a
  disk that cannot give a file two names).
  Any other file stays, also one that holds the same: brought here from the other machine by yourself, replaced by a
  copy of itself (`cp -p`, a restored backup), or all of them when the project was copied as a whole. Where the return
  had replaced a file the undo stops then, and names yours and the one from before: move yours away and try again. When
  it is a database with a log of yours beside it (`app.db`, `app.db-wal`), the message names both: move both away. With
  only the database away the undo takes that log for one a program has begun with the version from before, puts that
  version beside it, keeps a copy, and names the log then. A project that was copied as a whole can need that a few
  times, one file after the other. Where there was none before the undo does not stop, except when that file belongs to
  a database that has to go back (`app.db-wal` beside `app.db`): it names it, and you move it away. Every other new one
  stays, a warning names it when it holds what came, and you can delete it.
  A file that cannot be read (its permissions, another owner) is not known to be the one that came either. Where the
  return had replaced a file the undo stops and names it: move it away, or make it readable where the message says that
  this is enough, then try again. A new one stays, with the rest of its database when it belongs to one, and a warning
  names it. Everything else goes back.
  Two things hold up all of it, because the undo cannot go on: a file that has to go to another disk, or to come back
  from there, and cannot be read (a backup, or the log of a database that was the same on both machines and goes along
  with its database), and a folder of the project or of the backups that Hermes may not read, change or enter, or one
  above them that it may not enter. The message names the one or the other: make the file readable, or correct the
  permissions of the folder, then try again. It names both when both can be the reason. Nothing is lost, and the next try
  goes on from there. When the folder is open again by the time the undo stops, nothing shows what it was: the message
  names the file and says to try again. When it says so at every try, another program has the file open, or a rule of
  the system keeps Hermes from it. A project that went to a new folder, a repository too, is named like that when a
  folder above it may not be entered, or the one it is in not be changed.
  When all is back and only a copy the handover had made for itself (`.notes.txt.ctxh-…`) cannot be deleted, the undo
  ends, and a warning names it.
  A folder that Hermes may not use can also hold up a handover while it puts the files there, or while it is dropped:
  one that was only prepared, or that Hermes was stopped in. When Hermes may read and enter the folder, and only not
  change it, the handover ends, and the session is free where it came from. A file from before that has to go back there
  needs you then: the handover is marked `needs_attention`, and says which folder it is and where the file lies.
  When Hermes may not read or enter the folder, the handover waits for it, and the session stays locked where it came
  from until the handover has ended. It waits too when the folder was closed for a moment only, and when Hermes was
  stopped within a move, so that one of the plugin's own names has to go from the folder first. What you can do:
  - Correct the permissions of the folder. A handover that the other machine sent ends within seconds then, as long as
    the Hermes that sends it is still running. Until then `/handover status` on the receiving machine names the folder.
    One that the receiving machine fetched itself tries again while it waits for the outcome (30 minutes,
    `stall_timeout_min`). After that run `/handover resume <job>` there. The next handover and the next start of Hermes
    on that machine do the same. For such a one status says on both machines only that it has not ended, and
    `/handover logs <job>` on the machine that fetched it names the folder.
  - When the folder cannot be corrected, run `/handover reclaim <session> --force` on the machine the session came from.
    It is free there at once. The handover itself stays open, with the files from before in the staging folder of the
    receiving machine, until the folder can be used again. `/handover cancel` and `/handover gc` do not end it earlier.
  - A handover you had cancelled before it put anything in place waits as well, and status names the folder. The machine
    that started it tries again before its next handover, when Hermes starts there, and with `/handover resume <job>`,
    and that unlocks the session. When that is the machine that sends, `/handover cancel <job> --force` ends it there at
    once, also with the folder closed.
  An undo of files that had all arrived is not tried again, and neither are files that could not be put in place and not
  be put back. The same goes for a handover that cannot read its own notes in the staging folder, or finds a damaged
  field in them (for the list of what it had put into a new folder see the next point), and for a file that seemed to
  be changed or could not be read because its folder was closed at that moment. The handover ends then, says which
  folder or file it was and where the files from before are, and needs you.
  What the handover had only prepared for a new folder (a hidden folder `.ctxh-…` beside its place) can stay when it is
  dropped while the folder it is in may not be changed or entered. The message says where it is. It says that too when
  something else holds the end of the handover up, or when the handover ends and needs you: until then, or until you
  delete it, a new folder that was taken back is under that name, or under `.ctxh-….gone` when its deletion had begun.
  While Hermes may not enter the folder it is in, nobody can look which it is: then the message names both, and says
  that it can be back at its place or beside it. While a handover waits because Hermes may not use a folder, the message
  can leave out a new folder that could not be put back. Two other things can stay without a word. A single prepared
  file (`.notes.txt.ctxh-…`) does when it is dropped while its folder may be read and not changed. And a new file of a
  return does when it cannot be read for a moment while the return is dropped or taken back. Delete them if you do not
  want them. In a repository that was there before, git works on the files and says itself what it could not do, and
  taking a return back there can still end with the error of the system.
  The undo reads what came before it takes it from its place, and once more when the files from before are back. A file
  somebody has changed in between is kept, also when its size and its time are the same, and so is one that cannot be
  read by then. The message says where it lies, at every try: move it away and try again.
  When the backup of a replaced file is gone the file that came stays, and a warning says that too. Two files cannot be
  told apart when they hold the same, have the same inode one after the other, and the file system does not say when
  they were made (some network disks): then a new one of yours counts as the one that came.
- **A new folder of a handover that is taken back** goes only while it holds exactly what the handover had put there. The
  plugin writes that down when it prepares the folder: every file by its content, links, folders, permissions, and in a
  repository all of `.git`. It reads the folder again before it takes it away. One thing that is not as it was is enough
  for the whole folder to stay: a file, a link or a folder that you made, changed, moved or deleted, also an empty
  folder, a hidden file of a program (`.DS_Store`) or other permissions, and in a repository a commit, a branch, a stash,
  a setting or something you staged. Nothing in it is deleted then, the handover ends, the session is free where it came
  from, and the message names the folder and up to five things that are not as they were. The same when Hermes may not
  read or change something in it, and when another folder lies in its place. To have looked at it is no change, and
  neither is another time of a file or a `git status`. Git gives `.git/index` the permissions of the program that
  asked (its umask) when it writes that file anew. So other permissions of that one file do not keep the folder when
  it was written anew since, also when they are yours: nothing shows whose they are. The next handover of the project
  goes to a new folder beside it. Delete the one you do not want.
  A folder that you moved or renamed as a whole stays where it is now, and nothing is said about it. When you have put a
  link or another folder in its place, that stays too, and the message names it.
  Each file is read once more right before it is deleted. When a program that is in the folder puts something there in
  that moment, what is left of the folder goes back to its place, or to a free name beside it (`proj-handover-…`), and
  the message says where. What had been deleted by then is only what the handover had put there, and that is still where
  it came from. Not noticed is what a program writes after that into a file it still has open. No link is followed there:
  when somebody moves a folder out of the new one in that moment and puts a link in its place, nothing behind the link is
  touched, and what he has moved loses one file at most, the one that is deleted just then. What cannot be
  deleted stays, and the message says where. On a disk that cannot give a file two names, a file that is made in the
  very moment in which another one gets its name back can be replaced. On Windows the plugin goes by the path there.
  It asks for a link at every folder on the way before it goes through a folder, and once more before it deletes a
  file, and can follow a link that is put in place between that question and the step. None of this has ever run on
  Windows; on Linux it was tested with the other separator and without the calls that Windows lacks.
  While it is deleted, the plugin has a folder of its own in it: `.ctxh-gone-…`, with a mark that is drawn for every new
  folder. When Hermes is stopped then, the next try deletes that one when it is empty. The plugin knows it by its name:
  an empty folder that you make with just that name can go too. An empty folder of another name that did not come with
  the project is yours, also `.ctxh-gone`: it stays, and what is left goes back to its place with it. An empty folder
  that you make beside that place, under the hidden name the new folder has while it is taken back (`.ctxh-…` or
  `.ctxh-….gone`), stays too, and the message names it. Not when the new folder stays at its place because it was
  changed, or never was there: then what lies under `.ctxh-…` is deleted by its name, with what is in it, and nothing is
  said. When yours has the first of these names before the new folder is taken back, that one stays at its place. The
  plugin tells yours from the new folder by the inode and by the time it was made. Where the file system does not say
  that time and gives the same inode again, it cannot. When 0.1.22 had prepared the new folder, none of that is written
  down: then an empty `.ctxh-gone` that only its owner may enter counts for the plugin's, and an empty `.ctxh-….gone`
  for the new folder.
  The folder stays too when nothing shows any more what the handover had put there: it was prepared by 0.1.21 or
  older, or the notes about it in the staging folder are gone, cannot be read, or are damaged in a way the plugin can
  tell (also a single number in them). Damage that still reads like a right value is not noticed: the folder goes only
  when everything in it is as the list says. A copy that was only prepared and never was at its place (`.ctxh-…` beside it) is deleted without a look, as
  before.
  Reading takes time. In our test a folder of 10 000 files needed about a second and a half longer to go away.
- **Single files beside the project, and files of the Hermes folder,** need a disk that can give a file two names. On
  another one the handover fails there with the error of the system (for example `PermissionError`), and replaces nothing.
  When the handover fails after a single file beside the project got its place, that file goes again as long as it holds
  what came. One you have changed or replaced since, or that cannot be read or taken away, stays, and the message names
  it. Two changes are not noticed: one made in place after the plugin has read the file and before it takes it away, when
  the size and the time are the same after that, and any change in the last instant before the file goes. When Hermes was
  stopped at the moment the file got its place, and you replaced it before the handover went on, the handover fails and
  says that a file appeared at the destination: yours stays. When its folder may not be changed any more at just that
  moment, the handover fails and names the folder, and the file stays there: delete it if you do not want it.
- **Names the plugin needs itself.** While it moves `app.db`, or one of the files that belong to it, it gives it names
  in the same folder that no program looks for: `.app.db.ctxh-moved`, `.app.db.ctxh-kept`, `.app.db.ctxh-copy`,
  `.app.db.ctxh-part`, `..app.db.ctxh-copy.ctxh-part` and `..app.db.ctxh-moved.ctxh-part`. In a folder without git every
  file has them for a moment when a return is taken back. When a file of yours has one of these names, nothing is moved,
  and the message names it: move it away and try again. Where git, or in a folder without git the plugin, saw that file
  when the project was handed over, the project has changed then, and the return goes to a new folder. When the file
  comes with the return, it lies on the other machine, and the message says so: move it away there, then hand over
  again. (Without a database beside it the return takes it along, and it is put back like any other file when the return
  is taken back. In a folder without git that is done first, so it has left the project already when the message names
  another file.)
  A file that gets such a name while the return runs stops it and stays. One instant is left: when the plugin has seen
  that a name is free, or has just made an empty file there for a copy, a file that gets the name before its next step
  is replaced. On a disk that cannot give a file two names the same goes for every file that gets its place, also when
  the program that makes one there insists on a new file. A program
  that has a file open that came with the return can go on writing to it when it has left its place. The undo looks at
  its end and names the file then; what is written after that is not kept.
  After a stop the plugin cannot tell for sure whose a file with such a name is, because its own may be there. It
  deletes one only when it is empty, or when it holds the same as a file of the return, or the beginning of one that was
  being copied. But one of yours may be moved to the place of the database or of its log, when nothing is there, or to
  the backup. The undo stops then, and in a folder without git the message names the file where it lies by now. In a
  repository it names the first of the files that stay, and says how many more there are. So do not make files with
  these names before the return has ended.
  A return that 0.1.17 or older left unfinished is cleaned up by the rules of that version, because it wrote no list of
  its files: a file of yours that has one of these names can be taken for the plugin's in this one clean-up.
  When a folder was replaced after a stop, the plugin keeps the list, so that the second names can still be found when
  the folder comes back. In a repository it is `.git/ctxh-step-…/begun`, also after the return has been taken back. It
  holds nothing up, git does not show it, and you can delete it when you do not need the old folder any more. Without
  git it is in the staging folder of the handover and goes with it as soon as the return has been taken back: what the
  old folder may hold is only in the warning then.
- **The log from before may not fit its database any more.** When only `app.db-wal` came back changed, `app.db` stays
  the same file, with a new log beside it. A program that uses the database then writes what is in that log into
  `app.db`. When the return is taken back after that, the log from before belongs to nothing that is there. In a folder
  without git the undo stops and says so, with the place of that log. Move it away and try again: that ends it, and
  `app.db` stays as the program left it. When nobody changed `app.db`, the undo puts the log back by itself. It asks
  you to do it only for a return that 0.1.19 or older prepared, because that version did not write down what was in
  `app.db`: move the log to its place then. A copy has to keep its time (`cp -p`), or it is not taken for it.
- **Changes git is told not to look at** (`git update-index --skip-worktree` or `--assume-unchanged`) do not travel, nor
  that such a file was deleted or is something else now; the final message names the file. A folder in its place is the
  exception when git packs something of what is in it: the folder travels then, and takes the place of the file here
  too, also when that one has uncommitted changes. The marks themselves do not
  survive a return on the machine that gets the project back. In a sparse checkout git sets `--skip-worktree` itself and
  takes the files away. One you marked there by hand and deleted looks the same: it is not named, and uncommitted
  changes to it on the machine that gets the project back are lost.
- **A session folder that is a link to another folder of the Hermes home** (`cache/spillover` to a shared folder there)
  counts as Hermes' own: its files stay behind, are named, and no option releases them. A link to another disk, or to a
  folder whose path ends in the same names (`cache/spillover`), in this or another profile, is followed. When that
  folder lies in a credential folder of a Hermes home, one of the plugin's list or one that only the running Hermes
  lists, its files stay behind, too, and no option releases them.
- **Your own git filters run without your environment.** git runs with a small fixed set of environment variables
  (see **Commands** under [Disclosure](security.md#disclosure)). A clean filter from your own git configuration that takes its keys from
  environment variables (for example an encryption filter for sops) runs without them while the plugin packs a
  handover. If that filter is marked `required`, the handover fails; otherwise the file goes into the handover copy
  unfiltered, as it lies in the working folder. Filters that read only files under your home or in the repository
  (git-lfs, git-crypt) are not affected.
- **The size check needs the context window there.** Whether the session fits the model on the other side is
  checked against that model's context window, and Hermes gives a plugin only a `context_length` set in that
  gateway's `config.yaml` (`model.context_length`, or `context_length` of the provider entry or of its
  `models.<model>`). Without it nothing is asked about the size — the summary says that the context window there is
  unknown — and the other side compacts an oversized session on its first turn as usual.
- **No relay through ctx.** A handover goes directly between the two gateways or through a bundle file you copy;
  ctx (optional) only keeps a record of it. Relaying a handover through ctx blobs is not built.
- **A repository larger than the other machine allows is refused up front.** The receiving gateway compares the
  planned size with its `max_total_gb` (plus `max_session_mb` for the conversation) when both sides agree on the
  plan, before anything moves; the answer names both numbers. A repository the other machine already has a copy of
  travels as its new commits only and does not count toward that check; one it has never seen counts with its whole
  history — also when that history is larger than the working files, so a project that fits on the disk there can
  still be refused (in 0.1.0 such a handover went through when the disk had room). Then raise `max_total_gb` on the
  receiving machine, or hand over less (`--exclude`, `--no-workspace`).
- **The signature on an answer does not name its request yet.** Every request to a paired gateway is signed over its
  method, path and a one-time value (nonce); the answer is signed over its status, that nonce and its body, not over
  method and path. Someone who can sit between the two machines (a proxy that ends TLS, a peer marked
  `--allow-insecure` over a VPN, a broken dashboard sign-in) could answer a signed request with a genuinely signed
  answer that the gateway gave to another request carrying the same nonce. As far as the code was read, that yields
  at most an error or a hello answer where another answer was expected, never a forged success of a step that
  changes something; it was not run. Planned: 0.2 signs the answer also over method, route path and the gateway's
  identity and pins that per paired device once seen; 1.0 drops the old answer signature.
