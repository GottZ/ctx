"""Routes of the settings page backend, framework-free.

``handle(WebRequest) -> WebResponse``; the HTTP layer (``dashboard/plugin_api.py``) has already run the guard
(``web.guard.precheck``) and parsed a size-limited JSON body. Every write:

* names one section of :data:`catalog.SECTIONS` and only its paths; a path that reaches Hermes' configuration
  through an operator's action (:data:`catalog.READONLY`: state, member role, profiles, channels, wake names)
  is refused, by a form, a reset and an import alike — activating a server and letting its members in stays
  an operator's action (``/policy``, ``hermes ctx-discord-policy``);
* calls one ``store.ops`` operation inside ``ops.origin("dashboard")`` with ``by="dashboard"``, so the store's
  lock, ``rev`` check, audit and strict validation apply (no handler opens ``policy.json``);
* uses the policy store of the default profile (``WebRequest.root``), never a home named in the body (unknown
  body keys are refused).

Environment checks (``store.checks``) run before the write: errors refuse it, warnings come back with it.
"""

from __future__ import annotations

import copy
import difflib
import inspect
import logging
import re
import threading
from dataclasses import dataclass, field
from pathlib import Path
from typing import Any, Callable, Mapping, Optional

from .. import __version__, hermes_api, prompts
from ..prompts.assemble import GUIDANCE_HEADER
from ..store import checks, ops, schema
from ..store.file import ConflictError, PolicyStore, Snapshot, StoreError
from ..store.schema import SchemaError, is_snowflake
from . import catalog, directory, policy_view, settings_io, sources
from .responses import WebResponse, error, ok, redact_paths

logger = logging.getLogger("ctx_discord_policy")

API_VERSION = 2
PREVIEW_DRAFT_LIMIT = 64 * 1024
_SHA256 = re.compile(r"[0-9a-f]{64}")
_FIELD = re.compile(r"^([a-z_]+(?:\.[a-z_]+)*)")
BY = "dashboard"


@dataclass
class WebRequest:
    method: str
    path: str
    query: Mapping[str, str] = field(default_factory=dict)
    body: Any = None
    root: Path = Path(".")          # the default profile's home: the bot's, the store's, the settings'
    backend: Any = None


class HermesBackend(settings_io.HermesSettings, policy_view.Probe):
    """What the routes ask Hermes for (tests substitute a stand-in)."""

    def spill_config(self) -> Optional[dict]:
        """``hooks.output_spill`` of the default profile (the context budget of a turn; Hermes' defaults apply
        to what is missing, ``prompts.budget_from_spill``)."""
        config = hermes_api.read_config_plain(hermes_api.default_root()) or {}
        hooks = config.get("hooks") if isinstance(config.get("hooks"), dict) else {}
        spill = hooks.get("output_spill")
        return spill if isinstance(spill, dict) else None

    def tokens(self) -> Optional[str]:
        from . import members

        return members.bot_token()


DEFAULT_BACKEND = HermesBackend()


class Refusal(Exception):
    def __init__(self, response: WebResponse) -> None:
        super().__init__(response.status)
        self.response = response


def refuse(status: int, code: str, message: str, **extra: Any) -> Refusal:
    return Refusal(error(status, code, message, **extra))


# ── small helpers ────────────────────────────────────────────────────────────────────────────────

_STORES: dict[str, PolicyStore] = {}
_STORES_LOCK = threading.Lock()


def store_for(root: Path) -> PolicyStore:
    path = hermes_api.plugin_data_dir(root) / "policy.json"
    with _STORES_LOCK:
        return _STORES.setdefault(str(path), PolicyStore(path))


def who(by: Any, via: Any = None) -> dict[str, Any]:
    text = str(by) if by is not None else None
    if text == "dashboard":
        label = "the Hermes settings page"
    elif text == "cli":
        label = "the host command line"
    elif text and is_snowflake(text):
        label = f"Discord user {text}"
    else:
        label = "someone"
    return {"by": text, "label": label, "via": via if isinstance(via, str) else None}


def known_bots(req: WebRequest, snap: Snapshot) -> list[str]:
    return policy_view.known_bots(snap, req.root, directory.snapshot_bots(req.root))


def _bot_or_404(req: WebRequest, bot: str, snap: Snapshot) -> None:
    if not is_snowflake(bot) or bot not in known_bots(req, snap):
        raise refuse(404, "not_found", "This bot is not the default profile's Discord bot.")


def _ids_or_404(bot: str, guild: str) -> None:
    if not (is_snowflake(bot) and is_snowflake(guild)):
        raise refuse(404, "not_found", "Not a Discord id.")


def guild_dir(req: WebRequest, bot: str, guild: str) -> directory.GuildDirectory:
    return directory.guild_directory(req.root, bot, guild)


