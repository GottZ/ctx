"""Access groups: the fields ctx_checkpoint adds to them and the binding decision.

Hermes' access groups (``gateway.access_groups``) run each sender of a governed server in the
profile of the first group that matches. A plugin adds fields to those groups
(``PluginContext.register_access_fields``) and is told, per agent build, which group the turn serves
(``initialize(scope_id=, access_group=, access_group_restricted=, access_fields=,
restricted_profile=)``) and, inside a turn, through ``gateway.access_groups.current_access()``.

This module holds the schema of ctx_checkpoint's twelve fields, the detection of that host surface,
the forms of the fields, the profile's settings and markers, and the pure decision which connection
a session gets (``off``, the profile's own, or a group binding; design 02 §4.2). On a Hermes without
the access groups nothing here registers or binds anything, and a profile that never saw a governed
session behaves as 0.19.1.

Every host surface is reached through the published plugin API only: ``hermes_cli.plugins:
PluginContext`` (detection), ``hermes_cli.config`` and ``hermes_constants`` (settings),
``agent.secret_scope`` (the ``.env`` tokenizer), ``gateway.session_context:get_session_env`` (a
fork's parent platform) and ``gateway.access_groups:current_access`` (the turn's group). Nothing
decides from ``os.environ``.
"""

from __future__ import annotations

import ast
import copy
import json
import logging
import os
import re
import sys
import tempfile
import threading
import time
from collections.abc import Iterator, Mapping
from contextlib import contextmanager
from dataclasses import dataclass, field, replace
from datetime import datetime, timezone
from pathlib import Path
from types import MappingProxyType
from typing import Any, Literal
from urllib.parse import urlsplit

from .config import FACT_STATE_DIR, MARKERS_FILE_NAME, derive_profile_name

try:
    import fcntl
except ImportError:  # Windows: marker writers are serialized within one process only
    fcntl = None  # type: ignore[assignment]

logger = logging.getLogger(__name__)

# The namespace is the plugin id ``memory.provider`` selects the provider by.
NAMESPACE = "ctx_checkpoint"
# The hook the core fires before a governed server's turn (gateway/access_prompt.py).
HOOK_NAME = "access_group_fields"

# The profile's markers (``read_markers``, ``raise_markers``, ``reset_markers``), under the home
# (``ctx_state/access-mode.json``; the state pruning keeps it, ``config.KEPT_STATE_FILES``).
MARKERS_FILE = f"{FACT_STATE_DIR}/{MARKERS_FILE_NAME}"

# Platforms of a local, interactive session (``ungoverned: local`` admits them; forks only when
# their parent session was local).
LOCAL_PLATFORMS = frozenset({"cli", "tui", "desktop", "local", "codex", "acp", "gui"})

# Platforms that are no chat with other people (design 02 §3.2: cron, the API server, webhooks).
# Row 7 of the decision closes every other platform without an access group once the profile saw a
# governed session; an unknown platform counts as messaging (like Hermes' own default-deny list of
# non-messaging surfaces, gateway/session_context.py).
NON_MESSAGING_PLATFORMS = frozenset({"cron", "api_server", "webhook"})

# ``memory.ctx_checkpoint.*`` keys of config.yaml this axis reads (never from ctx.json), with defaults.
SETTINGS_DEFAULTS: Mapping[str, Any] = MappingProxyType(
    {
        "ungoverned": "auto",  # auto | profile | local | off
        "governed_unbound": "off",  # profile | off
        "restricted_allow": (),  # subset of ("recall", "capture")
        "base_cache_s": 900,  # 60 .. 86400
        "base_cache_entries": 2048,  # 64 .. 65536
        "base_timeout_s": 4,  # 1 .. 10
        "base_workers": 32,  # 1 .. 32; measured: a restart of 2 000 groups at 200 ms is served in 18 turns, 28 with 16
        "verify_timeout_s": 3,  # 1 .. 10
    }
)
UNGOVERNED_MODES = ("auto", "profile", "local", "off")
GOVERNED_UNBOUND_MODES = ("profile", "off")
RESTRICTED_ALLOW_ITEMS = ("recall", "capture")
# Integer settings and their bounds (a value outside is clamped, a non-number is the default).
_SETTINGS_BOUNDS: Mapping[str, tuple[int, int]] = MappingProxyType(
    {
        "base_cache_s": (60, 86_400),
        "base_cache_entries": (64, 65_536),
        "base_timeout_s": (1, 10),
        "base_workers": (1, 32),
        "verify_timeout_s": (1, 10),
    }
)
# What applies while the profile's config.yaml cannot be read: nothing beyond the defaults is
# allowed, and no session without an access group keeps the profile's connection.
_UNREADABLE_SETTINGS: Mapping[str, Any] = MappingProxyType(
    {**SETTINGS_DEFAULTS, "ungoverned": "off", "governed_unbound": "off", "restricted_allow": ()}
)

# Field forms (design 02 §3.1). ctx: go/internal/handler/tenant_manage.go slugPattern and
# scopeNamePattern; Hermes: hermes_cli/access_fields.py ENV_NAME.
_SLUG = r"[a-z0-9](?:[a-z0-9-]{0,22}[a-z0-9])?"
SLUG_PATTERN = re.compile(rf"^{_SLUG}$")
SCOPE_PATTERN = re.compile(rf"^({_SLUG}):({_SLUG})$")
ENV_NAME_PATTERN = re.compile(r"^[A-Z][A-Z0-9_]{0,63}$")
_KEY_NAME = re.compile(r"^(?:CTX_KEY|CTX_API_KEY|CTX_KEY_[A-Z0-9_]+)$")
_BASE_URL_NAME = re.compile(r"^(?:CTX_BASE_URL|CTX_BASE_URL_[A-Z0-9_]+)$")
_SERVER_PART = re.compile(r"^[A-Z0-9]+$")
_BLOCK_ID = re.compile(r"^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$")
READ_MAX = 8
BASE_BLOCKS_MAX = 16
BASE_MAX_CHARS_RANGE = (256, 8000)
BASE_MAX_CHARS_DEFAULT = 4000

