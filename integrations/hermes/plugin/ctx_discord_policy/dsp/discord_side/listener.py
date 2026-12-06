"""The bot's message listener (default profile): the facts of each message in a configured server.

Hermes hands the default profile's Discord client (a discord.py ``commands.Bot``) to the platform-handler
factory (``dsp.register.platform_handler``); :func:`install` adds one ``on_message`` listener to it with
discord.py's own ``add_listener``. discord.py runs it next to Hermes' handler for every message. For a message
in a server whose policy state is pending, active or paused it works out the facts of ``dsp.turn.facts`` —
whether the author is an operator, whether the bot is addressed, whether the channel is a conversation channel,
the hydration for a member's and (opted in) for an operator's turn, and the snapshot of the channel's recent
messages for the members' history tool — and writes them under the default home, where the turn of any
profile reads them.

Work that costs Discord requests (hydration, the history snapshot) is done only for a message that can become
a turn: the bot is addressed, the channel is a conversation channel, or the message is in a thread (Hermes
answers in its own threads without a mention). Everything else gets the cheap facts only, so ordinary chatter
does not spend the channel's request budget that Hermes' own reads share. The slow parts together get
:data:`BUDGET_SECONDS` (the turn waits about two seconds for the file); what is not done by then is left out.
The listener never raises: a failure is logged and the turn runs without the facts.
"""

from __future__ import annotations

import asyncio
import logging
import re
import time
from pathlib import Path
from typing import Any, Mapping, Optional

from .. import config, manage
from ..managed import withdraw
from ..store.schema import snowflake
from ..turn import facts as facts_mod
from . import hydrate as hyd

logger = logging.getLogger("ctx_discord_policy")

EVENT = "on_message"
MARKER = "_ctx_discord_policy_facts_listener"      # attribute of our listener function: (bot id, root)
BUDGET_SECONDS = 1.5
SNAPSHOT_TEXT_CHARS = 500
_RAW_USER_MENTION = re.compile(r"<@!?(\d{1,20})>")


# ── installing ───────────────────────────────────────────────────────────────────────────────────


def _ours(listener: Any) -> Optional[tuple[str, str]]:
    key = getattr(listener, MARKER, None)
    return key if isinstance(key, tuple) and len(key) == 2 else None


def install(native: Any, bot_id: str, root: Path) -> None:
    """Add the facts listener to the discord.py client ``native`` (once per client). A listener this copy of
    the plugin already added for the same bot and home stays; one from another copy of the plugin (a reload)
    or for another bot or home is replaced. Never raises."""
    try:
        add = getattr(native, "add_listener", None)
        if not callable(add):
            logger.warning("ctx_discord_policy: the Discord client (%s) has no add_listener; messages get no facts",
                           type(native).__name__)
            return
        key = (str(bot_id), str(root))
        events = getattr(native, "extra_events", None)
        present = list((events or {}).get(EVENT, ())) if isinstance(events, Mapping) else []
        for listener in present:
            if _ours(listener) == key and getattr(listener, "__globals__", None) is globals():
                return
        remove = getattr(native, "remove_listener", None)
        for listener in present:
            if _ours(listener) is not None and callable(remove):
                remove(listener, EVENT)
        add(_listener(native, str(bot_id), Path(root)), EVENT)
        ok, reason = hyd.probe(native)
        logger.info("ctx_discord_policy: message facts listener installed for bot %s (%s)", bot_id,
                    "hydration available" if ok else reason)
    except Exception:
        logger.exception("ctx_discord_policy: installing the message facts listener failed")


def _listener(native: Any, bot_id: str, root: Path) -> Any:
    store = manage.store(root)          # one store object: its snapshot cache follows the file

    async def on_message(message: Any) -> None:
        try:
            await handle(native, bot_id, root, message, store=store)
        except Exception:
            logger.exception("ctx_discord_policy: preparing the facts of a message failed")

    setattr(on_message, MARKER, (bot_id, str(root)))
    return on_message


# ── one message ──────────────────────────────────────────────────────────────────────────────────


def _self_ids(native: Any, bot_id: str) -> set[str]:
    ids = {snowflake(bot_id), snowflake(getattr(getattr(native, "user", None), "id", None)),
           snowflake(getattr(native, "application_id", None))}
    return {i for i in ids if i}


