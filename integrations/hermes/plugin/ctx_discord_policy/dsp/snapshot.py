"""Server directory of the default profile's bot: kept by the bot side, read by the settings page anywhere.

The settings page backend runs in whatever process mounts Hermes' dashboard, with its own copy of the
plugin; the Discord client runs in the gateway, in the default profile's copy. So the bot side keeps a
directory of its servers — names of servers, channels, roles and emojis, never members — in
``<default home>/plugin-data/ctx_discord_policy/directory/`` (format: ``dsp.web.directory``), written when the
bot is ready, on server join/leave and channel/role/emoji/server changes (debounced), and every
:data:`HEARTBEAT` seconds. The read-only RPC methods (``dsp.rpc``) answer from the live client of this copy.

Entry point for the platform handler factory (``dsp.register``)::

    snapshot.install(native, bot_id, root)

``install`` never raises, is idempotent per client (a second call for the same client changes nothing, a new
client of the same bot replaces the old one), and registers its listeners with ``native.add_listener``
(discord.py, not Hermes). Every read of the client cache and every Discord request runs on the client's own
event loop.
"""

from __future__ import annotations

import asyncio
import collections
import logging
import threading
import time
import weakref
from dataclasses import dataclass, field
from pathlib import Path
from typing import Any, Iterable, Optional

from .store.file import _write_atomic
from .store.schema import is_snowflake

logger = logging.getLogger("ctx_discord_policy")

DIRECTORY_SCHEMA = 1           # dsp.web.directory.SCHEMA
HEARTBEAT = 600.0              # seconds between full rewrites
DEBOUNCE = 5.0                 # seconds a change waits for more changes of the same server
DETAIL_EXTRA = 200             # detail files for configured servers plus this many others
MAX_CHANNELS = 1000
CALL_TIMEOUT = 3.0             # seconds for a cache read on the client loop
SEARCH_TIMEOUT = 6.0           # seconds for a member search on the client loop
USERS_TIMEOUT = 6.0            # seconds for one name lookup request (all ids together)
FETCH_LIMIT = 10               # users fetched from Discord per lookup; the rest only from the cache
FETCH_TIMEOUT = 2.0
LIMIT = 25
EVENTS = ("on_ready", "on_guild_join", "on_guild_remove", "on_guild_update", "on_guild_channel_create",
          "on_guild_channel_delete", "on_guild_channel_update", "on_guild_role_create", "on_guild_role_delete",
          "on_guild_role_update", "on_guild_emojis_update")


# ── reading discord.py objects (also used by the RPC handlers) ─────────────────────────────────────


def _kind(channel: Any) -> str:
    kind = getattr(channel, "type", None)
    return str(getattr(kind, "name", kind) or "")


def _icon(guild: Any) -> Optional[str]:
    icon = getattr(guild, "icon", None)
    key = getattr(icon, "key", None)
    return str(key) if key else None


def channel_rows(guild: Any) -> list[dict[str, Any]]:
    me = getattr(guild, "me", None)
    rows: list[dict[str, Any]] = []
    sources = [(c, False) for c in list(getattr(guild, "channels", None) or [])]
    sources += [(t, True) for t in list(getattr(guild, "threads", None) or [])]
    for channel, is_thread in sources[:MAX_CHANNELS]:
        ident = getattr(channel, "id", None)
        if ident is None:
            continue
        perms = None
        check = getattr(channel, "permissions_for", None)
        if me is not None and callable(check):
            try:
                perms = check(me)
            except Exception:
                perms = None
        parent = getattr(channel, "parent_id", None) if is_thread else getattr(channel, "category_id", None)
        rows.append({"id": str(ident), "name": str(getattr(channel, "name", "") or ""), "kind": _kind(channel),
                     "parent_id": str(parent) if parent else None,
                     "position": int(getattr(channel, "position", 0) or 0),
                     "can_view": bool(getattr(perms, "view_channel", False)) if perms is not None else None,
                     "can_send": bool(getattr(perms, "send_messages", False)) if perms is not None else None})
    return rows


