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
* the middleware ``llm_request`` and the hooks ``pre_api_request`` and ``post_api_request`` (every profile but the default
  one, whose requests stay untouched): a member's turn does not tell the model about the machines the operator opened to the
  agent (``dsp.turn.machines``), nor about the home channels of the bot (``dsp.turn.homes``). Hermes sends some requests past
  that middleware, among them the summary it asks for when a turn used up its rounds, and a later Hermes may call it no
  more. So where there is something to keep back, an answer goes out only if every request of the turn was in the plugin's
  hands and it is what came back for one of them, and what goes out is the text that came back (:func:`told`). An interrupted
  turn ends with one fixed text (:data:`INTERRUPTED_TURN`).
* ``on_stream_end`` (profiles whose answers do not stream, :func:`holds_stream`): the white space at which the pieces of a long
  answer meet, as the model wrote it. Where it wrote none they meet as in Hermes' answer: with a new line, or with nothing in
  between (:func:`_as_answered`). The hook only listens.

Where the operator has members' turns run in a second Hermes (``dsp.second``, off unless a profile is named), the message
is routed to the profile's front: ``pre_gateway_dispatch`` there asks the same questions, then marks the text with whose
message it is and lets it go to the relay, if that answers. Hermes hands such a turn on before it builds an agent; one that
comes to a front, or to the member profile behind it, all the same is ended by each of the other three hooks.
"""

from __future__ import annotations

import asyncio
import collections
import concurrent.futures
import logging
import os
import re
import threading
import time
from typing import Any, Callable, Optional

from .. import config, hermes_api, manage
from ..instance import Instance
from ..managed import checker
from ..second import attachments, front, mark, relay
from ..second import profiles as second
from ..turn import answer, homes, identity, machines, notes

logger = logging.getLogger("ctx_discord_policy")

BLOCK_MEMBER_TOOL = ("BLOCKED by ctx_discord_policy: this Discord turn runs in a member profile; only the "
                     "member tools of this server are available.")
BLOCK_NOT_OPERATOR = ("BLOCKED by ctx_discord_policy: this Discord turn was written by someone who is not an "
                      "operator, and it runs in an operators' profile.")
BLOCK_UNCHECKED = ("BLOCKED by ctx_discord_policy: the member profile of this Discord turn was not checked before the turn, "
                   "so no tool runs in it.")
BLOCK_ELSEWHERE = "BLOCKED by ctx_discord_policy: members' turns of this profile run in another process, never here."
BLOCK_INTERNAL = "BLOCKED by ctx_discord_policy: the policy check failed internally, so the tool call is refused."
TURN_REFUSED = ("This server's members are answered in their own profile, and this message did not reach it. "
                "Please try again later.")
ANSWER_WITHHELD = "This answer could not be completed. Please try again, or ask for less at a time."
# How a turn ends that was interrupted while the model was asked (the contract suite compares it), and the one text a member's turn
# ends with then, whatever time it took: nothing is sent for it.
INTERRUPTED = re.compile(r"Operation interrupted: waiting for model response \([0-9]+\.[0-9]s elapsed\)\.")
INTERRUPTED_TURN = "Operation interrupted: waiting for model response (0.0s elapsed)."
# Worded so that Hermes' parser finds no reference in it: a member who replies to it quotes it into the turn.
HOST_CONTENT_REFUSED = ("This message was not passed on: references that start with @ (file, folder, diff, git, url) "
                        "and skill commands are not available here. Please write it without them.")
# Anything that looks like the start of one of Hermes' references: what its parser is asked about first, and all there
# is to go by when it cannot be asked (fail closed). The start is only looked at (``(?=...)``), so one that is the value
# of another (``@note:@file:x``) is found as well.
# What of Hermes' own commands a member may use where their turns run in a second Hermes: these ask no model. Others may,
# in the gateway, which is what the second Hermes is there against; so no command counts that is not named here.
FRONT_COMMANDS = frozenset({"new", "reset", "stop", "help", "commands", "whoami"})
_REFERENCE_LIKE = re.compile(r"(?<![\w/])(?=(@[A-Za-z][A-Za-z0-9_-]*:\S|@(?:diff|staged)\b))")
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
    Discord's allowlist. A policy store or ledger that cannot be read counts as managing: closed, not open; so does a
    ``config.yaml`` that cannot be read, where the plugin was ever set up (it has a store or a ledger)."""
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

        folder = hermes_api.plugin_data_dir(root)
        data = ledger.load(folder)
        if data.get("routes") or ledger.let_in(data) or owned_roles(data):
            return True
        document = hermes_api.read_yaml_cached(hermes_api.config_path(root), distinct=False)
        if document is None:
            if not hermes_api.config_is_empty(root):
                return any(_there(folder / name) for name in (manage.STORE_NAME, ledger.FILENAME))
            document = {}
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


def _there(path: Any) -> bool:
    """Whether something is at ``path``, or it cannot be looked at."""
    try:
        os.stat(path)
    except (FileNotFoundError, NotADirectoryError):
        return False
    except OSError:
        pass
    return True


