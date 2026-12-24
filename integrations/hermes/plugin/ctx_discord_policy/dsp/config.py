"""Operator-level settings from the Hermes configuration of the default profile.

The operator list is the single source of tool authority. It is read from the default profile's
``config.yaml`` (``plugins.entries.ctx_discord_policy.settings``) on every decision; the parsed file is cached by
its signature, so an edit applies to the next turn without a restart. Every profile instance of the plugin
(the bot's, a member profile's) reads the same file. Nothing in Discord and nothing in the plugin's own state
can add an operator.

``member_profile_keys`` is read the same way: the key paths (and ``env:<NAME>`` names) the operator allows a
member profile to carry besides the plugin's allowlist (:func:`member_profile_key_list`). Every check of a member
profile takes it through one door, :func:`dsp.manage.check_member_profile`.
"""

from __future__ import annotations

import json
import logging
import os
from dataclasses import dataclass
from typing import Any, Callable, Optional

from .store.schema import HARD_PROMPT_LIMIT, is_snowflake

logger = logging.getLogger("ctx_discord_policy")

Reader = Callable[[os.PathLike, str, Any], Any]

DEFAULTS: dict[str, Any] = {
    "operators": [],
    "member_profile_keys": [],
    "frame_prompt": "",
    "operator_label": "the operator",
    "guild_prompt_max_chars": 6000,
    "notify_operators": True,
    "member_search": "auto",
    "withdraw_on_lost_second_line": True,      # dsp.managed.withdraw.SETTING
    "member_check_seconds": 120,               # dsp.managed.checker: measured, README "Limits of the check"
    "member_check_megabytes": 512,
    "member_second_hermes": "",                # dsp.second.profiles.SETTING: a list, as text
}

_reader: Optional[Reader] = None
_warned: set[tuple[str, str]] = set()


def _default_reader(home: os.PathLike, key: str, default: Any) -> Any:
    from . import hermes_api

    settings = hermes_api.plugin_settings(hermes_api.default_root())
    if settings is None:
        raise RuntimeError("the default profile's config.yaml cannot be read")
    return settings.get(key, default)


def set_reader(reader: Optional[Reader]) -> None:
    """Install how settings are read: ``reader(home, key, default)`` (bootstrap installs the Hermes one)."""
    global _reader
    _reader = reader


def _raw(home: os.PathLike, key: str) -> Any:
    return (_reader or _default_reader)(home, key, DEFAULTS[key])


def raw_setting(home: os.PathLike, key: str) -> Any:
    """A setting as it is written; raises where the configuration cannot be read."""
    return _raw(home, key)


def _warn_once(home: os.PathLike, message: str) -> None:
    key = (str(home), message)
    if key not in _warned:
        _warned.add(key)
        logger.warning("ctx_discord_policy: %s", message)


def operator_list(home: os.PathLike) -> tuple[frozenset[str], bool]:
    """``(operators, readable)`` for the bot owned by ``home``.

    ``readable`` is False when the Hermes configuration could not be read (the reader raises, for example
    while Hermes serves a fallback copy of a broken ``config.yaml``): then nobody is an operator, and an
    interface must say so instead of presenting it as "no operator configured". Fails closed either way.
    """
    try:
        raw = _raw(home, "operators")
    except Exception:
        logger.exception("ctx_discord_policy: reading settings.operators failed; no operator this turn")
        return frozenset(), False
    return frozenset(operator_ids(home, raw)), True


def operators(home: os.PathLike) -> frozenset[str]:
    """Discord user ids with tool authority for the bot owned by ``home``. Fails closed: any reading
    problem yields no operator (public lanes only)."""
    return operator_list(home)[0]


class UnreadableList(ValueError):
    """A list setting whose value has none of the forms :func:`list_entries` reads."""