def bot_dir(req: WebRequest, bot: str) -> directory.BotDirectory:
    return directory.bot_directory(req.root, bot)


def _mode(snap: Snapshot) -> str:
    return "snapshot" if snap.writable else "read-only"


def _body(req: WebRequest, allowed: set, required: set = frozenset()) -> dict:
    body = req.body
    if not isinstance(body, dict):
        raise refuse(400, "bad_request", "Expected a JSON object.")
    extra = sorted(set(body) - set(allowed))
    if extra:
        raise refuse(422, "invalid", f"{extra[0]} is not accepted here.", field_name=extra[0])
    missing = sorted(set(required) - set(body))
    if missing:
        raise refuse(422, "invalid", f"{missing[0]} is required.", field_name=missing[0])
    return body


def _rev(body: dict) -> int:
    rev = body.get("expected_rev")
    if isinstance(rev, bool) or not isinstance(rev, int) or rev < 0:
        raise refuse(422, "invalid", "expected_rev must be the revision this page loaded (a whole number).",
                     field_name="expected_rev")
    return rev


def _schema_field(message: str) -> Optional[str]:
    """The dotted schema path a ``SchemaError`` names (``"managers.mode: must be …"``), if any."""
    match = _FIELD.match(message)
    if match is None:
        return None
    path = match.group(1)
    return path if "." in path or path in ("audit_channel", "state") else None


def config_effective(path: str) -> Refusal:
    return refuse(422, "config_effective", f"{path} changes Hermes' configuration, which this page never writes. "
                  "Next step: set it in Discord with /policy or on the host with hermes ctx-discord-policy.",
                  field_name=path)


def _require_page_paths(section: str, paths: Any) -> catalog.Section:
    """The section named, if every path is one of its fields; read-only paths refused as such."""
    for path in paths:
        if path in catalog.READONLY_PATHS or path in catalog.BOOKKEEPING:
            raise config_effective(path)
    entry = catalog.BY_KEY.get(section) if isinstance(section, str) else None
    if entry is None:
        raise refuse(422, "invalid", f"{section!r} is not a section of settings.", field_name="section")
    stray = sorted(set(paths) - set(entry.fields))
    if stray:
        raise refuse(422, "invalid", f"{stray[0]} is not part of {entry.label}; nothing was saved.",
                     field_name=stray[0])
    return entry


REQUIRED_KEYWORDS = ("by", "expected_rev")


def _call(fn: Callable, *args: Any, **kwargs: Any) -> Any:
    """Call a store operation. ``by`` and ``expected_rev`` must be accepted (a dropped revision check would
    turn a conflict into a silent overwrite); optional extras (``via``, ``prompt_cap``) are left out when the
    operation does not declare them (``via`` is also set by ``ops.origin``)."""
    try:
        params = inspect.signature(fn).parameters
    except (TypeError, ValueError):
        return fn(*args, **kwargs)
    if any(p.kind is inspect.Parameter.VAR_KEYWORD for p in params.values()):
        return fn(*args, **kwargs)
    missing = [k for k in REQUIRED_KEYWORDS if k in kwargs and k not in params]
    if missing:
        raise refuse(501, "not_available", "This version of the plugin cannot do that safely "
                                           f"(the operation does not take {', '.join(missing)}).")
    return fn(*args, **{k: v for k, v in kwargs.items() if k in params})


def _last_via(snap: Snapshot, bot: str, guild: str) -> Optional[str]:
    return next((a.get("via") for a in reversed(snap.data.get("audit", []))
                 if a.get("bot") == bot and a.get("guild") == guild), None)


def _conflict(req: WebRequest, bot: str, guild: str) -> WebResponse:
    snap = store_for(req.root).read()
    current = snap.guild(bot, guild) or {}
    via = _last_via(snap, bot, guild)
    label = who(current.get("updated_by"), via)
    return error(409, "conflict", f"Not saved: {label['label']} changed this server's settings after you opened "
                                  "this page. Reload to see the current settings.",
                 current_rev=snap.guild_rev(bot, guild), updated_by=current.get("updated_by"),
                 updated_by_label=label["label"], updated_at=current.get("updated_at"), updated_via=via)


READ_ONLY_TEXT = ("Not saved: the policy file on the host is damaged or was written by a newer plugin version, so "
                  "it is read-only. Every server stays paused until it is repaired.")


