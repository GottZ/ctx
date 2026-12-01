"""Member search and user names for the operator list, from the settings page backend.

Prefix search only — a complete member list needs Discord's privileged Members intent. The backend asks
Discord's REST API with the bot token of its profile scope (``agent.secret_scope``), and only when that token
belongs to the bot asked about (checked against ``/oauth2/applications/@me``); whether Discord answers the
member search without the Members intent is not guaranteed, so a refusal simply ends here. Then the page asks
the gateway itself over plugin RPC (``dsp.rpc``, the bot's own client), else it offers ID entry.

Throttle: queries of 2–32 characters, at most 25 results, answers cached 60 s per (server, prefix); Discord
requests at most once per second per server and 20 per minute per bot. Results are never stored; only the id
the operator picks ends up in the configuration. ``settings.member_search: off`` switches all of it off.
"""

from __future__ import annotations

import hashlib
import json
import re
import threading
import time
import urllib.error
import urllib.parse
import urllib.request
from typing import Any, Callable, Optional

from .. import __version__, hermes_api
from ..snapshot import Throttle
from ..store.schema import is_snowflake

API = "https://discord.com/api/v10"
MIN_QUERY, MAX_QUERY = 2, 32
LIMIT = 25
CACHE_TTL = 60.0
REST_TIMEOUT = 5.0
_CONTROL = re.compile(r"[\x00-\x1f\x7f]")

_lock = threading.Lock()
_cache: dict[tuple, tuple[float, Any]] = {}
_token_app: dict[str, tuple[float, Optional[str]]] = {}     # token digest -> (valid until, application id)
TOKEN_CHECK_TTL = 600.0
TOKEN_RETRY_AFTER = 60.0                                       # after a network failure
USERS_REST_BUDGET = 10.0                                       # seconds for all REST name lookups of one request
REST_THROTTLE = Throttle()

TokenSource = Callable[[], Optional[str]]


class Unavailable(RuntimeError):
    """No strategy could answer; ``str()`` is the reason shown next to the ID field."""


OFF = "Member search is switched off (settings.member_search). Paste a user ID instead."


def bot_token() -> Optional[str]:
    """The Discord bot token of the request's profile scope (``agent.secret_scope.get_secret``)."""
    return hermes_api.secret("DISCORD_BOT_TOKEN")


def check_query(query: Any) -> str:
    text = str(query or "").strip()
    if not MIN_QUERY <= len(text) <= MAX_QUERY or _CONTROL.search(text):
        raise ValueError(f"Type {MIN_QUERY} to {MAX_QUERY} characters of a name.")
    return text


def _cached(key: tuple) -> Any:
    with _lock:
        hit = _cache.get(key)
        if hit is not None and time.monotonic() - hit[0] < CACHE_TTL:
            return hit[1]
    return None


def _store(key: tuple, value: Any) -> None:
    with _lock:
        _cache[key] = (time.monotonic(), value)
        if len(_cache) > 1024:
            _cache.pop(next(iter(_cache)))


def _rest(path: str, token: str) -> Any:
    request = urllib.request.Request(API + path, headers={
        "Authorization": f"Bot {token}", "User-Agent": f"DiscordBot (hermes-plugin, {__version__})"})
    with urllib.request.urlopen(request, timeout=REST_TIMEOUT) as response:  # noqa: S310 - fixed https host
        return json.loads(response.read().decode("utf-8"))


def _token_for(bot: str, tokens: TokenSource) -> Optional[str]:
    """The scope's bot token, only if it belongs to ``bot`` (checked once per 10 minutes)."""
    token = tokens()
    if not token:
        return None
    digest = hashlib.sha256(token.encode("utf-8")).hexdigest()
    now = time.monotonic()
    with _lock:
        known = _token_app.get(digest)
    if known is None or now >= known[0]:
        try:
            app = str((_rest("/oauth2/applications/@me", token) or {}).get("id") or "")
            known = (now + TOKEN_CHECK_TTL, app)
        except (urllib.error.URLError, OSError, ValueError):
            known = (now + TOKEN_RETRY_AFTER, None)            # unknown, not "another bot": ask again soon
        with _lock:
            _token_app[digest] = known
    return token if known[1] == bot else None


def _row(member: Any) -> Optional[dict]:
    user = (member or {}).get("user") if isinstance(member, dict) else None
    if not isinstance(user, dict) or not is_snowflake(str(user.get("id"))):
        return None
    name = str(user.get("username") or "")
    return {"id": str(user["id"]), "name": name,
            "display_name": str(member.get("nick") or user.get("global_name") or name), "avatar": None}


def search(root: Any, bot: str, guild: str, query: str, *, mode: str, tokens: TokenSource = bot_token) -> dict:
    """``{source, results}``; raises :class:`Unavailable` (the page may ask the gateway over RPC, else ID entry)
    or ``ValueError`` (bad query)."""
    if mode == "off":
        raise Unavailable(OFF)
    query = check_query(query)
    key = (str(root), bot, guild, query.lower())
    hit = _cached(key)
    if hit is not None:
        return hit
    token = _token_for(bot, tokens)
    if token:
        if not REST_THROTTLE.allow(bot, guild):
            raise Unavailable("Searching too fast; wait a moment.")
        try:
            rows = _rest(f"/guilds/{guild}/members/search?" + urllib.parse.urlencode({"query": query, "limit": LIMIT}),
                         token)
        except (urllib.error.URLError, OSError, ValueError):
            rows = None
        if isinstance(rows, list):
            result = {"source": "rest", "results": [r for r in (_row(m) for m in rows) if r][:LIMIT]}
            _store(key, result)
            return result
    raise Unavailable("Member search is not available from this process (no bot token of this bot here, or "
                      "Discord refused). Paste a user ID instead.")


def users(root: Any, bot: str, ids: list, *, mode: str = "auto", tokens: TokenSource = bot_token) -> dict:
    """``{id: {name, display_name}}`` for the ids Discord could name (unknown ids are left out).
    ``member_search: off`` switches name lookups off as well: the page then shows the ids."""
    if mode == "off":
        return {}
    wanted = [i for i in dict.fromkeys(str(i) for i in ids) if is_snowflake(i)][:LIMIT]
    if not wanted:
        return {}
    key = (str(root), bot, "users", ",".join(sorted(wanted)))
    hit = _cached(key)
    if hit is not None:
        return hit
    found: dict = {}
    token = _token_for(bot, tokens)
    if token:
        deadline = time.monotonic() + USERS_REST_BUDGET
        for ident in wanted[:10]:
            if time.monotonic() > deadline:
                break
            try:
                user = _rest(f"/users/{ident}", token)
            except urllib.error.HTTPError as exc:
                if exc.code == 429:
                    break                   # rate limited: the rest would only run into the limit
                continue                    # Discord answered (unknown id): try the next one
            except ValueError:
                continue
            except (urllib.error.URLError, OSError):
                break                       # Discord unreachable: one timeout, not ten
            if isinstance(user, dict) and str(user.get("id")) == ident:
                found[ident] = {"name": str(user.get("username") or ""),
                                "display_name": str(user.get("global_name") or user.get("username") or "")}
    if found:
        _store(key, found)
    return found


def reset() -> None:
    with _lock:
        _cache.clear()
        _token_app.clear()
