"""The member-profile check, asked from outside: in a process of its own, within the operator's limits, once at a time.

Whoever asks about a member profile (a member's message, ``/policy``, the settings page, the CLI, an apply) asks here, and
:mod:`.examine` answers in the checker's process:

* **its own process**: what a profile's files cost to read, in time, memory or by never ending, is that process's to pay. At
  the limit it is ended, and the profile has not passed (:data:`Answer.unfinished` says why and what to do). Nothing answers
  in its place: a check that did not run is a check that failed;
* **limits the operator sets** (``member_check_seconds``, ``member_check_megabytes``): for one profile, from the start of the
  process (or of its turn, where one process checks several) to its answer;
* **one at a time**: of all who ask about a profile at once, one starts the process and the others take its answer
  (:class:`Flight`). An answer is good for a caller when its check began after the caller asked, or when nothing the check
  looked at has changed since (:class:`.seen.Seen`): an unchanged profile costs a look at its files' signatures, no process;
* **the running code**: the process gets the plugin's code as this process loaded it (:data:`_SOURCE`), so an update of the
  plugin on disk changes nothing before the gateway restarts, and neither does a file changed in the plugin's folder.

A check that a limit ended is tried again when the profile changes, or after a pause that grows with every try
(:func:`_pause`): a host that was busy recovers by itself, and a profile that always runs into the limit costs little.
"""

from __future__ import annotations

import collections
import concurrent.futures
import hashlib
import json
import logging
import marshal
import os
import queue
import subprocess
import sys
import threading
import time
from dataclasses import dataclass, field, replace
from pathlib import Path
from typing import Any, Iterable, Optional, Union

from .. import config, hermes_api
from . import examine
from .restricted import ProfileCheck
from .seen import Seen, sign

logger = logging.getLogger("ctx_discord_policy")

SECONDS_SETTING, MEGABYTES_SETTING = "member_check_seconds", "member_check_megabytes"
BYTECODE = "checker-bytecode"       # a folder in the plugin's data folder
KEPT = 4                    # answers kept per profile: for each question, and Hermes' own files come and go in its folders

# ── the code the process runs ────────────────────────────────────────────────────────────────────────

_PACKAGE = Path(__file__).resolve().parents[1]                 # ``dsp``


def _read_source() -> dict[str, tuple[str, bytes]]:
    """``module name -> (file, source)`` of what the checker's process needs of the plugin."""
    files = [*_PACKAGE.glob("*.py"), *(_PACKAGE / "managed").glob("*.py"), *(_PACKAGE / "store").glob("*.py"),
             *(_PACKAGE / "second" / name for name in ("__init__.py", "home.py"))]
    out = {}
    for path in sorted(files):
        parts = ("dsp", *path.relative_to(_PACKAGE).with_suffix("").parts)
        out[".".join(parts[:-1] if parts[-1] == "__init__" else parts)] = (str(path), path.read_bytes())
    return out


_SOURCE = _read_source()
_CODE: Optional[bytes] = None
_CODE_LOCK = threading.Lock()


def _code() -> bytes:
    """:data:`_SOURCE` compiled, as one block of bytes; made once."""
    global _CODE
    with _CODE_LOCK:
        if _CODE is None:
            _CODE = marshal.dumps({name: (file, os.path.basename(file) == "__init__.py",
                                          compile(source, file, "exec", dont_inherit=True))
                                   for name, (file, source) in _SOURCE.items()})
        return _CODE


# The first lines of the process: its limits are set by ``worker.main`` before anything else is imported, which needs the
# plugin's code from the caller (a finder in front of the others), not from the disk.
_BOOT = """
import json, marshal, sys
lines = sys.stdin.buffer
header = json.loads(lines.readline())
code = marshal.loads(lines.read(header["code"]))
sys.path[:] = header["path"]
sys.dont_write_bytecode, sys.pycache_prefix = False, header["bytecode"]
from importlib.machinery import ModuleSpec
class Given:
    @staticmethod
    def find_spec(name, path=None, target=None):
        if name not in code:
            return None
        spec = ModuleSpec(name, Given, origin=code[name][0], is_package=code[name][1])
        spec.has_location = True
        return spec
    @staticmethod
    def create_module(spec):
        return None
    @staticmethod
    def exec_module(module):
        exec(code[module.__spec__.name][2], module.__dict__)
sys.meta_path.insert(0, Given)
from dsp.managed.worker import main
main(header, lines)
"""