def member_profile(name: str, root: Any, since: float, landed: Optional[checker.Flight] = None) -> Any:
    """A member profile (the policy names it, or the running gateway still routes members there until it restarts:
    ``manage.serves_members``) and its check, with the operator's ``member_profile_keys``: False where it is none, the
    check's answer (:class:`dsp.managed.checker.Answer`), or the check to wait for. Never waits itself. The answer is reused
    while nothing the check looked at has changed, so a change of the profile is seen by the next message, and an unchanged
    one costs its files' signatures; one made after ``since`` is seen by the next message at the latest."""
    if not manage.serves_members(name, root):
        logger.warning("ctx_discord_policy: profile %r is not named by the policy", name)
        return False
    behind = second.behind(name, root)
    if behind is None and second.switched_on(name, root):
        logger.warning("ctx_discord_policy: members' turns of profile %r run in a second Hermes, and the running gateway "
                       "still routes them to the profile itself; an apply and a restart of the gateway change that", name)
        return False
    if behind is not None and (wrong := front.problems(behind, root)):
        logger.warning("ctx_discord_policy: member profile %r cannot be reached: %s", behind, wrong[0])
        return False
    answer = manage.look_at_member_profile(behind or name, root, since, landed)
    if isinstance(answer, checker.Answer) and not answer.check.ok:
        logger.warning("ctx_discord_policy: member profile %r fails its check: %s", name, answer.check.problems[0])
    return answer


def member_profile_ok(name: str, root: Any, wait: Optional[float] = None) -> bool:
    """Whether profile ``name`` is a member profile whose check passes (:func:`member_profile`), for a caller that can wait
    ``wait`` seconds (None: until the check's own limit). An answer that has not come by then is no."""
    since = checker.now()
    landed = None
    while True:
        found = member_profile(name, root, since, landed)
        if not isinstance(found, checker.Flight):
            return bool(found) and found.check.ok
        try:
            found.future.result(None if wait is None else max(0.0, since + wait - checker.now()))
        except concurrent.futures.TimeoutError:
            logger.warning("ctx_discord_policy: the check of member profile %r is not done after the %.0f s a hook may "
                           "take; the turn is ended", name, wait)
            return False
        landed = found


def is_front(profile: str, root: Any) -> bool:
    """Whether ``profile`` is a front: of a profile that is switched on, or one the plugin made for one that was."""
    return profile.endswith(second.SUFFIX) and (second.behind(profile, root) is not None or front.is_one(
        hermes_api.profile_home(profile, root)))


def elsewhere(instance: Instance, turn: Any) -> bool:
    """Whether a turn that got here belongs into the second Hermes: every one of a front, whoever's it is and wherever it
    comes from, and every Discord turn of the member profile behind it. A front counts while its files are there, also
    after its profile was switched off. Where nobody can say, a front's turn does, and so does a Discord turn of every profile
    but one that surely has no members. Never raises: Hermes goes on with a turn whose ``pre_llm_call`` failed."""
    if instance.is_bot_profile:
        return False
    try:
        if instance.profile.endswith(second.SUFFIX):
            return is_front(instance.profile, instance.root)
        return turn.is_discord and second.switched_on(instance.profile, instance.root)
    except Exception:
        logger.warning("ctx_discord_policy: whether turns of profile %r belong into a second Hermes cannot be read",
                       instance.profile, exc_info=True)
        return instance.profile.endswith(second.SUFFIX) or instance.is_member_profile() is not False


def _slug(name: str) -> str:
    """A skill name as a command (Hermes' ``slugify_skill_name``: lower case, ``_`` and spaces as ``-``)."""
    text = re.sub(r"[^a-z0-9-]", "", str(name).lower().replace(" ", "-").replace("_", "-"))
    return re.sub(r"-{2,}", "-", text).strip("-")


def _kinds(text: str) -> list[str]:
    """The reference kinds Hermes' own parser finds in ``text``; where it cannot be asked, anything that looks
    like one (fail closed). The parser takes more than linear time for some texts, so it is asked about each start of
    a reference by itself (``@kind:`` and one character of its value: that makes it one), and about the whole text
    only where none of the starts is a reference to it."""
    from .. import hermes_api

    starts = dict.fromkeys(_REFERENCE_LIKE.findall(text))
    found: dict[str, None] = {}
    for start in starts:
        kinds = hermes_api.reference_kinds(start)
        if kinds is None:
            return ["@"]
        found.update(dict.fromkeys(kinds))
    if found:
        return list(found)
    kinds = hermes_api.reference_kinds(text)
    if kinds is None:
        kinds = ["@"] if starts else []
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


def host_content(event: Any, commands: Optional[frozenset[str]]) -> Optional[str]:
    """Why a member's message would bring host content into the turn, or None: an ``@`` reference Hermes would
    expand in any of :func:`message_texts`, or a command Hermes reads as a skill or a skill bundle of the member
    profile (``/<skill>``, ``/<bundle>``; Hermes matches ``_`` as ``-``). ``commands``: their names, as the profile's
    check found them; None where they cannot be listed."""
    from .. import hermes_api

    kinds = references(message_texts(event))
    if kinds:
        return "an @ reference Hermes would expand (" + ", ".join(kinds) + ")"
    word = command(event)
    if word and commands is None:
        return "a command whose skills cannot be listed" if hermes_api.hermes_available() else None
    if word and _slug(word) in {_slug(n) for n in commands}:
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