def _write(req: WebRequest, bot: str, guild: str, run: Callable[[], Any]) -> Any:
    """Run one store operation as the settings page and map the store's refusals to HTTP."""
    try:
        with ops.origin("dashboard"):
            return run()
    except ConflictError:
        raise Refusal(_conflict(req, bot, guild))
    except SchemaError as exc:
        message = str(exc)
        raise refuse(422, "invalid", f"Not saved: {message}.", field_name=_schema_field(message))
    except StoreError as exc:
        if not store_for(req.root).read().writable:
            raise refuse(423, "read_only", READ_ONLY_TEXT)
        logger.warning("ctx_discord_policy: settings page write refused: %s", exc)
        raise refuse(503, "unavailable", "Not saved: the policy file is busy. Try again in a moment.")


def environment_for(found: directory.GuildDirectory) -> checks.Environment:
    known = found.known
    return checks.Environment(channels=found.channel_kinds() if known else None,
                              roles=found.role_ids() if known else None,
                              emojis=found.emoji_ids() if known else None,
                              directory_source=found.label() if known else "")


def _page_paths(guild: dict) -> dict[str, Any]:
    """``{path: value}`` of the page's own fields in ``guild`` (what an environment check looks at)."""
    out = {}
    for path in catalog.WRITABLE - catalog.HIDDEN:
        present, value = catalog.get(guild, path)
        if present:
            out[path] = value
    return out


def _summary(guild: dict, cap: int) -> dict[str, Any]:
    conversation = guild.get("conversation") or {}
    return {"ambient": len(conversation.get("ambient_channels") or []),
            "excluded": len(conversation.get("excluded_channels") or []),
            "guidance_chars": len((guild.get("prompts") or {}).get("guild") or ""), "guidance_max": cap,
            "managers": (guild.get("managers") or {}).get("mode")}


def _policy(req: WebRequest, snap: Snapshot, bot: str, guild_id: str, found: directory.GuildDirectory, *,
            config: Optional[dict] = None, report: Any = None, cache: Optional[dict] = None) -> dict[str, Any]:
    backend = req.backend
    if config is None:
        config, report = policy_view.configuration(backend, bot, req.root)
    role = ((snap.guild(bot, guild_id) or {}).get("admission") or {}).get("member_role")
    return policy_view.guild_policy(snap, bot, guild_id, probe=backend, root=req.root, report=report,
                                    report_ok=bool(config.get("available")), role_name=found.role_name(role, guild_id),
                                    cache=cache if cache is not None else {})


def guild_body(req: WebRequest, snap: Snapshot, bot: str, guild_id: str) -> dict[str, Any]:
    found = guild_dir(req, bot, guild_id)
    stored = snap.guild(bot, guild_id)
    configured = stored is not None
    settings = copy.deepcopy(stored) if configured else schema.guild_defaults()
    cap = settings_io.prompt_cap(req.backend)
    findings = checks.environment(_page_paths(settings), environment_for(found)) if configured else []
    history = [{"sha256": h["sha256"], **who(h["by"]), "at": h["at"], "chars": len(h["text"])}
               for h in reversed(settings["prompts"]["history"])]
    return {"bot": bot, "guild": guild_id, "name": found.name, "configured": configured,
            "state": snap.guild_state(bot, guild_id), "rev": snap.guild_rev(bot, guild_id), "settings": settings,
            "updated": {**who(settings.get("updated_by"), _last_via(snap, bot, guild_id)),
                        "at": settings.get("updated_at")},
            "bound": {**who(settings.get("bound_by")), "at": settings.get("bound_at")},
            "findings": [f.as_dict() for f in findings],
            "guidance": {"chars": len(settings["prompts"]["guild"]), "max_chars": cap, "history": history},
            "directory": found.meta(), "readonly_paths": sorted(r["path"] for r in catalog.READONLY),
            "policy": _policy(req, snap, bot, guild_id, found)}


def _writable_or_423(snap: Snapshot) -> None:
    if not snap.writable:
        raise refuse(423, "read_only", READ_ONLY_TEXT)


def _guild_or_404(snap: Snapshot, bot: str, guild: str) -> dict:
    _writable_or_423(snap)
    stored = snap.guild(bot, guild)
    if stored is None:
        raise refuse(404, "not_configured", "This server has no settings yet. Next step: an operator activates it "
                                            "in Discord with /policy or on the host with hermes ctx-discord-policy.")
    return stored


def _after_write(req: WebRequest, bot: str, guild: str) -> dict[str, Any]:
    return guild_body(req, store_for(req.root).read(), bot, guild)


# ── read routes ──────────────────────────────────────────────────────────────────────────────────


def get_meta(req: WebRequest) -> WebResponse:
    from .. import rpc

    snap = store_for(req.root).read()
    return ok({"plugin_version": __version__, "api": API_VERSION, "profile": "default", "mode": _mode(snap),
               "features": {"guidance_ops": True,
                            "member_search": settings_io.member_search_mode(req.backend) != "off",
                            "rpc_methods": list(rpc.READ_METHODS), "rpc_prefix": f"plugin.{hermes_api.PLUGIN}."},
               "act": dict(policy_view.ACT)})


