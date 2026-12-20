"""The plugin's hooks. Protection does not depend on them; with the plugin loaded they add a second line.

Hermes' configuration keeps members apart (``dsp.managed``). The hooks add, through public hook names only:

* ``pre_gateway_dispatch`` (every profile, before Hermes' own authorization; Hermes asks the plugins of the profile
  the message is routed to, so a member's message reaches the member profile's copy and nothing reaches the
  default profile's unless it lands there; an ``async def`` callback whose decision runs off the gateway's loop,
  :func:`dispatch_decision`): once the plugin manages the
  configuration, a non-operator's Discord message is dropped when it comes from a server the policy knows but
  does not let in (pending, paused, unbound, deleted), or when its route leads anywhere but a member profile
  that passes its check. That covers what the configuration alone cannot: a pause or deactivation whose
  configuration write failed, a route table not yet in force or changed by hand, multiplexing off, a member
  profile whose ``config.yaml`` went missing (Hermes would give that turn the platform's default tools). A
  failure inside the check, an unreadable policy store included, drops the message. A non-operator's message
  that would bring host content into the member's turn is dropped too, with a short reply where the gateway
  is at hand (at most one per member and chat a minute): an ``@`` reference Hermes would expand (``@url:``
  fetches a page from the host whatever the configuration says, ``@file:``/``@folder:`` read the profile's
  cache of members' attachments; ``agent.context_references``) in any text Hermes joins to the message before
  it expands them (:func:`message_texts`), or a command Hermes reads as ``/<skill>`` or ``/<bundle>`` of the
  member profile (:func:`command`, Hermes' own ``MessageEvent.get_command``).
* ``pre_llm_call`` (every profile): the turn context of a configured server (``dsp.turn.context``); in an
  operators' profile, a non-operator's Discord turn in a configured server is ended before the model runs
  (a turn that reached that profile without passing the gateway, such as one Hermes resumes after a restart).
  In a member profile, a non-operator's Discord turn is ended before the model runs when the profile fails its
  check, when the policy knows the turn's server but does not let it in (as ``pre_gateway_dispatch`` decides), or
  when its text carries an ``@`` reference or Hermes' marker of an expansion: text that never passed
  ``pre_gateway_dispatch`` (a command sent while the member's session runs a turn, which Hermes handles past that
  hook; a turn Hermes takes from its queue of a command or after a restart) or that Hermes adds after it (an
  image's description, a voice message's transcript). Hermes has read or fetched what those references name by
  then; the model and the member do not get it. A profile the plugin prepared for members that nothing names any
  more ends such a turn of a server the policy stopped as well.
* ``pre_tool_call`` (every profile): in a member profile only the plugin's own tools run (``dsp.tools``); in
  an operators' profile no tool runs for a non-operator's Discord turn once the plugin manages the
  configuration. Any failure blocks (Hermes treats a raising ``pre_tool_call`` as a block as well).
* ``transform_llm_output`` (member profiles): a member's final answer loses attachment directives, host paths
  and pings (``dsp.turn.answer``); registered with ``hold_stream`` there, so nothing unfiltered streams to Discord.
"""

from __future__ import annotations

import asyncio
import json
import logging
import os
import re
import stat
import time
from pathlib import Path
from typing import Any, Optional

from .. import config, manage
from ..instance import Instance
from ..turn import answer, identity

logger = logging.getLogger("ctx_discord_policy")

BLOCK_MEMBER_TOOL = ("BLOCKED by ctx_discord_policy: this Discord turn runs in a member profile; only the "
                     "member tools of this server are available.")
BLOCK_NOT_OPERATOR = ("BLOCKED by ctx_discord_policy: this Discord turn was written by someone who is not an "
                      "operator, and it runs in an operators' profile.")
BLOCK_INTERNAL = "BLOCKED by ctx_discord_policy: the policy check failed internally, so the tool call is refused."
TURN_REFUSED = ("This server's members are answered in their own profile, and this message did not reach it. "
                "Please try again later.")
# Worded so that Hermes' parser finds no reference in it: a member who replies to it quotes it into the turn.
HOST_CONTENT_REFUSED = ("This message was not passed on: references that start with @ (file, folder, diff, git, url) "
                        "and skill commands are not available here. Please write it without them.")
