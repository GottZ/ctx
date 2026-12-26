"""What the gateway that runs lets people in by, told to a process outside it (the CLI, the dashboard).

A gateway takes ``.env`` and config.yaml's top-level values into its environment as it starts and keeps them, so the files
as they are now do not say what it goes by, and nothing outside it can read the environment it has by now. Its own copy of
the plugin can (:func:`dsp.hermes_api.held`): the timer of :mod:`.withdraw` leaves it in :data:`FILENAME` when the bot
connects, and again when it changed (:func:`record`). The gates are written out: ids, names and yes or no, as in config.yaml.
Of a variable config.yaml names there as ``${NAME}`` only a salted digest is: enough to tell whether it is what the files and
the start of the gateway say (:func:`known`), and where it is not, there is no answer.

The record also says that a gateway runs where Hermes names none, as from another container (:func:`unnamed`).

Where none runs with the bot, the record of the last one is all that says what the next is started with: a service or a
container sets its environment, and no process outside sees that. What the record does not say is not known, and that is no
sign that nobody would get in: the last role stays then (:attr:`Known.unsure`).
"""

from __future__ import annotations

import contextlib
import dataclasses
import hashlib
import json
import logging
import os
import secrets
import sys
from pathlib import Path
from typing import Any, Iterable, Mapping, Optional

from .. import hermes_api
from ..store.file import _write_atomic
from . import ledger
from .ledger import START_TOLERANCE
from .liveness import GatewayStart

logger = logging.getLogger("ctx_discord_policy")

FILENAME = "running-gateway.json"


_BOUND: dict[str, Any] = {}         # home -> the environment Hermes bound for the bot's connection, None without one


def connected(root: Path) -> None:
    """Called where the bot's connection runs (its handlers, and each event): what Hermes bound there is what its adapter reads,
    as long as the connection lasts (:class:`dsp.hermes_api.Held`)."""
    _BOUND[str(root)] = hermes_api.bound_scope()


def _inside(root: Path, start: GatewayStart) -> bool:
    """Whether this process is the gateway: the one Hermes names, or where it names none, the one the bot is connected in.
    Hermes' mark in the environment (``_HERMES_GATEWAY``) does not say: what a gateway starts has it, too."""
    return start.pid == os.getpid() or start.pid is None and str(root) in _BOUND


def _held(root: Path) -> list[hermes_api.Held]:
    return hermes_api.held(root, _BOUND.get(str(root)))


def record(root: Path) -> None:
    """In the gateway: write down what it goes by, where that is not what the record says. Never raises: without a record
    nothing is known."""
    path = None
    try:
        path = hermes_api.plugin_data_dir(root) / FILENAME
        looks = hermes_api.dotenv_looks(root)              # before the environment: one written since is not in it
        pid = os.getpid()
        started = hermes_api.process_started_at(pid)
        before = _of(root, GatewayStart(pid, started))
        salt = before.get("salt") or secrets.token_hex(16)
        # as the first look found each .env, unless one was written before it and after the start
        first = before["first"] if before else looks if all(
            hermes_api.looks_older(look, started) for look in looks.values()) else None
        config = hermes_api.config_path(root)
        folder = hermes_api._managed_folder()
        beside = hermes_api.files_beside_config(root, [folder] if folder else [])
        files = [content or b"" for name, content in beside if not name.endswith(".env")]
        names = hermes_api.named_by_gates([*files, hermes_api.read_small(config, limit=sys.maxsize) if config.is_file() else b""])
        given = None
        with contextlib.suppress(hermes_api.HermesUnavailable):
            given = _given(root, salt, {*names, *hermes_api.named_on_the_way(root, names, beside)}, folder)
        told = {"pid": pid, "started_at": started, "mark": hermes_api.process_mark(pid), "system": hermes_api.system_start(),
                "lock": hermes_api.own_gateway_lock(root), "given": given, "salt": salt, "first": first,
                "last": looks, "held": [
            {"how": has.how, "dotenv": has.dotenv, "gates": has.gates,
             "named": {name: _digest(salt, name, has.environment.get(name)) for name in sorted(names)}} for has in _held(root)]}
        if told != before:
            _write_atomic(path, told)
    except Exception:  # noqa: BLE001 -- what stands there may be old: outside, nothing is known then
        logger.debug("ctx_discord_policy: what this gateway lets people in by could not be recorded", exc_info=True)
        with contextlib.suppress(OSError):
            if path is not None:
                path.unlink(missing_ok=True)


