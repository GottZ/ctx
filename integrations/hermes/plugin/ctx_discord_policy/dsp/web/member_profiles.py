"""Routes of the settings page for member profiles: the settings an operator may additionally allow
(``member_profile_keys``, suggestions only: what is saved is validated by ``settings_io.validate`` through
``allowed.unlock_problem`` and read by every check through ``dsp.config``), and the choice of a server's profiles
and of the bot's general member profile.

The profile routes write the policy store only, like ``/policy`` records a choice before it applies it: Hermes'
configuration follows at the next operator action that applies it (``/policy`` → Apply configuration, ``hermes
ctx-discord-policy apply``), and until the gateway restarts members keep running where its routes lead
(``manage.serves_members``). A member profile is refused by the same rule as everywhere
(``manage.require_member_profile``), and the change by everything an operator's apply would refuse
(``manage.preview``); writes carry the server's ``rev`` (the general profile: the value the page read) and run
behind the same guard as every write of the page.

Suggested are the key paths the plugin's allowlist does not classify (never a locked path or one the plugin
sets): every top-level key of the running Hermes' ``DEFAULT_CONFIG`` and the keys one level below it (a block
whose keys are classified one by one is offered key by key), the deliberately unclassified keys
(``allowed.UNCLASSIFIED_KNOWN``) with their reason, and what the policy's member profiles carry today, which comes
first. ``.env`` names are offered as ``env:<NAME>`` where a member profile's ``.env`` sets one the allowlist does
not classify (names only, never values).
"""

from __future__ import annotations

import logging
from pathlib import Path
from typing import Any, Optional

from .responses import WebResponse, ok, redact_paths

logger = logging.getLogger("ctx_discord_policy")

DEPTH = 2          # a suggestion names a key and at most one level below it


def _carried(root: Path) -> tuple[dict[str, set[str]], dict[str, set[str]]]:
    """``(key path -> profiles, env:<NAME> -> profiles)``: what the policy's member profiles carry that the
    allowlist itself does not let through and an entry would open: the findings an operator may allow
    (``Finding.unlockable``), in the file as written and as Hermes loads it (the managed overlay), and in the
    ``.env``s. A locked key, a refused value, a ``${...}`` reference and what the home adds are never offered: no
    entry opens them. The operator's own entries are left out on purpose (``unlocked=()``): a key they already
    allowed is still one the profile carries."""
    from .. import hermes_api, manage
    from ..managed import allowed, restricted

    paths: dict[str, set[str]] = {}
    names: dict[str, set[str]] = {}
    for name in sorted(manage.member_profiles(root)):
        if not hermes_api.valid_profile_name(name) or name == "default" or not hermes_api.profile_exists(name, root):
            continue
        home = hermes_api.profile_home(name, root)
        try:
            if restricted.home_blocked(home):
                continue                  # its check fails before Hermes is asked; nothing of it is read here either
            config = hermes_api.read_config_plain(home)
            if isinstance(config, dict):
                raw = tuple(allowed.findings(config, context=restricted.context(home), unlocked=()))
                for finding in raw + restricted.effective_findings(config, home, raw, unlocked=()):
                    if finding.unlockable:
                        paths.setdefault(_suggested(finding.path), set()).add(name)
            for finding in restricted.env_check(home, unlocked=()):
                if finding.unlockable:
                    names.setdefault(finding.path, set()).add(name)
        except Exception:  # noqa: BLE001 -- one profile that cannot be read suggests nothing; the others still do
            logger.warning("ctx_discord_policy: the settings carried by member profile %r could not be read", name,
                           exc_info=True)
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
    """The entry offered for a finding at ``path`` (a path that is not classified): the deliberately unclassified key
    it lies in, else the path cut to :data:`DEPTH` segments, or longer where that cut is itself classified (a block
    whose keys are classified one by one is never offered whole), so the entry opens the finding."""
    from .. import hermes_api
    from ..managed import allowed

    parts = allowed.split(path)
    for size in range(1, len(parts) + 1):
        if ".".join(parts[:size]) in allowed.UNCLASSIFIED_KNOWN:
            return ".".join(parts[:size])
    platforms = hermes_api.platform_names()
    for size in range(min(DEPTH, len(parts)), len(parts) + 1):
        if allowed.classify(".".join(parts[:size]), platforms=platforms) == allowed.UNCLASSIFIED:
            return ".".join(parts[:size])
    return path


