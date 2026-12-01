"""The configuration the plugin wants, computed from the operators, the servers and Hermes' capabilities.

Pure data, no I/O. :func:`wanted_files` turns a :class:`Desired` into per-profile wishes
(:class:`FileWish`); which of a server's admission entries are included is decided by the caller
(``apply``), which knows whether the server's routes are in force.
"""

from __future__ import annotations

import re
from dataclasses import dataclass, field
from typing import Any, Iterable, Optional

from ..capabilities import Capabilities

PLUGIN = "ctx_discord_policy"
ROUTE_PREFIX = f"{PLUGIN}:"
MEMBER_TOOLSET = PLUGIN          # the plugin's own toolset (its tools vanish with the plugin)
NO_MCP = "no_mcp"                # Hermes' sentinel: no MCP server of the profile joins an explicit list
MEMBER_TOOLSETS = (MEMBER_TOOLSET, NO_MCP)

STATES = ("pending", "active", "paused")   # unbound servers are simply absent


@dataclass(frozen=True)
class Server:
    guild_id: str
    state: str                              # pending | active | paused
    member_profile: str                     # a restricted profile
    owner_profile: str = "default"          # where the operators' turns in this server run
    member_roles: tuple[str, ...] = ()      # role ids; the server's own id is its @everyone role
    conversation_channels: tuple[str, ...] = ()
    excluded_channels: tuple[str, ...] = ()
    wake_names: tuple[str, ...] = ()

    @property
    def wants_admission(self) -> bool:
        return self.state == "active"


@dataclass(frozen=True)
class Desired:
    operators: tuple[str, ...]
    general_profile: Optional[str]          # catch-all target; None = no base yet
    servers: tuple[Server, ...] = ()
    caps: Capabilities = field(default_factory=Capabilities)
    # Servers the store knows that get no routes (deactivated, or without a member profile), with their member
    # role: while Hermes' allowlist holds that role by an entry the plugin cannot take out, their routes stay.
    dormant: tuple[Server, ...] = ()
    # The operator's member_profile_keys in effect (dsp.config.member_profile_keys): what the member-profile check
    # additionally lets through (allowed.findings, allowed.env_findings).
    unlocked: tuple[str, ...] = ()

    @property
    def configured(self) -> bool:
        return bool(self.servers)

    def member_profiles(self) -> list[str]:
        names = {s.member_profile for s in self.servers}
        if self.general_profile:
            names.add(self.general_profile)
        return sorted(names)

    def owner_profiles(self) -> list[str]:
        if not self.configured:
            return []
        return sorted({"default"} | {s.owner_profile for s in self.servers})


# ── routes ───────────────────────────────────────────────────────────────────────────────────────────

def route_name(*parts: str) -> str:
    return ROUTE_PREFIX + ":".join(parts)


def routes(desired: Desired) -> list[dict]:
    """The plugin's ``profile_routes`` entries, in a fixed order. Empty when nothing is configured."""
    if not desired.configured or not desired.general_profile:
        return []
    narrow = {"history_backfill": False} if desired.caps.route_history_backfill else {}
    out: list[dict] = [{"name": route_name("catch-all"), "platform": "discord",
                        "profile": desired.general_profile, **narrow}]
    for uid in desired.operators:
        out.append({"name": route_name("operator", uid), "platform": "discord", "user_id": uid,
                    "profile": "default"})
    for server in sorted(desired.servers, key=lambda s: s.guild_id):
        out.append({"name": route_name("server", server.guild_id, "members"), "platform": "discord",
                    "guild_id": server.guild_id, "profile": server.member_profile, **narrow})
        for uid in desired.operators:
            out.append({"name": route_name("server", server.guild_id, "operator", uid), "platform": "discord",
                        "guild_id": server.guild_id, "user_id": uid, "profile": server.owner_profile})
    return out


def members_route_name(guild_id: str) -> str:
    return route_name("server", guild_id, "members")


def is_own_route(entry: object) -> bool:
    return isinstance(entry, dict) and str(entry.get("name") or "").startswith(ROUTE_PREFIX)


