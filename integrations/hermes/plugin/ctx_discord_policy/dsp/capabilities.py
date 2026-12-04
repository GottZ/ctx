"""What the running Hermes can do that changes how the plugin configures it. Probes, never version numbers.

Each probe looks for the thing itself: a field, a documented configuration key, a shipped file. A probe that
cannot answer reads as 'not available', which keeps the plugin on its interim behaviour (see the README,
"Waiting on Hermes").
"""

from __future__ import annotations

from dataclasses import dataclass

from . import hermes_api


@dataclass(frozen=True)
class Capabilities:
    # NousResearch/hermes-agent#155908 ask 1: a route can turn off Discord history backfill for its turns.
    route_history_backfill: bool = False
    # #155908 ask 2: profile_routes follow config.yaml without a restart.
    routes_follow_config: bool = False
    # #66836: discord.mention_patterns (wake words without an @mention).
    mention_patterns: bool = False
    # #151982: discord.shared_session_channels (one session for everyone in a listed channel).
    shared_session_channels: bool = False
    # #160365: unaddressed messages in free-response channels may end in silence.
    ambient_silence: bool = False

    def as_dict(self) -> dict[str, bool]:
        return {name: bool(getattr(self, name)) for name in self.__dataclass_fields__}


def probe() -> Capabilities:
    fields, routes_live = hermes_api.route_capabilities()
    discord_keys = hermes_api.default_discord_keys()
    return Capabilities(
        route_history_backfill="history_backfill" in fields,
        routes_follow_config=routes_live,
        mention_patterns="mention_patterns" in discord_keys,
        shared_session_channels="shared_session_channels" in discord_keys,
        ambient_silence=hermes_api.ships_file("plugins", "platforms", "discord", "reply_policy.py"),
    )
