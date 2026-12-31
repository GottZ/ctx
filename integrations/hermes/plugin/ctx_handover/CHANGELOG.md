# Changelog

## 0.1.26

- **The plugin reads the credential folders to their end for links.** What a link in `~/.ssh`, `~/.gnupg` or a browser
  profile leads to stays here and is named, however many files lie in these folders and however deep the link lies: a
  file, a folder, and the project itself, about which the plugin asks. The same goes for a file that a link in a
  credential folder of a Hermes home leads to. When that takes longer than a second, the progress line says so and
  counts the folders, in a chat only while the files are packed. It says so between two folders, and a cancel while the
  files are packed is seen there, too: a single folder with very many files is read to its end first.
- **When a credential folder is a link to your home, or to a folder above it, and there is more than the check
  compares**, every file that the plugin reads itself stays here and is named: what the conversation read, the files of
  a project without git, and session files. So does a new or changed file with a second name (hard link), one that git
  tracks, too. The first message of the handover names the link and says so. A git project travels with its other files.
  In short: while a credential folder such as `~/.kube` is a link to your home, a handover takes the conversation and
  git projects, and little else. Notes, downloads and folders without git stay here. To take them along, remove the link
  first.
- **`--include-secret` takes the name of the link, too:** `--include-secret ~/.netrc` releases the file `~/.netrc` leads
  to.
- **Not covered:** a folder in a credential folder that Hermes may not read says nothing about its links and files. A
  file with a second name is compared with at most 4096 entries of the credential places (see [Limits](docs/limits.md)).
  When there are more, a new one that could not be compared stays here, and a changed one that git tracks travels with a
  warning. The folders that links in these places lead to, and those that only the running Hermes lists, have a bound of
  their own: a second name of a file in there that the check did not come to travels. While a credential folder is a
  link to a home as above, all of these stay. The summary before the handover does not count the secret files that stay
  in a project; the final message names them. None of this has run on Windows or macOS.

## 0.1.25

- **A secret file or a folder in a credential folder that is a link counts by where it leads, in a git project too.**
  When `~/.netrc`, `~/.config/gh/hosts.yml`, `~/.ssh/config.d` or another entry of the list is a link in your home, what
  it leads to stays here and is named: in a project with git, in one without, and when the conversation read it. The
  plan names what the conversation read there. `--include-secret <path>` releases a file; name the file where it lies,
  as the message does. The same goes for a credential file or folder of a Hermes home that is a link, and for a file in
  such a folder; nothing releases those. Of a file that git tracks, the version of the last commit travels; your changes
  to it stay here, and a warning says so.
- **When the project lies where a folder in a credential folder leads** (`~/.ssh/work` is a link to `~/src`), with git or
  without, it stays here, and the plugin asks before it hands over the session without it. `--yes` does not confirm
  that; `--no-workspace` hands over the conversation alone. `--include-secret` releases the project folder and, one by
  one, the files in it that git does not track.
- **The credential folders that the running Hermes lists count in the Hermes home and in each of its profiles**, also
  when a link leads the folder of a session's files into one, and however many files lie there. Nothing releases those.
  An entry of that list that begins with `~/` is the folder below your home.
- `docs/limits.md` says which links the plugin does not see, and what git has stored of such a file.

## 0.1.24

- **These paths do not travel with a handover:** `GitHub CLI`, `gcloud` and `gnupg` in `AppData/Roaming`, where these
  programs keep their sign-ins and keys on Windows. That goes for your home and for folders of these names in a project,
  and for a second name (hard link) of a file that lies in them in your home. A credential folder of your home
  (`~/.aws`, `~/.config/gh` and the others of the list) that is a link stays here by where it leads, too. So does a
  folder in one of them that is a link (`~/.ssh/config.d`), except in a git project, where a file counts by its own name
  and content (see [Limits](docs/limits.md)). `--include-secret <path>` releases a file, as with `~/.ssh`; nothing
  releases one from a Hermes home. On the other machine a handover writes nothing into the credential folders of a
  home; the place a link leads one of them to does not count there.
- **The plugin also protects what the running Hermes lists as credential folders of a home**, besides its own list. Such
  a folder counts below your home, and below a Hermes home as far as the check reads it (see [Limits](docs/limits.md)),
  not anywhere in a path: `~/.codex` stays here when it is on that list, also when it is a link and also a project that
  lies in it, and the `.codex` of a project travels. What stays is named like every other secret. When the project
  itself lies in such a folder, the plugin asks before it hands over the session without it; `--yes` does not confirm
  that. When there is no such list, or an entry is of no use, the plugin's own list holds.

## 0.1.23

