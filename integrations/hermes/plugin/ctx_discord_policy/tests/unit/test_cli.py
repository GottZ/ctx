"""``hermes ctx-discord-policy``: the operator's actions on the host, end to end on files (no Hermes).

Hermes' reader/writer and the running gateway are stood in by ``tests/fakes/managed_world.py``; reading the
result back through Hermes' loader is covered in the contract suite.
"""

from __future__ import annotations

import argparse
import json
import os
import time

import pytest
from fakes.managed_world import World, member_profile_config

from dsp import cli, config, hermes_api, manage
from dsp.managed import effective

OP, GUILD, ROLE, BOT = "100000000000000001", "200000000000000001", "300000000000000001", "400000000000000001"


@pytest.fixture
def world(tmp_path, monkeypatch):
    w = World(root=tmp_path / "root")
    w.root.mkdir()
    w.write("default", {"plugins": {"entries": {"ctx_discord_policy": {"settings": {"operators": [OP]}}}},
                        "discord": {"allow_from": [OP]}})
    w.make_profile("members", member_profile_config())
    w.install(monkeypatch, hermes_api)
    monkeypatch.setattr(config, "_reader", None)
    monkeypatch.setattr(effective, "problems", lambda desired, admitted, root: [])
    manage.record_bot(BOT, w.root)
    return w


def run(*argv: str) -> int:
    parser = argparse.ArgumentParser()
    cli.setup(parser)
    return cli.handler(parser.parse_args(list(argv)))


def test_activate_then_finish_after_a_restart(world, capsys):
    assert run("activate", GUILD, "--role", "everyone", "--members-profile", "members") == 0
    out = capsys.readouterr().out
    assert "members are not let in" in out and "restart the gateway" in out
    # what only a restart renews (executed: tests/contract/test_member_profile.py, a member session across the upgrade)
    assert "keeps the system prompt it was built with" in out and "refresh-prompts` does not take" in out
    snap = manage.store(world.root).read()
    assert snap.guild(BOT, GUILD)["state"] == "pending"
    assert snap.guild(BOT, GUILD)["admission"]["member_role"] == GUILD           # everyone = the server's id
    assert snap.data["bots"][BOT]["general_profile"] == "members"
    assert run("finish", GUILD) == 0
    assert "members are not let in" in capsys.readouterr().out                    # same gateway: not yet
    world.restart()
    assert run("finish", GUILD) == 0
    assert f"server {GUILD}: members are let in" in capsys.readouterr().out
    assert GUILD in world.read("default")["discord"]["allowed_roles"]


def test_pause_and_deactivate(world, capsys):
    run("activate", GUILD, "--role", ROLE, "--members-profile", "members")
    world.restart()
    run("finish", GUILD)
    run("pause", GUILD)
    assert "allowed_roles" not in world.read("default")["discord"]
    run("resume", GUILD)
    assert ROLE in world.read("default")["discord"]["allowed_roles"]
    run("deactivate", GUILD, "--purge")
    assert "profile_routes" not in world.read("default")
    assert manage.store(world.root).read().guild(BOT, GUILD) is None


def test_activate_dry_run_plans_the_server_it_would_record_and_writes_nothing(world, capsys):
    store_path = manage.store_path(world.root)
    before = world.text("default")
    assert run("activate", GUILD, "--role", ROLE, "--members-profile", "members", "--dry-run") == 0
    out = capsys.readouterr().out
    # the catch-all route takes the server's members to the general member profile: no route of the server's own
    assert "ctx_discord_policy:catch-all" in out and f"ctx_discord_policy:server:{GUILD}:members" not in out
    assert f"server {GUILD}: members are not let in: waiting for an operator to finish" in out
    assert not store_path.exists() or manage.store(world.root).read().guild(BOT, GUILD) is None
    assert world.text("default") == before
    run("activate", GUILD, "--role", ROLE, "--members-profile", "members")
    capsys.readouterr()
    after = world.text("default")
    assert run("activate", GUILD, "--dry-run") == 0                          # already recorded: nothing to do
    assert "no change to Hermes' configuration" in capsys.readouterr().out and world.text("default") == after


def test_plan_writes_nothing(world, capsys):
    run("activate", GUILD, "--role", ROLE, "--members-profile", "members", "--dry-run")
    assert manage.store(world.root).read().guild(BOT, GUILD) is None
    before = world.text("default")
    assert run("plan") == 0
    assert world.text("default") == before


def test_a_refusal_writes_nothing_and_exits_non_zero(world, capsys):
    world.make_profile("wide", member_profile_config(memory={"provider": "honcho"}))
    before = world.text("default")
    assert run("activate", GUILD, "--role", ROLE, "--members-profile", "wide") == 1
    assert "memory.provider" in capsys.readouterr().err
    assert world.text("default") == before


