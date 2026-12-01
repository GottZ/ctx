"""Small helpers shared by the settings panels."""

from __future__ import annotations

import re
from typing import Any, Callable, Iterable, Optional

from ...store.schema import snowflake
from .. import managed_view, perms
from ..panels import Ctx

_SPLIT = re.compile(r"[,\n]")


def onoff(value: Any) -> str:
    return "on" if value else "off"


def parse_list(text: Any) -> list:
    """Comma- or line-separated entries, trimmed, empty ones dropped, order kept, duplicates removed."""
    out: list = []
    for part in _SPLIT.split(str(text or "")):
        item = part.strip()
        if item and item not in out:
            out.append(item)
    return out


def mentions(ids: Iterable[Any], kind: str = "#") -> str:
    prefix = {"#": "<#", "@&": "<@&"}[kind]
    return ", ".join(f"{prefix}{i}>" for i in ids or ()) or "none"


def selected_ids(item: Any) -> list:
    """Ids chosen in a channel or role select (discord.py resolves them to objects with ``id``)."""
    out = []
    for value in list(getattr(item, "values", None) or []):
        ident = snowflake(getattr(value, "id", value))
        if ident and ident not in out:
            out.append(ident)
    return out


def guild_channel_ids(ctx: Ctx) -> Optional[set]:
    """Channel ids of this server from the client cache, or None when the server is not cached."""
    guild = getattr(ctx.interaction, "guild", None)
    channels = getattr(guild, "channels", None)
    if guild is None or channels is None:
        return None
    ids = {str(c.id) for c in channels}
    ids.update(str(t.id) for t in getattr(guild, "threads", None) or [])
    return ids


def guild_role_ids(ctx: Ctx) -> Optional[set]:
    guild = getattr(ctx.interaction, "guild", None)
    roles = getattr(guild, "roles", None)
    if guild is None or roles is None:
        return None
    return {str(r.id) for r in roles}


def foreign(ids: Iterable[str], known: Optional[set]) -> list:
    """Ids that are certainly not part of this server (only decidable when the server is cached)."""
    if known is None:
        return []
    return [i for i in ids if i not in known]


async def config_write(ctx: Ctx, setting: str, fields: dict, job: Callable[[], Any], *, page: str) -> Any:
    """Change server settings that Hermes' configuration carries (channels, member role, profiles): operators
    only, through ``job`` (a :mod:`dsp.manage` call), after the preview of exactly these settings on a copy of
    the policy file passed. Returns the configuration manager's report, or None (the caller was answered)."""
    try:
        perms.check_write(ctx.actor, setting, list(fields))
    except perms.Refused as exc:
        await ctx.refuse(str(exc))
        return None
    if ctx.state == "unbound":
        await ctx.refuse("Nothing was changed: the policy is not active in this server. Next step: activate it "
                         "first.")
        return None
    binding, guild_id = ctx.binding, ctx.guild_id
    return await ctx.run_config(
        setting, job, page=page, paths=[p for p in fields if not p.endswith((".set_by", ".set_at"))],
        precheck=lambda: managed_view.preview(binding, managed_view.guild_fields(binding.bot_id, guild_id, fields)))


def report_notice(report: Any, guild_id: str) -> str:
    """What a configuration change left open: the members' state and the configuration manager's problems."""
    parts = []
    if report.restart_needed:
        parts.append("Some entries take effect after the next gateway restart.")
    if report.problems:
        parts.append("⚠️ " + "; ".join(str(p) for p in report.problems))
    reason = report.pending.get(guild_id)
    if reason and guild_id not in report.admitted:
        parts.append(f"Members are not let in: {reason}")
    text = " ".join(parts)
    return text if len(text) <= 1500 else text[:1499] + "…"
