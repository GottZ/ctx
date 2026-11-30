"""Where the settings page's suggestions for a server come from.

Suggestions are comfort, never authority: what is saved is always an id, checked by the store. The bot side
(``dsp.snapshot``, in the gateway that runs the default profile's bot) keeps a directory of the bot's servers —
names of servers, channels, roles and emojis, never members — under the default home's
``plugin-data/ctx_discord_policy/directory/``; this module reads it in any process. Older than
:data:`STALE_AFTER` counts as stale (bot offline); without a file the page offers ids only. Live data straight
from the gateway is the page's own business (plugin RPC from the Desktop half, ``dsp.rpc``), never this
backend's.

File format (schema 1)::

    directory/<bot>/index.json   {schema, bot, bot_name, written_at, reason, guilds: [{id, name, icon}]}
    directory/<bot>/<guild>.json {schema, guild, name, icon, written_at,
                                  channels: [{id, name, kind, parent_id, position, can_view, can_send}],
                                  roles: [{id, name, color, position, managed}],
                                  emojis: [{id, name, animated, available}]}
"""

from __future__ import annotations

import json
import time
from dataclasses import asdict, dataclass, field
from pathlib import Path
from typing import Any, Optional

from .. import hermes_api
from ..store.schema import is_snowflake

SCHEMA = 1
STALE_AFTER = 15 * 60          # seconds; the bot side rewrites the directory at least every 10 minutes


@dataclass
class GuildDirectory:
    source: str = "none"       # snapshot | none
    at: Optional[float] = None
    stale: bool = False
    name: Optional[str] = None
    icon: Optional[str] = None
    channels: list = field(default_factory=list)
    roles: list = field(default_factory=list)
    emojis: list = field(default_factory=list)

    def as_dict(self) -> dict[str, Any]:
        return asdict(self)

    def meta(self) -> dict[str, Any]:
        return {"source": self.source, "at": self.at, "stale": self.stale}

    @property
    def known(self) -> bool:
        return self.source != "none"

    def channel_kinds(self) -> dict[str, str]:
        return {str(c.get("id")): str(c.get("kind") or "") for c in self.channels if isinstance(c, dict)}

    def role_ids(self) -> frozenset:
        return frozenset(str(r.get("id")) for r in self.roles if isinstance(r, dict))

    def emoji_ids(self) -> frozenset:
        return frozenset(str(e.get("id")) for e in self.emojis if isinstance(e, dict))

    def role_name(self, role_id: Any, guild_id: Any = None) -> Optional[str]:
        if role_id is not None and guild_id is not None and str(role_id) == str(guild_id):
            return "@everyone"
        return next((str(r.get("name") or "") or None for r in self.roles
                     if isinstance(r, dict) and str(r.get("id")) == str(role_id)), None)

    def label(self) -> str:
        if self.source == "snapshot" and self.at:
            return "directory of " + time.strftime("%Y-%m-%d %H:%M UTC", time.gmtime(self.at))
        return "IDs only"


@dataclass
class BotDirectory:
    source: str = "none"
    at: Optional[float] = None
    stale: bool = False
    bot_name: Optional[str] = None
    guilds: list = field(default_factory=list)      # [{id, name, icon}]

    def meta(self) -> dict[str, Any]:
        return {"source": self.source, "at": self.at, "stale": self.stale}

    def names(self) -> dict[str, str]:
        return {str(g.get("id")): str(g.get("name") or "") for g in self.guilds if isinstance(g, dict)}


def directory_root(root: Path) -> Path:
    return hermes_api.plugin_data_dir(root) / "directory"


def _read(path: Path) -> Optional[dict]:
    try:
        data = json.loads(path.read_text(encoding="utf-8"))
    except (OSError, ValueError):
        return None
    return data if isinstance(data, dict) and data.get("schema") == SCHEMA else None


def _stale(at: Any) -> bool:
    return not isinstance(at, (int, float)) or time.time() - float(at) > STALE_AFTER


def bot_directory(root: Path, bot: str) -> BotDirectory:
    if not is_snowflake(str(bot)):
        return BotDirectory()
    data = _read(directory_root(root) / str(bot) / "index.json")
    if data is None:
        return BotDirectory()
    guilds = [g for g in data.get("guilds") or [] if isinstance(g, dict) and is_snowflake(str(g.get("id")))]
    at = data.get("written_at")
    return BotDirectory("snapshot", at if isinstance(at, (int, float)) else None, _stale(at),
                        data.get("bot_name") if isinstance(data.get("bot_name"), str) else None, guilds)


def guild_directory(root: Path, bot: str, guild: str) -> GuildDirectory:
    if not (is_snowflake(str(bot)) and is_snowflake(str(guild))):
        return GuildDirectory()
    data = _read(directory_root(root) / str(bot) / f"{guild}.json")
    if data is None or str(data.get("guild")) != str(guild):
        return GuildDirectory()
    at = data.get("written_at")

    def rows(key: str) -> list:
        return [r for r in data.get(key) or [] if isinstance(r, dict) and is_snowflake(str(r.get("id")))]

    return GuildDirectory("snapshot", at if isinstance(at, (int, float)) else None, _stale(at),
                          data.get("name") if isinstance(data.get("name"), str) else None,
                          data.get("icon") if isinstance(data.get("icon"), str) else None,
                          rows("channels"), rows("roles"), rows("emojis"))


def snapshot_bots(root: Path) -> list[str]:
    """Bots that have a directory under the default home (the bot side wrote one)."""
    folder = directory_root(root)
    try:
        return sorted(p.name for p in folder.iterdir() if p.is_dir() and is_snowflake(p.name))
    except OSError:
        return []
