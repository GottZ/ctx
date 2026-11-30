"""Schema v2 of the per-guild policy state and its validation (v1 documents are migrated, ``migrate.py``).

Deliberately absent: any field that maps to authority. Who is an operator comes only from the Hermes
configuration (``plugins.entries.ctx_discord_policy.settings.operators``); the stored state can switch
catalog lanes on or off and fill their parameter lists, nothing more. Unknown keys are refused on every
write path and dropped (with a reported problem) when a file is read.
"""

from __future__ import annotations

import copy
import re
from typing import Any, Callable, Optional

SCHEMA_VERSION = 2

# pending: routes written, members not let in yet (a gateway restart, then an operator finishes);
# active: members let in through the member role; paused: members out, routes kept.
STATES = ("unbound", "pending", "active", "paused")
MANAGER_MODES = ("discord_admins", "role", "operators_only")
DEFAULT_GREETINGS = ("hey", "hi", "yo", "ok", "okay", "please")
DEFAULT_LANGUAGE = "the language of the message"
HARD_PROMPT_LIMIT = 20000          # absolute ceiling; the operator setting guild_prompt_max_chars caps lower
PROMPT_HISTORY = 10
AUDIT_RING = 500

_SNOWFLAKE = re.compile(r"[1-9][0-9]{5,19}")
_CONTROL = re.compile(r"[\x00-\x08\x0b\x0c\x0e-\x1f\x7f\x85\u2028\u2029]")
_LINE_BREAK = re.compile(r"[\n\r\x0b\x0c\x1c-\x1e\x85\u2028\u2029]")


class SchemaError(ValueError):
    """A value or key that the schema does not allow (message names the path)."""


def is_snowflake(value: Any) -> bool:
    return isinstance(value, str) and bool(_SNOWFLAKE.fullmatch(value))


def snowflake(value: Any) -> Optional[str]:
    """Canonical Discord id string, or None for anything that is not a plain positive integer id."""
    text = str(value if value is not None else "").strip()
    if text.isdigit() and 0 < len(text) <= 20 and not text.startswith("0"):
        return text
    if isinstance(value, int) and not isinstance(value, bool) and value > 0:
        return str(value)
    return None


# --- profiles of a server (4.0) ---------------------------------------------------------------------
# ``profiles.members``: the restricted Hermes profile members' turns run in (``None``: the bot's general
# member profile); ``profiles.operators``: where the operators' turns in this server run (``None``: the
# default profile). Neither maps to authority: the operator list lives in the Hermes configuration, and a
# member profile is used only after the configuration manager's check (``managed.restricted``).

# Hermes' profile id rule (hermes_constants.PROFILE_ID_RE), mirrored so unit tests run without Hermes.
PROFILE_ID = re.compile(r"[a-z0-9][a-z0-9_-]{0,63}")


def profiles_defaults() -> dict[str, Any]:
    return {"members": None, "operators": None, "set_by": None, "set_at": None}


def _profile_name(path: str, value: Any) -> str:
    if not isinstance(value, str) or not PROFILE_ID.fullmatch(value):
        raise SchemaError(f"{path}: not a Hermes profile name (lowercase letters, digits, '-' or '_')")
    return value


def _member_profile(path: str, value: Any) -> str:
    value = _profile_name(path, value)
    if value == "default":
        raise SchemaError(f"{path}: the default profile cannot run members' turns")
    return value




def guild_defaults() -> dict[str, Any]:
    """Defaults of a server the operator activates: direct address only, no conversation channel, members
    may read the current channel's recent messages, no member role chosen yet."""
    return {
        "state": "unbound",
        "rev": 0,
        "bound_by": None,
        "bound_at": None,
        "identity": {"bot_name": "", "wake_names": []},
        "conversation": {"ambient_channels": [], "excluded_channels": [], "language": DEFAULT_LANGUAGE},
        "prompts": {"guild": "", "guild_in_operator_lane": False, "history": [], "template_overrides": {}},
        "lanes": {"channel_history": {"enabled": True, "max_limit": 100}, "permalink_hydration": True},
        "operator_lane": {"channel_hydration": False},
        "managers": {"mode": "discord_admins", "role_ids": []},
        "audit_channel": None,
        "admission": {"member_role": None},
        "profiles": profiles_defaults(),
        "updated_by": None,
        "updated_at": None,
    }


