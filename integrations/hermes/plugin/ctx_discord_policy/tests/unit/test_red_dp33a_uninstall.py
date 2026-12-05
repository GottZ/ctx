"""DP-33a (red until the wave lands): ``uninstall`` does not open what the plugin's shared entries keep closed.

Today ``uninstall`` sets every server unbound and writes the default profile without the plugin's entries: the
catch-all route goes (everyone Hermes admits without a member role, users in ``discord.allow_from``, pairing,
allowed bots, "allow all", then runs in the default profile after the next restart), the admin lists go
back (an empty admin list turns Hermes' command gating off, ``gateway/slash_access.py``), and the bot-wide
``discord.history_backfill: false`` is given back (members' turns get the channel's recent messages again).
Contract: ``manage.uninstall(bot_id, *, by, root=None, dry_run=False, force=False)`` refuses
(``Refused``, before the store or Hermes' configuration is written) while (a) Hermes can admit someone without a
member role and the catch-all route would go (a problem naming the "catch-all route"; pairing counts as possible
where its approvals cannot be read), or (b) an admin list would be empty while someone besides the operators can be
admitted (a problem naming the "admin list"). In this phase ``gateway.require_profile_route`` does not count.
``force`` (CLI ``uninstall --yes``) goes ahead and says what follows. The bot-wide backfill switch is handed over
(it stays in the file, the ledger no longer claims it), with or without ``force``.
"""

from __future__ import annotations

import argparse

import pytest
from unit.test_manage import BOT, GUILD, OP, admitted, guild, world  # noqa: F401  (fixture)

from dsp import cli, hermes_api, manage
from dsp.managed import ledger
from dsp.managed.apply import Refused

pytestmark = pytest.mark.red("DP-33a")
STRANGER = "100000000000000009"
CATCH_ALL = "ctx_discord_policy:catch-all"


def _own(world) -> list:
    return [r["name"] for r in world.read("default").get("profile_routes") or []]


def _allow(world, *users, require_route=False):
    cfg = world.read("default")
    cfg["discord"]["allow_from"] = list(cfg["discord"].get("allow_from") or []) + list(users)
    if require_route:
        cfg.setdefault("gateway", {})["require_profile_route"] = ["discord"]
    world.write("default", cfg)


@pytest.mark.parametrize("require_route", [False, True])
def test_uninstall_refuses_while_someone_without_a_member_role_would_lose_the_catch_all_route(world, require_route):
    admitted(world)
    _allow(world, STRANGER, require_route=require_route)
    before = world.text("default")
    with pytest.raises(Refused) as refused:
        manage.uninstall(BOT, by=OP, root=world.root)
    assert any("catch-all route" in p for p in refused.value.problems), refused.value.problems
    # negative: nothing was written, neither Hermes' configuration nor the store
    assert world.text("default") == before and CATCH_ALL in _own(world)
    assert guild(world)["state"] == "active"


def test_uninstall_refuses_to_leave_an_admin_list_empty_while_others_can_be_admitted(world):
    admitted(world)                              # the fixture's allowlist holds a role the plugin did not write
    with pytest.raises(Refused) as refused:
        manage.uninstall(BOT, by=OP, root=world.root)
    assert any("admin list" in p for p in refused.value.problems), refused.value.problems
    assert world.read("default")["discord"]["allow_admin_from"] == [OP]


def test_forced_uninstall_hands_the_bot_wide_backfill_switch_over_and_the_cli_forces_with_yes(world, monkeypatch):
    admitted(world)
    _allow(world, STRANGER)
    manage.uninstall(BOT, by=OP, root=world.root, force=True)
    discord = world.read("default").get("discord") or {}
    assert discord.get("history_backfill") is False, "uninstall gave the bot-wide history backfill switch back"
    led = ledger.load(hermes_api.plugin_data_dir(world.root))
    claimed = ((led.get("files") or {}).get("default") or {}).get("scalars") or {}
    assert "discord.history_backfill" not in claimed, claimed       # handed over: no longer the plugin's
    # negative: forced, the plugin's own routes are gone as asked
    assert not [n for n in _own(world) if n.startswith("ctx_discord_policy:")]
    # the CLI's --yes is the force
    seen = {}
    monkeypatch.setattr(manage, "uninstall", lambda bot_id, **kw: seen.update(kw) or manage.Report())
    monkeypatch.setattr(cli, "_bot", lambda args: BOT)
    monkeypatch.setattr(cli, "_after_write", lambda report, bot_id: [])
    parser = argparse.ArgumentParser()
    cli.setup(parser)
    assert cli.handler(parser.parse_args(["uninstall", "--yes"])) == 0
    assert seen.get("force") is True, seen