_STATE_ORDER = {"active": 0, "pending": 1, "paused": 2, "unbound": 3}


def get_overview(req: WebRequest) -> WebResponse:
    snap = store_for(req.root).read()
    cap = settings_io.prompt_cap(req.backend)
    count, readable = settings_io.operator_count(req.backend)
    bots = []
    for bot in known_bots(req, snap):
        found = bot_dir(req, bot)
        names = found.names()
        bot_doc = (snap.data.get("bots") or {}).get(bot) or {}
        configured = bot_doc.get("guilds") or {}
        config, report = policy_view.configuration(req.backend, bot, req.root)
        cache: dict = {}
        rows = []
        for guild_id in sorted(set(configured) | set(names)):
            stored = snap.guild(bot, guild_id)
            settings = stored or schema.guild_defaults()
            policy = _policy(req, snap, bot, guild_id, guild_dir(req, bot, guild_id), config=config, report=report,
                             cache=cache)
            rows.append({"id": guild_id, "name": names.get(guild_id) or None,
                         "state": snap.guild_state(bot, guild_id), "configured": stored is not None,
                         "rev": snap.guild_rev(bot, guild_id),
                         "updated": {**who(settings.get("updated_by"), _last_via(snap, bot, guild_id)),
                                     "at": settings.get("updated_at")},
                         "member_role": policy["member_role"], "member_role_name": policy["member_role_name"],
                         "profiles": policy["profiles"], "member_check": policy["member_check"],
                         "admission": policy["admission"], "summary": _summary(settings, cap)})
        rows.sort(key=lambda r: (_STATE_ORDER.get(r["state"], 4), (r["name"] or "").lower(), r["id"]))
        general = bot_doc.get(schema.GENERAL_PROFILE_KEY)
        bots.append({"id": bot, "name": found.bot_name, "online": found.source == "snapshot" and not found.stale,
                     "directory": found.meta(), "general_profile": general,
                     "general_check": policy_view.check_of(req.backend, req.root, general, report, cache),
                     "configuration": config, "guilds": rows})
    next_step = None
    if not bots:
        next_step = ("No Discord bot has connected yet. Enable the Discord platform for the default profile and "
                     "start the Hermes gateway: the bot and its servers appear here once it is online. Operators can "
                     "be set already, under Operators.")
    elif not any(b["guilds"] for b in bots):
        next_step = ("The bot is not in any server yet. Invite it to a Discord server; an operator then activates "
                     "the server in Discord with /policy or on the host with hermes ctx-discord-policy.")
    return ok({"profile": "default", "mode": _mode(snap),
               "store": {"state": snap.state, "error": redact_paths(snap.error),
                         "problems": redact_paths(list(snap.problems))},
               "operators": {"count": count, "readable": readable}, "bots": bots,
               "next_step": next_step, "act": dict(policy_view.ACT)})


def get_schema(req: WebRequest) -> WebResponse:
    return ok({"sections": catalog.sections(), "readonly": catalog.readonly(), "readonly_note": catalog.WHERE,
               "states": list(schema.STATES), "manager_modes": list(schema.MANAGER_MODES),
               "placeholders": [p for p in prompts.PLACEHOLDERS if p != "worklog_channel"],
               "lanes": list(prompts.LANES), "modes": list(prompts.MODES), "templates": list(prompts.TEMPLATES),
               "limits": {"guidance_hard": schema.HARD_PROMPT_LIMIT,
                          "guidance_max": settings_io.prompt_cap(req.backend)}})


def get_guild(req: WebRequest, bot: str, guild: str) -> WebResponse:
    _ids_or_404(bot, guild)
    snap = store_for(req.root).read()
    _bot_or_404(req, bot, snap)
    if snap.guild(bot, guild) is None and guild not in bot_dir(req, bot).names():
        raise refuse(404, "not_found", "This server is not known for this bot.")
    return ok(guild_body(req, snap, bot, guild))


def get_export(req: WebRequest, bot: str, guild: str) -> WebResponse:
    _ids_or_404(bot, guild)
    snap = store_for(req.root).read()
    _bot_or_404(req, bot, snap)
    if snap.state == "corrupt":
        raise refuse(423, "read_only", "The policy file is damaged; there is nothing reliable to export.")
    _guild_or_404(snap, bot, guild)
    return ok(ops.export(snap, bot, guild))


def get_settings(req: WebRequest) -> WebResponse:
    state = settings_io.read(req.backend)
    return ok({**state, "keys": settings_io.keys()})