def empty_document() -> dict[str, Any]:
    return {"schema": SCHEMA_VERSION, "bots": {}, "audit": []}


# ── field validators ─────────────────────────────────────────────────────────────────────────────


def _text(limit: int, *, single_line: bool = True, allow_empty: bool = True) -> Callable[[str, Any], str]:
    def check(path: str, value: Any) -> str:
        if not isinstance(value, str):
            raise SchemaError(f"{path}: expected text")
        if single_line and _LINE_BREAK.search(value):
            raise SchemaError(f"{path}: must be one line")
        if _CONTROL.search(value.replace("\n", "").replace("\r", "") if not single_line else value):
            raise SchemaError(f"{path}: control characters are not allowed")
        if len(value) > limit:
            raise SchemaError(f"{path}: longer than {limit} characters")
        if not allow_empty and not value.strip():
            raise SchemaError(f"{path}: must not be empty")
        return value
    return check


def _bool(path: str, value: Any) -> bool:
    if not isinstance(value, bool):
        raise SchemaError(f"{path}: expected true/false")
    return value


def _choice(options: tuple) -> Callable[[str, Any], Any]:
    def check(path: str, value: Any) -> Any:
        if value not in options:
            raise SchemaError(f"{path}: must be one of {', '.join(map(str, options))}")
        return value
    return check


def _snowflake(path: str, value: Any) -> str:
    if isinstance(value, int) and not isinstance(value, bool):
        value = str(value)
    if not is_snowflake(value):
        raise SchemaError(f"{path}: expected a Discord id")
    return value


def _optional(check: Callable[[str, Any], Any]) -> Callable[[str, Any], Any]:
    def wrapped(path: str, value: Any) -> Any:
        return None if value is None else check(path, value)
    return wrapped


def _list(item: Callable[[str, Any], Any], limit: int, *, unique: bool = True) -> Callable[[str, Any], list]:
    def check(path: str, value: Any) -> list:
        if not isinstance(value, list):
            raise SchemaError(f"{path}: expected a list")
        if len(value) > limit:
            raise SchemaError(f"{path}: at most {limit} entries")
        out = [item(f"{path}[{i}]", v) for i, v in enumerate(value)]
        if unique:
            seen: list = []
            for entry in out:
                if entry not in seen:
                    seen.append(entry)
            out = seen
        return out
    return check


def _int_range(low: int, high: int) -> Callable[[str, Any], int]:
    def check(path: str, value: Any) -> int:
        if isinstance(value, bool) or not isinstance(value, int) or not low <= value <= high:
            raise SchemaError(f"{path}: expected an integer {low}..{high}")
        return value
    return check


def _history(path: str, value: Any) -> dict[str, Any]:
    if not isinstance(value, dict) or set(value) != {"sha256", "by", "at", "text"}:
        raise SchemaError(f"{path}: expected {{sha256, by, at, text}}")
    return {"sha256": _text(64)(f"{path}.sha256", value["sha256"]), "by": _text(64)(f"{path}.by", value["by"]),
            "at": _text(40)(f"{path}.at", value["at"]),
            "text": _text(HARD_PROMPT_LIMIT, single_line=False)(f"{path}.text", value["text"])}


def _overrides(path: str, value: Any) -> dict[str, str]:
    if not isinstance(value, dict) or len(value) > 16:
        raise SchemaError(f"{path}: expected a mapping of at most 16 templates")
    out = {}
    for key, text in value.items():
        if not isinstance(key, str) or not re.fullmatch(r"[a-z][a-z0-9_]{0,40}", key):
            raise SchemaError(f"{path}: bad template name {key!r}")
        out[key] = _text(8000, single_line=False)(f"{path}.{key}", text)
    return out


