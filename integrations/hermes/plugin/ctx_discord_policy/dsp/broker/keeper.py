"""Between the broker and the second Hermes: starts it, and ends it with everything it started when told to, or when
the broker is gone, however it went (``kill -9`` included). Standard library only; started as ``python -P keeper.py``.

Standard input: one line of JSON, what to start; then ``stop`` (ask, wait, end) or ``kill`` (end now). Its end means the
broker is gone and counts as ``stop``: the kernel closes the pipe of a killed process. Standard output: one line of JSON
per event: ``{"pid": …}``, ``{"limits": …}``, ``{"not_told": …}`` (a folder of its own in which :func:`only_as_written` does
not hold; once), ``{"too_much": …}`` (why this process ended it; with ``"folder"`` where its folder grew too large),
``{"exit": …}``, or ``{"error": …}`` where nothing was started.

Processes are ended by what the kernel says about them, never by a name: the second Hermes is this process' own child
and leads a process group of its own; what left that group and lost its parent becomes this process' child (it is a
"child subreaper", Linux). A child's number is not given away before its parent has asked for its exit, so none of
the numbers used here can meanwhile mean another process.

One that starts another and ends, over and over, is gone from that list before it is reached. From Linux 6.12 on the
kernel ends all of them in one step: this process gives itself up the right to signal anybody but what it starts
(:meth:`Keeper.stand_apart`), and then "everybody I may signal" are the second Hermes and what came from it, nobody
else. Without that the list is read and worked off as fast as it goes, which ends a few such, not many at once.

The lock on the folder is taken before the start and handed to the second Hermes as an open file: it is free when the
earlier second Hermes and its keeper are gone, and not before, so no two of them ever share a folder.

It also stands between the second Hermes and the disk, as nobody but that profile waits for it here: what the second
Hermes prints comes through a pipe into a log of bounded size (:class:`Log`), its processes and open files are counted
(:meth:`Keeper.watch_processes`) and its folder is weighed (:meth:`Keeper.watch_folder`). Neither takes "I cannot look at
it" for "it is gone": what is there and does not let itself be looked at ends the second Hermes, and what it hides from
the scales shows in the space the disk has left (:meth:`Keeper.watch_disk`).

And between it and the ports of this machine: the kernel asks here for each of its sockets, and each gets the ports of its
share (``confine.make_sockets``).

A keeper that is killed itself takes the second Hermes with it (``confine.end_with``). What that one had started is the
broker's child then and ended there (:func:`end_strays`).
"""

import contextlib
import ctypes
import errno
import importlib.util
import json
import math
import os
import random
import shutil
import signal
import socket
import stat
import struct
import subprocess
import sys
import tempfile
import threading
import time

try:
    import fcntl
except ImportError:                                                 # Windows: no lock, the broker's port is one
    fcntl = None

_SUBREAPER = 36                                                     # prctl
_ENDING = 0x4                                                       # PF_EXITING, one of the flags in "stat"
TOO_DEEP = errno.ENAMETOOLONG, errno.ELOOP                          # what :func:`weigh` says of a folder made so
# What the kernel answers about a process that is gone, or that is not for this user to see. Any other error (no file may
# be opened any more, say) is this process' own trouble, and what it counts then would be wrong.
_NOT_SHOWN = FileNotFoundError, ProcessLookupError, PermissionError
POSIX = os.name == "posix"
LOOK = 0.5                                                          # seconds between two looks at the processes and
WEIGH = 5.0                                                         # the free space, and at least at the whole folder
OTHERS_FIRST = 8                                                    # looks: see Room
BLOCK = 4096                                                        # the least a file with something in it takes
GIVEN_OUT = "/proc/sys/net/ipv4/ip_local_port_range"                # the first and the last port of those (Linux)
_ATTRIBUTES = struct.Struct("=5I8s")                                # Linux' ``fsxattr``: flags, the size asked for, others
_SAYS, _TAKES, _HANDS_ON = 0x801C581F, 0x401C5820, 0x1000           # FS_IOC_FS…XATTR: get, set; FS_XFLAG_EXTSZINHERIT
# What a file system answers that does not know these, or not this use of them. Any other error is about the one folder,
# or about that moment: it is another user's, say, or the disk is full.
_NOT_THERE = errno.ENOTTY, errno.EOPNOTSUPP, errno.EINVAL, errno.ENOSYS
_STAYS: "dict[int, bool]" = {}                                      # file system (st_dev): see only_as_written


def say(**event) -> None:
    try:
        sys.stdout.write(json.dumps(event) + "\n")
        sys.stdout.flush()
    except OSError:                                                 # the broker is gone; its pipe is closed
        pass