_WITHIN_THE_HOOK = object()


def member_turn_refusal(instance: Instance, user_message: Any, guild_id: Optional[str] = None,
                        wait: Any = _WITHIN_THE_HOOK) -> Optional[str]:
    """Why a non-operator's Discord turn in member profile ``instance`` must end before the model runs, or None:
    the profile fails its check now (a turn can reach the profile without ``pre_gateway_dispatch``: a command sent
    while the session ran a turn, a turn Hermes takes from its queue after a restart); the policy knows the turn's
    server (``guild_id``, ``identity.current().guild_id``; None in a direct message) but does not let it in
    (pending, paused, unbound, deleted: a pause or deactivation whose configuration write failed leaves Hermes
    admitting its members), as ``pre_gateway_dispatch`` decides for a message; or the turn's text (``user_message``,
    as ``pre_llm_call`` gets it: the message after Hermes' inbound step, references expanded) carries an ``@``
    reference Hermes would expand or Hermes' marker of an expansion. A server the policy has never known is left to
    Hermes' routes, as in ``pre_gateway_dispatch``. Fails closed, an unreadable policy store included.

    Hermes runs this hook within a limit of its own (``plugins.hook_callback_timeout``, 30 seconds unless set): a turn whose
    hook takes longer runs without its answer. So the check, which may take longer than that, is waited for half of it
    only, and the turn is ended where it is not done; the next one finds it. ``wait``: another limit, for a caller that is no
    hook (None: the check's own)."""
    from .. import hermes_api

    try:
        if not member_profile_ok(instance.profile, instance.root,
                                 wait=hermes_api.hook_wait() if wait is _WITHIN_THE_HOOK else wait):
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


# ── turns that were checked ──────────────────────────────────────────────────────────────────────────

CHECKED_KEEP = 4096       # turns and messages remembered per process; one that fell out counts as not checked


class _Checked:
    """Which of a member profile's turns were checked. Hermes lets a turn run whose ``pre_llm_call`` took too long, and asks
    that hook no more for a minute after (``plugins_dispatch._HOOK_TIMEOUT_SUPPRESSION_SECONDS``). The hooks that come later
    in the turn ask here: a turn whose hook did not come to its end in time gets no tool, and its answer is not sent. One
    Hermes did not ask the hook about at all counts by its message, which ``pre_gateway_dispatch`` let pass."""

    def __init__(self) -> None:
        self._known: collections.OrderedDict[tuple[str, str], bool] = collections.OrderedDict()
        self._lock = threading.Lock()

    def note(self, kind: str, key: Any, passed: bool) -> None:
        if not key:
            return
        with self._lock:
            self._known[(kind, str(key))] = passed
            self._known.move_to_end((kind, str(key)))
            while len(self._known) > CHECKED_KEEP:
                self._known.popitem(last=False)

    def passed(self, turn_id: Any, message_id: Any) -> bool:
        """The turn passed ``pre_llm_call``; or that hook was not asked about it (a side answer such as ``/btw``'s, which
        Hermes runs without it, or the minute after a timeout) and its message passed ``pre_gateway_dispatch``."""
        with self._lock:
            turn = self._known.get(("turn", str(turn_id or "")))
            return bool(self._known.get(("message", str(message_id or "")))) if turn is None else turn

    def noted(self, kind: str, key: Any) -> bool:
        with self._lock:
            return self._known.get((kind, str(key or "")), False)


_CHECKED = _Checked()


def _message_key(message_id: Any, chat_id: Any, user_id: Any) -> str:
    """What a message is known by in both hooks; one of Discord's own slash commands has no id: its chat and sender."""
    return str(message_id or "") or f"{chat_id or ''}/{user_id or ''}"


def unchecked(instance: Instance, turn: Any, turn_id: Any) -> bool:
    """Whether this is a member's turn nobody checked (:class:`_Checked`): one with a sender who is no operator."""
    return bool(turn.actor_id) and not _is_operator(instance.root, turn.actor_id) \
        and not _CHECKED.passed(turn_id, _message_key(turn.message_id, turn.chat_id, turn.actor_id))


class _Sent:
    """A request of a turn, and the text that came back for it."""
    __slots__ = ("after", "again", "id", "number", "shown", "wrote")

    def __init__(self, request_id: str = "", number: Any = None, after: str = "") -> None:
        self.id, self.number = request_id, number
        self.after: str = after                    # the text it asked on after (``machines.piece``)
        self.shown = ""                            # the text that came back; one that was cut off, as the next request shows it,
        self.again = False                         # which is the text this one asked on after itself
        self.wrote: list[str] = []                 # what its streams ended with ("" also: one that failed)

    def as_shown(self) -> str:
        return self.shown

    def as_written(self) -> str:
        """The text with the white space the model wrote at its ends, where a stream of this request ended with it, and else as it
        was shown. A text of which nothing is to be seen counts as it is: the next request shows an older one, or words of Hermes'.
        And where the next one asks on after the same text as this one, this one brought none, as one that failed."""
        unseen = ""
        for text in self.wrote:
            seen = hermes_api.visible_text(text).strip()
            if text and seen == self.shown.strip():
                return text
            unseen = unseen if seen else text or unseen
        return unseen if unseen or self.again else self.shown