_GUILD_FIELDS: dict[str, Any] = {
    "state": _choice(STATES),
    "rev": _int_range(0, 2**62),
    "bound_by": _optional(_text(64)),
    "bound_at": _optional(_text(40)),
    "identity": {
        "bot_name": _text(32),
        "wake_names": _list(_text(32, allow_empty=False), 5),
    },
    "conversation": {
        "ambient_channels": _list(_snowflake, 100),
        "excluded_channels": _list(_snowflake, 100),
        "language": _text(100, allow_empty=False),
    },
    "prompts": {
        "guild": _text(HARD_PROMPT_LIMIT, single_line=False),
        "guild_in_operator_lane": _bool,
        "history": _list(_history, PROMPT_HISTORY, unique=False),
        "template_overrides": _overrides,
    },
    "lanes": {
        "channel_history": {"enabled": _bool, "max_limit": _int_range(1, 100)},
        "permalink_hydration": _bool,
    },
    "operator_lane": {"channel_hydration": _bool},
    "managers": {"mode": _choice(MANAGER_MODES), "role_ids": _list(_snowflake, 25)},
    "audit_channel": _optional(_snowflake),
    # the role whose holders are let in (the server's own id is its @everyone role); None: not chosen
    "admission": {"member_role": _optional(_snowflake)},
    "profiles": {
        "members": _optional(_member_profile),
        "operators": _optional(_profile_name),
        "set_by": _optional(_text(64)),
        "set_at": _optional(_text(40)),
    },
    "updated_by": _optional(_text(64)),
    "updated_at": _optional(_text(40)),
}


def field_paths(spec: dict[str, Any] = _GUILD_FIELDS, prefix: str = "") -> list[str]:
    """Every leaf path of the guild schema (used by tests that pin the absence of authority fields)."""
    out = []
    for key, sub in spec.items():
        path = f"{prefix}{key}"
        out.extend(field_paths(sub, path + ".") if isinstance(sub, dict) else [path])
    return out


def _validate(spec: dict[str, Any], value: Any, path: str, strict: bool, problems: list[str],
              defaults: dict[str, Any]) -> dict[str, Any]:
    if not isinstance(value, dict):
        raise SchemaError(f"{path or 'guild'}: expected a mapping")
    out = copy.deepcopy(defaults)
    for key, raw in value.items():
        sub = spec.get(key)
        sub_path = f"{path}.{key}" if path else key
        if sub is None:
            if strict:
                raise SchemaError(f"{sub_path}: unknown setting")
            problems.append(f"{sub_path}: unknown setting dropped")
            continue
        if isinstance(sub, dict):
            out[key] = _validate(sub, raw, sub_path, strict, problems, defaults[key])
        else:
            try:
                out[key] = sub(sub_path, raw)
            except SchemaError as exc:
                if strict:
                    raise
                problems.append(f"{exc} (default kept)")
    return out


def validate_guild(value: Any, *, strict: bool = True, prompt_cap: int = HARD_PROMPT_LIMIT) -> tuple[dict, list]:
    """Return ``(normalised guild, problems)``. ``strict`` raises on the first problem (write paths)."""
    problems: list[str] = []
    guild = _validate(_GUILD_FIELDS, value, "", strict, problems, guild_defaults())
    cap = max(0, min(int(prompt_cap), HARD_PROMPT_LIMIT))
    if len(guild["prompts"]["guild"]) > cap:
        message = f"prompts.guild: longer than the configured limit of {cap} characters"
        if strict:
            raise SchemaError(message)
        problems.append(message + " (truncated)")
        guild["prompts"]["guild"] = guild["prompts"]["guild"][:cap]
    return guild, problems


