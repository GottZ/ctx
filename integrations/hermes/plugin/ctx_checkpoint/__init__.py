"""ctx_checkpoint — the ctx memory provider for Hermes.

One plugin, one provider name, one settings section (``memory.ctx_checkpoint`` in Hermes'
``config.yaml``), two layers:

* **Checkpoint** (always on): before every compaction the direct user/assistant transcript
  is archived into ctx as a head → manifest → parts chain — deterministically, with no LLM
  in the critical path — and the block IDs are handed to Hermes for the compaction
  summary. With ``compression.checkpoint_required`` the compaction is blocked until the
  checkpoint is durable (checkpoint API v2, negotiated against the loading host).
* **Memory features** (``memory: true``): recall before each turn, the agent tools
  ``ctx_query`` / ``ctx_store`` / ``ctx_search`` / ``ctx_get``, a mirror of Hermes'
  ``MEMORY.md`` / ``USER.md`` writes, fact extraction from the compacted turns with
  cross-compaction dedupe, per-segment session digests and the ``hermes ctx_checkpoint``
  CLI. The engine (``memory/``) was contributed by derLonius (W4-NERF) as
  hermes-ctx-plugin and is maintained here.

Transport: by default every call goes through Hermes' own MCP dispatch to the ctx server
configured in ``mcp_servers.<mcp_server>`` — the plugin holds no credentials. ``transport:
rest`` switches to the engine's REST client (``CTX_BASE_URL`` / ``CTX_KEY`` in the
profile's ``.env``), which enables the CLI's read/write commands. Recall is the semantic
``/api/query`` retrieval without the synthesis step on both transports (over MCP with ctx
v5.36.0 or newer; an older server gets the lexical ``search``).

Setup runs through Hermes' own surfaces, all built from the field table in
``config_schema.py``: Hermes Desktop's memory form (Settings → Memory) reads that file's
``CONFIG_SCHEMA`` and goes through ``read_config_fields()`` / ``write_config_fields()``; the web
dashboard's memory form reads ``get_config_schema()`` and writes through ``save_config()``;
``hermes memory setup ctx_checkpoint`` hands over to ``post_setup()``. The Settings → Plugins
section (``config_schema`` in ``plugin.yaml``) holds the keys the memory form does not carry.
Saving tests the connection (``memory/status.py``), every checkpoint leaves its outcome in
``ctx_state/``, and ``hermes memory status`` reports both. Compaction thresholds stay Hermes'
own; ``compression.checkpoint_required`` is written only on an explicit choice.
"""

from __future__ import annotations

import getpass
import hashlib
import inspect
import json
import logging
import time
from collections.abc import Callable
from pathlib import Path
from typing import Any

from .config_schema import FIELDS as _FORM_FIELDS
from .memory import access as _access
from .memory import base_blocks as _base_blocks
from .memory import checkpoint as _cp
from .memory import status as _st
from .memory.client import CtxApiError
from .memory.config import (
    UMBRELLA_KEY_MAP,
    overlay_from_umbrella,
    umbrella_memory_enabled,
    umbrella_section,
    umbrella_transport,
)
from .memory.mcp_client import McpClient, colliding_servers, collision_text, mcp_tool_name, server_name_error
from .memory.provider import CtxMemoryProvider

logger = logging.getLogger(__name__)

# -- Re-exports (test seams and the public names earlier versions had) -------------------
CtxCheckpointError = _cp.CtxCheckpointError
_redact_checkpoint_secrets = _cp._redact_checkpoint_secrets
# Host-side marker of the v3 contract: the helper in ``agent.conversation_compression``
# that collects tool evidence for the pre-compress memory handoff. Its presence (as a
# callable) is what distinguishes a real v3 host from one that merely bumped the constant.
HOST_V3_FEATURE = _cp.HOST_V3_FEATURE
_HOST_CONTRACT_MODULE = _cp._HOST_CONTRACT_MODULE
_HOST_FEATURE_MODULE = _cp._HOST_FEATURE_MODULE
_HOST_CONTRACT_CONSTANT = _cp._HOST_CONTRACT_CONSTANT
# Assumed host contract when the probe cannot decide: 2 is the conservative,
# gate-compatible answer (never claims the tool-evidence channel, accepted by a v1 gate).
_PROBE_FALLBACK_API = _cp._PROBE_FALLBACK_API


def _probe_host_checkpoint_api() -> int:
    """Checkpoint contract version of the loading host (engine probe with this module's names)."""
    return _cp._probe_host_checkpoint_api(
        _HOST_CONTRACT_MODULE, _HOST_FEATURE_MODULE, _HOST_CONTRACT_CONSTANT, HOST_V3_FEATURE, _PROBE_FALLBACK_API
    )


def _host_compaction_wait_s() -> float | None:
    """The loading host's wait for a compaction without progress (engine reader with this
    module's name; GottZ/ctx#299). None = no bound."""
    return _cp.host_compaction_wait_s(_HOST_FEATURE_MODULE)


# Highest checkpoint contract THIS plugin implements. 2 = the fail-closed contract as
# merged upstream (NousResearch/hermes-agent#94639, 2026-08-25). Raised to 3 once the
# tool-index renderer lands and ``tool_evidence`` is actually rendered into the checkpoint
# — until then the plugin must never declare 3, even on a host that offers it.
PLUGIN_CHECKPOINT_API_MAX = 2
# Injection seams for tests (the chain writer's clock and sleep).
_sleep = time.sleep
_monotonic = time.monotonic


def _negotiate_checkpoint_api(host_api: int) -> int:
    """Contract this plugin declares: ``max(2, min(host, PLUGIN_CHECKPOINT_API_MAX))``.

    Read at call time so raising the ceiling flips the negotiation without touching this
    function; a v1 host's gate (``>= 1``) accepts the floor of 2.
    """
    return max(2, min(int(host_api), PLUGIN_CHECKPOINT_API_MAX))


# -- Settings ------------------------------------------------------------------------------

# The fields of an mcp_servers entry that make it one connection in Hermes (route and what
# authenticates or secures it: Hermes' _connection_identity, ``_hermes_connection_identity``, with
# config_fingerprint of its MCP schema cache); the key of the checkpoint's shared state (#299)
# on a Hermes without that function (``_connection_identity_of``).
_CONNECTION_IDENTITY_KEYS = (
    "command",
    "args",
    "url",
    "transport",
    "tools",
    "env",
    "headers",
    "auth",
    "client_cert",
    "client_key",
    "ssl_verify",
    "strict_redirect_headers",
)
# The plugin id Hermes keys this plugin's entry by (``plugins.entries.<id>``) unless the loading
# context names another.
PLUGIN_ID = "ctx_checkpoint"
_DEFAULT_MCP_SERVER = "ctx"
_DEFAULT_CATEGORY = "compaction-checkpoints"
_DEFAULT_SENSITIVITY = "internal"
_DEFAULT_CHUNK_CHARS = _cp.DEFAULT_CHUNK_CHARS
_MIN_CHUNK_CHARS = _cp.MIN_CHUNK_CHARS
_MAX_CHUNK_CHARS = _cp.MAX_CHUNK_CHARS
_DEFAULT_BUDGET_S = 60.0
_MIN_BUDGET_S = 5.0
_MAX_BUDGET_S = 600.0
_DEFAULT_MAX_PARTS = _cp.DEFAULT_MAX_PARTS
_MAX_PARTS_CEILING = _cp.MAX_PARTS_CEILING
# ctx sensitivity levels, least to most sensitive (go/internal/backends/trust.go).
_SENSITIVITY_CHOICES = ("public", "internal", "personal", "credentials")
_MEMORY_CHOICES = ("off", "on")
# Setup stores the key in Hermes' .env and references it from the MCP server entry;
# the key itself is never written into config.yaml.
SETUP_API_KEY_ENV = _st.SETUP_API_KEY_ENV
_SETUP_AUTH_HEADERS = {"Authorization": "Bearer ${" + SETUP_API_KEY_ENV + "}"}
_SETUP_STORED_KEYS = ("mcp_server", "category", "sensitivity", "chunk_chars", "memory")
# Gateway session hygiene compacts at this fixed share of the context window
# (``gateway/run_turn_hygiene.py``, not configurable) and holds a turn for at most
# ``compression.hygiene_max_turn_hold_seconds`` (default 10 s) before the turn runs on
# the uncompressed transcript. A compressor threshold at or above it lets hygiene
# compact first.
_HOST_HYGIENE_THRESHOLD = 0.85
_hygiene_warning_emitted = False
# The checkpoint_mode warning is logged once per (profile home, text) and process: a gateway
# builds a provider per message. The session notice (warning callback) is sent each time.
_mode_warnings_logged: set[tuple[str, str]] = set()

SKILL_NAME = "ctx-memory"
_SKILL_PATH = Path(__file__).resolve().parent / "skills" / SKILL_NAME / "SKILL.md"
_SKILL_DESCRIPTION = (
    "How to use the ctx knowledge store as long-term memory and evidence layer: query as a "
    "question, search to browse, get by id, verify before acting, persist one durable fact per block."
)


def _clamped_chunk_chars(value: Any) -> int:
    try:
        number = int(value)
    except (TypeError, ValueError):
        number = _DEFAULT_CHUNK_CHARS
    return max(_MIN_CHUNK_CHARS, min(number, _MAX_CHUNK_CHARS))


def _clamped_budget_s(value: Any) -> float:
    try:
        number = float(value)
    except (TypeError, ValueError):
        number = _DEFAULT_BUDGET_S
    return max(_MIN_BUDGET_S, min(number, _MAX_BUDGET_S))