# The marker file is a few hundred bytes; anything far larger is not ours and counts as unreadable.
_MARKERS_MAX_BYTES = 64 * 1024
_MARKERS_LOCK_FILE = "access-mode.lock"
_MARKERS_LOCK_WAIT_S = 5.0
_PROCESS_MARKERS_LOCK = threading.Lock()

# Values of settings already warned about (a misspelt mode is named once per process, not per build).
_WARNED: set[tuple[str, str]] = set()
_WARNED_MAX = 64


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
    """The group's fields, parsed and with their forms checked (``parse_fields``). ``""``/``()`` is
    "not set"; ``recall``/``capture`` stay ``None`` when not set (their effective value needs the
    profile's ``restricted_allow``). ``store`` is ``write`` when not set and ``""`` for restricted
    groups (they never store)."""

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
    decision table and the cause (no value of a field); ``context`` is set exactly when the session
    serves an access group (rows 2 to 4), ``strict``: that group counts as restricted."""

    kind: Literal["off", "profile", "group"]
    reason: str
    context: AccessContext | None = None
    fields: GroupFields | None = None
    strict: bool = False


# -- the host surface ------------------------------------------------------------------------------


def access_supported() -> bool:
    """V8b: the host has the core's access-group fields and hook, read on the public class
    ``hermes_cli.plugins.PluginContext``. A memory provider's ``ctx`` is a collector that answers
    every ``register_*`` call, so the instance it hands over says nothing."""
    try:
        from hermes_cli.plugins import PluginContext
    except Exception:
        return False
    return callable(getattr(PluginContext, "register_access_fields", None))


def current_access() -> AccessContext | None:
    """V6a: the access group serving the current turn, through the published
    ``gateway.access_groups.current_access``, with this plugin's namespace only (a deep copy).

    ``None`` when the host lacks it, outside a turn, for a server that is not governed, or when the
    call fails (the core passes ``initialize`` no group then either). The module is looked up in
    ``sys.modules``, not imported: only a loaded module can have bound a turn's group (the core
    imports it for every agent build and every governed turn), a process that never loaded it pays
    nothing, and a Hermes without access groups has none (the core reads ``gateway.run`` the same
    way, ``gateway/access_groups.py`` ``_live_runner``)."""
    module = sys.modules.get("gateway.access_groups")
    reader = getattr(module, "current_access", None) if module is not None else None
    if not callable(reader):
        return None
    try:
        access = reader()
    except Exception:
        logger.debug("ctx_checkpoint: the access group of this turn is unreadable", exc_info=True)
        return None
    if access is None:
        return None
    try:
        fields_for = getattr(access, "fields_for", None)
        mine = fields_for(NAMESPACE) if callable(fields_for) else (getattr(access, "fields", None) or {}).get(NAMESPACE)
        restricted = getattr(access, "restricted", None)
        profile = getattr(access, "profile", None)
        return AccessContext(
            platform=str(access.platform),
            scope_id=str(access.scope_id),
            group=str(access.group),
            profile=str(profile) if profile else None,
            restricted=restricted if isinstance(restricted, bool) else None,
            admin=getattr(access, "admin", False) is True,
            fields=_frozen_copy(mine),
        )
    except Exception:
        logger.debug("ctx_checkpoint: the access group of this turn has an unknown form", exc_info=True)
        return None


def session_parent_platform() -> str | None:
    """The platform of the session a fork was built in: ``HERMES_SESSION_PLATFORM`` through the
    published ``gateway.session_context.get_session_env``, and only when the name is not in
    ``os.environ`` (else ``get_session_env`` answers with the process value, which says nothing about
    the session); ``None`` when unknown. The ``parent_platform`` of ``decide``."""
    if "HERMES_SESSION_PLATFORM" in os.environ:
        return None
    try:
        from gateway.session_context import get_session_env

        value = get_session_env("HERMES_SESSION_PLATFORM", "")
    except Exception:
        return None
    value = str(value or "").strip().lower()
    return value or None


def fork_parent_platform(init_kwargs: Mapping[str, Any]) -> str | None:
    """The platform of the session a fork was built in, the ``parent_platform`` of ``decide``: the
    session variable (``session_parent_platform``, bound in gateway sessions); else, for a fork, the
    agent whose turn builds it (Hermes binds it per turn, ``agent.subagent_lifecycle``, a published
    module; the tool executor copies the context into the tool's thread), and only when that agent's
    ``session_id`` is the fork's ``parent_session_id``: a CLI or TUI session binds no session variable.
    ``None`` when unknown; nothing here is read from ``os.environ``."""
    known = session_parent_platform()
    if known is not None or not isinstance(init_kwargs, Mapping) or not _fork(init_kwargs):
        return known
    wanted = init_kwargs.get("parent_session_id")
    if not isinstance(wanted, str) or not wanted:
        return None
    try:
        from agent.subagent_lifecycle import get_active_subagent_parent

        parent = get_active_subagent_parent()
    except Exception:
        return None
    if parent is None or getattr(parent, "session_id", None) != wanted:
        return None
    platform = getattr(parent, "platform", None)
    platform = platform.strip().lower() if isinstance(platform, str) else ""
    return platform or None


def context_from_init(init_kwargs: Mapping[str, Any]) -> AccessContext | None:
    """The access group ``initialize`` was told about (``platform``, ``scope_id``, ``access_group``,
    ``access_group_restricted``, ``access_fields``, ``agent_identity``); ``None`` without
    ``access_group``. A restriction that did not arrive as a bool is unknown (``None``); fields that
    are no mapping are none (``decide`` refuses them before)."""
    init = init_kwargs if isinstance(init_kwargs, Mapping) else {}
    group = init.get("access_group")
    if not isinstance(group, str) or not group:
        return None
    restricted = init.get("access_group_restricted")
    scope_id = init.get("scope_id")
    identity = init.get("agent_identity")
    return AccessContext(
        platform=str(init.get("platform") or ""),
        scope_id=str(scope_id) if scope_id is not None else "",
        group=group,
        profile=identity if isinstance(identity, str) and identity else None,
        restricted=restricted if isinstance(restricted, bool) else None,
        fields=_frozen_copy(init.get("access_fields")),
    )


def _frozen_copy(raw: Any) -> Mapping[str, Any]:
    return MappingProxyType(copy.deepcopy(dict(raw))) if isinstance(raw, Mapping) else MappingProxyType({})


# -- strictness and the fields -----------------------------------------------------------------------


def is_strict(context: AccessContext | None, *, restricted_profile: bool | None, markers: Markers) -> bool:
    """The one definition of "restricted" (design 02 §3.3): the group's ``restricted`` when it is
    known; else restricted unless the profile is known not to be restricted (``restricted_profile``
    exactly ``False``) and the marker ``restricted_seen`` is not set. In the hook (no profile
    knowledge, ``restricted_profile=None``) an unknown restriction is restricted."""
    if context is not None and isinstance(context.restricted, bool):
        return context.restricted
    return restricted_profile is not False or markers.restricted_seen


def parse_fields(raw: Mapping[str, Any], *, scope_id: str, strict: bool) -> GroupFields | FieldError:
    """The group's fields with their forms checked before any secret is read or request sent (design
    02 §3.1): ``key`` and ``base_url`` name ctx variables (restricted: ``CTX_KEY_<scope_id>_...``),
    scopes match ``<slug>:<name>`` without repeats, bounds hold, and an unknown field fails; with
    ``strict`` the rules of E1 (``key``, ``tenant``, ``read``, ``write`` set, ``write`` not in
    ``read``, every scope in ``tenant``). The first broken field in schema order is named, never its
    value. The ``https`` of ``base_url``'s value is ``valid_base_url``'s, once the variable is read."""
    if not isinstance(raw, Mapping):
        return FieldError("*", "the fields are not a mapping")
    for name in raw:
        if name not in SCHEMA:
            return FieldError(str(name), "unknown field")
    values: dict[str, Any] = {}
    for name in SCHEMA:
        checked = _FIELD_CHECKS[name](raw.get(name), scope_id=scope_id, strict=strict)
        if isinstance(checked, FieldError):
            return checked
        values[name] = checked
    if strict:
        problem = _strict_problem(values)
        if problem is not None:
            return problem
    write = values["write"]
    return GroupFields(
        key=values["key"],
        base_url=values["base_url"],
        tenant=values["tenant"],
        read=values["read"],
        write=write,
        store="" if strict else (values["store"] or write),
        recall=values["recall"],
        capture=values["capture"],
        base_blocks=values["base_blocks"],
        base_max_chars=values["base_max_chars"],
        base_rev=values["base_rev"],
        enabled=values["enabled"],
    )


def _strict_problem(values: Mapping[str, Any]) -> FieldError | None:
    """E1 on the parsed forms: what a restricted group must set, and that its scopes stay apart."""
    for name in ("key", "tenant", "read", "write"):
        if not values[name]:
            return FieldError(name, "required for restricted groups")
    tenant = values["tenant"]
    for name, scopes in (("read", values["read"]), ("write", (values["write"],))):
        if any(scope.split(":", 1)[0] != tenant for scope in scopes):
            return FieldError(name, "a scope outside the group's tenant")
    if values["write"] in values["read"]:
        return FieldError("write", "must not be one of 'read' for restricted groups")
    return None


def _check_key(value: Any, *, scope_id: str, strict: bool) -> str | FieldError:
    if value is None:
        return ""
    if not isinstance(value, str) or not ENV_NAME_PATTERN.match(value) or not _KEY_NAME.match(value):
        return FieldError("key", "not a ctx key variable (CTX_KEY, CTX_API_KEY or CTX_KEY_<...>)")
    if strict:
        prefix = restricted_key_prefix(scope_id)
        if prefix is None:
            return FieldError("key", "the server id cannot be part of a variable name")
        if not value.startswith(prefix) or len(value) == len(prefix):
            return FieldError("key", "restricted groups name CTX_KEY_<server id>_<...> of their own server")
    return value


def restricted_key_prefix(scope_id: str) -> str | None:
    """``CTX_KEY_<SERVER>_``: how a restricted group's key variable starts (rule E1; E7 reads other
    servers' keys by the same form). ``None`` when the server id is not letters and digits only."""
    part = str(scope_id or "").upper()
    return f"CTX_KEY_{part}_" if _SERVER_PART.match(part) else None