- **A damaged number or field in the notes of a handover does not hold it up any more.** When the plugin finds it in
  the list of what the handover had put into a new folder, that folder stays, or goes back to its place, with everything
  in it, and the message says that nothing shows any more what was put there. When the plugin finds a damaged field in
  another note of the staging folder, the handover ends, is marked `needs_attention`, and names the note; for the one
  about the files it was moving, the message says where the files from before are, too. The undo ended with the error
  of Python, and when the new folder had left its place by then, it did so at every try. A handover that hangs like that
  ends at the next try.
- **The message says where a new folder is that is not at its place** (`.ctxh-…` beside it): when something else holds
  the end of the handover up, when the handover ends and needs you, and when what was only prepared cannot be deleted.
  It stayed there without a word. What the message had to say of another new folder that stays is no longer lost when
  the handover stops after that. When Hermes may not look there, the message names every place where the folder can be,
  and one that Hermes finds gone at the next try is not named any more. While a handover waits because Hermes may not
  use a folder, the message can leave out a new folder that could not be put back.
- **On Windows the plugin asks for a link at every folder on the way when a new folder is taken back**, not only at the
  last one: before it goes through a folder, and once more before it deletes a file. It can follow a link that is put in
  place between that question and the step. A `git status` that writes the index anew is no change there either. (None
  of this has run on Windows. It was tested on Linux with the other separator.)
- **A project that has an entry of its own named `.ctxh-gone` goes too when nothing in it was changed.** The new folder
  stayed, and the message called that entry new. The plugin takes a name now that the project does not have.
- **An empty folder that you make under a hidden name of a new folder while that is taken back stays, and the message
  names it.** When Hermes was stopped while it took a new folder back, the next try deleted an empty `.ctxh-gone` in
  that folder, or an empty `.ctxh-….gone` beside its place, also when it was yours. The plugin's own folder for the last
  look has a mark in its name now that is drawn for every new folder, and an empty folder counts for the new one only
  when it has its inode and was made when that one was. When Hermes was stopped right after the new folder had got its
  place, an empty folder with the hidden name is not taken for the project any more either. What lies under `.ctxh-…` is
  still deleted by its name when the new folder never was at its place, or stays there because it was changed. (For a
  new folder that 0.1.22 had prepared, and for file systems that do not say when a folder was made, see
  `docs/limits.md`.)
- **When the record of a started agent is there and cannot be read, the agent is not started a second time**
  (`--continue`; the record is empty, damaged or closed to Hermes). The message says so, and how you go on by hand. An
  empty or damaged record counted as none, and a second agent could start for the same handover.
- **How often the conversation was summarized travels with the session**, for each part of it, where the Hermes on both
  machines keeps that number (`compression_count`). When only one of them does, the session travels as before, and the
  number starts at 0 on the machine that keeps it.
- `docs/limits.md` says what the plugin cannot tell apart: other permissions of `.git/index` after git has written that
  file anew.

## 0.1.22

- **What you put into a new folder of a handover stays when the handover is taken back.** A handover, or a return, can
  put the project into a new folder and fail after that, or Hermes is stopped then. The folder goes again only while it
  holds exactly what the handover had put there, with git and without: the plugin reads what is in the files, and in
  `.git`. When you have made, changed, moved or deleted something in it, or put another folder in its place, the whole
  folder stays. The handover ends all the same, the session is free where it came from, and the message names the folder
  and what is not as it was. The next handover goes to a new folder beside it. Delete the one you do not want. Until now
  the new folder went as a whole, with everything in it.
- It is looked at once more before anything in it is deleted. What came in between goes back to its place with the
  folder, or to a free name beside it (`proj-handover-…`), and the message says where.
- **A new folder that was prepared by 0.1.21 or older stays when this version takes the handover back**, and so does one
  whose notes in the staging folder are gone or damaged: nothing shows what the handover had put there. The message says
  so.
- **A repository that went to a new folder, and that Hermes cannot get to when the handover is taken back, is named**,
  like a project without git: the message says which folder it is, and to correct its permissions. The repository stayed
  there without a word when a folder above it may not be entered, and the undo ended with the error of the system
  (`PermissionError`) when the folder it is in may not be changed. A new folder that was closed for a moment only is
  named too, with git and without.
- **A folder that is open again by the time the undo stops does not end it with the error of the system.** Nothing shows
  then what it was. The message names the file and says to try again. Nothing was lost by that, and the next try goes on
  from there, as before.
- **When Hermes may not use a folder while a handover puts its files there, or drops what it had only prepared, the
  message names the folder and what to do.** That was the error of the system. For a new folder and for a single file the
  message could also say that the copy the handover had prepared is gone, or that the destination has appeared meanwhile.
  There it says that only where it is so now: when the system refuses the place for another reason (a full disk, a
  read-only one), the message is that reason. What was moved goes back, as before.