# When Hermes' own parser cannot be asked: anything that looks like one of its references (fail closed).
_REFERENCE_LIKE = re.compile(r"(?<![\w/])@(?:diff|staged)\b|(?<![\w/])@[A-Za-z][A-Za-z0-9_-]*:\S")
CHECK_TTL = 10.0          # seconds a member profile's check result is reused at most (sooner: check_inputs changed)
DECLINE_WINDOW = 60.0     # seconds after a short reply before the same member gets another one in the same chat
DECLINE_KEEP = 1024       # replies remembered for that window, per process
# What Hermes appends to a message whose references it expanded (``agent/context_references.py``, the same on
# main, 0.23.5 and 0.23.2); the contract suite checks that an expansion still carries one.
EXPANSION_MARKERS = ("--- Attached Context ---", "--- Context Warnings ---")
# Hermes' ``MessageEvent._command_text``: leading Desktop attachment lines are dropped, in any letter case, before
# the command is read (``gateway/platforms/event.py``); used where the event has no ``get_command``.
_ATTACHMENT_LINES = re.compile(r"^(?:@(?:image|file|url):[^\n]+\n?)+", re.IGNORECASE)
# A shared session's message is labelled ``[name] text`` (``gateway/session.py:label_shared_sender``) with the name
# through ``tag_safe_display_name`` (``gateway/platforms/helpers.py``, the same on main, 0.23.5 and 0.23.2): control
# characters blanked, whitespace collapsed, cut to 240 characters with "...", then ``[``, ``]`` and ``|`` deleted.
_CONTROL = re.compile(r"[\x00-\x1f\x7f]+")
_TAG_DELIMITERS = re.compile(r"[\[\]|]+")
_NAME_MAX = 240
# A reference kind the name leaves without a value; in the label, the closing "]" or the "..." gives it one.
_OPEN_KIND = re.compile(r"(?<![\w/])(@[A-Za-z][A-Za-z0-9_-]*:)(?=\s|$)")


# ── what the policy manages ──────────────────────────────────────────────────────────────────────────

def managing(root: Any) -> bool:
    """Whether the plugin manages Hermes' configuration: a configured server; routes or member roles the ledger
    says it wrote, or a server whose admission Hermes' configuration may still hold; or, read from the default
    profile's ``config.yaml`` itself (a lost ledger), routes of the plugin or a member role the store knows in
    Discord's allowlist. A policy store or ledger that cannot be read counts as managing: closed, not open."""
    try:
        if manage.configured_guilds(root):
            return True
    except Exception:
        logger.exception("ctx_discord_policy: reading the policy store failed")
    try:
        from .. import hermes_api
        from ..managed import ledger
        from ..managed.apply import allowlist_roles, owned_roles
        from ..managed.docpath import read_list
        from ..managed.reconcile import own_routes

        data = ledger.load(hermes_api.plugin_data_dir(root))
        if data.get("routes") or ledger.let_in(data) or owned_roles(data):
            return True
        document = hermes_api.read_yaml_cached(hermes_api.config_path(root), distinct=False) or {}
        if own_routes(document):
            return True
        known = manage.member_roles(root)
        if not known:
            return False
        listed = allowlist_roles(document) | set(read_list(hermes_api.env_value(root, "DISCORD_ALLOWED_ROLES"))[0])
        return bool(listed & known)
    except Exception:
        logger.exception("ctx_discord_policy: reading the configuration ledger, the configuration or the policy "
                         "store failed; treating it as managed")
        return True


_CHECKS: dict[str, tuple[float, Any, bool]] = {}     # profile -> (when, its inputs' signature, result)


def _stat(path: Any) -> Any:
    """A file's or folder's signature (modified, changed, size, inode), None when it is missing; a path that cannot
    be looked at gets the error's name (it then counts as unchanged until :data:`CHECK_TTL` runs out)."""
    try:
        st = os.stat(path)
    except (FileNotFoundError, NotADirectoryError):
        return None
    except OSError as exc:
        return type(exc).__name__
    return st.st_mtime_ns, st.st_ctime_ns, st.st_size, st.st_ino


# The fields of the running gateway's record (``gateway_state.json``) the check reads: ``manage.serves_members`` asks
# ``liveness.gateway_start``, which takes the pid and served profiles from it (``hermes_api.gateway_record``) through
# Hermes' liveness reader (``gateway/status.py``: ``live_gateway_pid_for_home``, ``runtime_status_pid_is_live``,
# which read the pid, its start time, kind, command line, state and home). Hermes rewrites the file whenever a turn
# starts or ends (``active_agents``, ``active_work``) and on every housekeeping tick (``updated_at``); those fields
# are not read, so they are not signed.
GATEWAY_RECORD_FIELDS = ("kind", "pid", "argv", "start_time", "gateway_state", "hermes_home", "served_profiles",
                         "multiplex_standalone_reason")


def _gateway_record(path: Any) -> Any:
    """The signature of the running gateway's record: the fields the check reads (:data:`GATEWAY_RECORD_FIELDS`)
    when the file is a JSON object, else the file's own signature (:func:`_stat`), as for any other input."""
    from .. import hermes_api

    try:
        data = json.loads(hermes_api.read_small(path).decode("utf-8"))
    except (OSError, ValueError, RecursionError):
        return _stat(path)
    if not isinstance(data, dict):
        return _stat(path)
    return tuple(json.dumps(data.get(key), sort_keys=True, default=str) for key in GATEWAY_RECORD_FIELDS)


