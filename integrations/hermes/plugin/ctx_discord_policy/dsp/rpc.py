"""Read-only plugin RPC methods: live data of the default profile's bot for the settings page.

Registered in the default profile's copy only (``dsp.register``) with ``ctx.register_rpc`` (Hermes serves
them as ``plugin.ctx_discord_policy.<name>`` on its gateway; the Desktop half of the settings page calls them
through the SDK when the page's backend has no live data of its own). Hermes runs a handler off the gateway
loop in this profile's scope; any client the gateway authenticated may call it with any params (SECURITY.md
§2.6 rule 4), so every method only reads, validates its params, answers only for the bot this copy runs, and
never returns members beyond a name search the operator types. A write over RPC would be a second write path
without the settings page's guard: there is none, and :data:`READ_METHODS` is the complete list.
"""

from __future__ import annotations

import logging
from typing import Any, Callable

from . import hermes_api, snapshot
from .store.schema import is_snowflake

logger = logging.getLogger("ctx_discord_policy")

READ_METHODS = ("directory.guilds", "directory.guild", "members.search", "users.resolve")


def _bot(params: Any) -> str:
    bot = str((params or {}).get("bot") or "")
    if not is_snowflake(bot):
        raise ValueError("bot: expected a Discord application id")
    return bot


def _guild(params: Any) -> str:
    guild = str((params or {}).get("guild") or "")
    if not is_snowflake(guild):
        raise ValueError("guild: expected a Discord server id")
    return guild


def _member_search_on(root: Any) -> bool:
    """The operator's ``member_search`` (default profile's configuration); unreadable = off."""
    from .web.settings_io import member_search_of

    try:
        return member_search_of(hermes_api.plugin_settings(root)) == "auto"
    except Exception:
        return False


def handlers(root: Any) -> dict[str, Callable[..., Any]]:
    """The method handlers for the bot of the default home ``root`` (``handler(params, *, session_id, **_)``)."""

    def directory_guilds(params: Any, *, session_id: Any = None, **_: Any) -> Any:
        found = snapshot.live_index(root, _bot(params))
        return None if found is None else {"bot_name": found["bot_name"], "guilds": found["guilds"],
                                           "at": found["written_at"]}

    def directory_guild(params: Any, *, session_id: Any = None, **_: Any) -> Any:
        found = snapshot.live_guild(root, _bot(params), _guild(params))
        return None if found is None else {"name": found["name"], "icon": found["icon"], "at": found["written_at"],
                                           "channels": found["channels"], "roles": found["roles"],
                                           "emojis": found["emojis"]}

    def members_search(params: Any, *, session_id: Any = None, **_: Any) -> Any:
        query = str((params or {}).get("q") or "").strip()
        if not 2 <= len(query) <= 32:
            raise ValueError("q: 2 to 32 characters")
        bot, guild = _bot(params), _guild(params)
        if not _member_search_on(root):
            return {"off": True, "results": []}
        try:
            results = snapshot.live_members(root, bot, guild, query)
        except snapshot.BusyError:
            return {"busy": True, "results": []}
        return None if results is None else {"results": results}

    def users_resolve(params: Any, *, session_id: Any = None, **_: Any) -> Any:
        ids = (params or {}).get("ids")
        if not isinstance(ids, list):
            raise ValueError("ids: expected a list")
        bot = _bot(params)
        if not _member_search_on(root):
            return {"users": {}}
        found = snapshot.live_users(root, bot, [str(i) for i in ids][:snapshot.LIMIT])
        return None if found is None else {"users": found}

    return {"directory.guilds": directory_guilds, "directory.guild": directory_guild,
            "members.search": members_search, "users.resolve": users_resolve}


def register(ctx: Any, instance: Any) -> None:
    """Register the read-only methods on the default profile's plugin context (``dsp.register`` calls it only
    there). A Hermes without plugin RPC: nothing registered, the page offers what its backend has."""
    register_rpc = getattr(ctx, "register_rpc", None)
    if not callable(register_rpc):
        logger.info("ctx_discord_policy: this Hermes has no plugin RPC; the settings page uses the directory files")
        return
    table = handlers(instance.root)
    for name in READ_METHODS:
        register_rpc(name, table[name])