- **A handover that cannot be dropped because Hermes may not read or enter a folder waits for it.** The session stays
  locked where it came from until the handover has ended, as before. When the other machine sent the handover,
  `/handover status` on the receiving machine names the folder now. When the receiving machine fetched it and it failed,
  status says on neither machine which folder it is, and `/handover logs <job>` on the receiving machine does.
  `docs/limits.md` says when the next try comes, and which two commands help: `/handover resume <job>` once the folder
  can be used again, and `/handover reclaim <session> --force` when it cannot.
- **A folder that Hermes may read and enter, and not change, does not hold the end of such a handover up, as before.**
  When a file from before has to go back there, the handover ends, unlocks the session, is marked `needs_attention`, and
  says which folder it is and where the file lies.
- **Files from before go back before anything of a stopped return is dropped**, also when the folder of the backups
  could not be entered for a moment while they went back. They counted as gone then, and could go with the rest. When
  that folder stays closed the handover waits for it.
- **The message names what has to be changed.** A file that cannot be read is named also when a folder further up may not
  be changed, and with the folder it is in when both can be the reason. The message named the folder first, and the file
  only at the next try.

## 0.1.21

- **Taking a return back says what to do when the permissions of a file or a folder hold it up**, in a folder without
  git. When a file has to go to another disk, or to come back from there, and cannot be read, the message names it: make
  it readable, then try again. The same for a folder of the project, or of the backups, that Hermes may not read, change
  or enter, and for one above them that it may not enter: correct its permissions. It makes no difference whether the
  folder was closed before the undo began or while it runs. The undo ended with the error of the system
  (`PermissionError`), or said that the project is gone. Nothing was lost by that, and the next try goes on from there,
  as before. One such file is the log of a database that was the same on both machines and goes along with its database.
- **A project that went to a new folder, and that Hermes cannot get to when the handover is taken back, is named.** It
  stayed there without a word when a folder above it may not be entered.
- When all is back, and a copy the handover had made for itself (`.notes.txt.ctxh-…`) cannot be deleted because its
  folder may not be changed, a warning names it. It stayed there without a word too.
- **A file you change while a return is taken back is kept, also when its size and its time are the same after that.** In
  a folder without git the undo reads each file that came once more when the files from before are back. One that does
  not hold what came any more, or cannot be read by then, stays under the name it has, and the message says where, at
  every try until it is out of the way: move it away, then try again. A change between the first look and the move was
  lost when it kept both.
- When a file that came cannot be read, and somebody has deleted the backup of the one it replaced, the message says
  that this backup is gone. It said only that you can delete the file or move it away.
- **A single file beside the project that you have changed stays when the handover fails after that and is taken back**,
  and so does one that cannot be read, or whose folder Hermes may not use. The message names it, also when Hermes was
  stopped while it took the file back. A file you had written to was removed. One that you had replaced stayed, and
  nothing named it.

## 0.1.20

- **A return into a folder without git can be taken back on a disk that cannot give a file two names** (no hard links:
  exFAT, some network disks), also when a database with a log, or a LevelDB, came with it. The plugin puts a log there
  as a copy, and took its own copy for one that a program had made since. Every try to take the return back stopped,
  and said that the database was changed after the handover had put it there. When there was no database of that name
  before the return, the undo said that all was done, and left it in the project. The plugin now knows such a copy by
  the database that came with it, and by its size, its time and its content, all three. A log that you or a program
  changed or made anew differs in one of them, an empty one in its time: it stays, as before.
- On such a disk Hermes could be stopped in the moment in which any file, not only a database, got its place. An empty
  file stayed there, and the undo took it for yours. No such file is made any more.
- **Taking a return back takes only what the return put there.** In a folder without git a file that holds the same is
  not enough: files that you copied here from the other machine yourself stay, with their time too, also when what the
  return had prepared went away with the folder you replaced (`rsync -a --delete`, or `rm -r` and `cp -a`), and whether
  the return had begun or was stopped. When a return was refused because they lay there, the undo took the log of a
  database among them away.
- A file, or a link, that you made where a file of the return had been is not taken for that one when the file system
  gives it the same inode (ext4 does so at once). A link was, wherever it leads, and a file with the same size and time.
  The undo now goes by the time a file was made too, where the file system says it, and reads what is in the files
  before it takes them back, anew at every try: a change that kept the size and the time is noticed, also when Hermes
  has looked at that file before. A log of yours could go in such a case, and the log from before could come to lie
  beside a database you had changed.
