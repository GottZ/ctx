"""The route table the plugin writes since a server gets routes of its own only where they differ from the fallback
(``desired.routes``), resolved by Hermes' own route parser and matcher (``gateway.profile_routing``): an operator
runs in ``default`` also in a server whose members have a route of their own (Hermes weighs a ``user_id`` above a
``guild_id``), a server's operators run in its operators' profile where that differs, and the members of a server on
the general member profile reach it through the catch-all route, or, once they are let in, through the server's own
members' route to the same profile (the trace of its member role)."""

from __future__ import annotations

OP, MEMBER = "910000000000000001", "910000000000000002"
ON_FALLBACK, OWN_MEMBERS, OWN_OPERATORS = "920000000000000001", "920000000000000002", "920000000000000003"


def _resolve(table, guild, user):
    from gateway.profile_routing import match_profile_route, parse_profile_routes

    routes = parse_profile_routes(table)
    route = match_profile_route(routes, platform="discord", guild_id=guild, chat_id="930000000000000001",
                                user_id=user)
    return route.profile if route is not None else None


def test_hermes_routes_the_plugins_table_as_it_did_with_a_route_per_server(hermes):
    from dsp.capabilities import Capabilities
    from dsp.managed.desired import Desired, Server, routes

    desired = Desired(operators=(OP,), general_profile="members", caps=Capabilities(), servers=(
        Server(ON_FALLBACK, "active", "members", member_roles=("1",)),
        Server(OWN_MEMBERS, "active", "members2", member_roles=("2",)),
        Server(OWN_OPERATORS, "active", "members", owner_profile="owner", member_roles=("3",))))
    table = routes(desired)
    names = {entry["name"] for entry in table}
    assert not any(name.startswith(f"ctx_discord_policy:server:{ON_FALLBACK}:") for name in names), names
    assert len(table) == 1 + 1 + 1 + 1                     # catch-all, operator, one members', one operators' route
    let_in = routes(desired, let_in={ON_FALLBACK, OWN_MEMBERS, OWN_OPERATORS})
    assert len(let_in) == len(table) + 2                    # a members' route each for the two on the fallback
    for current in (table, let_in):
        for guild, member_profile, operator_profile in ((ON_FALLBACK, "members", "default"),
                                                        (OWN_MEMBERS, "members2", "default"),
                                                        (OWN_OPERATORS, "members", "owner")):
            assert _resolve(current, guild, MEMBER) == member_profile, guild
            assert _resolve(current, guild, OP) == operator_profile, guild
        assert _resolve(current, None, MEMBER) == "members" and _resolve(current, None, OP) == "default"   # DMs