def _known_why(path: str) -> str:
    from ..managed import allowed

    for size in range(len(allowed.split(path)), 0, -1):
        why = allowed.UNCLASSIFIED_KNOWN.get(".".join(allowed.split(path)[:size]))
        if why:
            return why
    return ""


def get_member_profile_keys(req: Any) -> WebResponse:
    return ok(key_suggestions(req.root))


# ── choosing profiles ────────────────────────────────────────────────────────────────────────────────

def _routes():
    from . import routes  # late: routes imports this module's table

    return routes


def profile_choices(root: Path) -> dict[str, Any]:
    """``{eligible: [{name, ready}], others: [{name, first, count}], profiles}``: the profiles that can be chosen for
    members (``ready``: they pass as they are, else once prepared), the others with their first finding, and every
    profile (the operators' profile may be any)."""
    from .. import hermes_api, manage

    choice = manage.eligible_profiles(root)
    return {"eligible": [{"name": n, "ready": n in choice.ready} for n in choice.eligible],
            "others": [{"name": n, "first": redact_paths(first), "count": count} for n, first, count in choice.others],
            "profiles": hermes_api.list_profiles(root)}


def get_profiles(req: Any) -> WebResponse:
    return ok(profile_choices(req.root))


def _name(body: dict, key: str) -> Any:
    value = body.get(key)
    if value is not None and not isinstance(value, str):
        raise _routes().refuse(422, "invalid", f"{key} must be a profile name or null.", field_name=key)
    return value.strip() if isinstance(value, str) else None


def _checked(run, field: str) -> Any:
    """Run a check or a preview; what an operator's action would refuse is refused here with its reason."""
    from ..managed.apply import Refused
    from ..ui.managed_view import EXPECTED, problem_text

    routes = _routes()
    try:
        return run()
    except Refused as exc:
        raise routes.refuse(422, "refused", redact_paths("Not saved: " + "; ".join(exc.problems)), field_name=field)
    except routes.SchemaError as exc:
        raise routes.refuse(422, "invalid", f"Not saved: {exc}.", field_name=field)
    except EXPECTED as exc:
        raise routes.refuse(503, "unavailable", redact_paths(f"Not saved: {problem_text(exc)}"))


def _refused(run, field: str) -> Any:
    """Run a store write; a refusal of the member-profile check is answered with its reason (the store's own
    refusals, a conflict above all, reach the caller as they are)."""
    from ..managed.apply import Refused

    try:
        return run()
    except Refused as exc:
        raise _routes().refuse(422, "refused", redact_paths("Not saved: " + "; ".join(exc.problems)), field_name=field)