def _check_base_url(value: Any, **_: Any) -> str | FieldError:
    if value is None:
        return ""
    if not isinstance(value, str) or not ENV_NAME_PATTERN.match(value) or not _BASE_URL_NAME.match(value):
        return FieldError("base_url", "not a ctx URL variable (CTX_BASE_URL or CTX_BASE_URL_<...>)")
    return value


def valid_base_url(url: str) -> bool:
    """A group's ctx server URL (the value ``base_url`` names): ``https`` with a host, without
    credentials, whitespace, query or fragment. Checked after reading the variable, before the key is
    read or a request is sent."""
    if not isinstance(url, str) or not url or url != url.strip() or any(ch.isspace() for ch in url):
        return False
    try:
        parts = urlsplit(url)
        port_ok = parts.port is None or parts.port > 0
    except ValueError:
        return False
    return (
        parts.scheme == "https"
        and bool(parts.hostname)
        and port_ok
        and parts.username is None
        and parts.password is None
        and not parts.query
        and not parts.fragment
    )


def _check_tenant(value: Any, **_: Any) -> str | FieldError:
    if value is None:
        return ""
    if not isinstance(value, str) or not SLUG_PATTERN.match(value):
        return FieldError("tenant", "not a tenant slug")
    return value


def _check_read(value: Any, **_: Any) -> tuple[str, ...] | FieldError:
    if value is None:
        return ()
    if not isinstance(value, (list, tuple)) or not value or len(value) > READ_MAX:
        return FieldError("read", f"a list of 1 to {READ_MAX} ctx scopes <slug>:<name>")
    if not all(isinstance(scope, str) and SCOPE_PATTERN.match(scope) for scope in value):
        return FieldError("read", f"a list of 1 to {READ_MAX} ctx scopes <slug>:<name>")
    if len(set(value)) != len(value):
        return FieldError("read", "a scope is named twice")
    return tuple(value)


