"""Access groups: the fields ctx_checkpoint adds to them and the binding decision (contract, S1).

Hermes' access groups (``gateway.access_groups``) run each sender of a governed server in the
profile of the first group that matches. A plugin adds fields to those groups
(``PluginContext.register_access_fields``) and is told, per agent build, which group the turn serves
(``initialize(scope_id=, access_group=, access_group_restricted=, access_fields=,
restricted_profile=)``) and, inside a turn, through ``gateway.access_groups.current_access()``.

This module holds the schema of ctx_checkpoint's twelve fields, the detection of that host surface
and the pure decision which connection a session gets (``off``, the profile's own, or a group
binding). S1 state: the data forms are final, the functions are inert stubs; nothing in the plugin
calls them yet, so the plugin behaves as 0.19.1. The decision cluster (P-B) fills them in.
"""

from __future__ import annotations

from collections.abc import Mapping
from dataclasses import dataclass, field
from types import MappingProxyType
from typing import Any, Literal

# The namespace is the plugin id ``memory.provider`` selects the provider by.
NAMESPACE = "ctx_checkpoint"
# The hook the core fires before a governed server's turn (gateway/access_prompt.py).
HOOK_NAME = "access_group_fields"

# Platforms of a local, interactive session (``ungoverned: local`` admits them; forks only when
# their parent session was local).
# The profile's markers (``read_markers``, ``raise_markers``, ``reset_markers``), under the home.
MARKERS_FILE = "ctx_state/access-mode.json"

LOCAL_PLATFORMS = frozenset({"cli", "tui", "desktop", "local", "codex", "acp", "gui"})

# ``memory.ctx_checkpoint.*`` keys of config.yaml this axis reads (never from ctx.json), with defaults.
SETTINGS_DEFAULTS: Mapping[str, Any] = MappingProxyType(
    {
        "ungoverned": "auto",  # auto | profile | local | off
        "governed_unbound": "off",  # profile | off
        "restricted_allow": (),  # subset of ("recall", "capture")
        "base_cache_s": 900,  # 60 .. 86400
        "base_cache_entries": 2048,  # 64 .. 65536
        "base_timeout_s": 4,  # 1 .. 10
        "base_workers": 4,  # 1 .. 32
        "verify_timeout_s": 3,  # 1 .. 10
    }
)


def _spec(kind: str, description: str) -> Mapping[str, str]:
    return MappingProxyType({"type": kind, "description": description})


# The twelve fields (registered without ``default``: the values that apply when a field is not set
# depend on whether the group is restricted, and the core's profile check must judge set values).
# The list only grows: no field changes its type or meaning, none is renamed (the core's registry is
# process-wide, profiles may carry different plugin versions).
SCHEMA: Mapping[str, Mapping[str, str]] = MappingProxyType(
    {
        "key": _spec(
            "env_name",
            "Variable in the serving profile's .env holding the ctx key: CTX_KEY, CTX_API_KEY or CTX_KEY_<...>;"
            " restricted groups only CTX_KEY_<server id>_<...>. Not set: restricted groups get no ctx,"
            " others follow memory.ctx_checkpoint.governed_unbound.",
        ),
        "base_url": _spec(
            "env_name",
            "Variable holding the https URL of this group's ctx server: CTX_BASE_URL or CTX_BASE_URL_<...>."
            " Not set: the profile's ctx URL.",
        ),
        "tenant": _spec(
            "str",
            "Expected tenant slug of the key; the group binds only when the key belongs to it."
            " Not set: not checked (restricted groups need it).",
        ),
        "read": _spec(
            "list",
            "ctx scopes (<slug>:<name>, 1 to 8) recall, read tools and base blocks read."
            " Not set: the key's read set without 'write' (restricted groups need it).",
        ),
        "write": _spec(
            "str",
            "ctx scope the chain, facts, digests and mirror write to; must be the key's home scope."
            " Not set: the key's home scope (restricted groups need it).",
        ),
        "store": _spec(
            "str",
            "ctx scope the ctx_store tool writes to; unrestricted groups only, within the key's write set."
            " Not set: 'write'.",
        ),
        "recall": _spec(
            "bool",
            "Recall before each turn. Not set: on for unrestricted groups, off for restricted ones;"
            " restricted groups need memory.ctx_checkpoint.restricted_allow to list recall.",
        ),
        "capture": _spec(
            "bool",
            "Chain, facts, digests and mirror are written. Not set: on for unrestricted groups, off for"
            " restricted ones; restricted groups need memory.ctx_checkpoint.restricted_allow to list capture.",
        ),
        "base_blocks": _spec(
            "list",
            "ctx block ids (up to 16) whose content joins the group's prompt. Not set: no base blocks.",
        ),
        "base_max_chars": _spec(
            "int",
            "Most characters the base blocks add to the group's prompt (256 to 8000). Not set: 4000.",
        ),
        "base_rev": _spec(
            "int",
            "Raise it to reload the base blocks in every session of the group. Not set: 0.",
        ),
        "enabled": _spec(
            "bool",
            "false: this group gets no ctx (counts as set for the core's profile check). Not set: true.",
        ),
    }
)


