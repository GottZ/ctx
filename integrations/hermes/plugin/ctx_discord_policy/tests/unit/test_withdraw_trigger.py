"""Which member profile's loss withdraws which server, and how often a message asks for a check (beside
``test_red_dp05_withdraw.py``).

A server is withdrawn when a profile its members run in loses the second line: the member profile the policy
store names, and one the running gateway still routes them to until it restarts. A profile its members do not
run in withdraws nothing (another server's, or the catch-all route's target while the server has a route of its
own). ``nudge`` wakes the bot profile's timer at most once per interval and does nothing where no timer runs.
"""

from __future__ import annotations

import threading
import time

from fakes.hermes_homes import install_plugin
from fakes.managed_world import member_profile_config
from unit.test_manage import BOT, GUILD, OP, ROLE, roles, world  # noqa: F401  (fixture)

from dsp import manage
from dsp.managed import withdraw

GUILD2 = "200000000000000002"
ROLE2 = "300000000000000002"


def _two_servers(world):
    """GUILD in ``members`` (also the general member profile, the catch-all route's target), GUILD2 in its own
    ``members2``; both let in, both profiles carry the plugin's copy."""
    world.make_profile("members2", member_profile_config())
    for profile in ("members", "members2"):
        install_plugin(world.home(profile) / "plugins" / "ctx_discord_policy")
    manage.activate(BOT, GUILD, by=OP, member_role=ROLE, members_profile="members", root=world.root)
    manage.activate(BOT, GUILD2, by=OP, member_role=ROLE2, members_profile="members2", root=world.root)
    world.restart()
    manage.finish(BOT, GUILD, by=OP, root=world.root)
    manage.finish(BOT, GUILD2, by=OP, root=world.root)
    assert {ROLE, ROLE2} <= set(roles(world))


def test_only_the_servers_whose_members_run_in_the_lost_profile_are_withdrawn(world):
    _two_servers(world)
    (world.home("members") / "config.yaml").unlink()          # GUILD's profile and the catch-all route's target
    report = withdraw.run(world.root)
    assert [w.guild_id for w in report.withdrawn] == [GUILD]
    assert ROLE not in roles(world) and ROLE2 in roles(world), roles(world)


def test_a_profile_the_running_gateway_still_routes_members_to_withdraws_its_server(world):
    _two_servers(world)
    manage.set_profiles(BOT, GUILD, by=OP, members="members2", root=world.root)   # the gateway keeps the old route
    assert ROLE in roles(world)
    (world.home("members") / "config.yaml").unlink()
    report = withdraw.run(world.root)
    assert GUILD in [w.guild_id for w in report.withdrawn], report
    assert ROLE not in roles(world)


def test_a_nudge_wakes_the_timer_once_per_interval_and_nothing_without_one(world, monkeypatch):
    calls = []
    done = threading.Event()

    def counted(root=None, **_kw):
        calls.append(time.monotonic())
        done.set()
        return withdraw.WithdrawReport()

    monkeypatch.setattr(withdraw, "run", counted)
    withdraw.nudge(world.root, GUILD)                         # no timer: nothing
    time.sleep(0.1)
    assert calls == []
    withdraw.start(world.root, interval=30.0)
    try:
        withdraw.nudge(world.root, GUILD)
        assert done.wait(2.0), "a nudge did not wake the timer"
        done.clear()
        for _ in range(5):                                    # a burst of messages within the interval
            withdraw.nudge(world.root, GUILD)
        assert not done.wait(0.5), f"{len(calls)} checks for one burst"
    finally:
        withdraw.stop(world.root)
    assert len(calls) == 1