def _clamped_max_parts(value: Any) -> int:
    try:
        number = int(value)
    except (TypeError, ValueError):
        number = _DEFAULT_MAX_PARTS
    return max(1, min(number, _MAX_PARTS_CEILING))


def _as_bool(value: Any, default: bool) -> bool:
    if isinstance(value, bool):
        return value
    if isinstance(value, str):
        lowered = value.strip().lower()
        if lowered in {"true", "1", "yes", "y", "on"}:
            return True
        if lowered in {"false", "0", "no", "n", "off"}:
            return False
    return default


def _clean_category(value: Any) -> str:
    return str(value or _DEFAULT_CATEGORY).strip() or _DEFAULT_CATEGORY


def _clean_sensitivity(value: Any) -> str:
    sensitivity = str(value or _DEFAULT_SENSITIVITY).strip().lower()
    return sensitivity if sensitivity in _SENSITIVITY_CHOICES else _DEFAULT_SENSITIVITY


# The checkpoint settings of the section (``UMBRELLA_KEY_MAP``): their normalizer, and the
# plugin's default, which sits UNDER ctx.json (``_config_base``) — it is never put into the
# section, so a value only ctx.json sets is not overridden by a default.
_CHECKPOINT_SETTINGS: dict[str, tuple[Callable[[Any], Any], Any]] = {
    "category": (_clean_category, _DEFAULT_CATEGORY),
    "sensitivity": (_clean_sensitivity, _DEFAULT_SENSITIVITY),
    "chunk_chars": (_clamped_chunk_chars, _DEFAULT_CHUNK_CHARS),
    "budget_s": (_clamped_budget_s, _DEFAULT_BUDGET_S),
    "max_parts": (_clamped_max_parts, _DEFAULT_MAX_PARTS),
}


def _umbrella_settings(section: dict[str, Any] | None) -> dict[str, Any]:
    """The ``memory.ctx_checkpoint`` section with the plugin's own keys defaulted and the
    checkpoint settings it sets clamped; a checkpoint setting it does not set stays absent.

    Engine keys written there under their own names pass through untouched (they are
    validated by the engine's loader).
    """
    raw = dict(section or {})
    out = dict(raw)
    out.update(
        {
            "mcp_server": str(raw.get("mcp_server") or _DEFAULT_MCP_SERVER),
            "memory": _as_bool(raw.get("memory"), False),
            "transport": umbrella_transport(raw),
        }
    )
    for key, (normalize, _default) in _CHECKPOINT_SETTINGS.items():
        if raw.get(key) is None:
            out.pop(key, None)
        else:
            out[key] = normalize(raw[key])
    return out


def _load_plugin_config() -> dict[str, Any]:
    """``memory.ctx_checkpoint`` with the Settings → Plugins values over it (``umbrella_section``)."""
    try:
        from hermes_cli.config import load_config

        return umbrella_section(load_config())
    except Exception:
        return {}


def _effective_config() -> dict[str, Any]:
    """Hermes' loaded config (defaults applied); ``{}`` when unreadable."""
    try:
        from hermes_cli.config import load_config

        config = load_config()
    except Exception:
        return {}
    return config if isinstance(config, dict) else {}


def _warn_if_hygiene_preempts() -> None:
    """Log once per process when ``compression.threshold`` lets gateway hygiene compact first."""
    global _hygiene_warning_emitted
    if _hygiene_warning_emitted:
        return
    _hygiene_warning_emitted = True
    try:
        from hermes_cli.config import load_config

        compression = load_config().get("compression", {})
        # Same truthiness as the gateway's hygiene gate: disabled compression has no hygiene.
        enabled = str(compression.get("enabled", True)).lower() in {"true", "1", "yes"}
        threshold = float(compression.get("threshold"))
    except Exception:
        return
    if enabled and threshold >= _HOST_HYGIENE_THRESHOLD:
        logger.warning(
            "compression.threshold %.3f is at or above the gateway hygiene trigger "
            "(%.2f of the context window): hygiene compacts before the compressor and "
            "holds a turn only for compression.hygiene_max_turn_hold_seconds, so turns "
            "can run on the uncompressed transcript. Keep compression.threshold below "
            "%.2f (Hermes default 0.50, floored at 0.75 below 512K windows).",
            threshold,
            _HOST_HYGIENE_THRESHOLD,
            _HOST_HYGIENE_THRESHOLD,
        )


def _read_user_config() -> dict[str, Any]:
    """config.yaml exactly as written: no defaults, no ``${VAR}`` expansion.

    Setup writes go through this read so env-var templates (and the secrets behind
    them) are never materialized into config.yaml.
    """
    from hermes_cli.config import read_user_config_raw

    return read_user_config_raw()


def _configured_server(config: dict[str, Any], name: str) -> dict[str, Any]:
    servers = config.get("mcp_servers")
    entry = servers.get(name) if isinstance(servers, dict) else None
    return entry if isinstance(entry, dict) else {}


def _server_setup_mode(entry: dict[str, Any]) -> str:
    """How far setup may manage a ctx MCP server entry.

    ``"stdio"``: a ``command`` entry — transport and auth stay untouched. ``"foreign"``:
    the entry authenticates on its own (``auth``, or headers that do not reference
    ``CTX_API_KEY``) — setup keeps that auth and asks for no key. ``"managed"``: its
    headers reference ``CTX_API_KEY``. ``"new"``: no entry, or one without ``headers`` or
    ``auth`` — setup writes the Bearer header and needs the key.
    """
    if not entry:
        return "new"
    if entry.get("command"):
        return "stdio"
    if entry.get("auth"):
        return "foreign"
    headers = entry.get("headers")
    if not headers:
        return "new"
    reference = "${" + SETUP_API_KEY_ENV + "}"
    values = headers.values() if isinstance(headers, dict) else [headers]
    return "managed" if any(reference in str(value) for value in values) else "foreign"


def _normalize_setup_values(values: dict[str, Any], current: dict[str, Any]) -> dict[str, Any]:
    """Validate setup input; blank fields fall back to the current config, then defaults."""

    def text(key: str, default: str) -> str:
        raw = values.get(key)
        if raw is None or str(raw).strip() == "":
            raw = current.get(key)
        value = str(raw).strip() if raw is not None else ""
        return value or default

    mcp_server = text("mcp_server", _DEFAULT_MCP_SERVER)
    unusable = server_name_error(mcp_server)
    if unusable:
        raise ValueError(unusable)
    sensitivity = text("sensitivity", _DEFAULT_SENSITIVITY)
    if sensitivity not in _SENSITIVITY_CHOICES:
        raise ValueError(f"sensitivity must be one of {', '.join(_SENSITIVITY_CHOICES)}, not {sensitivity!r}")
    raw_chunk = text("chunk_chars", str(_DEFAULT_CHUNK_CHARS))
    try:
        chunk_chars = int(raw_chunk)
    except ValueError:
        raise ValueError(f"chunk_chars must be a whole number, not {raw_chunk!r}") from None
    memory_raw = text("memory", "on" if _as_bool(current.get("memory"), False) else "off").lower()
    if memory_raw not in _MEMORY_CHOICES and memory_raw not in {"true", "false", "1", "0", "yes", "no"}:
        raise ValueError(f"memory must be one of {', '.join(_MEMORY_CHOICES)}, not {memory_raw!r}")
    ctx_url = str(values.get("ctx_url") or "").strip()
    if ctx_url and not ctx_url.startswith(("https://", "http://", "${")):
        # Shown without its user info and query (#311): the message reaches the terminal and the form.
        raise ValueError(f"ctx server URL must start with https:// or http://, not {_st.display_url(ctx_url)!r}")
    return {
        "mcp_server": mcp_server,
        "category": text("category", _DEFAULT_CATEGORY),
        "sensitivity": sensitivity,
        "chunk_chars": _clamped_chunk_chars(chunk_chars),
        "memory": _as_bool(memory_raw, False),
        "ctx_url": ctx_url,
    }


def _switch_value(values: dict[str, Any], key: str) -> bool | None:
    """An on/off form value; ``None`` when not submitted (or blank)."""
    if key not in values:
        return None
    raw = values[key]
    if isinstance(raw, bool):
        return raw
    text = str(raw if raw is not None else "").strip().lower()
    if not text:
        return None
    if text in {"on", "true", "1", "yes"}:
        return True
    if text in {"off", "false", "0", "no"}:
        return False
    raise ValueError(f"{key} must be on or off, not {raw!r}")


class ConfigReadOnlyError(RuntimeError, ValueError):
    """config.yaml cannot be written. A ``ValueError`` as well, so Hermes' settings routes refuse
    the save with its text (400) instead of an internal error."""


def _require_writable_config() -> None:
    from hermes_cli.config import is_managed

    if is_managed():
        raise ConfigReadOnlyError("this Hermes install is package-managed; config.yaml is read-only")


_KEEP = "keep"
"""The grant's choice on the dashboard and terminal (``mcp_grant``): leave config.yaml as it is."""


