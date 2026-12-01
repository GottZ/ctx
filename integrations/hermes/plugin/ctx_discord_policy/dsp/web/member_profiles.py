"""Suggestion routes of the settings page for member profiles: the settings an operator may additionally allow
(``member_profile_keys``). Read-only; none of it is authority — what is saved is validated by
``settings_io.validate`` (``allowed.unlock_problem``) and read by every check through ``dsp.config``.

Suggested are the key paths the plugin's allowlist does not classify (never a locked path or one the plugin
sets): every top-level key of the running Hermes' ``DEFAULT_CONFIG`` and the keys one level below it (a block
whose keys are classified one by one is offered key by key), the deliberately unclassified keys
(``allowed.UNCLASSIFIED_KNOWN``) with their reason, and what the policy's member profiles carry today, which comes
first. ``.env`` names are offered as ``env:<NAME>`` where a member profile's ``.env`` sets one the allowlist does
not classify (names only, never values).
"""

from __future__ import annotations

from pathlib import Path
from typing import Any, Optional

from .responses import WebResponse, ok

DEPTH = 2          # a suggestion names a key and at most one level below it


def _carried(root: Path) -> tuple[dict[str, set[str]], dict[str, set[str]]]:
    """``(key path -> profiles, env:<NAME> -> profiles)``: what the policy's member profiles carry that the
    allowlist itself does not let through. The operator's own entries are left out on purpose (``unlocked=()``):
    a key they already allowed is still one the profile carries."""
    from .. import hermes_api, manage
    from ..managed import allowed, restricted

    paths: dict[str, set[str]] = {}
    names: dict[str, set[str]] = {}
    for name in sorted(manage.member_profiles(root)):
        if not hermes_api.valid_profile_name(name) or name == "default" or not hermes_api.profile_exists(name, root):
            continue
        home = hermes_api.profile_home(name, root)
        config = hermes_api.read_config_plain(home)
        if isinstance(config, dict):
            for finding in allowed.findings(config, context=restricted.context(home), unlocked=()):
                if finding.unlockable:
                    paths.setdefault(_suggested(finding.path), set()).add(name)
        for finding in restricted.env_check(home, unlocked=()):
            if finding.unlockable:
                names.setdefault(finding.path, set()).add(name)
    return paths, names


def key_suggestions(root: Path) -> dict[str, Any]:
    """``{hermes, note, suggestions: [{key, kind, why, carried_by}]}``: carried first, then the deliberately
    unclassified ones, then the rest, each group by name."""
    from .. import hermes_api
    from ..managed import allowed

    platforms = hermes_api.platform_names()
    out: dict[str, dict[str, Any]] = {}

    def offer(path: str, *, kind: str = "path", why: str = "") -> Optional[dict[str, Any]]:
        if allowed.unlock_problem(path, platforms=platforms) is not None:
            return None
        if kind == "path" and allowed.classify(path, platforms=platforms) != allowed.UNCLASSIFIED:
            return None
        entry = out.setdefault(path, {"key": path, "kind": kind, "why": "", "carried_by": []})
        if why and not entry["why"]:
            entry["why"] = why
        return entry

    defaults = hermes_api.default_config_paths()
    if defaults is not None:
        # A block with classified keys is offered key by key, never as a whole (its prefix would cover every key a
        # newer Hermes adds to it).
        mixed = {p.split(".", 1)[0] for p in defaults if "." in p
                 and allowed.classify(p, platforms=platforms) != allowed.UNCLASSIFIED}
        mixed |= set(allowed.rules_for(platforms).by_head) | {path[0] for path in allowed.REQUIRED_VALUES}
        for path in defaults:
            if "." in path or path not in mixed:
                offer(path, why=_known_why(path))
    for path, why in allowed.UNCLASSIFIED_KNOWN.items():
        offer(path, why=why)
    paths, names = _carried(root)
    for path, profiles in paths.items():
        entry = offer(path, why=_known_why(path))
        if entry is not None:
            entry["carried_by"] = sorted(profiles)
    for name, profiles in names.items():
        entry = offer(name, kind="env")
        if entry is not None:
            entry["carried_by"] = sorted(profiles)
    rows = sorted(out.values(), key=lambda e: (not e["carried_by"], not e["why"], e["kind"] != "path", e["key"]))
    note = None if defaults is not None else (
        "Hermes' own list of settings cannot be read here: only the keys the plugin deliberately leaves to you and "
        "the ones your member profiles carry are suggested. Any other key path can be typed.")
    return {"hermes": defaults is not None, "note": note, "suggestions": rows}


def _suggested(path: str) -> str:
    """The entry offered for a finding at ``path``: the deliberately unclassified key it lies in, else the path cut
    to :data:`DEPTH` segments."""
    from ..managed import allowed

    parts = allowed.split(path)
    for size in range(1, len(parts) + 1):
        if ".".join(parts[:size]) in allowed.UNCLASSIFIED_KNOWN:
            return ".".join(parts[:size])
    return ".".join(parts[:DEPTH])


def _known_why(path: str) -> str:
    from ..managed import allowed

    for size in range(len(allowed.split(path)), 0, -1):
        why = allowed.UNCLASSIFIED_KNOWN.get(".".join(allowed.split(path)[:size]))
        if why:
            return why
    return ""


def get_member_profile_keys(req: Any) -> WebResponse:
    return ok(key_suggestions(req.root))


ROUTES = [
    ("GET", r"/member-profile-keys", get_member_profile_keys),
]