class _Turn:
    """What is known of the requests of one turn."""
    __slots__ = ("ends", "lost", "pieces", "sent", "texts", "waiting")

    def __init__(self) -> None:
        self.lost = False                          # one of them went out past the plugin
        self.texts: list[_Sent] = []               # what came back since the last text that came back whole, and that one
        self.pieces: list[_Sent] = []              # those of them that were cut off,
        self.ends: Optional[_Sent] = None          # and the one that came back whole behind them
        self.waiting: Optional[_Sent] = None       # the last request that went out, until its text is there
        self.sent: dict[Any, _Sent] = {}           # by its number the last request whose text was cut off, or may be


class _Requests:
    """The requests of members' turns while there is something to keep back. A text counts only as what came back for the
    last request, and only in a turn whose every request went out as the plugin gave it back and has its text: whoever
    stops asking the plugin, or telling it, gets no answer out."""

    def __init__(self) -> None:
        self._turns: collections.OrderedDict[str, _Turn] = collections.OrderedDict()
        self._lock = threading.Lock()

    def went_out(self, turn_id: Any, request_id: Any, seen: bool, number: Any = None, after: str = "") -> None:
        """``number``: which call of the turn it is, as Hermes counts them; ``after``: the text it asks on after."""
        if not turn_id:
            return
        with self._lock:
            turn = self._turns.setdefault(str(turn_id), _Turn())
            self._turns.move_to_end(str(turn_id))
            while len(self._turns) > CHECKED_KEEP:
                self._turns.popitem(last=False)
            turn.lost = turn.lost or not seen
            turn.waiting = _Sent(str(request_id or ""), number, after)
            if not turn.lost:
                turn.sent[number] = turn.waiting

    def lose(self, turn_id: Any) -> None:
        self.went_out(turn_id, None, False)

    def wrote(self, turn_id: Any, number: Any, text: str) -> None:
        """``text``: what a stream of the turn's call ``number`` ended with. It is looked at once there is an answer (:meth:`gave`): it
        may be here only after the next request went out. A turn that gets no answer, or is not known, has no use for it."""
        with self._lock:
            turn = self._turns.get(str(turn_id or ""))
            sent = None if turn is None or turn.lost else turn.sent.get(number)
            if sent is not None:
                sent.wrote.append(text)

    def came_back(self, turn_id: Any, text: str, request_id: Any = None) -> None:
        """``request_id`` None: the request that waits, whichever it is; ``text`` was cut off, and the next one shows it, without
        the white space at its ends."""
        with self._lock:
            turn = self._turns.get(str(turn_id or ""))
            sent = None if turn is None else turn.waiting
            if sent is None or request_id not in (None, sent.id):
                return
            turn.waiting, sent.shown = None, text
            if request_id is None:
                sent.again, sent.after = "" != text.strip() == sent.after.strip(), ""
                turn.pieces.append(sent)
            else:                                  # it is there as it came back
                turn.sent.pop(sent.number, None)
                sent.wrote, sent.after = [], ""
            if text:
                if turn.ends is not None:          # it came back whole: no answer begins with it and goes on
                    del turn.texts[:turn.texts.index(turn.ends) + 1]
                turn.ends = None if request_id is None else sent
            if text or request_id is None:
                turn.texts.append(sent)

    def gave(self, turn_id: Any, answer_: str) -> Optional[str]:
        """The text that came back for ``answer_``, or None: the last one, or the last pieces of one that was cut off, or all pieces
        and the text behind them in one (a text beside a tool call may stand between them). Each as the model wrote it, and where that
        is not the answer, each as it was shown; and also without the thoughts and tool calls some models write into a text. They are
        compared without white space; what is given back is made of the texts that came back and of nothing else. Of the answer's
        white space one thing counts: whether two pieces meet in it without any (:func:`_as_answered`). For each way every text is
        cleaned at most once, and the pieces in one once more for each way Hermes joins them (:func:`_joined`)."""
        with self._lock:
            turn = self._turns.get(str(turn_id or ""))
            if turn is None or turn.lost or turn.waiting is not None:
                return None
            texts, pieces = list(turn.texts), list(turn.pieces)
            ends = turn.ends or _Sent()
        looked_at = None
        for text in (_Sent.as_written, _Sent.as_shown):
            own = [*filter(None, map(text, texts))], [*filter(None, map(text, pieces)), text(ends)]
            said = _answers(answer_, *own) if own != looked_at else ""
            if said:
                return said
            looked_at = own
        return None


def _answers(answer_: str, texts: list[str], pieces: list[str]) -> str:
    """What of ``texts``, or of ``pieces`` in one, is ``answer_`` but for its white space (:meth:`_Requests.gave`), and else nothing."""
    ways = []
    if len(pieces) > 1:
        once = _once(pieces)
        ways = [_joined(some) for some in ([pieces] if once == pieces else [pieces, once])]
    for clean in (_as_it_is, _without_thoughts, hermes_api.visible_text):
        own = next(filter(None, (_as_answered(answer_, *map(clean, way)) for way in ways)), "") or _ends_as(answer_, texts, clean)
        if own.strip():
            return own.strip()
    return ""


REPEATS = 32                                       # from how many characters on Hermes takes a text for one sent again