def _allowlist_of(config: dict[str, Any], plugin_id: str) -> list[Any]:
    """``plugins.entries.<plugin_id>.mcp_allowlist`` as setup may change it: a list (absent sections
    read as an empty one). Raises ``ValueError`` when the list or a section above it is there but is
    not of the shape Hermes reads (``PluginContext._mcp_allowlist`` grants nothing for it): the
    merge would replace it, so setup leaves it to the operator (GottZ/ctx#299)."""
    node: Any = config
    path = ["plugins", "entries", plugin_id, "mcp_allowlist"]
    for depth, key in enumerate(path):
        value = node.get(key) if isinstance(node, dict) else None
        if value is None:
            return []
        shape_ok = isinstance(value, list) if depth == len(path) - 1 else isinstance(value, dict)
        if not shape_ok:
            dotted = ".".join(path[: depth + 1])
            raise ValueError(
                f"{dotted} in config.yaml is a {type(value).__name__}, not a "
                f"{'list' if depth == len(path) - 1 else 'mapping'}; setup does not replace it. Change it in "
                f"config.yaml (Hermes reads mcp_allowlist as a list of server names). Nothing was saved."
            )
        node = value
    return list(node)


def _write_setup_config(
    settings: dict[str, Any],
    *,
    activate: bool,
    checkpoint_required: bool | None = None,
    mcp_grant: bool | None = None,
    plugin_id: str = PLUGIN_ID,
) -> None:
    """Write the provider section and the ctx MCP server entry into config.yaml.

    Only these subtrees are written, merged over the file as it is on disk at
    write time (``merge_existing``), so concurrent edits to other sections survive.
    An existing server entry is kept: a disabled one is re-enabled, a ``command``
    (stdio) entry is otherwise left alone, the ``url`` of an HTTP entry follows the
    setup input, and the Bearer header referencing ``CTX_API_KEY`` is added only when
    the entry carries neither ``headers`` nor ``auth``. Of the compaction settings only
    ``compression.checkpoint_required`` is written, and only when the caller passes the
    user's explicit choice (``checkpoint_required`` not ``None``); thresholds never. The same
    holds for the grant (``mcp_grant``, GottZ/ctx#299): the entry is added to or removed from
    ``plugins.entries.<plugin_id>.mcp_allowlist``, every other entry of that list stays.
    """
    from hermes_cli.config import save_config

    _require_writable_config()
    config = _read_user_config()
    name = settings["mcp_server"]
    ctx_url = settings["ctx_url"]
    entry = dict(_configured_server(config, name))
    mode = _server_setup_mode(entry)
    if entry:
        if entry.get("enabled") is False:
            entry["enabled"] = True
        if mode != "stdio":
            if ctx_url:
                entry["url"] = ctx_url
            if mode == "new":
                entry["headers"] = dict(_SETUP_AUTH_HEADERS)
    elif ctx_url:
        entry = {"url": ctx_url, "headers": dict(_SETUP_AUTH_HEADERS)}
    else:
        raise ValueError(f"ctx server URL is required: there is no MCP server entry named {name!r} yet")

    memory_section = config.get("memory")
    section = memory_section.get("ctx_checkpoint") if isinstance(memory_section, dict) else None
    memory: dict[str, Any] = {"ctx_checkpoint": _stored_section(settings, section)}
    if activate:
        memory["provider"] = "ctx_checkpoint"
    changes: dict[str, Any] = {"mcp_servers": {name: entry}, "memory": memory}
    if checkpoint_required is not None:
        changes["compression"] = {"checkpoint_required": bool(checkpoint_required)}
    preserve: set[tuple[str, ...]] = set()
    if mcp_grant is not None:
        listed = _allowlist_of(config, plugin_id)
        allowlist = [item for item in listed if str(item) != name]
        if mcp_grant:
            allowlist.append(name)
        changes["plugins"] = {"entries": {plugin_id: {"mcp_allowlist": allowlist}}}
        preserve.add(("plugins", "entries", plugin_id, "mcp_allowlist"))
    if preserve:
        save_config(changes, merge_existing=True, preserve_keys=preserve)
    else:
        save_config(changes, merge_existing=True)


def _stored_section(settings: dict[str, Any], section: Any) -> dict[str, Any]:
    """The keys setup writes into ``memory.ctx_checkpoint``. An engine name written next to one of
    them wins over it (``overlay_from_umbrella``), so it gets the form's value too and the save
    takes effect (#289)."""
    stored = {key: settings[key] for key in _SETUP_STORED_KEYS}
    if isinstance(section, dict):
        for key in _SETUP_STORED_KEYS:
            alias = UMBRELLA_KEY_MAP.get(key)
            if alias and section.get(alias) is not None:
                stored[alias] = settings[key]
    return stored


def _candidate_entry(entry: dict[str, Any], ctx_url: str, mode: str, api_key: str) -> dict[str, Any]:
    """The server entry as setup would write it, for the connection test: the new URL, and a key
    typed in this setup in place of the ``${CTX_API_KEY}`` reference (it is not in .env yet).
    Never written anywhere."""
    candidate = dict(entry)
    candidate.pop("enabled", None)  # setup re-enables the entry; test it as enabled
    if mode != "stdio" and ctx_url:
        candidate["url"] = ctx_url
    reference = "${" + SETUP_API_KEY_ENV + "}"
    if mode == "new":
        candidate["headers"] = {"Authorization": f"Bearer {api_key}"} if api_key else dict(_SETUP_AUTH_HEADERS)
    elif mode == "managed" and api_key:
        headers = candidate.get("headers")
        if isinstance(headers, dict):
            candidate["headers"] = {k: str(v).replace(reference, api_key) for k, v in headers.items()}
    return candidate


def _legacy_field(spec: dict[str, Any], current: Any) -> dict[str, Any]:
    """One ``FIELDS`` entry in the shape of ``get_config_schema()`` (web dashboard, terminal)."""
    field: dict[str, Any] = {"key": spec["key"], "label": spec["label"], "description": spec["description"]}
    kind = spec["kind"]
    if kind == "secret":
        field.update({"secret": True, "required": True, "env_var": spec["env_key"], "url": spec["url"]})
    elif kind == "select":
        field.update({"choices": [value for value, _label in spec["options"]], "default": current})
    elif kind == "bool":
        field.update({"choices": list(_MEMORY_CHOICES), "default": "on" if current else "off"})
    elif kind == "number":
        field.update(
            {
                "type": "integer",
                "minimum": spec["minimum"],
                "maximum": spec["maximum"],
                "step": spec["step"],
                "default": current,
            }
        )
    else:
        if spec.get("placeholder"):
            field["placeholder"] = spec["placeholder"]
        if spec.get("required"):
            field["required"] = True
        field["default"] = current
    return field


_FIELD_DEFAULTS = {spec["key"]: spec.get("default") for spec in _FORM_FIELDS}
_MODE_FIELD = next(spec for spec in _FORM_FIELDS if spec["key"] == "checkpoint_required")


# Scope-aware environment or .env value (the host's own lookup), ``""`` if unset.
_env_value = _st.env_value


def _prompt_setup(schema: list[dict[str, Any]]) -> tuple[dict[str, Any], str]:
    """Ask for each schema field on the terminal; returns ``(values, api_key)``."""
    values: dict[str, Any] = {}
    api_key = ""
    for field in schema:
        key = field["key"]
        label = field.get("label") or key
        required = bool(field.get("required"))
        if field.get("secret"):
            existing = _env_value(str(field.get("env_var") or ""))
            if existing:
                masked = f"...{existing[-4:]}" if len(existing) > 4 else "set"
                hint = f" (current: {masked}, blank keeps it)"
            else:
                hint = ""
                if field.get("url"):
                    print(f"  Setup guide: {field['url']}")
            while True:
                api_key = getpass.getpass(f"  {label}{hint}: ").strip()
                if api_key or existing or not required:
                    break
                print("  A key is required.")
            continue
        default = field.get("default")
        default_text = "" if default is None else str(default)
        choices = [str(choice) for choice in field.get("choices") or []]
        prompt = f"  {label}"
        if choices:
            prompt += f" ({'/'.join(choices)})"
        if default_text:
            prompt += f" [{default_text}]"
        prompt += ": "
        while True:
            answer = input(prompt).strip() or default_text
            if not answer and required:
                print("  This value is required.")
                continue
            if choices and answer not in choices:
                print(f"  Choose one of: {', '.join(choices)}")
                continue
            if field.get("type") == "integer":
                try:
                    int(answer)
                except ValueError:
                    print("  Enter a whole number.")
                    continue
            break
        values[key] = answer
    return values, api_key


def _default_dispatch(name: str, args: dict, **kwargs) -> Any:
    from tools.registry import registry

    return registry.dispatch(name, args, **kwargs)


def _host_call_mcp(ctx: Any) -> tuple[Callable[..., Any] | None, str]:
    """Hermes' ``PluginContext.call_mcp`` for this plugin and the plugin id its grant is read under
    (``plugins.entries.<id>.mcp_allowlist``), or ``(None, "")`` on a Hermes without it (GottZ/ctx#299).

    A memory provider's ``register()`` receives Hermes' provider collector, which forwards only
    ``register_*`` calls (``plugins/memory/__init__.py`` ``_ProviderCollector.__getattr__``) and keeps
    the plugin's real ``PluginContext`` for them (``_plugin_context()``, built before ``register()``
    runs): ``call_mcp`` is taken from the context itself where it has one, else from that
    ``PluginContext``. Only the method of a real ``hermes_cli.plugins.PluginContext`` counts: under
    ``plugins.isolation: host`` the plugin's context forwards ``call_mcp`` to a collector that has
    none, and every call would fail. It must take a timeout. Never raises."""
    try:
        from hermes_cli.plugins import PluginContext
    except Exception:
        return None, ""
    candidates = [ctx]
    make_context = getattr(ctx, "_plugin_context", None)
    if callable(make_context):
        try:
            candidates.append(make_context())
        except Exception:
            logger.debug(
                "ctx_checkpoint: the plugin context behind the provider collector is not readable", exc_info=True
            )
    for context in candidates:
        call = getattr(context, "call_mcp", None) if isinstance(context, PluginContext) else None
        if not callable(call):
            continue
        try:
            inspect.signature(call).bind("ctx", "search", {}, 1.0)
            plugin_id = str(context.plugin_id or PLUGIN_ID)
        except Exception:
            logger.debug("ctx_checkpoint: this Hermes' call_mcp takes no timeout; the dispatch is used", exc_info=True)
            continue
        return call, plugin_id
    return None, ""