def put_profiles(req: Any, bot: str, guild: str) -> WebResponse:
    """A server's members' profile (``null``: the bot's general member profile) and operators' profile (``null`` or
    ``default``: the default profile); a key left out stays as it is."""
    from .. import hermes_api, manage
    from ..store import ops

    routes = _routes()
    routes._ids_or_404(bot, guild)
    body = routes._body(req, {"expected_rev", "members", "operators"}, {"expected_rev"})
    rev = routes._rev(body)
    if "members" not in body and "operators" not in body:
        raise routes.refuse(422, "invalid", "Name the members' or the operators' profile.", field_name="members")
    members = _name(body, "members") if "members" in body else ops._KEEP
    operators = _name(body, "operators") if "operators" in body else ops._KEEP
    if operators == "default":
        operators = None
    snap = routes.store_for(req.root).read()
    routes._bot_or_404(req, bot, snap)
    current = routes._guild_or_404(snap, bot, guild).get("profiles") or {}
    if isinstance(operators, str) and not (hermes_api.valid_profile_name(operators)
                                           and hermes_api.profile_exists(operators, req.root)):
        raise routes.refuse(422, "invalid", f"Not saved: there is no profile {operators!r}.",
                            field_name="profiles.operators")
    if isinstance(members, str):
        _checked(lambda: manage.require_member_profile(members, req.root), "profiles.members")

    def change(data: dict) -> None:
        profiles = data["bots"][str(bot)]["guilds"][str(guild)].setdefault("profiles", {})
        for key, value in (("members", members), ("operators", operators)):
            if value is not ops._KEEP:
                profiles[key] = value

    _checked(lambda: manage.preview(bot, change, root=req.root),
             "profiles.members" if members is not ops._KEEP else "profiles.operators")
    routes._write(req, bot, guild, lambda: _refused(
        lambda: manage.choose_profiles(bot, guild, by=routes.BY, members=members, operators=operators, root=req.root,
                                       expected_rev=rev, via=routes.BY), "profiles.members"))
    changed = any(value is not ops._KEEP and current.get(key) != value
                  for key, value in (("members", members), ("operators", operators)))
    return ok({"guild": routes._after_write(req, bot, guild), "apply_needed": changed})


def put_general_profile(req: Any, bot: str) -> WebResponse:
    """The bot's general member profile (``null``: none), written over the value the page read (``expected``)."""
    from .. import manage
    from ..store.file import ConflictError, StoreError
    from ..store.schema import GENERAL_PROFILE_KEY, is_snowflake

    routes = _routes()
    if not is_snowflake(bot):
        raise routes.refuse(404, "not_found", "Not a Discord id.")
    body = routes._body(req, {"expected", "profile"}, {"expected", "profile"})
    profile, expected = _name(body, "profile"), _name(body, "expected")
    snap = routes.store_for(req.root).read()
    routes._writable_or_423(snap)
    routes._bot_or_404(req, bot, snap)
    old = ((snap.data.get("bots") or {}).get(str(bot)) or {}).get(GENERAL_PROFILE_KEY)
    if profile is not None:
        _checked(lambda: manage.require_member_profile(profile, req.root), "general_profile")

    def change(data: dict) -> None:
        node = data["bots"].setdefault(str(bot), {"guilds": {}})
        if profile is None:
            node.pop(GENERAL_PROFILE_KEY, None)
        else:
            node[GENERAL_PROFILE_KEY] = profile

    _checked(lambda: manage.preview(bot, change, root=req.root), "general_profile")
    try:
        _refused(lambda: manage.choose_general_profile(bot, profile, by=routes.BY, root=req.root, via=routes.BY,
                                                       expected=expected), "general_profile")
    except ConflictError:
        now = ((routes.store_for(req.root).read().data.get("bots") or {}).get(str(bot)) or {}).get(GENERAL_PROFILE_KEY)
        raise routes.refuse(409, "conflict", "Not saved: the bot-wide members' profile was changed elsewhere after "
                            "this page loaded it. Reload to see it.", current=now)
    except StoreError:
        if not routes.store_for(req.root).read().writable:
            raise routes.refuse(423, "read_only", routes.READ_ONLY_TEXT)
        raise routes.refuse(503, "unavailable", "Not saved: the policy file is busy. Try again in a moment.")
    return ok({"general_profile": profile, "apply_needed": profile != old})


ROUTES = [
    ("GET", r"/member-profile-keys", get_member_profile_keys),
    ("GET", r"/profiles", get_profiles),
    ("PUT", r"/guilds/([^/]+)/([^/]+)/profiles", put_profiles),
    ("PUT", r"/bots/([^/]+)/general-profile", put_general_profile),
]
