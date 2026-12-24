"""One member profile's second Hermes: started, watched, ended and replaced here, and nowhere else.

A Hermes gateway of its own with a home of its own, its API server on a free port of 127.0.0.1 as its only door. What
it may use is set by ``inside.py``; ``keeper.py`` ends it. This module decides *when*:

* **It counts as hung only when it neither answers nor works** (:class:`Watch`). One question without an answer says
  nothing: right after a start a healthy one was silent for more than 5 seconds. What separates the two is measured: a
  process that waits on a FIFO or a lock uses no processor time at all, one that starts uses a core.
* **A start that works is left alone** for as long as an answer may take; one that stands still is ended after
  ``member_start_seconds``. A member waits for a start no longer than that either way.
* **After an end the next one starts at once**, and after a second failure in a row with a pause that doubles. After
  ``member_lives_before_new_folder`` in a row that answered nobody, the folder is set aside and made anew, once.
"""

from __future__ import annotations

import asyncio
import hashlib
import hmac
import json
import logging
import os
import shutil
import socket
import sys
import time
from dataclasses import dataclass, field
from pathlib import Path
from typing import Any, Awaitable, Callable, Mapping, Optional

from . import confine
from .inside import ORDERS
from .runs import Runs
from .settings import GIB, Settings

logger = logging.getLogger("ctx_discord_policy.broker")

HERE = Path(__file__).resolve().parent
NICE = 5                # behind the gateway for the processor, not starved: a third of its share where both want it
AT_WORK = 0.1           # of one core. Measured: 0.00 where a start waits on a FIFO, 0.03 idle, about 1 during a start
LOG_BYTES = 8 << 20     # of its output kept, and as much of the time before
MIN_QUESTIONS = 3       # so many in a row without an answer before silence says anything

# The only names of the gateway's environment the second Hermes gets. Everything else there may be a key: the bot's
# token, the operators' providers.
PASSED_ENV = (
    "PATH", "LANG", "LANGUAGE", "LC_ALL", "LC_CTYPE", "TZ", "SSL_CERT_FILE", "SSL_CERT_DIR", "REQUESTS_CA_BUNDLE",
    "CURL_CA_BUNDLE", "NIX_SSL_CERT_FILE", "HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "NO_PROXY", "http_proxy",
    "https_proxy", "all_proxy", "no_proxy", "LD_LIBRARY_PATH", "HERMES_BUNDLED_PLUGINS", "HERMES_BUNDLED_SKILLS",
    "SYSTEMROOT", "WINDIR", "COMSPEC", "PATHEXT",
)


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


def wanted_seconds(pid: int) -> Optional[float]:
    """How long the process has used or waited for a processor so far; None where the system does not say. The waiting
    belongs to it: on a machine with too much to do, a healthy process gets little and wants much."""
    base = f"/proc/{pid}"
    try:
        with open(f"{base}/stat", encoding="utf-8", errors="replace") as stat:
            fields = stat.read().rpartition(")")[2].split()
        used = (int(fields[11]) + int(fields[12])) / os.sysconf("SC_CLK_TCK")
        waited = 0
        for thread in os.listdir(f"{base}/task"):
            try:
                with open(f"{base}/task/{thread}/schedstat", encoding="ascii") as schedstat:
                    waited += int(schedstat.read().split()[1])
            except (OSError, ValueError, IndexError):
                pass
        return used + waited / 1e9
    except (OSError, ValueError, IndexError):
        return None


