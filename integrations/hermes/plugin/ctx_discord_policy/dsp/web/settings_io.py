"""Global settings of the plugin for the settings page: ``plugins.entries.ctx_discord_policy.settings`` of the
default profile's ``config.yaml`` (the profile that runs the bot; every copy of the plugin reads them there).

They do not live in the policy store. Reading is fail-closed like ``dsp.config`` (an unreadable file shows
defaults and no operator, and nothing can be saved); writing goes through ``hermes_api.set_plugin_settings``
(Hermes' own comment-preserving reader and atomic writer, refuses a managed install, reads back) under the
plugin's configuration lock. A digest of the values read guards against overwriting a change made elsewhere
since the page loaded them.
"""

from __future__ import annotations

import hashlib
import json
import re
from typing import Any, Mapping, Optional

from .. import config
from ..store.schema import HARD_PROMPT_LIMIT, is_snowflake

KEYS: dict[str, dict[str, Any]] = {
    "operators": {"label": "Operators", "kind": "user_list",
                  "help": "Discord users who run in the bot's own profile with its tools, and who alone can "
                          "activate servers and admit members. Settable here or on the host, never from Discord. "
                          "Routes and admin lists follow a change once an operator applies it (/policy → Apply "
                          "configuration, or `hermes ctx-discord-policy apply`) and the gateway restarts."},
    "member_profile_keys": {"label": "Additional settings a member profile may carry", "kind": "key_list",
                            "max_items": 100,
                            "help": "Key paths of a member profile's config.yaml (a path covers what is below it) "
                                    "and env:<NAME> for a name in its .env that the plugin's list does not classify. "
                                    "A member profile passes its check only with keys the plugin knows to be "
                                    "harmless and the ones listed here; a locked setting (hooks, secrets, a proxy, a "
                                    "bot of its own, ...) or one the plugin sets cannot be allowed. Member profiles "
                                    "are checked with the new list from the next check on; members of a server that "
                                    "is not let in yet are let in by an operator's apply."},
    "operator_label": {"label": "Operator label", "kind": "text", "max_length": 100,
                       "help": "How public texts refer to the operator ({operator_label})."},
    "guild_prompt_max_chars": {"label": "Guidance limit", "kind": "int", "min": 0, "max": HARD_PROMPT_LIMIT,
                               "help": f"Upper bound for each server's guidance (hard ceiling {HARD_PROMPT_LIMIT})."},
    "notify_operators": {"label": "Direct-message operators", "kind": "bool",
                         "help": "About activation requests, guidance changes (with the difference) and servers "
                                 "whose members the bot took out by itself (the setting below)."},
    "withdraw_on_lost_second_line": {
        "label": "Take members out when their member profile loses the plugin", "kind": "bool",
        "help": "On: when a member profile loses its config.yaml or the plugin's copy (not installed or not enabled "
                "there), the bot takes that server's member role and conversation channels out of Hermes' Discord "
                "allowlist by itself within about 30 seconds and messages the operators; an apply lets the members "
                "in again once the profile passes its check. Off: nothing is written then, and members' turns run "
                "without the plugin's checks until an operator acts."},
    "member_check_seconds": {
        "label": "Longest check of a member profile (seconds)", "kind": "int", "min": 1,
        "help": "The check runs in a process of its own. One that takes longer is ended, and the profile does not pass: its "
                "members' messages are dropped. Raise it where the host is slow; check-profile says when a check took too "
                "long."},
    "member_check_megabytes": {
        "label": "Most memory for the check of a member profile (MiB)", "kind": "int", "min": 1,
        "help": "What that process may take for data. A check that needs more is ended, and the profile does not pass. An "
                "ordinary profile fits into 144."},
    "frame_prompt": {"label": "Operator frame", "kind": "frame", "max_length": HARD_PROMPT_LIMIT,
                     "help": "Placed before every server's guidance. Empty: the built-in neutral frame."},
    "member_search": {"label": "Member search", "kind": "choice",
                      "choices": [{"value": "auto", "label": "On (prefix search)"}, {"value": "off", "label": "Off"}],
                      "help": "Suggest server members by name when adding operators. Off: user IDs only."},
}
MEMBER_SEARCH = ("auto", "off")

_CONTROL = re.compile(r"[\x00-\x08\x0b\x0c\x0e-\x1f\x7f\x85  ]")
_LINE_BREAK = re.compile(r"[\r\n\x0b\x0c\x85  ]")


class SettingsError(ValueError):
    def __init__(self, field_name: str, message: str) -> None:
        super().__init__(message)
        self.field = field_name