def _entries(folder: Any, *inner: str) -> tuple:
    """``(name, signature)`` of every entry of ``folder``, and of each entry's ``inner`` file or folder; of the first
    ``hermes_api.HOME_ENTRIES`` only, with a marker after them where there are more. The check fails such a home
    (``hermes_api.home_unreadable``), and it stays failed while the marker stands; the folder is listed with every
    message, so its cost is bounded too."""
    from .. import hermes_api

    names = []
    try:
        with os.scandir(folder) as found:
            for entry in found:
                if len(names) >= hermes_api.HOME_ENTRIES:
                    names.append(None)
                    break
                names.append(entry.name)
    except OSError:
        return ()
    more = names[-1:] == [None]
    names = sorted(name for name in names if name is not None)
    return tuple((name, _stat(os.path.join(folder, name)), *(_stat(os.path.join(folder, name, i)) for i in inner))
                 for name in names) + ((("more",),) if more else ())


def check_inputs(name: str, root: Any) -> Any:
    """A signature of everything the member-profile check of profile ``name`` reads that can be looked at cheaply:
    the profile's home and its ``config.yaml``, ``.env``, ``gateway.json``, ``cron/jobs.json``, ``hooks/``, its skill
    bundles' folder, every entry of its ``plugins/`` folder with its manifest (the install record among them), its
    skills' folders, the YAML Hermes reads in a member's turn (``status_phrases``, ``locales``, ``profile.yaml``, the
    context-length cache), its working directory; the default profile's ``config.yaml`` (the operators and
    ``member_profile_keys``), the policy store and the configuration ledger (whether the profile serves members),
    the gateway's pid file and the fields of the running gateway's record the check reads (:func:`_gateway_record`;
    not the file itself, which Hermes rewrites at every turn boundary). A change of any of them changes the
    signature; what it does not show
    (Hermes' resolver and toolsets, the administrator's managed overlay, a skill's text, a file rewritten in place
    within one tick of the clock) is bounded by :data:`CHECK_TTL`."""
    from .. import hermes_api
    from ..managed import ledger, workspace

    if not hermes_api.valid_profile_name(name):
        return None
    base = Path(root) if root is not None else hermes_api.default_root()
    home = hermes_api.profile_home(name, base)
    data = base / "plugin-data" / hermes_api.PLUGIN
    bundles = hermes_api.bundles_dir(home)
    work = Path(workspace.path(home))
    return (
        tuple(_stat(p) for p in (home, home / "config.yaml", home / ".env", home / "gateway.json", home / "cron",
                                 home / "cron" / "jobs.json", home / "hooks", bundles, home / "plugins",
                                 home / "skills", work.parent, work, work / "HEAD", base / "config.yaml",
                                 data / manage.STORE_NAME, data / ledger.FILENAME, base / "gateway.pid")),
        str(bundles), _entries(home / "plugins", "plugin.yaml"), _entries(home / "skills"),
        # the YAML Hermes reads in a member's turn beside config.yaml (``hermes_api.HOME_YAML_FOLDERS``, the top of the
        # home: a file added or renamed there changes the home's own signature, one rewritten in place its own)
        tuple(_stat(home / name) for name in ("status_phrases.yaml", "profile.yaml", "context_length_cache.yaml",
                                              *hermes_api.HOME_READ_FILES)),
        tuple(_entries(home / name) for name in hermes_api.HOME_YAML_FOLDERS),
        _gateway_record(base / "gateway_state.json"),
        # Hermes' own state it opens in a member's turn (``hermes_api.STATE_FILES``, ``STATE_FOLDERS``): every entry of
        # its folders that is no regular file or folder, so a FIFO, a device or a link put there is seen by the next
        # message, and a folder that can no longer be listed; not the regular files, which Hermes writes in members'
        # turns (one grown in place is seen within CHECK_TTL). Those at the top of the home change the home's own
        # signature when one is added, replaced or renamed. A folder whose entries grow with the use of the profile
        # (``hermes_api.GROWN_FOLDERS``: request dumps) is not listed here, so a message costs the same in a profile's
        # first week and after a year: its own kind and mode, and the kind of each file of STATE_FILES in it.
        tuple(_entry_kinds(home / name) for name in hermes_api.STATE_FOLDERS if name not in hermes_api.GROWN_FOLDERS),
        tuple(_kind(home / name) for name in hermes_api.GROWN_FOLDERS),
        tuple(_kind(home / name) for name in hermes_api.STATE_FILES if name.split("/")[0] in hermes_api.GROWN_FOLDERS),
        tuple(_stat(home / name) for name in hermes_api.STATE_FILES if "/" not in name),
    )


