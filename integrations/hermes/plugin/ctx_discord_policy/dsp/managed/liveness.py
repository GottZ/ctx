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
a route counts as in force in a running gateway a few seconds after it was written. That one runs has to be known all the
same: which profiles it serves is known of a named one only (:meth:`GatewayStart.serves`).
"""

from __future__ import annotations

from dataclasses import dataclass
from pathlib import Path
from typing import Callable, Collection, Optional

from .. import hermes_api

MARGIN = hermes_api.MARGIN
RELOAD_GRACE = 5.0        # seconds a live-reloading Hermes gets to pick a write up


@dataclass(frozen=True)
class GatewayStart:
    pid: Optional[int]
    started_at: Optional[float]
    served_profiles: Optional[tuple[str, ...]] = None   # from the gateway's own record; None = not published
    standalone_reason: Optional[str] = None             # why a gateway asked to multiplex runs standalone
    # without a pid: why one may run all the same, or why the one Hermes names is not all that may (``running.unnamed``, ``beside``)
    unnamed: Optional[str] = None

    @property
    def known(self) -> bool:
        return self.pid is not None and self.started_at is not None

    def serves(self, profile: str) -> tuple[bool, str]:
        """Whether the running gateway routes to ``profile``: multiplexing on and the profile served."""
        if self.standalone_reason:
            return False, (f"the running gateway does not multiplex profiles ({self.standalone_reason}); "
                           "Hermes ignores every route then")
        if self.served_profiles is None:
            return False, ("the running gateway published no served profiles, so it is not known that it "
                           "multiplexes; Hermes ignores every route without multiplexing")
        if profile not in self.served_profiles:
            return False, (f"the running gateway does not serve profile {profile!r} (multiplexing off, or the "
                           "profile parked or created after the start)")
        return True, "served"


def gateway_start(root: Path) -> GatewayStart:
    from .running import beside, unnamed

    pid = hermes_api.live_gateway_pid(root)
    unsure = beside(root, pid) if pid else unnamed(root)
    if unsure or not pid:
        return GatewayStart(None, None, unnamed=unsure)
    record = hermes_api.gateway_record(root)
    served = None
    reason = None
    if isinstance(record, dict) and int(record.get("pid") or 0) == pid:
        raw = record.get("served_profiles")
        served = tuple(str(p) for p in raw) if isinstance(raw, list) else None
        reason = str(record.get("multiplex_standalone_reason") or "") or None
    return GatewayStart(pid, hermes_api.process_started_at(pid), served, reason)


def in_force(written_at: Optional[float], start: GatewayStart, *, follows_config: bool = False,
             now: Optional[Callable[[], float]] = None) -> tuple[bool, str]:
    """``(in force, why)`` for a route last written at ``written_at``."""
    now = now or hermes_api.now
    if written_at is None:
        return False, "the route has not been written"
    if start.unnamed:
        return False, start.unnamed
    if start.pid is None:
        return False, "no gateway is running for the default profile; start it, then finish"
    if follows_config and now() - written_at >= RELOAD_GRACE:
        return True, "Hermes reloads routes from config.yaml"
    if start.started_at is None:
        return False, (f"the start time of the gateway (pid {start.pid}) cannot be read, so it is not known "
                       "whether it has the route; restart it and try again")
    if start.started_at > written_at + MARGIN:
        return True, f"the gateway (pid {start.pid}) started after the route was written"
    return False, "the running gateway started before the route was written; restart the gateway, then finish"


def retired_targets(ledger: dict, routes: Optional[list[dict]], stamp: Optional[float],
                    anew: Collection[str] = ()) -> list[dict]:
    """The member profiles the plugin's members' routes (no ``user_id``) led to before a run wrote ``routes``, where
    a route is written anew (it leads elsewhere, or to the same profile with other fields, such as
    ``history_backfill``) or is gone, as ``{profile, route: its name, until: stamp}``: a gateway that started before
    ``stamp`` still routes members there by the former route, which :func:`routed_profiles` counts until it restarts.
    A route written anew to the same profile counts too: its new write time is not in force for that gateway, so
    without the record the profile would drop out of the routed set while members still run there. So does one of ``anew``,
    the routes the run writes again because the file held something else than the ledger. ``stamp`` None:
    the write has not happened yet (the run's intent), so any gateway may route there."""
    wanted = {e["name"]: e for e in routes or []}
    out = []
    for name, record in (ledger.get("routes") or {}).items():
        old = record.get("entry") if isinstance(record, dict) else None
        if not isinstance(old, dict) or old.get("user_id") is not None or not old.get("profile"):
            continue
        if wanted.get(name) != old or (name in anew and record.get("written_at") is not None):
            out.append({"profile": str(old["profile"]), "route": str(name), "until": stamp})
    return out


def still_routed(records: list[dict], start: GatewayStart, *, follows_config: bool = False,
                 now: Optional[Callable[[], float]] = None) -> list[dict]:
    """``records`` (``{profile, route, until}``) whose former route may still be in the running gateway's table (it
    has not restarted since ``until``), the latest per profile and route."""
    latest: dict[tuple[str, str], float] = {}
    for record in records:
        until = record.get("until") if isinstance(record, dict) else None
        if isinstance(until, bool) or not isinstance(until, (int, float)) or not record.get("profile"):
            continue
        if in_force(until, start, follows_config=follows_config, now=now)[0]:
            continue
        key = (str(record["profile"]), str(record.get("route") or ""))
        latest[key] = max(until, latest.get(key, until))
    return [{"profile": name, **({"route": route} if route else {}), "until": until}
            for (name, route), until in sorted(latest.items())]


def routed_profiles(ledger: dict, start: GatewayStart, *, routes: Optional[Collection[str]] = None,
                    follows_config: bool = False, now: Optional[Callable[[], float]] = None) -> set[str]:
    """The profiles the running gateway may route members to by the plugin's members' routes (no ``user_id``) named
    ``routes`` (None: every one): the target of each such route whose last write is in force, and the former targets
    of such routes a run replaced or took out since the gateway started (the ledger's ``retired``; a record without
    a route name counts for every route). Hermes reads routes when the gateway starts, so these hold until it
    restarts, whatever the policy store names now. Where it is not known whether one runs (``start.unnamed``), it may
    route by all of them."""
    names: set[str] = set()
    for name, record in (ledger.get("routes") or {}).items():
        entry = record.get("entry") if isinstance(record, dict) else None
        if routes is not None and name not in routes:
            continue
        if isinstance(entry, dict) and entry.get("user_id") is None and entry.get("profile") and (
                start.unnamed or in_force(record.get("written_at"), start, follows_config=follows_config, now=now)[0]):
            names.add(str(entry["profile"]))
    for record in ledger.get("retired") or ():
        if not (isinstance(record, dict) and record.get("profile")):
            continue
        if routes is not None and record.get("route") and record["route"] not in routes:
            continue
        if not in_force(record.get("until"), start, follows_config=follows_config, now=now)[0]:
            names.add(str(record["profile"]))
    return names