@dataclasses.dataclass(frozen=True)
class Known:
    """What the gateway that runs goes by (``held``), and whether each ``.env`` is as it found it when it started
    (``settled``): then its adapter goes by all of this already. Where none runs with the bot, what the last one was started with
    that lets people in (``given``; None for what it had not): the next one is started so, too, by the same service or container.
    ``unsure``: what of that is not known, and what to do; no role goes then unless another one stays on the list, which keeps
    everybody else out whatever the next one is started with."""
    held: tuple[hermes_api.Held, ...] = ()
    settled: bool = False
    given: Optional[dict[str, Optional[str]]] = None
    unsure: Optional[str] = None


def unnamed(root: Path) -> Optional[str]:
    """Why a gateway may run although Hermes names none (:func:`dsp.hermes_api.live_gateway_pid`), and what to do; None only
    where something says that none does: nobody holds its lock, and the last one here is over, by the record it left or by the
    file Hermes keeps of it (:func:`dsp.hermes_api.last_state`), or none has run here yet. That one of its files is gone says
    nothing: someone may have taken it away."""
    try:
        path = hermes_api.plugin_data_dir(root) / FILENAME
    except Exception as exc:  # noqa: BLE001 -- what cannot be looked at is no sign of anything
        return f"{_MAYBE}, as the plugin's data folder cannot be reached ({type(exc).__name__}): {_THERE}"
    locked, lock = hermes_api.gateway_lock(root)
    if locked is None:
        return f"{_MAYBE}, as {Path(root) / 'gateway.lock'} cannot be looked at: {_THERE}"
    if locked:
        return f"a process holds {Path(root) / 'gateway.lock'}, and Hermes does not say here which gateway runs: {_THERE}"
    told, over = {}, None
    try:
        told = json.loads(hermes_api.read_small(path))
        over = _over(told, lock) or (told["pid"], told["mark"]) == hermes_api.ended_itself(root)
    except FileNotFoundError:
        pass
    except (OSError, ValueError, KeyError, TypeError):
        over = False
    if over is False:
        return (f"{_MAYBE}: one left its record, and nothing here says that it has ended: {_THERE}. Where none runs any more, "
                f"{_START}. {hermes_api.BY_HAND}")
    wrote, ended = hermes_api.last_state(root)
    if ended or over and _of_the_same(told, wrote) or _none_yet(root):
        return None
    state = Path(root) / hermes_api.STATE_FILE
    if ended is None:
        return f"{_MAYBE}: nobody holds {Path(root) / 'gateway.lock'}, but {state} cannot be looked at: {_THERE}"
    found = "is not there, and its folder changed a moment ago" if hermes_api.absent(state) else "changed a moment ago"
    return (f"{_MAYBE}: nobody holds {Path(root) / 'gateway.lock'}, but {state} {found}, and one that runs writes it every "
            f"minute: {_THERE}. Where none runs any more, do it again in a few minutes, or start it; where a service keeps "
            "starting it, stop that first")


def beside(root: Path, pid: int) -> Optional[str]:
    """Why a gateway may run beside the one Hermes names (``pid``), and what to do: another left its record, and nothing says
    that it has ended. The one named can be one without a bot, as Hermes' dashboard starts for its own sessions wherever nobody
    holds the lock that is there."""
    try:
        path = hermes_api.plugin_data_dir(root) / FILENAME
    except Exception as exc:  # noqa: BLE001 -- as in :func:`unnamed`
        return f"{_MAYBE} beside process {pid}, as the plugin's data folder cannot be reached ({type(exc).__name__}): {_THERE}"
    try:
        told = json.loads(hermes_api.read_small(path))
        started = hermes_api.process_started_at(pid)
        if told["pid"] == pid and (started is None or abs(told["started_at"] - started) < START_TOLERANCE):
            return None
        _locked, lock = hermes_api.gateway_lock(root)
        # one process holds a lock: whoever has the file by now that the other one held, the other one has not
        if lock is not None and told["lock"] == lock or _over(told, lock):
            return None
    except FileNotFoundError:
        return None
    except (OSError, ValueError, KeyError, TypeError):
        pass
    return (f"{_MAYBE} beside the one Hermes names here (process {pid}): another left its record, and nothing here says that "
            f"it has ended: {_THERE}. Where only that one runs, {_START}. {hermes_api.BY_HAND}")