def _check_scope(name: str) -> Any:
    def check(value: Any, **_: Any) -> str | FieldError:
        if value is None:
            return ""
        if not isinstance(value, str) or not SCOPE_PATTERN.match(value):
            return FieldError(name, "not a ctx scope <slug>:<name>")
        return value

    return check


def _check_bool(name: str) -> Any:
    def check(value: Any, **_: Any) -> bool | None | FieldError:
        if value is None or isinstance(value, bool):
            return value
        return FieldError(name, "expected true or false")

    return check


def _check_base_blocks(value: Any, **_: Any) -> tuple[str, ...] | FieldError:
    if value is None:
        return ()
    if not isinstance(value, (list, tuple)) or len(value) > BASE_BLOCKS_MAX:
        return FieldError("base_blocks", f"a list of up to {BASE_BLOCKS_MAX} block ids")
    if not all(isinstance(item, str) and _BLOCK_ID.match(item) for item in value):
        return FieldError("base_blocks", f"a list of up to {BASE_BLOCKS_MAX} block ids")
    if len(set(value)) != len(value):
        return FieldError("base_blocks", "a block id is named twice")
    return tuple(value)


def _check_base_max_chars(value: Any, **_: Any) -> int | FieldError:
    if value is None:
        return BASE_MAX_CHARS_DEFAULT
    low, high = BASE_MAX_CHARS_RANGE
    if not isinstance(value, int) or isinstance(value, bool) or not low <= value <= high:
        return FieldError("base_max_chars", f"a whole number from {low} to {high}")
    return value


def _check_base_rev(value: Any, **_: Any) -> int | FieldError:
    if value is None:
        return 0
    if not isinstance(value, int) or isinstance(value, bool) or value < 0:
        return FieldError("base_rev", "a whole number from 0")
    return value


def _check_enabled(value: Any, **_: Any) -> bool | FieldError:
    if value is None:
        return True
    if isinstance(value, bool):
        return value
    return FieldError("enabled", "expected true or false")


_FIELD_CHECKS: Mapping[str, Any] = MappingProxyType(
    {
        "key": _check_key,
        "base_url": _check_base_url,
        "tenant": _check_tenant,
        "read": _check_read,
        "write": _check_scope("write"),
        "store": _check_scope("store"),
        "recall": _check_bool("recall"),
        "capture": _check_bool("capture"),
        "base_blocks": _check_base_blocks,
        "base_max_chars": _check_base_max_chars,
        "base_rev": _check_base_rev,
        "enabled": _check_enabled,
    }
)


# -- the profile's settings and E7 inputs ------------------------------------------------------------


def _same_home(home: str) -> bool:
    try:
        from hermes_constants import get_hermes_home

        return os.path.realpath(str(home)) == os.path.realpath(str(get_hermes_home()))
    except Exception:
        return False


def _profile_config(hermes_home: str) -> Mapping[str, Any] | None:
    """The profile's config.yaml as Hermes reads it; ``None`` when it cannot be read or parsed. The
    home that is the current one (``initialize``, the hook in the serving profile's scope) goes
    through ``load_config_readonly`` (Hermes' behavioral read: cached on the file signature, its
    last good copy while an edit breaks the file); another home (operator tools) is read once with
    ``read_user_config_raw``. A missing file is an empty config."""
    try:
        from hermes_cli import config as hermes_config

        if _same_home(hermes_home):
            data = hermes_config.load_config_readonly()
        else:
            data = hermes_config.read_user_config_raw(Path(hermes_home) / "config.yaml")
    except FileNotFoundError:
        return {}
    except Exception:
        logger.debug("ctx_checkpoint: config.yaml of %s is unreadable", hermes_home, exc_info=True)
        return None
    if not isinstance(data, Mapping) or getattr(data, "read_error", None) is not None:
        return None
    return data


def _plugin_section(config: Mapping[str, Any]) -> Mapping[str, Any] | None:
    """``memory.ctx_checkpoint``; ``{}`` when not written, ``None`` when it (or ``memory``) has
    another form than a mapping."""
    memory = config.get("memory")
    if memory is None:
        return {}
    if not isinstance(memory, Mapping):
        return None
    section = memory.get(NAMESPACE)
    if section is None:
        return {}
    return section if isinstance(section, Mapping) else None


def _warn_once(key: str, shown: str, text: str) -> None:
    if (key, shown) in _WARNED:
        return
    if len(_WARNED) < _WARNED_MAX:
        _WARNED.add((key, shown))
    logger.warning(text)


def _mode(section: Mapping[str, Any], key: str, allowed: tuple[str, ...]) -> str:
    """A mode setting; YAML 1.1 reads a bare ``off`` as ``false``. Anything else unknown is ``off``
    (the strict mode), named once in a WARNING."""
    if key not in section or section[key] is None:
        return str(SETTINGS_DEFAULTS[key])
    value = section[key]
    if value is False:
        return "off"
    text = value.strip().lower() if isinstance(value, str) else ""
    if text in allowed:
        return text
    _warn_once(
        key,
        repr(value)[:40],
        f"ctx_checkpoint: memory.{NAMESPACE}.{key} is not one of {', '.join(allowed)}; it counts as off",
    )
    return "off"


def _restricted_allow(section: Mapping[str, Any]) -> tuple[str, ...]:
    value = section.get("restricted_allow")
    if value is None:
        return ()
    if not isinstance(value, (list, tuple)):
        _warn_once(
            "restricted_allow",
            type(value).__name__,
            f"ctx_checkpoint: memory.{NAMESPACE}.restricted_allow is not a list; restricted groups get"
            " neither recall nor capture",
        )
        return ()
    items = {str(item).strip().lower() for item in value if isinstance(item, str)}
    return tuple(item for item in RESTRICTED_ALLOW_ITEMS if item in items)


