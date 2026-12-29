"""What the plugin itself put into Hermes' configuration (``plugin-data/ctx_discord_policy/managed.json``).

The ledger is the plugin's claim of ownership. Per profile file it records, for list keys, the entries the
plugin **added** (an entry that was there before is not the plugin's and is never removed by it); for single
values, the value before the plugin's first write (or that there was none) and the value it wrote; the parent
mappings it created; for a member profile, the folders of its working directory the plugin created
(``workspace``: ``path`` and ``created``). Routes carry their own mark (the ``ctx_discord_policy:`` name
prefix); the ledger keeps when each route was last written, which decides when it is in force (``liveness``),
and, for a members' route a run wrote anew (to another profile, or to the same one with other fields) or took out,
the profile it led to and when (``retired``; without a time in the intent, until the write is done): the running
gateway keeps routing members there until it restarts (``manage.routed_member_profiles``).

The ledger is written before the configuration it describes (an intent record, :func:`intent`) and again
after it: a write that fails or a crash between the two leaves the ledger claiming an entry the file lacks,
which the next reconcile corrects; never a file entry the plugin would not recognise as its own. So the intent
record claims what the ledger claimed before the run **and** what it claims after it (an entry the run takes
out stays the plugin's until the file without it is written), and it records a server's members as let in
only where the ledger did so before the run as well.

``admitted`` is that cautious record (the configuration manager lets members in without a new check of their
route only where it says so); ``let_in`` is the other bound, the servers whose admission Hermes' configuration
may hold now (what ``/policy`` and the settings page show): after a write that fails, both the servers let in
before and those the write was letting in.
"""

from __future__ import annotations

import contextlib
import copy
import json
import os
import sys
import time
from pathlib import Path
from typing import Any, Optional

from .. import hermes_api
from ..store.file import _write_atomic

SCHEMA = 1
FILENAME = "managed.json"
LOCKNAME = "managed.lock"
# Top-level keys of the ledger beside ``files`` and ``routes``; :func:`load` checks only ``schema``, so a plugin
# version that does not know a key keeps it (``intent`` and ``prune`` leave it as it is).
# ``withdrawn``: ``{guild id: {"at": float, "reason": str, "profile": str, "roles": [str], "channels": [str]}}``,
# the servers whose admission the plugin took out by itself because their member profile lost the second line
# (``dsp.managed.withdraw``); the next apply lets them in again once the profile passes its check.
WITHDRAWN = "withdrawn"
# ``armed_after``: ``{"version": str, "at": float}``, the plugin version whose apply (not a dry run) last ran to
# its end, whether or not it changed a file, and when: ``dsp.managed.withdraw`` acts only once an apply of the
# running version has completed (an update of the plugin does not withdraw servers whose member profiles do not
# carry the new version yet).
ARMED_AFTER = "armed_after"
# ``running_check``: ``{"version": str, "pid": int, "started_at": float | None, "at": float}``, the plugin version
# whose timer of ``dsp.managed.withdraw`` runs in the gateway process ``pid`` (``started_at``: that process's start
# time, as ``liveness.gateway_start`` reads it), written by that timer only. Hermes reloads an updated plugin's hooks
# at once; the bot's platform handler, which starts the timer, is wired anew from the new version only where the
# update reaches the running gateway on Hermes 1.0.4 or newer, else once per connection: until the gateway restarts,
# the timer that acts can be the version the gateway started with. ``status`` compares this with the running gateway
# (:func:`running_check`). Beside them ``failed`` or ``left``, where something kept the timer's last check from taking
# members out (:func:`check_trouble`).
RUNNING_CHECK = "running_check"
# An empty file beside the ledger whose time is that of the timer's last check with nothing left to record: what the
# ledger says of it holds. It takes no room, so it can be touched on a full disk, where the ledger cannot be written;
# a check that could not record what it met takes it away, or sets it back where the folder keeps it; where it can do
# neither, its time runs out (:func:`record_holds`).
CHECKED = "withdraw-checked"
# ``admission``: ``{guild: {"roles": [...], "channels": [...]}}``, the member roles and conversation channels an
# apply wrote into Hermes' Discord allowlist for each server it let in (``apply``: the record of the run, widened by
# the one before in the intent of a write). The policy store names what is wanted, this what was applied: they differ
# after a change whose apply failed, and taking a server out (``dsp.managed.withdraw``) must take out what Hermes
# admits.
ADMISSION = "admission"
START_TOLERANCE = 1.0     # seconds two readings of one process's start time may differ by