# ── question and answer ──────────────────────────────────────────────────────────────────────────────

@dataclass(frozen=True)
class Limits:
    seconds: float
    megabytes: int


def limits(root: Path) -> Limits:
    return Limits(float(config.setting(root, SECONDS_SETTING)), int(config.setting(root, MEGABYTES_SETTING)))


@dataclass(frozen=True)
class Question:
    """What is asked about one profile. ``prepare``: also as the plugin would prepare it, from its ``record`` of the
    profile (the ledger's); ``settle``: write that preparation (:func:`.examine._settle`)."""
    profile: str
    root: str
    unlocked: tuple[str, ...] = ()
    prepare: bool = False
    record: Optional[str] = None           # JSON
    settle: Optional[str] = None           # JSON
    toolsets: Optional[frozenset[str]] = None      # the plugin toolsets this process knows; None: it cannot say
    environment: str = ""                  # a hash of this process's environment, which the check reads too
    second: bool = False                   # also what its second Hermes runs with (dsp.second.home)

    def order(self, seconds: float) -> dict[str, Any]:
        return {"profile": self.profile, "root": self.root, "unlocked": list(self.unlocked), "prepare": self.prepare,
                "record": json.loads(self.record) if self.record else None,
                "settle": json.loads(self.settle) if self.settle else None,
                "toolsets": None if self.toolsets is None else sorted(self.toolsets), "seconds": seconds,
                **({"second": True} if self.second else {})}

    @property
    def place(self) -> tuple[str, str]:
        return self.root, self.profile

    def covers(self, asked: "Question") -> bool:
        """Whether the answer to this question answers ``asked``: every answer holds the check of the profile as it is."""
        mine = self if asked.second else replace(self, second=False)
        return mine == asked or (self.prepare and not asked.prepare and asked.settle is None
                                 and replace(mine, prepare=False, record=None) == asked)


def question(profile: str, root: Any, unlocked: Iterable[str] = (), *, record: Optional[dict] = None,
             settle: Optional[dict] = None, second: bool = False) -> Question:
    """``record``: ask about the profile as prepared too; with ``settle``, have it written."""
    environment = hashlib.sha256("\0".join(f"{k}={v}" for k, v in sorted(os.environ.items()))
                                 .encode("utf-8", "surrogateescape")).hexdigest()
    return Question(str(profile), str(root), tuple(unlocked), record is not None and settle is None,
                    None if record is None else json.dumps(record, sort_keys=True, default=str),
                    None if settle is None else json.dumps(settle, sort_keys=True, default=str),
                    hermes_api.plugin_toolset_names(), environment, second)


@dataclass(frozen=True)
class Prepared:
    """The profile as the plugin would prepare it: ``why`` it cannot be, the ``check`` of it, the ``changes``, the
    plugin's ``record`` after them, the ``file`` it was made from, whether its working ``workspace`` is to be created."""
    why: Optional[str]
    check: ProfileCheck
    changes: list
    record: dict
    file: Optional[str]
    workspace: bool


@dataclass
class Answer:
    question: Question
    check: ProfileCheck
    prepared: Optional[Prepared] = None
    settled: Optional[dict] = None
    commands: Optional[frozenset[str]] = None      # names a member could type; None: they cannot be listed
    second: Optional[dict] = field(default=None, repr=False)       # holds keys
    unfinished: Optional[str] = None               # why the check did not come to an end
    seen: Optional[Seen] = None
    again_at: float = 0.0                          # an unfinished one: not before this (monotonic) while nothing changed
    glance: Any = None
    bound: Any = None                              # the limits it ran within
    took: float = 0.0
    most: Optional[int] = None                     # MiB

    def holds(self) -> bool:
        """Whether this is the answer now, without asking again."""
        if self.question.settle is not None:
            return False
        if self.unfinished is not None:
            return time.monotonic() < self.again_at and self.bound == limits(Path(self.question.root)) \
                and self.glance == _glance(self.question)
        return self.seen is not None and self.seen.same()