def _bounded_int(section: Mapping[str, Any], key: str) -> int:
    low, high = _SETTINGS_BOUNDS[key]
    value = section.get(key)
    if isinstance(value, bool) or not isinstance(value, (int, float)) or value != value:
        return int(SETTINGS_DEFAULTS[key])
    return int(max(low, min(high, value)))


def load_settings(hermes_home: str) -> Mapping[str, Any]:
    """``memory.ctx_checkpoint.*`` of this axis from the home's config.yaml only (``ctx.json`` and
    the Settings → Plugins form never set them). Bounded: numbers are clamped to their range (a
    non-number is the default), an unknown mode is ``off``, ``restricted_allow`` keeps only
    ``recall``/``capture``. A config.yaml that cannot be read, or a ``memory``/``memory.ctx_checkpoint``
    that is no mapping, gives the strict settings (no session without an access group keeps the
    profile's connection)."""
    config = _profile_config(hermes_home)
    section = _plugin_section(config) if config is not None else None
    if section is None:
        return _UNREADABLE_SETTINGS
    settings: dict[str, Any] = {
        "ungoverned": _mode(section, "ungoverned", UNGOVERNED_MODES),
        "governed_unbound": _mode(section, "governed_unbound", GOVERNED_UNBOUND_MODES),
        "restricted_allow": _restricted_allow(section),
    }
    for key in _SETTINGS_BOUNDS:
        settings[key] = _bounded_int(section, key)
    return MappingProxyType(settings)


def _platform_toolsets(config: Mapping[str, Any], platform: str) -> tuple[str, ...] | None:
    """``platform_toolsets.<platform>`` as saved (a list, or the ``"[...]"`` text older Hermes wrote,
    as ``hermes_cli.toolset_validation`` reads it); ``None`` when it is no saved list."""
    saved = config.get("platform_toolsets")
    value = saved.get(platform) if isinstance(saved, Mapping) else None
    if isinstance(value, str) and value.strip().startswith("["):
        try:
            value = ast.literal_eval(value.strip())
        except (ValueError, SyntaxError):
            return None
    if not isinstance(value, (list, tuple)):
        return None
    return tuple(str(item) for item in value)


def e7_inputs(hermes_home: str, platform: str) -> tuple[tuple[str, ...], tuple[str, ...]] | None:
    """What rule E7 judges, read without network from the profile at *hermes_home*: the variable
    NAMES in its ``.env`` (values are dropped at once; through Hermes' one ``.env`` tokenizer
    ``agent.secret_scope.load_env_file``) and the toolset list ``platform_toolsets.<platform>`` of its
    config.yaml, exactly as configured. ``None`` when the config or the ``.env`` cannot be read
    (``load_env_file`` answers an unreadable file with no names) or the config names no list for the
    platform, which fails E7 (the one reader P-C, P-D and P-E share). No ``.env`` is no names."""
    config = _profile_config(hermes_home)
    if config is None:
        return None
    toolsets = _platform_toolsets(config, str(platform or ""))
    if toolsets is None:
        return None
    env_path = Path(hermes_home) / ".env"
    try:
        with env_path.open("rb"):
            pass
    except FileNotFoundError:
        return (), toolsets
    except OSError:
        logger.debug("ctx_checkpoint: the .env of %s is unreadable", hermes_home, exc_info=True)
        return None
    try:
        from agent.secret_scope import load_env_file

        names = tuple(load_env_file(env_path))
    except Exception:
        logger.debug("ctx_checkpoint: the .env of %s is unreadable", hermes_home, exc_info=True)
        return None
    return names, toolsets


# -- markers -----------------------------------------------------------------------------------------


def _markers_path(hermes_home: str) -> Path:
    return Path(hermes_home) / MARKERS_FILE


def read_markers(hermes_home: str) -> Markers:
    """The markers of ``<home>/ctx_state/access-mode.json``. A missing file is no marker; a file that
    cannot be read, does not parse, or holds anything but ``false`` for a marker counts as that
    marker set (a file that cannot be read: :data:`_UNREADABLE_MARKERS`)."""
    found, data = _markers_data(hermes_home)
    if not found:
        return Markers()
    if data is _UNREADABLE:
        return _UNREADABLE_MARKERS
    if not isinstance(data, dict):
        return Markers(restricted_seen=True, governed_seen=True)
    return Markers(
        restricted_seen=data.get("restricted_seen") is not False,
        governed_seen=data.get("governed_seen") is not False,
    )


def _markers_on_disk(hermes_home: str) -> Markers:
    """The markers the file holds explicitly: a marker is set only where the file is a JSON object with
    ``true`` for it. A missing, unreadable or unparsable file, or any other value, holds none."""
    found, data = _markers_data(hermes_home)
    if not found or not isinstance(data, dict):
        return Markers()
    return Markers(
        restricted_seen=data.get("restricted_seen") is True,
        governed_seen=data.get("governed_seen") is True,
    )


_UNREADABLE = object()
# What ``read_markers`` gives for a file it cannot read (an I/O failure): both markers set for every
# decision, and this one object, so a writer tells it from a file that holds both and writes nothing
# from it (``_raise_markers``, ``reset_markers``).
_UNREADABLE_MARKERS = Markers(restricted_seen=True, governed_seen=True)


def _markers_data(hermes_home: str) -> tuple[bool, Any]:
    """(whether the marker file exists, its parsed JSON); a file that cannot be read (``ctx_state`` no
    directory, no permission, an I/O error) or parsed, or is too large, exists with data that is no
    object."""
    path = _markers_path(hermes_home)
    try:
        with path.open("rb") as handle:
            raw = handle.read(_MARKERS_MAX_BYTES + 1)
    except FileNotFoundError:
        return False, None
    except OSError:
        return True, _UNREADABLE
    try:
        return True, json.loads(raw.decode("utf-8")) if len(raw) <= _MARKERS_MAX_BYTES else None
    except (UnicodeDecodeError, ValueError):
        return True, None