_MAYBE = "it is not known whether a gateway runs"
_THERE = "do this where the gateway runs (in its container, as its user), or in /policy"
_START = ("start the gateway: once its bot is connected, it says itself what is so, also after it has stopped again. "
          "Do not delete the record: what the gateway was started with is known by it alone")


def _over(told: Any, lock: Optional[int]) -> bool:
    """Whether the gateway that left the record ``told`` has ended, while no process holds ``gateway.lock`` (``lock``: that
    file's number): that is the file it held, or where a process id says it, its process is gone. False where that cannot be
    told: after the system was started anew, on another one, and where the lock is another file by now."""
    system, theirs = hermes_api.system_start(), told["system"]
    if system is None or theirs != system:
        return False
    runs = hermes_api.process_runs(told["pid"], told["started_at"])
    if runs or runs is False and not hermes_api.CONTAINERS:
        return not runs
    return lock is not None and told["lock"] == lock


def _of_the_same(told: dict[str, Any], wrote: Optional[tuple[Any, Any]]) -> bool:
    """Whether the gateway that left the record ``told`` is the one Hermes' file names (``wrote``), or that names none. A later
    one leaves no record before its bot connects, nor with an older version of the plugin."""
    return wrote is None or wrote[0] == told["pid"] and told.get("mark") in (None, wrote[1])


def _none_yet(root: Path) -> bool:
    """Whether no gateway has run on ``root``: it has none of the files one leaves, and the plugin's own record has nothing
    only a running one brings there: a server that is let in, and the timer."""
    if not all(hermes_api.absent(Path(root) / name) for name in hermes_api.GATEWAY_FILES):
        return False
    try:
        led = ledger.load(hermes_api.plugin_data_dir(root))
    except ledger.LedgerError:
        return False
    return not ledger.let_in(led) and ledger.RUNNING_CHECK not in led


def folders(root: Path, start: GatewayStart) -> list[Path]:
    """The administrator's folders that count: this process's, and the one the gateway that runs or ran last goes by, which its
    service or container may name to it alone. Raises ``HermesUnavailable`` where one of a gateway that runs cannot be told."""
    found = [hermes_api.managed_folder()]
    if start.pid not in (None, os.getpid()):
        by_name = hermes_api.managed_folder(hermes_api.started_with(int(start.pid or 0)).get(hermes_api.MANAGED_DIR, ""))
        given = _of(root, start).get("given") or {}
        if "managed" in given and given["managed"]["is"] != hermes_api.managed_mark(by_name):
            raise hermes_api.HermesUnavailable(f"the running gateway goes by another administrator's folder than {by_name} is here"
                                               ": do this as the gateway's user, or in /policy")
        found.append(by_name)
    if start.pid is None or without_bot(root, start):
        with contextlib.suppress(hermes_api.HermesUnavailable):                 # ``Known.unsure`` says so
            found.append(_folder_of_the_last(_last(root)))
    return [folder for folder in dict.fromkeys(found) if folder is not None]


def without_bot(root: Path, start: GatewayStart) -> bool:
    """Whether the gateway Hermes names serves no bot: what it goes by lets nobody in, and the bot's starts otherwise."""
    return start.pid not in (None, os.getpid()) and hermes_api.serves_no_bot(root, int(start.pid or 0))


