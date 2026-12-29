"""No run leaves Hermes' Discord allowlist without users and roles while allow-all or allowed channels would then let
everyone in.

Hermes reads ``allow_all_users`` (Discord's or the gateway's) and ``allowed_channels`` only while no user and no role
allowlist is set (``plugins/platforms/discord/adapter.py:_is_allowed_user``, the same on v0.23.2, v0.23.6 and main).
Where the plugin's member role is the only entry, taking it out (a pause, a removal; the removals of a run that
fails) lets everyone in. Such a write is not made, the run says why, and the ledger keeps the server let in; the
withdrawal follows the same rule (``test_withdraw_trigger.py``). ``uninstall`` names it among its findings and
goes ahead with ``--yes``."""

from __future__ import annotations

import pytest
from fakes.managed_world import member_profile_config
from unit.test_manage import BOT, GUILD, OP, ROLE, activate, guild, roles, world  # noqa: F401  (fixture)

from dsp import hermes_api, manage
from dsp.managed import ledger
from dsp.managed.apply import Refused

GUILD2 = "200000000000000002"
ROLE2 = "300000000000000002"
CHANNEL = "500000000000000009"


def _only_member_roles(world, **opening):
    """The default profile's Discord allowlist holds nothing but what the plugin writes; ``opening`` adds a setting
    that lets everyone in once no allowlist is left."""
    cfg = world.read("default")
    cfg["discord"] = {"allowed_roles": []}
    for key, value in opening.items():
        if key == "allowed_channels":
            cfg["discord"]["allowed_channels"] = value
        else:
            cfg[key] = value
    world.write("default", cfg)


def _let_in(world, guild_id=GUILD, role=ROLE, profile="members"):
    manage.activate(BOT, guild_id, by=OP, member_role=role, members_profile=profile, root=world.root)
    world.restart()
    manage.finish(BOT, guild_id, by=OP, root=world.root)
    assert role in roles(world)


def _let_in_now(world):
    return ledger.let_in(ledger.load(hermes_api.plugin_data_dir(world.root)))


def _opened(world):
    return manage.opened_without_lists(world.read("default"), {})


@pytest.mark.parametrize("opening", [{"allow_all_users": True}, {"allowed_channels": [CHANNEL]}])
def test_a_pause_does_not_take_the_last_member_role_out_where_hermes_would_then_let_everyone_in(world, opening):
    _only_member_roles(world, **opening)
    _let_in(world)
    with pytest.raises(Refused) as refused:
        manage.pause(BOT, GUILD, by=OP, root=world.root)
    assert any("let everyone in" in p for p in refused.value.problems), refused.value.problems
    assert ROLE in roles(world) and _opened(world) is None
    assert GUILD in _let_in_now(world)


@pytest.mark.parametrize("beside", [{"allow_from": [], "allowed_users": [OP]}, {"allowed_roles": ["Moderators"]}])
def test_what_hermes_counts_as_nobody_is_no_allowlist(world, beside):
    """``allowed_users`` where ``allow_from`` is set, a role's name."""
    _only_member_roles(world, allow_all_users=True)
    cfg = world.read("default")
    cfg["discord"].update(beside)
    world.write("default", cfg)
    _let_in(world)
    with pytest.raises(Refused):
        manage.pause(BOT, GUILD, by=OP, root=world.root)
    assert ROLE in roles(world)


def test_a_pause_takes_the_role_out_while_a_user_allowlist_is_left(world):
    _only_member_roles(world, allow_all_users=True)
    cfg = world.read("default")
    cfg["discord"]["allow_from"] = [OP]
    world.write("default", cfg)
    _let_in(world)
    manage.pause(BOT, GUILD, by=OP, root=world.root)
    assert ROLE not in roles(world) and _opened(world) is None
    assert GUILD not in _let_in_now(world)


def test_the_removals_of_a_failed_run_are_not_written_where_they_would_let_everyone_in(world):
    """An operators' profile whose write fails ends the run, which then writes the default profile's removals only:
    not where they would let everyone in."""
    from dsp.store import ops

    _only_member_roles(world, allow_all_users=True)
    world.make_profile("members2", member_profile_config())
    world.make_profile("owner", {"model": {"default": "m"}})
    _let_in(world)
    _let_in(world, GUILD2, ROLE2, "members2")
    manage.set_profiles(BOT, GUILD2, by=OP, operators="owner", root=world.root)
    manage.reconcile(BOT, root=world.root)
    ops.set_state(manage.store(world.root), BOT, GUILD, "paused", by=OP)       # the store only
    doc = world.read("owner")
    del doc["approvals"]                               # the run has something to write into owner ...
    world.write("owner", doc)
    world.fail_write.add("owner")                      # ... and cannot
    before = world.text("default")
    with pytest.raises(hermes_api.ConfigNotWritable) as failed:
        manage.reconcile(BOT, root=world.root)
    assert "let everyone in" in str(failed.value), str(failed.value)
    assert world.text("default") == before and _opened(world) is None
    assert {GUILD, GUILD2} <= _let_in_now(world)


def test_a_member_profile_whose_write_fails_takes_no_member_role_out_where_that_would_let_everyone_in(world):
    """From 4.2.5 on a member profile is written before anything is decided (#730): where its write fails, it fails
    its check and the run goes on; the default profile's write that would then take the last member role out is
    refused like any other, and nothing is written there."""
    from dsp.store import ops

    _only_member_roles(world, allow_all_users=True)
    world.make_profile("members2", member_profile_config())
    _let_in(world)
    _let_in(world, GUILD2, ROLE2, "members2")
    ops.set_state(manage.store(world.root), BOT, GUILD, "paused", by=OP)       # the store only
    doc = world.read("members2")
    del doc["gateway"]["strict"]                       # the run has something to write into members2 ...
    world.write("members2", doc)
    world.fail_write.add("members2")                   # ... and cannot
    before = world.text("default")
    with pytest.raises(Refused) as refused:
        manage.reconcile(BOT, root=world.root)
    assert any("let everyone in" in p for p in refused.value.problems), refused.value.problems
    assert world.text("default") == before and _opened(world) is None
    assert {GUILD, GUILD2} <= _let_in_now(world)


def test_uninstall_names_the_opening_and_goes_ahead_with_yes(world):
    _only_member_roles(world, allow_all_users=True, unauthorized_dm_behavior="ignore")
    _let_in(world)
    with pytest.raises(Refused) as refused:
        manage.uninstall(BOT, by=OP, root=world.root)
    assert any("allow_all_users" in p for p in refused.value.problems), refused.value.problems
    assert ROLE in roles(world)
    manage.uninstall(BOT, by=OP, root=world.root, force=True)
    assert ROLE not in roles(world) and guild(world)["state"] == "unbound"