def role_rows(guild: Any) -> list[dict[str, Any]]:
    rows = []
    for role in list(getattr(guild, "roles", None) or []):
        default = getattr(role, "is_default", None)
        if callable(default) and default():
            continue   # @everyone: the server's own id stands for it
        color = getattr(role, "color", None)
        rows.append({"id": str(role.id), "name": str(getattr(role, "name", "") or ""),
                     "color": int(getattr(color, "value", 0) or 0), "position": int(getattr(role, "position", 0) or 0),
                     "managed": bool(getattr(role, "managed", False))})
    rows.sort(key=lambda r: -r["position"])
    return rows


def emoji_rows(guild: Any) -> list[dict[str, Any]]:
    return [{"id": str(e.id), "name": str(getattr(e, "name", "") or ""), "animated": bool(getattr(e, "animated", False)),
             "available": bool(getattr(e, "available", True))} for e in list(getattr(guild, "emojis", None) or [])]


def guild_payload(guild: Any, now: Optional[float] = None) -> dict[str, Any]:
    return {"schema": DIRECTORY_SCHEMA, "guild": str(guild.id), "name": str(getattr(guild, "name", "") or ""),
            "icon": _icon(guild), "written_at": time.time() if now is None else now,
            "channels": channel_rows(guild), "roles": role_rows(guild), "emojis": emoji_rows(guild)}


def index_payload(client: Any, bot_id: str, reason: str, now: Optional[float] = None) -> dict[str, Any]:
    user = getattr(client, "user", None)
    return {"schema": DIRECTORY_SCHEMA, "bot": bot_id,
            "bot_name": str(getattr(user, "display_name", None) or getattr(user, "name", "") or "") or None,
            "written_at": time.time() if now is None else now, "reason": reason,
            "guilds": [{"id": str(g.id), "name": str(getattr(g, "name", "") or ""), "icon": _icon(g)}
                       for g in list(getattr(client, "guilds", None) or [])]}


# ── the live bot of this copy ─────────────────────────────────────────────────────────────────────


@dataclass
class LiveBot:
    bot_id: str
    root: Path
    client_ref: Any
    pending: dict = field(default_factory=dict)          # guild id (or "") -> TimerHandle
    heartbeat: Any = None
    listeners: dict = field(default_factory=dict)        # event -> coroutine function registered on the client
    listeners_ok: bool = True

    @property
    def client(self) -> Any:
        return self.client_ref()


class Throttle:
    """At most one Discord member search per second per server and 20 per minute per bot (Discord announces a
    rate limit for these requests)."""

    def __init__(self, per_guild: float = 1.0, per_bot_minute: int = 20) -> None:
        self._lock = threading.Lock()
        self._guild: dict[tuple, float] = {}
        self._bot: dict[str, collections.deque] = {}
        self.per_guild, self.per_bot_minute = per_guild, per_bot_minute

    def allow(self, bot: str, guild: str, now: Optional[float] = None) -> bool:
        now = time.monotonic() if now is None else now
        with self._lock:
            if now - self._guild.get((bot, guild), -1e9) < self.per_guild:
                return False
            window = self._bot.setdefault(bot, collections.deque())
            while window and now - window[0] > 60.0:
                window.popleft()
            if len(window) >= self.per_bot_minute:
                return False
            self._guild[(bot, guild)] = now
            window.append(now)
            return True


LIVE: dict[str, LiveBot] = {}
_LIVE_LOCK = threading.Lock()
THROTTLE = Throttle()


class BusyError(RuntimeError):
    """A Discord request refused by our own throttle."""


def _same_root(a: Any, b: Any) -> bool:
    try:
        return Path(a).resolve() == Path(b).resolve()
    except OSError:
        return str(a) == str(b)