def _registered_tool(name: str) -> bool:
    """Whether Hermes registered the MCP tool ``name`` (``tools.registry``): what the entry's
    ``tools.include``/``tools.exclude`` filter left. ``call_mcp`` reaches every tool of a granted
    server, so the checkpoint sends through it only what the dispatch would reach too."""
    try:
        from tools.registry import registry

        return registry.get_entry(name) is not None
    except Exception:
        return False


# With one of these at its root a schema does not list its arguments (Hermes' ``tools/arg_validation.py``).
_OPEN_SCHEMA_KEYWORDS = ("anyOf", "oneOf", "allOf", "$ref", "patternProperties")


def _declared_arguments(name: str) -> frozenset[str] | None:
    """The arguments the MCP tool ``name`` declares in the schema Hermes registered it with, when that schema is
    closed (``additionalProperties: false``, as ctx's are); None otherwise. The reading of Hermes' own check, which
    its tool dispatch makes since v0.23.2 and ``call_mcp`` does not. Hermes keeps the schema of its first connection
    when the server is updated, until it registers the tools again (a restart, a reload of its MCP servers)."""
    try:
        from tools.registry import registry

        parameters = registry.get_entry(name).schema["parameters"]
        if parameters.get("additionalProperties") is not False or any(k in parameters for k in _OPEN_SCHEMA_KEYWORDS):
            return None
        return frozenset(parameters.get("properties", {}))
    except Exception:
        return None


def _hermes_connection_identity() -> Any:
    """Hermes' ``_connection_identity``, from the module the running Hermes keeps it in
    (GottZ/ctx#579): ``tools/mcp/handlers.py`` since Hermes 1.0.0, ``tools/mcp/registration.py`` in
    0.23.6, ``tools/mcp_tool_registration.py`` before; ``hermes_agent/compat/moves.py`` maps none of
    the three. Before, only the oldest path was tried, so on Hermes 1.0.0 the import failed silently
    and two entries Hermes treats as one connection got two states. None on a Hermes without it, or
    when every import fails (any exception, as before). The imports stay literal so that
    ``hermes plugins validate`` reports each of the three private modules."""
    try:
        from tools.mcp.handlers import _connection_identity
    except Exception:
        try:
            from tools.mcp.registration import _connection_identity
        except Exception:
            try:
                from tools.mcp_tool_registration import _connection_identity
            except Exception:
                return None
    return _connection_identity if callable(_connection_identity) else None


def _connection_identity_of(entry: dict[str, Any]) -> Any:
    """What makes the ``mcp_servers`` entry one connection in Hermes (GottZ/ctx#299): Hermes' own
    ``_connection_identity`` (``_hermes_connection_identity``) — the comparison before one profile
    adopts another profile's live connection (one breaker, one RPC lock), with Hermes' normalisation
    (tool filters sorted, empty ``env``/``args`` as absent, ``ssl_verify`` true unless set,
    ``strict_redirect_headers`` as a flag, other ``tools`` keys and timeouts not part of it). On a
    Hermes without that function, or when it fails, the entry's raw connection fields
    (``_CONNECTION_IDENTITY_KEYS``), as before. Only digested by the caller, never logged."""
    _connection_identity = _hermes_connection_identity()
    if callable(_connection_identity) and entry:
        try:
            return list(_connection_identity(dict(entry)))
        except Exception:
            logger.debug("ctx_checkpoint: Hermes' connection identity of the server entry failed", exc_info=True)
    return {key: entry[key] for key in _CONNECTION_IDENTITY_KEYS if key in entry}


def _identity_header_of(entry: dict[str, Any], home: str) -> list[str] | None:
    """The header Hermes adds to every request of an HTTP entry (``identity_header``: ``name`` and a
    ``value``, or ``value_from: profile``), as far as it tells one connection from another; None without
    one. ``_connection_identity`` leaves it out, but Hermes lends a connection to another profile only
    when what it was opened with is the same too (``_adopter_identity_digest``), so two profiles with the
    same entry and ``value_from: profile`` have two connections. Read as Hermes reads it
    (``_resolve_identity_header``, ``_apply_identity_header``): a header of the same name under
    ``headers`` wins. ``home`` stands for the profile."""
    raw = entry.get("identity_header")
    if not entry.get("url") or not isinstance(raw, dict) or not isinstance(raw.get("name"), str):
        return None
    name, headers = raw["name"].strip().lower(), entry.get("headers")
    if not name or name in {str(key).lower() for key in (headers if isinstance(headers, dict) else ())}:
        return None
    source = str(raw.get("value_from") or "static").strip().lower()
    if source == "profile":
        return [name, "profile", home]
    value = raw.get("value")
    return [name, "static", value] if source == "static" and isinstance(value, str) and value.strip() else None


def _mcp_grant(config: dict[str, Any], plugin_id: str, server: str) -> bool:
    """Whether ``plugins.entries.<plugin_id>.mcp_allowlist`` lists ``server``, read as Hermes reads it
    (``PluginContext._mcp_allowlist``: a list, anything else grants nothing)."""
    plugins = config.get("plugins") if isinstance(config, dict) else None
    entries = plugins.get("entries") if isinstance(plugins, dict) else None
    entry = entries.get(plugin_id) if isinstance(entries, dict) else None
    allowlist = entry.get("mcp_allowlist") if isinstance(entry, dict) else None
    return isinstance(allowlist, list) and server in [str(item) for item in allowlist]


# -- Provider ------------------------------------------------------------------------------