def scheme_parts(name: object) -> Optional[tuple[str, ...]]:
    """The parts after the prefix of a route name :func:`routes` writes (``catch-all``, ``operator:<user>``,
    ``server:<guild>:members``, ``server:<guild>:operator:<user>``); None for any other name, such as the 3.x
    route ``ctx_discord_policy:<bot>:<guild>`` that ``migrate`` replaces."""
    text = str(name or "")
    if not text.startswith(ROUTE_PREFIX):
        return None
    parts = tuple(text[len(ROUTE_PREFIX):].split(":"))
    if parts == ("catch-all",) or (len(parts) == 2 and parts[0] == "operator" and parts[1]):
        return parts
    if parts[0] == "server" and len(parts) >= 3 and parts[1] and (
            parts[2:] == ("members",) or (len(parts) == 4 and parts[2] == "operator" and parts[3])):
        return parts
    return None


# ── per-file wishes ──────────────────────────────────────────────────────────────────────────────────

@dataclass
class FileWish:
    profile: str
    lists: dict[str, set[str]] = field(default_factory=dict)
    scalars: dict[str, object] = field(default_factory=dict)
    routes: Optional[list[dict]] = None     # only the default profile's file


def _wake_pattern(name: str) -> str:
    return r"(?i)(?<![\w])" + re.escape(name) + r"(?![\w])"


def default_wish(desired: Desired, admitted: set[str]) -> FileWish:
    """The default profile's file. ``admitted``: guild ids whose admission entries are included."""
    wish = FileWish("default", routes=routes(desired))
    if not desired.configured:
        return wish
    ops = set(desired.operators)
    wish.lists["discord.group_allow_admin_from"] = set(ops)
    wish.lists["discord.allow_admin_from"] = set(ops)
    wish.lists["discord.ignored_channels"] = {c for s in desired.servers for c in s.excluded_channels}
    roles: set[str] = set()
    free: set[str] = set()
    wake: set[str] = set()
    for server in desired.servers:
        if server.guild_id in admitted and server.wants_admission:
            roles |= set(server.member_roles)
            free |= set(server.conversation_channels)
            wake |= {_wake_pattern(n) for n in server.wake_names}
    wish.lists["discord.allowed_roles"] = roles
    wish.lists["discord.free_response_channels"] = free
    if desired.caps.shared_session_channels:
        wish.lists["discord.shared_session_channels"] = set(free)
    if desired.caps.mention_patterns:
        wish.lists["discord.mention_patterns"] = wake
    wish.scalars["multiplex_profiles"] = True
    wish.scalars["approvals.approvers"] = []
    if not desired.caps.route_history_backfill:
        wish.scalars["discord.history_backfill"] = False
    return wish


def owner_wish(profile: str) -> FileWish:
    return FileWish(profile, scalars={"approvals.approvers": []})


SKILLS_OFF_KEY = "skills.platform_disabled.discord"
SKILLS_DISABLED_KEY = "skills.disabled"


def member_wish(profile: str, home: Any, skills: Iterable[str] = ()) -> FileWish:
    """A member profile's file: the values the allowlist requires (``allowed.REQUIRED_VALUES``), its working
    directory being ``home``'s (``workspace.path``; the configuration manager creates the folder), and every
    skill of the profile (``skills``) disabled, in Hermes' global list and in its list for Discord: a member who
    types ``/<skill>`` or ``/<bundle>`` would load it into their turn, a path Hermes does not gate by admin rights
    (``gateway/run_inbound.py:_hm_skill_slash_rewrite``, ``_hm_bundle_slash_rewrite``). Only the global list
    reliably stops Hermes' essential skill (``hermes-agent``): the loader (``tools/skills_tool.py:
    _is_skill_disabled``) reads it always, the per-platform list only for a platform bound at that point. The
    Discord list stays as a second barrier for every other skill."""
    from . import allowed, workspace

    names = {str(s) for s in skills if str(s).strip()}
    return FileWish(profile, lists={SKILLS_DISABLED_KEY: set(names), SKILLS_OFF_KEY: set(names)},
                    scalars=allowed.required_values(workspace.path(home)))