class ConflictingSettings(RuntimeError):
    def __init__(self, current_digest: str) -> None:
        super().__init__("The settings changed since this page loaded them.")
        self.digest = current_digest


class HermesSettings:
    """The default profile's plugin settings through ``hermes_api`` (tests substitute a stand-in with the same
    three methods)."""

    def read_settings(self) -> dict:
        from .. import hermes_api

        settings = hermes_api.plugin_settings(hermes_api.default_root())
        if settings is None:
            raise PermissionError("the default profile's config.yaml cannot be read")
        return dict(settings)

    def write_settings(self, values: dict) -> list:
        """Write under the plugin's configuration lock (the one every operator action holds)."""
        from .. import hermes_api
        from ..managed.ledger import LOCKNAME
        from ..store.file import _file_lock

        root = hermes_api.default_root()
        try:
            with _file_lock(hermes_api.plugin_data_dir(root) / LOCKNAME):
                return hermes_api.set_plugin_settings(root, values)
        except hermes_api.ConfigNotWritable as exc:
            raise PermissionError(str(exc)) from exc

    def settings_changed(self, written: list) -> None:
        from .. import hermes_api

        hermes_api.broadcast_settings_changed(written)


def normalise(raw: Mapping[str, Any]) -> dict[str, Any]:
    """The values the plugin acts on, coerced like ``dsp.config`` does (a wrong type reads as the default)."""
    out: dict[str, Any] = {}
    for key, default in config.DEFAULTS.items():
        if key not in KEYS:
            continue
        value = raw.get(key, default)
        if key == "operators":
            out[key] = config.operator_ids(None, value)     # the policy's own reading, every form
        elif key == "member_profile_keys":
            out[key] = key_entries(value)                    # as written: the page shows what has no effect
        elif isinstance(default, bool):
            out[key] = value if isinstance(value, bool) else default
        elif isinstance(default, int):
            ok = isinstance(value, int) and not isinstance(value, bool)
            if key == "guild_prompt_max_chars":
                out[key] = max(0, min(value, HARD_PROMPT_LIMIT)) if ok else default
            else:                                           # the limits of the check, as config.setting reads them
                out[key] = value if ok and value >= 1 else default
        else:
            out[key] = value if isinstance(value, str) else default
    out["member_search"] = member_search_of(raw)
    return out


def key_entries(raw: Any) -> list[str]:
    """Every entry of a raw ``member_profile_keys`` value as text, in order and each once (also the ones that allow
    nothing: :func:`read` names those); none when the value cannot be read."""
    try:
        values, _ = config.list_entries(raw)
    except config.UnreadableList:
        return []
    out: dict[str, None] = {}
    for value in values:
        text = value.strip() if isinstance(value, str) else str(value)
        if text:
            out[text] = None
    return list(out)


def member_search_of(raw: Any) -> str:
    """``auto`` only when the setting says exactly that (or is absent); anything else is ``off``. YAML reads
    an unquoted ``off`` as False, and a value nobody can interpret must not switch Discord lookups on."""
    search = raw.get("member_search", "auto") if isinstance(raw, Mapping) else None
    return "auto" if search == "auto" else "off"


def digest(values: Mapping[str, Any]) -> str:
    return hashlib.sha256(json.dumps(values, sort_keys=True, ensure_ascii=False).encode("utf-8")).hexdigest()


def read(backend: Any) -> dict[str, Any]:
    """``{values, digest, readable, error}``. Unreadable configuration ⇒ defaults, ``readable`` False."""
    try:
        raw = backend.read_settings()
    except Exception as exc:
        values = normalise({})
        values["operators"] = []
        return {"values": values, "digest": digest({"unreadable": True}), "readable": False,
                "error": f"The Hermes configuration could not be read ({type(exc).__name__}). Nothing can be "
                         "saved here until config.yaml is fixed."}
    values = normalise(raw)
    keys = config.key_list(None, raw.get("member_profile_keys"))
    return {"values": values, "digest": digest(values), "readable": True, "error": None,
            "ineffective": {"member_profile_keys": [{"entry": e, "why": w} for e, w in keys.ignored]}}


