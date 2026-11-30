"""Suggestion routes of the settings page: server directory, members, user names. Each answer names its
source; none of them is authority — what is saved is an id the store validates. Live data from the gateway
(plugin RPC) is fetched by the page itself, not here."""

from __future__ import annotations

from typing import Any

from ..store.schema import is_snowflake
from . import members
from .responses import WebResponse, error, ok


def _routes():
    from . import routes  # late: routes imports this module's table

    return routes


def get_directory(req: Any, bot: str, guild: str) -> WebResponse:
    routes = _routes()
    routes._ids_or_404(bot, guild)
    snap = routes.store_for(req.root).read()
    routes._bot_or_404(req, bot, snap)
    found = routes.guild_dir(req, bot, guild)
    return ok({**found.as_dict(), "label": found.label()})


def get_members(req: Any, bot: str, guild: str) -> WebResponse:
    routes = _routes()
    routes._ids_or_404(bot, guild)
    snap = routes.store_for(req.root).read()
    routes._bot_or_404(req, bot, snap)
    mode = routes.settings_io.member_search_mode(req.backend)
    try:
        result = members.search(req.root, bot, guild, req.query.get("q", ""), mode=mode, tokens=req.backend.tokens)
    except ValueError as exc:
        return error(422, "invalid", str(exc), field_name="q")
    except members.Unavailable as exc:
        return error(503, "unavailable", str(exc), off=mode == "off")
    return ok({**result, "note": None})


def get_users(req: Any, bot: str) -> WebResponse:
    routes = _routes()
    snap = routes.store_for(req.root).read()
    routes._bot_or_404(req, bot, snap)
    ids = [i.strip() for i in str(req.query.get("ids", "")).split(",") if is_snowflake(i.strip())]
    return ok({"users": members.users(req.root, bot, ids, mode=routes.settings_io.member_search_mode(req.backend),
                                      tokens=req.backend.tokens)})


ROUTES = [
    ("GET", r"/directory/([^/]+)/([^/]+)", get_directory),
    ("GET", r"/members/([^/]+)/([^/]+)", get_members),
    ("GET", r"/users/([^/]+)", get_users),
]