def _kind(path: Any) -> Any:
    """``(kind, mode, kind with links followed)`` of ``path``, None where it is missing, the error's name where it
    cannot be looked at: what tells a FIFO, a device or a link put in its place, or a folder made unlistable, and not a
    file rewritten (Hermes rewrites its own state at every turn)."""
    try:
        own = os.lstat(path)
    except (FileNotFoundError, NotADirectoryError):
        return None
    except OSError as exc:
        return type(exc).__name__
    try:
        followed: Any = stat.S_IFMT(os.stat(path).st_mode)
    except OSError as exc:
        followed = type(exc).__name__
    return stat.S_IFMT(own.st_mode), stat.S_IMODE(own.st_mode), followed


def _entry_kinds(folder: Any) -> tuple:
    """``(name, kind, kind with links followed, link target)`` of every entry of ``folder`` that is no regular file and
    no folder (a link, a FIFO, a device, a socket), of the first ``hermes_api.HOME_ENTRIES`` entries, with a marker after
    them where there are more: what the look's sweep of Hermes' state folders judges (``hermes_api._swept``), without
    the regular files Hermes creates, rewrites and deletes there in members' turns (its caches, scratch files, logs, the
    metrics database's journal), so those cost the next message no new check."""
    from .. import hermes_api

    out: list[tuple] = []
    listed = 0
    try:
        with os.scandir(folder) as found:
            for entry in found:
                listed += 1
                if listed > hermes_api.HOME_ENTRIES:
                    out.append(("more",))
                    break
                path = os.path.join(folder, entry.name)
                try:
                    # what the listing tells, without a call of its own for a regular file or a folder
                    if entry.is_dir(follow_symlinks=False) or entry.is_file(follow_symlinks=False):
                        continue
                    own = stat.S_IFMT(entry.stat(follow_symlinks=False).st_mode)
                except OSError as exc:
                    out.append((entry.name, type(exc).__name__))
                    continue
                if own in (stat.S_IFREG, stat.S_IFDIR):
                    continue
                target = os.readlink(path) if own == stat.S_IFLNK else None
                try:
                    followed = stat.S_IFMT(os.stat(path).st_mode)
                except OSError as exc:
                    followed = type(exc).__name__
                out.append((entry.name, own, followed, target))
    except OSError as exc:
        return (type(exc).__name__,)
    return tuple(sorted(out, key=repr))


def member_profile_ok(name: str, root: Any) -> bool:
    """A member profile (the policy names it, or the running gateway still routes members there until it
    restarts: ``manage.serves_members``) whose check passes now, with the operator's ``member_profile_keys``.
    The result is reused while :func:`check_inputs` is unchanged, for at most :data:`CHECK_TTL` seconds: a change of
    the profile is seen by the next message."""
    now = time.monotonic()
    inputs = check_inputs(name, root)
    cached = _CHECKS.get(name)
    if cached is not None and now - cached[0] < CHECK_TTL and cached[1] == inputs:
        # a lock Hermes waits for without a time limit is asked at every message, not reused: one taken after the
        # last check would hold this very message's dispatch (the class review of 4.2.6); free, it costs an open
        if cached[2] and _held_now(name, root):
            logger.warning("ctx_discord_policy: member profile %r: a lock the gateway waits for is held by another "
                           "process", name)
            return False
        return cached[2]
    ok = manage.serves_members(name, root) and manage.check_member_profile(name, root).ok
    if not ok:
        logger.warning("ctx_discord_policy: member profile %r fails its check or is not named by the policy",
                       name)
    # stamped when the check is done, with the signature taken before it: a check that takes longer than CHECK_TTL is
    # reused for CHECK_TTL like any other (the independent review of 4.2.6: stamped before, it was never reused)
    _CHECKS[name] = (time.monotonic(), inputs, ok)
    return ok


def _held_now(name: str, root: Any) -> bool:
    """Whether another process holds a lock of ``hermes_api.LOCKED_FILES`` in the home of profile ``name`` now."""
    from .. import hermes_api

    if not hermes_api.valid_profile_name(name):
        return False
    base = Path(root) if root is not None else hermes_api.default_root()
    return bool(hermes_api.held_locks(hermes_api.profile_home(name, base)))


def _slug(name: str) -> str:
    """A skill name as a command (Hermes' ``slugify_skill_name``: lower case, ``_`` and spaces as ``-``)."""
    text = re.sub(r"[^a-z0-9-]", "", str(name).lower().replace(" ", "-").replace("_", "-"))
    return re.sub(r"-{2,}", "-", text).strip("-")