class CtxCheckpointMemoryProvider(CtxMemoryProvider):
    """ctx memory provider: durable pre-compaction checkpoints, optionally the full memory layer."""

    def __init__(
        self,
        config: dict[str, Any] | None = None,
        dispatch: Callable[..., Any] | None = None,
        call_mcp: Callable[..., Any] | None = None,
        plugin_id: str = PLUGIN_ID,
    ) -> None:
        super().__init__()
        self._section = _umbrella_settings(config if config is not None else _load_plugin_config())
        self._dispatch = dispatch or _default_dispatch
        # Hermes' PluginContext.call_mcp (``_host_call_mcp``) and whether the operator's grant lists
        # the server entry, read before each checkpoint: only then do the checkpoint's bounded calls
        # go through it (#299); otherwise, and on a Hermes without it, the dispatch as before.
        self._call_mcp = call_mcp
        self._plugin_id = plugin_id or PLUGIN_ID
        self._mcp_granted = False
        # The ctx keys of this profile (``_profile_secrets``), resolved on every connect.
        self._profile_keys: tuple[str, ...] = ()
        # What Hermes showed of this provider to its agent since ``initialize`` (``_prompt_names_head``):
        # whether it built the agent's system prompt with the block, and whether its gate for the provider's
        # tools and block was open (it asked for the tool schemas after ``initialize``). How often it asked
        # for the block, and how often by the time of the last checkpoint (None: no checkpoint since).
        self._initialized = False
        self._prompt_block_asked = False
        self._gate_seen = False
        self._block_calls = 0
        self._block_calls_at_checkpoint: int | None = None

    # -- identity ------------------------------------------------------------------

    @property
    def name(self) -> str:
        return "ctx_checkpoint"

    @property
    def pre_compress_checkpoint_api_version(self) -> int:
        """Negotiated contract, re-evaluated on every read: ``max(2, min(host, plugin))``.

        The host reads this as ``int(getattr(provider, ...))`` on the instance; a property
        satisfies that path and always returns an ``int``.
        """
        return super().pre_compress_checkpoint_api_version

    @property
    def memory_enabled(self) -> bool:
        return umbrella_memory_enabled(self._section)

    @property
    def transport(self) -> str:
        return umbrella_transport(self._section)

    def _server_name(self) -> str:
        return str(self._section.get("mcp_server") or _DEFAULT_MCP_SERVER)

    # -- engine seams --------------------------------------------------------------

    def _probe_host_api(self) -> int:
        return _probe_host_checkpoint_api()

    def _host_compaction_wait_s(self) -> float | None:
        return _host_compaction_wait_s()

    def _negotiate(self, host_api: int) -> int:
        return _negotiate_checkpoint_api(host_api)

    def _config_overlay(self) -> dict[str, Any]:
        return overlay_from_umbrella(self._section)

    def _config_base(self) -> dict[str, Any]:
        return {UMBRELLA_KEY_MAP[key]: default for key, (_normalize, default) in _CHECKPOINT_SETTINGS.items()}

    def _effective_settings(self) -> dict[str, Any]:
        """The section with every checkpoint setting at the value the engine uses: set here,
        else ctx.json, else the plugin default (clamped by the engine's loader). The forms show
        it and fall back to it, so a save keeps a value that only ctx.json sets."""
        out = dict(self._section)
        try:
            home = self._hermes_home
            if not home:
                from hermes_constants import get_hermes_home

                home = str(get_hermes_home())
            engine = self._load_config(home)
        except Exception:
            engine = {}
        for key, (normalize, default) in _CHECKPOINT_SETTINGS.items():
            value = engine.get(UMBRELLA_KEY_MAP[key])
            out[key] = normalize(value) if value is not None else default
        return out

    def _now(self) -> float:
        return _monotonic()

    def _chain_writer_seams(self) -> dict[str, Any]:
        return {"sleep": lambda seconds: _sleep(seconds), "monotonic": lambda: _monotonic()}

    def _current_secrets(self) -> tuple[str, ...]:
        return (self._api_key, *self._profile_keys)

    def _entry_key_of(self, lease: Any) -> tuple[str, ...]:
        """The MCP server entry the checkpoint writes to (GottZ/ctx#299): its name and a digest of
        what makes it one connection in Hermes — route and credentials, the fields Hermes compares
        before one profile adopts another profile's live connection of the same name
        (Hermes' ``_connection_identity``, ``_hermes_connection_identity``: then the two share one breaker
        and one RPC lock, and with one ctx key one write window). A change of another field (a
        timeout) keeps the state; a changed route or key is another connection once Hermes
        reconnects. An OAuth entry is never adopted across profiles: it is keyed by the profile as
        well, and an entry whose identity header names the profile too (``_identity_header_of``). Only
        compared, never logged; the digest is no copy of the key the entry carries. A
        group binding writes over REST whatever the transport: its entry is the REST one. ``lease``: the
        call's snapshot (None: the binding now); an OAuth entry is that of the snapshot's profile home,
        whose client the call writes through, also after the instance was built for another profile."""
        group = lease.group if lease is not None else self._group
        if self.transport == "rest" or group is not None:
            return super()._entry_key_of(lease)
        name = self._server_name()
        entry = _configured_server(_effective_config(), name)
        home = lease.home if lease is not None else self._hermes_home
        identity, header = _connection_identity_of(entry), _identity_header_of(entry, str(home))
        canonical = json.dumps(
            identity if header is None else [identity, header], sort_keys=True, ensure_ascii=False, default=str
        )
        fingerprint = hashlib.sha256(canonical.encode("utf-8", "surrogatepass")).hexdigest()[:32] if entry else ""
        oauth = str(entry.get("auth") or "").strip().lower() == "oauth"
        return ("mcp", name, fingerprint, str(home) if oauth else "")

    def _profile_secrets(self) -> tuple[str, ...]:
        """The ctx keys of this profile for the configured server entry (``status.profile_ctx_keys``):
        what the provider binds on connect and what status and connection test redact with."""
        return _st.profile_ctx_keys(self._server_name())

    def _connect(self) -> None:
        self._remember_secrets()
        # Access groups (design 02 §4.2 step 4): ``off`` binds and reads nothing (no key either); a
        # group binding runs over REST whatever the transport (an MCP server entry carries fixed
        # headers) and keeps the profile's keys for redaction; the engine does both.
        kind = self._decision.kind if self._decision is not None else "profile"
        self._profile_keys = () if kind == "off" else self._profile_secrets()
        if self.transport == "rest" or kind != "profile":
            super()._connect()
            return
        name = self._server_name()
        unusable = server_name_error(name)
        if unusable:
            # Reached where the profile's access groups make the provider available (``is_available``).
            logger.warning("ctx_checkpoint inactive: %s; %s", unusable, _st.RENAME_ENTRY)
            return
        self._client = McpClient(
            self._dispatch,
            name,
            timeout=float(self._config.get("api_timeout") or 10.0),
            synthesis_timeout=float(self._config.get("synthesis_timeout") or 90.0),
            secrets=self._bound_secrets,
            host_call=self._granted_call_mcp,
            declared=lambda tool: _declared_arguments(mcp_tool_name(name, tool)),
        )
        self._api_key = ""
        self._base_url = ""
        self._home_scope = ""
        self._whoami_label = f"mcp:{name}"
        self._active = True
        logger.info(
            "ctx_checkpoint bound to MCP server %r (profile=%s, memory features %s)",
            name,
            self._profile,
            "on" if self.memory_enabled else "off",
        )

    def _profile_url_sources(self) -> tuple[Any, Any]:
        """This section (its ``rest_base_url`` and ``mcp_server``) and Hermes' loaded ``mcp_servers``:
        the sources of the profile's ctx server for a group without ``base_url`` (design 02 §3.1)."""
        return self._section, _effective_config().get("mcp_servers")

    def _granted_call_mcp(self, tool: str) -> Callable[..., Any] | None:
        """Hermes' call_mcp for ``tool`` while the grant read before this checkpoint lists the entry
        and Hermes registered the tool (the entry's tool filter), else None."""
        if not self._mcp_granted or self.transport == "rest" or self._call_mcp is None:
            return None
        return self._call_mcp if _registered_tool(mcp_tool_name(self._server_name(), tool)) else None

    def _read_mcp_grant(self) -> bool:
        return self._call_mcp is not None and _mcp_grant(_effective_config(), self._plugin_id, self._server_name())

    # -- availability --------------------------------------------------------------

    def is_available(self) -> bool:
        if self.transport == "rest":
            return super().is_available()
        return self._mcp_available() or self._groups_available()

    def _mcp_available(self) -> bool:
        try:
            from hermes_cli.config import load_config

            config = load_config()
            server = _configured_server(config, self._server_name())
            if not server or server.get("enabled", True) is False or server_name_error(self._server_name()):
                return False
            return not self._colliding_servers(config)
        except Exception:
            return False

    def _colliding_servers(self, config: dict[str, Any]) -> list[str]:
        """Other ``mcp_servers`` entries whose tools Hermes registers under this entry's tool names;
        none while this entry itself is not configured (then that is the reason to name)."""
        if not _configured_server(config, self._server_name()):
            return []
        return colliding_servers(self._server_name(), config.get("mcp_servers"))

    def unavailable_reason(self) -> str:
        if self.transport == "rest":
            return (
                "transport rest: set CTX_KEY in .env and the server URL — rest_base_url in "
                "memory.ctx_checkpoint, CTX_BASE_URL in .env or ctx_base_url in ctx.json"
            )
        unusable = server_name_error(self._server_name())
        if unusable:
            return f"{unusable}: {_st.RENAME_ENTRY}"
        others = self._colliding_servers(_effective_config())
        if others:
            return collision_text(self._server_name(), others)
        return (
            f"configure the ctx MCP server entry mcp_servers.{self._server_name()} — "
            "`hermes memory setup ctx_checkpoint` does it"
        )

    # -- lifecycle -----------------------------------------------------------------

    def initialize(self, session_id: str, **kwargs) -> None:
        # Hermes builds the agent's tool list right after this (its ``add_provider`` asked for the schemas
        # before): what it shows of the provider is learnt anew from here on.
        self._prompt_block_asked = self._gate_seen = False
        self._block_calls_at_checkpoint = None
        self._initialized = True
        _warn_if_hygiene_preempts()
        super().initialize(session_id, **kwargs)
        self._place_recorded_head()
        warnings = _st.setting_warnings(
            self._config, self._section, self._hermes_home, _st.checkpoint_required(_effective_config())
        )
        for warning in warnings:
            if (self._hermes_home, warning) not in _mode_warnings_logged:
                _mode_warnings_logged.add((self._hermes_home, warning))
                logger.warning("%s", warning)
            self._notices.send(warning)

    # -- checkpoint outcome --------------------------------------------------------

    def on_pre_compress(
        self,
        messages: list[dict[str, Any]],
        *,
        require_checkpoint: bool = False,
        tool_evidence: list[dict[str, Any]] | None = None,
        **kwargs,
    ) -> str:
        """The engine's checkpoint, plus its outcome in ``ctx_state/`` and, on a failure or a
        compaction without a checkpoint, the reason for the user (Hermes passes only a generic
        text up). The receipt is returned only where the system prompt Hermes builds at this
        compaction's commit does not name the head the checkpoint wrote (``_prompt_names_head``);
        otherwise the text is empty, which Hermes counts as a completed checkpoint as well."""
        # The snapshot first, before the grant's config read can wait: the transcript is written through
        # the binding it was handed under. The head this checkpoint records belongs to that snapshot
        # (binding, home, session root) and is the one it wrote, even when the instance is built again
        # before it ends.
        call = self._checkpoint_call()
        # Whether Hermes asks for the block at this compaction's commit (``on_session_switch``).
        self._block_calls_at_checkpoint = self._block_calls
        # #299: the operator's grant as it stands now decides the path of this checkpoint's calls;
        # #289: so does Hermes' own reading of it — a refusal held for the checkpoint that got it.
        self._mcp_granted = self._read_mcp_grant()
        forget = getattr(self._client, "forget_host_refusal", None)
        if callable(forget):
            forget()
        try:
            receipt_text = self._run_checkpoint(
                call, messages, require_checkpoint=require_checkpoint, tool_evidence=tool_evidence, **kwargs
            )
        except Exception as exc:
            self._record_outcome(bool(require_checkpoint), exc, call)
            raise
        self._record_outcome(bool(require_checkpoint), call.error, call)
        shown = self._prompt_names_head(call) if receipt_text else ""
        if shown:
            # Any text from this hook makes Hermes discard the summary it prepared in the background
            # (compression.prepare_ahead) and prepare none for this agent again; the agent's system prompt
            # names the head after the commit. The facts the text would list are stored in ctx.
            logger.info(
                "CTX checkpoint receipt not returned (profile=%s): the system prompt %s names head %s",
                self._profile,
                shown,
                call.receipt.head_id,
            )
            return ""
        return receipt_text

    def _prompt_names_head(self, call: Any) -> str:
        """Where the agent's system prompt names the head ``call`` wrote after this compaction, so that the
        receipt only repeats it; ``""``: not known to, and the receipt stays. Never raises.

        Hermes shows the block only to an agent whose ``memory`` toolset is on, and asks for the provider's
        tool schemas after ``initialize`` behind the same gate (``agent/memory_manager_tools.py``; its
        ``add_provider`` asks once before). At the commit it rebuilds the prompt (Hermes 0.23.1 on) — except
        in a gateway hygiene or ``/compress`` agent, which keeps the session's stored prompt; the provider
        cannot tell those apart from an agent that restored the stored prompt and has not asked for the block
        yet. So:

        - ``"Hermes rebuilds at the commit"``: Hermes built this agent's prompt with the block;
        - ``"stored with the session"``: the gate is open and the block Hermes built last for this root named
          this head (``status.prompt_head``), which is what a stored prompt names, kept or rebuilt.

        Either way what ``system_prompt_block`` checks holds too: the binding of the call is current and
        active, its model can read the chain, and the head recorded for the root and binding is this one."""
        try:
            lease, receipt = call.lease, call.receipt
            if lease is None or receipt is None or not receipt.head_id:
                return ""
            if not (lease.active and self._lease_current(lease) and self._chain_readable(lease)):
                return ""
            binding = self._pointer_binding(lease)
            if _st.known_head(lease.home, lease.root, binding=binding, scope=lease.home_scope) != receipt.head_id:
                return ""
            if self._prompt_block_asked:
                return "Hermes rebuilds at the commit"
            if self._gate_seen and _st.prompt_head(lease.home, lease.root, binding=binding) == receipt.head_id:
                return "stored with the session"
            return ""
        except Exception:
            logger.debug("ctx_checkpoint: the pointer of the agent's prompt was not checked", exc_info=True)
            return ""

    def on_session_switch(
        self, new_session_id: str, *, parent_session_id: str = "", reset: bool = False, rewound: bool = False, **kwargs
    ) -> None:
        """Hermes commits a compaction with this switch, after it rebuilt the agent's prompt. When it did not
        ask for the block since the checkpoint, its gate closed (or the agent keeps a stored prompt): later
        checkpoints of this agent keep their receipt until Hermes asks again."""
        if str(kwargs.get("reason") or "") == "compression" and self._block_calls_at_checkpoint is not None:
            if self._block_calls == self._block_calls_at_checkpoint:
                self._prompt_block_asked = self._gate_seen = False
            self._block_calls_at_checkpoint = None
        super().on_session_switch(
            new_session_id, parent_session_id=parent_session_id, reset=reset, rewound=rewound, **kwargs
        )
        self._place_recorded_head()  # another root (/resume): its head may be one of an older version

    def _record_outcome(self, required: bool, error: Exception | None, call: Any = None) -> None:
        """Outcome file + user notice. Never raises: it must not turn a checkpoint into a failure,
        nor replace the exception a failed one raises. ``call``: the checkpoint (its snapshot, the
        receipt it wrote; default: what the instance holds now)."""
        try:
            lease = call.lease if call is not None else None
            receipt = call.receipt if call is not None else self._last_chain_receipt
            notices = call.notices if call is not None else self._notices
            skipped = "" if (error is not None or receipt is not None) else self._skip_reason(lease)
            secrets = self._bound_secrets() if error is not None else ()
            # The session kind of the call's snapshot, not of a session the instance was built for since.
            platform = lease.platform if lease is not None else self._platform
            agent_context = lease.agent_context if lease is not None else self._agent_context
            outcome = _st.checkpoint_outcome(
                required=required,
                receipt=receipt,
                error=error,
                skipped=skipped,
                secrets=secrets,
                context=f"{platform or '?'}/{agent_context or '?'}",
            )
            # The chain's head is kept even when a later step of the same call failed (required
            # facts): it is durable in ctx and the read entry of this root session.
            if lease is not None:
                home, root = lease.home, lease.root
            elif call is not None:
                home, root = call.home, call.root
            else:
                home, root = self._hermes_home, self._checkpoint_root()
            _st.record_checkpoint(
                home,
                outcome,
                root=root,
                head_id=str(receipt.head_id or "") if receipt is not None else "",
                binding=self._pointer_binding(lease),
                scope=lease.home_scope if lease is not None else "",
                # When ctx took the head: a checkpoint recorded late never replaces a later head.
                published_from=getattr(receipt, "published_from", None) or None,
                published_at=getattr(receipt, "published_at", None) or None,
            )
            if outcome["error"]:
                notices.send(_st.failure_warning(outcome, self._server_name()))
            elif outcome["skipped"]:
                notices.send(_st.skip_warning(outcome))
            else:
                notices.reset()
        except Exception:
            logger.debug("ctx_checkpoint: checkpoint outcome not recorded", exc_info=True)

    def _skip_reason(self, lease: Any = None) -> str:
        """Why a checkpoint wrote no chain, for the binding of ``lease`` (the call's snapshot; None:
        it had none)."""
        if lease is None or not (lease.active and lease.client):
            return "the provider is not connected"
        if self._checkpoint_api(lease.config) < 2:
            return "checkpoint_mode: off"
        if not lease.config.get("checkpoint_chain", True):
            return "checkpoint_chain: false"
        return "no transcript chain was written"

    # -- status (hermes memory status) ---------------------------------------------

    def get_status_config(self, provider_config: dict) -> dict:
        """``hermes memory status``: on MCP the server entry, a connection test, the operating
        mode and the latest checkpoint (the same report as ``hermes ctx_checkpoint status``).
        Never raises."""
        if self.transport == "rest":
            status = super().get_status_config(provider_config)
            base = status.get("base_url")
            if base and _st.insecure_http(base):
                status["warning"] = _st.http_warning(base)
            return status
        try:
            home = self._hermes_home
            if not home:
                from hermes_constants import get_hermes_home

                home = str(get_hermes_home())
            report = _st.mcp_report(home)
        except Exception as exc:
            return {"summary": f"✗ status unavailable: {_st.redact_error(exc, self._profile_secrets())}", "ok": False}
        return self._with_access_status(report, bool(_configured_server(_effective_config(), self._server_name())))

    # -- memory-feature gates ------------------------------------------------------

    def get_tool_schemas(self) -> list[dict[str, Any]]:
        if self._initialized:
            # After initialize Hermes asks only where its memory-tool gate is open (``_prompt_names_head``).
            self._gate_seen = True
        if not self.memory_enabled:
            return []
        return super().get_tool_schemas()

    def system_prompt_block(self) -> str:
        """The memory text (memory features on), then the checkpoint pointer once a head is known
        for the session root — in both modes. Without either it is empty, as before 0.9.0. A group
        binding names the pointer only where its read tools read its write scope; a session the
        access decision turned off gets nothing."""
        # Hermes asks only where it shows the block, and asks again when a compaction commits.
        self._prompt_block_asked = self._gate_seen = True
        self._block_calls += 1
        lease = self._lease()
        if lease is None or not lease.active:
            self._note_prompt_head("")
            return ""
        blocks = []
        if self.memory_enabled:
            block = super().system_prompt_block()
            if block:
                blocks.append(f"{block}\nSkill: {self.name}:{SKILL_NAME} explains how to use the store well.")
        head = self._pointer_head() if self._chain_readable(lease) else ""
        if head:
            blocks.append(self._pointer_block(head))
        # Built from one snapshot: a binding replaced or turned off meanwhile shows nothing.
        current = self._lease_current(lease)
        self._note_prompt_head(head if current else "")
        return "\n\n".join(blocks) if current else ""

    def _note_prompt_head(self, head: str) -> None:
        """Keep which head the block just built for the session root named (``status.prompt_head``)."""
        _st.record_prompt_head(self._hermes_home, self._checkpoint_root(), head, binding=self._pointer_binding())

    # -- checkpoint read path (system prompt block, receipt) -----------------------

    def _pointer_binding(self, lease: Any = None) -> str:
        """What a recorded head belongs to: transport, ctx server (MCP entry name or REST base
        URL) and chain category, as a digest. A head written through another binding is not
        named — its id would not resolve there, or the search would run in another category. The key of
        a profile connection is not part of it: a rotated key writes into the same scope, and the
        heads stay readable. A key of another scope (REST: ``whoami`` names it) is told by the scope the
        record keeps (``status.known_head``); over MCP no answer names the key's scope, so there the
        next checkpoint replaces the head.
        ``lease``: the call's snapshot (None: the binding now), with the category its chain was written in."""
        group = lease.group if lease is not None else self._group
        rest = self.transport == "rest" or group is not None
        base_url = lease.base_url if lease is not None else self._base_url
        server = base_url if rest else self._server_name()
        raw = f"{'rest' if rest else self.transport}\0{server}\0{self._category_of(lease)}"
        if group is not None:  # a group's head is its own: key, platform, server and group
            context = group.context
            key = lease.key_digest if lease is not None else hashlib.sha256(self._api_key.encode("utf-8")).hexdigest()
            raw += f"\0{key}\0{context.platform}\0{context.scope_id}\0{context.group}"
        return hashlib.sha256(raw.encode("utf-8")).hexdigest()[:16]

    def _chain_readable(self, lease: Any = None) -> bool:
        """Whether the session's model can read the chain it writes: always on the profile's
        connection; a group binding only through its own read tools, and only when its read set
        holds its write scope (the receipt and the pointer name a head only then). ``lease``: the
        call's snapshot (default: the binding now)."""
        group = lease.group if lease is not None else self._group
        return group is None or (self.memory_enabled and group.read_client is not None and group.write in group.read)

    def _read_tools(self) -> _cp.ReadTools:
        """The read tools of this session, by the names the model sees: the plugin's own with
        memory features on (the block is withheld with them when Hermes gates the memory
        toolset off), the ctx MCP server's tools without, the plugin CLI on ``transport: rest``
        without memory features (no agent tool reads ctx there)."""
        if self.memory_enabled:
            return _cp.PLUGIN_READ_TOOLS
        if self.transport == "rest":
            return _cp.CLI_READ_TOOLS
        server = self._server_name()
        search = mcp_tool_name(server, "search")
        by_session = "root_session" in (_declared_arguments(search) or ())
        return _cp.mcp_read_tools(mcp_tool_name(server, "get"), search, by_session=by_session)

    def _receipt_read_path(self, head_id: str, root: str, lease: Any = None) -> str:
        if not self._chain_readable(lease):
            return ""
        category = self._category_of(lease)
        return _cp.read_path(self._read_tools(), head_id=head_id, category=category, root_session_id=root)

    def _pointer_head(self) -> str:
        """The checkpoint head the pointer block names for the session root, ``""`` while none is
        known. It comes from the heads every checkpoint records (``memory/status.py``), so
        every process of the profile names it; no network call. On the profile's connection a head whose
        record names no scope is not named (:meth:`_place_recorded_head`); a group's binding is its own
        already (:meth:`_pointer_binding`)."""
        return _st.known_head(
            self._hermes_home,
            self._checkpoint_root(),
            binding=self._pointer_binding(),
            scope=self._home_scope,
            placed=self._group is None,
        )

    def _place_recorded_head(self) -> None:
        """Learn the scope of a head an older version (up to 0.21.0) recorded without one: the profile's key may
        have been moved to another scope since. One read by its id, only on the profile's REST connection
        (which knows its own scope) and only while such a record is the latest of the session root; ctx' answer
        goes into the record. A head ctx does not show this key gets no scope and is not named."""
        try:
            client = self._client
            if self._group is not None or not (self._active and client and self._home_scope):
                return
            root, binding = self._checkpoint_root(), self._pointer_binding()
            head = _st.unplaced_head(self._hermes_home, root, binding=binding)
            if head:
                block = (client.get_block(head, fields=["scope"]) or {}).get("block")
                scope = block.get("scope") if isinstance(block, dict) else None
                if isinstance(scope, str) and scope:
                    _st.place_head(self._hermes_home, root, head, scope, binding=binding)
        except Exception as exc:
            logger.info("ctx_checkpoint: scope of the recorded checkpoint head not read: %s", self._error_text(exc))

    def _pointer_block(self, head: str) -> str:
        """The pointer block for the session root and ``head``."""
        return _cp.pointer_block(
            self._read_tools(),
            head_id=head,
            root_session_id=self._checkpoint_root(),
            category=self._checkpoint_category(),
        )

    # -- setup surfaces (Desktop and dashboard memory forms, `hermes memory setup`) ----

    def _form_values(self) -> dict[str, Any]:
        """Current value of every memory-form field except the key (never read back)."""
        try:
            config = _read_user_config()
        except Exception:
            config = {}
        entry = _configured_server(config, self._server_name())
        url = entry.get("url") if _server_setup_mode(entry) != "stdio" else None
        current = self._effective_settings()
        return {
            "ctx_url": url if isinstance(url, str) else "",
            "sensitivity": current["sensitivity"],
            "category": current["category"],
            "chunk_chars": current["chunk_chars"],
            "memory": self.memory_enabled,
            "checkpoint_required": _st.checkpoint_required(_effective_config()),
            "mcp_grant": _mcp_grant(_effective_config(), self._plugin_id, self._server_name()),
        }

    def get_config_schema(self) -> list[dict[str, Any]]:
        """Setup fields for the web dashboard's memory form and ``post_setup()``.

        Built from ``config_schema.FIELDS`` (the table Hermes Desktop's form is declared
        from). The fields follow the existing ``mcp_servers`` entry named by ``mcp_server``
        (default ``ctx``; set in config.yaml, not in setup): its URL prefills ``ctx_url``,
        and the key is asked only when setup manages that entry's auth (see
        ``_server_setup_mode``). A ``command`` (stdio) entry gets neither field.
        """
        try:
            config = _read_user_config()
        except Exception:
            config = {}
        mode = _server_setup_mode(_configured_server(config, self._server_name()))
        current = self._form_values()
        fields = []
        for spec in _FORM_FIELDS:
            if spec.get("desktop_only"):
                continue
            if spec["key"] == "ctx_url" and mode == "stdio":
                continue
            if spec["key"] == "ctx_api_key" and mode not in ("new", "managed"):
                continue
            if spec["key"] == "mcp_grant":
                if self.transport == "rest":
                    continue  # the checkpoint does not call ctx through Hermes there (#299)
                # The dashboard sends every field with the value it loaded: only an explicit on or
                # off changes the grant, so a grant changed elsewhere meanwhile is not written back.
                fields.append({**_legacy_field(spec, current.get("mcp_grant")), "choices": [_KEEP, "on", "off"]})
                fields[-1]["default"] = _KEEP
                continue
            fields.append(_legacy_field(spec, current.get(spec["key"])))
        return fields

    def read_config_fields(self, hermes_home: str) -> dict[str, Any]:
        """Hermes Desktop's memory form (``config_schema.py``, ``storage=provider``): the stored values."""
        self._section = _umbrella_settings(_load_plugin_config())
        values = self._form_values()
        try:
            config = _read_user_config()
        except Exception:
            config = {}
        mode = _server_setup_mode(_configured_server(config, self._server_name()))
        placeholders: dict[str, str] = {}
        if mode == "stdio":
            values.pop("ctx_url")
            placeholders["ctx_api_key"] = "not used by a stdio server entry"
        elif not values["ctx_url"]:
            values.pop("ctx_url")
        if mode == "foreign":
            placeholders["ctx_api_key"] = "not used: the server entry signs in on its own"
        return {"values": values, "placeholders": placeholders}

    def write_config_fields(self, values: dict[str, Any], hermes_home: str) -> None:
        """Hermes Desktop's memory form: persist the submitted fields (one at a time from the
        compact panel). Hermes saves a submitted key to ``.env`` after this returns; a
        ``ValueError`` (invalid value, failed connection test) refuses the save."""
        submitted = dict(values or {})
        api_key = str(submitted.pop("ctx_api_key", None) or "").strip()
        form: dict[str, Any] = {}
        for key, value in submitted.items():
            if value is None:  # a cleared field: back to its default (a cleared URL keeps the entry's)
                if key != "ctx_url":
                    form[key] = _FIELD_DEFAULTS.get(key)
                continue
            form[key] = value
        self._apply_form(form, api_key=api_key, key_visible=True)

    def save_config(self, values: dict[str, Any], hermes_home: str) -> None:
        """The web dashboard's memory form: persist non-secret setup values. No connection test:
        the dashboard writes the key to .env only after this returns, so a test here could only
        see the previous key. The operating mode is not part of this form (``desktop_only``): the
        dashboard sends every field with the value it loaded, so it is ignored here."""
        values = {key: value for key, value in (values or {}).items() if key != "checkpoint_required"}
        self._apply_form(values, api_key="", key_visible=False)

    def _apply_form(self, values: dict[str, Any], *, api_key: str, key_visible: bool) -> None:
        """Validate, test the connection where it changed and the test can see every
        credential, then write. Nothing is written when a check fails, nor when the required
        mode is to be turned on and this Hermes cannot run the test."""
        _require_writable_config()
        config = _read_user_config()
        settings = _normalize_setup_values(values, self._effective_settings())
        wanted = _switch_value(values, "checkpoint_required")
        current_required = _st.checkpoint_required(_effective_config())
        switch = None if wanted is None or wanted == current_required else wanted
        grant = self._grant_change(values, settings["mcp_server"])
        name = settings["mcp_server"]
        entry = _configured_server(config, name)
        mode = _server_setup_mode(entry)
        ctx_url = settings["ctx_url"]
        if not entry and not ctx_url:
            if key_visible and api_key and not values:
                return  # only the key so far: Hermes keeps it in .env, the URL follows
            raise ValueError(f"ctx server URL is required: there is no MCP server entry named {name!r} yet")
        if mode == "stdio" and ctx_url:
            raise ValueError(
                f"mcp_servers.{name} runs a command (stdio) and has no URL; change that entry in config.yaml"
            )
        uses_key = mode in ("new", "managed")
        changed = (
            not entry
            or entry.get("enabled") is False
            or bool(ctx_url and ctx_url != entry.get("url"))
            or bool(api_key and uses_key)
        )
        needs_test = switch is True or (key_visible and changed)
        stored_key = _env_value(SETUP_API_KEY_ENV)
        if needs_test and uses_key and not (api_key or stored_key):
            if switch is True:
                raise ValueError(
                    "Save the ctx API key first: waiting for the checkpoint needs a working connection to ctx."
                )
            needs_test = False  # the key is not known yet; the save that brings it runs the test
        if needs_test:
            test = _st.run_connection_test(
                name,
                _candidate_entry(entry, ctx_url, mode, api_key),
                secrets=(api_key, *_st.profile_ctx_keys(name)),
                servers=config.get("mcp_servers"),
            )
            if test.ok is False:
                raise ValueError(f"{test.detail[:1].upper()}{test.detail[1:]}. Nothing was saved.")
            if test.ok is None and switch is True:
                # As the terminal setup: the mode is turned on only after a passing test (#294).
                raise ValueError(
                    f"{test.detail[:1].upper()}{test.detail[1:]}. The required mode needs a passing connection "
                    f"test, so it stays off; set compression.checkpoint_required in config.yaml once "
                    f"`hermes mcp test {name}` passes. Nothing was saved."
                )
        target = ctx_url or entry.get("url")
        if _st.insecure_http(target):
            logger.warning("ctx_checkpoint: %s", _st.http_warning(target))
        _write_setup_config(
            settings, activate=False, checkpoint_required=switch, mcp_grant=grant, plugin_id=self._plugin_id
        )
        self._section.update(_umbrella_settings({**self._section, **_stored_section(settings, self._section)}))

    def _grant_change(self, values: dict[str, Any], server: str) -> bool | None:
        """The ``mcp_grant`` the form or the terminal submitted for ``server``, ``None`` when it was not
        submitted, is ``keep``, or equals what config.yaml grants now (nothing to write). Raises
        ``ValueError`` (nothing is written) for a change on ``transport: rest``, where the grant has
        no effect, and when ``plugins.entries.<id>.mcp_allowlist`` or a section above it is there
        but not of the shape Hermes reads (setup does not overwrite a configuration it cannot read)."""
        if str(values.get("mcp_grant", "")).strip().lower() == _KEEP:
            return None
        wanted = _switch_value(values, "mcp_grant")
        if wanted is None or wanted == _mcp_grant(_effective_config(), self._plugin_id, server):
            return None
        if self.transport == "rest":
            raise ValueError(
                "The grant for Hermes' call_mcp applies to the MCP transport only; with transport rest the checkpoint "
                "calls ctx without Hermes' MCP client. Nothing was saved."
            )
        _allowlist_of(_read_user_config(), self._plugin_id)
        return wanted

    def post_setup(self, hermes_home: str, config: dict[str, Any]) -> None:
        """``hermes memory setup ctx_checkpoint``: prompt, test the connection, offer the
        operating mode, then write .env and config and activate.

        Everything is asked, validated and tested before anything is written; the key goes
        to .env before config.yaml starts referencing it.
        """
        print("\n  Configuring ctx_checkpoint:\n")
        key_saved = False
        name, api_key = self._server_name(), ""
        try:
            _require_writable_config()
            schema = self.get_config_schema()
            values, api_key = _prompt_setup([field for field in schema if field["key"] != "mcp_grant"])
            settings = _normalize_setup_values(values, self._effective_settings())
            name = settings["mcp_server"]
            config = _read_user_config()
            entry = _configured_server(config, name)
            mode = _server_setup_mode(entry)
            if not entry and not settings["ctx_url"]:
                raise ValueError(f"ctx server URL is required: there is no MCP server entry named {name!r} yet")
            target = settings["ctx_url"] or entry.get("url")
            if _st.insecure_http(target):
                print(f"\n  Warning: {_st.http_warning(target)}")
            test = _st.run_connection_test(
                name,
                _candidate_entry(entry, settings["ctx_url"], mode, api_key),
                secrets=(api_key, *_st.profile_ctx_keys(name)),
                servers=config.get("mcp_servers"),
            )
            if test.ok is False:
                print(f"\n  Connection test failed: {test.detail}")
                print("  Nothing was changed; check the URL and the API key, then run the setup again.\n")
                return
            print(f"\n  Connection test passed: {test.detail}" if test.ok else f"\n  {test.detail}")
            switch = self._prompt_mode(offer=bool(test.ok))
            grant_fields = [field for field in schema if field["key"] == "mcp_grant"]
            grant = self._grant_change(self._prompt_grant(grant_fields, name), name) if grant_fields else None
            if api_key:
                from hermes_cli.config import save_env_value

                save_env_value(SETUP_API_KEY_ENV, api_key)
                key_saved = True
            _write_setup_config(
                settings, activate=True, checkpoint_required=switch, mcp_grant=grant, plugin_id=self._plugin_id
            )
        except (KeyboardInterrupt, EOFError):
            print("\n  Setup cancelled; nothing was changed.\n")
            return
        except Exception as exc:
            secrets = (api_key, *_st.profile_ctx_keys(name))
            logger.debug("ctx_checkpoint setup failed: %s", _cp.redacted_traceback(exc, secrets))
            print(f"\n  Setup failed: {_st.redact_error(exc, secrets)}")
            if key_saved:
                print(f"  The API key was saved to .env as {SETUP_API_KEY_ENV};")
                print("  config.yaml was not changed.\n")
            else:
                print("  Nothing was changed.\n")
            return
        self._section.update(_umbrella_settings({**self._section, **_stored_section(settings, self._section)}))
        required = _st.checkpoint_required(_effective_config())
        print("\n  Memory provider: ctx_checkpoint")
        print(f"  ctx MCP server entry: mcp_servers.{name}")
        print(f"  Memory features: {'on' if settings['memory'] else 'off (checkpoints only)'}")
        print(f"  Operating mode: {'required' if required else 'best effort'}")
        granted = _mcp_grant(_effective_config(), self._plugin_id, name)
        if self.transport == "rest":
            unused = "transport rest: the checkpoint calls ctx without Hermes' MCP client, the grant has no effect"
        elif self._call_mcp is None:
            unused = "granted, but this Hermes offers the plugin no call_mcp: no effect"
        else:
            unused = ""
        print(f"  Hermes ends a ctx call the checkpoint gives up on: {'yes' if granted and not unused else 'no'}")
        if granted and unused:
            print(f"   ({unused})")
        if api_key:
            print(f"  API key saved to .env as {SETUP_API_KEY_ENV}")
        print(f"  `hermes ctx_checkpoint status` (or `hermes mcp test {name}`) checks the connection;")
        print("  new sessions use the provider.\n")

    def _prompt_mode(self, *, offer: bool) -> bool | None:
        """Explain both operating modes; after a passing connection test ask for one.
        Returns the new value of ``compression.checkpoint_required``, ``None`` to keep it."""
        current = _st.checkpoint_required(_effective_config())
        print("\n  Operating mode (Hermes' compression.checkpoint_required):")
        print(f"    off: {_st.mode_text(False)}")
        print(f"    on:  {_st.mode_text(True)}")
        if not offer:
            print(f"  Kept at {'on' if current else 'off'}; set compression.checkpoint_required in config.yaml")
            print("  once the connection test passes.")
            return None
        answers, _key = _prompt_setup([_legacy_field(_MODE_FIELD, current)])
        wanted = _switch_value(answers, "checkpoint_required")
        return None if wanted is None or wanted == current else wanted

    def _prompt_grant(self, fields: list[dict[str, Any]], server: str) -> dict[str, Any]:
        """Explain the grant for Hermes' call_mcp (GottZ/ctx#299), name its current state and ask:
        keep (the default), on or off. Returns the answer as form values."""
        granted = _mcp_grant(_effective_config(), self._plugin_id, server)
        print(f"\n  {fields[0]['label']}:")
        print(f"    {fields[0]['description']}")
        print(f"    Now: {'on' if granted else 'off'} (plugins.entries.{self._plugin_id}.mcp_allowlist).")
        answers, _key = _prompt_setup(fields)
        return answers