def live_bot(root: Any, bot_id: str) -> Optional[LiveBot]:
    with _LIVE_LOCK:
        entry = LIVE.get(str(bot_id))
    if entry is None or entry.client is None or not _same_root(entry.root, root) or _closed(entry.client):
        return None
    return entry


def _loop_of(client: Any) -> Any:
    try:
        loop = getattr(client, "loop", None)
    except Exception:
        return None
    return loop if isinstance(loop, asyncio.AbstractEventLoop) and loop.is_running() else None


def _on_loop(client: Any, make: Any, timeout: float) -> Any:
    """Run ``make()`` (a coroutine factory) on the client's loop and wait for it, from any thread."""
    loop = _loop_of(client)
    if loop is None:
        raise RuntimeError("the bot's event loop is not running")
    try:
        running = asyncio.get_running_loop()
    except RuntimeError:
        running = None
    if running is loop:
        raise RuntimeError("called on the bot's own event loop; use the async variant")
    future = asyncio.run_coroutine_threadsafe(make(), loop)
    try:
        return future.result(timeout)
    except BaseException:
        future.cancel()            # a late answer is not wanted: stop the work on the bot's loop as well
        raise


def _ready(client: Any) -> bool:
    check = getattr(client, "is_ready", None)
    try:
        return bool(check()) if callable(check) else True
    except Exception:
        return False


def _closed(client: Any) -> bool:
    """discord.py keeps its cache after ``close()``; a closed client's view of its servers is not current."""
    check = getattr(client, "is_closed", None)
    try:
        return bool(check()) if callable(check) else False
    except Exception:
        return True


def live_guild(root: Any, bot_id: str, guild_id: str) -> Optional[dict]:
    entry = live_bot(root, bot_id)
    if entry is None or not _ready(entry.client):
        return None
    client = entry.client

    async def read() -> Optional[dict]:
        guild = client.get_guild(int(guild_id))
        return guild_payload(guild) if guild is not None else None

    return _on_loop(client, read, CALL_TIMEOUT)


def live_index(root: Any, bot_id: str) -> Optional[dict]:
    entry = live_bot(root, bot_id)
    if entry is None or not _ready(entry.client):
        return None
    client = entry.client

    async def read() -> dict:
        return index_payload(client, entry.bot_id, "live")

    return _on_loop(client, read, CALL_TIMEOUT)


def _member_row(member: Any) -> dict[str, Any]:
    avatar = getattr(getattr(member, "display_avatar", None), "url", None)
    return {"id": str(member.id), "name": str(getattr(member, "name", "") or ""),
            "display_name": str(getattr(member, "display_name", "") or getattr(member, "name", "") or ""),
            "avatar": str(avatar) if avatar else None}


def live_members(root: Any, bot_id: str, guild_id: str, query: str) -> Optional[list]:
    """Prefix search for members (gateway request-guild-members with a query: no Members intent needed for a
    prefix; at most :data:`LIMIT`). ``None`` when this copy does not run the bot."""
    entry = live_bot(root, bot_id)
    if entry is None or not _ready(entry.client):
        return None
    client = entry.client
    if not THROTTLE.allow(str(bot_id), str(guild_id)):
        raise BusyError("member search is rate limited; try again in a moment")

    async def search() -> list:
        guild = client.get_guild(int(guild_id))
        if guild is None:
            return []
        members = await guild.query_members(query=query, limit=LIMIT, cache=False)
        return [_member_row(m) for m in members]

    return _on_loop(client, search, SEARCH_TIMEOUT)