def _kinds(text: str) -> list[str]:
    """The reference kinds Hermes' own parser finds in ``text``; where it cannot be asked, anything that looks
    like one (fail closed)."""
    from .. import hermes_api

    kinds = hermes_api.reference_kinds(text)
    if kinds is None:
        kinds = ["@"] if _REFERENCE_LIKE.search(text) else []
    return list(kinds)


def references(texts: Any) -> list[str]:
    """The kinds of the ``@`` references Hermes would expand in any of ``texts``, each read as written, and with
    control characters blanked and ``[``, ``]`` and ``|`` both deleted (what Hermes does to a display name before
    it labels a message with it, :func:`display_names`) and blanked: whichever way a text's brackets and bars end
    up, a reference they hide is found (fail closed)."""
    found: set[str] = set()
    for text in texts:
        text = str(text or "")
        if "@" in text:
            blank = _CONTROL.sub(" ", text)
            for variant in dict.fromkeys((text, _TAG_DELIMITERS.sub(" ", blank), _TAG_DELIMITERS.sub("", blank))):
                found.update(_kinds(variant))
    return sorted(found)


def _tag_safe(name: Any) -> str:
    """Hermes' ``tag_safe_display_name`` as of main, 0.23.5 and 0.23.2, for where it cannot be asked (the contract
    suite checks that the two agree)."""
    text = str(name).replace("\r\n", "\n").replace("\r", "\n").replace("\n", " ")
    text = " ".join("".join(ch if ch >= " " or ch == "\t" else " " for ch in text).split())
    if len(text) > _NAME_MAX:
        text = text[:_NAME_MAX - 3] + "..."
    return " ".join(_TAG_DELIMITERS.sub("", text).split())


def display_names(name: Any) -> list[str]:
    """A sender's display name as Hermes puts it into a shared session's ``[name]`` label: through Hermes' own
    ``tag_safe_display_name`` where it can be asked, and through the plugin's copy of it; each also with a
    reference kind the name leaves without a value (``@folder:`` at its end or before a space) given one, as the
    label's closing ``]`` or the ``...`` of a shortened name give it (fail closed against a change of either)."""
    from .. import hermes_api

    out: dict[str, None] = {}
    for form in (hermes_api.tag_safe_display_name(name), _tag_safe(name)):
        if form is not None:
            out[form] = None
            out[_OPEN_KIND.sub(r"\1_", form)] = None
    return list(out)


def message_texts(event: Any) -> list[str]:
    """Every text of a message that Hermes joins to it before it expands ``@`` references
    (``gateway/run_inbound.py:_prepare_inbound_message_text``): the message, with the text of documents the adapter
    inlined (the message replied to's text attachments among them); the channel history Hermes backfills
    (``channel_context``); the sender's display name as written and as Hermes labels it (:func:`display_names`);
    the text of the message replied to (Hermes adds it after the expansion: read anyway, fail closed); and the
    attachments' original names and cached file names (the notes Hermes writes for documents, audio and video
    files). Besides, the message as Hermes joins it in a shared session before the expansion
    (``_prefix_inbound_sender_context``): ``[name] text``, after the channel history and ``[New message]``, once
    per form of the name, so a reference that only the joining makes (a name ending in ``@folder:`` before the
    label's ``]``) is read too. What Hermes adds after this hook (an image's description, a voice message's
    transcript) is :func:`member_turn_refusal`'s. This is how Hermes 1.0.0 and older (and ``main`` before 2026-12-09)
    expand; since NousResearch/hermes-agent#165870 Hermes expands only the sender's own text
    (``gateway/session_context_refs.py:authored_reference_context``) and keeps the rest literal. The hook reads all
    of it on every Hermes: the releases it supports include the older ones, and a dropped message is the closed
    side."""
    source = getattr(event, "source", None)
    text = str(getattr(event, "text", None) or "")
    context = getattr(event, "channel_context", None)
    name = getattr(source, "user_name", None)
    texts = [text, context, name, getattr(event, "reply_to_text", None)]
    texts += list(getattr(event, "media_filenames", None) or [])
    texts += [str(url).replace("\\", "/").rsplit("/", 1)[-1] for url in (getattr(event, "media_urls", None) or [])]
    for form in display_names(name) if name else ():
        labelled = f"[{form}] {text}"
        texts += [form, f"{context}\n\n[New message]\n{labelled}" if context else labelled]
    return list(dict.fromkeys(str(t) for t in texts if t))


def command(event: Any) -> Optional[str]:
    """The command Hermes reads in ``event`` (``MessageEvent.get_command``: leading attachment lines dropped, lower
    case, ``@bot`` cut off), or None; mirrored for an event without that method."""
    get = getattr(event, "get_command", None)
    if callable(get):
        return get() or None
    text = _ATTACHMENT_LINES.sub("", str(getattr(event, "text", "") or "").lstrip()).lstrip()
    if not text.startswith("/") or not text[1:].strip():
        return None
    raw = text.split(maxsplit=1)[0][1:].lower().split("@", 1)[0]
    return None if not raw or "/" in raw else raw