def register(ctx) -> None:
    """Memory plugin entry point: the provider plus the bundled ``ctx-memory`` skill; on a Hermes
    with access groups also the fields ctx_checkpoint adds to them."""
    call_mcp, plugin_id = _host_call_mcp(ctx)
    ctx.register_memory_provider(CtxCheckpointMemoryProvider(call_mcp=call_mcp, plugin_id=plugin_id or PLUGIN_ID))
    # Access-group fields: detected on the public class (the collector answers every register_*);
    # a host without them is asked nothing. The core keeps them only while this is the home's
    # active provider. A failure here must never cost the provider; it is named, because without
    # the fields the core refuses every restricted group whose profile carries this provider.
    if _access.access_supported():
        try:
            ctx.register_access_fields({name: dict(spec) for name, spec in _access.SCHEMA.items()})
        except Exception as exc:
            logger.warning("ctx_checkpoint: access-group fields not registered: %s", exc)
    # Base blocks: the hook that puts a group's base blocks into its prompt (an ``async def``; its
    # blocking work runs on its own pool). Same detection; a failure costs neither provider nor skill.
    if _access.access_supported():
        try:
            ctx.register_hook(_access.HOOK_NAME, _base_blocks.on_access_group_fields)
        except Exception as exc:
            logger.warning("ctx_checkpoint: base-block hook not registered: %s", exc)
    register_skill = getattr(ctx, "register_skill", None)
    if callable(register_skill) and _SKILL_PATH.is_file():
        try:
            register_skill(
                SKILL_NAME,
                _SKILL_PATH,
                _SKILL_DESCRIPTION,
                {"tags": ["ctx", "memory", "evidence", "knowledge-store"]},
            )
        except Exception as exc:  # a host without skill support must never lose the provider
            logger.debug("ctx_checkpoint: skill registration skipped: %s", exc)


__all__ = ["CtxApiError", "CtxCheckpointError", "CtxCheckpointMemoryProvider", "register"]