def guild_settings(store: Any, bot_id: str, guild_id: str) -> Optional[dict[str, Any]]:
    """The settings of ``guild_id`` when it is configured (pending, active or paused): this bot's entry first,
    else any bot's (as ``manage.configured_guilds``); None otherwise (also while the store is corrupt)."""
    snapshot = store.read()
    bots = snapshot.data.get("bots") or {}
    own = ((bots.get(str(bot_id)) or {}).get("guilds") or {}).get(guild_id)
    if isinstance(own, dict) and own.get("state") in manage.CONFIGURED:
        return own
    for bot in bots.values():
        guild = (bot.get("guilds") or {}).get(guild_id)
        if isinstance(guild, dict) and guild.get("state") in manage.CONFIGURED:
            return guild
    return None


def addressed(native: Any, bot_id: str, message: Any) -> bool:
    """The bot is mentioned (``message.mentions`` or a raw ``<@id>`` in the text, as Hermes reads it) or the
    message replies to one of the bot's messages (a resolved or cached reference; no request)."""
    ids = _self_ids(native, bot_id)
    if not ids:
        return False
    for user in getattr(message, "mentions", None) or ():
        if snowflake(getattr(user, "id", None)) in ids:
            return True
    if ids & set(_RAW_USER_MENTION.findall(str(getattr(message, "content", "") or ""))):
        return True
    reference = getattr(message, "reference", None)
    if reference is not None:
        for attr in ("resolved", "cached_message"):
            try:
                target = getattr(reference, attr, None)
            except Exception:
                target = None
            author = getattr(target, "author", None)
            if author is not None and snowflake(getattr(author, "id", None)) in ids:
                return True
    return False


def _section(cfg: Mapping[str, Any], key: str) -> Mapping[str, Any]:
    value = cfg.get(key)
    return value if isinstance(value, Mapping) else {}


def _ids(raw: Any) -> set[str]:
    if not isinstance(raw, (list, tuple)):
        return set()
    return {s for s in (snowflake(v) for v in raw) if s}


def history_settings(cfg: Mapping[str, Any]) -> tuple[bool, int]:
    """``(enabled, max_limit)`` of the members' history lane (``lanes.channel_history``)."""
    history = _section(_section(cfg, "lanes"), "channel_history")
    raw = history.get("max_limit", 100)
    max_limit = raw if isinstance(raw, int) and not isinstance(raw, bool) else 100
    return history.get("enabled", True) is True, max(1, min(max_limit, 100))


def _history(available: bool, reason: str, max_limit: int, messages: Optional[list] = None, *,
             denied: bool = False) -> dict[str, Any]:
    return {"available": available, "denied": denied, "reason": reason, "max_limit": max_limit,
            "messages": list(messages or ())}


async def _snapshot(native: Any, message: Any, turn: hyd.Turn, cfg: Mapping[str, Any],
                    max_limit: int) -> dict[str, Any]:
    ok, reason = hyd.history_access(native, message, turn, cfg)
    if not ok:
        return _history(False, reason, max_limit, denied=True)
    items = await hyd.read_history(getattr(message, "channel", None), limit=max_limit, before=message)
    if items is None:
        return _history(False, "the channel's history could not be read", max_limit)
    return _history(True, "", max_limit, [hyd.history_record(item, SNAPSHOT_TEXT_CHARS) for item in items[:max_limit]])


async def _bounded(jobs: dict[str, Any]) -> tuple[dict[str, Any], set[str]]:
    """Run ``jobs`` together for at most :data:`BUDGET_SECONDS`: ``(results, late)``. A job that failed is
    missing from the results; one that was not done in time is cancelled, missing and named in ``late``."""
    if not jobs:
        return {}, set()
    tasks = {name: asyncio.ensure_future(job) for name, job in jobs.items()}
    done, pending = await asyncio.wait(tasks.values(), timeout=BUDGET_SECONDS)
    for task in pending:
        task.cancel()
        task.add_done_callback(lambda t: t.cancelled() or t.exception())
    out: dict[str, Any] = {}
    for name, task in tasks.items():
        if task in done and not task.cancelled() and task.exception() is None:
            out[name] = task.result()
        elif task in done and not task.cancelled():
            logger.warning("ctx_discord_policy: %s of a message failed", name, exc_info=task.exception())
    late = {name for name, task in tasks.items() if task in pending}
    if late:
        logger.info("ctx_discord_policy: %s of a message took longer than %.1f s; left out",
                    ", ".join(sorted(late)), BUDGET_SECONDS)
    return out, late