def get_audit(req: WebRequest) -> WebResponse:
    snap = store_for(req.root).read()
    bot, guild = req.query.get("bot"), req.query.get("guild")
    try:
        limit = max(1, min(int(req.query.get("limit", "200")), schema.AUDIT_RING))
    except ValueError:
        limit = 200
    entries = []
    for entry in reversed(snap.data.get("audit", [])):
        if bot and entry.get("bot") != bot or guild and entry.get("guild") != guild:
            continue
        label = who(entry.get("by"), entry.get("via"))
        entries.append({"at": entry.get("at"), "bot": entry.get("bot"), "guild": entry.get("guild"),
                        "field": entry.get("field"), "by": label["by"], "label": label["label"], "via": label["via"]})
        if len(entries) >= limit:
            break
    body: dict[str, Any] = {"entries": entries}
    if bot and guild and snap.guild(bot, guild):
        current = snap.guild(bot, guild)["prompts"]["guild"]
        body["guidance"] = [{"sha256": h["sha256"], **who(h["by"]), "at": h["at"], "chars": len(h["text"]),
                             "diff": "".join(list(difflib.unified_diff(
                                 h["text"].splitlines(keepends=True), current.splitlines(keepends=True),
                                 fromfile="this version", tofile="current", n=1))[:400])}
                            for h in reversed(snap.guild(bot, guild)["prompts"]["history"])]
    return ok(body)


# ── write routes ─────────────────────────────────────────────────────────────────────────────────


def patch_guild(req: WebRequest, bot: str, guild: str) -> WebResponse:
    _ids_or_404(bot, guild)
    body = _body(req, {"expected_rev", "section", "changes"}, {"expected_rev", "section", "changes"})
    rev = _rev(body)
    section, changes = body["section"], body["changes"]
    if not isinstance(changes, dict) or not changes:
        raise refuse(422, "invalid", "No settings given.", field_name="changes")
    _require_page_paths(section, list(changes))
    if set(changes) & catalog.HIDDEN:
        raise refuse(422, "invalid", "The guidance history is written by the guidance operations only.",
                     field_name="prompts.history")
    if "prompts.guild" in changes:
        raise refuse(422, "invalid", "Save the server guidance with the guidance editor (it keeps the history).",
                     field_name="prompts.guild")
    snap = store_for(req.root).read()
    _bot_or_404(req, bot, snap)
    _guild_or_404(snap, bot, guild)
    findings = checks.environment(changes, environment_for(guild_dir(req, bot, guild)))
    if checks.has_errors(findings):
        errors = [f.as_dict() for f in findings if f.level == checks.ERROR]
        raise refuse(422, "invalid", errors[0]["message"], field_name=errors[0]["field"],
                     findings=[f.as_dict() for f in findings])
    cap = settings_io.prompt_cap(req.backend)
    _write(req, bot, guild, lambda: ops.update_fields(store_for(req.root), bot, guild, changes, by=BY,
                                                      expected_rev=rev, prompt_cap=cap))
    return ok({"guild": _after_write(req, bot, guild), "warnings": [f.as_dict() for f in findings]})


def post_guidance(req: WebRequest, bot: str, guild: str) -> WebResponse:
    _ids_or_404(bot, guild)
    body = _body(req, {"expected_rev", "text"}, {"expected_rev", "text"})
    rev = _rev(body)
    text = body["text"]
    if not isinstance(text, str):
        raise refuse(422, "invalid", "The guidance must be text.", field_name="prompts.guild")
    return _write_guidance(req, bot, guild, rev, text)


def _write_guidance(req: WebRequest, bot: str, guild: str, rev: int, text: str) -> WebResponse:
    """The one way the guidance text is written (save and reset): ``ops.set_guidance`` keeps the history."""
    snap = store_for(req.root).read()
    _bot_or_404(req, bot, snap)
    _guild_or_404(snap, bot, guild)
    cap = settings_io.prompt_cap(req.backend)
    store = store_for(req.root)
    _write(req, bot, guild, lambda: _call(ops.set_guidance, store, bot, guild, text, by=BY, via=BY,
                                          expected_rev=rev, prompt_cap=cap))
    return ok({"guild": _after_write(req, bot, guild), "history": True})


def post_guidance_restore(req: WebRequest, bot: str, guild: str) -> WebResponse:
    _ids_or_404(bot, guild)
    body = _body(req, {"expected_rev", "sha256"}, {"expected_rev", "sha256"})
    rev = _rev(body)
    digest = body["sha256"]
    if not isinstance(digest, str) or not _SHA256.fullmatch(digest):
        raise refuse(422, "invalid", "Not a version of the guidance.", field_name="sha256")
    snap = store_for(req.root).read()
    _bot_or_404(req, bot, snap)
    stored = _guild_or_404(snap, bot, guild)
    # The store refuses an unknown version as a validation error; for the page it is a version that has left the
    # history (ring of ten), which is a 404. Checked on the state the page read; should it change before the
    # write, the revision check answers 409 first.
    try:
        ops.find_guidance_version(stored, digest)
    except SchemaError:
        raise refuse(404, "not_found", "That version is no longer in the history.") from None
    cap = settings_io.prompt_cap(req.backend)
    store = store_for(req.root)
    _write(req, bot, guild, lambda: _call(ops.restore_guidance, store, bot, guild, digest, by=BY, via=BY,
                                          expected_rev=rev, prompt_cap=cap))
    return ok({"guild": _after_write(req, bot, guild)})