def host_content(event: Any, home: Any) -> Optional[str]:
    """Why a member's message would bring host content into the turn, or None: an ``@`` reference Hermes would
    expand in any of :func:`message_texts`, or a command Hermes reads as a skill or a skill bundle of the member
    profile (``/<skill>``, ``/<bundle>``; Hermes matches ``_`` as ``-``)."""
    from .. import hermes_api

    kinds = references(message_texts(event))
    if kinds:
        return "an @ reference Hermes would expand (" + ", ".join(kinds) + ")"
    word = command(event)
    if word and home is not None:
        names = hermes_api.skill_names(home)
        bundles = hermes_api.bundle_names(home)
        if names is None or bundles is None:
            return "a command whose skills cannot be listed" if hermes_api.hermes_available() else None
        if _slug(word) in {_slug(n) for n in names | bundles}:
            return f"the skill command /{_slug(word)}"
    return None


def _flat(message: Any) -> str:
    """A turn's user message as text: a string, or the text parts of multimodal content."""
    if isinstance(message, str):
        return message
    if isinstance(message, (list, tuple)):
        return "\n".join(str(p.get("text") or "") if isinstance(p, dict) else str(p) for p in message)
    return str(message or "")


def stopped_server(guild_id: Any, root: Any) -> bool:
    """Whether the policy knows server ``guild_id`` but does not let it in (``pending``, ``paused``, ``unbound``,
    ``purged``): the rule ``pre_gateway_dispatch`` drops a non-operator's message by. A server the policy has never
    known is not stopped. Raises when the policy store cannot be read (callers fail closed)."""
    state = manage.server_state(str(guild_id), root)
    return state is not None and state != "active"


def member_turn_refusal(instance: Instance, user_message: Any, guild_id: Optional[str] = None) -> Optional[str]:
    """Why a non-operator's Discord turn in member profile ``instance`` must end before the model runs, or None:
    the profile fails its check now (a turn can reach the profile without ``pre_gateway_dispatch``: a command sent
    while the session ran a turn, a turn Hermes takes from its queue after a restart); the policy knows the turn's
    server (``guild_id``, ``identity.current().guild_id``; None in a direct message) but does not let it in
    (pending, paused, unbound, deleted: a pause or deactivation whose configuration write failed leaves Hermes
    admitting its members), as ``pre_gateway_dispatch`` decides for a message; or the turn's text (``user_message``,
    as ``pre_llm_call`` gets it: the message after Hermes' inbound step, references expanded) carries an ``@``
    reference Hermes would expand or Hermes' marker of an expansion. A server the policy has never known is left to
    Hermes' routes, as in ``pre_gateway_dispatch``. Fails closed, an unreadable policy store included."""
    try:
        if not member_profile_ok(instance.profile, instance.root):
            return TURN_REFUSED
        if guild_id and stopped_server(guild_id, instance.root):
            return TURN_REFUSED
        text = _flat(user_message)
        if any(marker in text for marker in EXPANSION_MARKERS) or references([text]):
            return HOST_CONTENT_REFUSED
        return None
    except Exception:
        logger.exception("ctx_discord_policy: checking a member's turn failed; the turn is ended")
        return TURN_REFUSED


def _prepared_stopped(instance: Instance, guild_id: Any) -> bool:
    """Whether profile ``instance``, prepared by the plugin for members (:func:`holds_stream`) though no longer named
    for them, gets a turn of server ``guild_id`` that the policy stopped (:func:`stopped_server`). Fails closed."""
    try:
        return holds_stream(instance) and stopped_server(guild_id, instance.root)
    except Exception:
        logger.exception("ctx_discord_policy: checking a turn's server failed; the turn is ended")
        return True


_REPLIES: set = set()
_DECLINED: dict[tuple[str, str], float] = {}


