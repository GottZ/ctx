"""DP-02 (red until the wave lands; issue #588 of this repository): taking members out always works.

Two places of ``apply`` still end a run before the default profile's file is written: a member profile whose
``config.yaml`` cannot be written (``apply.py`` step 5: the profiles are written in order, an exception stops the
loop) and a new or changed route into a profile that fails its check (step 3: ``Refused`` before the default
profile's write). A pause or a deactivation asked for in the same run is then not written, and the server's member
role stays in Hermes' Discord allowlist. Contract: the default profile's removals (member roles, conversation
channels, routes that only narrow) are written in every run that can write that file; no role is added and no
route is published into a profile the run could not prepare or that fails its check; the run reports why.
"""

from __future__ import annotations

import pytest
from fakes.managed_world import member_profile_config
from unit.test_manage import BOT, GUILD, OP, ROLE, admitted, roles, world  # noqa: F401  (fixture)

from dsp import manage



def _routes(world) -> dict:
    return {r["name"]: r for r in world.read("default").get("profile_routes") or []}


def _pause(world):
    try:
        manage.pause(BOT, GUILD, by=OP, root=world.root)
    except Exception:                            # noqa: BLE001 -- whether and how the run raises is the wave's choice
        pass


def test_a_member_profile_that_cannot_be_written_does_not_keep_a_pause_from_being_written(world):
    admitted(world)
    doc = world.read("members")
    del doc["gateway"]["strict"]                 # the run has something to write into the member profile
    world.write("members", doc)
    world.fail_write.add("members")
    before = _routes(world)
    _pause(world)
    assert ROLE not in roles(world), "the pause was not written: the member role stays in Hermes' allowlist"
    # negative: nothing into the profile that was not written, and nothing let in; no route into it is added or
    # changed (from 4.2.5 on the run goes on past the member profile's failed write, #730, and the pause takes the
    # server's own route out with its member role)
    assert "members" not in world.writes[-1:] and world.read("members").get("gateway", {}).get("strict") is None
    assert all(before.get(n) == r for n, r in _routes(world).items() if r.get("profile") == "members"), _routes(world)


def test_a_refused_route_does_not_keep_a_pause_from_being_written(world):
    admitted(world)
    world.make_profile("members3", member_profile_config())
    manage.choose_profiles(BOT, GUILD, by=OP, members="members3", root=world.root)
    hooks = world.home("members3") / "hooks" / "audit"
    hooks.mkdir(parents=True)
    (hooks / "HOOK.yaml").write_text("name: audit\n", encoding="utf-8")       # members3 fails its check now
    _pause(world)
    assert ROLE not in roles(world), "the pause was not written: the member role stays in Hermes' allowlist"
    # negative: no route into the profile that fails its check
    assert not [r for r in _routes(world).values() if r.get("profile") == "members3"], _routes(world)