def test_status_reports_servers_profiles_and_the_gateway(world, capsys):
    run("activate", GUILD, "--role", ROLE, "--members-profile", "members")
    capsys.readouterr()
    assert run("status") == 0
    out = capsys.readouterr().out
    assert f"server {GUILD}: pending" in out and "member profile members: ok" in out
    assert "gateway: pid" in out and "Hermes capabilities:" in out


def test_check_profile(world, capsys):
    assert run("check-profile", "members") == 0
    assert run("check-profile", "default") == 1
    assert "opened to the agent" not in capsys.readouterr().out


@pytest.mark.parametrize("content, says", [
    ('{"connections": [{"id": "box-1", "host": "h", "kind": "ssh", "agentExec": true}]}', "1 machine is opened"),
    ('{"connections": [{"id": "a", "agentExec": true}, {"id": "b", "agentExec": true}]}', "2 machines are opened"),
    ("{", "cannot be read")])
def test_check_profile_names_a_machine_opened_to_the_agent_and_passes(world, capsys, content, says):
    (world.root / "gateway-connections.json").write_text(content, encoding="utf-8")
    assert run("check-profile", "members") == 0
    out = capsys.readouterr().out
    assert says in out and "members: passes" in out and "box-1" not in out


def test_migrate_dry_run_reports_and_writes_nothing(world, capsys):
    v1 = {"schema": 1, "audit": [], "bots": {BOT: {"guilds": {GUILD: {
        "state": "active", "rev": 3, "bound_by": "cli", "bound_at": None,
        "identity": {"bot_name": "", "wake_names": [], "greetings": ["hey"], "reaction_emoji": None},
        "conversation": {"ambient_channels": [], "excluded_channels": [], "language": "the language of the message"},
        "prompts": {"guild": "", "guild_in_operator_lane": False, "history": [], "template_overrides": {}},
        "progress": {"grouping": "default"},
        "worklog": {"channel": "900000000000000777", "archive_minutes": 1440, "final_to_origin": True},
        "lanes": {"channel_history": {"enabled": True, "max_limit": 100}, "permalink_hydration": True,
                  "skills": [], "knowledge": []},
        "operator_lane": {"channel_hydration": True}, "managers": {"mode": "discord_admins", "role_ids": []},
        "audit_channel": None, "updated_by": None, "updated_at": None,
        "routing": {"profile": "members", "set_by": "op", "set_at": None},
        "models": {"public": None, "operator": None, "public_choices": [], "manager_pick": None,
                   "on_unavailable": "profile"}}}}}}
    path = manage.store_path(world.root)
    path.write_text(json.dumps(v1), encoding="utf-8")
    cfg = world.read("default")
    cfg["profile_routes"] = [{"name": f"ctx_discord_policy:{BOT}:{GUILD}", "platform": "discord",
                              "guild_id": GUILD, "profile": "members"}]
    world.write("default", cfg)
    before = (world.text("default"), path.read_text(encoding="utf-8"))
    past = time.time() - 60
    os.utime(path, (past, past))                     # old enough for the store's snapshot to be cached and shared
    assert run("migrate", "--dry-run", "--members-profile", "members", "--role", "everyone") in (0, 1)
    out = capsys.readouterr().out
    assert "worklog thread" in out and "active becomes pending" in out
    assert f"the 3.x route ctx_discord_policy:{BOT}:{GUILD}" in out
    assert (world.text("default"), path.read_text(encoding="utf-8")) == before
    # the plan's edits stay off the snapshot every other reader of this process shares (manage.store)
    bot = manage.store(world.root).read().data["bots"][BOT]
    assert "general_profile" not in bot and bot["guilds"][GUILD]["admission"] == {"member_role": None}


def test_import_keeps_state_role_and_profiles(world, tmp_path, capsys):
    run("activate", GUILD, "--role", ROLE, "--members-profile", "members")
    payload = manage.store(world.root).read().guild(BOT, GUILD)
    payload = dict(payload, state="active", admission={"member_role": "999999999999999999"},
                   profiles={"members": "other", "operators": "x", "set_by": None, "set_at": None})
    payload["prompts"] = dict(payload["prompts"], guild="Be kind.")
    file = tmp_path / "export.json"
    file.write_text(json.dumps(payload), encoding="utf-8")
    assert run("import", str(file), "--guild", GUILD) == 0
    guild = manage.store(world.root).read().guild(BOT, GUILD)
    assert guild["prompts"]["guild"] == "Be kind."
    assert guild["state"] == "pending" and guild["admission"]["member_role"] == ROLE
    assert guild["profiles"]["members"] == "members"