def known(root: Path, start: GatewayStart, names: Iterable[str], on_the_way: Mapping[str, bool] = {}) -> Optional[Known]:
    """What the gateway that runs goes by: in it, what it has; outside, what it wrote down. Where none runs with the bot, what the
    last was started with. None where one runs that left no record (an older version of the plugin runs there, or its bot has not
    connected). ``names``: the variables config.yaml lets people in by, ``on_the_way``: those that count beside them
    (:func:`dsp.hermes_api.named_on_the_way`). Raises ``HermesUnavailable`` where something of it cannot be told, or whether one
    runs."""
    inside = _inside(root, start)
    if not inside and (start.pid is None or without_bot(root, start)):
        if start.unnamed:
            raise hermes_api.HermesUnavailable(start.unnamed)
        return _next(root, set(names), on_the_way)
    told = _of(root, start if start.pid is not None else GatewayStart(os.getpid(), hermes_api.process_started_at(os.getpid())))
    looks = hermes_api.dotenv_looks(root)
    settled = bool(told) and told["first"] == looks
    if inside:
        return Known(tuple(_held(root)), settled)
    if not told:
        return None
    if told["last"] != looks:                      # the gateway may take it, or have taken it, and nobody knows what it had before
        raise hermes_api.HermesUnavailable(".env was changed a moment ago, and the running gateway has not said yet what it goes "
                                           "by since: do it again in a minute, or in /policy")
    started, files = hermes_api.started_with(int(start.pid or 0)), hermes_api.profile_files(root)
    top = {str(k): str(v) for k, v in hermes_api.read_config_raw(root).items() if isinstance(v, (str, int, float, bool))}
    held = []
    for has in told["held"]:
        environment = dict(started)
        for name in names:
            environment.pop(name, None)
            if hermes_api.is_gate(name):                       # written out
                continue
            digest = has["named"].get(name, "")
            value = next((place[name] for place in (files, started, top)
                          if name in place and _digest(told["salt"], name, place[name]) == digest), None)
            if value is not None:
                environment[name] = value
            elif digest is not None:
                raise hermes_api.HermesUnavailable(f"the running gateway has not said what {name} is to it, or it changed since: "
                                                   "do this in /policy, or restart the gateway first")
        held.append(hermes_api.Held(has["how"], environment, has["dotenv"], has["gates"]))
    return Known(tuple(held), settled)


def _given(root: Path, salt: str, names: set[str], folder: Optional[Path]) -> dict[str, Any]:
    """In the gateway: what lets people in of the environment it was started with, a digest of the variables ``names``, how that
    names the administrator's folder and which one the gateway goes by, and a digest of what counts of its secret sources. Raises
    ``HermesUnavailable`` where it cannot read that environment."""
    started = hermes_api.started_with(os.getpid())
    return {"gates": hermes_api.given_gates(started),
            "named": {name: _digest(salt, name, started.get(name)) for name in sorted(names)},
            "managed": {"named": started.get(hermes_api.MANAGED_DIR, ""), "is": hermes_api.managed_mark(folder)},
            "sources": {name: _digest(salt, name, value) for name, value in sorted(hermes_api.supplied(root).items())
                        if name in names or hermes_api.is_gate(name)}}


def _last(root: Path) -> dict[str, Any]:
    """What the last gateway with the bot was started with, by its record. Raises ``HermesUnavailable`` where that does not say."""
    try:
        told = json.loads(hermes_api.read_small(hermes_api.plugin_data_dir(root) / FILENAME))
        given = told["given"]
        if given is not None:
            return {"gates": {str(k): str(v) for k, v in given["gates"].items()}, "named": dict(given["named"]),
                    "salt": str(told["salt"]), "managed": (str(given["managed"]["named"]), given["managed"]["is"]),
                    "sources": dict(given["sources"])}
        why = "the gateway that ran last could not read what it was started with"
    except FileNotFoundError:
        why = ("the gateway that ran last left no record of what it was started with (an older version of the plugin ran in it, its "
               "bot had not connected, or the record was removed)")
    except (OSError, ValueError, KeyError, TypeError, AttributeError):
        why = ("the record of the gateway that ran last does not say all it was started with (an older version of the plugin wrote "
               "it, or it cannot be read)")
    raise hermes_api.HermesUnavailable(why)