def empty() -> dict[str, Any]:
    return {"schema": SCHEMA, "files": {}, "routes": {}}


def load(directory: Path) -> dict[str, Any]:
    path = Path(directory) / FILENAME
    try:
        data = json.loads(hermes_api.read_small(path, limit=sys.maxsize))
    except (FileNotFoundError, NotADirectoryError):
        return empty()
    except (OSError, ValueError) as exc:             # also what Python 3.14 calls no file: one this user may not look at
        raise LedgerError(f"{path} cannot be read ({exc}); nothing is changed until it is restored (from a backup, "
                          "or by repairing its JSON). Do not delete it: without it the plugin no longer owns what it "
                          "wrote, and cannot take its member roles out of Hermes' allowlist",
                          reason=f"cannot be read ({exc})") from exc
    if not isinstance(data, dict) or data.get("schema") != SCHEMA:
        raise LedgerError(f"{path} has an unknown format; nothing is changed until it is restored (from a backup)",
                          reason="has an unknown format")
    data.setdefault("files", {})
    data.setdefault("routes", {})
    return data


def save(directory: Path, data: dict[str, Any]) -> None:
    path = Path(directory) / FILENAME
    try:
        _write_atomic(path, data)
    except OSError as exc:
        raise LedgerNotSaved(f"{path} cannot be saved ({exc})", reason=f"cannot be saved ({exc.strerror or exc})") from exc


class LedgerError(RuntimeError):
    """The ledger cannot be used; ``reason`` says why without the file's path (for Discord)."""

    def __init__(self, message: str, *, reason: str = "") -> None:
        super().__init__(message)
        self.reason = reason or message

    def add(self, note: str) -> None:
        """``note`` after both texts."""
        self.args = (str(self) + note,)
        self.reason += note


class LedgerNotSaved(LedgerError):
    """The ledger could not be written (a full disk). The one on disk still holds: it claims at least what the files have
    of the plugin (an apply saves its intent before it writes, a release only gives back), so the next run goes on from
    there and nothing has to be restored."""


def file_entry(ledger: dict[str, Any], profile: str) -> dict[str, Any]:
    files = ledger.setdefault("files", {})
    entry = files.setdefault(profile, {})
    entry.setdefault("lists", {})
    entry.setdefault("scalars", {})
    return entry


def prune(ledger: dict[str, Any]) -> None:
    for profile in list(ledger.get("files", {})):
        entry = ledger["files"][profile]
        if not entry.get("lists") and not entry.get("scalars") and not entry.get("routes") \
                and not entry.get("workspace"):
            del ledger["files"][profile]


def clone(ledger: dict[str, Any]) -> dict[str, Any]:
    return copy.deepcopy(ledger)


def let_in(ledger: dict[str, Any]) -> set[str]:
    """The servers whose admission Hermes' configuration may hold (a ledger from before ``let_in`` existed:
    ``admitted``)."""
    return set(ledger.get("let_in", ledger.get("admitted")) or ())


def withdrawn(ledger: dict[str, Any]) -> dict[str, dict[str, Any]]:
    """The servers the plugin withdrew by itself (:data:`WITHDRAWN`); ``{}`` when there are none."""
    value = ledger.get(WITHDRAWN)
    return {str(k): dict(v) for k, v in value.items() if isinstance(v, dict)} if isinstance(value, dict) else {}


def armed(ledger: dict[str, Any], version: str) -> bool:
    """Whether an apply of plugin ``version`` has completed a write (:data:`ARMED_AFTER`)."""
    value = ledger.get(ARMED_AFTER)
    return isinstance(value, dict) and str(value.get("version") or "") == str(version) \
        and isinstance(value.get("at"), (int, float)) and not isinstance(value.get("at"), bool)


def admission(ledger: dict[str, Any]) -> dict[str, dict[str, list[str]]]:
    """The admission entries applied per server (:data:`ADMISSION`), ``{}`` where there is no record."""
    value = ledger.get(ADMISSION)
    if not isinstance(value, dict):
        return {}
    out: dict[str, dict[str, list[str]]] = {}
    for guild_id, record in value.items():
        if isinstance(record, dict):
            out[str(guild_id)] = {key: [str(v) for v in record.get(key) or () if v] for key in ("roles", "channels")}
    return out