def test_migrate_with_a_members_profile_writes_4_0_routes_in_one_step(world, capsys):
    v1 = {"schema": 1, "audit": [], "bots": {BOT: {"guilds": {GUILD: {
        "state": "active", "rev": 3, "bound_by": "cli", "bound_at": None,
        "identity": {"bot_name": "", "wake_names": [], "greetings": ["hey"], "reaction_emoji": None},
        "conversation": {"ambient_channels": [], "excluded_channels": [], "language": "English"},
        "prompts": {"guild": "", "guild_in_operator_lane": False, "history": [], "template_overrides": {}},
        "progress": {"grouping": "default"},
        "worklog": {"channel": None, "archive_minutes": 1440, "final_to_origin": True},
        "lanes": {"channel_history": {"enabled": True, "max_limit": 100}, "permalink_hydration": True,
                  "skills": [], "knowledge": []},
        "operator_lane": {"channel_hydration": True}, "managers": {"mode": "discord_admins", "role_ids": []},
        "audit_channel": None, "updated_by": None, "updated_at": None,
        "routing": {"profile": "owner", "set_by": "op", "set_at": None},
        "models": {"public": None, "operator": None, "public_choices": [], "manager_pick": None,
                   "on_unavailable": "profile"}}}}}}
    world.make_profile("owner", {"model": {"default": "m"}})
    manage.store_path(world.root).write_text(json.dumps(v1), encoding="utf-8")
    cfg = world.read("default")
    cfg["profile_routes"] = [{"name": f"ctx_discord_policy:{BOT}:{GUILD}", "platform": "discord",
                              "guild_id": GUILD, "profile": "owner"}]
    world.write("default", cfg)
    assert run("migrate", "--members-profile", "members", "--role", "everyone") == 0
    routes = {r["name"]: r for r in world.read("default")["profile_routes"]}
    assert f"ctx_discord_policy:{BOT}:{GUILD}" not in routes                       # the 3.x route is gone
    assert routes["ctx_discord_policy:catch-all"]["profile"] == "members"            # takes the server's members
    assert f"ctx_discord_policy:server:{GUILD}:members" not in routes
    assert routes[f"ctx_discord_policy:server:{GUILD}:operator:{OP}"]["profile"] == "owner"
    guild = manage.store(world.root).read().guild(BOT, GUILD)
    assert guild["state"] == "pending" and guild["admission"]["member_role"] == GUILD
    assert list(manage.store_path(world.root).parent.glob("policy.json.bak-1-*"))
    assert "allowed_roles" not in world.read("default").get("discord", {})           # members after a restart


@pytest.mark.parametrize("flags", [(), ("--members-profile", "members", "--role", "everyone")])
def test_migrate_replaces_the_3x_route_while_the_allowlist_holds_entries_the_plugin_did_not_write(world, capsys,
                                                                                                    flags):
    """Migrating from 3.x, the ledger is empty and the allowlist holds a role 4.0 did not write: the 3.x route is
    not one of 4.0's routes the ledger lost (those stay while such an entry is there), so it is replaced (with
    4.0's routes when a member profile is chosen) or taken out."""
    v1 = {"schema": 1, "audit": [], "bots": {BOT: {"guilds": {GUILD: {
        "state": "active", "rev": 3, "bound_by": "cli", "bound_at": None,
        "identity": {"bot_name": "", "wake_names": [], "greetings": [], "reaction_emoji": None},
        "conversation": {"ambient_channels": [], "excluded_channels": [], "language": "English"},
        "prompts": {"guild": "", "guild_in_operator_lane": False, "history": [], "template_overrides": {}},
        "progress": {"grouping": "default"},
        "worklog": {"channel": None, "archive_minutes": 1440, "final_to_origin": True},
        "lanes": {"channel_history": {"enabled": True, "max_limit": 100}, "permalink_hydration": True,
                  "skills": [], "knowledge": []},
        "operator_lane": {"channel_hydration": True}, "managers": {"mode": "discord_admins", "role_ids": []},
        "audit_channel": None, "updated_by": None, "updated_at": None,
        "routing": {"profile": "owner", "set_by": "op", "set_at": None},
        "models": {"public": None, "operator": None, "public_choices": [], "manager_pick": None,
                   "on_unavailable": "profile"}}}}}}
    world.make_profile("owner", {"model": {"default": "m"}})
    manage.store_path(world.root).write_text(json.dumps(v1), encoding="utf-8")
    cfg = world.read("default")
    cfg["discord"]["allowed_roles"] = [ROLE]
    cfg["profile_routes"] = [{"name": f"ctx_discord_policy:{BOT}:{GUILD}", "platform": "discord",
                              "guild_id": GUILD, "profile": "owner"}]
    world.write("default", cfg)
    assert run("migrate", *flags) == 0
    out = capsys.readouterr().out
    routes = [r["name"] for r in world.read("default").get("profile_routes") or []]
    assert f"ctx_discord_policy:{BOT}:{GUILD}" not in routes and "managed.json" not in out, (routes, out)
    if flags:
        assert "ctx_discord_policy:catch-all" in routes                         # takes the server's members
    else:
        assert routes == []
    assert world.read("default")["discord"]["allowed_roles"] == [ROLE]