def _glance(asked: Question) -> Any:
    """What of a profile is looked at where no check came to an end, which would know what it read."""
    home = Path(asked.root) / "profiles" / asked.profile
    paths = [home, *(home / name for name in ("config.yaml", ".env", "SOUL.md", "skills", "plugins", "auth.json"))]
    times = []
    for path in paths:
        try:
            st = os.stat(path)
            times.append((st.st_mtime_ns, st.st_ctime_ns) if path != home else None)
        except OSError as exc:
            times.append(type(exc).__name__)
    return [[sign(path) for path in paths], times]


def _pause(took: float, tries: int) -> float:
    """How long an unfinished check is not repeated for an unchanged profile: as long as it took, twice that after the
    second try in a row, and so on up to 32 times. A profile that always runs into the limit then takes a thirtieth of one
    processor, and what was only slow once is tried again at once."""
    return took * 2 ** min(tries - 1, 5)


class Flight:
    """One profile's check on its way: who asked, when it began, and the answer for everyone who waits."""

    def __init__(self, asked: Question) -> None:
        self.question = asked
        self.began: Optional[float] = None
        self.future: concurrent.futures.Future = concurrent.futures.Future()
        self.future.set_running_or_notify_cancel()             # nobody who waits can cancel it for the others

    def answers(self, asked: Question, since: float) -> bool:
        return self.question.covers(asked) and (self.began is None or self.began >= since)


_LOCK = threading.Lock()
_FLIGHTS: dict[tuple[str, str], Flight] = {}
_ANSWERS: dict[tuple[str, str], "collections.deque[Answer]"] = {}
_TRIES: dict[tuple[str, str], int] = {}


def now() -> float:
    return time.monotonic()


def look(asked: Question, since: float, landed: Optional[Flight] = None) -> Union[Answer, Flight]:
    """The answer to ``asked`` for who asked at ``since`` (:func:`now`), or the flight to wait for; never waits itself. After
    the flight's end the same call again, with the flight as ``landed``, gives the answer or, where that check began before
    ``since`` or was about another question and the profile changed meanwhile, the next flight."""
    if landed is not None and landed.future.done() and landed.answers(asked, since):
        return landed.future.result()
    known = _known(asked)
    if known is not None:
        return known
    with _LOCK:
        flight = _FLIGHTS.get(asked.place)
        if flight is None:
            flight = _FLIGHTS[asked.place] = Flight(asked)
        if flight.began is not None:
            return flight
    _start([flight])                       # also one that waits in another run's row: a slow profile before it is not ours
    return flight


def _known(asked: Question) -> Optional[Answer]:
    with _LOCK:
        kept = list(_ANSWERS.get(asked.place) or ())
    for answer in reversed(kept):
        if answer.question.covers(asked) and answer.holds():
            return answer
    return None


def ask(questions: Iterable[Question]) -> list[Answer]:
    """The answers to ``questions``, one process for all that need one; waits for them."""
    questions = list(questions)
    since = now()
    out: dict[int, Answer] = {}
    while len(out) < len(questions):
        mine: list[Flight] = []
        waiting: dict[int, tuple[Flight, bool]] = {}
        for i, asked in enumerate(questions):
            if i in out:
                continue
            known = _known(asked)
            if known is not None:
                out[i] = known
                continue
            with _LOCK:
                flight = _FLIGHTS.get(asked.place)
                if flight is None:
                    flight = _FLIGHTS[asked.place] = Flight(asked)
                    mine.append(flight)
                waiting[i] = flight, flight.answers(asked, since)
        if mine:
            _start(mine)
        for i, (flight, good) in waiting.items():
            answer = flight.future.result()
            if good:
                out[i] = answer
    return [out[i] for i in range(len(questions))]


