"""What ``status`` says about the withdrawal (DP-05) after a plugin update.

Hermes reloads an updated plugin's hooks at once but wires the bot's platform handler once per connection: the
timer of ``dsp.managed.withdraw`` that runs in the gateway stays the one of the version the gateway started with,
until it restarts, and a timer of an older version stays silent once the new version's apply has run
(``ledger.armed`` asks for the version). ``status`` says "on" only when the running gateway runs this version's
check, and "after the next gateway restart" otherwise. The test process plays the gateway: the timer's check
(``withdraw._check``) runs here, and the world's running gateway is this process."""

from __future__ import annotations

import os

import dsp
from unit.test_manage import BOT, GUILD, OP, ROLE, activate, roles, world  # noqa: F401  (fixture)

from dsp import cli, manage
from dsp.managed import withdraw


def _state(world) -> str:
    return cli._withdrawal_lines(world.root)[0]


def _let_in(world):
    activate(world)
    world.restart()
    manage.finish(BOT, GUILD, by=OP, root=world.root)     # an apply of this version: armed
    assert ROLE in roles(world)
    world.pid = os.getpid()                                # the running gateway is this process


def test_status_says_on_only_while_the_running_gateway_runs_this_versions_check(world, monkeypatch):
    _let_in(world)
    with monkeypatch.context() as old:
        old.setattr(dsp, "__version__", "4.1.9")             # the gateway still runs the version before the update
        withdraw._check(world.root)
    state = _state(world)
    assert "after the next gateway restart" in state and "checks every" not in state, state
    withdraw._check(world.root)                            # the gateway restarted with this version
    state = _state(world)
    assert "checks every" in state and "restart" not in state, state


def test_status_says_after_the_next_restart_when_another_gateway_process_runs(world):
    _let_in(world)
    withdraw._check(world.root)
    assert "checks every" in _state(world)
    world.restart()                                        # a new gateway process has not run the check yet
    state = _state(world)
    assert "after the next gateway restart" in state and "checks every" not in state, state


def test_a_gateway_process_that_reuses_the_pid_has_not_run_the_check(world):
    _let_in(world)
    withdraw._check(world.root)
    world.started_at = world.tick(60.0)                    # same pid, another process start
    state = _state(world)
    assert "after the next gateway restart" in state, state


def test_another_gateway_process_started_at_the_same_moment_has_not_run_the_check(world):
    _let_in(world)
    withdraw._check(world.root)
    world.pid = os.getpid() + 1                            # another process, same start time
    state = _state(world)
    assert "after the next gateway restart" in state, state


def test_status_before_the_first_apply_of_this_version_names_both_steps(world, monkeypatch):
    _let_in(world)
    monkeypatch.setattr(cli, "__version__", "9.9.9")       # a CLI of a newer version, nothing of it applied or run
    state = _state(world)
    assert "next apply of this version" in state and "restart" in state, state


def test_the_gateway_log_says_once_that_the_check_stands_still_after_an_update_without_an_apply(world, monkeypatch,
                                                                                                caplog):
    """After an update of the plugin and a restart without an apply, the ledger still names the version before
    (``armed_after``): the timer checks nothing (``ledger.armed``). The gateway's log says so once per process and
    home, not once per check (every 30 seconds), and again only after the check acted in between; nothing is said
    where no server is let in, or once an apply of the running version has completed (red before: the timer was
    silent)."""
    import logging

    monkeypatch.setattr(withdraw, "_IDLE_TOLD", set(), raising=False)
    caplog.set_level(logging.WARNING, logger="ctx_discord_policy")

    def told() -> list[str]:
        return [r.getMessage() for r in caplog.records if "are not taken out when their member profile" in r.getMessage()]

    with monkeypatch.context() as updated:
        updated.setattr(dsp, "__version__", "9.9.9")
        withdraw._check(world.root)                        # nothing let in yet: nothing to check, nothing said
    assert told() == []
    _let_in(world)
    with monkeypatch.context() as updated:
        updated.setattr(dsp, "__version__", "9.9.9")       # the updated plugin runs; its apply has not run
        for _ in range(3):
            withdraw._check(world.root)
    assert len(told()) == 1 and "no apply of version 9.9.9" in told()[0] and "after every update" in told()[0], told()
    withdraw._check(world.root)                            # the running version's apply has completed: it acts
    assert len(told()) == 1, told()
    with monkeypatch.context() as updated:
        updated.setattr(dsp, "__version__", "9.9.10")      # the next update without an apply: said again, once
        withdraw._check(world.root)
        withdraw._check(world.root)
    assert len(told()) == 2 and "9.9.10" in told()[1], told()