def validate(values: Any) -> dict[str, Any]:
    """Check a set of changes before anything is written."""
    if not isinstance(values, Mapping) or not values:
        raise SettingsError("values", "No settings given.")
    clean: dict[str, Any] = {}
    for key, value in values.items():
        if key not in KEYS:
            raise SettingsError(str(key), f"{key} is not a setting of this plugin.")
        if key == "operators":
            if not isinstance(value, list) or len(value) > 100:
                raise SettingsError(key, "Operators must be a list of at most 100 Discord user IDs.")
            ids: list[str] = []
            for entry in value:
                text = str(entry).strip() if isinstance(entry, (str, int)) and not isinstance(entry, bool) else ""
                if not is_snowflake(text):
                    raise SettingsError(key, f"{entry!r} is not a Discord user ID (17–20 digits).")
                if text not in ids:
                    ids.append(text)
            # Stored as the text form Hermes' own settings form edits (the manifest declares no type for it);
            # config.list_entries reads it back as these ids (an id has neither a comma nor a bracket).
            clean[key] = config.entries_text(ids)
        elif key == "member_profile_keys":
            if not isinstance(value, list) or len(value) > 100 or not all(isinstance(v, str) for v in value):
                raise SettingsError(key, "Additional settings must be a list of at most 100 key paths or env:<NAME>.")
            # The text form Hermes' own settings form edits, like operators (the manifest declares no type). What is
            # checked is what every reader splits that text into (config.list_entries), not the entries as sent.
            try:
                text = config.entries_text([v.strip() for v in value if v.strip()])
            except ValueError as exc:
                raise SettingsError(key, f"{exc}.") from None
            checked = config.split_keys(config.list_entries(text)[0])
            if checked.ignored:
                entry, why = checked.ignored[0]
                raise SettingsError(key, f"{entry} cannot be allowed: {why}.")
            clean[key] = config.entries_text(list(checked.entries))
        elif key == "guild_prompt_max_chars":
            if isinstance(value, bool) or not isinstance(value, int) or not 0 <= value <= HARD_PROMPT_LIMIT:
                raise SettingsError(key, f"The guidance limit must be a whole number from 0 to {HARD_PROMPT_LIMIT}.")
            clean[key] = value
        elif key in ("member_check_seconds", "member_check_megabytes"):
            if isinstance(value, bool) or not isinstance(value, int) or value < 1:
                raise SettingsError(key, "A limit of the check is a whole number from 1 on.")
            clean[key] = value
        elif key in ("notify_operators", "withdraw_on_lost_second_line"):
            if not isinstance(value, bool):
                raise SettingsError(key, "Expected on or off.")
            clean[key] = value
        elif key == "operator_label":
            if not isinstance(value, str) or _LINE_BREAK.search(value) or _CONTROL.search(value) \
                    or len(value) > 100 or not value.strip():
                raise SettingsError(key, "The operator label must be one line of 1–100 characters.")
            clean[key] = value
        elif key == "member_search":
            if value not in MEMBER_SEARCH:
                raise SettingsError(key, "Member search is auto or off.")
            clean[key] = value
        elif key == "frame_prompt":
            if not isinstance(value, str) or _CONTROL.search(value) or len(value) > HARD_PROMPT_LIMIT:
                raise SettingsError(key, f"The operator frame must be text of at most {HARD_PROMPT_LIMIT} characters "
                                         "without control characters.")
            clean[key] = value
    return clean


def prompt_cap(backend: Any) -> int:
    return int(read(backend)["values"]["guild_prompt_max_chars"])


def assemble_settings(backend: Any) -> dict[str, Any]:
    """The settings mapping ``prompts.assemble`` expects."""
    values = read(backend)["values"]
    return {k: values[k] for k in ("frame_prompt", "operator_label", "guild_prompt_max_chars")}


def operator_count(backend: Any) -> tuple[int, bool]:
    state = read(backend)
    return len(state["values"]["operators"]), bool(state["readable"])


def member_search_mode(backend: Any) -> str:
    """The operator's member_search setting; ``off`` while the configuration cannot be read."""
    state = read(backend)
    return str(state["values"]["member_search"]) if state["readable"] else "off"


def keys() -> list[dict[str, Any]]:
    return [{"key": k, **v} for k, v in KEYS.items()]


def write(backend: Any, expected_digest: Optional[str], values: Any) -> dict[str, Any]:
    """Validate, compare the digest with a fresh read, write, announce. Raises on refusal. ``apply_needed``:
    the operator list changed, so routes and admin lists differ until an operator applies."""
    clean = validate(values)
    current = read(backend)
    if not current["readable"]:
        raise PermissionError(current["error"])
    if expected_digest != current["digest"]:
        raise ConflictingSettings(current["digest"])
    written = backend.write_settings(clean)
    backend.settings_changed(written)
    after = read(backend)
    return {"values": after["values"], "digest": after["digest"], "written": sorted(written),
            "apply_needed": after["values"]["operators"] != current["values"]["operators"],
            "ineffective": after.get("ineffective") or {}}