- **When the undo stops at a file and how you go on:** where the return had replaced a file, and another one lies there
  now that is not known to be the one that came, the message names it and says where the file from before is. That can
  be a copy of the very same file (`cp -p`, a restored backup, a project that was copied as a whole). Move it away and
  try again: the file from before goes back. A new file does not stop the undo, except when it belongs to a database
  that has to go back: the message names it then, and you move it away. Every other one stays, and a warning names it
  when it holds what came: delete it if you do not want it.
- When the file is a database, and a log beside it is not known either, the message names both: move both away, then try
  again. It named only the database, and went on to name it when that lay there as it was before the return.
- **A file that came and cannot be read** (its permissions, another owner) stays, because nothing shows that it is still
  what came. Everything else goes back. Where the return had replaced a file the undo stops and names it: move it away,
  or make it readable where the message says that this is enough, then try again. A new one stays with the rest of its
  database, and a warning names it.
- When somebody has deleted the backup of a file the return replaced, the undo leaves the file that came, and a warning
  says so. It said nothing.
- A log that differed from the one here only in its permissions could stop the undo at every try when Hermes had been
  stopped in it. This was the case when the project and the Hermes folder are on two disks.
- **When a file you made after a stop has become the log of a database, the message names it where it lies**, in a
  folder without git. When it is away, the next try puts the log from before back, and ends. It said that nothing lies
  there, at every try. This was the case when the project and the Hermes folder are on two disks.
- When the log from before cannot go back, because its database was changed since or a program has it open, the message
  says what to do.
- When a program wrote to a file while it was taken back, the message says what to move away also when another file
  lies at its place by now.

## 0.1.19

- **Taking a return back no longer stops for good because a file with a name the plugin needs came with it.** In a
  folder without git a file with one of these names (`.notes.txt.ctxh-moved`) came with the return, or was changed by
  it, and so was `notes.txt`. The return went through. When Hermes was stopped in it, or the return was taken back, the
  plugin asked to move that file away, and asked again when it was gone, at every try: the project stayed half updated.
  Now the plugin puts such a file back first and its version from before last, and the undo ends without asking. When
  you or a program change that file while it goes back, it stays and is named. A file of yours that has such a name and
  is not part of the return is still named, and after it was moved away the next try ends. No data was lost.
  Two other states still stop an undo at every try, as before; nothing is lost in them. Both need a database with a log
  in a folder without git: a disk on which a file cannot have two names, and a file you made beside the log after a
  stop, on two disks. (0.1.20 ends both.)
- When an undo stops, the message says where the files from before are.
- When a program has a file open that came with the return, and writes to it while the return is taken back, the undo
  stops and names the file that has what was written. Such a file was deleted when nothing else lay at its place.
- When a return stops because the *other* machine has a file with such a name, the message says so. It named a path on
  this machine where nothing lies.
- A warning says when a second name of a database may be in a folder you moved away after a stop. It was missing when
  the undo ended with another message, for example because there was a new database at the place: the version from
  before could be in that folder only.
- **A file that gets such a name while the return runs is not replaced any more**, also when the project and the Hermes
  folder are on two disks, and when it takes the name of a copy that is being made. One that you make after a stop,
  before the return was taken back, is not deleted without a word: the undo stops and tells of it. It is deleted only
  when it is empty, or when it holds the same as a file of the return or its beginning. `.app.db.ctxh-part` was deleted
  each time.
- When a copy to another disk fails, the database that goes back to its place does not replace one that a program has
  made there meanwhile. One instant is left on a disk that cannot give a file two names: one that is made after the
  plugin has looked and before it moves the file back is replaced.
- The list of the files that are about to be moved is synced to the disk before the first of them moves, so that it is
  there after a power failure. When the disk reports an error, that try stops there. Where the system cannot sync a
  folder (Windows, some network disks), only the list itself is synced.

## 0.1.18

While a database is moved, the plugin gives its files second names in the folder for a moment: `.app.db.ctxh-moved`,
`-kept`, `-copy` and `-part`.

- **A file of yours with such a name is not touched any more.** The return stops before anything moves, and the message
  names the file, also when git ignores it or when it arrives from the other machine. In 0.1.17 and before it could be
  replaced or deleted, renamed, or the return ended with `FileExistsError`, depending on the name and on whether the
  project and the Hermes folder (in a repository its `.git`) are on two disks. The same before a return is taken back.
- **No second name stays in a repository after a stop.** When Hermes was stopped at one of a few moments and a folder of
  the project was moved away and back, or when a program had the database open, one could stay in the project: git
  showed it as a new file, and the next return went to a new folder. The plugin writes down which files it is about to
  move before it begins, and looks beside all of them afterwards. When the folder is another one by then, a warning
  says what may be in the one that was moved.
