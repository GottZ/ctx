"""When is a route the plugin wrote in force?

Hermes builds the route table once, when the gateway starts (``GatewayConfig.profile_routes`` of the runner,
read by ``GatewayRunner._profile_name_for_source``); the Discord role and channel gates follow
``config.yaml`` live (``plugins/platforms/discord/adapter_live_gates.py``). A role may therefore only be
written once the route that confines its members is in the running table: the gateway serving the default
home must have started after that route was written. A process cannot have read a file before it started,
so "started after the write" proves the route is in its table.

Without a running gateway the answer is "not in force" too: a gateway that is starting right now may have
read the file before the write.

Once Hermes reloads routes live (NousResearch/hermes-agent#155908 ask 2, ``capabilities.routes_follow_config``)
a route counts as in force a few seconds after it was written.
"""

from __future__ import annotations

from dataclasses import dataclass
from pathlib import Path
from typing import Callable, Optional

from .. import hermes_api

MARGIN = 1.0              # seconds; clock granularity between our time.time() and the process start time
RELOAD_GRACE = 5.0        # seconds a live-reloading Hermes gets to pick a write up


@dataclass(frozen=True)
class GatewayStart:
    pid: Optional[int]
    started_at: Optional[float]

    @property
    def known(self) -> bool:
        return self.pid is not None and self.started_at is not None


def gateway_start(root: Path) -> GatewayStart:
    pid = hermes_api.live_gateway_pid(root)
    return GatewayStart(pid, hermes_api.process_started_at(pid) if pid else None)


def in_force(written_at: Optional[float], start: GatewayStart, *, follows_config: bool = False,
             now: Optional[Callable[[], float]] = None) -> tuple[bool, str]:
    """``(in force, why)`` for a route last written at ``written_at``."""
    now = now or hermes_api.now
    if written_at is None:
        return False, "the route has not been written"
    if follows_config and now() - written_at >= RELOAD_GRACE:
        return True, "Hermes reloads routes from config.yaml"
    if start.pid is None:
        return False, "no gateway is running for the default profile; start it, then finish"
    if start.started_at is None:
        return False, (f"the start time of the gateway (pid {start.pid}) cannot be read, so it is not known "
                       "whether it has the route; restart it and try again")
    if start.started_at > written_at + MARGIN:
        return True, f"the gateway (pid {start.pid}) started after the route was written"
    return False, "the running gateway started before the route was written; restart the gateway, then finish"