@dataclass(frozen=True)
class AccessContext:
    """The access group a session serves, in ctx_checkpoint's terms: from ``initialize``'s access
    kwargs or from ``gateway.access_groups.current_access()``. ``restricted``: the group's (``None``
    = unknown, which counts as restricted). ``fields``: this plugin's namespace only."""

    platform: str
    scope_id: str
    group: str
    profile: str | None
    restricted: bool | None
    admin: bool = False
    fields: Mapping[str, Any] = field(default_factory=lambda: MappingProxyType({}), compare=False)


@dataclass(frozen=True)
class GroupFields:
    """The group's fields, parsed and with their forms checked (``parse_fields``); defaults applied
    for the group's strictness."""

    key: str
    base_url: str
    tenant: str
    read: tuple[str, ...]
    write: str
    store: str
    recall: bool | None
    capture: bool | None
    base_blocks: tuple[str, ...]
    base_max_chars: int
    base_rev: int
    enabled: bool


@dataclass(frozen=True)
class FieldError:
    """Why the fields do not bind: the field and the rule it breaks, never its value."""

    field: str
    reason: str


@dataclass(frozen=True)
class Markers:
    """The profile's monotone markers (``<home>/ctx_state/access-mode.json``)."""

    restricted_seen: bool = False
    governed_seen: bool = False


@dataclass(frozen=True)
class Decision:
    """What ``initialize`` binds: ``off`` (no ctx at all), ``profile`` (the profile's own connection,
    as 0.19.1) or ``group`` (a group binding from ``fields``). ``reason`` names the row of the
    decision table and the cause; ``strict``: the group counts as restricted."""

    kind: Literal["off", "profile", "group"]
    reason: str
    context: AccessContext | None = None
    fields: GroupFields | None = None
    strict: bool = False


def access_supported() -> bool:
    """V8b: the host has the core's access-group fields and hook, read on the public class
    ``hermes_cli.plugins.PluginContext`` (a memory provider's ``ctx`` answers every ``register_*``).
    S1 stub: ``False``."""
    return False


def current_access() -> AccessContext | None:
    """V8a/V6a: the access group serving the current turn, through the published
    ``gateway.access_groups.current_access`` (imported at call time; ``None`` when the host lacks it,
    outside a turn, or for a server that is not governed), with this plugin's namespace only.
    S1 stub: ``None``."""
    return None


def session_parent_platform() -> str | None:
    """The platform of the session a fork was built in: ``HERMES_SESSION_PLATFORM`` through the
    published ``gateway.session_context.get_session_env``, and only when the name is not in
    ``os.environ`` (else ``get_session_env`` answers with the process value, which says nothing about
    the session); ``None`` when unknown. The ``parent_platform`` of ``decide``. S1 stub: ``None``."""
    return None


