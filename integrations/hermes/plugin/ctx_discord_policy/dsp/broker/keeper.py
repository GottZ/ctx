"""Between the broker and the second Hermes: starts it, and ends it with everything it started when told to, or when
the broker is gone, however it went (``kill -9`` included). Standard library only; started as ``python -P keeper.py``.

Standard input: one line of JSON, what to start; then ``stop`` (ask, wait, end) or ``kill`` (end now). Its end means the
broker is gone and counts as ``stop``: the kernel closes the pipe of a killed process. Standard output: one line of JSON
per event: ``{"pid": …}``, ``{"limits": …}``, ``{"exit": …}``, or ``{"error": …}`` where nothing was started.

Processes are ended by what the kernel says about them, never by a name: the second Hermes is this process' own child
and leads a process group of its own; what left that group and lost its parent becomes this process' child (it is a
"child subreaper", Linux). A child's number is not given away before its parent has asked for its exit, so none of
the numbers used here can meanwhile mean another process.

The lock on the folder is taken before the start and handed to the second Hermes as an open file: it is free when the
earlier second Hermes and its keeper are gone, and not before, so no two of them ever share a folder.

A keeper that is killed itself takes the second Hermes with it (``confine.end_with``). What that one had started is the
broker's child then and ended there (:func:`end_strays`).
"""

import ctypes
import json
import os
import shutil
import signal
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
        self.reporting = None
        self.sockets = None

    # ── start ─────────────────────────────────────────────────────────────────────────────────────

    def take_folder(self) -> "int | None":
        """The folder's lock as an open file; waits for an earlier second Hermes that is on its way out."""
        if fcntl is None:
            return None
        fd = os.open(self.orders["lock"], os.O_RDWR | os.O_CREAT | os.O_CLOEXEC, 0o600)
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

    def start(self) -> None:
        adopt_orphans()
        lock = self.take_folder()
        inside = dict(self.orders["inside"], parent=os.getpid())
        env, extra, read = dict(self.orders["env"]), {}, None
        if lock is not None:
            self.sockets = short_folder(self.orders["short_name"], self.orders["short_places"])
        if self.sockets:
            env["XDG_RUNTIME_DIR"] = self.sockets
            inside["writes"] = [*inside.get("writes", ()), self.sockets]
        if POSIX:
            read, write = os.pipe()
            inside["report_fd"] = write
            extra = {"start_new_session": True, "pass_fds": [fd for fd in (write, lock) if fd is not None]}
        else:
            extra = {"creationflags": getattr(subprocess, "CREATE_NEW_PROCESS_GROUP", 0)}
        env[self.orders["inside_env"]] = json.dumps(inside)
        with self.guard, open(self.orders["log"], "ab") as log:
            self.child = subprocess.Popen(self.orders["argv"], env=env, cwd=self.orders["cwd"],
                                          stdin=subprocess.DEVNULL, stdout=log, stderr=log, **extra)
        say(pid=self.child.pid, first_out_of_memory=self._first_out_of_memory())
        if read is not None:
            os.close(write)
            self.reporting = threading.Thread(target=self._report, args=(read,), daemon=True)
            self.reporting.start()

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

    def wait(self) -> int:
        """Until the second Hermes and everything it started is gone. Returns its exit code (negative: a signal)."""
        if not POSIX:
            code = self.child.wait()
            self.gone.set()
            return code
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
            while end_strays():                                     # what it started in groups of their own
                time.sleep(0.02)
            if self.sockets:
                shutil.rmtree(self.sockets, ignore_errors=True)
            return os.waitstatus_to_exitcode(status)


def short_folder(name: str, places: list) -> "str | None":
    """A folder for sockets with a short path, of this user alone: a socket's path has about 100 characters at most, and
    the second Hermes' home lies deep. Hermes takes ``XDG_RUNTIME_DIR`` where its home is too long for one. ``name``
    begins the names of all that were made for the same home: what a killed keeper left is removed. Called with the
    home's lock held, so none of them is in use."""
    for place in places:
        try:
            for left in os.scandir(place):
                if left.name.startswith(name) and left.stat(follow_symlinks=False).st_uid == os.getuid():
                    shutil.rmtree(left.path, ignore_errors=True)
            return tempfile.mkdtemp(prefix=name, dir=place)
        except OSError:                                             # no such folder, or not ours to write in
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
    code = keeper.wait()
    if keeper.reporting is not None:
        keeper.reporting.join(1)                                    # its pipe has closed with the process
    say(exit=code)
    sys.stdout.flush()
    os._exit(0)                                                     # the other thread may still wait for a line


if __name__ == "__main__":
    main()