class Watch:
    """Whether the second Hermes still lives, from the questions put to it and the processor time it wants.

    The clock runs from the first question that went unanswered, not from the last answer: a broker that was itself
    held up has asked nothing in that time and knows nothing."""

    def __init__(self, pid: int, silence: float, clock: Callable[[], float] = time.monotonic,
                 wanted: Callable[[int], Optional[float]] = wanted_seconds) -> None:
        self.pid, self.silence, self.clock, self._wanted = pid, silence, clock, wanted
        self.since: Optional[float] = None
        self.missed = 0
        self._mark: Optional[float] = None

    def heard(self) -> None:
        self.since, self.missed, self._mark = None, 0, None

    def not_heard(self, asked_at: float) -> None:
        if self.since is None:
            self.since, self.missed, self._mark = asked_at, 0, self._wanted(self.pid)
        self.missed += 1

    def hung(self) -> bool:
        if self.since is None or self.missed < MIN_QUESTIONS:
            return False
        passed = self.clock() - self.since
        if passed < self.silence:
            return False
        now = self._wanted(self.pid)
        if now is not None and self._mark is not None and now - self._mark >= AT_WORK * passed:
            self.since, self._mark, self.missed = self.clock(), now, 0      # it works: look at the next while
            return False
        return True


class Life:
    """One running second Hermes, from its start to its end."""

    def __init__(self, member: Member, settings: Settings, port: int, process: asyncio.subprocess.Process,
                 pid: int) -> None:
        self.member, self.settings, self.port, self.process, self.pid = member, settings, port, process, pid
        self.watch = Watch(pid, settings.member_silence_seconds)
        self.limits: dict[str, Any] = {}
        self.started = time.monotonic()
        self.ended = asyncio.Event()                    # no longer to be used; the process may still be on its way out
        self.over = asyncio.Event()                     # the keeper has said that nothing of it is left
        self.why = ""
        self.exit: Optional[int] = None
        self.answered = 0
        self.took = 1.0                                 # its start, in seconds
        self._http: Any = None

    async def ask(self, method: str, path: str, body: Any = None, *, headers: Optional[dict[str, str]] = None,
                  seconds: Optional[float] = None) -> tuple[int, dict[str, Any]]:
        """One question to its API: ``(status, answer)``. Raises :class:`NoAnswer`, or :class:`Ended`."""
        import aiohttp

        if self.ended.is_set():
            raise Ended(self.why)
        if self._http is None:
            self._http = aiohttp.ClientSession(
                base_url=f"http://127.0.0.1:{self.port}", connector=aiohttp.TCPConnector(limit=0),
                headers={"Authorization": f"Bearer {second_key(self.member.key)}"})
        timeout = aiohttp.ClientTimeout(total=seconds or self.settings.member_silence_seconds / (2 * MIN_QUESTIONS))
        most, asked_at = self.settings.member_answer_bytes, time.monotonic()
        try:
            async with self._http.request(method, path, json=body, headers=headers, timeout=timeout) as answer:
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


async def _nothing(life: Life) -> None:
    return None