- What a program wrote to a database while the plugin copied it to another disk was lost when another database had been
  made at its place in the same moment. The backup has it now.
- The message after an interrupted return no longer names an empty mark or half a copy as the file from before, and it
  says that a file was changed after the handover had put it there only when the handover had put it there.

## 0.1.17

- **The last copy of a database is not deleted because something else lies at its place.** Hermes was stopped while a
  database was on its way out of the project or back into it, the project or the folder was moved or removed, and a
  program made a new database of that name there. The clean-up took the new one for the one that had arrived and
  deleted what it held under a second name: the version from before was gone, and after the folder had been put back
  the return said "ok". After a stop a second name goes only when the same file is known to lie at the place or in the
  backup now. Otherwise it goes to the backup, and the message names it. This needed a stop at one of a few moments,
  most of them only when the project and the Hermes folder are on two disks. (Not for a file of yours that has the name
  of a second one, and not without a stop: see 0.1.18.)
- **A new folder where the project was** (folders without git) is not taken for the project. When the project had been
  moved after a stop and another folder made under its name, the files from before went there, some of them without a
  message. The return stops now, as it does when nothing is there. Move the new folder away and the project back, and
  try again.
- **A database half way out of its folder is left alone when a link has the place of the folder** (repositories), as in
  a folder without git since 0.1.16. The message asks to move the link away.
- When a repository was moved or renamed after a stop, taking the return back ended with `FileNotFoundError`. It stops
  with the message that says so, as for a folder without git.
- The log of a database that had arrived is no longer dropped, or put beside another database, when that other one was
  made in the place of the first after a stop (folders without git).
- When a database could not be moved (no space left, a file that is in use on Windows), a second name of it stayed in
  the backup.

## 0.1.16

- **A return can be taken back whatever has the place of a database or its folder by then.** When the other machine had
  put a file, or a link that leads to one or to itself, where the folder of a database is here (repositories), taking
  the return back ended with `NotADirectoryError`, also the second time. The same in a folder without git when somebody
  had put one there after Hermes was stopped, and with `FileNotFoundError` when the folder was gone. Everything comes
  back now, and what somebody put there stays: the message asks to move it away and names the files from before. A
  missing folder is made anew, and the message says where. Nothing was lost before, but the version from before lay in
  the job's own folder.
- **When the project itself was moved or renamed after a stop** (folders without git), nothing is made at the old place:
  the return stops, the files from before stay in the job's own folder, and the message names them. Move the project
  back and try again.
- **Nothing is written through a link** (folders without git). When somebody had put a link to a folder that is there in
  the place of a folder of the project after a stop, the files from before went into that folder, and an empty file of
  the name of the database was replaced there. The link is left alone now, and the message asks to move it away.
- **A database and its log no longer arrive as a mixture** when git tracks both and is told not to look at one of them on
  the other machine. That one arrived as the last commit has it, beside the other one as it was there. A program here
  read rows of both versions, or none, and what only the log had held here was gone. The machine that hands over holds
  back both now and names them, so update that one. Such a return from 0.1.15 goes to a new folder. A sender up to
  0.1.14 does not say what it held back, and nothing here can tell: from there the mixture still arrives in place.
- A log whose database is held back, for its name or its size, no longer travels alone (repositories).
- Taking a return back told of a change nobody had made, and asked for attention, when the other machine had put a folder
  in the place of a file or a link in the place of a folder, or the reverse. In a folder without git it did not come
  back at all when a link had the place of a database and Hermes was stopped at that moment.
- A database that comes back where a file or a link is here (repositories): the project goes to a new folder. Hermes
  stopped the return with an error before, and through a link the database went into the folder the link leads to.
- When somebody put something else in the place of a database after a stop (a folder, a link, a text), the message names
  the version from before with its log (repositories, databases that are in the last commit).
- What a link that arrived leads to is left alone when the return is taken back. An empty file, or an old copy of the
  log, could be removed there.
- A LevelDB or RocksDB database that is new here arrives with its `CURRENT` last, and goes on arriving after a stop
  (folders without git).
- A folder that cannot be read, in a sparse checkout on the other machine, was taken for files git had taken away. What
  git is told not to look at in it is named now.

## 0.1.15

**Update the machine that hands a project back.** It is the one that has to name the file:

- **A file or link git is told not to look at** (`git update-index --skip-worktree` or `--assume-unchanged`) counted as
  unchanged on the other machine when it was deleted there, when a link, a pipe or a folder git takes nothing from had
  its place, and when it was a link with another target or a file with another executable bit than in the last commit.
  Nobody was told. The way back then put the last commit's version over uncommitted changes to it here. It is named now
  and stays here as it is, like a file that was edited there. In a sparse checkout git takes such files away itself;
  there a missing one is no change.