def context_from_init(init_kwargs: Mapping[str, Any]) -> AccessContext | None:
    """The access group ``initialize`` was told about (``platform``, ``scope_id``, ``access_group``,
    ``access_group_restricted``, ``access_fields``, ``agent_identity``); ``None`` without
    ``access_group``. S1 stub: ``None``."""
    return None


def is_strict(context: AccessContext | None, *, restricted_profile: bool | None, markers: Markers) -> bool:
    """The one definition of "restricted" (design 02 §3.3): the group's ``restricted``; unknown counts
    as restricted when the profile is restricted or the marker ``restricted_seen`` is set; in the hook
    (no profile knowledge) unknown counts as restricted. S1 stub: ``True``."""
    return True


def parse_fields(raw: Mapping[str, Any], *, scope_id: str, strict: bool) -> GroupFields | FieldError:
    """The group's fields with their forms checked before any secret is read or request sent: ``key``
    and ``base_url`` name ctx variables (restricted: ``CTX_KEY_<scope_id>_...``), scopes match the ctx
    scope pattern, bounds hold; with ``strict`` the rules of E1. S1 stub: a ``FieldError``."""
    return FieldError(field="*", reason="access groups are not available")


def load_settings(hermes_home: str) -> Mapping[str, Any]:
    """``memory.ctx_checkpoint.*`` of this axis from the home's config.yaml only (``ctx.json`` never
    sets them), bounded, unknown values replaced by the defaults. S1 stub: the defaults."""
    return SETTINGS_DEFAULTS


def read_markers(hermes_home: str) -> Markers:
    """The markers of ``<home>/ctx_state/access-mode.json``; a missing file is no marker, an
    unreadable one counts as both set. S1 stub: no marker."""
    return Markers()


def raise_markers(hermes_home: str, **flags: bool) -> None:
    """Set the named markers (``restricted_seen=True``, ``governed_seen=True``), only from false to
    true, atomically; ``False`` never lowers one (only ``access reset-marker`` does). S1 stub: no-op."""
    return None


def reset_markers(hermes_home: str, *, restricted: bool = False, governed: bool = False) -> None:
    """Lower the named markers (``access reset-marker``, the only way down), atomically; the other
    marker stays. File: ``MARKERS_FILE`` under the home, JSON ``{"restricted_seen": bool,
    "governed_seen": bool, "since": "<ISO 8601 UTC of the last change>"}``. S1 stub: no-op."""
    return None


def e7_inputs(hermes_home: str, platform: str) -> tuple[tuple[str, ...], tuple[str, ...]] | None:
    """What rule E7 judges, read without network from the profile at *hermes_home*: the variable
    NAMES in its ``.env`` (never a value) and the toolset list ``platform_toolsets.<platform>`` of its
    config.yaml, exactly as configured. ``None`` when either cannot be read, which fails E7 (the one
    reader P-C, P-D and P-E share). S1 stub: ``None``."""
    return None


def decide(
    init_kwargs: Mapping[str, Any],
    current: AccessContext | None,
    parent_platform: str | None,
    settings: Mapping[str, Any],
    markers: Markers,
    v8: bool,
) -> Decision:
    """The decision table of design 02 §4.2 (first matching row): pure, no network, no files.
    ``current``: ``current_access()`` at the build; ``parent_platform``: the copied session variable
    ``HERMES_SESSION_PLATFORM`` of a fork (only when it is not in ``os.environ``). S1 stub: the
    profile's own connection, as 0.19.1."""
    return Decision(kind="profile", reason="access groups are not available")


__all__ = [
    "HOOK_NAME",
    "LOCAL_PLATFORMS",
    "MARKERS_FILE",
    "NAMESPACE",
    "SCHEMA",
    "SETTINGS_DEFAULTS",
    "AccessContext",
    "Decision",
    "FieldError",
    "GroupFields",
    "Markers",
    "access_supported",
    "context_from_init",
    "current_access",
    "decide",
    "e7_inputs",
    "is_strict",
    "load_settings",
    "parse_fields",
    "raise_markers",
    "read_markers",
    "reset_markers",
    "session_parent_platform",
]
