"""What the settings page shows of the policy it does not edit: each server's state, member role and profiles,
the member-profile check, and what an operator's ``apply`` would do now (a dry run, nothing written).

All of it is read through the same functions the operator's tools use (``dsp.manage.reconcile(...,
dry_run=True)``, ``dsp.manage.check_member_profile``), so the page never shows its own idea of the protection.
"""

from __future__ import annotations

import logging
from pathlib import Path
from typing import Any, Optional

from ..store.file import Snapshot
from ..store.schema import GENERAL_PROFILE_KEY, is_snowflake
from .responses import redact_paths

logger = logging.getLogger("ctx_discord_policy")

HOW = ("Activate, finish, pause or deactivate this server, and choose its member role and profiles, in Discord "
       "with /policy or on the host with hermes ctx-discord-policy. The profiles can be chosen on this page too: it "
       "records the choice in the policy store, and Hermes' configuration follows when an operator applies it. This "
       "page never changes Hermes' configuration.")
ACT = {"discord": "/policy", "cli": "hermes ctx-discord-policy"}


class Probe:
    """The operator tools' read-only views (tests substitute a stand-in with the same two methods)."""

    def reconcile(self, bot: str, root: Path) -> Any:
        from .. import manage

        return manage.reconcile(bot, root=root, dry_run=True)

    def check_profile(self, name: str, root: Path) -> Any:
        from .. import manage

        return manage.check_member_profile(name, root)


def configuration(probe: Any, bot: str, root: Path) -> tuple[dict[str, Any], Any]:
    """``(answer, report)``: the dry run of an operator's ``apply`` for ``bot``; ``report`` None when it failed."""
    try:
        report = probe.reconcile(bot, root)
    except Exception as exc:
        problems = getattr(exc, "problems", None)
        text = "; ".join(str(p) for p in problems) if problems else f"{type(exc).__name__}: {exc}"
        if not problems:
            logger.warning("ctx_discord_policy: the configuration dry run failed", exc_info=True)
        return {"available": False, "error": redact_paths(text), "changes": [], "problems": [], "notes": [],
                "restart_needed": False, "pending": {}, "admitted": []}, None
    return {"available": True, "error": None, "changes": list(report.lines()),
            "problems": redact_paths(list(report.problems)), "notes": redact_paths(list(report.notes)),
            "restart_needed": bool(report.restart_needed), "pending": redact_paths(dict(report.pending)),
            "admitted": list(report.admitted)}, report


def check_of(probe: Any, root: Path, name: Optional[str], report: Any, cache: dict) -> Optional[dict[str, Any]]:
    if not name:
        return None
    if name not in cache:
        result = (getattr(report, "checks", None) or {}).get(name) if report is not None else None
        if result is None:
            try:
                result = probe.check_profile(name, root)
            except Exception as exc:
                cache[name] = {"profile": name, "ok": False, "problems": [f"the check failed: {type(exc).__name__}"]}
                return cache[name]
        cache[name] = {"profile": name, "ok": bool(result.ok), "problems": redact_paths(list(result.problems))}
    return cache[name]


def guild_policy(snap: Snapshot, bot: str, guild_id: str, *, probe: Any, root: Path, report: Any, report_ok: bool,
                 role_name: Optional[str], cache: dict) -> dict[str, Any]:
    """The read-only part of one server: state, member role, profiles, check, admission."""
    stored = snap.guild(bot, guild_id) or {}
    bot_doc = (snap.data.get("bots") or {}).get(str(bot)) or {}
    general = bot_doc.get(GENERAL_PROFILE_KEY)
    profiles = stored.get("profiles") or {}
    role = (stored.get("admission") or {}).get("member_role")
    configured = bool(stored)
    members = profiles.get("members") or (general if configured else None)
    state = snap.guild_state(bot, guild_id)
    if report_ok and configured:
        # What Hermes' configuration holds now (the ledger), not what the policy wants: a pause whose write
        # failed still shows its members let in, and "the apply would change" names the difference.
        held = guild_id in (getattr(report, "let_in", None) or []) or (
            guild_id in (getattr(report, "allowlisted", None) or {}) and guild_id not in (report.admitted or []))
        pending = redact_paths((report.pending or {}).get(guild_id))
        if not held and guild_id in (report.admitted or []):
            pending = "Hermes' configuration does not hold it yet; an operator's apply writes it"
        admission = {"admitted": held, "pending": None if held else pending}
    elif report_ok and (guild_id in (getattr(report, "let_in", None) or [])
                        or guild_id in (getattr(report, "allowlisted", None) or {})):
        admission = {"admitted": True, "pending": None}      # settings deleted, admission still in Hermes
    else:
        admission = {"admitted": False if not configured else None, "pending": None}
    return {"state": state, "member_role": role, "member_role_name": role_name if role else None,
            "profiles": {"members": profiles.get("members"), "operators": profiles.get("operators"), "general": general,
                         "members_effective": members,
                         "operators_effective": (profiles.get("operators") or "default") if configured else None},
            "member_check": check_of(probe, root, members, report, cache) if configured else None,
            "admission": admission, "how": HOW}


def known_bots(snap: Snapshot, root: Path, directory_bots: list[str]) -> list[str]:
    """The default profile's bot: in the store, recorded when it connected, or with a directory."""
    from .. import manage

    bots = set((snap.data.get("bots") or {}).keys())
    try:
        seen = manage.known_bot(root)
    except Exception:
        seen = None
    if seen:
        bots.add(str(seen))
    bots.update(directory_bots)
    return sorted(b for b in bots if is_snowflake(b))