def list_entries(raw: Any) -> tuple[list[Any], bool]:
    """``(entries, as_text)`` of a list setting (``operators``), for every reader of it.

    * a YAML list: its items (what ``hermes config set … '["<id>"]'`` and earlier versions write);
    * text, the form Hermes' settings form saves: the parts between commas, whitespace around each removed,
      empty parts dropped (``"a, b,"`` → ``a``, ``b``); text that starts with ``[`` is read as a JSON list
      (``'["a", "b"]'``, what the earlier JSON editor of that form took);
    * a whole number: one entry (``hermes config set`` reads a single ID as a number);
    * absent or null: no entry.

    ``as_text`` is True for text and a whole number. Raises :class:`UnreadableList` for anything else (a mapping,
    a boolean, a float, text starting with ``[`` that is no JSON list or nests too deep to decode); each
    setting reads that on its closed side. What counts as an entry is the setting's own rule.
    """
    if raw is None:
        return [], False
    if isinstance(raw, (list, tuple)):
        return list(raw), False
    if isinstance(raw, int) and not isinstance(raw, bool):
        return [raw], True
    if not isinstance(raw, str):
        raise UnreadableList(f"a {type(raw).__name__} is neither a list nor text")
    text = raw.strip()
    if text.startswith("["):
        try:
            parsed = json.loads(text)
        except (ValueError, RecursionError):    # json.loads raises RecursionError on very deep nesting
            raise UnreadableList("text starting with [ is no JSON list") from None
        return parsed, True    # JSON text starting with [ that parses is always a list
    return [part.strip() for part in text.split(",") if part.strip()], True


def entries_text(entries: list[str]) -> str:
    """The text form the settings page stores a list setting in (what Hermes' settings form edits): ``entries``
    joined by ", ", such that :func:`list_entries` reads it back as exactly ``entries``. Raises ``ValueError``
    naming the first entry it would not keep: one with a comma (read as two) or one starting with ``[`` (as the
    first entry, the whole text would be read as JSON; refused anywhere, so removing an entry before it cannot make
    it first)."""
    for entry in entries:
        if "," in entry:
            raise ValueError(f"{entry} contains a comma, which separates entries (add each one on its own)")
        if entry.strip().startswith("["):
            raise ValueError(f"{entry} starts with [, which would make the list read as JSON (no key path or id "
                             "starts with it)")
    text = ", ".join(entry.strip() for entry in entries)
    if list_entries(text)[0] != [entry.strip() for entry in entries if entry.strip()]:
        raise ValueError("the entries would not read back as written")
    return text


def operator_ids(home: Any, raw: Any) -> list[str]:
    """The Discord user ids of a raw ``settings.operators`` value, in order, each once (fails closed: an
    entry that is no user id counts for nobody, an unreadable value means no operator; both are logged)."""
    try:
        entries, _ = list_entries(raw)
    except UnreadableList as exc:
        _warn_once(home, f"settings.operators: {exc}; no operator until it is fixed (Discord user ids, "
                         "separated by commas)")
        return []
    out: dict[str, None] = {}    # insertion-ordered set
    for entry in entries:
        value = str(entry) if isinstance(entry, int) and not isinstance(entry, bool) else entry
        if isinstance(value, str) and is_snowflake(value.strip()):
            out[value.strip()] = None
        else:
            _warn_once(home, f"settings.operators: ignoring {entry!r} (not a Discord user id)")
    return list(out)


@dataclass(frozen=True)
class KeyList:
    """The operator's ``member_profile_keys``: ``entries`` in effect (dotted key paths or prefixes the allowlist
    does not classify, ``env:<NAME>`` names), ``ignored`` as ``(entry, why it allows nothing)``, ``readable``
    False when the setting could not be read (then nothing is allowed)."""
    entries: tuple[str, ...] = ()
    ignored: tuple[tuple[str, str], ...] = ()
    readable: bool = True


