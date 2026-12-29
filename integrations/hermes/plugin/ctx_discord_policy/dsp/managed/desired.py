"""The configuration the plugin wants, computed from the operators, the servers and Hermes' capabilities.

Pure data, no I/O. :func:`wanted_files` turns a :class:`Desired` into per-profile wishes
(:class:`FileWish`); which of a server's admission entries are included is decided by the caller
(``apply``), which knows whether the server's routes are in force.
"""

from __future__ import annotations

import re
from dataclasses import dataclass, field
from types import MappingProxyType
from typing import Any, Collection, Iterable, Mapping, Optional

from ..capabilities import Capabilities

PLUGIN = "ctx_discord_policy"
ROUTE_PREFIX = f"{PLUGIN}:"
MEMBER_TOOLSET = PLUGIN          # the plugin's own toolset (its tools vanish with the plugin)
NO_MCP = "no_mcp"                # Hermes' sentinel: no MCP server of the profile joins an explicit list
# The toolsets a member's turn may have: the plugin's own, nothing else. The member profile's Discord list names
# them (MEMBER_TOOLSETS), and every other toolset Hermes knows is turned off there (TOOLSETS_OFF_KEY): Hermes reads
# that list as complete only while it names a toolset registered in the process, and turns toolsets on by itself
# beside it (hermes_cli/tools_config.py:_get_platform_tools). A setting for more toolsets would widen this one set.
ALLOWED_TOOLSETS: frozenset[str] = frozenset({MEMBER_TOOLSET})
MEMBER_TOOLSETS = (*sorted(ALLOWED_TOOLSETS), NO_MCP)
TOOLSETS_OFF_KEY = "agent.disabled_toolsets"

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
    # The plugin's base (the catch-all and operator routes, multiplexing, the admin lists) held with no server:
    # config.yaml holds the plugin's catch-all route without a record in the ledger while Hermes' allowlist holds
    # entries the plugin did not write (``apply._hold``).
    base_held: bool = False
    # Servers ``apply._hold`` keeps routed (as paused) while Hermes' allowlist may hold their member role by an entry
    # the plugin cannot take out: their members' routes stay (``routes``).
    held: frozenset[str] = frozenset()
    # The fronts among the profiles named above, and the member profile behind each (``dsp.second``): the front is what
    # routes lead to, the member profile what is prepared and checked.
    behind: Mapping[str, str] = field(default_factory=dict)

    @property
    def configured(self) -> bool:
        return bool(self.servers) or self.base_held

    def member_profiles(self) -> list[str]:
        """What the plugin prepares and checks: the profiles members are routed to, or those behind their fronts."""
        names = {s.member_profile for s in self.servers}
        if self.general_profile:
            names.add(self.general_profile)
        return sorted({self.behind.get(name, name) for name in names})

    def owner_profiles(self) -> list[str]:
        if not self.configured:
            return []
        return sorted({"default"} | {s.owner_profile for s in self.servers})


# ── routes ───────────────────────────────────────────────────────────────────────────────────────────

def route_name(*parts: str) -> str:
    return ROUTE_PREFIX + ":".join(parts)


