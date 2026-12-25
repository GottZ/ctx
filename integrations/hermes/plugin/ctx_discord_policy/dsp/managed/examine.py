"""The one function every question about a member profile goes through (:func:`examine`): the choosers, ``/policy``'s
preview, a dry run, an apply, ``check-profile`` and the check before a member's message ask the same code about the same
document, so none of them can pass what another refuses (#731, #738).

It runs in the checker's process (:mod:`.checker`), never in the gateway: the profile's files are read, parsed, prepared
and written there, under the operator's limits of time and memory. It takes one order and gives one answer, both plain data:

* ``check``: the rules of :mod:`.restricted` for the profile as it is on disk;
* ``prepared``: the profile as the plugin would prepare it (:mod:`.prepare`, from the plugin's record of it), with the
  check of that, what would change, the record after it, and the file it was read from (:func:`file_hash`);
* ``settled``: that preparation written into the profile, read back, and kept as Hermes' good copy. It is written only
  while the file is the one the order names and the preparation comes out as the order's record says: the caller has
  claimed exactly that in the plugin's ledger before it asks;
* ``commands``: the names a member could type as a skill or a bundle of the profile, where the profile passes;
* ``second``: what its second Hermes runs with (:mod:`dsp.second.home`), where the order asks for it and the profile passes.
"""

from __future__ import annotations

import copy
import hashlib
import json
import logging
from pathlib import Path
from typing import Any, Callable, Optional

from .. import hermes_api
from . import prepare, restricted, workspace
from .allowed import Finding
from .reconcile import _MISSING, Change, verify
from .restricted import ProfileCheck

logger = logging.getLogger("ctx_discord_policy")

CHANGED = ("config.yaml, or what the plugin would write into it, changed while the plugin prepared the profile (another "
           "writer at the same moment?): nothing was written there; run the action again")


def examine(order: dict[str, Any], stage: Callable[[str], None] = lambda text: None) -> dict[str, Any]:
    """The answer to ``order`` (:func:`.checker.Question.order`). ``stage`` is told what comes next: what the check was at
    when a limit ended it."""
    with hermes_api.looking_once():
        return _examine(order, stage)


def _examine(order: dict[str, Any], stage: Callable[[str], None]) -> dict[str, Any]:
    name, root = str(order["profile"]), Path(order["root"])
    unlocked = tuple(order.get("unlocked") or ())
    answer: dict[str, Any] = {"profile": name}
    same = False
    if order.get("settle") is not None:
        stage("writing its config.yaml")
        answer["settled"] = _settle(name, root, order.get("record") or {}, order["settle"])
        if not order["settle"]["check"]:
            return answer                # nothing changes: the caller has the check of the file as it is
    elif order.get("prepare"):
        stage("preparing its config.yaml")
        ready = prepared(name, root, order.get("record") or {}, unlocked=unlocked, stage=stage)
        answer["prepared"] = ready
        same = ready["why"] is None and not ready["changes"] and not ready["workspace"]
    stage("checking it")
    answer["check"] = answer["prepared"]["check"] if same else plain_check(_guarded(
        name, lambda: restricted.check(name, root, unlocked=unlocked)))
    if not answer["check"]["problems"]:
        stage("listing its skills")
        answer["commands"] = _commands(name, root)
        if order.get("second"):
            stage("making the second Hermes' configuration")
            from ..second import home

            answer["second"] = home.make(hermes_api.profile_home(name, root))
    return answer


# A MemoryError is let through everywhere here: the process ends with it (:mod:`.worker`), and its caller names the limit.

def _guarded(name: str, ask: Callable[[], ProfileCheck]) -> ProfileCheck:
    """A check that ends in an error counts as failed for that profile: whoever asks about several goes on with the
    others, and an apply can still take members out."""
    try:
        return ask()
    except MemoryError:
        raise
    except Exception as exc:  # noqa: BLE001 -- fail closed for the profile
        return failed_check(name, exc)


def failed_check(name: str, exc: BaseException) -> ProfileCheck:
    return ProfileCheck(name, (f"the check could not be completed ({type(exc).__name__}: {hermes_api.shown(exc)})",))