def post_reset(req: WebRequest, bot: str, guild: str) -> WebResponse:
    _ids_or_404(bot, guild)
    body = _body(req, {"expected_rev", "section", "paths"}, {"expected_rev"})
    rev = _rev(body)
    section = body.get("section")
    entry = catalog.BY_KEY.get(section) if isinstance(section, str) else None
    paths = body.get("paths")
    if paths is None:
        if entry is None:
            raise refuse(422, "invalid", "Name the section to reset.", field_name="section")
        paths = [p for p in entry.fields if p not in catalog.HIDDEN]
    if not isinstance(paths, list) or not paths or not all(isinstance(p, str) for p in paths):
        raise refuse(422, "invalid", "paths must be a list of settings.", field_name="paths")
    _require_page_paths(section, paths)
    if set(paths) & catalog.HIDDEN:
        raise refuse(422, "invalid", "The guidance history cannot be reset here.", field_name="paths")
    if "prompts.guild" in paths:
        # Resetting the guidance is saving an empty guidance: the old text stays in the history.
        if paths != ["prompts.guild"]:
            raise refuse(422, "invalid", "Reset the guidance on its own.", field_name="paths")
        return _write_guidance(req, bot, guild, rev, "")
    snap = store_for(req.root).read()
    _bot_or_404(req, bot, snap)
    _guild_or_404(snap, bot, guild)
    cap = settings_io.prompt_cap(req.backend)
    store = store_for(req.root)
    _write(req, bot, guild, lambda: _call(ops.reset_fields, store, bot, guild, list(paths), by=BY, via=BY,
                                          expected_rev=rev, prompt_cap=cap))
    return ok({"guild": _after_write(req, bot, guild)})


def _file_guild(document: Any) -> dict:
    """The one server's settings of an export file (or a bare guild mapping)."""
    payload = document
    if isinstance(document, dict) and "bots" in document:
        guilds = [g for b in (document.get("bots") or {}).values() if isinstance(b, dict)
                  for g in ((b.get("guilds") or {}).values() if isinstance(b.get("guilds"), dict) else [])]
        if len(guilds) != 1:
            raise refuse(422, "invalid", "The file must hold exactly one server's settings.", field_name="document")
        payload = guilds[0]
    if not isinstance(payload, dict):
        raise refuse(422, "invalid", "Not a settings file of this plugin.", field_name="document")
    return payload


def merge_import(current: dict, incoming: dict) -> tuple[dict, list[str]]:
    """``(guild, ignored)``: ``current`` with the page's own fields taken from ``incoming`` (a field the file
    leaves out keeps its value). Everything else stays as it is: the read-only fields (they reach Hermes'
    configuration through an operator's action), the bookkeeping and the guidance history (written by the
    guidance operations only). ``ignored`` names the read-only fields the file would have changed."""
    merged = copy.deepcopy(current)
    for path in sorted(catalog.WRITABLE - catalog.HIDDEN):
        present, value = catalog.get(incoming, path)
        if present:
            catalog.put(merged, path, copy.deepcopy(value))
    ignored = []
    for row in catalog.READONLY:
        present, value = catalog.get(incoming, row["path"])
        if present and value != catalog.get(current, row["path"])[1]:
            ignored.append(row["path"])
    return merged, ignored


def post_import(req: WebRequest, bot: str, guild: str) -> WebResponse:
    _ids_or_404(bot, guild)
    body = _body(req, {"expected_rev", "document"}, {"expected_rev", "document"})
    rev = _rev(body)
    incoming = _file_guild(body["document"])
    snap = store_for(req.root).read()
    _bot_or_404(req, bot, snap)
    current = _guild_or_404(snap, bot, guild)
    payload, ignored = merge_import(current, incoming)
    cap = settings_io.prompt_cap(req.backend)
    try:
        clean, _ = schema.validate_guild({k: v for k, v in payload.items() if k not in catalog.BOOKKEEPING},
                                         strict=True, prompt_cap=cap)
    except SchemaError as exc:
        raise refuse(422, "invalid", f"Not imported: {exc}.", field_name=_schema_field(str(exc)))
    findings = checks.environment(_page_paths(clean), environment_for(guild_dir(req, bot, guild)))
    if checks.has_errors(findings):
        errors = [f.as_dict() for f in findings if f.level == checks.ERROR]
        raise refuse(422, "invalid", errors[0]["message"], field_name=errors[0]["field"],
                     findings=[f.as_dict() for f in findings])
    warnings = [f.as_dict() for f in findings]
    if snap.guild_rev(bot, guild) == rev and _page_paths(clean) == _page_paths(current):
        # The file holds exactly what is in effect: no new revision, no audit entry, and the page says so.
        return ok({"guild": guild_body(req, snap, bot, guild), "warnings": warnings, "changed": False,
                   "ignored": ignored})
    store = store_for(req.root)
    _write(req, bot, guild, lambda: ops.import_guild_checked(store, bot, guild, payload, by=BY, prompt_cap=cap,
                                                             expected_rev=rev, via=BY))
    return ok({"guild": _after_write(req, bot, guild), "warnings": warnings, "changed": True, "ignored": ignored})


