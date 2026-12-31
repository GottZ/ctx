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
from ..managed.apply import Refused, Report
from ..managed.ledger import LedgerError, LedgerNotSaved
from ..managed.restricted import ProfileCheck
from ..store.file import StoreError
from ..store.schema import GENERAL_PROFILE_KEY, SchemaError

logger = logging.getLogger("ctx_discord_policy")

# Failures of a dry run or an operator action that are answered with their text (anything else is logged and
# answered as an unexpected error).
EXPECTED = (Refused, hermes_api.ConfigNotWritable, hermes_api.HermesUnavailable, StoreError, SchemaError, LedgerError,
            OSError, ValueError)
TEXT_MAX = 900
# What the configuration manager writes into a member profile (``managed.desired.member_wish``), in words.
MEMBER_PROFILE_ENTRIES = ("platform_toolsets.discord: [ctx_discord_policy, no_mcp]", "gateway.strict: true",
                          "gateway.trust_recent_files: false",
                          "terminal.cwd: the profile's own empty folder ctx_discord_policy/workspace",
                          "memory.memory_enabled: false", "memory.user_profile_enabled: false",
                          "display.credits_notices: false", "plugins.auto_apply: false",
                          "session_search.allow_cross_profile: false (where Hermes has the setting)",
                          "auth.inherit_default_logins: false (where Hermes has the setting)",
                          "skills.disabled: every skill of the profile",
                          "skills.platform_disabled.discord: every skill of the profile",
                          "agent.disabled_toolsets: every toolset Hermes could add but the plugin's",
                          "plugins.disabled: every plugin Hermes installed by default but quiet platform ones")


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
    elif isinstance(exc, LedgerNotSaved):
        text = (f"the plugin's record of what it wrote into Hermes' configuration (managed.json in its plugin-data "
                f"directory on the host) {exc.reason}. Next step: the operator fixes that on the host (a full disk?), "
                "then the action is run again")
    elif isinstance(exc, LedgerError):
        text = (f"the plugin's record of what it wrote into Hermes' configuration (managed.json in its plugin-data "
                f"directory on the host) {exc.reason}, so nothing is changed. Next step: the operator restores it "
                "from a backup or repairs its JSON; deleting it would make the plugin lose what it wrote")
    else:
        text = str(exc) or type(exc).__name__
    text = " ".join(text.split())
    return text if len(text) <= TEXT_MAX else text[:TEXT_MAX - 1] + "…"


def dry_run(binding: Any) -> Report:
    """What :func:`dsp.manage.reconcile` would write now, written nowhere."""
    return manage.reconcile(binding.bot_id, root=binding.root, dry_run=True)


def preview(binding: Any, change: Callable[[dict], None]) -> Report:
    """:func:`dsp.manage.preview`: the dry run of the policy file with ``change`` applied to a copy of it.

    Raises :class:`Refused` (and the other :data:`EXPECTED` errors) exactly where the real run would refuse
    before writing anything — including a package-managed Hermes."""
    return manage.preview(binding.bot_id, change, root=binding.root)


# ── changes to a copy of the policy file (mirroring what dsp.manage records) ─────────────────────────────


def activation(bot_id: str, guild_id: str, *, role: Optional[str], members: Optional[str]) -> Callable[[dict], None]:
    """:func:`dsp.manage.activation`: what :func:`dsp.manage.activate` records, on a copy of the policy file."""
    return manage.activation(bot_id, guild_id, member_role=role, members_profile=members)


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


def eligible(root: Path) -> manage.Eligibility:
    """:func:`dsp.manage.eligible_profiles`: the profiles that can be chosen for members (they pass the check once
    prepared) and, for the others, their first finding. Choosers offer only the first; the setters refuse the
    others themselves."""
    return manage.eligible_profiles(root)


def eligible_text(name: str, choice: manage.Eligibility) -> str:
    return "passes the member-profile check" if name in choice.ready else "passes once the plugin prepares it"