@contextmanager
def _markers_lock(directory: Path, wait_s: float | None = None) -> Iterator[None]:
    """Serialize the markers' read-modify-write across threads and processes (a lost update would
    lower a marker another writer raised). Raises ``OSError`` when the lock cannot be held within
    the wait (``wait_s``, default ``_MARKERS_LOCK_WAIT_S``; the process's and the file's lock
    together): nothing writes the markers unserialized."""
    deadline = time.monotonic() + (_MARKERS_LOCK_WAIT_S if wait_s is None else max(wait_s, 0.0))
    if not _PROCESS_MARKERS_LOCK.acquire(timeout=max(deadline - time.monotonic(), 0.0)):
        raise OSError("the access-group marker lock is busy")
    try:
        if fcntl is None:
            yield
            return
        directory.mkdir(parents=True, exist_ok=True)
        fd = os.open(str(directory / _MARKERS_LOCK_FILE), os.O_RDWR | os.O_CREAT, 0o600)
        try:
            while True:
                try:
                    fcntl.flock(fd, fcntl.LOCK_EX | fcntl.LOCK_NB)
                    break
                except BlockingIOError:
                    if time.monotonic() >= deadline:
                        raise OSError("the access-group marker lock is busy") from None
                    time.sleep(0.01)
            yield
        finally:
            os.close(fd)  # releases the lock
    finally:
        _PROCESS_MARKERS_LOCK.release()