def member_profile_key_list(home: os.PathLike) -> KeyList:
    """``member_profile_keys`` of the bot owned by ``home``: what the operator additionally allows a member
    profile to carry (:mod:`dsp.managed.allowed`). Fails closed: a value that cannot be read allows nothing."""
    try:
        raw = _raw(home, "member_profile_keys")
    except Exception:
        logger.exception("ctx_discord_policy: reading settings.member_profile_keys failed; no additional key this "
                         "turn")
        return KeyList(readable=False)
    return key_list(home, raw)


def key_list(home: Any, raw: Any) -> KeyList:
    """The :class:`KeyList` of a raw ``settings.member_profile_keys`` value (every form :func:`list_entries`
    reads); each entry that allows nothing is logged once."""
    try:
        values, _ = list_entries(raw)
    except UnreadableList as exc:
        _warn_once(home, f"settings.member_profile_keys: {exc}; no additional key until it is fixed (dotted key "
                         "paths or env:<NAME>, separated by commas)")
        return KeyList(ignored=((str(raw)[:80], f"unreadable: {exc}"),), readable=False)
    result = split_keys(values)
    for entry, why in result.ignored:
        _warn_once(home, f"settings.member_profile_keys: ignoring {entry!r} ({why})")
    return result


def split_keys(values: list[Any]) -> KeyList:
    """The entries of a ``member_profile_keys`` list that allow something, in order and each once, and the others
    with why (:func:`dsp.managed.allowed.unlock_problem`, and the ``.env`` names the allowlist locks before it
    looks at the operator's list). No logging: the settings page validates input with it."""
    from . import hermes_api
    from .managed import allowed, restricted

    platforms = hermes_api.platform_names()
    categories, terminal = restricted.env_categories()
    entries: dict[str, None] = {}      # insertion-ordered set
    ignored: list[tuple[str, str]] = []
    for value in values:
        text = value.strip() if isinstance(value, str) else ""
        why = allowed.unlock_problem(text, platforms=platforms) if text else \
            f"{value!r} is not a dotted key path or env:<NAME>"
        name = text[len(allowed.ENV_PREFIX):] if text.startswith(allowed.ENV_PREFIX) else ""
        if not why and name and categories.get(name) == allowed.ENV_MESSAGING:
            # allowed.env_finding locks these before it looks at the list: say so instead of counting it
            why = f"{name} is locked: a platform adapter's setting or credential (a bot of the profile's own)"
        elif not why and name and (name == "TERMINAL_ENV" or terminal.get(name) == "backend"):
            why = f"{name} is decided by its value: only local is allowed"
        if why:
            ignored.append((str(value), why))
        else:
            entries[text] = None
    return KeyList(tuple(entries), tuple(ignored))


def member_profile_keys(home: os.PathLike) -> tuple[str, ...]:
    """The entries of ``member_profile_keys`` in effect (none when the setting cannot be read)."""
    return member_profile_key_list(home).entries


def is_operator(home: os.PathLike, user_id: Any) -> bool:
    uid = str(user_id or "").strip()
    return bool(uid) and uid in operators(home)


def setting(home: os.PathLike, key: str) -> Any:
    """A non-authority setting, type-checked against its default (wrong type -> default + warning)."""
    default = DEFAULTS[key]
    try:
        value = _raw(home, key)
    except Exception:
        logger.exception("ctx_discord_policy: reading settings.%s failed", key)
        return default
    if isinstance(default, bool):
        ok = isinstance(value, bool)
    elif isinstance(default, int):
        ok = isinstance(value, int) and not isinstance(value, bool)
    else:
        ok = isinstance(value, type(default))
    if not ok:
        _warn_once(home, f"settings.{key} has the wrong type; using {default!r}")
        return default
    if key in ("member_check_seconds", "member_check_megabytes") and value < 1:
        _warn_once(home, f"settings.{key} is a number from 1 on (there is no check without a limit); using {default!r}")
        return default
    if key == "guild_prompt_max_chars":
        return max(0, min(value, HARD_PROMPT_LIMIT))
    return value
