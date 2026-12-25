"""What the gateway that runs lets people in by, told to a process outside it (the CLI, the dashboard).

A gateway takes ``.env`` and config.yaml's top-level values into its environment as it starts and keeps them, so the files
as they are now do not say what it goes by, and nothing outside it can read the environment it has by now. Its own copy of
the plugin can (:func:`dsp.hermes_api.held`): the timer of :mod:`.withdraw` leaves it in :data:`FILENAME` when the bot
connects, and again when it changed (:func:`record`). The gates are written out: ids, names and yes or no, as in config.yaml.
Of a variable config.yaml names there as ``${NAME}`` only a salted digest is: enough to tell whether it is what the files and
the start of the gateway say (:func:`known`), and where it is not, there is no answer.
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
from typing import Any, Iterable, Optional

from .. import hermes_api
from ..store.file import _write_atomic
from .ledger import START_TOLERANCE
from .liveness import GatewayStart

logger = logging.getLogger("ctx_discord_policy")

FILENAME = "running-gateway.json"


_BOUND: dict[str, Any] = {}         # home -> the environment Hermes bound for the bot's connection, None without one


def connected(root: Path) -> None:
    """Called where the bot's connection runs (its handlers, and each event): what Hermes bound there is what its adapter reads,
    as long as the connection lasts (:class:`dsp.hermes_api.Held`)."""
    _BOUND[str(root)] = hermes_api.bound_scope()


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
        first = before["first"] if before else looks if started is not None and all(
            look is None or look[1] / 1e9 + hermes_api.MARGIN < started for look in looks.values()) else None
        config = hermes_api.config_path(root)
        files = [content or b"" for name, content in hermes_api.files_beside_config(root) if not name.endswith(".env")]
        names = hermes_api.named_by_gates([*files, hermes_api.read_small(config, limit=sys.maxsize) if config.is_file() else b""])
        told = {"pid": pid, "started_at": started, "salt": salt, "first": first, "last": looks, "held": [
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
    (``settled``): then its adapter goes by all of this already."""
    held: tuple[hermes_api.Held, ...] = ()
    settled: bool = False


def known(root: Path, start: GatewayStart, names: Iterable[str]) -> Optional[Known]:
    """What the gateway that runs goes by: in it, what it has; outside, what it wrote down. Nothing held without one; None where
    it left no record (an older version of the plugin runs there, or its bot has not connected). ``names``: the variables
    config.yaml lets people in by. Raises ``HermesUnavailable`` where something of it cannot be told."""
    inside = hermes_api.in_gateway(start.pid)
    if start.pid is None and not inside:
        return Known()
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


def _digest(salt: str, name: str, value: Optional[str]) -> Optional[str]:
    return None if value is None else hashlib.sha256(json.dumps([salt, name, value]).encode()).hexdigest()


def _of(root: Path, start: GatewayStart) -> dict[str, Any]:
    """The record of the gateway ``start``, ``{}`` without one."""
    kinds = {"pid": int, "started_at": float, "salt": str, "first": (dict, type(None)), "last": dict, "held": list}
    try:
        told = json.loads((hermes_api.plugin_data_dir(root) / FILENAME).read_text(encoding="utf-8"))
        theirs = all(isinstance(told[key], kind) for key, kind in kinds.items()) and told["pid"] == start.pid \
            and start.started_at is not None and abs(told["started_at"] - start.started_at) < START_TOLERANCE
    except (OSError, ValueError, KeyError, TypeError):
        return {}
    return told if theirs else {}
