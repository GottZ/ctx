"""DP-10 (red until the wave lands): a server gets routes of its own only where they differ from the fallback.

Today every configured server gets a members' route and one route per operator (``desired.routes``): the route
table grows with 1 + O + S·(1 + O) entries, 4 004 at 1 000 servers and three operators, searched linearly per
message. The catch-all route already takes a server's members to the general member profile and the
global operator routes take the operators to ``default``. Contract: ``desired.routes(desired, let_in)`` writes a
server's members' route only when its member profile is not the general one or its members are let in (``let_in``:
its member role stands in Hermes' allowlist by the plugin; that route is the trace by which a run with a lost or
restored ledger keeps their routes, ``apply._hold``), and its operator routes only when its operators' profile is not
``default``; the finish condition (``apply`` step 2) then asks about the route that actually carries the server: its
own, or the catch-all (members) and the global operator routes.
"""

from __future__ import annotations

import pytest
from unit.test_manage import BOT, GUILD, OP, ROLE, activate, roles, world  # noqa: F401  (fixture)

from dsp import manage
from dsp.capabilities import Capabilities
from dsp.managed.desired import Desired, Server, routes

OTHER = "200000000000000002"


def _names(entries):
    return sorted(e["name"] for e in entries)


def test_a_server_on_the_general_member_profile_and_default_operators_gets_no_routes_of_its_own():
    desired = Desired(operators=(OP,), general_profile="members", caps=Capabilities(),
                      servers=(Server(GUILD, "active", "members", member_roles=(ROLE,)),
                               Server(OTHER, "active", "members2", owner_profile="owner", member_roles=("3",))))
    names = _names(routes(desired))
    assert not any(n.startswith(f"ctx_discord_policy:server:{GUILD}:") for n in names), names
    # negative: a server that differs keeps exactly the routes that differ, and the base stays
    assert f"ctx_discord_policy:server:{OTHER}:members" in names
    assert f"ctx_discord_policy:server:{OTHER}:operator:{OP}" in names
    assert "ctx_discord_policy:catch-all" in names and f"ctx_discord_policy:operator:{OP}" in names
    # once its members are let in, a server on the fallback gets its members' route (the trace), and only that
    names = _names(routes(desired, let_in={GUILD}))
    assert [n for n in names if n.startswith(f"ctx_discord_policy:server:{GUILD}:")] == [
        f"ctx_discord_policy:server:{GUILD}:members"], names


def test_finish_lets_members_in_through_the_catch_all_route_once_it_is_in_force(world):
    """The production path: activate (general profile = the server's member profile), restart, finish."""
    activate(world)
    doc = world.read("default")
    own = [r["name"] for r in doc.get("profile_routes") or []]
    assert not any(n.startswith(f"ctx_discord_policy:server:{GUILD}:") for n in own), own
    # negative: the catch-all route is new, so finishing before a restart lets nobody in
    early = manage.finish(BOT, GUILD, by=OP, root=world.root)
    assert early.admitted == [] and ROLE not in roles(world), early.pending
    world.restart()
    report = manage.finish(BOT, GUILD, by=OP, root=world.root)
    assert report.admitted == [GUILD] and ROLE in roles(world), report.pending
    # letting them in writes the server's members' route to the same profile: the trace of the member role
    own = {r["name"]: r["profile"] for r in world.read("default").get("profile_routes") or []
           if r["name"].startswith(f"ctx_discord_policy:server:{GUILD}:")}
    assert own == {f"ctx_discord_policy:server:{GUILD}:members": "members"}, own