def _once(pieces: list[str]) -> list[str]:
    """``pieces``, each without what it repeats of the text in front of it: how it begins, where that text ends so. Hermes leaves it
    out where the model did not go on at the place it was cut off, as after a stream that broke."""
    kept, before = [], ""
    for piece in pieces:
        width, matched, back = min(len(before), len(piece)), 0, [0]
        if width >= REPEATS and piece[:REPEATS] in before[-width:]:
            text = [*piece[:width], None, *before[-width:]]                   # (one pass, whatever the texts)
            for char in text[1:]:
                while matched and char != text[matched]:
                    matched = back[matched - 1]
                matched += char == text[matched]
                back.append(matched)
        kept.append(piece[matched:] if matched >= REPEATS else piece)
        before += kept[-1]
    return kept


def _joined(pieces: list[str]) -> tuple[str, ...]:
    """The pieces of an answer in one, in the ways Hermes joins them: with a new line where neither has white space, and as they
    are. Once where that is the same."""
    whole = pieces[:1]
    for before, piece in zip(pieces, pieces[1:]):
        whole += [piece] if before[-1:].isspace() or piece[:1].isspace() or not piece else ["\n", piece]
    return tuple(dict.fromkeys(("".join(whole), "".join(pieces))))


def _as_answered(answer_: str, *joined: str) -> str:
    """The one of ``joined`` (:func:`_joined`) that is ``answer_`` but for its white space, and else nothing. Where both are, they
    differ in the white space at which two pieces meet, and each place is as the second has it where ``answer_`` has it so, and else
    as the first: Hermes joins the pieces of one answer with a new line here and with nothing there."""
    wanted = "".join(answer_.split())
    ways = [text for text in joined if "".join(text.split()) == wanted]
    if len(ways) < 2:
        return "".join(ways)
    said, lines, bare = map(_spaces, (answer_, *ways))
    own, at = [], 0
    for place in sorted(lines.keys() | bare.keys()):
        own += [wanted[at:place], (bare if said.get(place) == bare.get(place) else lines).get(place, "")]
        at = place
    return "".join(own) + wanted[at:]


def _spaces(text: str) -> dict[int, str]:
    """The white space in ``text``, each by the number of other characters in front of it."""
    found, before = {}, 0
    for space in re.finditer(r"\s+", text):
        found[space.start() - before] = space.group()
        before += len(space.group())
    return found


def _ends_as(answer_: str, texts: list[str], clean: Callable[[str], str]) -> str:
    """What ``clean`` leaves of the last of ``texts``, or of the last ones, joined, where that is ``answer_`` but for its white space,
    and else nothing: looked at from the end, as long as it fits."""
    wanted = "".join(answer_.split())
    end, own = len(wanted), []
    for text in reversed(texts):
        own.append(clean(text))
        part = "".join(own[-1].split())
        if not wanted.endswith(part, 0, end):
            return ""
        end -= len(part)
        if not end:
            return _as_answered(answer_, *_joined(own[::-1]))
    return ""


_THOUGHT = re.compile(r"<(/?)(think|thinking|reasoning|thought|reasoning_scratchpad)\b[^<>]*>", re.IGNORECASE)


def _as_it_is(text: str) -> str:
    return text


def _without_thoughts(text: str) -> str:
    """``text`` without what stands between a thought's opening tag and its closing one; an opening tag alone stays."""
    kept, end, opened = [], 0, {}
    for tag in _THOUGHT.finditer(text):                        # once through, however many tags are never closed
        name = tag.group(2).lower()
        if not tag.group(1):
            opened.setdefault(name, tag.start())
        elif name in opened:
            kept.append(text[end:opened[name]])
            end, opened = tag.end(), {}
    return "".join(kept) + text[end:]


_REQUESTS = _Requests()
SOURCE = "ctx_discord_policy"                      # by this Hermes names the plugin's change of a request


def _keeps_back(instance: Instance, turn_id: Any) -> bool:
    """Whether there is something a member is not told: a machine opened to the agent or a home channel, now or in a prompt
    of this turn, or another platform in one. Where nobody can say, there is."""
    return _CHECKED.noted("named", turn_id) or machines.opened(instance.root) != [] or homes.known() != []


def told(instance: Instance, turn_id: Any, response_text: str) -> Optional[str]:
    """The answer of a member's turn that goes out for ``response_text``. Where there is something the turn is not told
    (:func:`_keeps_back`), it is what came back for a request the plugin had in its hands, or None: it is not that, or a request of
    the turn was not in them (:class:`_Requests`)."""
    return _REQUESTS.gave(turn_id, response_text) if _keeps_back(instance, turn_id) else response_text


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