class SecondHermes:
    """The second Hermes of one member profile. All methods run on the broker's event loop."""

    def __init__(self, member: Member, settings: Settings, changed: Callable[[], None] = lambda: None,
                 on_up: Callable[[Life], Awaitable[None]] = _nothing) -> None:
        self.member, self.settings, self.changed, self.on_up = member, settings, changed, on_up
        self.folder = Path(member.folder)
        self.folder.mkdir(parents=True, exist_ok=True, mode=0o700)
        self.run = self.folder / "run"
        self.runs = Runs(self.folder / "runs.json")
        self.life: Optional[Life] = None
        self.state = "down"                             # down, starting, up, paused, asleep, closed
        self.why = ""                                   # the last end or failure, in words
        self.starts = 0
        self.failures = 0                               # in a row: starts that failed, ones that answered nobody
        self.fruitless = 0                              # those of them its folder may be the reason of
        self.renewed = False                            # the folder was made anew since the last answer
        self.at_work = 0                                # turns running
        self.quiet_since = time.monotonic()
        self._start: Optional[asyncio.Task] = None
        self._tasks: set[asyncio.Task] = set()
        self._closed = False

    # ── for a turn ────────────────────────────────────────────────────────────────────────────────

    async def ready(self) -> Optional[Life]:
        """The running second Hermes; waits for one that is starting, at most ``member_start_seconds``. None: not now,
        ``state`` and ``why`` say what is the matter."""
        if self.life is not None and not self.life.ended.is_set():
            return self.life
        if self._closed or self.state == "paused":
            return None
        start = self.start_now()
        await asyncio.wait({start}, timeout=self.settings.member_start_seconds)     # the start goes on without us
        return self.life if self.life is not None and not self.life.ended.is_set() else None

    def start_now(self) -> asyncio.Task:
        if self._start is None or self._start.done():
            self._start = self._keep(self._starting())
        return self._start

    def answered(self, life: Life) -> None:
        life.answered += 1
        self.failures, self.fruitless, self.renewed = 0, 0, False

    # ── start ─────────────────────────────────────────────────────────────────────────────────────

    async def _starting(self) -> None:
        """Until one is up, or the broker closes. The first try again is at once; from the second on, each pause is as
        long as the last start took, and twice as long as the pause before."""
        took = 1.0
        while not self._closed:
            if self.life is not None:                   # the last one is still on its way out
                await self.life.over.wait()
                took = max(took, self.life.took)
                self.life = None
            if self.failures > 1:
                self._say("paused", self.why)
                await asyncio.sleep(min(took * 2.0 ** min(self.failures - 2, 30),
                                        self.settings.member_restart_pause_seconds))
            began = time.monotonic()
            self._say("starting", self.why)
            try:
                await asyncio.to_thread(self._folder)
                self.life = await self._begin()
            except (OSError, ValueError, StartFailed) as exc:
                self.failures += 1
                self.fruitless += getattr(exc, "of_the_folder", True)
                self.why = f"it did not start: {exc}"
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

    async def _begin(self) -> Life:
        self.starts += 1
        port, member, settings = _free_port(), self.member, self.settings
        log = self.folder / "second.log"
        await asyncio.to_thread(_fresh_log, log)
        orders = {
            "argv": [sys.executable, "-P", str(HERE / "inside.py")], "env": self._environment(port),
            "cwd": str(self.run / "home"), "log": str(log), "lock": str(self.folder / "run.lock"),
            "lock_seconds": settings.member_start_seconds, "end_seconds": settings.member_end_seconds,
            "inside_env": ORDERS,
            "inside": {
                "memory_bytes": memory_bytes(settings), "nice": NICE,
                "confinement": "required" if settings.member_confinement_required else "available",
                "reads": [*confine.SYSTEM_READS, *dict.fromkeys([sys.base_prefix, sys.prefix, sys.exec_prefix,
                                                                 str(Path(sys.executable).resolve().parent),
                                                                 *member.code])],
                "writes": [*confine.SYSTEM_WRITES, str(self.run)], "keep_out": list(member.keep_out),
                "module": "" if member.path else member.module, "path": member.path, "argv": list(member.argv)},
        }
        with open(log, "ab") as out:
            process = await asyncio.create_subprocess_exec(
                sys.executable, "-P", str(HERE / "keeper.py"), stdin=asyncio.subprocess.PIPE,
                stdout=asyncio.subprocess.PIPE, stderr=out, env=_passed(os.environ), start_new_session=True)
        life: Optional[Life] = None
        try:
            process.stdin.write(json.dumps(orders).encode() + b"\n")
            await process.stdin.drain()
            first = await self._first_word(process)
            life = Life(member, settings, port, process, int(first["pid"]))
            self._keep(self._listen(life))
            await self._until_up(life)
            return life
        except BaseException as exc:
            if life is None:
                await self._dismiss(process)
            else:
                self.end(life, str(exc) or type(exc).__name__, hard=True)
                await asyncio.shield(life.over.wait())
            if isinstance(exc, OSError):                # the keeper's pipe broke
                raise StartFailed(f"{type(exc).__name__}: {exc}", of_the_folder=False) from exc
            raise

    async def _dismiss(self, process: asyncio.subprocess.Process) -> None:
        """A keeper that has not said that it started anything: the end of its input ends it, and what it started."""
        try:
            process.stdin.close()
            await asyncio.wait_for(process.wait(), self.settings.member_end_seconds + self.settings.member_stop_seconds)
        except (asyncio.TimeoutError, OSError):
            process.kill()
            await process.wait()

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
        """Answers ``/health``, and is the process that was started: its port was free a moment ago, no more."""
        stands = Watch(life.pid, self.settings.member_start_seconds)
        while True:
            asked_at = time.monotonic()
            try:
                status, _ = await life.ask("GET", "/health")
                if status == 200:
                    status, said = await life.ask("GET", "/health/detailed",
                                                  seconds=self.settings.member_silence_seconds)
                    if status != 200 or said.get("pid") != life.pid:
                        raise StartFailed(f"something else answers on its port (HTTP {status})", of_the_folder=False)
                    return
            except NoAnswer:
                pass
            except Ended:
                raise self._ended_early(life) from None
            stands.not_heard(asked_at)
            if stands.hung():
                raise StartFailed(f"it stood still for {self.settings.member_start_seconds:g} s")
            if time.monotonic() - life.started > self.settings.member_turn_seconds:
                raise StartFailed(f"it was not up after {self.settings.member_turn_seconds:g} s")
            try:
                await life.pause(0.1)
            except Ended:
                raise self._ended_early(life) from None

    def _ended_early(self, life: Life) -> "StartFailed":
        if self.settings.member_confinement_required and not confined(life.limits):
            return StartFailed("it cannot be confined to its own folder here, and the settings require it",
                               of_the_folder=False)
        return StartFailed(life.why)

    async def _listen(self, life: Life) -> None:
        """The keeper's lines, to its end, which is the second Hermes' end."""
        while line := await life.process.stdout.readline():
            try:
                word = json.loads(line)
            except ValueError:
                continue
            if "limits" in word:
                life.limits = word["limits"]
                self.changed()
            if "exit" in word:
                life.exit = word["exit"]
        await life.process.wait()
        by_itself = not life.ended.is_set()
        if by_itself:
            life.why = f"it ended by itself (exit {life.exit})"
            life.ended.set()
        await life.close()
        life.over.set()
        logger.info("%s: process %d is gone: %s", self.member.name, life.pid, life.why)
        if self.life is life:
            self.why = life.why
            if by_itself or self.state == "up":
                self._after(life)

    # ── end ───────────────────────────────────────────────────────────────────────────────────────

    def end(self, life: Life, why: str, *, hard: bool, again: bool = True) -> None:
        """End it: ``hard`` at once, else it is asked and has ``member_end_seconds``. Everybody who waits for it hears
        of it now. ``again``: start the next one."""
        if life.ended.is_set():
            return
        life.why = why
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
                self._after(life)
            else:
                self._say("asleep", why)

    async def _insist(self, life: Life, hard: bool) -> None:
        """A keeper that does not end is ended itself; the kernel then ends the second Hermes with it (Linux)."""
        wait = self.settings.member_stop_seconds + (0 if hard else self.settings.member_end_seconds)
        try:
            await asyncio.wait_for(life.over.wait(), max(wait, 1.0))
        except asyncio.TimeoutError:
            logger.warning("%s: its keeper did not end; ending it", self.member.name)
            try:
                life.process.kill()
            except ProcessLookupError:
                pass

    def _after(self, life: Life) -> None:
        """The next one. One that answered nobody counts as a failure."""
        if self._closed:
            return
        if not life.answered:
            self.failures += 1
            self.fruitless += 1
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
        self._say("closed")

    # ── its folder ────────────────────────────────────────────────────────────────────────────────

    def _folder(self) -> None:
        """Before each start, in a thread: its folder is there, with the files the plugin gives it."""
        if self.fruitless >= self.settings.member_lives_before_new_folder and not self.renewed and self.run.exists():
            aside = self.folder / "run.set-aside"
            if aside.exists():
                shutil.rmtree(aside, ignore_errors=True)
            os.replace(self.run, aside)
            self.runs.forget_all()
            self.renewed = True
            logger.warning("%s: %d in a row answered nobody; its folder is made anew and members' conversations begin "
                           "again (the old one: %s)", self.member.name, self.fruitless, aside)
        for name in ("hermes", "home", "tmp", "locks", "pycache"):
            (self.run / name).mkdir(parents=True, exist_ok=True, mode=0o700)
        for name, text in self.member.files.items():
            put(self.run / "hermes", name, text)

    def _environment(self, port: int) -> dict[str, str]:
        run = self.run
        return {
            **_passed(os.environ), **{str(k): str(v) for k, v in self.member.env.items()},
            "HERMES_HOME": str(run / "hermes"), "HOME": str(run / "home"),
            "TMPDIR": str(run / "tmp"), "TMP": str(run / "tmp"), "TEMP": str(run / "tmp"),
            "XDG_RUNTIME_DIR": str(run / "tmp"), "XDG_CONFIG_HOME": str(run / "home/.config"),
            "XDG_CACHE_HOME": str(run / "home/.cache"), "XDG_DATA_HOME": str(run / "home/.local/share"),
            "XDG_STATE_HOME": str(run / "home/.local/state"),
            "HERMES_GATEWAY_LOCK_DIR": str(run / "locks"), "PYTHONPYCACHEPREFIX": str(run / "pycache"),
            "PYTHONPATH": os.pathsep.join(self.member.code), "PYTHONUNBUFFERED": "1",
            "HERMES_DISABLE_LAZY_INSTALLS": "1",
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
        trim(self.folder / "second.log")

    def _say(self, state: str, why: str = "") -> None:
        self.state, self.why = state, why
        self.changed()

    def _keep(self, work: Any) -> asyncio.Task:
        task = asyncio.ensure_future(work)
        self._tasks.add(task)
        task.add_done_callback(self._tasks.discard)
        return task


def confined(limits: Mapping[str, Any]) -> bool:
    """Whether the second Hermes said that it reaches nothing outside of its folder."""
    return bool(limits.get("landlock")) and not limits.get("left_open")


class StartFailed(Exception):
    def __init__(self, why: str, *, of_the_folder: bool = True) -> None:
        super().__init__(why)
        self.of_the_folder = of_the_folder              # whether a new folder could be the cure


def _passed(environ: Mapping[str, str]) -> dict[str, str]:
    return {name: environ[name] for name in PASSED_ENV if name in environ}


def _free_port() -> int:
    with socket.socket() as sock:
        sock.bind(("127.0.0.1", 0))
        return int(sock.getsockname()[1])


def _fresh_log(path: Path) -> None:
    """One log per second Hermes, and the one before."""
    if path.exists():
        os.replace(path, path.with_name(path.name + ".1"))


def trim(path: Path) -> None:
    """A log another process keeps open and writes at its end: a full one is copied and emptied in place."""
    try:
        if path.stat().st_size > LOG_BYTES:
            shutil.copyfile(path, path.with_name(path.name + ".1"))
            os.truncate(path, 0)
    except OSError:
        pass


def put(home: Path, name: str, text: str) -> None:
    """Write ``name`` below ``home``, a folder the second Hermes writes in: nothing there is followed or opened. A link
    or a FIFO in the place of a folder is refused, one in the place of the file is replaced."""
    parts = Path(name).parts
    if not parts or Path(name).is_absolute() or ".." in parts:
        raise ValueError(f"{name!r} is no path below the home")
    if os.name != "posix":
        target = home / name
        target.parent.mkdir(parents=True, exist_ok=True)
        target.write_text(text, encoding="utf-8")
        return
    folder = os.open(home, os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW | os.O_CLOEXEC)
    try:
        for part in parts[:-1]:
            try:
                os.mkdir(part, 0o700, dir_fd=folder)
            except FileExistsError:
                pass
            below = os.open(part, os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW | os.O_CLOEXEC, dir_fd=folder)
            os.close(folder)
            folder = below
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