def capability_text(lane: str, guild: dict) -> tuple[str, str]:
    """``(text, source)``: the capability section a turn of ``lane`` gets in this server. The turn layer's own
    text when it offers one (``dsp.turn.context.capability_text(lane, guild)``), else a stand-in that names
    what the page knows (``approximate``)."""
    try:
        from ..turn import context as turn_context  # type: ignore[attr-defined]

        make = getattr(turn_context, "capability_text", None)
        if callable(make):
            return str(make(lane, guild)), "runtime"
    except Exception:
        pass
    if lane == "operator":
        return ("[Capability lane: operator]\nThis turn was written by an operator of this bot. Tool use follows the "
                "operator's normal Hermes permissions and approvals."), "approximate"
    lanes = guild.get("lanes") or {}
    history = lanes.get("channel_history") or {}
    allowed = []
    if history.get("enabled"):
        allowed.append(f"read up to {history.get('max_limit', 100)} recent messages of this Discord channel "
                       "(policy_channel_history, only messages everyone in this conversation may read)")
    text = ("[Capability lane: public]\nThis turn was written by a member of this server, not by an operator. It "
            "runs in the server's restricted Hermes profile and has only that profile's tools.")
    if allowed:
        text += " Members' turns may: " + "; ".join(allowed) + "."
    return text, "approximate"


def _sections(text: str, capability: str, mode: str) -> list[dict[str, str]]:
    marks = [("frame", "Operator frame", 0)]
    at_cap = text.find(capability)
    if at_cap >= 0:
        marks.append(("capability", "Capability lane", at_cap))
        at_conv = text.find(f"[Conversation lane: {mode}]", at_cap + len(capability))
        if at_conv >= 0:
            marks.append(("conversation", "Conversation lane", at_conv))
            at_guide = text.find(GUIDANCE_HEADER, at_conv)
            if at_guide >= 0:
                marks.append(("guidance", "Server guidance", at_guide))
    out = []
    for index, (kind, title, start) in enumerate(marks):
        end = marks[index + 1][2] if index + 1 < len(marks) else len(text)
        out.append({"kind": kind, "title": title, "text": text[start:end].strip("\n")})
    return out


def _silence() -> bool:
    """Whether an ambient turn may end in silence on this Hermes (``capabilities.ambient_silence``)."""
    try:
        from .. import capabilities

        return bool(capabilities.probe().ambient_silence)
    except Exception:
        return False