class Keeper:
    def __init__(self, orders: dict) -> None:
        self.orders = orders
        self.guard = threading.Lock()
        self.gone = threading.Event()
        self.child = None
        self.reports, self.logs = [], []
        self.sockets, self.disk = None, None
        self.apart = False                                          # whether "everybody" means its own only

    # ── start ─────────────────────────────────────────────────────────────────────────────────────

    def take_folder(self) -> "int | None":
        """The folder's lock as an open file; waits for an earlier second Hermes that is on its way out."""
        if fcntl is None:
            return None
        self.open_up()
        regain(self.orders["lock"], folder=False)
        # Read-only: the second Hermes has it too, and could fill it with what nobody weighs.
        fd = os.open(self.orders["lock"], os.O_RDONLY | os.O_CREAT | os.O_CLOEXEC, 0o600)
        until = time.monotonic() + float(self.orders["lock_seconds"])
        while True:
            try:
                fcntl.flock(fd, fcntl.LOCK_EX | fcntl.LOCK_NB)
                return fd
            except OSError:
                if time.monotonic() >= until:
                    say(error="an earlier process still uses the folder", kind="folder_in_use")
                    os._exit(1)
                time.sleep(0.05)

    def open_up(self) -> None:
        """The folders that lead to the second Hermes' own, which others could close (:func:`regain`)."""
        for place in self.orders["way"]:
            regain(place)

    def stand_apart(self) -> None:
        """Before anything is started. Believed only when seen: the broker, which this process could signal a moment ago,
        is out of its reach. The kernel does not let anybody take that back."""
        broker = os.getppid()
        try:
            os.kill(broker, 0)
            _confine().signals_stay_below()
        except OSError:                                             # an older kernel, another system
            return
        try:
            os.kill(broker, 0)
        except PermissionError:
            self.apart = True

    def start(self) -> None:
        adopt_orphans()
        self.stand_apart()
        lock = self.take_folder()
        log = Log(self.orders["log"], int(self.orders["log_bytes"]))
        inside = dict(self.orders["inside"], parent=os.getpid())
        env, extra, read = dict(self.orders["env"]), {}, None
        if lock is not None:
            self.sockets = short_folder(self.orders["short_name"], self.orders["short_places"])
        if self.sockets:
            env["XDG_RUNTIME_DIR"] = self.sockets
            inside["for_sockets"] = [self.sockets]
        if POSIX:
            read, write = socket.socketpair()
            inside["report_fd"] = write.fileno()
            extra = {"start_new_session": True, "pass_fds": [fd for fd in (write.fileno(), lock) if fd is not None]}
        else:
            extra = {"creationflags": getattr(subprocess, "CREATE_NEW_PROCESS_GROUP", 0)}
        env[self.orders["inside_env"]] = json.dumps(inside)
        self.disk = Room((int(self.orders["folder_bytes"]), int(self.orders["folder_entries"])),     # before it can take any
                         _free(self.orders["places"][0]), self.orders["folder_has"], self.orders["disk_free"])
        with self.guard:
            self.child = subprocess.Popen(self.orders["argv"], env=env, cwd=self.orders["cwd"], bufsize=0,
                                          stdin=subprocess.DEVNULL, stdout=subprocess.PIPE, stderr=subprocess.STDOUT,
                                          **extra)
        say(pid=self.child.pid, first_out_of_memory=self._first_out_of_memory())
        self.logs.append(_beside(log.take, self.child.stdout))
        if read is not None:
            write.close()
            self.reports.append(_beside(self._report, read))
        _beside(self._watch, self.watch_processes)
        _beside(self._watch, self.watch_folder)
        _beside(self._watch, self.watch_disk)

    def _first_out_of_memory(self) -> bool:
        """Where the memory of the machine or container runs out, the kernel ends the process with the highest score:
        the second Hermes and what it starts, not the gateway. Raising it takes no privileges."""
        try:
            with open(f"/proc/{self.child.pid}/oom_score_adj", "w", encoding="ascii") as score:
                score.write("1000")
            return True
        except OSError:
            return False

    def _report(self, there: socket.socket) -> None:
        """What it says of its limits, and with that the open file by which it asks for its sockets."""
        with there:
            line, asked, *_ = socket.recv_fds(there, 1 << 16, 1)
            if asked:                                               # at once: it goes on only when it gets them
                _beside(self._make_sockets, asked[0])
            while line and not line.endswith(b"\n") and (more := there.recv(1 << 16)):
                line += more
        if line:
            say(limits=json.loads(line))

    def _make_sockets(self, asked: int) -> None:
        """Comes behind the gateway for the processor as the second Hermes does: that one says how often it has to."""
        with contextlib.suppress(OSError):
            os.setpriority(os.PRIO_PROCESS, threading.get_native_id(),
                           min(os.getpriority(os.PRIO_PROCESS, 0) + int(self.orders["inside"]["nice"]), 19))
        try:
            _confine().make_sockets(asked, self.orders["inside"]["ports"])
        except Exception as exc:                                    # health: allow BLE001 -- else it would wait forever
            self._too_much(f"no socket can be made for it: {exc!r}")

    # ── how much it takes ─────────────────────────────────────────────────────────────────────────

    def _watch(self, what) -> None:
        try:
            what()
        except Exception as exc:                                    # health: allow BLE001 -- else nobody would watch it
            self._too_much(f"it cannot be watched: {exc!r}")

    def watch_processes(self) -> None:
        """End it when it has more processes or open files than it may: what a container allows of the one, and the ports
        connections take of the other, are shared with the gateway. The same where one of its processes lives and does
        not let itself be looked into, seen at two looks in a row: a program nobody may read, but only run, is one, and
        a healthy second Hermes may have started such a one for a moment. And where the system gives out other ports by
        now than its share was made of, all of them at once: a share that is not among those counts for nothing to the
        kernel, and one of the old and one of the new could have the same port."""
        most, most_files, unseen = int(self.orders["processes"]), int(self.orders["open_files"]), 0
        given = self.orders.get("given_out")
        while not self.gone.wait(LOOK):
            if given and given_out() not in ("", given):
                return self._too_much("the system gives out other ports than when it started (ip_local_port_range), and it "
                                      "is to have a share of those")
            tasks, files, closed = below(most, most_files)
            unseen = unseen + 1 if closed else 0
            if tasks > most:
                return self._too_much(f"it had more than the {most} processes and threads it may (member_processes)")
            if files > most_files:
                return self._too_much(f"it had more than the {most_files} open files it may (member_open_files)")
            if unseen > 1:
                return self._too_much("one of its processes does not let itself be looked into, so nobody can say how "
                                      "many files it has open")

    def watch_folder(self) -> None:
        """End it when its folder has more in it than it may: the disk is shared with the gateway as well. Weighed as a
        whole every few seconds, or as rarely as that costs a fiftieth of the time; and at once when the disk lost half
        of what was left to it. With the folder go the files it has open that are in none any more. Those take no
        conversation with them, so the folder stays then.

        In the folder for sockets (:func:`short_folder`) one that is of use is an open file of some process: more than it
        may have of those cannot be, and as much room as if each of them were a file with something in it."""
        places, sockets = self.orders["places"], int(self.orders["open_files"])
        to_say = iter(places)                                       # each once, whatever comes of it
        most, most_entries = self.disk.may
        due, left, free = 0.0, most, None
        while not self.gone.wait(LOOK):
            if self.sockets:
                regain(self.sockets)
                if _holds_more(self.sockets, sockets * BLOCK, sockets):
                    return self._too_much("its folder for sockets holds other things")
            now = _free(places[0])
            if time.monotonic() < due and not (free and now[0] is not None and free - now[0] > left / 2):
                continue
            began, free = time.monotonic(), now[0]
            try:
                self.open_up()
                used, entries = weigh(places, most, most_entries)
            except OSError as exc:                                  # it made it so that nobody can look: no better
                # A new folder helps only against one that was made too deep: not against a disk with an error, or where
                # somebody closes it again and again, which may be another profile.
                deep = exc.errno in TOO_DEEP                        # its path is too long to be read by anybody
                return self._too_much(f"its folder cannot be looked through: {exc.strerror if deep else exc}", folder=deep)
            for place in to_say:
                if POSIX and not only_as_written(place, place):     # elsewhere nothing but a file's length is weighed
                    say(not_told=place)
            if used > most or entries > most_entries:
                what = f"{most >> 20} MiB it may (member_folder_mb)" if used > most \
                    else f"{most_entries} files it may (member_folder_files)"
                return self._too_much(f"its folder holds more than the {what}", folder=True)
            used += unnamed()
            if used > most:
                return self._too_much(f"its folder and the files it has open that are in no folder any more take more "
                                      f"than the {most >> 20} MiB it may (member_folder_mb)")
            # What was free before and after: what it writes or removes while it is weighed would count twice.
            self.disk.has(tuple(map(_least, now, _free(places[0]))), (used, entries))
            took = time.monotonic() - began
            due, left = began + took + max(WEIGH, 50 * took), most - used

    def watch_disk(self) -> None:
        """End it when the disk runs full: where it may be the reason (:class:`Room`), and in any case where less is left
        than has to be (``member_disk_free_mb``). Weighs nothing itself, as that can be made to take long. Nobody knows here who
        filled it, another program or another member profile.

        Not at regular times: somebody who waits for the end of a look would fill the disk between two of them and make
        room again, over and over, and be seen by nobody but those who find it full. One that wrote most of it when the disk
        was seen to be short, and once before, however long ago, is that one."""
        looks = seen = 0
        while not self.gone.wait(random.uniform(0, LOOK)):
            free = _free(self.orders["places"][0])
            size, files = self.disk.short(free)
            full = nearly_full(free, self.disk.least)
            if not (size or files or full):
                looks = 0
                continue
            looks, seen = looks + 1, seen + 1
            # Not at the first look: if it is its folder that grew, that is said, and what is done about it is another.
            if looks > OTHERS_FIRST or seen > 1 and self.disk.wrote_most(free):
                if full:
                    return self._too_much(f"the disk is nearly full: {full}")
                what = f"{size >> 20} MiB" if size else f"{files} files"
                return self._too_much(f"the disk runs full, and {what} of it went since it started. With its folder that "
                                      "is more than it may have, and it may be the one that has them")

    def _too_much(self, what: str, folder: bool = False) -> None:
        with self.guard:                                            # while it lives: before its exit is said
            say(too_much=what, **({"folder": True} if folder else {}))
        self._signal(signal.SIGKILL if POSIX else 0)

    # ── end ───────────────────────────────────────────────────────────────────────────────────────

    def _signal(self, number: int) -> None:
        """To the second Hermes' group, while its number is certainly its own (``_reap`` takes the same lock)."""
        with self.guard:
            if self.child is None:                                  # told to end before anything was started
                os._exit(0)
            if self.gone.is_set():
                return
            try:
                if POSIX:
                    os.killpg(self.child.pid, number)
                else:
                    subprocess.run(["taskkill", "/T", "/F", "/PID", str(self.child.pid)], check=False,
                                   stdin=subprocess.DEVNULL, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
            except OSError:
                pass

    def obey(self) -> None:
        """Reads the broker's orders until one of them, or the broker's end, is the end of the second Hermes."""
        while True:
            line = sys.stdin.readline().strip()
            if line in ("", "stop"):
                return self.end()
            if line == "kill":
                return self._signal(signal.SIGKILL if POSIX else 0)

    def end(self) -> None:
        if POSIX:
            self._signal(signal.SIGTERM)
            self.gone.wait(float(self.orders["end_seconds"]))
        self._signal(signal.SIGKILL if POSIX else 0)

    def wait(self) -> None:
        """Until the second Hermes and everything it started is gone. Its own end is said at once (a negative exit code:
        a signal), so that nobody waits for an answer of it while the rest is seen to."""
        if not POSIX:
            code = self.child.wait()
            self.gone.set()
            return say(exit=code)
        while True:
            dead = os.waitid(os.P_ALL, 0, os.WEXITED | os.WNOWAIT)
            if dead.si_pid != self.child.pid:
                os.waitpid(dead.si_pid, 0)                          # something it left behind, ended by itself
                continue
            with self.guard:
                try:
                    os.killpg(self.child.pid, signal.SIGKILL)       # the rest of its group
                except OSError:
                    pass
                self.gone.set()
                _, status = os.waitpid(self.child.pid, 0)
            for helper in self.reports:
                helper.join(1)                                      # its pipe has closed with the process
            say(exit=os.waitstatus_to_exitcode(status))
            self.end_the_rest()
            if self.sockets:
                try:
                    clear(self.sockets)
                except OSError as exc:                              # said once more by the next one, which does not start
                    print(exc, file=sys.stderr, flush=True)
            return None

    def end_the_rest(self) -> None:
        """What it started in groups of their own."""
        looks = 0
        while True:
            if self.apart:
                try:
                    os.kill(-1, signal.SIGKILL)                     # all it may signal: see stand_apart
                except OSError:                                     # there is none
                    pass
            if not end_strays() and _childless():
                return
            looks += 1
            if looks % 200 == 0:                                    # one the kernel cannot end yet, or too fast ones
                time.sleep(min(0.01 * 2 ** (looks // 2000), 1.0))


class Room:
    """What a disk has left, and what of it went. A file can be there without a name or an open file (mapped into memory,
    or on its way through a socket), and one that is moved about without a pause is not found where it was listed. None
    of that has to be known: the disk has less room. So when less is left than the second Hermes may have, all that went
    since it started counts with what it had, whoever took it. That ends one that had no part in it as well, but not
    before the one that had: one that wrote the most of what went last is ended at once, and the others only if that did
    not give the room back after a while (``OTHERS_FIRST``)."""

    def __init__(self, may: tuple, free: tuple, found: tuple, least: tuple) -> None:
        """Before it starts. ``may``: the bytes and files it may have; ``found``: what its folder has; ``least``: what has
        to be left of the disk."""
        self.least = least
        self.may, self.had, self.most, self.before = may, tuple(found), [-math.inf, -math.inf], (free[0], 0)
        self.has(free, found)

    def has(self, free: tuple, found: tuple) -> None:
        """Said whenever its folder was weighed."""
        there = free[0], None if free[2] is None else -free[2]      # used files, not free ones: see _free
        self.most = [most if left is None else max(most, left + has) for most, left, has in zip(self.most, there, found)]
        if not any(self.short(free)) and not nearly_full(free, self.least):
            self.before = free[0], written()

    def short(self, free: tuple) -> tuple:
        """How many bytes and files went since it started, where that counts, and 0 where not."""
        there = free[0], None if free[2] is None else -free[2]
        return tuple(most - now - had if now is not None and most - now > may > left else 0
                     for most, now, had, may, left in zip(self.most, there, self.had, self.may, free))

    def wrote_most(self, free: tuple) -> bool:
        """Of what went since there was room."""
        return None not in (free[0], self.before[0]) and 0 < self.before[0] - free[0] <= 2 * (written() - self.before[1])


def _beside(work, *args) -> threading.Thread:
    thread = threading.Thread(target=work, args=args, daemon=True)
    thread.start()
    return thread


def _childless() -> bool:
    """Whether this process has no child: the kernel's list of them leaves some out while others end."""
    try:
        os.waitid(os.P_ALL, 0, os.WEXITED | os.WNOHANG | os.WNOWAIT)
        return False
    except ChildProcessError:
        return True


def regain(place: str, *, folder: bool = True, at: "int | None" = None, below: str = "") -> None:
    """A folder or a file of the plugin's own is open to this user again, and to nobody else, as it was made. The second
    Hermes is the same user, and ``chmod`` is no matter of Landlock's: the filter of ``confine.py`` takes that from it,
    where there is one. The thing itself, never what a link in its place leads to; and with ``below``, a folder the
    second Hermes writes in, nothing outside of that: it can put a link in the place of any folder on the way. No error:
    where this cannot be done, whoever opens it next hears why."""
    kind, mode = (stat.S_ISDIR, 0o700) if folder else (stat.S_ISREG, 0o600)
    try:
        if not hasattr(os, "O_PATH"):                               # not Linux
            if POSIX and kind(os.stat(place, dir_fd=at, follow_symlinks=False).st_mode):
                os.chmod(place, mode, dir_fd=at, follow_symlinks=False)
            return
        fd = os.open(place, os.O_PATH | os.O_NOFOLLOW | os.O_CLOEXEC, dir_fd=at)     # opens nothing, needs no right
        try:
            info, itself = os.fstat(fd), f"/proc/{os.getpid()}/fd/{fd}"
            if kind(info.st_mode) and stat.S_IMODE(info.st_mode) != mode and (not below or _lies_in(itself, below)):
                os.chmod(itself, mode)
        finally:
            os.close(fd)
    except (OSError, NotImplementedError):
        pass


def _lies_in(itself: str, place: str) -> bool:
    """``itself``: an open file, as the link to it in ``/proc``."""
    return f"{os.readlink(itself)}/".startswith(f"{os.path.realpath(place)}/")


def only_as_written(folder: str, place: str) -> bool:
    """Have the file system set no room aside behind the end of the files in this folder as they grow. XFS does: up to
    twice as much as was written, for as long as somebody goes on writing and some minutes more. A second Hermes would be
    ended for room it did not fill. The scales cannot leave that room out: the disk has that much less, and one that
    writes a byte now and then keeps it so. Told to give out one block at a time, the file system sets none aside. A
    folder hands this on to all that is made in it; a file that had something in it before stays as it was made. Nothing
    outside of ``place``, as with :func:`regain`.

    False where that does not hold. Most file systems have no need to; one that sets room aside and cannot be told has it
    weighed with the rest. Some do not know the call, and some take it and leave the folder as it was, as ext4 does. Each
    one taken writes to the folder, so it is looked at whether it stayed, and that counts for the whole file system for as
    long as this process runs: where it did not stay, or is not known, nothing there is told or asked again. An error that
    is one folder's own says nothing about the others."""
    if not hasattr(os, "O_PATH"):                                   # not Linux
        return False
    try:
        fd = os.open(folder, os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW | os.O_CLOEXEC)
    except OSError:                                                 # gone, or closed: opened when it is listed
        return True
    disk = None
    try:
        disk = os.fstat(fd).st_dev                                  # need not be the one of the folder it lies in
        if not _STAYS.get(disk, True):
            return False
        told, attributes = _told(fd)
        if not told:
            if not _lies_in(f"/proc/{os.getpid()}/fd/{fd}", place):
                return True
            fcntl.ioctl(fd, _TAKES, attributes)
            told, _ = _told(fd)
        _STAYS.setdefault(disk, told)
        return told
    except OSError as exc:
        if exc.errno in _NOT_THERE:
            _STAYS.setdefault(disk, False)
        return False
    finally:
        os.close(fd)


def _told(fd: int) -> "tuple[bool, bytes]":
    """Whether files in this open folder are given one block at a time, and the attributes with which they would be."""
    fcntl.ioctl(fd, _SAYS, said := bytearray(_ATTRIBUTES.size))
    flags, size, *others = _ATTRIBUTES.unpack(said)
    block = os.fstatvfs(fd).f_bsize
    return bool(flags & _HANDS_ON) and size == block, _ATTRIBUTES.pack(flags | _HANDS_ON, block, *others)


def _confine():
    """``confine.py`` as a module of its own: this file is run by itself, with nothing of the plugin to import."""
    place = os.path.join(os.path.dirname(os.path.abspath(__file__)), "confine.py")
    spec = importlib.util.spec_from_file_location("ctx_discord_policy_confine", place)
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


class Log:
    """What the second Hermes prints, in two files of at most ``most`` bytes together: the one written and, beside it as
    ``….1``, the one before. Written by this process alone and never copied, so the bound holds at every moment, and one
    that prints without end is slowed down by it and holds nobody else up."""

    def __init__(self, path: str, most: int) -> None:
        self.path, self.each, self.size = path, max(most // 2, 1), 0
        self.begin()

    def begin(self) -> None:
        regain(os.path.realpath(os.path.dirname(self.path)))
        fresh = self.path + ".new"                                  # first: where there is none to be had, nothing changes
        fd = os.open(fresh, os.O_WRONLY | os.O_CREAT | os.O_TRUNC | os.O_APPEND, 0o600)
        try:
            if os.path.exists(self.path):
                os.replace(self.path, self.path + ".1")
            os.replace(fresh, self.path)
            os.dup2(fd, 2)                                          # an error of this process belongs there as well
        finally:                                                    # else each try, one for all that is read, costs one
            os.close(fd)
        self.size = 0

    def take(self, pipe) -> None:
        while data := pipe.read(65536):
            try:
                if self.size and self.size + len(data) > self.each:
                    self.begin()
                self.size += os.write(2, data[-self.each:])
            except OSError:                                         # a full disk: lost, and the pipe goes on being read
                pass


def weigh(places, most: float = math.inf, most_entries: float = math.inf, beside: int = 1) -> "tuple[int, int]":
    """The bytes on disk of everything below ``places``, and how many files and folders those are; counted no further
    than ``most`` of either. A file with two names counts twice, and room behind the end of a file counts like any other:
    so the file system is told to set none aside there (:func:`only_as_written`). A folder closed to its owner is opened.
    Raises ``OSError`` where one cannot be read all the same, or lies too deep (``TOO_DEEP``). Remembers nothing but the
    way down to where it is, however much there is. Each folder on that way is an open file, and half of those this
    process may have are for that, shared by the ``beside`` that weigh at a time: one folder that goes on and on down is
    too deep then, and takes none from the others."""
    total, count, way, down = 0, 0, [], _open_files() / (2 * beside)
    try:
        for place in places:
            only_as_written(place, place)
            way.append(_entries(place, place))
            while way and total <= most and count <= most_entries:
                entry = next(way[-1], None)
                if entry is None:
                    way.pop().close()
                    continue
                if (info := _looked_at(entry, place)) is None:
                    continue
                total += info.st_blocks * 512 if POSIX else info.st_size
                count += 1
                if stat.S_ISDIR(info.st_mode):
                    if len(way) >= down:
                        raise OSError(errno.ENAMETOOLONG, "too many folders, one in the other", place)
                    if _STAYS.get(info.st_dev, True):               # else it is not even opened for that: there can be many
                        only_as_written(entry.path, place)
                    way.append(_entries(entry.path, place))
    finally:
        for left in way:
            left.close()
    return total, count


def _looked_at(entry: os.DirEntry, place: str) -> "os.stat_result | None":
    """None: gone in the meantime. A folder that lets itself be listed and no more is opened."""
    with contextlib.suppress(FileNotFoundError):
        try:
            return entry.stat(follow_symlinks=False)
        except PermissionError:
            regain(os.path.dirname(entry.path), below=place)
            return entry.stat(follow_symlinks=False)
    return None


def _open_files() -> float:
    """How many files this process may have open."""
    with contextlib.suppress(ImportError, OSError, ValueError):
        import resource

        most = resource.getrlimit(resource.RLIMIT_NOFILE)[0]
        return math.inf if most == resource.RLIM_INFINITY else most
    return math.inf


def _holds_more(place: str, most: int, most_entries: int) -> bool:
    try:
        used, entries = weigh([place], most, most_entries)
    except OSError:
        return True
    return used > most or entries > most_entries


def clear(place: str) -> None:
    """Remove a folder with all in it, whatever was made of it: read-only, closed, or deeper than a path is long or than
    this process may have files open. So nobody goes down into it: what a folder in it holds is brought up beside that
    one, folder by folder. Raises ``OSError`` where something stays: else one after the other would, and the disk is not
    theirs to fill."""
    if not stat.S_ISDIR(os.lstat(place).st_mode):
        return os.unlink(place)
    if os.rename in os.supports_dir_fd:
        regain(place)
        top = os.open(place, os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW | os.O_CLOEXEC)
        try:
            stay, mark, number = set(), f".{os.getpid()}-{time.time_ns():x}-", 0
            while names := set(os.listdir(top)) - stay:
                for name in names:
                    try:
                        if _gone_but_a_folder(name, top):
                            continue
                        regain(name, at=top)
                        here = os.open(name, os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW | os.O_CLOEXEC, dir_fd=top)
                        try:
                            for below_it in os.listdir(here):
                                if not _gone_but_a_folder(below_it, here):
                                    regain(below_it, at=here)       # to be moved it has to be open
                                    number += 1
                                    os.rename(below_it, f"{mark}{number}", src_dir_fd=here, dst_dir_fd=top)
                        finally:
                            os.close(here)
                        os.rmdir(name, dir_fd=top)
                    except OSError:
                        stay.add(name)
        finally:
            os.close(top)
    shutil.rmtree(place, ignore_errors=True)
    if os.path.lexists(place):
        raise OSError(errno.ENOTEMPTY, "cannot be removed", place)


def _gone_but_a_folder(name: str, at: int) -> bool:
    """Remove what has this name there, but for a folder: whether that was it."""
    if stat.S_ISDIR(os.stat(name, dir_fd=at, follow_symlinks=False).st_mode):
        return False
    os.unlink(name, dir_fd=at)
    return True


def _entries(folder: str, place: str):
    """What is in it; nothing where it is gone. ``place``: what is weighed, and may be opened for that."""
    try:
        try:
            listed = os.scandir(folder)
        except PermissionError:
            regain(folder, below=place)
            listed = os.scandir(folder)
        with listed as entries:
            yield from entries
    except (FileNotFoundError, NotADirectoryError):
        return


def _free(place: str) -> "tuple[int | None, int | None, int | None]":
    """How many bytes and how many files more there is room for, and how many files there are; None where the system does
    not say. (XFS makes room for files as it needs it: how many more it could have goes down with every byte.)"""
    try:
        if not hasattr(os, "statvfs"):                              # Windows
            return shutil.disk_usage(place).free, None, None
        disk = os.statvfs(place)
        if not disk.f_blocks:                                       # some that are served by a program know of no size
            return None, None, None
        files = (disk.f_favail, disk.f_files - disk.f_ffree) if disk.f_files else (None, None)
        return disk.f_bavail * disk.f_frsize, *files
    except OSError:
        return None, None, None


def given_out() -> str:
    """The first and the last port of those the system gives out, as it says it; nothing where it does not."""
    try:
        with open(GIVEN_OUT, encoding="ascii") as said:
            return said.read().strip()
    except (OSError, ValueError):
        return ""


def nearly_full(free: tuple, least: tuple) -> str:
    """Whether less is left than has to be (``member_disk_free_mb``), in words. ``free``: as :func:`_free` says."""
    if free[0] is not None and free[0] < least[0]:
        return f"it has {free[0] >> 20} MiB left, and a start needs {least[0] >> 20}"
    if free[1] is not None and free[1] < least[1]:
        return f"it has room for {free[1]} more files, and a start needs {least[1]}"
    return ""


def _least(one: "int | None", other: "int | None") -> "int | None":
    return None if one is None or other is None else min(one, other)


def short_folder(name: str, places: list) -> "str | None":
    """A folder for sockets with a short path, of this user alone: a socket's path has about 100 characters at most, and
    the second Hermes' home lies deep. Hermes takes ``XDG_RUNTIME_DIR`` where its home is too long for one. ``name``
    begins the names of all that were made for the same home: what a killed keeper left is removed. Called with the
    home's lock held, so none of them is in use. Raises ``OSError`` where one cannot be removed."""
    for place in places:
        try:
            left = [e.path for e in os.scandir(place)
                    if e.name.startswith(name) and e.stat(follow_symlinks=False).st_uid == os.getuid()]
        except OSError:                                             # no such folder
            continue
        for path in left:
            clear(path)
        try:
            return tempfile.mkdtemp(prefix=name, dir=place)
        except OSError:                                             # not ours to write in
            continue
    return None


def open_enough() -> None:
    """As many open files as the system lets this process have. Weighing takes one for each folder on the way down, and
    somebody who makes a thousand of them, one in the other, would leave none for what else is done here meanwhile."""
    with contextlib.suppress(ImportError, OSError, ValueError):
        import resource

        hard = resource.getrlimit(resource.RLIMIT_NOFILE)[1]
        resource.setrlimit(resource.RLIMIT_NOFILE, (hard, hard))


def adopt_orphans() -> None:
    """Processes below this one that lose their parent become its children, not those of the system's first process
    (Linux; elsewhere they are out of reach)."""
    if sys.platform.startswith("linux"):
        ctypes.CDLL(None).prctl(_SUBREAPER, 1, 0, 0, 0)


def end_strays(but: "tuple | set" = ()) -> int:
    """End every child of this process except ``but``. How many there still were: called until there is none."""
    strays = [pid for pid in children() if pid not in but]
    for pid in strays:
        try:
            os.kill(pid, signal.SIGKILL)
            os.waitpid(pid, os.WNOHANG)
        except OSError:
            pass
    return len(strays)


def children() -> list:
    """The processes whose parent this one is."""
    return next(_family())[2]


def _family():
    """This process and everybody below it, one after the other: ``(pid, its threads, its children)``. One that is gone
    by the time it is looked at has neither, and comes all the same: it was there a moment ago, and where processes start
    another and end over and over there is another in its place."""
    me = os.getpid()
    listed = os.path.exists(f"/proc/{me}/task/{me}/children")
    parents = {} if listed else _parents()                          # a kernel without that list: all there are, slowly
    seen, left = set(), [me]
    while left:
        pid = left.pop()
        if pid in seen:
            continue
        seen.add(pid)
        try:
            threads = os.listdir(f"/proc/{pid}/task")
        except _NOT_SHOWN:
            if pid == me and os.path.isdir(f"/proc/{me}"):          # then nothing it says can be true
                raise
            threads = []
        found = parents.get(pid, [])
        for thread in threads if listed else ():
            try:
                with open(f"/proc/{pid}/task/{thread}/children", encoding="ascii") as names:
                    found += map(int, names.read().split())
            except _NOT_SHOWN:                                      # this thread has ended, and only that
                continue
        yield pid, threads, found
        left += found


def _parents() -> dict:
    """Who started whom, from all processes there are."""
    found = {}
    try:
        names = [n for n in os.listdir("/proc") if n.isdigit()]
    except FileNotFoundError:                                       # another system
        return found
    for name in names:
        if fields := _stat(f"/proc/{name}"):
            found.setdefault(int(fields[1]), []).append(int(name))
    return found


def _stat(place: str) -> list:
    """What the kernel says about a process or a thread, from its state on; nothing where it is gone."""
    try:
        with open(f"{place}/stat", encoding="utf-8", errors="replace") as said:
            return said.read().rpartition(")")[2].split()
    except _NOT_SHOWN:
        return []


def below(most: float = math.inf, most_files: float = math.inf) -> "tuple[int, int, bool]":
    """How many processes and threads there are below this process, how many files they have open, and whether one of
    them lives and does not let itself be looked into; counted no further than either limit. 0 where the system has no
    such lists. A dead one counts as long as nobody has asked for it: it still has a number, and those are few."""
    tasks, files, closed = 0, 0, False
    for pid, threads, _ in _below():
        tasks += max(len(threads), 1)
        opened = _opened(pid, threads)
        closed = closed or opened is None
        files += len(opened or ())
        if tasks > most or files > most_files:
            break
    return tasks, files, closed


def _below():
    family = _family()
    next(family)                                                    # this process itself
    return family


def _opened(pid: int, threads: list) -> "list | None":
    """What a process has open, as paths. All its threads have the same open (``confine.py`` lets none have its own); the
    first can have ended while others go on, and then says nothing. None: it lives, and does not say. A dead one that
    nobody has asked for yet has nothing open any more; kernels up to 7.0 at least refuse to list that."""
    lives = False
    if not threads:                                                 # gone, or hidden altogether
        try:
            os.kill(pid, 0)
            lives = True
        except OSError as exc:
            lives = not isinstance(exc, ProcessLookupError)
    for thread in threads:
        place = f"/proc/{pid}/task/{thread}"
        try:
            names = os.listdir(f"{place}/fd")
            if names:                                               # root is told their numbers, and may be told no more
                with contextlib.suppress(FileNotFoundError):
                    os.readlink(f"{place}/fd/{names[0]}")
        except _NOT_SHOWN:
            says = _stat(place)                                     # everybody may read that
            lives = lives or bool(says) and says[0] not in "ZX" and not int(says[6]) & _ENDING
            continue
        if names:
            return [f"{place}/fd/{name}" for name in names]
    return None if lives else []


def unnamed() -> int:
    """The bytes on disk of files that one of the processes below has open and that have no name any more: they are in no
    folder, and the disk has them until the last one that has them open is gone."""
    found = {}
    for pid, threads, _ in _below():
        for path in _opened(pid, threads) or ():
            with contextlib.suppress(*_NOT_SHOWN):                  # closed in the meantime
                info = os.stat(path)
                if stat.S_ISREG(info.st_mode) and not info.st_nlink and not os.readlink(path).startswith("/memfd:"):
                    found[info.st_dev, info.st_ino] = info.st_blocks * 512
    return sum(found.values())


def written() -> int:
    """How many bytes this process and those below have written, as far as the kernel says: a child's go to its parent
    when that asks for its end."""
    total = 0
    for pid, _, _ in _family():
        try:
            with open(f"/proc/{pid}/io", encoding="ascii") as said:
                each = dict(line.split(": ") for line in said.read().splitlines())
            total += max(int(each["wchar"]), int(each["write_bytes"]))
        except (*_NOT_SHOWN, KeyError, ValueError):
            continue
    return total


def main() -> None:
    line = sys.stdin.readline()
    if not line.strip():
        return
    open_enough()
    keeper = Keeper(json.loads(line))
    for name in ("SIGTERM", "SIGINT", "SIGHUP"):                    # ended itself: the second Hermes goes first
        if hasattr(signal, name):
            signal.signal(getattr(signal, name),
                          lambda *_: threading.Thread(target=keeper.end, daemon=True).start())
    threading.Thread(target=keeper.obey, daemon=True).start()
    try:
        keeper.start()
    except (OSError, ValueError) as exc:
        say(error=f"{type(exc).__name__}: {exc}", kind="not_started")
        os._exit(1)
    keeper.wait()
    for helper in keeper.logs:
        helper.join(1)                                              # its pipe has closed with the last process
    os._exit(0)                                                     # the other thread may still wait for a line


if __name__ == "__main__":
    main()
