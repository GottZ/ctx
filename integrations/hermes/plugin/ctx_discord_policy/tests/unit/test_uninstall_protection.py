"""``uninstall`` refuses to leave the bot more open than it is (beside ``test_red_dp33a_uninstall.py``): pairing.

Hermes lets in whoever its pairing approved, and whoever a direct message lets pair while its configuration does
not rule pairing out. ``uninstall`` counts approvals it finds, and counts new pairings as possible unless
``unauthorized_dm_behavior`` is ``ignore`` or ``decline`` (for Discord where it is set for Discord, else globally).
"""

from __future__ import annotations

import json
import os

import pytest
from unit.test_manage import BOT, OP, admitted, guild, world  # noqa: F401  (fixture)

from dsp import hermes_api, manage
from dsp.managed.apply import Refused

CATCH_ALL = "ctx_discord_policy:catch-all"


def _own(world) -> list:
    return [r["name"] for r in world.read("default").get("profile_routes") or []]


@pytest.fixture
def closed(world):
    """Only the operator is let in without a member role, and new pairings are ruled out globally."""
    cfg = world.read("default")
    cfg["discord"]["allowed_roles"] = []
    cfg["unauthorized_dm_behavior"] = "ignore"
    world.write("default", cfg)
    admitted(world)
    return world


def test_with_only_the_operator_let_in_and_pairing_ruled_out_uninstall_goes_through(closed):
    manage.uninstall(BOT, by=OP, root=closed.root)
    assert CATCH_ALL not in _own(closed) and guild(closed)["state"] == "unbound"


@pytest.mark.parametrize("there", [os.mkdir, os.mkfifo])
def test_approvals_that_cannot_be_read_count_as_somebody(closed, there):
    """Also where Python calls them no file: 3.14 does for whatever it may not look at. Red on 4.2.15. A pipe holds nobody up."""
    path = closed.root / "platforms" / "pairing" / "discord-approved.json"
    path.parent.mkdir(parents=True)
    there(path)
    with pytest.raises(Refused, match="pairing approvals .* cannot be read"):
        manage.uninstall(BOT, by=OP, root=closed.root)


def test_a_user_approved_by_pairing_keeps_uninstall_from_taking_the_catch_all_route(closed):
    approved = closed.root / "platforms" / "pairing" / "discord-approved.json"
    approved.parent.mkdir(parents=True)
    approved.write_text(json.dumps({"100000000000000077": {"approved_at": 1.0}}), encoding="utf-8")
    before = closed.text("default")
    with pytest.raises(Refused) as refused:
        manage.uninstall(BOT, by=OP, root=closed.root)
    assert any("catch-all route" in p and "pairing" in p for p in refused.value.problems), refused.value.problems
    assert closed.text("default") == before and guild(closed)["state"] == "active"


def test_pairing_set_for_discord_wins_over_the_global_setting(closed):
    cfg = closed.read("default")
    cfg["discord"]["unauthorized_dm_behavior"] = "pair"
    closed.write("default", cfg)
    with pytest.raises(Refused) as refused:
        manage.uninstall(BOT, by=OP, root=closed.root)
    assert any("pairing" in p for p in refused.value.problems), refused.value.problems


def test_a_dry_run_names_what_uninstall_would_open_and_writes_nothing(world):
    admitted(world)                              # the fixture's allowlist holds a role the plugin did not write
    before = world.text("default")
    report = manage.uninstall(BOT, by=OP, root=world.root, dry_run=True)
    assert any("catch-all route" in p for p in report.problems), report.problems
    assert any("admin list" in p for p in report.problems), report.problems
    assert world.text("default") == before and guild(world)["state"] == "active"
    assert any("profile_routes" in line for line in report.lines())            # the plan of the uninstall itself


def test_allow_all_users_opens_nothing_while_a_user_allowlist_is_left(closed):
    """Hermes reads allow-all (Discord's or the gateway's) only while no user and no role allowlist is set
    (``plugins/platforms/discord/adapter.py:_is_allowed_user``, the same on v0.23.2, v0.23.6 and main): with the
    operator on the user allowlist, an uninstall that takes the member roles out lets nobody else in."""
    cfg = closed.read("default")
    cfg["allow_all_users"] = True
    closed.write("default", cfg)
    manage.uninstall(BOT, by=OP, root=closed.root)
    assert CATCH_ALL not in _own(closed) and guild(closed)["state"] == "unbound"


def test_a_role_left_in_the_allowlist_keeps_allow_all_users_from_counting(closed):
    """A role the plugin does not manage is a role allowlist of its own: Hermes then ignores allow-all, and uninstall
    names the role's holders, not everyone."""
    cfg = closed.read("default")
    cfg["allow_all_users"] = True
    cfg["discord"].pop("allow_from")
    cfg["discord"]["allowed_roles"] = list(cfg["discord"]["allowed_roles"]) + ["999"]
    closed.write("default", cfg)
    report = manage.uninstall(BOT, by=OP, root=closed.root, dry_run=True)
    assert any("role" in p and "does not manage" in p for p in report.problems), report.problems
    assert not any("allow_all_users" in p for p in report.problems), report.problems


def test_an_allow_all_only_the_administrator_sets_counts(closed, monkeypatch):
    """Hermes lays the administrator's managed configuration over the file (``hermes_api.as_loaded``)."""
    cfg = closed.read("default")
    cfg["discord"].pop("allow_from")
    closed.write("default", cfg)
    assert not any("allow_all_users" in p for p in manage.uninstall(BOT, by=OP, root=closed.root, dry_run=True).problems)
    monkeypatch.setattr(hermes_api, "effective_config", lambda config, distinct=True: {**config, "allow_all_users": True})
    with pytest.raises(Refused) as refused:
        manage.uninstall(BOT, by=OP, root=closed.root)
    assert any("everyone: allow_all_users" in p for p in refused.value.problems), refused.value.problems


def test_allow_all_users_at_the_root_and_allowed_users_count(closed):
    """Hermes bridges a root (or gateway:) allow_all_users to GATEWAY_ALLOW_ALL_USERS when the gateway starts, and
    reads discord.allowed_users where allow_from is unset. Allow-all counts once no user or role allowlist is
    left."""
    cfg = closed.read("default")
    cfg["allow_all_users"] = True
    cfg["discord"].pop("allow_from")                       # no user allowlist left: allow-all lets everyone in
    closed.write("default", cfg)
    with pytest.raises(Refused) as refused:
        manage.uninstall(BOT, by=OP, root=closed.root)
    assert any("allow_all_users" in p for p in refused.value.problems), refused.value.problems
    del cfg["allow_all_users"]
    cfg["discord"]["allowed_users"] = ["100000000000000077"]
    closed.write("default", cfg)
    with pytest.raises(Refused) as refused:
        manage.uninstall(BOT, by=OP, root=closed.root)
    assert any("no operator" in p for p in refused.value.problems), refused.value.problems
