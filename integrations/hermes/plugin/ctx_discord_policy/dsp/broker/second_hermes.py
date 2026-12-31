"""One member profile's second Hermes: started, watched, ended and replaced here, and nowhere else.

A Hermes gateway of its own with a home of its own, its API server on a free port of 127.0.0.1 as its only door. What
it may use is set by ``inside.py``; ``keeper.py`` ends it. This module decides *when*:

* **It counts as hung only when it neither answers nor works** (:class:`Watch`). One question without an answer says
  nothing: right after a start a healthy one was silent for more than 5 seconds. What separates the two is measured: a
  process that waits on a FIFO or a lock uses no processor time and wants none, one that starts uses a core.
* **A start that works is left alone** ten times as long as one that stands still (``member_start_seconds``). A member
  waits for a start no longer than that one time either way.
* **After an end the next one starts at once**, and after a second failure in a row with a pause that doubles, however
  often that goes wrong: whatever the reason is, the start works again once it is gone.
* **A folder is never removed here, and none is laid aside for a new one unless the operator allowed it**
  (``member_new_folders``, 0 by default). It is the only place where the members' conversations are, so what becomes of
  it is for the operator to say. Where it cannot be used the profile is held (:class:`Held`): its folder stays where it
  is, nothing is started, members are told to come back later, and it goes on by itself once that has changed.
* **Where the operator allowed it,** one that grew too large is laid aside (``set-aside/``), and after
  ``member_lives_before_new_folder`` in a row that answered nobody a new one is tried, once. Where that does no better the
  old one comes back: the folder was not the reason. Only an end of its own says something about its folder, while
  somebody waits for an answer, and only where nothing outside of it was seen to be missing (:meth:`_elsewhere`). Not one
  from outside, as by the kernel where memory runs out, nor one by its keeper for what it used too much of: another
  program, or another member profile, can bring that about (it fills the disk, or opens connections to it).
"""

from __future__ import annotations

import asyncio
import errno
import hashlib
import hmac
import json
import logging
import math
import os
import socket
import sys
import tempfile
import threading
import time
import weakref
from contextlib import suppress
from dataclasses import dataclass, field
from pathlib import Path
from typing import Any, Awaitable, Callable, Iterable, Mapping, NamedTuple, Optional

from ..second.memory import NO_MEMORY, takes_of
from . import confine
from .inside import ORDERS
from .keeper import TOO_DEEP, WEIGH, _free, adopt_orphans, end_strays, given_out, nearly_full, regain, weigh
from .runs import Runs
from .settings import GIB, Settings

logger = logging.getLogger("ctx_discord_policy.broker")

HERE = Path(__file__).resolve().parent
AT_WORK = 0.1           # of one core. Measured: 0.00 where a start waits on a FIFO, 0.03 idle, about 1 during a start
LEAST_FOLDER = 1 << 29  # 512 MiB: several times what a new folder has (settings.py), however full the disk is
LEAST_FILES = 30_000    # the same: a new one had 4 700 to 5 400
MOVING = ".moving"
_WITH_IT = ("runs.json", "run.limit.json")              # what was written down about a folder, beside it
_FOLDERS = ("home", "home/.git", "hermes", "tmp", "locks", "pycache", "managed")          # made in its folder
# What is wrong with a folder in which something lies where a folder or a file belongs, or that was closed to its owner.
MADE_WRONG = (errno.ELOOP, errno.ENOTDIR, errno.EEXIST, errno.EISDIR, errno.ENOTEMPTY, errno.EACCES)
PROCESSES = 71          # of one with ten answers at once (settings.py)
PATIENCE = 10           # times as long may a start take that works; it ends one that computes without end
TRY_AGAIN = 75          # how Hermes ends itself where its event loop got nowhere for long: "restart me" (EX_TEMPFAIL)
# What the operator is told where ``keeper.only_as_written`` does not hold, in the log and by ``status``.
NOT_TOLD = ("the file system of its folder could not be told to set no room aside behind growing files; where it does set some "
            "aside, that counts as part of the folder")
FROM_OUTSIDE = tuple(-n for n in (1, 2, 9, 15))         # exits by a signal nobody sends itself: HUP, INT, KILL, TERM
KILLED = -9
LOOK = 0.1              # seconds between two looks at the memory of one that runs. Measured: 0.25 % of a core
MIN_QUESTIONS = 3       # so many in a row without an answer before silence says anything

# The only names of the gateway's environment the second Hermes gets. Everything else there may be a key: the bot's
# token, the operators' providers.
PASSED_ENV = (
    "PATH", "LANG", "LANGUAGE", "LC_ALL", "LC_CTYPE", "TZ", "LOGNAME", "USER", "XDG_RUNTIME_DIR", "SSL_CERT_FILE",
    "SSL_CERT_DIR", "REQUESTS_CA_BUNDLE", "CURL_CA_BUNDLE", "NIX_SSL_CERT_FILE", "HTTP_PROXY", "HTTPS_PROXY",
    "ALL_PROXY", "NO_PROXY", "http_proxy", "https_proxy", "all_proxy", "no_proxy", "LD_LIBRARY_PATH",
    "HERMES_BUNDLED_PLUGINS", "HERMES_BUNDLED_SKILLS", "SYSTEMROOT", "WINDIR", "COMSPEC", "PATHEXT",
)


CERTIFICATES = ("SSL_CERT_FILE", "SSL_CERT_DIR", "REQUESTS_CA_BUNDLE", "CURL_CA_BUNDLE", "NIX_SSL_CERT_FILE")


class NoAnswer(Exception):
    """The second Hermes did not answer this one question."""


class Ended(Exception):
    """The second Hermes was ended while somebody waited for it."""


@dataclass(frozen=True)
class Member:
    """What one member profile's second Hermes is made of. The gateway's side fills it (``launch.py``)."""

    name: str
    folder: Path                                        # the plugin's own folder for it; ``run/`` below is its
    key: str                                            # what a request shows to reach this profile
    env: Mapping[str, str] = field(default_factory=dict)            # its provider keys: process environment only
    files: Mapping[str, str] = field(default_factory=dict)          # written into its home before each start
    code: tuple[str, ...] = ()                          # where Hermes is imported from
    keep_out: tuple[str, ...] = ()                      # what it must not reach: the Hermes root
    module: str = "hermes_cli.main"
    argv: tuple[str, ...] = ("hermes", "gateway", "run")
    path: str = ""                                      # a script instead of ``module`` (tests)


def second_key(key: str) -> str:
    """The second Hermes' own API key, made from the profile's. Never written down, and the same after every start:
    Hermes lets only the key that started a run settle it, so a new one would leave conversations waiting forever."""
    return hmac.new(key.encode(), b"ctx_discord_policy second hermes", hashlib.sha256).hexdigest()


def key_mark(key: str) -> str:
    """Tells one API key from another without giving it away."""
    return hashlib.sha256(b"mark " + second_key(key).encode()).hexdigest()[:12]