def _write_markers(path: Path, markers: Markers) -> None:
    state = {
        "restricted_seen": markers.restricted_seen,
        "governed_seen": markers.governed_seen,
        "since": datetime.now(timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ"),
    }
    path.parent.mkdir(parents=True, exist_ok=True)
    fd, tmp = tempfile.mkstemp(prefix=".access-mode-", dir=str(path.parent))
    try:
        with os.fdopen(fd, "w", encoding="utf-8") as handle:
            json.dump(state, handle)
        os.chmod(tmp, 0o600)
        os.replace(tmp, path)
    except Exception:
        try:
            os.unlink(tmp)
        except OSError:
            pass
        raise


def _marker_flags(flags: Mapping[str, bool]) -> dict[str, bool]:
    unknown = set(flags) - {"restricted_seen", "governed_seen"}
    if unknown:
        raise ValueError(f"unknown marker: {', '.join(sorted(unknown))}")
    return {name: value is True for name, value in flags.items()}


def raise_markers(hermes_home: str, **flags: bool) -> None:
    """Set the named markers (``restricted_seen=True``, ``governed_seen=True``), only from false to
    true, atomically, and only when one changes; ``False`` never lowers one (only ``access
    reset-marker`` does). A marker that cannot be written (or whose lock cannot be held) is a
    WARNING, never an exception; a session of a governed group is served only once the markers it
    raises read back as on disk (``markers_held``) — the provider leaves it ``off`` otherwise and the
    base-block hook gives no text, and the next build tries again."""
    _raise_markers(hermes_home, {name for name, value in _marker_flags(flags).items() if value}, None)


def _raise_markers(hermes_home: str, wanted: set[str], wait_s: float | None) -> None:
    """``raise_markers`` for the marker names ``wanted``, waiting at most ``wait_s`` for their lock
    (``_markers_lock``). A marker counts as raised only where the file holds it explicitly
    (``_markers_on_disk``); the file written keeps every marker a decision reads as set
    (``read_markers``), now explicitly. A file that cannot be read is left as it is: what it holds is
    unknown, and a marker written from the error would stay set (only ``reset_markers`` lowers one);
    nothing is on disk for the read-back then, and the session waits for a later build."""
    if not wanted or all(getattr(_markers_on_disk(hermes_home), name) for name in wanted):
        return  # markers only rise: one already on disk needs no lock and no write
    path = _markers_path(hermes_home)
    try:
        with _markers_lock(path.parent, wait_s):
            if all(getattr(_markers_on_disk(hermes_home), name) for name in wanted):
                return  # another writer raised them meanwhile
            current = read_markers(hermes_home)
            if current is _UNREADABLE_MARKERS:
                logger.warning("ctx_checkpoint: the access-group marker file %s could not be read; left as it is", path)
                return
            _write_markers(
                path,
                Markers(
                    restricted_seen=current.restricted_seen or "restricted_seen" in wanted,
                    governed_seen=current.governed_seen or "governed_seen" in wanted,
                ),
            )
    except Exception:
        logger.warning("ctx_checkpoint: the access-group marker file %s could not be written", path, exc_info=True)


def markers_held(hermes_home: str, needed: Mapping[str, bool], *, wait_s: float | None = None) -> bool:
    """Whether a session of an access group may be served: the markers it raises (``needed``, from
    ``seen_markers``) are raised (``raise_markers``, waiting at most ``wait_s`` for their lock) and then
    read back from disk; a raise another process made meanwhile counts. The one rule of the provider's
    ``initialize`` and the base-block hook. Unlike ``read_markers``, only an explicit ``true`` in the file
    holds a marker here (``markers_on_disk``): a file that cannot be read, does not parse or names no
    ``true`` for it is no proof that a later reader (another plugin version, the path readable again,
    the file repaired by hand) finds it set."""
    wanted = {name for name, value in _marker_flags(needed).items() if value}
    if not wanted:
        return True
    _raise_markers(hermes_home, wanted, wait_s)
    return markers_on_disk(hermes_home, needed)


def markers_on_disk(hermes_home: str, needed: Mapping[str, bool]) -> bool:
    """Whether every marker ``needed`` names (from ``seen_markers``) is an explicit ``true`` in the
    marker file now; read only, no lock, nothing raised."""
    on_disk = _markers_on_disk(hermes_home)
    return all(getattr(on_disk, name) for name, value in _marker_flags(needed).items() if value)


def reset_markers(hermes_home: str, *, restricted: bool = False, governed: bool = False) -> None:
    """Lower the named markers (``access reset-marker``, the only way down), atomically; the other
    marker stays as read (a file that does not parse counts as both set). File: ``MARKERS_FILE`` under
    the home, JSON ``{"restricted_seen": bool, "governed_seen": bool, "since": "<ISO 8601 UTC of the
    last change>"}``. Raises ``OSError`` when the file cannot be read (the other marker is unknown: it
    is not written from the error), cannot be written or its lock cannot be held (an operator command)."""
    if not (restricted or governed):
        return
    path = _markers_path(hermes_home)
    with _markers_lock(path.parent):
        current = read_markers(hermes_home)
        if current is _UNREADABLE_MARKERS:
            raise OSError(f"the access-group marker file {path} cannot be read")
        _write_markers(
            path,
            Markers(
                restricted_seen=current.restricted_seen and not restricted,
                governed_seen=current.governed_seen and not governed,
            ),
        )


def seen_markers(init_kwargs: Mapping[str, Any], decision: Decision) -> dict[str, bool]:
    """The markers an agent build raises (``markers_held(home, seen_markers(init, decision))``,
    design 02 §4.2 below the table): ``governed_seen`` for every session that serves an access group
    (rows 2 to 4), ``restricted_seen`` for ``restricted_profile: true`` and for every session of a
    restricted group, bound or not. Nothing here ever lowers a marker."""
    flags: dict[str, bool] = {}
    if decision.context is not None:
        flags["governed_seen"] = True
    if init_kwargs.get("restricted_profile") is True or (decision.context is not None and decision.strict):
        flags["restricted_seen"] = True
    return flags


# -- the decision ------------------------------------------------------------------------------------


def _fork(init: Mapping[str, Any]) -> bool:
    return init.get("agent_context") == "subagent" or init.get("platform") == "subagent"


def _session_platform(init: Mapping[str, Any], parent_platform: str | None) -> str | None:
    """The platform the session is used on: a fork's parent session's (unknown: ``None``); else the one
    the gateway bound for the turn (``parent_platform`` carries it for every session), before the one
    ``initialize`` names: Hermes builds some agents of a messaging turn without a platform and passes
    ``cli`` for them (the gateway's hygiene agent)."""
    platform = parent_platform if _fork(init) else (parent_platform or init.get("platform"))
    return platform.strip().lower() if isinstance(platform, str) and platform.strip() else None


def _local(init: Mapping[str, Any], parent_platform: str | None) -> bool:
    """A local, interactive session: a primary (or its memory flush) on a local platform, or a fork of
    one. Cron and unknown agent contexts are not."""
    agent_context = init.get("agent_context") or "primary"
    if agent_context not in ("primary", "flush", "subagent"):
        return False
    return _session_platform(init, parent_platform) in LOCAL_PLATFORMS


def _messaging(init: Mapping[str, Any], parent_platform: str | None) -> bool:
    platform = _session_platform(init, parent_platform)
    return platform is None or platform not in LOCAL_PLATFORMS | NON_MESSAGING_PLATFORMS


def _ungoverned(
    init: Mapping[str, Any], parent_platform: str | None, settings: Mapping[str, Any], markers: Markers, row: int
) -> Decision:
    mode = settings.get("ungoverned")
    if mode == "auto":
        if not markers.governed_seen:
            return Decision("profile", f"row {row}: ungoverned auto, the profile saw no governed session")
        mode = "local"
    if mode == "profile":
        return Decision("profile", f"row {row}: ungoverned profile")
    if mode == "local":
        if _local(init, parent_platform):
            return Decision("profile", f"row {row}: ungoverned local, a local session")
        return Decision("off", f"row {row}: ungoverned local, not a local session")
    return Decision("off", f"row {row}: ungoverned off")


def _governed_unbound(
    context: AccessContext, settings: Mapping[str, Any], open_profile: bool, row: int, why: str
) -> Decision:
    """A governed group that binds nothing of its own: ``governed_unbound``. The profile's connection
    only where the profile is known to serve no restricted group (``restricted_profile`` exactly
    false, no ``restricted_seen``): there the core's promise holds that a provider in a restricted
    profile reads and writes nothing without the group's own fields (V6)."""
    if settings.get("governed_unbound") == "profile" and open_profile:
        return Decision("profile", f"row {row}: {why}; governed_unbound profile", context=context)
    if settings.get("governed_unbound") == "profile":
        return Decision("off", f"row {row}: {why}; a restricted group runs in this profile", context=context)
    return Decision("off", f"row {row}: {why}; governed_unbound off", context=context)


def _group(context: AccessContext, strict: bool, settings: Mapping[str, Any], open_profile: bool, row: int) -> Decision:
    """Rows 2 and 3 (and 4 through them) for the group in *context*."""
    raw = context.fields
    if not raw:
        if strict:
            return Decision("off", f"row {row}: restricted group without fields", context=context, strict=True)
        return _governed_unbound(context, settings, open_profile, row, "group without fields")
    if raw.get("enabled") is False:
        return Decision("off", f"row {row}: enabled is false", context=context, strict=strict)
    parsed = parse_fields(raw, scope_id=context.scope_id, strict=strict)
    if isinstance(parsed, FieldError):
        return Decision("off", f"row {row}: field {parsed.field}: {parsed.reason}", context=context, strict=strict)
    if not parsed.key:  # restricted groups never get here: E1 needs the key
        return _governed_unbound(context, settings, open_profile, row, "group without a key")
    return Decision("group", f"row {row}: group binding", context=context, fields=parsed, strict=strict)


def _with_group_platform(
    context: AccessContext, current: AccessContext | None, parent_platform: str | None, init: Mapping[str, Any]
) -> AccessContext:
    """The access kwargs name no platform: ``initialize``'s is the agent's (a ``delegate_task`` child
    has ``subagent``). The group's platform is the turn's when ``current`` is the same group, else a
    fork's parent session's (``""`` when unknown: no label of a server matches it)."""
    if current is not None and (current.scope_id, current.group) == (context.scope_id, context.group):
        return replace(context, platform=current.platform)
    if _fork(init):
        return replace(context, platform=parent_platform or "")
    return context


def _home_profiles(init: Mapping[str, Any]) -> set[str]:
    names = {derive_profile_name(str(init.get("hermes_home") or ""))}
    identity = init.get("agent_identity")
    if isinstance(identity, str) and identity:
        names.add(identity)
    return names


def _flag(init: Mapping[str, Any], key: str) -> bool | None:
    value = init.get(key)
    return value if isinstance(value, bool) else None


def _access_kwargs_passed(init: Mapping[str, Any]) -> bool:
    """The core passes ``access_group`` and ``restricted_profile`` to every ``initialize`` (V5)."""
    return "access_group" in init and "restricted_profile" in init


def decide(
    init_kwargs: Mapping[str, Any],
    current: AccessContext | None,
    parent_platform: str | None,
    settings: Mapping[str, Any],
    markers: Markers,
    v8: bool,
) -> Decision:
    """The decision table of design 02 §4.2 (first matching row): pure, no network, no files, no
    secret. ``current``: ``current_access()`` at the build; ``parent_platform``: the session platform
    bound in the build's context (``fork_parent_platform(init_kwargs)``: for a fork its parent's, for any
    other session its own, which comes before the ``platform`` of ``initialize``); ``settings``:
    ``load_settings`` (an unknown mode decides as ``off``); ``markers``: ``read_markers``; ``v8``:
    ``access_supported()``. ``governed_unbound: profile`` opens the profile's connection only in a
    profile known to serve no restricted group (``restricted_profile`` false, no ``restricted_seen``).

    1. no access-group fields on the host: ``restricted_seen`` or ``restricted_profile`` true ⇒
       off; a named group binds nothing (restricted off, else ``governed_unbound``); else
       ``ungoverned``;
    2. ``access_group`` with fields: the group binding (``enabled: false``, a broken field ⇒ off;
       no ``key``: restricted off, else ``governed_unbound``); fields that are no mapping ⇒ off;
    3. ``access_group`` without fields: restricted ⇒ off, else ``governed_unbound``;
    4. no ``access_group`` but a turn's group (``current``) of this home's profile (or of none) ⇒ as
       rows 2 and 3 with its fields; of another profile ⇒ off;
    5. ``restricted_profile`` true ⇒ off;  6. ``restricted_seen`` ⇒ off;
    7. a session on a messaging platform (a fork: its parent's; unknown counts as messaging) in a
       profile with ``governed_seen``, or on a host that registers fields but passes no access
       kwargs ⇒ off; an ``access_group`` of ``None`` is no proof the server is not governed (the
       core passes none when it cannot read the turn's group);
    8. ``ungoverned``: ``profile``; ``local`` (local platforms, forks of local sessions); ``off``;
       ``auto`` = ``profile`` until ``governed_seen``, then ``local``.

    The context of rows 2 to 4 carries the group's platform (the turn's, or a fork's parent's).
    Which markers the build raises: ``seen_markers``."""
    init: Mapping[str, Any] = init_kwargs if isinstance(init_kwargs, Mapping) else {}
    restricted_profile = _flag(init, "restricted_profile")
    open_profile = restricted_profile is False and not markers.restricted_seen
    group = init.get("access_group")
    has_group = group is not None and group != ""
    if not v8:
        # No fields on this host, so no group binding. A host that still names a group or a restricted
        # profile (access kwargs without the field registry) gets nothing more than rows 3 and 5 give.
        if markers.restricted_seen:
            return Decision("off", "row 1: a restricted group ran in this profile, the host has no access groups")
        if restricted_profile is True:
            return Decision("off", "row 1: a restricted group runs in this profile, the host has no fields")
        if has_group:
            context = context_from_init(init) if isinstance(group, str) else None
            if context is None:
                return Decision("off", "row 1: the access kwargs have an unknown form", strict=True)
            context = _with_group_platform(context, current, parent_platform, init)
            strict = is_strict(context, restricted_profile=restricted_profile, markers=markers)
            return _group(replace(context, fields=MappingProxyType({})), strict, settings, open_profile, row=1)
        return _ungoverned(init, parent_platform, settings, markers, row=1)
    if has_group:
        if not isinstance(group, str) or (
            init.get("access_fields") is not None and not isinstance(init.get("access_fields"), Mapping)
        ):
            return Decision("off", "row 2: the access kwargs have an unknown form", strict=True)
        context = context_from_init(init)
        if context is None:  # unreachable: a non-empty str group always gives one
            return Decision("off", "row 2: the access kwargs have an unknown form", strict=True)
        context = _with_group_platform(context, current, parent_platform, init)
        strict = is_strict(context, restricted_profile=restricted_profile, markers=markers)
        return _group(context, strict, settings, open_profile, row=2 if context.fields else 3)
    if current is not None:
        strict = is_strict(current, restricted_profile=restricted_profile, markers=markers)
        if current.profile is not None and current.profile not in _home_profiles(init):
            return Decision("off", "row 4: the turn's group runs in another profile", context=current, strict=strict)
        return _group(current, strict, settings, open_profile, row=4)
    if restricted_profile is True:
        return Decision("off", "row 5: a restricted group runs in this profile")
    if markers.restricted_seen:
        return Decision("off", "row 6: a restricted group ran in this profile")
    if _messaging(init, parent_platform):
        if markers.governed_seen:
            return Decision("off", "row 7: a messaging session without its access group in a governed profile")
        if not _access_kwargs_passed(init):
            return Decision("off", "row 7: a messaging session on a host that passes no access kwargs")
    return _ungoverned(init, parent_platform, settings, markers, row=8)


__all__ = [
    "GOVERNED_UNBOUND_MODES",
    "HOOK_NAME",
    "LOCAL_PLATFORMS",
    "MARKERS_FILE",
    "NAMESPACE",
    "NON_MESSAGING_PLATFORMS",
    "RESTRICTED_ALLOW_ITEMS",
    "SCHEMA",
    "SETTINGS_DEFAULTS",
    "UNGOVERNED_MODES",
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
    "fork_parent_platform",
    "is_strict",
    "load_settings",
    "markers_held",
    "markers_on_disk",
    "parse_fields",
    "raise_markers",
    "read_markers",
    "reset_markers",
    "restricted_key_prefix",
    "seen_markers",
    "session_parent_platform",
    "valid_base_url",
]