def post_preview(req: WebRequest) -> WebResponse:
    body = _body(req, {"bot", "guild", "lane", "mode", "draft", "channel"}, {"bot", "guild", "lane", "mode"})
    bot, guild_id, lane, mode = str(body["bot"]), str(body["guild"]), body["lane"], body["mode"]
    _ids_or_404(bot, guild_id)
    if lane not in prompts.LANES:
        raise refuse(422, "invalid", "lane must be public or operator.", field_name="lane")
    if mode not in prompts.MODES:
        raise refuse(422, "invalid", "mode must be ambient or direct.", field_name="mode")
    draft = body.get("draft")
    if draft is not None and (not isinstance(draft, str) or len(draft) > PREVIEW_DRAFT_LIMIT):
        raise refuse(422, "invalid", "The draft must be text of at most 64 KB.", field_name="draft")
    snap = store_for(req.root).read()
    _bot_or_404(req, bot, snap)
    guild = copy.deepcopy(snap.guild(bot, guild_id) or schema.guild_defaults())
    if draft is not None:
        guild["prompts"]["guild"] = draft
    settings = settings_io.assemble_settings(req.backend)
    found = guild_dir(req, bot, guild_id)
    bot_found = bot_dir(req, bot)
    channel = str(body.get("channel") or "")
    channel_name = next((c.get("name") for c in found.channels if str(c.get("id")) == channel), "") if channel else ""
    made = {name: capability_text(name, guild) for name in prompts.LANES}
    capabilities = {name: text for name, (text, _source) in made.items()}
    budget = prompts.budget_from_spill(req.backend.spill_config())
    assembled = prompts.assemble(settings, guild, lane=lane, mode=mode, capability=capabilities[lane], budget=budget,
                                 server_name=found.name or "", channel_name=channel_name or "", channel_id=channel,
                                 bot_display_name=bot_found.bot_name or "", silence=_silence())
    check = prompts.check_guidance(guild["prompts"]["guild"], settings, guild, budget=budget, capabilities=capabilities)
    return ok({"text": assembled.text, "sections": _sections(assembled.text, capabilities[lane].strip("\n"), mode),
               "capability_source": made[lane][1],
               "length": assembled.length, "budget": assembled.budget, "over_budget": assembled.over_budget,
               "guidance": assembled.guidance, "guidance_chars": assembled.guidance_chars,
               "guidance_chars_used": assembled.guidance_chars_used, "truncated_by": list(assembled.truncated_by),
               "placeholders": dict(assembled.placeholders),
               "unknown_placeholders": list(assembled.unknown_placeholders), "warnings": list(assembled.warnings),
               "check": {"chars": check.chars, "max_chars": check.max_chars, "needed": check.needed,
                         "room": check.room, "fits": check.fits, "problems": list(check.problems),
                         "unknown_placeholders": list(check.unknown_placeholders)}})


def put_settings(req: WebRequest) -> WebResponse:
    body = _body(req, {"expected_digest", "values"}, {"expected_digest", "values"})
    try:
        result = settings_io.write(req.backend, body["expected_digest"], body["values"])
    except settings_io.SettingsError as exc:
        raise refuse(422, "invalid", str(exc), field_name=exc.field)
    except settings_io.ConflictingSettings as exc:
        raise refuse(409, "conflict", "Not saved: the settings were changed elsewhere after this page loaded them. "
                                      "Reload to see them.", digest=exc.digest)
    except PermissionError as exc:
        raise refuse(423, "read_only", redact_paths(f"Not saved: {exc}") if str(exc) else
                     "Not saved: this Hermes configuration is managed and cannot be changed here.")
    return ok(result)


# ── dispatch ─────────────────────────────────────────────────────────────────────────────────────

_ID = r"([^/]+)"
ROUTES: list[tuple[str, re.Pattern, Callable[..., WebResponse]]] = [
    ("GET", re.compile(r"/meta"), get_meta),
    ("GET", re.compile(r"/overview"), get_overview),
    ("GET", re.compile(r"/schema"), get_schema),
    ("GET", re.compile(rf"/guilds/{_ID}/{_ID}"), get_guild),
    ("PATCH", re.compile(rf"/guilds/{_ID}/{_ID}"), patch_guild),
    ("POST", re.compile(rf"/guilds/{_ID}/{_ID}/guidance"), post_guidance),
    ("POST", re.compile(rf"/guilds/{_ID}/{_ID}/guidance/restore"), post_guidance_restore),
    ("POST", re.compile(rf"/guilds/{_ID}/{_ID}/reset"), post_reset),
    ("GET", re.compile(rf"/guilds/{_ID}/{_ID}/export"), get_export),
    ("POST", re.compile(rf"/guilds/{_ID}/{_ID}/import"), post_import),
    ("POST", re.compile(r"/preview"), post_preview),
    ("GET", re.compile(r"/settings"), get_settings),
    ("PUT", re.compile(r"/settings"), put_settings),
    ("GET", re.compile(r"/audit"), get_audit),
] + [(m, re.compile(p), h) for m, p, h in sources.ROUTES]

# Every route that writes, and nothing else (a unit test pins the list).
WRITE_ROUTES = frozenset((m, p.pattern) for m, p, _h in ROUTES if m != "GET")


def handle(req: WebRequest) -> WebResponse:
    if req.backend is None:
        req.backend = DEFAULT_BACKEND
    method = req.method.upper()
    path = "/" + req.path.strip("/")
    allowed: list[str] = []
    for route_method, pattern, handler in ROUTES:
        match = pattern.fullmatch(path)
        if not match:
            continue
        if route_method != method and not (method == "HEAD" and route_method == "GET"):
            allowed.append(route_method)
            continue
        try:
            return handler(req, *match.groups())
        except Refusal as refusal:
            return refusal.response
        except Exception:
            logger.exception("ctx_discord_policy: settings page route %s %s failed", method, path)
            return error(500, "internal", "Something went wrong on the host. Details are in the Hermes log.")
    if allowed:
        return error(405, "method", f"Use {', '.join(sorted(set(allowed)))} here.")
    return error(404, "not_found", "No such page.")
