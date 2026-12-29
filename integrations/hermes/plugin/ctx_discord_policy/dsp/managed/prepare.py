"""A member profile as an apply prepares it, in memory: one preparation for every question about it.

Whether a profile can be chosen for members (:func:`.examine.prepared`: the choosers, ``/policy``, the
settings page), what a dry run shows and what an apply writes are the same document: its ``config.yaml`` as it is on
disk, the plugin's record of what it wrote there before (the ledger), and what the plugin wants there now. The choice
prepared the file against an empty record before, the apply against the saved one, and for a file close to a bound of
the check's look the two could decide differently: the choice took the profile, the apply refused it, and the stored
choice stayed (#738).
"""

from __future__ import annotations

import copy
from dataclasses import dataclass
from pathlib import Path
from typing import Any

from .. import hermes_api
from ..plain import same
from .desired import (PLUGINS_OFF_KEY, SKILLS_DISABLED_KEY, SKILLS_OFF_KEY, TOOLSETS_OFF_KEY, FileWish,
                      member_wish)
from .reconcile import Change, reconcile
from .restricted import defaults_to_turn_off, prepared_blocked, toolsets_off_form_problem, toolsets_to_disable


@dataclass(frozen=True)
class Prepared:
    doc: Any                    # ``config.yaml`` with the plugin's changes in it
    entry: dict                 # the ledger's record of the profile after them
    wish: FileWish
    changes: list[Change]


def member(profile: str, home: Path, record: dict) -> Prepared:
    """Member profile ``profile`` (``home``) prepared from its file as it is now and the plugin's ``record`` of it
    (``ledger.file_entry``, not changed here). Nothing is written. Raises ``ConfigNotWritable`` where Hermes cannot read
    the file and ``ValueError`` where the plugin cannot write what it wants (``docpath.Conflict``, a text in the place of
    ``agent.disabled_toolsets``) or where the file, once written, would be beyond a bound of the look the check takes of
    the home (``restricted.prepared_blocked``: what the plugin adds must not push it over one, or the profile fails every
    check from then on)."""
    doc = hermes_api.read_config_raw(home)
    entry = copy.deepcopy(record)
    wish = _wish(profile, home, doc, entry)
    changes = reconcile(doc, entry, wish)
    beyond = prepared_blocked(home, doc) if changes else []
    if beyond:
        raise ValueError("; ".join(beyond))
    return Prepared(doc, entry, wish, changes)


def _wish(profile: str, home: Path, doc: Any, entry: dict) -> FileWish:
    """The member profile's wish (``member_wish``) for its file as read (``doc``): its skills, and the toolsets
    Hermes could give a member's Discord turn but the plugin's (``restricted.toolsets_to_disable``). What the plugin wrote
    before stays (``entry``, the profile's ledger record), also where the running Hermes does not know the toolset or the
    setting: after a way back to an older Hermes the profile is still right for the newer one, and turning more off is never
    wrong in a member profile. Where Hermes cannot name the toolsets or the skills, the check reports it. Raises
    ``ValueError`` for an ``agent.disabled_toolsets`` the plugin cannot add to."""
    plain = hermes_api.to_plain(doc)
    problem = toolsets_off_form_problem(plain)
    if problem:
        raise ValueError(problem)

    def before(key: str) -> frozenset[str]:
        return frozenset(((entry.get("lists") or {}).get(key) or {}).get("added") or ())

    off = before(TOOLSETS_OFF_KEY) | (toolsets_to_disable(home, plain) or frozenset())
    skills = hermes_api.skill_names(home)
    if skills is None:
        skills = before(SKILLS_DISABLED_KEY) | before(SKILLS_OFF_KEY)
    # a value that stood there when the plugin first came by is the operator's: no apply wrote it
    written = [key for key, record in (entry.get("scalars") or {}).items()
               if not same(record.get("previous"), {"present": True, "value": record.get("written")})]
    return member_wish(profile, home, skills, off, plugins_off(home, entry), hermes_api.default_config(), written)


def plugins_off(home: Path, entry: dict) -> frozenset[str]:
    """The plugins the member profile's ``plugins.disabled`` gets (``member_wish``): those Hermes' default installer
    put there that are no quiet platform plugin (``restricted.defaults_to_turn_off``), and those the plugin named there
    before whose folder is still in the profile's plugins folder (a later Hermes catalog that no longer makes one a
    default does not turn it on again here; turning a plugin off is never wrong in a member profile)."""
    before = ((entry.get("lists") or {}).get(PLUGINS_OFF_KEY) or {}).get("added") or ()
    kept = set()
    for name in before:
        try:
            if isinstance(name, str) and (Path(home) / "plugins" / name).exists():
                kept.add(name)
        except (OSError, ValueError):
            kept.add(name)           # cannot be looked at: stays turned off
    return defaults_to_turn_off(home) | frozenset(kept)