def _start(flights: list[Flight]) -> None:
    """Its own thread for each run, not one of the gateway's: a check takes as long as it takes."""
    try:
        threading.Thread(target=_fly, args=(flights,), name=f"ctx-discord-policy check {flights[0].question.profile}",
                         daemon=True).start()
    except RuntimeError as exc:                # no thread to be had
        for flight in flights:
            with _LOCK:
                if flight.began is not None:
                    continue
                flight.began = now()
            _land(flight, _not_finished(flight.question, f"it could not be started ({exc})", "", 0.0))


def _fly(flights: list[Flight]) -> None:
    process: Optional[Process] = None
    try:
        for flight in flights:
            with _LOCK:
                if flight.began is not None:
                    continue                       # another run took it out of this row
                flight.began = now()
            try:
                answer, process = _answer(flight, process)
            except Exception as exc:  # noqa: BLE001 -- whatever happened here, the profile has not passed
                if process is not None:
                    process.end()                  # the one the row had before; one started for this check is ended already
                process = None
                logger.exception("ctx_discord_policy: the check of profile %r failed", flight.question.profile)
                answer = _not_finished(flight.question, f"it could not be run ({type(exc).__name__}: {exc})", "",
                                       now() - flight.began)
            _land(flight, answer)
    finally:
        if process is not None:
            process.end()


def _answer(flight: Flight, process: Any) -> tuple[Answer, Any]:
    asked = flight.question
    bound = limits(Path(asked.root))
    used = process is not None
    if process is None:
        process = start(bound, Path(asked.root))
    answer = _asked_of(process, asked)
    if answer.unfinished is not None:
        process.end()
        process = None
        if used and asked.settle is None and not answer.unfinished.startswith(_AT_TIME):
            # what the profiles before it left in the process may be why: once more in one of its own (never a write: the
            # first process may have written before it ended)
            process = start(bound, Path(asked.root))
            answer = _asked_of(process, asked)
            if answer.unfinished is not None:
                process.end()
                process = None
    answer.bound = bound
    return answer, process


def _asked_of(process: Any, asked: Question) -> Answer:
    try:
        return process.ask(asked)
    except BaseException:
        process.end()
        raise


def _land(flight: Flight, answer: Answer) -> None:
    """Whatever happens here, those who wait get the answer."""
    try:
        _keep(flight, answer)
    finally:
        with _LOCK:
            if _FLIGHTS.get(flight.question.place) is flight:
                del _FLIGHTS[flight.question.place]
        flight.future.set_result(answer)


def _keep(flight: Flight, answer: Answer) -> None:
    place = flight.question.place
    if answer.unfinished is not None:
        with _LOCK:
            tries = _TRIES[place] = _TRIES.get(place, 0) + 1
        answer.again_at = now() + _pause(answer.took, tries)
        answer.glance = _glance(flight.question)
        logger.warning("ctx_discord_policy: the check of member profile %r did not come to an end after %.1f s: %s",
                       flight.question.profile, answer.took, answer.unfinished)
    with _LOCK:
        if answer.unfinished is None:
            _TRIES.pop(place, None)
        if flight.question.settle is None and not (answer.seen is not None and answer.seen.fresh):
            _ANSWERS.setdefault(place, collections.deque(maxlen=KEPT)).append(answer)


def forget() -> None:
    """Drop every answer kept (tests)."""
    with _LOCK:
        _ANSWERS.clear()
        _TRIES.clear()


# ── the process ──────────────────────────────────────────────────────────────────────────────────────

_AT_TIME = "it took longer than"


def _not_finished(asked: Question, why: str, remedy: str, took: float, most: Optional[int] = None) -> Answer:
    text = f"its check did not come to an end, so it counts as failed: {why}" + (f". {remedy}" if remedy else "")
    failed = ProfileCheck(asked.profile, (text,))
    ready = Prepared(text, failed, [], json.loads(asked.record or "{}"), None, False) if asked.prepare else None
    return Answer(asked, failed, ready, unfinished=why, took=took, most=most)