def not_offered(choice: manage.Eligibility, limit: int = 1024) -> str:
    """The profiles that cannot be chosen, each with its first finding, within ``limit`` characters."""
    lines: list[str] = []
    used = 0
    for index, (name, first, count) in enumerate(choice.others):
        line = f"`{name}`: {first}" + (f" ({count} findings)" if count > 1 else "")
        line = line if len(line) <= 240 else line[:239] + "…"
        left = len(choice.others) - index
        tail = f"… and {left} more (hermes ctx-discord-policy check-profile <name>)"
        if used + len(line) + 1 > limit - (len(tail) + 1 if left > 1 else 0):
            lines.append(tail)
            break
        lines.append(line)
        used += len(line) + 1
    return "\n".join(lines)


NONE_ELIGIBLE = ("No profile passes the member-profile check once prepared. Next step: on the host, create one "
                 "(`hermes profile create <name>`) or fix one: `hermes ctx-discord-policy check-profile <name>` lists "
                 "its findings; remove those settings, or allow ones the plugin does not classify on the settings page "
                 "(Operators → Member profiles).")


def check_line(result: Optional[ProfileCheck], limit: int = 100) -> str:
    if result is None:
        return "not checked"
    if result.ok:
        return "passes the member-profile check"
    text = f"{len(result.problems)} finding{'s' if len(result.problems) != 1 else ''}: {result.problems[0]}"
    return text if len(text) <= limit else text[:limit - 1] + "…"


# ── one server in a report ───────────────────────────────────────────────────────────────────────────────


def allowlist_warning(report: Optional[Report], guild_id: str) -> str:
    """A warning when Hermes' Discord allowlist lets the server's members in by an entry the plugin did not write
    and cannot take out (``report.allowlisted``, read from the file); empty otherwise."""
    roles = (getattr(report, "allowlisted", None) or {}).get(guild_id) if report is not None else None
    if not roles:
        return ""
    return (f"⚠️ Hermes lets the members in all the same: its Discord allowlist holds {', '.join(roles)}, an entry "
            "the plugin did not write and cannot take out. Next step: remove it from discord.allowed_roles (or "
            "DISCORD_ALLOWED_ROLES) on the host, then **Apply configuration**.")


def pause_notice(report: Optional[Report], guild_id: str) -> str:
    """What ``/policy`` says after a pause: the member role left Hermes' allowlist only where it did."""
    warning = allowlist_warning(report, guild_id)
    if warning:
        return "⏸️ Paused in the policy; the routes and settings are kept.\n" + warning
    return "⏸️ Paused. The member role left Hermes' allowlist; the routes and settings are kept."


def members_line(report: Optional[Report], guild_id: str, state: str) -> str:
    """Whether the server's members are let in: what Hermes' configuration holds now (``report.let_in``, from
    the configuration ledger, and ``report.allowlisted``, from the file), not what the policy file wants; a
    difference names **Apply configuration**."""
    if report is None:
        return "unknown: Hermes' configuration could not be checked"
    held = guild_id in report.let_in
    wanted = guild_id in report.admitted
    if not wanted and allowlist_warning(report, guild_id):
        return allowlist_warning(report, guild_id)
    if held and not wanted:
        why = {"unbound": "the policy is not active here", "paused": "the policy is paused here"}.get(state) or \
            report.pending.get(guild_id) or "the policy does not let them in"
        return (f"⚠️ still let in by Hermes' configuration, although {why}: the change was not written. Next "
                "step: **Apply configuration** on the status page.")
    if held:
        return "let in"
    if wanted:
        return ("not let in yet: Hermes' configuration does not hold it yet. Next step: **Apply configuration** on "
                "the status page.")
    if state == "unbound":
        return "not let in by this policy (not active)"
    if state == "paused":
        return "not let in: the policy is paused here"
    reason = report.pending.get(guild_id)
    return f"not let in yet: {reason}" if reason else "not let in yet"
