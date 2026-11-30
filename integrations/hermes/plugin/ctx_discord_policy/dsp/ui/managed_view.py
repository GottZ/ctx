"""What ``/policy`` shows of Hermes' configuration, and the check before an operator changes it.

Read-only. Every write of Hermes' configuration goes through :mod:`dsp.manage` (the panels call it). This
module asks the configuration manager what a run would do (a dry run): on the policy file as it is (status
pages), or on the policy file with the change an operator is about to make (:func:`preview`). A change Hermes'
configuration would refuse is refused by the preview, before the policy file is touched, so a refusal never
leaves the policy file and Hermes' configuration saying different things.
"""

from __future__ import annotations

import copy
import logging
from pathlib import Path
from typing import Any, Callable, Optional

from .. import hermes_api, manage
from ..managed.apply import Refused, Report, apply
from ..managed.restricted import ProfileCheck
from ..managed.restricted import check as check_profile
from ..store.file import OK, Snapshot, StoreError
from ..store.schema import GENERAL_PROFILE_KEY, SchemaError, guild_defaults, validate_document

logger = logging.getLogger("ctx_discord_policy")

# Failures of a dry run or an operator action that are answered with their text (anything else is logged and
# answered as an unexpected error).
EXPECTED = (Refused, hermes_api.ConfigNotWritable, hermes_api.HermesUnavailable, StoreError, SchemaError, OSError,
            ValueError)
TEXT_MAX = 900
# What the configuration manager writes into a member profile (``managed.desired.member_wish``), in words.
MEMBER_PROFILE_ENTRIES = ("platform_toolsets.discord: [ctx_discord_policy, no_mcp]", "gateway.strict: true",
                          "gateway.trust_recent_files: false")


def problem_text(exc: BaseException) -> str:
    """One line for a refusal or failure (no traceback; long texts shortened)."""
    if isinstance(exc, Refused):
        text = "; ".join(exc.problems)
    elif isinstance(exc, hermes_api.HermesUnavailable):
        text = f"this version of the plugin can't reach a part of Hermes it needs ({exc})"
    elif isinstance(exc, hermes_api.ConfigNotWritable):
        text = f"Hermes' configuration can't be read or written: {exc}"
    elif isinstance(exc, StoreError):
        text = f"the policy file can't be written: {exc}"
    else:
        text = str(exc) or type(exc).__name__
    text = " ".join(text.split())
    return text if len(text) <= TEXT_MAX else text[:TEXT_MAX - 1] + "…"


def dry_run(binding: Any) -> Report:
    """What :func:`dsp.manage.reconcile` would write now, written nowhere."""
    return manage.reconcile(binding.bot_id, root=binding.root, dry_run=True)


def preview(binding: Any, change: Callable[[dict], None]) -> Report:
    """The dry run of the policy file with ``change`` applied to a copy of it.

    Raises :class:`Refused` (and the other :data:`EXPECTED` errors) exactly where the real run would refuse
    before writing anything — including a package-managed Hermes, which a dry run of the configuration manager
    does not look at."""
    system = hermes_api.managed_system()
    if system:
        raise Refused([f"this Hermes is managed by {system}: the plugin writes no configuration here. Apply the "
                       "entries `hermes ctx-discord-policy plan` shows through the package manager's configuration."])
    snapshot = binding.store.read()
    if not snapshot.writable:
        raise Refused([f"the policy file is {snapshot.state} ({snapshot.error}); nothing is written until it is "
                       "repaired"])
    data = copy.deepcopy(snapshot.data)
    change(data)
    data, _ = validate_document(data)
    plan = manage.plan_for(Snapshot(OK, data), binding.bot_id, root=binding.root)
    report = apply(plan.desired, root=binding.root, dry_run=True)
    for guild_id, why in plan.skipped.items():
        report.pending.setdefault(guild_id, why)
    return report


# ── changes to a copy of the policy file (mirroring what dsp.manage records) ─────────────────────────────


def _guild(data: dict, bot_id: str, guild_id: str) -> dict:
    bot = data["bots"].setdefault(str(bot_id), {"guilds": {}})
    return bot["guilds"].setdefault(str(guild_id), guild_defaults())


def activation(bot_id: str, guild_id: str, *, role: Optional[str], members: Optional[str]) -> Callable[[dict], None]:
    """:func:`dsp.manage.activate`: the server pending (a paused one active), its member role and profile, and
    the bot's general member profile when it has none yet."""

    def change(data: dict) -> None:
        guild = _guild(data, bot_id, guild_id)
        if guild["state"] == "paused":
            guild["state"] = "active"
        elif guild["state"] != "active":
            guild["state"] = "pending"
        if role is not None:
            guild["admission"]["member_role"] = str(role)
        if members is not None:
            guild["profiles"]["members"] = members
        bot = data["bots"][str(bot_id)]
        if not bot.get(GENERAL_PROFILE_KEY) and members:
            bot[GENERAL_PROFILE_KEY] = members

    return change


def guild_fields(bot_id: str, guild_id: str, fields: dict[str, Any]) -> Callable[[dict], None]:
    """Settings of a configured server by dotted schema path (channels, member role, profiles)."""

    def change(data: dict) -> None:
        guild = (data["bots"].get(str(bot_id)) or {}).get("guilds", {}).get(str(guild_id))
        if guild is None:
            raise SchemaError(f"guild {guild_id} is not configured for bot {bot_id}")
        for path, value in fields.items():
            node = guild
            *parents, leaf = path.split(".")
            for part in parents:
                node = node[part]
            node[leaf] = copy.deepcopy(value)

    return change


def general_profile(bot_id: str, profile: Optional[str]) -> Callable[[dict], None]:
    def change(data: dict) -> None:
        bot = data["bots"].setdefault(str(bot_id), {"guilds": {}})
        if profile is None:
            bot.pop(GENERAL_PROFILE_KEY, None)
        else:
            bot[GENERAL_PROFILE_KEY] = profile

    return change


def nothing(data: dict) -> None:
    """No change: the preview of the policy file as it is (with the package-manager check of a real run)."""


# ── profiles ─────────────────────────────────────────────────────────────────────────────────────────────


def profiles(root: Path) -> list[str]:
    """The Hermes profiles other than ``default``, in Hermes' order."""
    return [name for name in hermes_api.list_profiles(root) if name != "default"]


def member_choices(root: Path) -> list[tuple[str, ProfileCheck]]:
    """Every profile other than ``default`` with its member-profile check as the profile is now (before the
    configuration manager prepares it)."""
    return [(name, check_profile(name, root)) for name in profiles(root)]


def check_line(result: Optional[ProfileCheck], limit: int = 100) -> str:
    if result is None:
        return "not checked"
    if result.ok:
        return "passes the member-profile check"
    text = f"{len(result.problems)} finding{'s' if len(result.problems) != 1 else ''}: {result.problems[0]}"
    return text if len(text) <= limit else text[:limit - 1] + "…"


# ── one server in a report ───────────────────────────────────────────────────────────────────────────────


def members_line(report: Optional[Report], guild_id: str, state: str) -> str:
    """Whether the server's members are let in, in the words of the configuration manager's report."""
    if state == "unbound":
        return "not let in by this policy (not active)"
    if state == "paused":
        return "not let in: the policy is paused here"
    if report is None:
        return "unknown: Hermes' configuration could not be checked"
    if guild_id in report.admitted:
        return "let in"
    reason = report.pending.get(guild_id)
    return f"not let in yet: {reason}" if reason else "not let in yet"
