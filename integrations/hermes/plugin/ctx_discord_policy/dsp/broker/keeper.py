"""Between the broker and the second Hermes: starts it, and ends it with everything it started when told to, or when
the broker is gone, however it went (``kill -9`` included). Standard library only; started as ``python -P keeper.py``.

Standard input: one line of JSON, what to start; then ``stop`` (ask, wait, end) or ``kill`` (end now). Its end means the
broker is gone and counts as ``stop``: the kernel closes the pipe of a killed process. Standard output: one line of JSON
per event: ``{"pid": …}``, ``{"limits": …}``, ``{"too_much": …}``, ``{"exit": …}``, or ``{"error": …}`` where nothing was
started.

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
Hermes prints comes through a pipe into a log of bounded size (:class:`Log`), its folder is weighed and its processes
are counted (:meth:`Keeper.watch`).

A keeper that is killed itself takes the second Hermes with it (``confine.end_with``). What that one had started is the
broker's child then and ended there (:func:`end_strays`).
"""

import ctypes
import errno
import importlib.util
import json
import math
import os
import shutil
import signal
import stat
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
POSIX = os.name == "posix"
LOOK = 0.5                                                          # seconds between two looks at the processes and
WEIGH = 5.0                                                         # the free space, and at least at the whole folder
SOCKETS = 1 << 20, 1000                                             # bytes and files in the folder for sockets: Hermes
                                                                    # had one there, in a folder of its own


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
        self.sockets = None
        self.apart = False                                          # whether "everybody" means its own only

    # ── start ─────────────────────────────────────────────────────────────────────────────────────

    def take_folder(self) -> "int | None":
        """The folder's lock as an open file; waits for an earlier second Hermes that is on its way out."""
        if fcntl is None:
            return None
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
            read, write = os.pipe()
            inside["report_fd"] = write
            extra = {"start_new_session": True, "pass_fds": [fd for fd in (write, lock) if fd is not None]}
        else:
            extra = {"creationflags": getattr(subprocess, "CREATE_NEW_PROCESS_GROUP", 0)}
        env[self.orders["inside_env"]] = json.dumps(inside)
        with self.guard:
            self.child = subprocess.Popen(self.orders["argv"], env=env, cwd=self.orders["cwd"], bufsize=0,
                                          stdin=subprocess.DEVNULL, stdout=subprocess.PIPE, stderr=subprocess.STDOUT,
                                          **extra)
        say(pid=self.child.pid, first_out_of_memory=self._first_out_of_memory())
        self.logs.append(_beside(log.take, self.child.stdout))
        if read is not None:
            os.close(write)
            self.reports.append(_beside(self._report, read))
        _beside(self.watch_processes)
        _beside(self.watch_folder)

    def _first_out_of_memory(self) -> bool:
        """Where the memory of the machine or container runs out, the kernel ends the process with the highest score:
        the second Hermes and what it starts, not the gateway. Raising it takes no privileges."""
        try:
            with open(f"/proc/{self.child.pid}/oom_score_adj", "w", encoding="ascii") as score:
                score.write("1000")
            return True
        except OSError:
            return False

    def _report(self, fd: int) -> None:
        with os.fdopen(fd, encoding="utf-8", errors="replace") as lines:
            line = lines.readline()
        if line:
            say(limits=json.loads(line))

    # ── how much it takes ─────────────────────────────────────────────────────────────────────────

    def watch_processes(self) -> None:
        """End it when it has more processes or open files than it may: what a container allows of the one, and the ports
        connections take of the other, are shared with the gateway."""
        most, most_files = int(self.orders["processes"]), int(self.orders["open_files"])
        while not self.gone.wait(LOOK):
            tasks, files = below(most, most_files)
            if tasks > most or files > most_files:
                say(too_much=f"it had more than the {most} processes and threads it may (member_processes)"
                    if tasks > most else f"it had more than the {most_files} open files it may (member_open_files)")
                return self._signal(signal.SIGKILL if POSIX else 0)

    def watch_folder(self) -> None:
        """End it when its folder has more in it than it may: the disk is shared with the gateway as well. Weighed as a
        whole every few seconds, or as rarely as that costs a fiftieth of the time; and at once when the disk lost half
        of what was left to it."""
        places = self.orders["places"]
        most, most_entries = int(self.orders["folder_bytes"]), int(self.orders["folder_entries"])
        due, left, free = 0.0, most, None
        while not self.gone.wait(LOOK):
            if self.sockets and _holds_more(self.sockets, *SOCKETS):
                say(too_much="its folder for sockets holds other things")
                return self._signal(signal.SIGKILL if POSIX else 0)
            now = _free(places[0])
            if time.monotonic() < due and not (free and now and free - now > left / 2):
                continue
            began, free = time.monotonic(), now
            try:
                used, entries = weigh(places, most, most_entries)
            except OSError as exc:                                  # it made it so that nobody can look: no better
                say(too_much=f"its folder cannot be looked through: {exc}", folder=True)
                return self._signal(signal.SIGKILL if POSIX else 0)
            if used > most or entries > most_entries:
                what = f"{most >> 20} MiB" if used > most else f"{most_entries} files"
                say(too_much=f"its folder holds more than the {what} it may (member_folder_mb)", folder=True)
                return self._signal(signal.SIGKILL if POSIX else 0)
            took = time.monotonic() - began
            due, left = began + took + max(WEIGH, 50 * took), most - used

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
            if not end_strays():
                return
            looks += 1
            if looks % 200 == 0:                                    # one the kernel cannot end yet, or too fast ones
                time.sleep(min(0.01 * 2 ** (looks // 2000), 1.0))


def _beside(work, *args) -> threading.Thread:
    thread = threading.Thread(target=work, args=args, daemon=True)
    thread.start()
    return thread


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
        if os.path.exists(self.path):
            os.replace(self.path, self.path + ".1")
        fd = os.open(self.path, os.O_WRONLY | os.O_CREAT | os.O_TRUNC, 0o600)
        os.dup2(fd, 2)                                              # an error of this process belongs there as well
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


def weigh(places, most: float = math.inf, most_entries: float = math.inf) -> "tuple[int, int]":
    """The bytes on disk of everything below ``places``, and how many files and folders those are; counted no further
    than ``most`` of either. A file with two names counts twice. Raises ``OSError`` where a folder cannot be read, or
    lies too deep. Remembers nothing but the way down to where it is, however much there is."""
    total, count, way = 0, 0, []
    try:
        for place in places:
            way.append(_entries(place))
            while way and total <= most and count <= most_entries:
                entry = next(way[-1], None)
                if entry is None:
                    way.pop().close()
                    continue
                try:
                    info = entry.stat(follow_symlinks=False)
                except FileNotFoundError:                           # gone in the meantime
                    continue
                total += info.st_blocks * 512 if POSIX else info.st_size
                count += 1
                if stat.S_ISDIR(info.st_mode):
                    way.append(_entries(entry.path))
    finally:
        for left in way:
            left.close()
    return total, count


def _holds_more(place: str, most: int, most_entries: int) -> bool:
    try:
        used, entries = weigh([place], most, most_entries)
    except OSError:
        return True
    return used > most or entries > most_entries


def clear(place: str) -> None:
    """Remove a folder with all in it, whatever was made of it: read-only, closed, or deeper than a path is long. Raises
    ``OSError`` where something stays: else one after the other would, and the disk is not theirs to fill."""
    if hasattr(os, "fwalk"):
        if stat.S_ISDIR(os.lstat(place).st_mode):
            os.chmod(place, 0o700)
        for _, folders, _, here in os.fwalk(place):                 # each is opened to us before it is gone into
            for name in folders:
                try:
                    if stat.S_ISDIR(os.stat(name, dir_fd=here, follow_symlinks=False).st_mode):
                        os.chmod(name, 0o700, dir_fd=here)
                except OSError:
                    pass
    shutil.rmtree(place, ignore_errors=True)
    if os.path.lexists(place):
        raise OSError(errno.ENOTEMPTY, "cannot be removed", place)


def _entries(folder: str):
    """What is in it; nothing where it is gone."""
    try:
        with os.scandir(folder) as entries:
            yield from entries
    except (FileNotFoundError, NotADirectoryError):
        return


def _free(place: str) -> "int | None":
    try:
        return shutil.disk_usage(place).free
    except OSError:
        return None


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
    """The processes whose parent this one is, as the kernel lists them."""
    found, me = [], os.getpid()
    try:
        return _threads_and_children("self")[1]
    except OSError:                                                 # a kernel without that list: all there are, slowly
        pass
    try:
        names = [n for n in os.listdir("/proc") if n.isdigit()]
    except OSError:
        return found
    for name in names:
        try:
            with open(f"/proc/{name}/stat", encoding="utf-8", errors="replace") as stat:
                fields = stat.read().rpartition(")")[2].split()
        except OSError:
            continue
        if len(fields) > 1 and int(fields[1]) == me:
            found.append(int(name))
    return found


def _threads_and_children(pid: "int | str") -> "tuple[int, list]":
    threads, found = os.listdir(f"/proc/{pid}/task"), []
    for thread in threads:
        with open(f"/proc/{pid}/task/{thread}/children", encoding="ascii") as listed:
            found += map(int, listed.read().split())
    return len(threads), found


def below(most: int, most_files: int) -> "tuple[int, int]":
    """How many processes and threads this process' children, theirs and so on have, and how many open files; counted no
    further than either limit. 0 where the system has no such lists."""
    tasks, files, left = 0, 0, children()
    while left and tasks <= most and files <= most_files:
        pid = left.pop()
        try:
            threads, more = _threads_and_children(pid)
            files += len(os.listdir(f"/proc/{pid}/fd"))
        except OSError:                                             # gone in the meantime
            continue
        tasks += threads
        left += more
    return tasks, files


def main() -> None:
    line = sys.stdin.readline()
    if not line.strip():
        return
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
