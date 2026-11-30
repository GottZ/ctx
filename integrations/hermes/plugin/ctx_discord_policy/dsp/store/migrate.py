"""Schema migrations, one step ``n -> n+1`` at a time, each after a backup copy of the file.

v1 -> v2 (plugin 3.x -> 4.0): the settings of features 4.0 no longer has are dropped (worklog, progress
display, reaction wake-up, greetings, server models, skill and knowledge lanes); the server's 3.x profile
(``routing.profile``, where everyone's turns ran) becomes the profile of the operators' turns
(``profiles.operators``); members get no profile until the operator chooses a restricted one; an active
server becomes ``pending`` (its members are let in only after 4.0's routes are in force and an operator
finishes); linked content in operator turns is switched off (opt-in in 4.0). :func:`v1_report` says, per
server, what a migration drops or changes.
"""

from __future__ import annotations

import copy
from typing import Any, Callable

DROPPED_V1 = {
    ("identity", "greetings"): "wake greetings (wake names come back with Hermes' mention_patterns)",
    ("identity", "reaction_emoji"): "the wake reaction",
    ("progress",): "the per-server progress display (the profile's own display settings apply)",
    ("worklog",): "the worklog thread for the operators' tool work",
    ("lanes", "skills"): "the members' skill lane",
    ("lanes", "knowledge"): "the members' knowledge lane",
    ("models",): "per-server models (each profile's own model applies)",
    ("routing",): "the 3.x route (replaced by an operators' and a members' route)",
}
V1_DEFAULTS = {
    ("identity", "greetings"): ["hey", "hi", "yo", "ok", "okay", "please"],
    ("identity", "reaction_emoji"): None,
    ("progress",): {"grouping": "default"},
    ("worklog",): {"channel": None, "archive_minutes": 1440, "final_to_origin": True},
    ("lanes", "skills"): [],
    ("lanes", "knowledge"): [],
}


def _get(node: Any, path: tuple) -> tuple[bool, Any]:
    for part in path:
        if not isinstance(node, dict) or part not in node:
            return False, None
        node = node[part]
    return True, node


def _pop(node: dict, path: tuple) -> None:
    for part in path[:-1]:
        node = node.get(part) if isinstance(node, dict) else None
        if not isinstance(node, dict):
            return
    if isinstance(node, dict):
        node.pop(path[-1], None)


def guild_v1_to_v2(guild: dict[str, Any]) -> dict[str, Any]:
    out = copy.deepcopy(guild)
    profile = ((guild.get("routing") or {}).get("profile")) if isinstance(guild.get("routing"), dict) else None
    for path in DROPPED_V1:
        _pop(out, path)
    out["profiles"] = {"members": None, "operators": profile if profile and profile != "default" else None,
                       "set_by": (guild.get("routing") or {}).get("set_by") if profile else None,
                       "set_at": (guild.get("routing") or {}).get("set_at") if profile else None}
    out["admission"] = {"member_role": None}
    out.setdefault("operator_lane", {})["channel_hydration"] = False
    if out.get("state") == "active":
        out["state"] = "pending"
    return out


def v1_to_v2(document: dict[str, Any]) -> dict[str, Any]:
    out = copy.deepcopy(document)
    for bot in (out.get("bots") or {}).values():
        if isinstance(bot, dict):
            bot["guilds"] = {gid: guild_v1_to_v2(g) for gid, g in (bot.get("guilds") or {}).items()
                             if isinstance(g, dict)}
    out["schema"] = 2
    return out


def v1_report(document: dict[str, Any]) -> list[str]:
    """Lines saying what migrating ``document`` (schema 1) drops or changes, per server."""
    lines = []
    for bot_id, bot in sorted((document.get("bots") or {}).items()):
        for guild_id, guild in sorted(((bot or {}).get("guilds") or {}).items()):
            where = f"server {guild_id}"
            for path, what in DROPPED_V1.items():
                found, value = _get(guild, path)
                if path == ("routing",):
                    profile = (value or {}).get("profile") if found and isinstance(value, dict) else None
                    if profile:
                        lines.append(f"{where}: its 3.x profile {profile!r} becomes the profile of the operators' "
                                     "turns there; members need a restricted profile of their own")
                    continue
                if path == ("models",):
                    if found and isinstance(value, dict) and (value.get("public") or value.get("operator")):
                        lines.append(f"{where}: drops {what}")
                    continue
                if found and value != V1_DEFAULTS.get(path):
                    lines.append(f"{where}: drops {what}")
            if guild.get("state") == "active":
                lines.append(f"{where}: active becomes pending — members are let in again once 4.0's routes are "
                             "in force and an operator finishes")
            if ((guild.get("operator_lane") or {}).get("channel_hydration", True)) is not False:
                lines.append(f"{where}: linked messages are no longer quoted into operator turns unless switched on")
            if "{worklog_channel}" in str(((guild.get("prompts") or {}).get("guild")) or ""):
                lines.append(f"{where}: its guidance uses {{worklog_channel}}, which 4.0 no longer fills; the text "
                             "keeps it as written until a manager edits it")
    return lines


# MIGRATIONS[n] turns a schema-n document into a schema-(n+1) document. v1 is the first schema.
MIGRATIONS: dict[int, Callable[[dict[str, Any]], dict[str, Any]]] = {1: v1_to_v2}


def upgrade(document: dict[str, Any], version: int, *, backup: Callable[[int], Any],
            chain: dict[int, Callable[[dict[str, Any]], dict[str, Any]]] | None = None,
            target: int | None = None) -> dict[str, Any]:
    from .schema import SCHEMA_VERSION

    steps = MIGRATIONS if chain is None else chain
    goal = SCHEMA_VERSION if target is None else target
    backup(version)
    current = dict(document)
    while version < goal:
        step = steps.get(version)
        if step is None:
            raise ValueError(f"no migration from schema {version}")
        current = step(current)
        version += 1
        current["schema"] = version
    return current
