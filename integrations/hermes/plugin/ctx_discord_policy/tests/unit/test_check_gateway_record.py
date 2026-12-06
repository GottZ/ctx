"""The member-profile check's cache and the running gateway's record (``gateway_state.json``, DP-08).

The check reads the running gateway through ``manage.serves_members`` (``liveness.gateway_start``: Hermes' liveness
reader and its record), so its cache signature carries the record. Hermes rewrites that file whenever a turn starts
or ends (``active_agents``, ``active_work``) and on every housekeeping tick (``updated_at``): a signature of the file
itself made almost every member's message and turn run the full check in a gateway with traffic. The signature
carries the fields the check reads instead; a record that is missing or cannot be read is signed by the file, as
before; ``CHECK_TTL`` stays the upper bound."""

from __future__ import annotations

import json
import os

import pytest
from unit.test_manage import BOT, GUILD, OP, activate, world  # noqa: F401  (fixture)

from dsp import manage
from dsp.policy import hooks

RECORD = {"kind": "hermes-gateway", "pid": 4242, "argv": ["hermes", "gateway", "run"], "start_time": 1765000000.5,
          "hermes_home": "/srv/hermes", "gateway_state": "running", "exit_reason": None, "restart_requested": False,
          "active_agents": 0, "active_work": [], "served_profiles": ["default", "members"], "parked_profiles": {},
          "multiplex_standalone_reason": None, "updated_at": "2026-12-06T05:00:00+00:00",
          "platforms": {"discord": {"state": "connected", "updated_at": "2026-12-06T05:00:00+00:00"}}}


def _write(root, text: str) -> None:
    """Replace the record the way Hermes' writer does (a new file moved over the old one)."""
    tmp = root / "gateway_state.json.tmp"
    tmp.write_text(text, encoding="utf-8")
    os.replace(tmp, root / "gateway_state.json")


def _record(root, **changes) -> None:
    _write(root, json.dumps({**RECORD, **changes}, indent=2))


@pytest.fixture
def checks(world, monkeypatch):
    """A member profile let in; every full check counted."""
    activate(world)
    world.restart()
    manage.finish(BOT, GUILD, by=OP, root=world.root)
    _record(world.root)
    calls: list[str] = []
    real = manage.check_member_profile

    def counted(name, root=None, *args, **kwargs):
        calls.append(name)
        return real(name, root, *args, **kwargs)

    monkeypatch.setattr(manage, "check_member_profile", counted)
    hooks._CHECKS.clear()
    assert hooks.member_profile_ok("members", world.root)
    assert calls == ["members"]
    return calls


def test_hermes_rewriting_its_record_at_a_turn_boundary_runs_no_full_check(world, checks):
    for active, stamp in ((1, "05:00:01"), (0, "05:00:09"), (2, "05:01:00")):
        _record(world.root, active_agents=active, active_work=[f"s{i}" for i in range(active)],
                updated_at=f"2026-12-06T{stamp}+00:00",
                platforms={"discord": {"state": "connected", "updated_at": f"2026-12-06T{stamp}+00:00"}})
        assert hooks.member_profile_ok("members", world.root)
    assert checks == ["members"], "a turn boundary of Hermes ran the full check again"


@pytest.mark.parametrize("field, value", [
    ("kind", "hermes-other"), ("pid", 4243), ("argv", ["hermes", "-p", "x", "gateway", "run"]),
    ("start_time", 1765000999.25), ("gateway_state", "stopped"), ("hermes_home", "/srv/other"),
    ("served_profiles", ["default"]), ("multiplex_standalone_reason", "single servable profile"),
])
def test_a_field_the_check_reads_changes_and_the_next_call_checks_again(world, checks, field, value):
    _record(world.root, **{field: value})
    hooks.member_profile_ok("members", world.root)
    assert checks == ["members", "members"], f"{field} changed and the cached result was kept"


def test_a_record_that_is_missing_or_cannot_be_read_is_signed_by_the_file_as_before(world, checks):
    (world.root / "gateway_state.json").unlink()
    hooks.member_profile_ok("members", world.root)
    assert len(checks) == 2                                    # the record went away: checked again
    hooks.member_profile_ok("members", world.root)
    assert len(checks) == 2                                    # still missing: the result is reused (as before)
    _write(world.root, "{")
    hooks.member_profile_ok("members", world.root)
    assert len(checks) == 3
    _write(world.root, "{")                                    # unreadable, rewritten: the file decides, as before
    hooks.member_profile_ok("members", world.root)
    assert len(checks) == 4
    _write(world.root, json.dumps(["not", "a", "record"]))     # no JSON object: the file decides too
    hooks.member_profile_ok("members", world.root)
    assert len(checks) == 5


def test_a_new_pid_file_of_the_gateway_is_checked_again(world, checks):
    (world.root / "gateway.pid").write_text("4243", encoding="utf-8")
    hooks.member_profile_ok("members", world.root)
    assert len(checks) == 2


def test_check_ttl_stays_the_upper_bound(world, checks, monkeypatch):
    monkeypatch.setattr(hooks, "CHECK_TTL", 0.0)
    hooks.member_profile_ok("members", world.root)
    assert len(checks) == 2, "a result outlived CHECK_TTL"