- **A link in place of a folder** above such a file, or above a tracked `.env`, ended the handover ("beyond a symbolic
  link"). When git ignores the link, or it is held back, the file is named and stays here as it is.

## 0.1.14

- **After a stop in the middle of a return, a database that had not left its place keeps its log**, also when a program
  has opened it since and is still at work with it. 0.1.13 gives the log a second name before the database leaves. When
  Hermes was stopped right there (a few microseconds, in a repository), the next start took the second name for a sign
  that the database had gone, and removed the log from its place. A program that had opened the database in the meantime
  and kept it open went on with files that were no longer there: what it had saved was gone, without a message. Now only
  the database itself says whether it has left its place. [Limits](docs/limits.md) says what is not covered.
- The same when the other machine had changed only the permissions of a database: the return that went on after such a
  stop (in a repository) took its log away for a moment and wrote the database anew, and the program that had it open
  lost what it had saved with its next checkpoint. The message spoke of a changed repository only.
- More stops had the same mistake. In a folder without git, while a return was being taken back: the log of the
  version that had arrived came back beside a database a program had made there since, and that one could not be read any
  more. In a repository, at the same moment: a database that was copied there got the log from before.
- **A program that made an empty database and still has it open** keeps it, also when the return is taken back twice
  (repositories, databases git tracks). git leaves an empty file too when it is killed, and the plugin took one for the
  other.
- **The message names the version from before of a database also when it is in the last commit.** The return was taken
  back without a word, and what lay at the place was the version of the program.
- When the project and the Hermes folder are on different disks: a stop while a database was being copied ended the next
  start with `KeyError`. A copy gets its name in the backup only when the database has left its place.
- A repository in which a return was being taken back when Hermes was stopped: a program that wrote to the version from
  before, already back in its place, ended every further attempt with a message about the other version.
- When a program is at work with the version that had arrived while another one made a new database in its place, the
  message names the files of that version too (folders without git).
- A database waits beside its place until the plugin knows that no program has it open. A stop before that moves nothing:
  0.1.13 forgot a version that had arrived and was in use, and a rollback journal that was over took back what a program
  had saved.
- A program with an open transaction, or one that had written to the log only: git wrote its database anew when only the
  index said that it differs.
- **Something you put in the place of a folder the other machine had deleted** is not removed when the return is taken
  back; the message asks you to move it away. That ended with `NotADirectoryError`, and a link was removed.
- Taking a return back right after a stop no longer ends with git's "Entry … not uptodate" and a second attempt.
- Preparing a return with tens of thousands of replaced files in a folder without git took time that grew with their
  square: 30 000 files 24 s, now 5 s.

## 0.1.13

- **A program never finds a database here without its log**, whatever moment of a return it opens it in. (After the
  plugin was stopped in the middle this holds from 0.1.14 on: at several points 0.1.13 drew the wrong conclusion from
  what it found.) 0.1.12 took the log out of its place before the database. A program that opened the
  database in between saw it without what was written last. When it wrote to it then, the return stopped and the log came
  back beside a database that had changed: what the program had saved was gone, or the database could not be read any
  more. That took a write-ahead log that had travelled too, and a program in a moment that is very short in a repository
  and longer in a large folder. The database leaves first now and comes back last, and its log has a second name while it
  is on the way.
- **A database a program has open is left alone, in every journal mode** (Linux): the project goes to a new folder. Until
  now one that had a SQLite database open and had not read from it yet was no reason. When it read for the first time
  after the return, it put its log beside the version that had arrived, and that one could not be read any more. A program
  that had only read from a database without a write-ahead log went on with the old version until it was restarted, and
  could not write.
- When a program made a new database, or wrote to the old one, in that moment, nothing of the version from before goes
  back beside it. The message names **all files of the version from before**, and in a folder without git they lie side by
  side under names that belong together: open the first one and the program finds the others.
- **What a program wrote to a version while a return was being taken back** is not deleted with that version when the
  plugin was stopped there (repositories).
- A repository in which git is told not to look at a database (`skip-worktree`, `assume-unchanged`): after a stop in the
  middle, the next start finishes the return. It ended with a message about a program that was not there.
- A folder the other machine deleted together with the database in it does not stay behind empty (repositories).

## 0.1.12

- **A database is left alone when its log lies here and did not come back with it.** SQLite, DuckDB, LevelDB, RocksDB and
  Pebble keep what was written last in a file of its own (`app.db-wal`), which most projects ignore: it stays here when the
  project is handed over. When the other machine changed or deleted the database, the project goes to a new folder now,
  and the final message names both files. Repositories and folders without git follow the same rule. It looks at the
  disk, so a log that was written after the handover counts too, and it looks again at the last step.
- The same when a program here has a SQLite database open in WAL mode or is in the middle of a transaction, also when all
  files of the database travelled. And when the other machine sent a SQLite database that cannot be read without the log
  it kept (in the middle of a transaction, or with a part of the log copied back). What lies here can be read. Both
  machines need this version for the last one.
- On Linux the plugin also asks for the locks of other programs. That shows one that keeps a SQLite database to itself
  between two transactions (`locking_mode=exclusive`) and one that has a DuckDB, LevelDB or RocksDB database open. The
  project goes to a new folder then too.
- **A log is only ever left beside the version of its database it was written for.** A program that opens the database
  that has just come back, while the last files are still on their way, works with that one, and the return goes on. One
  that wrote to the old version until then keeps that version.
- **Taking a return back** after a later step failed leaves a database alone that a program has written to since, and says
  where the version from before is.
- **A file the other machine never had is not replaced** (folders without git). Of `Foo.txt` and `foo.txt` a machine
  without upper and lower case in names takes only one. When that one came back under the name of the other, it replaced
  the file that had not travelled. The project goes to a new folder now.
- **A replaced file keeps its permissions**, and its owner when Hermes runs as root. A file only you could read (`0600`)
  could be read by everybody after a return that changed it. They are set on the file the plugin opened, never through a
  link that took its place.
- **A tracked file outside of a sparse checkout** that lies on the disk stays there. A return took it away.

## 0.1.11

- **A folder without git comes back to its place when something in it had been held back.** One `.env`, `node_modules`,
  `build` or file over the size limit was enough to send every return to a new folder, because the plugin took it for a
  file made since (#888). The names of what is held back are recorded with the handover now, and what lies under them is
  no change, whatever became of it. A project that 0.1.10 or older handed over, and that has such an entry, goes to a
  new folder once more.
- **Nothing that arrives takes the place of such an entry**, or goes into it: then the project goes to a new folder. That
  holds for the same name in other letters where the disk makes no difference, for a folder in the place of a file and
  the reverse. The same when one part of a SQLite database was held back (`app.db-wal`) and the other machine changed
  the other part.
- **A file saved here while the copy is written is not replaced.** The plugin compared the folder first and then took
  whatever lay there when a file's turn came for the version it had compared. In a large folder that was enough time to
  lose an edit.
- **Two folders of one handover, one in the other** (`~/data` and `~/data/raw`), no longer both go back to their place.
  The second one took the staged files of the first for its own leftovers and removed them: the old version and the new
  one were gone. A staged file that is missing at the last step stops the handover now.
- **The final message says why a project went to a new folder** also when the plan had decided it already, and names the
  file: "new file notes.txt", not only that the folder changed.
- `docs/limits.md` says that the order of two handover files goes by the clock of the machine that wrote them.

## 0.1.10

**After the update each project that was handed over before comes back into a new folder once.** The rows older versions
wrote do not say which folder they are about, or not on which file system it lies. The message says so.

- **A folder nobody can vouch for goes to a new folder.** 0.1.9 put a project beside the one here when another copy, or a
  new clone, had taken the place of its folder on the other machine. It still updated the folder here, and deleted what
  the new one lacked, when the row there was from 0.1.8 or older or was lost (a ledger from a backup). Now the other
  machine names only the handovers its folder is known to have taken part in, and everything else goes to a new folder.
  A sender with 0.1.8 or older does not say anything about its folder and is still taken at its word: update it before it
  hands a project back.
- **An update of a repository** that came here earlier has the same guard. It took a tracked file out of the folder here
  when another clone without it had the place of the first one there.
- **Handover files name their folder.** The second file of a machine that is not paired updated the folder here even when
  another folder had taken the place of the first there, and took the missing files for deleted. A file that was made
  before one that is here already goes to a new folder; it put the older state back.
- **Two folders that went over together** (a project and an older copy of it, sent along with `--include`) no longer stand
  in for each other when one takes the place of the other there. And when another clone took the place of the folder here
  before the other machine's answer arrived, it is not taken for the one that was handed over.
- **A folder is known by its file system too.** The top folders of two disks can have the same number (on ext4 they
  always do), and a tmpfs starts to count anew: another disk mounted in the place of the folder was taken for it. A
  restart does not change what a file
  system calls itself. Where the file system has no generations (a container without a volume), the time the folder was
  made tells it from a later one with its number.
- **A repository that was never checked out** counts as checked out only when this machine handed it over before and has
  nothing about it coming in. Without any row it was taken for one that was made here, and its missing files for deleted.
- **`/handover resume` right after a crash** could end the handover with "the session is not locked for this step
  (released)": the clean-up after the dead process took the lock away again. Nothing was lost. The resume waits for it now.
- **The plan and the first message name a machine with a version before 0.1.9**: a project that goes back to its folder
  can lose files there. The first message says all that the question says now, also when nothing was asked (`--yes`).
- An update of a repository no longer fails with "not uptodate" when a file here was touched without a change.
- Everything taken out of the index there (`git rm -r --cached .`) comes back in place when the files had been there.
- A file whose name begins with `b64:` no longer ends the way back of a folder that 0.1.8 or older handed over.
- `/handover gc --job <id> --force` says which of the files it holds the only copy of it could not delete, and keeps the
  handover. It called them deleted.

## 0.1.9

**Update the machine that gets a project back first.** Up to 0.1.8 a project that returned to its folder could lose files
there:

- **The way back deletes only what the other machine deleted.** Until now a file that was missing in what came back
  counted as deleted, whatever the reason: a `.env` sent along with `--include-secret` and not released on the way back,
  a file that had grown over the size limit, one the other machine's ignore rules pass over, one that looks like a key by
  now, one that changed while it was read, one that lies in a stash entry held back for a secret in it. In a repository
  the uncommitted changes of a tracked file went back to the last commit when the other machine held its changes back.
  The pack now lists what is still there and was not sent. Such a file stays as it was, staged content included, and the
  final message names it ("kept here, the other machine did not send it").
- **What never arrived there was not deleted there.** One file name the other machine does not take (a control character,
  a name Windows forbids, two names that differ only in case, a file `build` beside a folder `Build`) leaves a file out
  there, or a whole repository without its files. The way back then deleted those files here. A folder without git keeps
  such a file now and names it; a repository that was never checked out there comes back into a new folder, whatever
  somebody did in the empty one there. That holds too for a project that 0.1.8 or older handed over and that comes back
  after the update. The way there says what it left out, and the note to the agent says when only the history of a
  repository arrived and none of its files (it said that the uncommitted changes were restored).
- **Two sessions of one project.** A folder that is handed over again while its first copy was worked on lands beside
  that copy. When the first copy came back, the plugin compared the folder here with the second handover, found it
  unchanged, and put the first copy in its place: files made since were deleted, changed ones went back to the older
  version, without a word. A copy is now compared with what went into that copy; otherwise it goes to a new folder. The
  same when another copy, or a new clone, has taken the place of the folder there: the plugin knows the folder, not only
  its path.
- **Handover files from two machines that are not paired** with this one and have a project at the same path: the second
  import replaced the folder of the first. Each has its own folder now.
- **`/handover gc --all` keeps the only copy of a file.** The folder of a handover that could not be undone was cleared
  with the rest. It is passed over now, and named with the files in it. `/handover gc --job <id>` refuses it until the
  files are back in their place; `--force` deletes them.
- **A folder for received projects that is a link** (`~/hermes-handover` on another disk) no longer hides the way back: a
  project that returned from there went to a new folder.
- **Works with an older sender too.** Without that list (0.1.8 and older) nothing is taken for deleted unless git itself
  or the older lists prove it; the message says which files that left here. An older *receiving* machine still deletes:
  see [Limits](docs/limits.md).
- **A return that fails or is interrupted.** Undoing a half-done step reset every tracked file to the state of the
  handover, also a tracked `.env` with changes of its own that had never been part of it, and whatever you had typed
  since a crash. Such files are left alone now, and so are a stash entry and a commit made in the meantime. As long as
  the plugin's staging folder has the only copy of a file of yours (you changed it, or started a `git merge`, before the
  step could be undone), that folder is kept, and the message says where the file is; before, it was deleted. When what arrives would replace changes here that the other machine never got, or held back, the project goes
  to a new folder instead of failing or replacing them.
- Without git, a project in which a file has taken the place of a folder, or a folder that of a file, goes to a new
  folder; the handover failed.
- A return no longer puts the other machine's files on a branch that has other commits here: the project goes to a new
  folder.
- `git gc` no longer fails after an undone return.
- **A submodule with work in it** is no longer removed when a file or link has its place on the other machine.
- **A file saved while a folder without git is packed** counts as changed since the handover. The way back replaced it with
  the version before.
- **What is staged of a file you did not send** (`git add -f .env`) is still staged after the way back.
- **Credentials under a second name:** a hard link that was there only while the file was opened was not noticed. The
  open file is compared with the credential files the plugin knows, whatever its number of names.
- Packing a repository ends also while a program keeps writing new secret files into it, and no longer fails when a pipe or
  socket has the place of a tracked file.
- A handover that 0.1.8 or older prepared here and that is resumed after the update is stopped instead of finished: hand
  over again.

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