# ── S-INT: revision epochs of deleted guilds ─────────────────────────────────────────────────────────
# ``bots.<bot>.purged`` = {guild id: revision its purge left}. A guild created again continues from there,
# so a revision a panel showed before the purge never matches again (no ABA through purge + reactivate).
PURGED_KEY = "purged"
# ``bots.<bot>.general_profile``: the member profile of the catch-all route (everyone the bot admits who is not
# an operator and has no server route of their own lands there).
GENERAL_PROFILE_KEY = "general_profile"


def validate_purged(path: str, value: Any) -> dict[str, int]:
    if not isinstance(value, dict):
        raise SchemaError(f"{path}: expected a mapping of guild ids to revisions")
    out = {}
    for guild_id, rev in value.items():
        if not is_snowflake(guild_id):
            raise SchemaError(f"{path}.{guild_id}: not a Discord id")
        out[guild_id] = _GUILD_FIELDS["rev"](f"{path}.{guild_id}", rev)
    return out


def validate_document(doc: Any, *, strict: bool = True) -> tuple[dict[str, Any], list[str]]:
    """Validate a whole v2 document.

    ``strict`` (default, every read of a v1 file): any invalid value or unknown key raises, so the store
    treats the file as corrupt (no member is let in, never rewritten) instead of silently replacing a
    restrictive value with a wider default. ``strict=False`` only for reading a newer schema (downgrade),
    whose snapshot is read-only and pauses every guild anyway."""
    if not isinstance(doc, dict):
        raise SchemaError("document: expected a mapping")
    if doc.get("schema") != SCHEMA_VERSION:
        raise SchemaError(f"document: schema {doc.get('schema')!r} is not {SCHEMA_VERSION}")
    bots = doc.get("bots", {})
    if not isinstance(bots, dict):
        raise SchemaError("bots: expected a mapping")
    problems: list[str] = []
    out = empty_document()
    for bot_id, bot in bots.items():
        if not is_snowflake(bot_id) or not isinstance(bot, dict) or not isinstance(bot.get("guilds", {}), dict):
            raise SchemaError(f"bots.{bot_id}: malformed")
        guilds = {}
        for guild_id, guild in bot.get("guilds", {}).items():
            if not is_snowflake(guild_id):
                raise SchemaError(f"bots.{bot_id}.guilds.{guild_id}: not a Discord id")
            clean, issues = validate_guild(guild, strict=strict)
            problems.extend(f"bots.{bot_id}.guilds.{guild_id}.{p}" for p in issues)
            guilds[guild_id] = clean
        extra = set(bot) - {"guilds", PURGED_KEY, GENERAL_PROFILE_KEY}
        if extra and strict:
            raise SchemaError(f"bots.{bot_id}: unknown setting {sorted(extra)[0]}")
        problems.extend(f"bots.{bot_id}.{k}: unknown setting dropped" for k in sorted(extra))
        out["bots"][bot_id] = {"guilds": guilds}
        general = bot.get(GENERAL_PROFILE_KEY)
        if general is not None:
            out["bots"][bot_id][GENERAL_PROFILE_KEY] = _member_profile(f"bots.{bot_id}.{GENERAL_PROFILE_KEY}",
                                                                       general)
        if PURGED_KEY in bot:
            try:
                purged = validate_purged(f"bots.{bot_id}.{PURGED_KEY}", bot[PURGED_KEY])
            except SchemaError as exc:
                if strict:
                    raise
                problems.append(f"{exc} (dropped)")
                purged = {}
            if purged:
                out["bots"][bot_id][PURGED_KEY] = purged
    audit = doc.get("audit", [])
    out["audit"] = [a for a in audit if isinstance(a, dict)][-AUDIT_RING:] if isinstance(audit, list) else []
    extra = set(doc) - {"schema", "bots", "audit"}
    if extra and strict:
        raise SchemaError(f"document: unknown setting {sorted(extra)[0]}")
    problems.extend(f"{k}: unknown setting dropped" for k in sorted(extra))
    return out, problems