def live_users(root: Any, bot_id: str, ids: Iterable[str]) -> Optional[dict]:
    entry = live_bot(root, bot_id)
    if entry is None or not _ready(entry.client):
        return None
    client = entry.client
    wanted = [str(i) for i in ids if is_snowflake(str(i))][:LIMIT]

    async def resolve() -> dict:
        out = {}
        fetched = 0
        for ident in wanted:
            user = client.get_user(int(ident))
            if user is None and fetched < FETCH_LIMIT:
                fetched += 1
                try:
                    user = await asyncio.wait_for(client.fetch_user(int(ident)), FETCH_TIMEOUT)
                except Exception:
                    user = None
            if user is not None:
                out[str(ident)] = {"name": str(getattr(user, "name", "") or ""),
                                   "display_name": str(getattr(user, "display_name", "") or "")}
        return out

    return _on_loop(client, resolve, USERS_TIMEOUT)


# ── writing the directory files ────────────────────────────────────────────────────────────────────


def directory_dir(root: Path, bot_id: str) -> Path:
    from .hermes_api import plugin_data_dir

    return plugin_data_dir(root) / "directory" / str(bot_id)


def _configured(root: Path, bot_id: str) -> set:
    try:
        from . import manage

        return set(((manage.store(root).read().data.get("bots") or {}).get(bot_id) or {}).get("guilds", {}))
    except Exception:
        return set()


def write_files(folder: Path, index: dict, details: list, *, keep: Iterable[str]) -> None:
    """Write ``index.json`` and the detail files; remove detail files of servers no longer kept."""
    folder.mkdir(parents=True, exist_ok=True)
    for payload in details:
        _write_atomic(folder / f"{payload['guild']}.json", payload)
    _write_atomic(folder / "index.json", index)
    keep = set(keep)
    try:
        for path in folder.iterdir():
            if path.suffix == ".json" and path.stem != "index" and path.stem not in keep:
                path.unlink(missing_ok=True)
    except OSError:
        logger.debug("ctx_discord_policy: directory cleanup failed", exc_info=True)


async def refresh(entry: LiveBot, reason: str, guild_id: Optional[str] = None) -> None:
    """Rewrite the index and the detail files (one server when ``guild_id`` is given). Runs on the client loop;
    the file writes go to a worker thread."""
    client = entry.client
    if client is None or _closed(client) or not _ready(client):
        return          # disconnected: the files keep their age, so the page shows the bot as offline
    folder = directory_dir(entry.root, entry.bot_id)
    now = time.time()
    index = index_payload(client, entry.bot_id, reason, now)
    guilds = list(getattr(client, "guilds", None) or [])
    configured = await asyncio.get_running_loop().run_in_executor(None, _configured, entry.root, entry.bot_id)
    keep = [str(g.id) for g in guilds if str(g.id) in configured]
    keep += [str(g.id) for g in guilds if str(g.id) not in configured][:DETAIL_EXTRA]
    chosen = [g for g in guilds if str(g.id) in keep and (guild_id is None or str(g.id) == str(guild_id))]
    details = [guild_payload(g, now) for g in chosen]
    await asyncio.get_running_loop().run_in_executor(None, lambda: write_files(folder, index, details, keep=keep))


def _schedule(entry: LiveBot, reason: str, guild_id: Optional[str] = None) -> None:
    loop = _loop_of(entry.client)
    if loop is None:
        return
    key = str(guild_id or "")
    previous = entry.pending.pop(key, None)
    if previous is not None:
        previous.cancel()

    def fire() -> None:
        entry.pending.pop(key, None)
        task = loop.create_task(refresh(entry, reason, guild_id))
        task.add_done_callback(_log_failure)

    entry.pending[key] = loop.call_later(DEBOUNCE, fire)


def _log_failure(task: Any) -> None:
    if not task.cancelled() and task.exception() is not None:
        logger.warning("ctx_discord_policy: writing the server directory failed: %s", task.exception())


def _start_heartbeat(entry: LiveBot) -> None:
    """On the client loop: start the heartbeat once (install may run before the loop does)."""
    if entry.heartbeat is None:
        entry.heartbeat = asyncio.get_running_loop().create_task(_heartbeat(entry))