def routes(desired: Desired, let_in: Iterable[str] = ()) -> list[dict]:
    """The plugin's ``profile_routes`` entries, in a fixed order. Empty when nothing is configured.

    The catch-all route takes everyone the bot admits to the general member profile, and one route per operator
    takes them to ``default`` (Hermes weighs a ``user_id`` above a ``guild_id``, ``gateway/profile_routing.py``). A
    server gets routes of its own only where they differ from those, or where its member role stands in Hermes'
    allowlist: its members' route when its member profile is not the general one, or when its members are let in
    (``let_in``) or ``apply._hold`` keeps it (``desired.held``): that route, to the profile the catch-all route takes
    them to anyway, is the trace by which a run whose ledger was lost or restored from an older backup still knows the
    server and keeps its holders out of the default profile; its operator routes when its operators' profile is not
    ``default``. So the table holds 1 + O routes, plus the servers let in and those that differ, instead of
    1 + O + S·(1 + O)."""
    if not desired.configured or not desired.general_profile:
        return []
    traced = set(let_in) | set(desired.held)
    narrow = {"history_backfill": False} if desired.caps.route_history_backfill else {}
    out: list[dict] = [{"name": route_name("catch-all"), "platform": "discord",
                        "profile": desired.general_profile, **narrow}]
    for uid in desired.operators:
        out.append({"name": route_name("operator", uid), "platform": "discord", "user_id": uid,
                    "profile": "default"})
    for server in sorted(desired.servers, key=lambda s: s.guild_id):
        if server.member_profile != desired.general_profile or server.guild_id in traced:
            out.append({"name": members_route_name(server.guild_id), "platform": "discord",
                        "guild_id": server.guild_id, "profile": server.member_profile, **narrow})
        if server.owner_profile != "default":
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
    """The default profile's file. ``admitted``: guild ids whose admission entries are included, with the members'
    route that traces them (:func:`routes`)."""
    wish = FileWish("default", routes=routes(desired, admitted))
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
PLUGINS_OFF_KEY = "plugins.disabled"


def member_wish(profile: str, home: Any, skills: Iterable[str] = (), toolsets_off: Iterable[str] = (),
                plugins_off: Iterable[str] = (), defaults: Optional[Mapping[str, Any]] = MappingProxyType({}),
                written: Collection[str] = ()) -> FileWish:
    """A member profile's file: the values the allowlist requires (``allowed.REQUIRED_VALUES``) of the Hermes whose own
    defaults are ``defaults`` (``hermes_api.default_config``; ``allowed.asked_for``) and those the plugin has ``written``
    there before, whichever Hermes runs now, its working
    directory being ``home``'s (``workspace.path``; the configuration manager creates the folder), every skill of
    the profile (``skills``) disabled, in Hermes' global list and in its list for Discord, and every toolset Hermes
    could give a member's Discord turn but :data:`ALLOWED_TOOLSETS` (``toolsets_off``,
    ``restricted.toolsets_to_disable``) in ``agent.disabled_toolsets``, which Hermes subtracts last on every path of
    its resolver and in the turn. Both
    lists are written entry by entry: an entry the operator put there stays, also when the plugin gives back
    what it wrote.

    Skills: a member who types ``/<skill>`` or ``/<bundle>`` would load it into their turn, a path Hermes does not
    gate by admin rights (``gateway/run_inbound.py:_hm_skill_slash_rewrite``, ``_hm_bundle_slash_rewrite``). Only
    the global list reliably stops Hermes' essential skill (``hermes-agent``): the loader (``tools/skills_tool.py:
    _is_skill_disabled``) reads it always, the per-platform list only for a platform bound at that point. The
    Discord list stays as a second barrier for every other skill.

    Plugins: every plugin Hermes' default installer put into the profile that is no quiet platform plugin
    (``plugins_off``, ``restricted.defaults_to_turn_off``: since Hermes 1.0.0 the Google model provider and Hermes
    Mobile) is named in ``plugins.disabled``, which wins over ``plugins.enabled`` in every loader of Hermes; the plugin
    never names itself there."""
    from . import allowed, workspace

    names = {str(s) for s in skills if str(s).strip()}
    off = {str(t) for t in toolsets_off if str(t).strip()} - set(ALLOWED_TOOLSETS)
    plugins = {str(p).strip() for p in plugins_off if str(p).strip()} - {PLUGIN}
    return FileWish(profile, lists={SKILLS_DISABLED_KEY: set(names), SKILLS_OFF_KEY: set(names),
                                    TOOLSETS_OFF_KEY: off, PLUGINS_OFF_KEY: plugins},
                    scalars=allowed.required_values(workspace.path(home), defaults, written))