def _remedy(setting: str) -> str:
    return ("Take out of the profile what a member profile does not need (its skills are disabled for members anyway; "
            f"large or unusual files in its home), or raise {hermes_api.PLUGIN}'s setting {setting} where this host is slow "
            "or the profile is meant to be that large")


@dataclass(frozen=True)
class Told:
    """What the process answered, or ``why`` it did not and what to do about it."""
    answer: Any
    took: float
    why: str = ""
    remedy: str = ""
    most: Optional[int] = None


class Process:
    """One checker's process: started within limits, asked one profile after another, ended by its own number."""

    def __init__(self, bound: Limits, root: Path, *, home: Optional[Path] = None,
                 environment: Optional[dict[str, str]] = None) -> None:
        """``home`` and ``environment``: Hermes' home and the environment of the process, where they are not ``root`` and
        this process's own."""
        self.bound = bound
        self.began = now()
        self.asked = False
        self.stage = "starting"
        self.said: queue.Queue = queue.Queue()
        self.errors: collections.deque = collections.deque(maxlen=20)
        code = _code()
        data = Path(root) / "plugin-data" / hermes_api.PLUGIN
        header = {"seconds": bound.seconds, "megabytes": bound.megabytes, "code": len(code), "root": str(root),
                  "data": str(data), "path": [p or os.getcwd() for p in sys.path],
                  # Hermes' container images write no bytecode: every process compiles Hermes anew, two thirds of a check's
                  # time. There the checker keeps what it compiled in the plugin's own folder.
                  "bytecode": str(data / BYTECODE) if sys.dont_write_bytecode else sys.pycache_prefix}
        if not sys.executable:
            raise OSError("this Python does not say where its interpreter is (sys.executable)")
        self.popen = subprocess.Popen(
            [sys.executable, "-I", "-c", _BOOT], stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=subprocess.PIPE,
            env={**(os.environ if environment is None else environment), "HERMES_HOME": str(home or root)},
            start_new_session=True, close_fds=True, creationflags=getattr(subprocess, "CREATE_NO_WINDOW", 0))
        self._reader = self._error_reader = self._writer = None
        try:
            self._reader = self._thread(self._read, "answers")
            self._error_reader = self._thread(self._read_errors, "errors")
            self._send(json.dumps(header).encode() + b"\n" + code)
        except BaseException:                      # no thread to be had: nothing would ever end the process
            self.end()
            raise

    @staticmethod
    def _thread(run: Any, what: str) -> threading.Thread:
        thread = threading.Thread(target=run, name=f"ctx-discord-policy check: {what}", daemon=True)
        thread.start()
        return thread

    def _send(self, data: bytes) -> None:
        """In a thread: a process that does not read would hold the caller past its limit."""
        previous = self._writer

        def write() -> None:
            if previous is not None:
                previous.join()
            try:
                self.popen.stdin.write(data)
                self.popen.stdin.flush()
            except (OSError, ValueError):
                pass                                # it ended: the reader says so

        self._writer = self._thread(write, "orders")

    def _read(self) -> None:
        try:
            for line in self.popen.stdout:
                said = json.loads(line)
                self.said.put(said if isinstance(said, dict) else {"broken": f"a {type(said).__name__}"})
        except (OSError, ValueError) as exc:
            self.said.put({"broken": f"{type(exc).__name__}: {exc}"})
        self.said.put(None)

    def _read_errors(self) -> None:
        try:
            for line in self.popen.stderr:
                self.errors.append(line[:2000].decode("utf-8", "replace").rstrip())
        except (OSError, ValueError):
            pass

    def ask(self, asked: Question) -> Answer:
        told = self.tell(asked.order(self.bound.seconds))
        if told.answer is None:
            return _not_finished(asked, told.why, told.remedy, told.took, told.most)
        return _read_answer(asked, told.answer, told.took)

    def tell(self, order: dict[str, Any]) -> "Told":
        """Give the process ``order`` and wait for what comes of it."""
        began = now() if self.asked else self.began
        self.asked = True
        self._send(json.dumps({"seconds": self.bound.seconds, **order}).encode() + b"\n")
        end = began + self.bound.seconds
        while True:
            try:
                said = self.said.get(timeout=max(0.0, end - now()))
            except queue.Empty:
                self.end()
                return Told(None, now() - began, f"{_AT_TIME} {self.bound.seconds:g} seconds and was ended (it was "
                            f"{self.stage})", _remedy(SECONDS_SETTING))
            if said is None or "broken" in said:
                self.end()
                return Told(None, now() - began, self._ending(said), "The gateway's log has the details")
            if "stage" in said:
                self.stage = said["stage"]
            elif "log" in said:
                logger.log(int(said["log"]), "%s", said["text"])
            elif "out_of_memory" in said:
                self.end()
                return Told(None, now() - began, f"it needed more than {self.bound.megabytes} MiB of memory (it was "
                            f"{self.stage})", _remedy(MEGABYTES_SETTING), said["out_of_memory"])
            elif "answer" in said:
                return Told(said["answer"], now() - began)

    def _ending(self, said: Optional[dict]) -> str:
        code = self.popen.returncode
        for line in list(self.errors):
            logger.warning("ctx_discord_policy: the checker's process: %s", line)
        if said is not None:
            return f"its process said something the plugin cannot read ({said['broken']})"
        how = f"was ended by signal {-code}" if code is not None and code < 0 else f"ended with status {code}"
        if code == -9:
            how += ", from outside (a system short of memory does that)"
        last = next((line for line in reversed(self.errors) if line.strip()), "")
        return f"its process {how} while it was {self.stage}" + (f" ({last[:300]})" if last else "")

    def end(self) -> None:
        """End the process and what it started, by the numbers this object got when it started it."""
        if self.popen.returncode is None:
            try:
                if hasattr(os, "killpg"):
                    os.killpg(self.popen.pid, 9)
                else:
                    self.popen.kill()
            except (OSError, ProcessLookupError):
                pass
        try:
            self.popen.wait(timeout=5)
        except subprocess.TimeoutExpired:          # the kernel holds it (a file system that hangs): nothing waits for it
            logger.warning("ctx_discord_policy: the checker's process %d does not end", self.popen.pid)
        for thread, pipe in ((self._writer, self.popen.stdin), (self._reader, self.popen.stdout),
                             (self._error_reader, self.popen.stderr)):
            if thread is not None:
                thread.join(timeout=1)
            if thread is not None and thread.is_alive():
                continue                           # something the process started holds the other end: closing would wait
            try:
                pipe.close()
            except (OSError, ValueError):
                pass


def _read_answer(asked: Question, plain: Any, took: float) -> Answer:
    try:
        if plain["profile"] != asked.profile:
            raise ValueError("the answer is another profile's")
        name = asked.profile
        ready = None
        if asked.prepare:
            p = plain["prepared"]
            ready = Prepared(p["why"], examine.as_check(name, p["check"]), [examine.as_change(c) for c in p["changes"]],
                             dict(p["record"]), p["file"], bool(p["workspace"]))
        settled = dict(plain["settled"]) if asked.settle is not None else None
        named = plain.get("commands")
        return Answer(asked, examine.as_check(name, plain.get("check")), ready, settled,
                      None if named is None else frozenset(map(str, named)), seen=Seen.of(plain["seen"]) if plain.get("seen")
                      else None, took=took, most=plain.get("most"),
                      second=dict(plain["second"]) if asked.second and plain.get("second") else None)
    except (TypeError, KeyError, ValueError, AttributeError) as exc:
        return _not_finished(asked, f"its answer cannot be read ({type(exc).__name__}: {exc})", "", took)


def start(bound: Limits, root: Path) -> Any:
    """The checker's process (the tests put one in its place that answers in the test's own process)."""
    return Process(bound, root)

