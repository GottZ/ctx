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


def _armed_one(world):
    install_plugin(world.home("members") / "plugins" / "ctx_discord_policy")
    manage.activate(BOT, GUILD, by=OP, member_role=ROLE, members_profile="members", root=world.root)
    world.restart()
    manage.finish(BOT, GUILD, by=OP, root=world.root)
    assert ROLE in roles(world)


def test_the_last_member_role_is_not_taken_out_where_hermes_would_then_let_everyone_in(world):
    """Without a user and a role allowlist Hermes lets everyone in by allow_all_users (or allowed channels): taking
    the only role out would open the bot to everyone, in the profile that lost the plugin. Nothing is written."""
    cfg = world.read("default")
    cfg["discord"] = {"allowed_roles": []}
    cfg["allow_all_users"] = True
    world.write("default", cfg)
    _armed_one(world)
    (world.home("members") / "config.yaml").unlink()
    before = world.text("default")
    report = withdraw.run(world.root)
    assert report.withdrawn == [] and "allow_all_users" in report.skipped.get(GUILD, ""), report
    assert world.text("default") == before
    from dsp.managed import ledger

    assert GUILD in ledger.let_in(ledger.load(manage.hermes_api.plugin_data_dir(world.root)))   # checked again
    cfg = world.read("default")
    cfg["discord"]["allow_from"] = [OP]                           # a user allowlist: the role can go
    world.write("default", cfg)
    assert [w.guild_id for w in withdraw.run(world.root).withdrawn] == [GUILD] and ROLE not in roles(world)


def test_a_server_whose_member_role_the_store_cannot_name_is_left_and_checked_again(world):
    _armed_one(world)
    (world.home("members") / "config.yaml").unlink()
    manage.store_path(world.root).write_text("{", encoding="utf-8")            # the policy store is damaged
    report = withdraw.run(world.root)
    assert report.withdrawn == [] and GUILD in report.skipped and ROLE in roles(world), report
    from dsp.managed import ledger

    assert GUILD in ledger.let_in(ledger.load(manage.hermes_api.plugin_data_dir(world.root)))


def test_another_bots_stale_server_entry_withdraws_nothing(world):
    from dsp.store import ops

    _armed_one(world)
    other = "400000000000000002"
    store = manage.store(world.root)
    ops.activate(store, other, GUILD, by=OP)
    ops.set_profiles(store, other, GUILD, members="gone", by=OP)                 # a profile that does not exist
    ops.set_state(store, other, GUILD, "unbound", by=OP)
    assert withdraw.run(world.root).withdrawn == [] and ROLE in roles(world)


def test_a_check_of_the_plugins_copy_that_fails_counts_as_lost(world, monkeypatch):
    from dsp.managed import restricted

    _armed_one(world)

    def broken(home, config):
        raise OSError("unreadable folder")

    monkeypatch.setattr(restricted, "second_line_problems", broken)
    assert "could not be completed" in (withdraw.lost_second_line("members", world.root) or "")


def test_one_message_stays_within_discords_limit_and_counts_the_rest():
    report = withdraw.WithdrawReport(withdrawn=[withdraw.Withdrawal(str(200000000000000000 + i), "members",
                                                                    "its config.yaml is missing", ("3",), ())
                                                for i in range(100)])
    text = withdraw.notice(report)
    assert len(text) <= withdraw.NOTICE_LIMIT and "more" in text and "apply" in text, len(text)


def test_a_setting_turned_off_while_the_check_waits_for_the_lock_takes_nobody_out(world, monkeypatch):
    """The check looks without the configuration lock first; the settings page writes the setting under that lock.
    A write that turns the setting off while the check waits for the lock is the last word: nothing is taken out."""
    from dsp.managed import apply as apply_mod
    from dsp.managed import ledger

    _armed_one(world)
    (world.home("members") / "config.yaml").unlink()
    real = apply_mod.configuration_lock

    def lock_after_the_settings_write(root=None):
        cfg = world.read("default")
        cfg["plugins"]["entries"]["ctx_discord_policy"]["settings"][withdraw.SETTING] = False
        world.write("default", cfg)                      # the settings page's write, done while the check waited
        return real(root)

    monkeypatch.setattr(apply_mod, "configuration_lock", lock_after_the_settings_write)
    report = withdraw.run(world.root)
    assert report.withdrawn == [] and ROLE in roles(world), report
    assert GUILD in ledger.let_in(ledger.load(manage.hermes_api.plugin_data_dir(world.root)))