def prepared(name: str, root: Optional[Path], record: dict[str, Any], *, unlocked: tuple[str, ...] = (),
             stage: Callable[[str], None] = lambda text: None) -> dict[str, Any]:
    """Profile ``name`` as the plugin prepares it, in memory: nothing is written into the profile. ``why``: it cannot be
    prepared. A missing working directory counts as created (``workspace``: a run that writes creates it)."""
    out: dict[str, Any] = {"why": None, "check": None, "changes": [], "record": copy.deepcopy(record), "file": None,
                           "workspace": False}

    def beyond(check: ProfileCheck) -> dict[str, Any]:
        out.update(why="; ".join(check.problems), check=plain_check(check))
        return out

    ruled_out = restricted.ruled_out(name, root)
    if ruled_out is not None:
        return beyond(ruled_out)
    home = hermes_api.profile_home(name, root)
    try:
        blocked = restricted.home_blocked(home)
    except MemoryError:
        raise
    except Exception as exc:  # noqa: BLE001
        blocked = [f"its home cannot be looked at ({type(exc).__name__}: {hermes_api.shown(exc)})"]
    if blocked:
        return beyond(ProfileCheck(name, tuple(blocked)))
    try:
        there = hermes_api.config_path(home).is_file()
        before = file_hash(home)
        ready = prepare.member(name, home, record)
        if file_hash(home) != before:
            raise ValueError("it changed while the plugin read it; run the action again")
    except (hermes_api.ConfigNotWritable, ValueError, OSError) as exc:     # docpath.Conflict is a ValueError
        return beyond(ProfileCheck(name, (f"config.yaml cannot be prepared: {hermes_api.shown(exc)}",)))
    except MemoryError:
        raise
    except Exception as exc:  # noqa: BLE001 -- a failure of Hermes' reader or resolver is named
        return beyond(ProfileCheck(name, (f"config.yaml cannot be prepared ({type(exc).__name__}: "
                                          f"{hermes_api.shown(exc)})",)))
    try:
        state = workspace.inspect(home)[0]
    except MemoryError:
        raise
    except Exception as exc:  # noqa: BLE001
        return beyond(ProfileCheck(name, (f"its working directory cannot be looked at ({type(exc).__name__}: "
                                          f"{hermes_api.shown(exc)})",)))
    changed = bool(ready.changes)
    out.update(changes=[plain_change(c) for c in ready.changes], record=ready.entry, file=before,
               workspace=state == workspace.MISSING)
    stage("checking it as prepared")
    out["check"] = plain_check(_guarded(name, lambda: restricted.check_with_config(
        name, home, hermes_api.to_plain(ready.doc) if changed or there else None, unlocked=unlocked,
        pending=changed, row_replaced=changed, workspace_pending=out["workspace"])))
    return out


def _settle(name: str, root: Path, record: dict[str, Any], wanted: dict[str, Any]) -> dict[str, Any]:
    """The preparation the caller claimed (``wanted``: the ``file`` it was made from and the ``record`` after it; ``write``:
    whether it changes the file; ``check``: whether the profile is to be checked again after it) written
    into the profile: ``why`` it was not, ``tried`` where Hermes' writer was asked, ``replaced`` where it returned, a ``note``
    about Hermes' good copy of the file."""
    out: dict[str, Any] = {"why": None, "tried": False, "replaced": False, "note": None}
    home = hermes_api.profile_home(name, root)
    try:
        ready = prepare.member(name, home, record) if wanted["write"] else None
        if file_hash(home) != wanted["file"] or ready is not None and jsonable(ready.entry) != jsonable(wanted["record"]):
            raise ValueError(CHANGED)
        if ready is not None:
            out["tried"] = True
            hermes_api.write_config_raw(home, ready.doc)
            out["replaced"] = True
            problems = verify(hermes_api.read_config_raw(home), ready.wish)
            if problems:
                raise ValueError(f"config.yaml does not read back as written: {'; '.join(problems)}")
    except MemoryError:
        raise
    except Exception as exc:  # noqa: BLE001 -- fail closed for the profile, not for the whole run
        out["why"] = f"{type(exc).__name__}: {hermes_api.shown(exc)}" if not isinstance(
            exc, (hermes_api.ConfigNotWritable, ValueError, OSError)) else hermes_api.shown(exc)
        return out
    out["note"] = hermes_api.keep_good_copy(home)
    return out


MISSING_FILE = "missing"


def file_hash(home: Path) -> Optional[str]:
    """A hash of ``config.yaml`` of ``home`` as it is now, :data:`MISSING_FILE` without one; None where it cannot be read,
    or is larger than what Hermes may read of a member profile."""
    try:
        data = hermes_api.read_small(hermes_api.config_path(home), limit=hermes_api.HOME_READ_BYTES)
    except FileNotFoundError:
        return MISSING_FILE
    except (OSError, ValueError):
        return None
    return hashlib.sha256(data).hexdigest()


def _commands(name: str, root: Path) -> Optional[list[str]]:
    home = hermes_api.profile_home(name, root)
    skills, bundles = hermes_api.skill_names(home), hermes_api.bundle_names(home)
    return None if skills is None or bundles is None else sorted(skills | bundles)


# ── plain data for the way between the processes ─────────────────────────────────────────────────────

def jsonable(value: Any) -> Any:
    return json.loads(json.dumps(value, default=str))


def plain_check(check: ProfileCheck) -> dict[str, Any]:
    return {"problems": [hermes_api.shown(p) for p in check.problems],
            "findings": [[f.path, f.kind, f.text, list(f.keys)] for f in check.findings]}


def as_check(name: str, plain: Optional[dict[str, Any]]) -> ProfileCheck:
    """The check an answer carries. One that carries none, or not in this form, has not passed."""
    try:
        problems = tuple(str(p) for p in plain["problems"])          # type: ignore[index]
        found = tuple(Finding(str(p), str(k), str(t), tuple(keys)) for p, k, t, keys in plain["findings"])  # type: ignore
    except (TypeError, KeyError, ValueError):
        return ProfileCheck(name, ("the check gave no answer the plugin can read",))
    return ProfileCheck(name, problems, found)


def plain_change(change: Change) -> dict[str, Any]:
    def side(value: Any) -> list:
        return [] if value is _MISSING else [jsonable(value)]

    return {"profile": change.profile, "key": change.key, "kind": change.kind, "before": side(change.before),
            "after": side(change.after)}


def as_change(plain: dict[str, Any]) -> Change:
    def side(value: list) -> Any:
        return value[0] if value else _MISSING

    return Change(plain["profile"], plain["key"], plain["kind"], before=side(plain["before"]), after=side(plain["after"]))