def running_check(ledger: dict[str, Any], version: str, pid: Optional[int], started_at: Optional[float]) -> bool:
    """Whether the timer of plugin ``version`` runs in the gateway process ``pid`` started at ``started_at``
    (:data:`RUNNING_CHECK`). A start time that cannot be read on either side matches only another that cannot."""
    value = ledger.get(RUNNING_CHECK)
    if not isinstance(value, dict) or pid is None or str(value.get("version") or "") != str(version):
        return False
    stamped_pid, stamped_start = value.get("pid"), value.get("started_at")
    if not isinstance(stamped_pid, int) or isinstance(stamped_pid, bool) or stamped_pid != int(pid):
        return False
    if stamped_start is None or started_at is None:
        return stamped_start is None and started_at is None
    return isinstance(stamped_start, (int, float)) and not isinstance(stamped_start, bool) \
        and abs(float(stamped_start) - float(started_at)) < START_TOLERANCE


def checked(directory: Path, recorded: bool) -> None:
    """The timer's check is through, and the ledger says what it met (``recorded``) or could not be made to
    (:data:`CHECKED`)."""
    path = Path(directory) / CHECKED
    with contextlib.suppress(OSError):
        if recorded:
            path.touch()
            return
        try:
            path.unlink()
        except FileNotFoundError:
            return
        except OSError:
            os.utime(path, (0, 0))


def record_holds(directory: Path, within: float) -> bool:
    """Whether the ledger says what the timer's last check met: there was one in the last ``within`` seconds that recorded
    it."""
    try:
        return time.time() - (Path(directory) / CHECKED).stat().st_mtime < within
    except OSError:
        return False


def check_trouble(ledger: dict[str, Any]) -> dict[str, Any]:
    """What kept the last check of the timer :data:`RUNNING_CHECK` names from taking members out: ``failed``, why it did not
    get through, or ``left``, ``{guild id: why}`` of the servers it could not take out. ``{}``: nothing."""
    value = ledger.get(RUNNING_CHECK)
    value = value if isinstance(value, dict) else {}
    failed, left = value.get("failed"), value.get("left")
    return {**({"failed": str(failed)} if failed else {}),
            **({"left": {str(g): str(why) for g, why in left.items()}} if left and isinstance(left, dict) else {})}


def intent(before: dict[str, Any], after: dict[str, Any]) -> dict[str, Any]:
    """The ledger to save before a write: ``after`` (the ledger once the write is done), widened by every claim of
    ``before`` and narrowed to the servers both let in.

    Without the widening, a write that takes the member role out and fails would leave the role in the file and
    out of the ledger: a foreign entry the plugin never removes again, which keeps members let in after their
    server is paused or its routes are gone. Without the narrowing, a write that lets members in and fails would
    count them as let in before their admission was ever written."""
    out = copy.deepcopy(after)
    widened = admission(out)
    for guild_id, record in admission(before).items():
        have = widened.setdefault(guild_id, {"roles": [], "channels": []})
        for key in ("roles", "channels"):
            have[key] = sorted(set(have[key]) | set(record[key]))
    if widened:
        out[ADMISSION] = widened
    for profile, old in (before.get("files") or {}).items():
        new = file_entry(out, profile)
        for key, record in (old.get("lists") or {}).items():
            have = new["lists"].get(key)
            if have is None:
                new["lists"][key] = copy.deepcopy(record)
                continue
            have["added"] = sorted(set(have.get("added") or ()) | set(record.get("added") or ()))
            have["key_created"] = bool(have.get("key_created") or record.get("key_created"))
            created = [list(p) for p in have.get("created") or ()]
            created += [list(p) for p in record.get("created") or () if list(p) not in created]
            have["created"] = created
        for key, record in (old.get("scalars") or {}).items():
            new["scalars"].setdefault(key, copy.deepcopy(record))
        if old.get("workspace"):
            have = new.setdefault("workspace", copy.deepcopy(old["workspace"]))
            have["created"] = sorted(set(have.get("created") or ()) | set(old["workspace"].get("created") or ()))
    for name, record in (before.get("routes") or {}).items():
        # A route the run takes out may stay in the file; one it writes anew keeps its unwritten mark.
        out.setdefault("routes", {}).setdefault(name, copy.deepcopy(record))
    out["admitted"] = sorted(set(out.get("admitted") or ()) & set(before.get("admitted") or ()))
    out["let_in"] = sorted(let_in(before) | set(after.get("admitted") or ()))
    prune(out)
    return out
