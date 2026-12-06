"""A run that cannot go on still takes members out (issue #588), and the write it makes then only takes out.

``apply`` writes the default profile with removals only when it ends with an error before its planned write (a
refused route, a member or operators' profile whose write fails): the plugin's own admission entries of every
server the run does not let in go, nothing is added. A server whose member profile was not written as planned is
not let in, like one whose profile cannot be prepared; a server that does not use that profile keeps its members.
"""

from __future__ import annotations

import pytest
from fakes.managed_world import member_profile_config
from unit.test_manage import BOT, GUILD, OP, ROLE, roles, world  # noqa: F401  (fixture)

from dsp import hermes_api, manage
from dsp.managed.apply import Refused

GUILD2 = "200000000000000002"
ROLE2 = "300000000000000002"


def _two_servers(world):
    """GUILD with member profile ``members``, GUILD2 with ``members2``; both let in."""
    world.make_profile("members2", member_profile_config())
    manage.activate(BOT, GUILD, by=OP, member_role=ROLE, members_profile="members", root=world.root)
    manage.activate(BOT, GUILD2, by=OP, member_role=ROLE2, members_profile="members2", root=world.root)
    world.restart()
    manage.finish(BOT, GUILD, by=OP, root=world.root)
    manage.finish(BOT, GUILD2, by=OP, root=world.root)
    assert {ROLE, ROLE2} <= set(roles(world))


def _needs_a_write(world, profile):
    doc = world.read(profile)
    del doc["gateway"]["strict"]                 # the next run has something to write into that profile
    world.write(profile, doc)


def test_a_server_whose_member_profile_cannot_be_written_is_taken_out_and_the_others_stay(world):
    _two_servers(world)
    _needs_a_write(world, "members2")
    world.fail_write.add("members2")
    with pytest.raises(hermes_api.ConfigNotWritable) as failed:         # the write's own error, extended
        manage.reconcile(BOT, root=world.root)
    assert ROLE2 not in roles(world), "a server whose member profile was not prepared stays let in"
    assert ROLE in roles(world), "a server that does not use that profile lost its members"
    assert "members2" in str(failed.value) and "removals only" in str(failed.value), str(failed.value)
    from dsp.managed import ledger

    applied = ledger.admission(ledger.load(hermes_api.plugin_data_dir(world.root)))
    assert GUILD in applied and GUILD2 not in applied, applied      # the record follows what Hermes admits
    # once the profile can be written again, the next run lets its members in again
    world.fail_write.clear()
    manage.reconcile(BOT, root=world.root)
    assert {ROLE, ROLE2} <= set(roles(world))


def test_the_write_of_a_failed_run_adds_nothing_back(world):
    _two_servers(world)
    cfg = world.read("default")
    cfg["discord"]["allowed_roles"] = [r for r in cfg["discord"]["allowed_roles"] if r != ROLE]   # by hand
    world.write("default", cfg)
    _needs_a_write(world, "members2")
    world.fail_write.add("members2")
    with pytest.raises(hermes_api.ConfigNotWritable):
        manage.reconcile(BOT, root=world.root)
    assert ROLE2 not in roles(world)
    assert ROLE not in roles(world), "the write of a failed run put an entry back that someone had taken out"
    before = world.text("default")
    with pytest.raises(hermes_api.ConfigNotWritable) as failed:    # nothing left to take out: the file stays
        manage.reconcile(BOT, root=world.root)
    assert "removals only" not in str(failed.value)
    assert world.text("default") == before


def test_the_write_of_a_failed_run_changes_no_route(world):
    """The default wish a failed run hands its write (``default_wish(desired, kept)``) also names the members'
    routes that trace the servers on the general member profile it keeps (``desired.routes``); that write takes only
    admission entries out (``take_out``), so the routes in the file stay as they are until a run goes through."""
    from dsp.managed.desired import members_route_name
    from dsp.store import ops

    _two_servers(world)
    trace = members_route_name(GUILD)        # GUILD is let in on the general member profile: its route traces it
    before = world.read("default")["profile_routes"]
    assert trace in {r["name"] for r in before}, before
    ops.set_state(manage.store(world.root), BOT, GUILD, "paused", by=OP)     # the store only: the run's wish drops it
    _needs_a_write(world, "members2")
    world.fail_write.add("members2")
    with pytest.raises(hermes_api.ConfigNotWritable):
        manage.reconcile(BOT, root=world.root)
    assert ROLE not in roles(world) and ROLE2 not in roles(world), roles(world)
    assert world.read("default")["profile_routes"] == before
    world.fail_write.clear()                 # a run that goes through takes the trace out and lets GUILD2 in again
    manage.reconcile(BOT, root=world.root)
    assert trace not in {r["name"] for r in world.read("default")["profile_routes"]}
    assert ROLE2 in roles(world) and ROLE not in roles(world), roles(world)


def test_a_dry_run_that_is_refused_writes_nothing_and_the_real_run_takes_members_out(world):
    """The negative of the refusal's write: a dry run (``plan``, a preview) that refuses writes nothing."""
    from dsp.store import ops

    _two_servers(world)
    world.make_profile("members3", member_profile_config())
    manage.choose_profiles(BOT, GUILD, by=OP, members="members3", root=world.root)
    hooks = world.home("members3") / "hooks" / "audit"
    hooks.mkdir(parents=True)
    (hooks / "HOOK.yaml").write_text("name: audit\n", encoding="utf-8")       # members3 fails its check now
    ops.set_state(manage.store(world.root), BOT, GUILD, "paused", by=OP)        # the store only
    before = world.text("default")
    with pytest.raises(Refused):
        manage.reconcile(BOT, root=world.root, dry_run=True)
    assert world.text("default") == before
    with pytest.raises(Refused) as refused:
        manage.reconcile(BOT, root=world.root)
    assert ROLE not in roles(world) and ROLE2 in roles(world)
    assert any("removals only" in p for p in refused.value.problems), refused.value.problems


def test_a_profile_the_failed_run_did_not_get_to_keeps_its_servers_out_too(world):
    """Member profiles are written in name order: when ``fresh`` fails, ``members2`` is not written either, so
    GUILD2 (in members2) stays out too, while GUILD (in members, nothing to write there) keeps its members."""
    _two_servers(world)
    guild3, role3 = "200000000000000003", "300000000000000003"
    world.make_profile("fresh", member_profile_config())
    manage.activate(BOT, guild3, by=OP, member_role=role3, members_profile="fresh", root=world.root)
    world.restart()
    manage.finish(BOT, guild3, by=OP, root=world.root)
    assert {ROLE, ROLE2, role3} <= set(roles(world))
    _needs_a_write(world, "fresh")
    _needs_a_write(world, "members2")
    world.fail_write.add("fresh")
    with pytest.raises(hermes_api.ConfigNotWritable):
        manage.reconcile(BOT, root=world.root)
    assert role3 not in roles(world) and ROLE2 not in roles(world), roles(world)
    assert ROLE in roles(world)
