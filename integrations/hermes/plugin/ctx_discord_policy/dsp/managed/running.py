"""What the gateway that runs lets people in by, told to a process outside it (the CLI, the dashboard).

A gateway takes ``.env`` and config.yaml's top-level values into its environment as it starts and keeps them, so the files
as they are now do not say what it goes by, and nothing outside it can read the environment it has by now. Its own copy of
the plugin can (:func:`dsp.hermes_api.launched`): the timer of :mod:`.withdraw` leaves it in :data:`FILENAME` when the bot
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


def record(root: Path) -> None:
    """In the gateway: write down what it goes by, where that is not what the record says. Never raises: without a record
    nothing is known."""
    path = hermes_api.plugin_data_dir(root) / FILENAME
    try:
        looks = hermes_api.dotenv_looks(root)              # before the environment: one written since is not in it
        has = hermes_api.launched(root)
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
        told = {"pid": pid, "started_at": started, "multiplexed": has.multiplexed, "salt": salt, "dotenv": has.dotenv,
                "gates": has.gates, "named": {name: _digest(salt, name, has.environment.get(name)) for name in sorted(names)},
                "first": first, "last": looks}
        if told != before:
            _write_atomic(path, told)
    except Exception:  # noqa: BLE001 -- what stands there may be old: outside, nothing is known then
        logger.debug("ctx_discord_policy: what this gateway lets people in by could not be recorded", exc_info=True)
        with contextlib.suppress(OSError):
            path.unlink(missing_ok=True)


def known(root: Path, start: GatewayStart, names: Iterable[str]) -> Optional[hermes_api.Launched]:
    """What the gateway that runs goes by: in it, what it has; outside, what it wrote down. None without one, or where it left
    no record (an older version of the plugin runs there, or its bot has not connected). ``names``: the variables config.yaml
    lets people in by. Raises ``HermesUnavailable`` where something of it cannot be told."""
    inside = hermes_api.in_gateway(start.pid)
    if start.pid is None and not inside:
        return None
    told = _of(root, start if start.pid is not None else GatewayStart(os.getpid(), hermes_api.process_started_at(os.getpid())))
    looks = hermes_api.dotenv_looks(root)
    settled = bool(told) and told["first"] == looks
    if inside:
        return dataclasses.replace(hermes_api.launched(root), settled=settled)
    if not told:
        return None
    if not told["multiplexed"] and told["last"] != looks:      # it takes .env into its environment at any turn
        raise hermes_api.HermesUnavailable(".env was changed a moment ago, and the running gateway has not said yet what it goes "
                                           "by since: do it again in a minute, or in /policy")
    started, files = hermes_api.started_with(int(start.pid or 0)), hermes_api.profile_files(root)
    top = {str(k): str(v) for k, v in hermes_api.read_config_raw(root).items() if isinstance(v, (str, int, float, bool))}
    environment = dict(started)
    for name in names:
        environment.pop(name, None)
        if hermes_api.is_gate(name) or told["multiplexed"] and name in files:       # known, or read from the file each time
            continue
        digest = told["named"].get(name, "")
        value = next((place[name] for place in (files, started, top)
                      if name in place and _digest(told["salt"], name, place[name]) == digest), None)
        if value is not None:
            environment[name] = value
        elif digest is not None:
            raise hermes_api.HermesUnavailable(f"the running gateway has not said what {name} is to it, or it changed since: do "
                                               "this in /policy, or restart the gateway first")
    return hermes_api.Launched(told["multiplexed"], environment, told["dotenv"], told["gates"], settled)


def _digest(salt: str, name: str, value: Optional[str]) -> Optional[str]:
    return None if value is None else hashlib.sha256(json.dumps([salt, name, value]).encode()).hexdigest()


def _of(root: Path, start: GatewayStart) -> dict[str, Any]:
    """The record of the gateway ``start``, ``{}`` without one."""
    kinds = {"pid": int, "started_at": float, "multiplexed": bool, "salt": str, "dotenv": dict, "gates": dict, "named": dict,
             "first": (dict, type(None)), "last": dict}
    try:
        told = json.loads((hermes_api.plugin_data_dir(root) / FILENAME).read_text(encoding="utf-8"))
        theirs = all(isinstance(told[key], kind) for key, kind in kinds.items()) and told["pid"] == start.pid \
            and start.started_at is not None and abs(told["started_at"] - start.started_at) < START_TOLERANCE
    except (OSError, ValueError, KeyError, TypeError):
        return {}
    return told if theirs else {}