def _listener(entry: LiveBot, event: str) -> Any:
    async def on_event(*args: Any) -> None:
        if LIVE.get(entry.bot_id) is not entry:
            return                               # replaced by a newer client of this bot
        _start_heartbeat(entry)
        guild = None
        for arg in args:
            guild = getattr(arg, "guild", None) or (arg if hasattr(arg, "channels") else None)
            if guild is not None:
                break
        if event in ("on_ready", "on_guild_join", "on_guild_remove"):
            _schedule(entry, event[3:])          # the server list changed: everything
        else:
            _schedule(entry, event[3:], str(getattr(guild, "id", "")) or None)

    on_event.__name__ = f"dsp_directory_{event}"
    return on_event


async def _heartbeat(entry: LiveBot) -> None:
    while entry.client is not None and LIVE.get(entry.bot_id) is entry:
        await asyncio.sleep(HEARTBEAT)
        try:
            await refresh(entry, "heartbeat")
        except Exception as exc:
            logger.warning("ctx_discord_policy: directory heartbeat failed: %s", exc)


def install(native: Any, bot_id: str, root: Path) -> None:
    """Keep a directory of the bot's servers (live in this copy for the RPC methods, files for the page).

    Idempotent per client; never raises (a failure is logged and leaves the page with ids only)."""
    try:
        _install(native, str(bot_id or ""), Path(root))
    except Exception:
        logger.exception("ctx_discord_policy: the server directory could not be kept")


def _install(native: Any, bot: str, root: Path) -> None:
    if not is_snowflake(bot) or native is None:
        logger.warning("ctx_discord_policy: no bot id or client; the settings page offers ID entry only")
        return
    add_listener = getattr(native, "add_listener", None)
    if not callable(add_listener) or not hasattr(native, "guilds") or not callable(getattr(native, "get_guild", None)):
        logger.warning("ctx_discord_policy: the Discord client has no add_listener/guilds/get_guild; the settings "
                       "page offers ID entry only")
        return
    with _LIVE_LOCK:
        previous = LIVE.get(bot)
        if previous is not None and previous.client is native and _same_root(previous.root, root):
            return                                  # this client is already kept
        try:
            client_ref = weakref.ref(native)
        except TypeError:
            client_ref = (lambda obj: (lambda: obj))(native)
        entry = LiveBot(bot, root, client_ref)
        LIVE[bot] = entry
    if previous is not None:
        _stop(previous)
    try:
        for event in EVENTS:
            entry.listeners[event] = _listener(entry, event)
            add_listener(entry.listeners[event], event)
    except Exception:
        entry.listeners_ok = False
        logger.warning("ctx_discord_policy: directory listeners not registered", exc_info=True)
    loop = _loop_of(native)
    if loop is not None:
        def start() -> None:
            task = loop.create_task(refresh(entry, "bound"))
            task.add_done_callback(_log_failure)
            _start_heartbeat(entry)
        loop.call_soon_threadsafe(start)


def _stop(entry: LiveBot) -> None:
    """Remove the entry's listeners from its client and cancel its timers and heartbeat on their own loop
    (callable from any thread, never raises)."""
    client = entry.client
    remove = getattr(client, "remove_listener", None) if client is not None else None
    for event, listener in list(entry.listeners.items()):
        try:
            if callable(remove):
                remove(listener, event)
        except Exception:
            pass
    entry.listeners.clear()
    handles = list(entry.pending.values()) + ([entry.heartbeat] if entry.heartbeat is not None else [])
    entry.pending.clear()
    entry.heartbeat = None
    for handle in handles:
        loop = getattr(handle, "_loop", None) or (handle.get_loop() if hasattr(handle, "get_loop") else None)
        try:
            if loop is not None and not loop.is_closed():
                loop.call_soon_threadsafe(handle.cancel)
        except RuntimeError:  # the loop closed meanwhile: nothing left to cancel
            pass


def detach(bot_id: str) -> None:
    with _LIVE_LOCK:
        entry = LIVE.pop(str(bot_id), None)
    if entry is not None:
        _stop(entry)
