"""Read the configuration back through Hermes' own loader and compare it with what the plugin wants.

``gateway.config.load_gateway_config`` is what the gateway builds its runner from: if it does not see a route,
the admin lists or the member roles the way the plugin wrote them (a key shadowed by another place, an
environment variable winning), the protection is not what the ledger says. The loader bridges configuration
into the process environment, so this runs in the CLI only, never inside the gateway process.
"""

from __future__ import annotations

from pathlib import Path
from typing import Any

from .. import hermes_api
from . import docpath
from .desired import Desired, default_wish


def _ids(value: Any) -> set[str]:
    return set(docpath.read_list(value)[0])


def problems(desired: Desired, admitted: set[str], root: Path) -> list[str]:
    """What Hermes' loader sees differently from the plugin's wish for the default profile (empty: agrees)."""
    try:
        config = hermes_api.effective_gateway_config(root)
    except Exception as exc:
        return [f"Hermes' loader could not read the configuration back: {exc}"]
    wish = default_wish(desired, admitted)
    out: list[str] = []
    if wish.routes:
        if getattr(config, "multiplex_profiles", None) is not True:
            out.append("Hermes does not read multiplex_profiles as true (GATEWAY_MULTIPLEX_PROFILES in the "
                       "environment, or another place, wins over the plugin's value): its boot checks decide whether "
                       "the gateway multiplexes, and one that applies starts it standalone, without the routes")
        loaded = {getattr(r, "name", ""): r for r in getattr(config, "profile_routes", []) or []}
        for entry in wish.routes:
            route = loaded.get(entry["name"])
            if route is None:
                out.append(f"Hermes does not load route {entry['name']}")
            elif getattr(route, "profile", None) != entry["profile"]:
                out.append(f"route {entry['name']} leads to {getattr(route, 'profile', None)!r} in Hermes, not "
                           f"{entry['profile']!r}")
    platforms = getattr(config, "platforms", {}) or {}
    discord = next((pc for key, pc in platforms.items() if str(getattr(key, "value", key)) == "discord"), None)
    extra = dict(getattr(discord, "extra", None) or {}) if discord is not None else {}
    for key, want in wish.lists.items():
        name = key.split(".", 1)[1]
        have = _ids(extra.get(name))
        if want - have:
            out.append(f"Hermes reads discord {name} without {', '.join(sorted(want - have))}")
    for key, value in wish.scalars.items():
        if key == "discord.history_backfill":
            raw = str(extra.get("history_backfill", "true")).strip().lower()
            if raw not in ("false", "0", "no", "off"):
                out.append("Hermes reads discord history_backfill as on")
    return out
