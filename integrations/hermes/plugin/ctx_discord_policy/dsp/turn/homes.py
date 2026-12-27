"""What a member's turn is not told: where the operator is reached on the bot's platforms.

Hermes tells every turn, whatever profile it runs in, which platforms the gateway is connected to, their home channels with
name and chat id, and where scheduled tasks can deliver (``gateway/session.py:build_session_context_prompt``, on every Hermes
the plugin runs on). A chat id can be a telephone number (Signal, WhatsApp). A member's turn has no tool that could deliver
anywhere, and where it answers stands above these lists, so they go: in the system text of each request, like the machines
(``dsp.turn.machines``). They stay where they say nothing: no home channel, no platform but Discord.

Which home channels there are, the running gateway says: Hermes hands it to ``pre_gateway_dispatch`` with every message
(:func:`note`). With them a line that names one is found under any label, and an answer to a request the plugin did not have
in its hands is withheld (``dsp.policy.hooks.untold``).
"""

from __future__ import annotations

import re
from typing import Any, Mapping, NamedTuple, Optional

from . import machines

CONNECTED, HOMES, DELIVERY, TARGETS = ("**Connected Platforms:**", "**Home Channels", "**Delivery options for scheduled tasks:**",
                                       "*For explicit targeting")    # Hermes' labels, in its order; the contract suite looks at them
_NOTHING = re.compile(r"\s*local \(files on this machine\)(?:, discord: Connected ✓)?\s*")
_ID_CHARS = 5                                                   # a shorter chat id may stand in a line that means another thing


class Home(NamedTuple):
    platform: str
    chat_id: str
    name: str


_KNOWN: Optional[list[Home]] = None                             # by the gateway's last message; None: nobody can say


def note(gateway: Any) -> None:
    """The home channels of the running gateway (what ``build_session_context`` renders), as a message comes in."""
    global _KNOWN
    if gateway is None:                                         # Hermes did not say: what was known stays
        return
    try:
        _KNOWN = [Home(str(getattr(platform, "value", platform)), str(home.chat_id or ""), str(home.name or ""))
                  for platform, settings in gateway.config.platforms.items() if (home := settings.home_channel)]
    except Exception:  # noqa: BLE001 -- another Hermes: then nobody can say
        _KNOWN = None


def known() -> Optional[list[Home]]:
    return _KNOWN


def _names(home: Home, line: str) -> bool:
    """Whether a line names a home channel: by its chat id; or, in a list, by its platform and its name (not by ``Home``, the
    name Hermes gives one without a name)."""
    if len(home.chat_id) >= _ID_CHARS and machines.found_in(line, [home.chat_id.lower()]):
        return True
    return home.name.lower() not in ("", "home") and machines.LISTED.match(line) is not None \
        and len(machines.found_in(line, [home.name.lower(), home.platform.lower()])) > 1


def _lines(text: str, homes: list[Home]) -> str:
    """``text`` without Hermes' lists and without a line that names one of ``homes``."""
    lines = text.split("\n")
    first = next((line[len(CONNECTED):] for line in lines if line.startswith(CONNECTED)), None)
    lists = any(line.startswith(HOMES) for line in lines) or first is not None and not _NOTHING.fullmatch(first)
    kept: list[str] = []
    inside = gap = blank = False           # in one of the lists; something went behind the last line kept, an empty line with it
    for line in lines:
        empty = not line.strip()
        if lists and line.startswith((CONNECTED, HOMES, DELIVERY, TARGETS)):
            inside, gap = not line.startswith(TARGETS), True    # (the last line of Hermes' part: the profile's texts follow)
        elif inside and (empty or line[0].isspace() or machines.LISTED.match(line)):
            blank = blank or empty
        elif not empty and any(_names(home, line) for home in homes):
            inside, gap = False, True
        elif gap and empty:
            inside, blank = False, True
        else:
            if gap and blank and kept and kept[-1].strip():
                kept.append("")
            inside = gap = blank = False
            kept.append(line)
    while gap and kept and not kept[-1].strip():
        kept.pop()
    return "\n".join(kept)


def without(request: Mapping[str, Any], here: frozenset[str]) -> dict[str, Any]:
    """What of ``request`` changes when its system text says nothing about home channels. ``here``: the chat ids of the turn
    itself, which may be one of them."""
    homes = [home for home in _KNOWN or () if home.chat_id not in here]
    return machines.system_text(request, lambda text: _lines(text, homes))


__all__ = ["CONNECTED", "DELIVERY", "HOMES", "TARGETS", "Home", "known", "note", "without"]