def _folder_of_the_last(last: dict[str, Any]) -> Optional[Path]:
    """The administrator's folder of ``last`` (:func:`_last`), None where it had none. Raises ``HermesUnavailable`` where it is not
    to be had here, or there is one here by now."""
    name, which = last["managed"]
    folder = hermes_api.managed_folder(name)
    if hermes_api.managed_mark(folder) != which:
        raise hermes_api.HermesUnavailable(
            f"the gateway that ran last went by no administrator's folder, and {folder} is one here" if which is None else
            f"the gateway that ran last went by the administrator's folder {name or 'of this system'}, which is not the same here")
    return folder


def _next(root: Path, names: set[str], on_the_way: Mapping[str, bool]) -> Known:
    """What the gateway that starts next is started with, by the record of the last one with the bot."""
    nowhere = str(Path(root) / "no-managed-folder")          # is not there: a role an administrator's folder has here is no other
    given: dict[str, Optional[str]] = {**dict.fromkeys(names), hermes_api.MANAGED_DIR: nowhere}
    last, whys, ways, read = None, [], [], False
    start_it = f"S{_START[1:]}"
    try:
        last = _last(root)
        given.update(last["gates"])
        _folder_of_the_last(last)
        given[hermes_api.MANAGED_DIR] = last["managed"][0] or None
    except hermes_api.HermesUnavailable as exc:
        whys.append(str(exc))
        ways += [start_it] if last is None else ["Do this where the gateway runs, as its user", start_it]
    known = last or {"named": {}, "sources": {}, "salt": ""}
    named, files = known["named"], hermes_api.profile_files(root)
    for name in sorted(names | set(on_the_way)):
        outside = on_the_way.get(name, False)
        if not outside and (hermes_api.is_gate(name) or name in files):    # written out, or read from the file again
            continue
        here = hermes_api.for_dotenv(root, name) if outside else os.environ.get(name)
        if name in named and named[name] in (None, _digest(known["salt"], name, here)):
            given[name] = None if named[name] is None else here
            if name not in on_the_way or given[name] == here:
                continue
        read = read or name in on_the_way and here is not None           # its value here stands in what was read of the files
        if name in named:
            whys.append(f"the gateway that ran last was started with {name}, which config.yaml or .env names, otherwise than this "
                        "process")
            ways.append("Set it here as there and run this in the default profile, or start the gateway and do this in /policy")
        elif last is not None:
            whys.append(f"whether the gateway is started with {name}, which config.yaml or .env names, is not known: it was named "
                        "since that ran last")
            ways.append(start_it)
    # what a secret source gives here and gave there: one of them may not reach it
    here = {name for name in files if hermes_api.is_gate(name) or name in names or name in on_the_way} - hermes_api.names_in_dotenvs(root)
    apart = sorted(name for name in here | set(known["sources"])
                   if known["sources"].get(name) != _digest(known["salt"], name, files.get(name)))
    if apart:
        read = read or bool(here & set(apart))
        whys.append(f"a secret source gives {', '.join(apart)} here otherwise than to the gateway that ran last, or to one of them "
                    "alone")
        ways.append("Do this where the gateway runs, as its user, or start it and do this in /policy")
    if not whys:
        return Known(given=given)
    unsure = f"{'; '.join(whys)}. {'. '.join(dict.fromkeys(ways))}. {hermes_api.BY_HAND}"
    if read:
        raise hermes_api.HermesUnavailable(unsure)
    return Known(given=given, unsure=unsure)


def _digest(salt: str, name: str, value: Optional[str]) -> Optional[str]:
    return None if value is None else hashlib.sha256(json.dumps([salt, name, value]).encode()).hexdigest()


def _of(root: Path, start: GatewayStart) -> dict[str, Any]:
    """The record of the gateway ``start``, ``{}`` without one."""
    kinds = {"pid": int, "started_at": float, "system": (str, type(None)), "salt": str, "first": (dict, type(None)), "last": dict, "held": list}
    try:
        told = json.loads(hermes_api.read_small(hermes_api.plugin_data_dir(root) / FILENAME))
        theirs = all(isinstance(told[key], kind) for key, kind in kinds.items()) and told["pid"] == start.pid \
            and start.started_at is not None and abs(told["started_at"] - start.started_at) < START_TOLERANCE
    except (OSError, ValueError, KeyError, TypeError):
        return {}
    return told if theirs else {}