async def compute(native: Any, bot_id: str, root: Path, message: Any, cfg: Mapping[str, Any]) -> dict[str, Any]:
    """The facts of one message of a configured server (see ``dsp.turn.facts``)."""
    channel = getattr(message, "channel", None)
    guild_id = snowflake(getattr(getattr(message, "guild", None), "id", None)) or ""
    channel_id = snowflake(getattr(channel, "id", None)) or ""
    parent = hyd.parent_id(channel)
    author_id = snowflake(getattr(getattr(message, "author", None), "id", None)) or ""
    is_operator = bool(author_id) and author_id in config.operators(root)
    is_addressed = addressed(native, bot_id, message)
    conversation = _section(cfg, "conversation")
    scope = {i for i in (channel_id, parent) if i}
    excluded = bool(scope & _ids(conversation.get("excluded_channels")))
    conversation_channel = bool(scope & _ids(conversation.get("ambient_channels")))
    ambient = conversation_channel and not is_addressed and not excluded
    turn_like = not excluded and (is_addressed or conversation_channel or parent is not None)
    mode = hyd.AMBIENT if ambient else hyd.DIRECT
    member_turn = hyd.Turn(lane=hyd.MEMBER_LANE, guild_id=guild_id, channel_id=channel_id, author_id=author_id,
                           mode=mode, bot_id=bot_id)
    operator_turn = hyd.Turn(lane=hyd.OPERATOR_LANE, guild_id=guild_id, channel_id=channel_id,
                             author_id=author_id, mode=mode, bot_id=bot_id)
    history_on, max_limit = history_settings(cfg)

    jobs: dict[str, Any] = {}
    content = getattr(message, "content", "")
    if turn_like and hyd.wants_hydration(content):
        if hyd.enabled(member_turn, cfg):
            jobs["member hydration"] = hyd.hydrate(native, message, member_turn, cfg)
        if is_operator and hyd.enabled(operator_turn, cfg):
            jobs["operator hydration"] = hyd.hydrate(native, message, operator_turn, cfg)
    if is_operator:
        history = _history(False, "an operator's message: operators read the channel with their own tools",
                           max_limit, denied=True)
    elif not history_on:
        history = _history(False, "the members' channel history is switched off in this server", max_limit,
                           denied=True)
    elif excluded:
        history = _history(False, "an excluded channel", max_limit, denied=True)
    elif not turn_like:
        history = _history(False, "the message is not addressed to the bot", max_limit)
    else:
        history = _history(False, "the channel's history could not be read", max_limit)
        jobs["history snapshot"] = _snapshot(native, message, member_turn, cfg, max_limit)

    results, late = await _bounded(jobs)
    if "history snapshot" in late:
        history = _history(False, "reading the channel's history took too long", max_limit)
    member = results.get("member hydration")
    operator = results.get("operator hydration")
    return {
        "version": facts_mod.VERSION,
        "message_id": snowflake(getattr(message, "id", None)) or "",
        "guild_id": guild_id,
        "channel_id": channel_id,
        "parent_channel_id": parent,
        "author_id": author_id,
        "author_is_operator": is_operator,
        "addressed": is_addressed,
        "ambient": ambient,
        "written_at": time.time(),
        "quotes_member": member.text if isinstance(member, hyd.HydrationResult) else "",
        "quotes_operator": operator.text if isinstance(operator, hyd.HydrationResult) else "",
        "history": results.get("history snapshot", history),
    }


async def handle(native: Any, bot_id: str, root: Path, message: Any, *, store: Any = None) -> Optional[dict]:
    """Work out and write the facts of ``message``; returns them, or None when the message is not one the
    policy looks at (no server, a server that is not configured, the bot's own message)."""
    guild_id = snowflake(getattr(getattr(message, "guild", None), "id", None))
    author_id = snowflake(getattr(getattr(message, "author", None), "id", None))
    message_id = snowflake(getattr(message, "id", None))
    if not guild_id or not author_id or not message_id:
        return None
    if author_id in _self_ids(native, bot_id):
        return None
    cfg = guild_settings(store if store is not None else manage.store(root), bot_id, guild_id)
    if cfg is None:
        return None
    if author_id not in config.operators(root):
        # A non-operator's message in a configured server: the bot profile checks soon whether a member profile
        # lost the plugin's second line (dsp.managed.withdraw; wakes its timer at most once per interval).
        withdraw.nudge(Path(root), guild_id)
    facts = await compute(native, str(bot_id), Path(root), message, cfg)
    await asyncio.to_thread(facts_mod.write, Path(root), message_id, facts)
    return facts


__all__ = ["BUDGET_SECONDS", "EVENT", "addressed", "compute", "guild_settings", "handle", "history_settings",
           "install"]