def _may_decline(source: Any) -> bool:
    """At most one short reply per member and chat within :data:`DECLINE_WINDOW`: a member who sends many dropped
    messages does not get the bot to send as many (process memory of this profile's copy only, bounded by
    :data:`DECLINE_KEEP`; a member's messages in one chat are routed to one profile)."""
    key = (str(getattr(source, "chat_id", "") or ""), str(getattr(source, "user_id", "") or ""))
    now = time.monotonic()
    last = _DECLINED.get(key)
    if last is not None and now - last < DECLINE_WINDOW:
        return False
    if len(_DECLINED) >= DECLINE_KEEP:
        for old in sorted(_DECLINED, key=_DECLINED.__getitem__)[:DECLINE_KEEP // 2]:
            _DECLINED.pop(old, None)
    _DECLINED[key] = now
    return True


def _decline(gateway: Any, event: Any, source: Any) -> None:
    """A short reply through the gateway's own adapter (``gateway.adapters[platform].send``, what Hermes' hook
    documentation names for side-channel replies), scheduled on the gateway's loop; nothing without one, nothing
    when the member got one in this chat within :data:`DECLINE_WINDOW`. The reply is a fixed text."""
    try:
        adapter = (getattr(gateway, "adapters", None) or {}).get(getattr(source, "platform", None))
        chat_id = getattr(source, "chat_id", None)
        if adapter is None or not chat_id:
            return
        loop = asyncio.get_running_loop()
        if not _may_decline(source):
            return
        task = loop.create_task(adapter.send(str(chat_id), HOST_CONTENT_REFUSED,
                                             reply_to=getattr(event, "message_id", None)))
        _REPLIES.add(task)
        task.add_done_callback(_REPLIES.discard)
    except RuntimeError:
        return                                     # no running loop (a synchronous caller): drop silently
    except Exception:
        logger.exception("ctx_discord_policy: the reply to a dropped message could not be sent")


def _is_operator(root: Any, user_id: Any) -> bool:
    uid = str(user_id or "").strip()
    return bool(uid) and uid in config.operators(root)


# ── hooks ────────────────────────────────────────────────────────────────────────────────────────────

def dispatch_decision(instance: Instance, event: Any, source: Any) -> tuple[Optional[dict], bool]:
    """What ``pre_gateway_dispatch`` answers for a Discord message of ``source``, and whether the sender gets the
    short reply: everything that reads files (the policy store, the ledger, the configuration, the member-profile
    check, Hermes' parser and skill lists), so it runs off the gateway's loop. Raises on a failure (the caller drops
    the message)."""
    if not managing(instance.root):
        return None, False
    if _is_operator(instance.root, getattr(source, "user_id", None)):
        return None, False
    guild_id = str(getattr(source, "scope_id", None) or getattr(source, "guild_id", None) or "")
    state = manage.server_state(guild_id, instance.root) if guild_id else None
    if state is not None and state != "active":
        # Members of a server the policy does not let in are dropped even while Hermes' configuration still admits
        # them (a pause or deactivation whose write failed, or not yet applied).
        return {"action": "skip",
                "reason": f"ctx_discord_policy: a non-operator's Discord message in a server that is {state} "
                          "in the policy"}, False
    profile = str(getattr(source, "profile", None) or "default")
    if profile != "default" and member_profile_ok(profile, instance.root):
        from .. import hermes_api

        why = host_content(event, hermes_api.profile_home(profile, instance.root))
        if why is None:
            return None, False
        logger.info("ctx_discord_policy: a non-operator's Discord message with %s was dropped", why)
        return {"action": "skip", "reason": f"ctx_discord_policy: a non-operator's Discord message with {why}"}, True
    return {"action": "skip",
            "reason": f"ctx_discord_policy: a non-operator's Discord message routed to profile {profile!r}, "
                      "which is not a member profile that passes its check"}, False


def make_pre_gateway_dispatch(instance: Instance):
    """An ``async def`` callback: Hermes awaits it on the gateway's loop (``ainvoke_hook``) without a time limit,
    and its decision (:func:`dispatch_decision`, which reads files and runs the member-profile check) runs in a
    worker thread, so the loop and every other platform of the gateway go on meanwhile; the short reply is scheduled
    on the loop. Any failure drops the message."""
    async def on_pre_gateway_dispatch(event: Any = None, gateway: Any = None, **_: Any) -> Optional[dict]:
        try:
            source = getattr(event, "source", None)
            if source is None or getattr(event, "internal", False):
                return None
            platform = getattr(getattr(source, "platform", None), "value", getattr(source, "platform", None))
            if str(platform or "").strip().lower() != "discord":
                return None
            result, reply = await asyncio.to_thread(dispatch_decision, instance, event, source)
            if reply:
                _decline(gateway, event, source)
            return result
        except Exception:
            logger.exception("ctx_discord_policy: pre_gateway_dispatch failed; the message is dropped")
            return {"action": "skip", "reason": "ctx_discord_policy: the policy check failed"}

    return on_pre_gateway_dispatch


def make_pre_llm_call(instance: Instance):
    def on_pre_llm_call(*, platform: str = "", user_message: Any = None, **_: Any) -> Optional[dict]:
        turn = identity.current(platform)
        if not turn.is_discord:
            return None
        member = instance.is_member_profile()
        if member and turn.actor_id and not _is_operator(instance.root, turn.actor_id):
            refused = member_turn_refusal(instance, user_message, guild_id=turn.guild_id or None)
            if refused is not None:
                logger.info("ctx_discord_policy: a non-operator's turn in member profile %r was ended",
                            instance.profile)
                return {"action": "block", "message": refused}
        elif not member and turn.actor_id and turn.guild_id and not _is_operator(instance.root, turn.actor_id) \
                and _prepared_stopped(instance, turn.guild_id):
            # A profile the plugin prepared for members that nothing names any more (the policy deleted its last
            # server, which takes the bot's general member profile with it): a member of a server the policy
            # stopped still ends here, as in a member profile.
            logger.info("ctx_discord_policy: a non-operator's turn of a stopped server in profile %r was ended",
                        instance.profile)
            return {"action": "block", "message": TURN_REFUSED}
        if not turn.guild_id:
            return None
        try:
            guild = manage.configured_guilds(instance.root).get(turn.guild_id)
        except Exception:
            logger.exception("ctx_discord_policy: reading the policy store failed")
            guild = None
        operator = _is_operator(instance.root, turn.actor_id)
        # Only a turn that names its sender: a scheduled or background turn has none and is not a member's.
        if not member and turn.actor_id and not operator and (guild is not None or managing(instance.root)):
            return {"action": "block", "message": TURN_REFUSED}
        if guild is None:
            return None
        try:
            from .. import tools
            from ..turn import context, facts

            found = facts.read(instance.root, turn.message_id, wait=2.0) if turn.message_id else None
            text = context.build(guild, lane="public" if member else "operator", facts=found,
                                 channel_id=turn.channel_id, root=instance.root, history_tool=tools.HISTORY_TOOL)
            return {"context": text}
        except Exception:
            logger.exception("ctx_discord_policy: building the turn context failed; the turn runs without it")
            return None

    return on_pre_llm_call


def make_pre_tool_call(instance: Instance):
    def on_pre_tool_call(*, tool_name: str = "", args: Any = None, **_: Any) -> Optional[dict]:
        try:
            turn = identity.current()
            if not turn.is_discord:
                return None
            if instance.is_member_profile():
                from .. import tools

                return None if tools.allowed(str(tool_name or ""), args) else {"action": "block",
                                                                              "message": BLOCK_MEMBER_TOOL}
            if turn.actor_id and not _is_operator(instance.root, turn.actor_id) and managing(instance.root):
                return {"action": "block", "message": BLOCK_NOT_OPERATOR}
            return None
        except Exception:
            logger.exception("ctx_discord_policy: pre_tool_call failed")
            return {"action": "block", "message": BLOCK_INTERNAL}

    return on_pre_tool_call


def make_transform_llm_output(instance: Instance):
    def on_transform_llm_output(*, response_text: str = "", platform: str = "", **_: Any) -> Optional[str]:
        try:
            turn = identity.current(platform)
            if not turn.is_discord or not instance.is_member_profile():
                return None
            clean = answer.member_answer(str(response_text or ""), turn.actor_id)
            return clean if clean and clean != response_text else None
        except Exception:
            logger.exception("ctx_discord_policy: transform_llm_output failed; the answer is replaced")
            return "(The answer could not be checked and was withheld.)"

    return on_transform_llm_output


def hook_names(instance: Instance) -> list[str]:
    """The hooks every profile's copy registers (:func:`register`)."""
    return ["pre_llm_call", "pre_tool_call", "transform_llm_output", "pre_gateway_dispatch"]


def holds_stream(instance: Instance) -> bool:
    """Whether a member's answer must not stream: a profile the policy names for members, or one the plugin
    prepared for them (its Discord toolsets are the plugin's). Hermes then sends the answer once, after the
    filter (``hold_stream``); an operators' profile keeps its streaming."""
    if instance.is_bot_profile:
        return False
    if instance.is_member_profile():
        return True
    from .. import hermes_api
    from ..managed.desired import MEMBER_TOOLSETS

    config = hermes_api.read_yaml_cached(hermes_api.config_path(instance.home), distinct=False) or {}
    toolsets = config.get("platform_toolsets") if isinstance(config.get("platform_toolsets"), dict) else {}
    return list(toolsets.get("discord") or ()) == list(MEMBER_TOOLSETS)


def register(ctx: Any, instance: Instance) -> None:
    """Every hook in every profile. ``pre_gateway_dispatch`` too: Hermes asks the plugins of the profile a message
    is routed to (the gateway runs it in that profile's runtime scope, ``get_plugin_manager`` answers for the
    scope's home), so a member's message routed to a member profile reaches only that profile's copy. Hermes asks
    one profile's plugins once per message, so the hook acts once."""
    ctx.register_hook("pre_llm_call", make_pre_llm_call(instance))
    ctx.register_hook("pre_tool_call", make_pre_tool_call(instance))
    ctx.register_hook("transform_llm_output", make_transform_llm_output(instance),
                      hold_stream=holds_stream(instance))
    ctx.register_hook("pre_gateway_dispatch", make_pre_gateway_dispatch(instance))