def memory_bytes(settings: Settings) -> int:
    """The address space one process of it may have: the setting, or a quarter of the machine's or the container's
    memory, not less than 2 GiB (Hermes had 1.1 with ten answers at once) and not more than 6."""
    if settings.member_memory_mb:
        return settings.member_memory_mb << 20
    found = []
    for path in ("/sys/fs/cgroup/memory.max", "/sys/fs/cgroup/memory/memory.limit_in_bytes"):
        try:
            found.append(int(Path(path).read_text(encoding="ascii")))
        except (OSError, ValueError):                               # no such limit ("max"), or no such system
            pass
    try:
        found.append(os.sysconf("SC_PHYS_PAGES") * os.sysconf("SC_PAGE_SIZE"))
    except (OSError, ValueError, AttributeError):
        pass
    return max(2 * GIB, min(6 * GIB, min(found, default=0) // 4))


class Space(NamedTuple):
    """How a profile's folder and the disk stand to each other, each in bytes and in files."""

    has: tuple[int, int]
    may: tuple[int, int]                                # as things are now
    given: tuple[int, int]                              # at best: what it may once whatever fills the disk has gone
    free: tuple[Optional[int], Optional[int]]           # None: the system does not say
    trouble: Optional[OSError] = None                   # it cannot be looked through

    def fits(self) -> bool:
        return self.trouble is None and all(has <= may for has, may in zip(self.has, self.may))


def folder_room(settings: Settings, folder: Path, members: int,
                before: tuple[float, float] = (math.inf, math.inf)) -> Space:
    """What its folder holds and the most it may: a quarter of the space there is for it (what is free and what it has
    already), shared with the other member profiles; or the settings.

    ``before``: what it was given for the last start (infinite: nobody knows). Where another program took so much since
    then that a quarter is less than it has, that is no fault of its own, and no reason not to start: it may go up to
    what it was given, by a quarter of what is free at a time."""
    free, trouble, share = _free(str(folder))[:2], None, 4 * max(members, 1)
    try:
        has = weigh([folder], beside=max(members, 1))
    except OSError as exc:
        has, trouble = (0, 0), exc
    may, given = [], []
    for left, holds, least, earlier, asked in zip(free, has, (LEAST_FOLDER, LEAST_FILES), before, (
            settings.member_folder_mb << 20, settings.member_folder_files)):
        if asked or left is None:
            may.append(asked or sys.maxsize)
            given.append(may[-1])
            continue
        quarter, further = max(least, (left + holds) // share), holds + left // share
        given.append(max(quarter, further if earlier == math.inf else int(earlier)))
        may.append(max(quarter, min(given[-1], further)))
    return Space(has, (may[0], may[1]), (given[0], given[1]), free, trouble)


def no_room_for_another(free: tuple[Optional[int], Optional[int]], least: tuple[int, int]) -> str:
    """Why there is none beside the folder, in words; empty where there is. ``free``, ``least``: what the disk has left,
    and what of it always has to be (``member_disk_free_mb``). That is what a new folder has after its first answer, and
    with less than that left beside it, it is ended: so twice as much has to be there."""
    if free[0] is not None and free[0] < 2 * least[0]:
        return f"the disk has room for {free[0] >> 20} MiB, and another folder needs {2 * least[0] >> 20} MiB"
    if free[1] is not None and free[1] < 2 * least[1]:
        return f"the disk has room for {free[1]} files, and another folder needs {2 * least[1]} files"
    return ""


class Reserve:
    """Room on the gateway's disk for the gateway, as much as a start needs, held by a file while a second Hermes runs.
    One that writes as fast as the disk takes it has filled that before it is ended (its keeper looks twice a second),
    and its folder stays. Then this is given back: the gateway can write, and so can the broker, to say what is the
    matter."""

    def __init__(self, folder: Optional[Path], least: tuple[int, int]) -> None:
        """``least``: what has to be left of the disk, in bytes and files. Without a folder: no reserve is asked for."""
        self.least = least
        self.file, self.users, self._lock = folder and Path(folder) / "reserve", set(), threading.Lock()
        self._over = False
        if self.file:                                   # one that a broker which ended had not made to the end
            with suppress(OSError):
                self.file.with_name("reserve.new").unlink()

    def take(self, user: str) -> str:
        """Before a start of ``user``'s, until :meth:`let_go`. Why there is none, in words."""
        with self._lock:
            if self._over:                              # a start that nobody waits for any more goes on in its thread
                return "the broker is ending"
            if not (why := self._make()):
                self.users.add(user)
            return why

    def let_go(self, user: str) -> None:
        with self._lock:
            self.users.discard(user)

    def _make(self) -> str:
        if not self.file:
            return ""
        with suppress(OSError):
            if self.file.stat().st_size >= self.least[0]:
                return ""
        free = _free(str(self.file.parent))[0]
        if free is not None and free < 2 * self.least[0]:
            return f"it has {free >> 20} MiB left, and a start needs {self.least[0] >> 20}, and as many in reserve"
        fresh = self.file.with_name("reserve.new")
        try:
            with open(fresh, "wb") as file:
                if hasattr(os, "posix_fallocate"):
                    os.posix_fallocate(file.fileno(), 0, self.least[0])
                else:
                    for _ in range(self.least[0] >> 20):
                        file.write(os.urandom(1 << 20))
            os.replace(fresh, self.file)
        except OSError as exc:
            with suppress(OSError):
                fresh.unlink()
            return f"there is no reserve to be had: {exc}"
        return ""

    def give_back(self, now: bool = False) -> None:
        """Where the disk is nearly full and no second Hermes is left that could take it, or ``now``, for good."""
        with self._lock:
            self._over = self._over or now
            if self.file and (now or not self.users and nearly_full(_free(str(self.file.parent)), self.least)):
                with suppress(OSError):
                    self.file.unlink()


class Port:
    """The port of 127.0.0.1 a member profile's second Hermes has, and the next one after it: from the first start to the
    end of the broker it is nobody else's. One that was looked up, given back and opened by the second Hermes seconds
    later could be taken in between, by whoever takes all there are: every connection has one, too.

    Linux: a socket of this process stays bound to it and does not listen. Then the kernel picks this port for nobody,
    neither for a connection nor for a program that asks for any, and lets in beside it who asks for this one and sets
    ``SO_REUSEADDR``, as Hermes does. Another second Hermes that did the same is stopped by Landlock and the filter
    (``confine.py``), and any other program would have to mean it. Where one is there all the same, the next start gets
    another port: the one that is kept beside the first for that (``spare``). Those that run were shut out from both when
    they started (:meth:`all`), and nothing can be added to that later. (Elsewhere none can be kept like that, and each
    start gets one of its own.)"""

    def __init__(self) -> None:
        self.number, self._kept = 0, None               # type: int, Optional[socket.socket]
        self.spare, self._spare = 0, None               # type: int, Optional[socket.socket]

    def take(self) -> int:
        """Raises ``OSError`` where the machine has none left."""
        if self._spare is None or self.lost(self.spare):
            _close(self._spare)
            self.spare, self._spare = 0, None
        if self._kept is None or self.lost():
            _close(self._kept)
            self.number, self._kept, self.spare, self._spare = self.spare, self._spare, 0, None
            if self._kept is None:
                self.number, self._kept = _a_port()
        if self._kept is not None and self._spare is None:
            with suppress(OSError):                     # looked for again before the next start
                self.spare, self._spare = _a_port()
        return self.number

    def all(self) -> list[int]:
        """Where its second Hermes is, or will be."""
        return [number for number in (self.number, self.spare) if number]

    def lost(self, number: int = 0) -> bool:
        """While no second Hermes has it: whether somebody else does, who listens there or is connected from there."""
        try:
            with socket.socket() as sock:
                if os.name == "posix":
                    sock.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
                sock.bind(("127.0.0.1", number or self.number))
        except OSError as exc:                          # another error is this process' own trouble, and says nothing
            return exc.errno == errno.EADDRINUSE
        return False

    def let_go(self) -> None:
        for kept in (self._kept, self._spare):
            _close(kept)
        self.number, self._kept, self.spare, self._spare = 0, None, 0, None


def _a_port() -> tuple[int, Optional[socket.socket]]:
    """One that nobody has, and the socket that keeps it; None where none can."""
    kept, number = socket.socket(), 0
    try:
        if os.name == "posix":
            kept.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
        kept.bind(("127.0.0.1", 0))
        number = int(kept.getsockname()[1])
    finally:
        if not (number and sys.platform.startswith("linux")):
            kept.close()
    return number, kept if sys.platform.startswith("linux") else None


def _close(kept: Optional[socket.socket]) -> None:
    if kept is not None:
        kept.close()


def share_of_ports(which: int, members: int, given: str) -> Optional[tuple[int, int]]:
    """The first and the last port of those that the system may give to the sockets of member profile number ``which``: of
    those it gives out (``given``: ``keeper.given_out``) all together a quarter, shared between the member profiles, as
    with the disk. The rest is out of their reach, whatever they do (``confine.ask_for_sockets``), and so is each other's
    part. None: the system does not say (it is not Linux). Raises ``OSError`` where that is not one for each."""
    try:
        first, last = map(int, given.split())
    except ValueError:
        return None
    each = (last - first + 1) // (4 * max(members, 1))
    if not each:
        raise OSError(errno.EADDRNOTAVAIL, f"the system gives out {last - first + 1} (ip_local_port_range), and a quarter of "
                                           f"those is not one for each of {members} member profiles")
    return first + which * each, first + (which + 1) * each - 1


def processes_left(mine: str = "/proc/self/cgroup", groups: str = "/sys/fs/cgroup") -> float:
    """How many processes and threads more the containers or services this process is in may have (Linux)."""
    left = math.inf
    try:
        with open(mine, encoding="utf-8") as said:
            place = next((line.strip()[3:] for line in said if line.startswith("0::")), "/")
        for group in (Path(place), *Path(place).parents):
            here = Path(groups) / str(group).lstrip("/")
            with suppress(OSError, ValueError):         # no limit here ("max"), or none can be set
                left = min(left, int((here / "pids.max").read_text()) - int((here / "pids.current").read_text()))
    except OSError:
        pass
    return left


def used_seconds(pid: int) -> Optional[float]:
    """The processor time the process has used so far; None where the system does not say."""
    try:
        with open(f"/proc/{pid}/stat", encoding="utf-8", errors="replace") as stat:
            fields = stat.read().rpartition(")")[2].split()
        return (int(fields[11]) + int(fields[12])) / os.sysconf("SC_CLK_TCK")
    except (OSError, ValueError, IndexError):
        return None


def address_space(pid: int) -> Optional[tuple[int, int]]:
    """How many bytes of it the process has, and has had at the most (Linux). None where the system does not say, or it has ended."""
    with suppress(OSError, ValueError, KeyError):
        with open(f"/proc/{pid}/status", encoding="utf-8", errors="replace") as said:
            sizes = {line[:6]: int(line.split()[1]) << 10 for line in said if line.startswith(("VmSize", "VmPeak"))}
        return sizes["VmSize"], sizes["VmPeak"]
    return None


def was_full(pid: int, limit: int) -> bool:
    """Whether the process has had less left of the ``limit`` bytes it may have than a message takes in it, so than the plugin in it
    looks for before it says that there is room (:func:`dsp.second.memory.room_for`, which asks for nothing that is not there). At any time: what it stands still for does not
    come back when others in it have given back what they took. False where the system does not say."""
    return (said := address_space(pid)) is not None and limit - said[1] < takes_of()


def memory_events(mine: str = "/proc/self/cgroup", groups: str = "/sys/fs/cgroup") -> Optional[Path]:
    """Where the kernel counts what befell the container or service this process is in for want of memory (Linux, cgroup v2). None
    where it does not."""
    with suppress(OSError, StopIteration):
        with open(mine, encoding="utf-8") as said:
            place = Path(next(line.strip()[3:] for line in said if line.startswith("0::")))
        return next(file for group in (place, *place.parents)
                    if (file := Path(groups) / str(group).lstrip("/") / "memory.events").exists())
    return None


def kills_for_memory(events: Optional[Path]) -> Optional[int]:
    """How many processes there the kernel has ended for want of memory, that of the container or that of the machine. None where that
    cannot be read, which is not the same as none."""
    with suppress(OSError, ValueError, StopIteration):
        if events is not None:
            return int(next(line.split()[1] for line in events.read_text(encoding="ascii").splitlines() if line.startswith("oom_kill ")))
    return None


def wants_to_run(pid: int) -> bool:
    """Whether one of its threads runs, or would if it were given a processor or its disk answered. One that waits for
    a FIFO, a lock or a message sleeps."""
    try:
        threads = os.listdir(f"/proc/{pid}/task")
    except OSError:
        return False
    for thread in threads:
        try:
            with open(f"/proc/{pid}/task/{thread}/stat", encoding="utf-8", errors="replace") as stat:
                if stat.read().rpartition(")")[2].split()[0] in "RD":
                    return True
        except (OSError, IndexError):
            continue
    return False


class Work:
    """How much a process works, from now on: the processor time it uses, and the time it was seen wanting some. The
    second belongs to it: on a machine or in a container with too much to do, a healthy process gets next to nothing."""

    def __init__(self, pid: int, clock: Callable[[], float] = time.monotonic,
                 used: Callable[[int], Optional[float]] = used_seconds,
                 wants: Callable[[int], bool] = wants_to_run) -> None:
        self.pid, self._clock, self._used, self._wants = pid, clock, used, wants
        self.began = self._seen = clock()
        self._first, self._wanted = used(pid), 0.0

    def look(self) -> None:
        now = self._clock()
        if self._wants(self.pid):
            self._wanted += now - self._seen
        self._seen = now

    def enough(self) -> Optional[bool]:
        """Whether it works, on the whole of the time looked at. None where the system does not say, or it is gone."""
        used = self._used(self.pid)
        if used is None or self._first is None:
            return None
        return used - self._first + self._wanted >= AT_WORK * (self._clock() - self.began)

    def computes(self) -> bool:
        """Whether it has used a processor for more than half of that time, as while Hermes makes a picture smaller, which takes one
        all the time. What it wanted does not count: one that only waits is seen at work whenever it has just been asked how it is."""
        used = self._used(self.pid)
        return used is not None and self._first is not None and used - self._first > (self._clock() - self.began) / 2


class Watch:
    """Whether the second Hermes still lives, from the questions put to it and the work it does.

    The clock runs from the first question that went unanswered, not from the last answer: a broker that was itself
    held up has asked nothing in that time and knows nothing."""

    def __init__(self, pid: int, silence: float, clock: Callable[[], float] = time.monotonic,
                 work: Callable[[int], Work] = Work) -> None:
        self.pid, self.silence, self._clock, self._new_work = pid, silence, clock, work
        self.missed = 0
        self.works = False                              # while it is silent, at the last look
        self.replaced = False                           # another process has its port
        self.since: Optional[float] = None              # of the first question it owes an answer to, or since it was last seen to work
        self.owes: Optional[float] = None               # and of the first one, whatever it has done since
        self._work: Optional[Work] = None

    def heard(self) -> None:
        self.since, self.owes, self._work, self.missed, self.works = None, None, None, 0, False

    def not_heard(self, asked_at: float) -> None:
        if self.since is None or self._work is None:
            self.since, self._work, self.missed = asked_at, self._new_work(self.pid), 0
        self.owes = asked_at if self.owes is None else self.owes
        self._work.look()
        if (works := self._work.enough()) is not None:  # it may be gone already, and that not be said yet
            self.works = works
        self.missed += 1

    def silent(self) -> bool:
        """Whether it has answered nothing for so long, whatever it does. One question alone says nothing."""
        return self.owes is not None and self._clock() - self.owes >= self.silence

    def hung(self) -> bool:
        if self.replaced:
            return True
        if self.since is None or self._work is None or self.missed < MIN_QUESTIONS \
                or self._clock() - self.since < self.silence:
            return False
        if self._work.enough():                         # look at the next while
            self.since, self._work, self.missed = self._clock(), self._new_work(self.pid), 0
            return False
        return True


class Life:
    """One running second Hermes, from its start to its end."""

    def __init__(self, member: Member, settings: Settings, port: int, process: asyncio.subprocess.Process,
                 pid: int, last: Optional["Life"] = None) -> None:
        """``last``: the one before it, for what that has read of the kernel's count where it cannot be read now."""
        self.member, self.settings, self.port, self.process, self.pid = member, settings, port, process, pid
        self.watch = Watch(pid, settings.member_silence_seconds)
        self.limits: dict[str, Any] = {}
        self.started = time.monotonic()
        self.ended = asyncio.Event()                    # no longer to be used; the process may still be on its way out
        self.over = asyncio.Event()                     # the keeper has said that nothing of it is left
        self.why = ""
        self.full = False                               # it ended for want of memory and could not say so itself
        self.unsure = False                             # it was killed, and whether by the kernel for that cannot be said
        self._events = memory_events()
        self._peak, self._kills = 0, kills_for_memory(self._events)
        if self._kills is None and last is not None and self._events in (None, last._events):
            self._events, self._kills = last._events, last._kills
        self._compared = False                          # at the last look the count could be held against an earlier one
        self._full_at = self._kill_at = -math.inf       # when that was last seen, and when the kernel last ended somebody for it
        self.exit: Optional[int] = None
        self.asked = self.answered = 0                  # turns
        self.took = 1.0                                 # its start, in seconds
        self._http: Any = None

    async def ask(self, method: str, path: str, body: Any = None, *, headers: Optional[dict[str, str]] = None,
                  seconds: float = 0, with_key: bool = True) -> tuple[int, dict[str, Any]]:
        """One question to its API: ``(status, answer)``. Raises :class:`NoAnswer`, or :class:`Ended`. Waits
        ``seconds``, where given and less than it would by itself. Nothing is sent to another process that has its
        port (:func:`_only_to`), nor where it says that the answer is (a redirect): this process may connect to where the
        second Hermes may not."""
        import aiohttp

        if self.ended.is_set():
            raise Ended(self.why)
        if self._http is None:
            self._http = aiohttp.ClientSession(
                base_url=f"http://127.0.0.1:{self.port}", connector=_only_to(self))
        if with_key:
            headers = {**(headers or {}), "Authorization": f"Bearer {second_key(self.member.key)}"}
        usual = self.settings.member_silence_seconds / (2 * MIN_QUESTIONS)
        timeout = aiohttp.ClientTimeout(total=max(0.05, min(seconds, usual)) if seconds else usual)
        most, asked_at = self.settings.member_answer_bytes, time.monotonic()
        try:
            async with self._http.request(method, path, json=body, headers=headers, timeout=timeout,
                                          allow_redirects=False) as answer:
                raw = b""
                async for part in answer.content.iter_any():
                    raw += part
                    if len(raw) > most:
                        break
                status = answer.status
        except (aiohttp.ClientError, asyncio.TimeoutError, OSError) as exc:
            if self.ended.is_set():
                raise Ended(self.why) from exc
            self.watch.not_heard(asked_at)
            raise NoAnswer(f"{method} {path}: {type(exc).__name__}") from exc
        self.watch.heard()
        if len(raw) > most:
            return 507, {"error": f"an answer of more than {most} bytes"}
        try:
            data = json.loads(raw)
        except ValueError:
            data = {}
        return status, data if isinstance(data, dict) else {}

    def killed(self) -> bool:
        """Whether it went by a signal from outside, or its keeper did (then nobody has said how it went), or because it
        got too little of a processor: it wanted to work to the last. One that something in its folder holds up ends the
        same way, but wants none. One that says itself that it has used up its memory has not got too much in its folder,
        either. One that broke off with its memory full (``full``) is counted, and no more: its folder may be what fills it."""
        return self.exit is None or self.exit in (*FROM_OUTSIDE, NO_MEMORY) or self.exit == TRY_AGAIN and self.watch.works

    def look(self) -> None:
        """How much of its memory it has left. Asked over and over while it runs: once it has ended nobody can say it. Less than a
        message takes counts as full (:func:`was_full`), now or for a moment since the last look."""
        now, may = time.monotonic(), self.limits.get("memory_bytes")
        if self.exit is None and may and (said := address_space(self.pid)):
            has, peak = said
            if may - (peak if peak > self._peak else has) < takes_of():
                self._full_at = now
            self._peak = peak
        self._events = self._events or memory_events()
        kills, before = kills_for_memory(self._events), self._kills
        self._compared = None not in (kills, before)    # one that could be read says nothing by itself
        if self._compared and kills not in (0, before):                 # more, or some since the count began again
            self._kill_at = now
        self._kills = before if kills is None else kills

    def broke_off_full(self) -> bool:
        """Whether it has just ended for want of memory without saying so. A library that gets none aborts the process, a stack that
        cannot grow ends it as well, and an error nobody caught does: so not by how it ended, but by what was seen right before. An end
        takes ``member_end_seconds`` at the most. One that somebody else has killed is none, but where that is the kernel, for that: which
        of the two it was is not said, so any SIGKILL right after the kernel ended something here for that counts."""
        self.look()
        lately = time.monotonic() - max(self.settings.member_end_seconds, 1.0)
        if self.exit == KILLED:
            self.unsure = self._kill_at < lately and not self._compared
            return self._kill_at >= lately
        return self.exit not in FROM_OUTSIDE and self._full_at >= lately

    async def pause(self, seconds: float) -> None:
        """Wait, or until it is ended."""
        try:
            await asyncio.wait_for(self.ended.wait(), seconds)
        except asyncio.TimeoutError:
            return
        raise Ended(self.why)

    async def close(self) -> None:
        if self._http is not None:
            await self._http.close()


def _only_to(life: Life) -> Any:
    """Connections to ``life``'s port that are given out only when the process at the other end is that one, looked at
    once for each, before anything is sent on it. The port of a second Hermes that just died may be another's by now,
    and what is sent there is the key and a member's message."""
    import aiohttp

    class OnlyTo(aiohttp.TCPConnector):
        known: Any = weakref.WeakSet()                  # those looked at; one is used for many questions

        async def connect(self, *args: Any, **kwargs: Any) -> Any:
            link = await super().connect(*args, **kwargs)
            if link.transport not in self.known:
                try:
                    its_own = await asyncio.to_thread(listens, life.pid, life.port)
                    if link.transport is None:
                        raise ProcessLookupError        # hung up in the meantime: it has too many, or is on its way out
                except ProcessLookupError as exc:       # its keeper will say how it went
                    link.close()
                    raise aiohttp.ClientConnectionError("it has ended") from exc
                if its_own is False:
                    life.watch.replaced = True
                    link.close()
                    raise aiohttp.ClientConnectionError("another process has its port")
                self.known.add(link.transport)
            return link

    return OnlyTo(limit=0)


async def _nothing(life: Life) -> None:
    return None


class SecondHermes:
    """The second Hermes of one member profile. All methods run on the broker's event loop."""

    def __init__(self, member: Member, settings: Settings, changed: Callable[[], None] = lambda: None,
                 on_up: Callable[[Life], Awaitable[None]] = _nothing, members: int = 1,
                 top: Optional[Path] = None, reserve: Optional[Reserve] = None,
                 shut: Callable[[], Iterable[int]] = tuple, which: int = 0) -> None:
        """``top``: the plugin's folder for all of them, where the member's lies in it. ``shut``: the ports of the broker and
        of all of them, asked for before each start. ``which``: its number among the ``members``, from 0."""
        self.shut, self.which, self._short = shut, which, ""        # _short: what was seen to be missing while it started
        self.reserve = reserve or Reserve(None, settings.disk_free())
        self.port = Port()
        self.member, self.settings, self.changed, self.on_up, self.members = member, settings, changed, on_up, members
        self.folder = Path(member.folder)
        self.way = _open_way(top or self.folder, self.folder)
        self.folder.mkdir(parents=True, exist_ok=True, mode=0o700)
        self.run = self.folder / "run"
        self.aside = self.folder / "set-aside"
        self._said: dict[str, dict[str, str]] = {}      # why each one lies there
        self.limit = self.folder / "run.limit.json"
        self.open_to_us()
        self.life: Optional[Life] = None
        self._last: Optional[Life] = None               # that, or the one before it, also where it was never up
        self.state = "down"                             # down, starting, up, paused, held, asleep, closed
        self.since = time.time()                        # when it came to that
        self.why = ""                                   # the last end or failure, in words
        self.starts = self.ran_out = 0                  # and how many of them ended for want of memory
        self.failures = 0                               # in a row: starts that failed, ones that answered nobody
        self.fruitless = 0                              # those of them its folder may be the reason of
        with suppress(OSError, Held):                   # done again before each start, which says what is wrong
            self._tidy()
        self.runs = Runs(self.folder / "runs.json", self.way)
        # Of a new folder since the last answer: "", "new" or "over". A broker that ended in the middle of one goes on
        # with it: which one was laid aside for it, and comes back if it does no better, is written down.
        self.on_trial = self.folder / "run.on-trial"
        self.old, self.trial = None, ""
        with suppress(OSError):                         # read again before each start
            self._see_trial()
        self.trial_began = 0                            # with so many of them
        self.grew = self.folder / "run.grew-too-large"  # written down: a broker that ends now leaves it to the next one
        self.outgrown = self.grew.exists()              # its folder grew beyond what it may hold
        # What its folder might hold, in bytes and files, written down before each start: a folder that has more now grew
        # in the meantime, whoever was there to see it. One that has more than it may now, but no more than that, did not.
        self._might = self._last_limit()
        self._given: dict[str, Any] = {}                # the system's single files it was given, and which they were
        self._held = asyncio.Event()                    # there is no room to start it: see _room
        self.at_work = 0                                # turns running
        self.settling = asyncio.Lock()                  # the runs an earlier one left
        self.quiet_since = time.monotonic()
        self._start: Optional[asyncio.Task] = None
        self._tasks: set[asyncio.Task] = set()
        self._closed = False

    # ── for a turn ────────────────────────────────────────────────────────────────────────────────

    async def ready(self) -> Optional[Life]:
        """The running second Hermes; waits for one that is starting, at most ``member_start_seconds``. None: not now,
        ``state`` and ``why`` say what is the matter."""
        if self.life is not None and not self.life.ended.is_set():
            if not (keys := foreign_keys(self.member.code)):
                return self.life
            self.end(self.life, _theirs(keys), hard=True, from_outside=True)    # Hermes reads it before every answer
        if self._closed or self.state in ("paused", "held"):
            return None
        start, held = self.start_now(), asyncio.ensure_future(self._held.wait())
        try:                                            # the start goes on without us
            await asyncio.wait({start, held}, timeout=self.settings.member_start_seconds,
                               return_when=asyncio.FIRST_COMPLETED)
        finally:
            held.cancel()
        return self.life if self.life is not None and not self.life.ended.is_set() else None

    def start_now(self) -> asyncio.Task:
        if self._start is None or self._start.done():
            self._start = self._keep(self._starting())
        return self._start

    def answered(self, life: Life) -> None:
        life.answered += 1
        self.failures = self.fruitless = self.trial_began = 0
        if self.trial == "new" and self.life is life:   # else its folder is being seen to already, in a thread
            self._trial_passed()
        elif self.trial == "over":
            self.trial = ""

    # ── start ─────────────────────────────────────────────────────────────────────────────────────

    async def _starting(self) -> None:
        """Until one is up, or the broker closes. The first try again is at once; from the second on, each pause is as
        long as the last start took, and twice as long as the pause before."""
        took = 1.0
        if self.life is None:                           # else the last one may still listen there: nobody else has it
            with suppress(OSError):                     # before any second Hermes runs that could take them all; else then
                self.port.take()
        while not self._closed:
            if self.life is not None:                   # the last one is still on its way out
                try:
                    await asyncio.wait_for(self.life.over.wait(), self._way_out(hard=False))
                except asyncio.TimeoutError:
                    self._say("paused", f"{self.life.why}, and processes it started do not end")
                    await self.life.over.wait()
                took = max(took, self.life.took)
                self.life = None
            if self.failures > 1:
                self._say("paused", self.why + self._what_helps())
                await asyncio.sleep(min(took * 2.0 ** min(self.failures - 2, 30),
                                        self.settings.member_restart_pause_seconds))
            began = time.monotonic()
            self._say("starting", self.why)
            try:
                try:
                    room = await self._room()
                except OSError as exc:                  # not a full disk, say: a new folder would be no better
                    raise StartFailed(f"its folder: {exc}", of_the_folder=exc.errno in MADE_WRONG
                                      and os.access(self.folder, os.W_OK | os.X_OK)) from exc
                began = time.monotonic()                # what it waited for room is no part of a start
                self.life = await self._begin(room)
            except Exception as exc:                    # health: allow BLE001 -- whatever it was, there is a next try
                self.reserve.let_go(self.member.name)
                self.failures += 1
                its_own = getattr(exc, "of_the_folder", False)
                elsewhere = self._elsewhere() if its_own else ""
                self.fruitless += its_own and not elsewhere
                self.why = f"it did not start: {exc if isinstance(exc, StartFailed) else repr(exc)}" + (
                    f" ({elsewhere})" if elsewhere else "")
                logger.warning("%s: %s (after %.1f s)", self.member.name, self.why, time.monotonic() - began)
                took = max(1.0, time.monotonic() - began)
                continue
            self.life.took = max(1.0, time.monotonic() - began)
            if not self.life.ended.is_set():
                logger.info("%s: up after %.1f s, process %d, %s", self.member.name, time.monotonic() - began,
                            self.life.pid, self.life.limits)
                self.quiet_since = time.monotonic()
                self._say("up")
                self._keep(self.on_up(self.life))
                return
            self.failures += 1

    async def _room(self) -> Space:
        """Its folder, once it can be started in it. Until then it is held: until the operator has made room, or whatever
        took it. Looked at every few seconds, or as rarely as that costs a fiftieth of the time; that is one of the pauses
        between two starts, so no longer than such a one."""
        try:
            while True:
                began = time.monotonic()
                if keys := foreign_keys(self.member.code):      # each time, and before anything is moved
                    raise StartFailed(_theirs(keys), of_the_folder=False)
                try:
                    room = await asyncio.to_thread(self._folder)
                    if self._held.is_set():
                        logger.warning("%s: there is room again", self.member.name)
                        self._say("starting")
                    return room
                except Held as exc:
                    self.reserve.let_go(self.member.name)
                    if not self._held.is_set():
                        logger.warning("%s: held, nothing is started: %s", self.member.name, exc)
                    self._held.set()
                    self._say("held", str(exc))
                await asyncio.sleep(min(max(WEIGH, 50 * (time.monotonic() - began)),
                                        self.settings.member_restart_pause_seconds))
        finally:
            self._held.clear()

    async def _begin(self, room: Space) -> Life:
        self.starts, self._short = self.starts + 1, ""
        try:
            port, member, settings, given = self.port.take(), self.member, self.settings, given_out()
            ports = share_of_ports(self.which, self.members, given)
        except OSError as exc:
            raise StartFailed(f"this machine has no port left for it: {exc}", of_the_folder=False) from exc
        (has, files), (most, most_files) = room.has, room.may
        reads = [*confine.SYSTEM_READS, *(v for name in CERTIFICATES if (v := os.environ.get(name)))]
        self._given = _which(reads)
        orders = {
            "argv": [sys.executable, "-I", "-u", str(HERE / "inside.py")], "env": self._environment(port),
            "cwd": str(self.folder), "log": str(self.folder / "second.log"), "lock": str(self.folder / "run.lock"),
            "lock_seconds": settings.member_start_seconds, "end_seconds": settings.member_end_seconds,
            "log_bytes": int(settings.member_log_mb * (1 << 20)), "places": [str(self.run)], "way": self.way, "folder_bytes": most,
            "folder_entries": most_files, "folder_has": [has, files], "processes": settings.member_processes,
            "open_files": settings.member_open_files, "disk_free": list(settings.disk_free()), "given_out": given,
            "inside_env": ORDERS, "short_name": f"dsp-{hashlib.sha256(str(self.folder).encode()).hexdigest()[:8]}-",
            "short_places": [p for p in (os.environ.get("XDG_RUNTIME_DIR"), tempfile.gettempdir())
                             if p and os.path.isabs(p)],
            "inside": {
                # Twice what all of them may have open together: one process alone can go beyond that, and is ended for
                # it, instead of going on at the edge with no file left to open.
                "memory_bytes": memory_bytes(settings), "nice": settings.member_nice,
                "open_files": 2 * settings.member_open_files,
                "confinement_required": settings.member_confinement_required,
                "reads": [*reads, *dict.fromkeys([sys.base_prefix, sys.prefix, sys.exec_prefix,
                                                                 str(Path(sys.executable).resolve().parent),
                                                                 *member.code])],
                "writes": [*confine.SYSTEM_WRITES, str(self.run)], "port": port, "keep_out": list(member.keep_out),
                "shut": sorted({number for number in self.shut() if number not in (0, port)}),
                "ports": ports,
                "python": {"cwd": str(self.run / "home"), "path": list(member.code), "environ": {
                    "PYTHONPATH": os.pathsep.join(member.code), "PYTHONUNBUFFERED": "1",
                    "PYTHONPYCACHEPREFIX": str(self.run / "pycache")}},
                "module": "" if member.path else member.module, "path": member.path, "argv": list(member.argv)},
        }
        async with CHILDREN:
            process = await asyncio.create_subprocess_exec(
                sys.executable, "-P", str(HERE / "keeper.py"), stdin=asyncio.subprocess.PIPE,
                stdout=asyncio.subprocess.PIPE, env=_passed(os.environ), start_new_session=True)
            KEEPERS.add(process.pid)
        life: Optional[Life] = None
        try:
            process.stdin.write(json.dumps(orders).encode() + b"\n")
            await process.stdin.drain()
            first = await self._first_word(process)
            life = self._last = Life(member, settings, port, process, int(first["pid"]), self._last)
            life.limits["first_out_of_memory"] = bool(first.get("first_out_of_memory"))
            self._keep(self._listen(life))
            self._keep(self._look_at(life))
            await self._until_up(life)
            return life
        except BaseException as exc:
            if life is None:
                await self._dismiss(process)
            else:
                self.end(life, str(exc) or type(exc).__name__, hard=True)
                await asyncio.shield(life.over.wait())
            raise

    async def _dismiss(self, process: asyncio.subprocess.Process) -> None:
        """A keeper that has not said that it started anything: the end of its input ends it, and what it started."""
        try:
            process.stdin.close()
            await asyncio.wait_for(process.wait(), self.settings.member_end_seconds + self.settings.member_stop_seconds)
        except (asyncio.TimeoutError, OSError):
            process.kill()
            await process.wait()
            await _sweep()
        KEEPERS.discard(process.pid)

    async def _first_word(self, process: asyncio.subprocess.Process) -> dict[str, Any]:
        """The keeper's first line: the process it started, or why there is none."""
        try:
            line = await asyncio.wait_for(process.stdout.readline(), 2 * self.settings.member_start_seconds)
        except asyncio.TimeoutError:
            raise StartFailed("its keeper said nothing", of_the_folder=False) from None
        word = json.loads(line or b"{}")
        if "pid" not in word:
            raise StartFailed(str(word.get("error") or "its keeper ended"), of_the_folder=False)
        return word

    async def _until_up(self, life: Life) -> None:
        """Answers ``/health``. That it is the process that was started, and not one that took the port in the moment
        since it was free, is seen to before the question goes out (:func:`_only_to`)."""
        stands = Watch(life.pid, self.settings.member_start_seconds)
        most = PATIENCE * self.settings.member_start_seconds
        while True:
            self._short = self._short or self._scarce()
            asked_at = time.monotonic()
            try:
                status, _ = await life.ask("GET", "/health", with_key=False)
                if status == 200 and listens(life.pid, life.port) is None:      # not Linux: only its answer to the key
                    status, said = await life.ask("GET", "/health/detailed")    # can say so
                    life.watch.replaced = said.get("pid") != life.pid
                if status == 200 and not life.watch.replaced:
                    self._short = ""
                    return
            except (NoAnswer, ProcessLookupError):
                pass
            except Ended:
                raise self._ended_early(life) from None
            if life.watch.replaced:
                raise StartFailed("something else answers on its port", of_the_folder=False)
            stands.not_heard(asked_at)
            if stands.hung():
                raise StartFailed(f"it stood still for {self.settings.member_start_seconds:g} s")
            if time.monotonic() - life.started > most:
                used = used_seconds(life.pid)           # one that got less of a processor than a start takes says nothing
                raise StartFailed(f"it was not up after {most:g} s", of_the_folder=used is None
                                  or used >= self.settings.member_start_seconds)
            try:
                await life.pause(0.1)
            except Ended:
                raise self._ended_early(life) from None

    def _ended_early(self, life: Life) -> "StartFailed":
        if self.settings.member_confinement_required and not confined(life.limits):
            return StartFailed("the settings require that it is confined to its own folder, and here it could still "
                               + ("; ".join(life.limits.get("open", ())) or "do anything"), of_the_folder=False)
        return StartFailed(life.why, of_the_folder=not life.killed())

    async def _listen(self, life: Life) -> None:
        """The keeper's lines, to its end, which is the second Hermes' end."""
        try:
            while line := await life.process.stdout.readline():
                try:
                    word = json.loads(line)
                except ValueError:
                    continue
                if "limits" in word:
                    life.limits.update(word["limits"])
                    self.changed()
                if "not_told" in word:
                    life.limits["not_told"] = word["not_told"]
                    logger.info("%s: %s (%s)", self.member.name, NOT_TOLD, word["not_told"])
                    self.changed()
                if "too_much" in word:                  # its keeper has ended it already
                    if word.get("folder"):
                        self.outgrown = True
                        with suppress(OSError):         # a full disk: then only this broker knows
                            self.grew.touch(0o600)
                    self.failures += bool(life.answered)        # one that answered nobody counts by itself
                    self.end(life, word["too_much"], hard=True, from_outside=True)
                if "exit" in word:
                    life.exit = word["exit"]
                    life.full = life.full or not life.ended.is_set() and life.broke_off_full()
                    self.ran_out += life.full or life.exit == NO_MEMORY         # also where it was being ended anyway
                    if life.unsure:
                        logger.warning("%s: process %d was killed, and whether the system did that for want of memory cannot be "
                                       "said: its count of such ends could not be read; not counted", self.member.name, life.pid)
                    self._ended_by_itself(life)         # what it started may take longer
        finally:
            self._ended_by_itself(life)
            try:
                killed = await life.process.wait()
                KEEPERS.discard(life.process.pid)
                if killed or life.exit is None:         # its keeper was: see to what that one looked after
                    await _sweep()
                await life.close()
            finally:
                self.reserve.let_go(self.member.name)
                life.over.set()                         # whoever waits for that must hear of it, whatever failed here
        logger.info("%s: process %d is gone: %s", self.member.name, life.pid, life.why)

    async def _look_at(self, life: Life) -> None:
        while life.exit is None and not life.over.is_set():
            life.look()
            await asyncio.sleep(LOOK)

    def _ended_by_itself(self, life: Life) -> None:
        """Nobody here ended it, and it, or its keeper, is gone: a turn that waits for it hears of it now."""
        if life.ended.is_set():
            return
        if life.exit == NO_MEMORY:
            life.why = f"it had used up the memory it may have (member_memory_mb), {self.ran_out} of {self.starts} did"
        elif life.full and life.exit == KILLED:
            life.why = f"the system ended it, as this machine or container had no memory left (exit {life.exit})"
        else:
            life.why = f"it ended by itself (exit {life.exit})" + "; its memory (member_memory_mb) had been full" * life.full
        life.ended.set()
        if self.life is life:
            self.why = life.why
            self._after(life, life.killed())

    # ── end ───────────────────────────────────────────────────────────────────────────────────────

    def end(self, life: Life, why: str, *, hard: bool, again: bool = True, from_outside: bool = False) -> None:
        """End it: ``hard`` at once, else it is asked and has ``member_end_seconds``. Everybody who waits for it hears
        of it now. ``again``: start the next one. ``from_outside``: the reason may lie elsewhere, so its folder is not
        blamed. One that stands still and had no memory left does so for want of that, most likely: said, and counted
        (``ran_out``)."""
        if life.ended.is_set():
            return
        may = life.limits.get("memory_bytes")
        life.full = hard and not from_outside and bool(may) and was_full(life.pid, may)
        life.why = why = why + "; its memory (member_memory_mb) had been full" * life.full
        life.ended.set()
        logger.warning("%s: ending process %d: %s", self.member.name, life.pid, why)
        try:
            life.process.stdin.write(b"kill\n" if hard else b"stop\n")
        except (OSError, RuntimeError):
            pass
        self._keep(self._insist(life, hard))
        if self.life is life:
            self.why = why
            if again:
                self._after(life, from_outside)
            else:
                self._say("asleep", why)

    async def _insist(self, life: Life, hard: bool) -> None:
        """A keeper that does not end is ended itself; the kernel then ends the second Hermes with it (Linux)."""
        try:
            await asyncio.wait_for(life.over.wait(), self._way_out(hard))
        except asyncio.TimeoutError:
            logger.warning("%s: its keeper did not end; ending it", self.member.name)
            try:
                life.process.kill()
            except ProcessLookupError:
                pass

    def _way_out(self, hard: bool) -> float:
        """How long the end of one may take."""
        return max(self.settings.member_stop_seconds + (0 if hard else self.settings.member_end_seconds), 1.0)

    def _after(self, life: Life, from_outside: bool = False) -> None:
        """The next one. One that answered nobody counts as a failure; as one of its folder only where somebody had
        asked, nothing from outside had ended it, and there was enough of everything."""
        if self._closed:
            return
        if not life.answered:
            self.failures += 1
            self.fruitless += bool(life.asked) and not from_outside and not self._elsewhere(life)
        self._say("starting", life.why)
        self.start_now()

    async def close(self) -> None:
        """The broker ends: this one with it, asked first so that it can put away what it was doing."""
        self._closed = True
        life = self.life
        if self._start is not None and not self._start.done():
            self._start.cancel()
            await asyncio.wait({self._start})
        if life is not None:
            self.end(life, "the gateway has ended", hard=False, again=False)
            await life.over.wait()
        for task in list(self._tasks):
            task.cancel()
        self.port.let_go()
        self._say("closed")

    # ── its folder ────────────────────────────────────────────────────────────────────────────────

    def open_to_us(self) -> None:
        """What is made here is open to this user: before it is used, and now and then while a second Hermes runs, which
        needs the same (``keeper.regain``)."""
        for place in self.way:
            regain(place)
        for name in ("run.lock", "run.limit.json", "run.on-trial", "runs.json", "second.log", "second.log.1"):
            regain(str(self.folder / name), folder=False)
        regain(str(self.aside))
        for place in (self.run, *(self.run / name for name in _FOLDERS)):
            regain(str(place), below=str(self.run))

    def _folder(self) -> Space:
        """Before each start, in a thread: its folder is there, with the files the plugin gives it, and it can be started
        in it; raises :class:`Held` where there is no room for that. Wherever a broker ends in here, the next one can go
        on from what is left. No folder is removed, whatever has become of it."""
        self.open_to_us()
        if full := nearly_full(_free(str(self.folder)), self.settings.disk_free()) or self.reserve.take(self.member.name):
            self.reserve.let_go(self.member.name)
            self.reserve.give_back()
            raise Held(f"the disk is nearly full: {full}. {self._size()}")
        # Read anew: what could not be laid aside after all, and where the operator moved the folder away with its runs.
        if self._tidy() or self.runs.retired or not os.path.lexists(self.run):
            self.runs, self._might = Runs(self.runs.path, self.way), self._last_limit()
        self._see_trial()
        if self.trial == "new" and not os.path.lexists(self.run):       # a broker ended before one of the two was there
            self._take_back()
        room = self._weighed()
        if room.trouble and room.trouble.errno not in TOO_DEEP:         # its keeper would end it at once
            raise Held(f"its folder cannot be looked through: {room.trouble}" + (
                ". What helps: give what lies there to the gateway's user, or remove it"
                if isinstance(room.trouble, PermissionError) else ""))
        self.outgrown |= room.trouble is not None
        # One that was said to be too large may fit by now: the operator made room, or raised the setting. It goes on.
        grew = self.outgrown or any(has > might for has, might in zip(room.has, self._might))
        self.outgrown = grew and not room.fits()
        if self.trial == "new" and (self.outgrown or self.fruitless > self.trial_began):     # it did no better
            self._lay_aside("a new folder on trial, which did no better than the one before")
            self._take_back()
            logger.warning("%s: a new folder did no better; the old one is back", self.member.name)
            room = self._weighed()
        elif self.outgrown:
            much = f"it cannot be looked through ({room.trouble.strerror})" if room.trouble else \
                f"it has {_words(room.has)}, and it may have {_words(room.may)}"
            if no_other := self._no_other(room):
                raise Held(f"its folder has grown too large: {much}. No other one is begun beside it: {no_other}. What "
                           f"helps: remove from {self.run} what is not needed (nothing runs in it now), or raise "
                           f"member_folder_mb or member_folder_files. {self._by_hand()}")
            where = self._lay_aside(f"it had grown too large: {much}")
            self.fruitless = 0                          # said of that one
            logger.warning("%s: members' conversations begin again in a new folder; the old one, which had grown too "
                           "large, is kept: %s", self.member.name, where)
            room = self._weighed()
        elif not self.trial and self.fruitless >= self.settings.member_lives_before_new_folder:
            why = f"{self.fruitless} in a row answered nobody"
            if no_other := self._no_other(room):
                logger.warning("%s: %s; no other folder is tried: %s", self.member.name, why, no_other)
            else:
                self.old = self._new_entry()
                self.on_trial.write_text(self.old.name, encoding="utf-8")  # first: else nobody would know the way back
                self._lay_aside(why, self.old)
                self.trial, self.trial_began = "new", self.fruitless
                logger.warning("%s: %s; trying a new folder, in which members' conversations begin again",
                               self.member.name, why)
                room = self._weighed()
        self.outgrown = False
        self.grew.unlink(missing_ok=True)
        if not room.fits():                             # it did not grow: the setting was made smaller
            raise Held(f"its folder has {_words(room.has)}, and it may have {_words(room.may)}: member_folder_mb or "
                       "member_folder_files is too small for it")
        for name in _FOLDERS:
            if os.name == "posix":
                os.close(folder_in(self.run, Path(name).parts))
            else:
                (self.run / name).mkdir(parents=True, exist_ok=True)
        for name, text in self.member.files.items():
            put(self.run / "hermes", name, text)
        self._write_limit(*room.given)                  # not what it may now: others may have filled the disk
        return room

    def _weighed(self) -> Space:
        self.run.mkdir(exist_ok=True, mode=0o700)
        return folder_room(self.settings, self.run, self.members, self._might)

    def _no_other(self, room: Space) -> str:
        """Why its folder is not laid aside for a new one by itself, in words; empty where it may be."""
        most, lie = self.settings.member_new_folders, sum(os.path.lexists(e / "run") for e in self._entries())
        if lie >= most:
            return f"{lie} lie in {self.aside} already, and member_new_folders is {most}" if most else \
                "members' conversations begin again only where the operator says so (member_new_folders is 0)"
        try:
            if self.aside.exists() and self.aside.stat().st_dev != self.run.stat().st_dev:
                return f"{self.aside} is on another disk, and a folder cannot be moved there in one step"
        except OSError as exc:
            return str(exc)
        return no_room_for_another(room.free, self.settings.disk_free())

    def _by_hand(self) -> str:
        return (f"To begin members' conversations again in a new folder, make one in {self.aside} and move into it what "
                f"there is of {' and '.join(_WITH_IT)} in {self.folder}, and then {self.run}")

    def _what_helps(self) -> str:
        """Where one after the other answered nobody, and a new folder was not tried: it may be the reason or not."""
        if self.trial or self.fruitless < self.settings.member_lives_before_new_folder:
            return ""
        return (f". {self.fruitless} in a row answered nobody, and no reason for it was seen outside of its folder. There can "
                "be one all the same, as a disk that is full for moments, or a Hermes that was updated only in part; then it "
                f"goes on once that is gone. If something in {self.run} is the reason, only the operator can mend that. "
                f"{self._by_hand()}, with the gateway stopped")

    def _elsewhere(self, life: Optional[Life] = None) -> str:
        """Why it says nothing about its folder that one failed just now, in words: something that every start needs and
        that lies outside of the folder is missing, or was while it started. Empty where none of that is seen; there may be
        more."""
        if short := self._short or self._scarce():
            return short
        # Not where it is on its way out, ended for something else: then it is its own that has the port.
        if self.port.number and (life is None or life.exit is not None) and self.port.lost():
            return "another process has its port"
        return ""

    def _scarce(self) -> str:
        if full := nearly_full(_free(str(self.folder)), self.settings.disk_free()):
            return f"the disk is nearly full: {full}"
        if (left := processes_left()) < PROCESSES:
            return f"no more than {left} processes can be started here"
        return ""

    def _size(self) -> str:
        """So that the operator sees which one fills the disk."""
        try:
            return f"Its folder has {_words(weigh([str(self.run)], beside=max(self.members, 1)))}"
        except OSError as exc:
            return f"Its folder cannot be looked through: {exc}"

    # What was laid aside lies in ``set-aside/<when>/``: the folder itself as ``run``, its runs and its limit, and in
    # ``why.json`` when and why. All of it is one folder for the operator to remove, or to take back.

    def _new_entry(self) -> Path:
        name = time.strftime("%Y-%m-%dT%H%M%SZ", time.gmtime())
        others = sum(e.name.startswith(name) for e in self.aside.iterdir()) if self.aside.exists() else 0
        while (entry := self.aside / (f"{name}-{others + 1}" if others else name)).exists():
            others += 1
        return entry

    def _lay_aside(self, why: str, entry: Optional[Path] = None) -> Path:
        """Its folder, with all that was said of it: another takes the place. Beside those laid aside before."""
        named = entry or self._new_entry()
        entry = _moving(named)
        entry.mkdir(parents=True, mode=0o700)
        (entry / "why.json").write_text(json.dumps({"since": _when(time.time()), "why": why}), encoding="utf-8")
        self.runs.retire()                              # a turn that has not heard yet would write them anew
        for name in _WITH_IT:
            if (self.folder / name).exists():
                os.replace(self.folder / name, entry / name)
        os.replace(self.run, entry / "run")             # last: without it the rest is put back, see _tidy
        os.replace(entry, named)
        self.runs, self._might = Runs(self.runs.path, self.way), (math.inf, math.inf)
        return named

    def _entries(self) -> list[Path]:
        return sorted(self.aside.iterdir()) if self.aside.exists() else []

    def _tidy(self) -> bool:
        """What was on its way when a broker ended. With its folder in it, it is laid aside. Else that is still, or again,
        in its place, and its runs and its limit go there too. Not what lies there without its folder under the name of
        one that was laid aside: that is the operator, removing it. Returns whether anything was put back. Raises
        :class:`Held` where it cannot be: it would write runs of its own, and the names of its conversations be lost."""
        put_back = False
        for entry in self._entries():
            if entry.suffix != MOVING:
                continue
            if os.path.lexists(entry / "run"):
                os.replace(entry, entry.with_suffix(""))
                continue
            for name in _WITH_IT:
                if (entry / name).exists() and not (self.folder / name).exists():
                    try:
                        os.replace(entry / name, self.folder / name)
                    except OSError as exc:
                        raise Held(f"what was written down about its folder cannot be put back: {exc}") from exc
                    put_back = True
            with suppress(OSError):                     # something else lies in it: not ours
                for name in (*_WITH_IT, "why.json"):
                    (entry / name).unlink(missing_ok=True)
                entry.rmdir()
        return put_back

    def laid_aside(self) -> list[dict[str, Any]]:
        """For the operator: what lies there, since when and why."""
        found = []
        with suppress(OSError):
            for entry in self._entries():
                if not os.path.lexists(entry / "run"):
                    continue
                if entry.name not in self._said:
                    try:
                        said = json.loads((entry / "why.json").read_text(encoding="utf-8"))
                        self._said[entry.name] = {name: str(said[name]) for name in ("since", "why")}
                    except (OSError, ValueError, TypeError, KeyError):
                        self._said[entry.name] = {"since": "", "why": ""}
                comes_back = {"comes_back": True} if entry == self.old else {}
                found.append({"folder": str(entry), **self._said[entry.name], **comes_back})
        return found

    def _see_trial(self) -> None:
        """Whether a trial is under way: what was laid aside for it is written down and still there. Where the operator
        removed that there is no way back, and what is there now stays. Raises ``OSError`` where nobody can say."""
        try:
            name = self.on_trial.read_text(encoding="utf-8")
        except FileNotFoundError:
            name = ""
        except ValueError:
            name = "?"
        self.old = next((e for e in self._entries() if e.name == name and os.path.lexists(e / "run")), None)
        if self.old:
            self.trial = "new"
        elif self.trial == "new" or name:
            self._trial_over("")

    def _take_back(self) -> None:
        """The old folder: nothing is in its place. What is still written down here is not about it."""
        self.runs.retire()
        for name in _WITH_IT:
            (self.folder / name).unlink(missing_ok=True)
        self.grew.unlink(missing_ok=True)               # said of the new one: the old one would be laid aside for it
        entry = _moving(self.old)
        os.replace(self.old, entry)
        os.replace(entry / "run", self.run)
        self._tidy()                                    # its runs and its limit come back too
        self.runs, self._might, self.outgrown = Runs(self.runs.path, self.way), self._last_limit(), False
        self._trial_over("over")

    def _trial_over(self, trial: str) -> None:
        self.on_trial.unlink(missing_ok=True)
        self.trial, self.old = trial, None

    def _trial_passed(self) -> None:
        """Somebody was answered in the new folder: it stays, and the old one stays where it is."""
        logger.warning("%s: the new folder stays; the old one: %s", self.member.name, self.old)
        with suppress(OSError):
            self._trial_over("")
        self.changed()

    def _last_limit(self) -> tuple[float, float]:
        regain(str(self.limit), folder=False)
        try:
            most, files = json.loads(self.limit.read_text(encoding="utf-8"))
            return float(most), float(files)
        except (OSError, ValueError, TypeError):        # none yet
            return math.inf, math.inf

    def _write_limit(self, most: int, files: int) -> None:
        """Raises ``OSError`` where there is no room for it: none for a second Hermes either."""
        fresh = self.limit.with_name(self.limit.name + ".new")
        fresh.unlink(missing_ok=True)
        fresh.write_text(json.dumps([most, files]), encoding="utf-8")
        os.replace(fresh, self.limit)
        self._might = most, files

    def _environment(self, port: int) -> dict[str, str]:
        run, name = self.run, os.environ.get("LOGNAME") or os.environ.get("USER") or "hermes"
        return {
            **_passed(os.environ), **{str(k): str(v) for k, v in self.member.env.items()},
            "HERMES_HOME": str(run / "hermes"), "HOME": str(run / "home"),
            "TMPDIR": str(run / "tmp"), "TMP": str(run / "tmp"), "TEMP": str(run / "tmp"),
            "LOGNAME": name, "USER": name,
            "XDG_RUNTIME_DIR": str(run / "tmp"), "XDG_CONFIG_HOME": str(run / "home/.config"),
            "XDG_CACHE_HOME": str(run / "home/.cache"), "XDG_DATA_HOME": str(run / "home/.local/share"),
            "XDG_STATE_HOME": str(run / "home/.local/state"),
            "HERMES_GATEWAY_LOCK_DIR": str(run / "locks"), "HERMES_DISABLE_LAZY_INSTALLS": "1",
            # What Hermes looks for by itself outside of its home: the machine's own settings for every Hermes on it
            # (/etc/hermes, a file with keys among them), the user's home, and a git repository around the folder it
            # works in, whose AGENTS.md would go into every prompt (`_folder` makes that folder one of its own).
            "HERMES_MANAGED_DIR": str(run / "managed"), "HERMES_REAL_HOME": str(run / "home"),
            "GIT_CEILING_DIRECTORIES": str(run),
            # In Hermes' container image `gateway run` would otherwise start the image's own gateway service.
            "HERMES_GATEWAY_NO_SUPERVISE": "1",
            "API_SERVER_ENABLED": "true", "API_SERVER_HOST": "127.0.0.1", "API_SERVER_PORT": str(port),
            "API_SERVER_KEY": second_key(self.member.key),
        }

    # ── upkeep ────────────────────────────────────────────────────────────────────────────────────

    def rest(self) -> None:
        """Called now and then: end one nobody has written to for ``member_idle_minutes``."""
        minutes = self.settings.member_idle_minutes
        life = self.life
        if minutes and life is not None and not life.ended.is_set() and self.state == "up" and not self.at_work \
                and time.monotonic() - self.quiet_since > minutes * 60:
            self.end(life, f"nobody wrote for {minutes:g} minutes", hard=False, again=False)
        elif life is not None and not life.ended.is_set() and self.state == "up" and not self.at_work \
                and _which(self._given) != self._given:
            self.failures -= not life.answered          # no failure of its own
            self.end(life, "a file it may read was replaced (as /etc/resolv.conf is where the network changes)",
                     hard=False, from_outside=True)

    def _say(self, state: str, why: str = "") -> None:
        if state != self.state:
            self.since = time.time()
        self.state, self.why = state, why
        self.changed()

    def _keep(self, work: Any) -> asyncio.Task:
        task = asyncio.ensure_future(work)
        self._tasks.add(task)
        task.add_done_callback(self._tasks.discard)
        return task


def _open_way(top: Path, folder: Path) -> list[str]:
    """The plugin's own folders from ``top`` to ``folder``, the outermost first, each opened to us before it is gone
    through. The operator may have put any of them elsewhere, with a link."""
    way = []
    for place in (*(p for p in reversed(folder.parents) if p == top or p.is_relative_to(top)), folder):
        way.append(os.path.realpath(place))
        regain(way[-1])
    return way


def confined(limits: Mapping[str, Any]) -> bool:
    """Whether the second Hermes said that everything ``confine.py`` closes is closed. One that said nothing is not."""
    return limits.get("open") == []


class Held(Exception):
    """There is no room for its folder. Nothing is started and nothing removed until there is, however long that takes."""


class StartFailed(Exception):
    def __init__(self, why: str, *, of_the_folder: bool = True) -> None:
        super().__init__(why)
        self.of_the_folder = of_the_folder              # whether a new folder could be the cure


# The broker's own children are keepers, and what a killed keeper leaves (``keeper.adopt_orphans``). The lock is held
# while one is started: until its number is known, it looks like one of the others.
CHILDREN = asyncio.Lock()
KEEPERS: set[int] = set()


async def _sweep() -> None:
    """For ten seconds at most: a process the kernel cannot end yet does not hold up the next start of any profile."""
    async with CHILDREN:
        until = time.monotonic() + 10
        while time.monotonic() < until:
            for _ in range(100):                        # at once: one that starts another and ends is soon gone
                if not end_strays(KEEPERS):
                    return
            await asyncio.sleep(0.02)


def listens(pid: int, port: int) -> Optional[bool]:
    """Whether ``pid`` is the process that listens on 127.0.0.1:``port``; None where the system does not say (it is not
    Linux). Raises ``ProcessLookupError`` where it is gone, or on its way: that has no open file any more."""
    try:
        with open("/proc/net/tcp", encoding="ascii") as table:
            sockets = {f"socket:[{line.split()[9]}]" for line in table
                       if line.split()[1:4:2] == [f"0100007F:{port:04X}", "0A"]}
    except OSError:
        return None
    try:
        names = os.listdir(f"/proc/{pid}/fd")
    except FileNotFoundError:
        names = []
    if not names:
        raise ProcessLookupError(f"process {pid} has ended")
    for name in names:
        try:
            if os.readlink(f"/proc/{pid}/fd/{name}") in sockets:
                return True
        except OSError:                                             # closed in the meantime
            continue
    return False


def foreign_keys(code: Iterable[str]) -> str:
    """A ``.env`` beside Hermes' own code, or "". Every Hermes takes what is missing in its environment from it, and
    where its home has no ``.env``, everything: the keys of whoever put it there, the bot's among them. There is no
    switch for that, and no limit helps: the folder has to be readable."""
    for folder in dict.fromkeys(code):
        package = os.path.dirname(os.path.realpath(os.path.join(folder, "hermes_cli")))
        for place in dict.fromkeys((folder, package, os.path.dirname(package))):
            if os.path.isdir(os.path.join(place, "hermes_cli")) or os.path.isdir(os.path.join(place, "hermes_agent")):
                if os.path.lexists(found := os.path.join(place, ".env")):
                    return found
    return ""


def _theirs(keys: str) -> str:
    return (f"{keys} would give it the keys of other Hermes processes; move what is in it to the .env of the Hermes "
            "root")


def _passed(environ: Mapping[str, str]) -> dict[str, str]:
    return {name: environ[name] for name in PASSED_ENV if name in environ}


def _moving(entry: Path) -> Path:
    """What it is called while something is moved into it or out of it."""
    return entry.with_name(entry.name + MOVING)


def _words(much: tuple[int, int]) -> str:
    return f"{much[0] >> 20} MiB in {'any number of' if much[1] >= sys.maxsize else much[1]} files"


def _when(moment: float) -> str:
    return time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime(moment))


def _which(paths: Iterable[str]) -> dict[str, Any]:
    """Of the single files among ``paths``: which each one is by now. A limit is on the file that had the name then."""
    found = {}
    for path in paths:
        try:
            if os.path.isfile(path):
                now = os.stat(path)
                found[path] = (now.st_dev, now.st_ino)
        except OSError:
            pass
    return found


def folder_in(home: Path, parts: Iterable[str]) -> int:
    """Go down from ``home``, a folder the second Hermes writes in, making what is missing: the last one, opened. A link
    or a FIFO in the place of one is refused."""
    regain(str(home))
    folder = os.open(home, os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW | os.O_CLOEXEC)
    for part in parts:
        try:
            try:
                os.mkdir(part, 0o700, dir_fd=folder)
            except FileExistsError:
                regain(part, at=folder)
            below = os.open(part, os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW | os.O_CLOEXEC, dir_fd=folder)
        finally:
            os.close(folder)
        folder = below
    return folder


def put(home: Path, name: str, text: str) -> None:
    """Write ``name`` below ``home``: nothing there is followed or opened. One in the place of the file is replaced."""
    parts = Path(name).parts
    if not parts or Path(name).is_absolute() or ".." in parts:
        raise ValueError(f"{name!r} is no path below the home")
    if os.name != "posix":
        target = home / name
        target.parent.mkdir(parents=True, exist_ok=True)
        target.write_text(text, encoding="utf-8")
        return
    folder = folder_in(home, parts[:-1])
    try:
        fresh = f".{parts[-1]}.{os.getpid()}.new"
        try:
            os.unlink(fresh, dir_fd=folder)
        except FileNotFoundError:
            pass
        fd = os.open(fresh, os.O_WRONLY | os.O_CREAT | os.O_EXCL | os.O_NOFOLLOW | os.O_CLOEXEC, 0o600, dir_fd=folder)
        with os.fdopen(fd, "w", encoding="utf-8") as out:
            out.write(text)
        os.replace(fresh, parts[-1], src_dir_fd=folder, dst_dir_fd=folder)
    finally:
        os.close(folder)