def _decline(gateway: Any, event: Any, source: Any, text: str = HOST_CONTENT_REFUSED) -> None:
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
        task = loop.create_task(adapter.send(str(chat_id), text,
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

def _onward(instance: Instance, event: Any, source: Any) -> Optional[dict]:
    """What a message that may go on needs on its way: nothing in the gateway's own turn; to a front's relay, the mark that
    says whose it is (:mod:`dsp.second.mark`). A command keeps its words: Hermes answers it itself. Attachments are taken off
    the message and noted in the mark (:mod:`dsp.second.attachments`): Hermes would have a model describe a picture, or write
    down what is said in a recording, before it hands the text on."""
    behind = second.behind(str(getattr(source, "profile", None) or ""), instance.root)
    if behind is None or command(event):
        return None
    # Hermes' word for "one input of several people" is an empty name beside the first one's in the source: then neither the
    # sender nor the message is told, as what one of them replied to is not the others'.
    sender = getattr(event, "user_id", None)
    if sender is None:
        sender = getattr(source, "user_id", None)
    files = attachments.noted(event, front.homes_of_pictures(behind, instance.root))
    # All that is kept beside media_urls, one entry for each: Hermes refuses a message in which two of them differ in length.
    for name, there in list(vars(event).items()):
        if name.startswith("media_") and isinstance(there, list):
            there.clear()
    return {"action": "rewrite", "text": mark.add(
        str(getattr(event, "text", None) or ""), second.load(instance.root).keys[behind], files=files,
        message=getattr(event, "message_id", None) if sender else None, user=sender,
        guild=getattr(source, "scope_id", None) or getattr(source, "guild_id", None),
        channel=getattr(source, "parent_chat_id", None) or getattr(source, "chat_id", None))}


def dispatch_decision(instance: Instance, event: Any, source: Any, since: Optional[float] = None,
                      landed: Optional[checker.Flight] = None) -> Any:
    """What ``pre_gateway_dispatch`` answers for a Discord message of ``source``, and whether the sender gets the
    short reply (or which other one): everything that reads files (the policy store, the ledger, the configuration, the signatures of what the
    member-profile check looked at, Hermes' parser), so it runs off the gateway's loop. Where the check has to
    run first, the flight to wait for instead: the caller waits on the loop, not in one of its threads, and asks again.
    Raises on a failure (the caller drops the message)."""
    if not managing(instance.root):
        return None, False
    if _is_operator(instance.root, getattr(source, "user_id", None)):
        return _onward(instance, event, source), False
    guild_id = str(getattr(source, "scope_id", None) or getattr(source, "guild_id", None) or "")
    state = manage.server_state(guild_id, instance.root) if guild_id else None
    if state is not None and state != "active":
        # Members of a server the policy does not let in are dropped even while Hermes' configuration still admits
        # them (a pause or deactivation whose write failed, or not yet applied).
        return {"action": "skip",
                "reason": f"ctx_discord_policy: a non-operator's Discord message in a server that is {state} "
                          "in the policy"}, False
    profile = str(getattr(source, "profile", None) or "default")
    found = profile != "default" and member_profile(profile, instance.root, checker.now() if since is None else since,
                                                    landed)
    if isinstance(found, checker.Flight):
        return found
    if found and found.check.ok:
        why = host_content(event, found.commands)
        if why is None and (word := command(event)) and word not in FRONT_COMMANDS \
                and second.behind(profile, instance.root) is not None:
            why = f"the command /{word}, which is not available in a second Hermes"
        if why is None:
            _CHECKED.note("message", _message_key(getattr(event, "message_id", None), getattr(source, "chat_id", None),
                                                  getattr(source, "user_id", None)), True)
            return _onward(instance, event, source), False
        logger.info("ctx_discord_policy: a non-operator's Discord message with %s was dropped", why)
        return {"action": "skip", "reason": f"ctx_discord_policy: a non-operator's Discord message with {why}"}, True
    return {"action": "skip",
            "reason": f"ctx_discord_policy: a non-operator's Discord message routed to profile {profile!r}, "
                      "which is not a member profile that passes its check"}, \
        TURN_REFUSED if second.switched_on(profile, instance.root) or is_front(profile, instance.root) else False


def make_pre_gateway_dispatch(instance: Instance):
    """An ``async def`` callback: Hermes awaits it on the gateway's loop (``ainvoke_hook``) without a time limit,
    and its decision (:func:`dispatch_decision`, which reads files) runs in a worker thread. The member-profile check runs
    in its own process and is waited for on the loop, not in a thread: however many messages wait for a slow one, the loop,
    its threads and every other platform of the gateway go on meanwhile. The short reply is scheduled
    on the loop. Any failure drops the message."""
    async def on_pre_gateway_dispatch(event: Any = None, gateway: Any = None, **_: Any) -> Optional[dict]:
        homes.note(gateway)
        try:
            source = getattr(event, "source", None)
            if source is None or getattr(event, "internal", False):
                return None
            platform = getattr(getattr(source, "platform", None), "value", getattr(source, "platform", None))
            if str(platform or "").strip().lower() != "discord":
                return None
            since, landed = checker.now(), None
            while True:
                decided = await asyncio.to_thread(dispatch_decision, instance, event, source, since, landed)
                if not isinstance(decided, checker.Flight):
                    break
                await asyncio.shield(asyncio.wrap_future(decided.future))
                landed = decided
            result, reply = decided
            if reply:
                _decline(gateway, event, source, *([reply] if isinstance(reply, str) else []))
            elif result is not None and result["action"] == "rewrite" and not await relay.ready(
                    await asyncio.to_thread(second.behind, source.profile, instance.root), instance.root):
                _decline(gateway, event, source, TURN_REFUSED)
                return {"action": "skip", "reason": "ctx_discord_policy: the second Hermes for this message cannot be reached"}
            return result
        except Exception:
            logger.exception("ctx_discord_policy: pre_gateway_dispatch failed; the message is dropped")
            return {"action": "skip", "reason": "ctx_discord_policy: the policy check failed"}

    return on_pre_gateway_dispatch


def runs_as_member(instance: Instance, turn: Any) -> bool:
    """Whether a turn is a member's to the hooks, and its answer goes through the filter: every turn of a member profile.
    Where the policy cannot be read, so that nobody can say which profile is one, every turn but an operator's, which then
    gets no tool at all: a turn Hermes let run past the time limit of ``pre_llm_call`` has no other check."""
    return _as_a_members(instance, turn, instance.is_member_profile())


def _as_a_members(instance: Instance, turn: Any, member: Optional[bool]) -> bool:
    """:func:`runs_as_member` with the answer of ``is_member_profile`` at hand: asking again reads the policy again, and
    writes its failure into the log a second time."""
    return not (turn.actor_id and _is_operator(instance.root, turn.actor_id)) if member is None else member


def make_pre_llm_call(instance: Instance):
    def on_pre_llm_call(*, platform: str = "", user_message: Any = None, turn_id: str = "", **_: Any) -> Optional[dict]:
        turn = identity.current(platform)
        if elsewhere(instance, turn):
            logger.warning("ctx_discord_policy: a turn that belongs into the second Hermes began in profile %r and was ended",
                           instance.profile)
            return {"action": "block", "message": TURN_REFUSED}
        if not turn.is_discord:
            return None
        member = runs_as_member(instance, turn)
        if member and turn.actor_id and not _is_operator(instance.root, turn.actor_id):
            _CHECKED.note("turn", turn_id, False)
            refused = member_turn_refusal(instance, user_message, guild_id=turn.guild_id or None)
            if refused is None:
                _CHECKED.note("turn", turn_id, True)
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
    def on_pre_tool_call(*, tool_name: str = "", args: Any = None, turn_id: str = "", **_: Any) -> Optional[dict]:
        try:
            turn = identity.current()
            if elsewhere(instance, turn):
                return {"action": "block", "message": BLOCK_ELSEWHERE}
            if not turn.is_discord:
                return None
            member = instance.is_member_profile()
            if member is None and _as_a_members(instance, turn, member):
                return {"action": "block", "message": BLOCK_NOT_OPERATOR}       # nobody can say whether it is one
            if member:
                from .. import tools

                if unchecked(instance, turn, turn_id):
                    return {"action": "block", "message": BLOCK_UNCHECKED}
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
    def on_transform_llm_output(*, response_text: str = "", platform: str = "", turn_id: str = "",
                                **_: Any) -> Optional[str]:
        try:
            turn = identity.current(platform)
            if response_text != TURN_REFUSED and elsewhere(instance, turn):
                return TURN_REFUSED
            if not turn.is_discord or not runs_as_member(instance, turn):
                return None
            if response_text in (TURN_REFUSED, HOST_CONTENT_REFUSED):
                return None                          # the end of a turn pre_llm_call blocked
            if unchecked(instance, turn, turn_id):
                logger.warning("ctx_discord_policy: the answer of a turn in member profile %r that was not checked is "
                               "withheld", instance.profile)
                return TURN_REFUSED
            if INTERRUPTED.fullmatch(str(response_text or "")):
                return INTERRUPTED_TURN
            text = told(instance, turn_id, str(response_text or ""))
            if text is None:
                logger.warning("ctx_discord_policy: the answer of a turn in member profile %r is withheld: a machine is opened to "
                               "the agent, the gateway has a home channel or a platform beside Discord, and this is not what the "
                               "model answered to a request the plugin saw (a summary at the end of the turn's rounds, an answer "
                               "cut off, a message of Hermes' own, or a Hermes that no longer shows plugins its requests)",
                               instance.profile)
                return ANSWER_WITHHELD
            clean = answer.member_answer(text, turn.actor_id)
            return clean if clean and clean != response_text else None
        except Exception:
            logger.exception("ctx_discord_policy: transform_llm_output failed; the answer is replaced")
            return "(The answer could not be checked and was withheld.)"

    return on_transform_llm_output


def make_llm_request(instance: Instance):
    def on_llm_request(*, request: Any = None, turn_id: str = "", platform: str = "", provider: str = "",
                       **_: Any) -> Optional[dict]:
        """The request without what a member is not told; given back also where that changed nothing, so that Hermes names the
        plugin for it (:func:`make_pre_api_request`). Where this raises, Hermes sends the request as it was."""
        try:
            turn = identity.current(platform)
            if not turn.is_discord or not runs_as_member(instance, turn):
                return None
            changed = machines.without(request, machines.opened(instance.root))
            changed.update(homes.without({**request, **changed}, frozenset({turn.chat_id, turn.thread_id, turn.parent_chat_id})))
            if changed:
                _CHECKED.note("named", turn_id, True)
            elif not _keeps_back(instance, turn_id):
                return None
            _REQUESTS.came_back(turn_id, machines.piece(request))
            if str(provider or "").strip().lower() == notes.MIXTURE:      # Hermes sends a prompt it prepared before this ran
                _REQUESTS.lose(turn_id)
            return {"request": {**request, **changed}, "source": SOURCE, "reason": "what a member's turn is not told"}
        except Exception:
            logger.exception("ctx_discord_policy: a request of a member's turn could not be looked at; its answer is withheld")
            _CHECKED.note("named", turn_id, True)
            _REQUESTS.lose(turn_id)
            return None

    return on_llm_request


def make_pre_api_request(instance: Instance):
    def on_pre_api_request(*, turn_id: str = "", api_request_id: str = "", middleware_trace: Any = None, api_call_count: Any = None,
                           request_messages: Any = None, **_: Any) -> None:
        """Hermes sends a request, and says who changed it: without the plugin among them it goes out as Hermes built it (the
        middleware was not called, or Hermes gave up on it)."""
        if _keeps_back(instance, turn_id):
            _REQUESTS.went_out(turn_id, api_request_id, any(isinstance(entry, dict) and entry.get("source") == SOURCE
                                                            for entry in middleware_trace or ()),
                               api_call_count, machines.piece({"messages": request_messages}))

    return on_pre_api_request


def on_stream_end(*, turn_id: str = "", iteration: Any = None, final_text: Any = None, **_: Any) -> None:
    """The model's text for a request, white space at the ends included ("" for a request that failed). Hermes tells it on a thread
    of its own; ``iteration`` is the call of the turn, the ``api_call_count`` of ``pre_api_request``. A provider that does not
    stream tells nothing here: then a piece counts as the next request shows it."""
    _REQUESTS.wrote(turn_id, iteration, machines.written(final_text))


def make_post_api_request(instance: Instance):
    def on_post_api_request(*, turn_id: str = "", api_request_id: str = "", assistant_message: Any = None, **_: Any) -> None:
        """Each text can be the turn's answer, and after each Hermes may ask on, by this way or past the middleware: so the
        answer is compared with them (:func:`told`)."""
        if _keeps_back(instance, turn_id):
            texts = (machines.written(getattr(assistant_message, name, None)) for name in ("content", "reasoning",
                                                                                           "reasoning_content"))
            _REQUESTS.came_back(turn_id, next((text for text in texts if text.strip()), ""), str(api_request_id or ""))
            #                             (some servers file a whole answer as reasoning)

    return on_post_api_request


def hook_names(instance: Instance) -> list[str]:
    """The hooks a profile's copy registers (:func:`register`)."""
    return ["pre_llm_call", "pre_tool_call", "transform_llm_output", "pre_gateway_dispatch",
            *([] if instance.is_bot_profile else ["pre_api_request", "post_api_request"]),
            *(["on_stream_end"] if holds_stream(instance) else [])]


def holds_stream(instance: Instance) -> bool:
    """Whether a member's answer must not stream: a profile the policy names for members, or one the plugin
    prepared for them (its Discord toolsets are the plugin's). Hermes then sends the answer once, after the
    filter (``hold_stream``), and a fixed notice where the filter fails or takes longer than Hermes waits for a hook; without
    the hold it sends the answer as the model wrote it then. An operators' profile keeps its streaming, but where the policy
    or the profile's ``config.yaml`` cannot be read: Hermes asks once, when the profile's plugins load, so "nobody can say"
    counts as a yes until they load again."""
    if instance.is_bot_profile:
        return False
    if instance.is_member_profile() is not False:
        return True
    from .. import hermes_api
    from ..managed.desired import MEMBER_TOOLSETS

    config = hermes_api.read_yaml_cached(hermes_api.config_path(instance.home), distinct=False)
    if config is None:
        return not hermes_api.config_is_empty(instance.home)            # there, and nobody can read it
    toolsets = config.get("platform_toolsets") if isinstance(config.get("platform_toolsets"), dict) else {}
    return list(toolsets.get("discord") or ()) == list(MEMBER_TOOLSETS)


def register(ctx: Any, instance: Instance) -> None:
    """The first four hooks in every profile. ``pre_gateway_dispatch`` too: Hermes asks the plugins of the profile a message
    is routed to (the gateway runs it in that profile's runtime scope, ``get_plugin_manager`` answers for the
    scope's home), so a member's message routed to a member profile reaches only that profile's copy. Hermes asks
    one profile's plugins once per message, so the hook acts once."""
    held = holds_stream(instance)
    ctx.register_hook("pre_llm_call", make_pre_llm_call(instance))
    ctx.register_hook("pre_tool_call", make_pre_tool_call(instance))
    ctx.register_hook("transform_llm_output", make_transform_llm_output(instance), hold_stream=held)
    ctx.register_hook("pre_gateway_dispatch", make_pre_gateway_dispatch(instance))
    if not instance.is_bot_profile:                      # never a member profile: the requests of its turns are not copied
        ctx.register_hook("pre_api_request", make_pre_api_request(instance))
        ctx.register_hook("post_api_request", make_post_api_request(instance))
        ctx.register_middleware("llm_request", make_llm_request(instance))
    if held:                                             # in an operators' profile nothing listens to its turns
        ctx.register_hook("on_stream_end", on_stream_end)
    if not instance.is_bot_profile and instance.profile.endswith(second.SUFFIX) and callable(getattr(ctx, "on_unload", None)):
        ctx.on_unload(lambda: front.last_look(instance.profile, instance.root))
