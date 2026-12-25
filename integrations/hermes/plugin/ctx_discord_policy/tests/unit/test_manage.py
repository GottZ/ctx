"""``dsp.manage``, the one door for operator actions, on files (no Hermes).

* :func:`dsp.manage.set_channels` and :func:`dsp.manage.preview`, which ``/policy`` uses instead of writing the
  store and running the configuration manager itself;
* no open intermediate state: the store is the operator's declared intent and Hermes' configuration is derived
  from it, store first. When writing the configuration fails, the error reaches the caller, the store keeps
  the intent, members are let in only once their route is written, read back and in force in the running
  gateway, and the next successful run takes members out that the intent no longer lets in.

Hermes' reader/writer and the running gateway are stood in by ``tests/fakes/managed_world.py`` (``fail_write``
makes writing a profile's ``config.yaml`` fail; ``restart`` starts a new gateway process).
"""

from __future__ import annotations

import ast
import asyncio
from pathlib import Path

import pytest
from fakes.managed_world import World, member_profile_config

from dsp import config, hermes_api, manage
from dsp.managed import effective
from dsp.managed.apply import Refused
from dsp.store.file import ConflictError

OP = "100000000000000001"
GUILD = "200000000000000001"
ROLE = "300000000000000001"
ROLE2 = "300000000000000002"
BOT = "400000000000000001"
CHAN = "500000000000000001"
QUIET = "500000000000000002"
PLUGIN_DIR = Path(__file__).resolve().parents[2]


@pytest.fixture
def world(tmp_path, monkeypatch):
    w = World(root=tmp_path / "root")
    w.root.mkdir()
    w.write("default", {"plugins": {"entries": {"ctx_discord_policy": {"settings": {"operators": [OP]}}}},
                        "discord": {"allow_from": [OP], "allowed_roles": ["999"]}})
    w.make_profile("members", member_profile_config())
    w.install(monkeypatch, hermes_api)
    monkeypatch.setattr(config, "_reader", None)
    monkeypatch.setattr(effective, "problems", lambda desired, admitted, root: [])
    return w


def roles(world) -> list:
    return list((world.read("default").get("discord") or {}).get("allowed_roles") or [])


def free(world) -> list:
    return list((world.read("default").get("discord") or {}).get("free_response_channels") or [])


def guild(world) -> dict:
    return manage.store(world.root).read().guild(BOT, GUILD)


def rev(world) -> int:
    return guild(world)["rev"]


def activate(world, **kw):
    return manage.activate(BOT, GUILD, by=OP, member_role=ROLE, members_profile="members", root=world.root, **kw)


def admitted(world):
    """A server whose members are let in: activated, the gateway restarted, finished."""
    activate(world)
    world.restart()
    report = manage.finish(BOT, GUILD, by=OP, root=world.root)
    assert report.admitted == [GUILD] and ROLE in roles(world)
    return report


# ── set_channels ─────────────────────────────────────────────────────────────────────────────────────


def test_set_channels_records_both_lists_and_writes_them_into_hermes_configuration(world):
    admitted(world)
    report = manage.set_channels(BOT, GUILD, by=OP, conversation=[CHAN], excluded=[QUIET], root=world.root,
                                 expected_rev=rev(world), via="discord")
    conversation = guild(world)["conversation"]
    assert conversation["ambient_channels"] == [CHAN] and conversation["excluded_channels"] == [QUIET]
    assert free(world) == [CHAN] and world.read("default")["discord"]["ignored_channels"] == [QUIET]
    assert report.admitted == [GUILD]
    audit = manage.store(world.root).read().data["audit"]
    assert {e.get("via") for e in audit[-2:]} == {"discord"}


def test_set_channels_leaves_a_list_it_is_not_given_and_needs_one(world):
    admitted(world)
    manage.set_channels(BOT, GUILD, by=OP, conversation=[CHAN], excluded=[QUIET], root=world.root)
    manage.set_channels(BOT, GUILD, by=OP, conversation=[], root=world.root, expected_rev=rev(world))
    assert guild(world)["conversation"]["excluded_channels"] == [QUIET] and free(world) == []
    with pytest.raises(ValueError):
        manage.set_channels(BOT, GUILD, by=OP, root=world.root)


def test_set_channels_with_a_stale_revision_changes_neither_the_store_nor_the_configuration(world):
    admitted(world)
    stale = rev(world)
    manage.set_channels(BOT, GUILD, by=OP, excluded=[QUIET], root=world.root, expected_rev=stale)
    before_store, before_config = guild(world), world.text("default")
    with pytest.raises(ConflictError):
        manage.set_channels(BOT, GUILD, by=OP, conversation=[CHAN], root=world.root, expected_rev=stale)
    assert guild(world) == before_store and world.text("default") == before_config


# ── preview ──────────────────────────────────────────────────────────────────────────────────────────


def _set_conversation(data):
    data["bots"][BOT]["guilds"][GUILD]["conversation"]["ambient_channels"] = [CHAN]


def test_preview_says_what_the_action_writes_and_writes_nothing(world):
    admitted(world)
    store_bytes, config_bytes = manage.store_path(world.root).read_bytes(), world.text("default")
    preview = manage.preview(BOT, _set_conversation, root=world.root)
    assert preview.dry_run and preview.lines()
    assert manage.store_path(world.root).read_bytes() == store_bytes and world.text("default") == config_bytes
    done = manage.set_channels(BOT, GUILD, by=OP, conversation=[CHAN], root=world.root)
    assert done.lines() == preview.lines() and done.admitted == preview.admitted


def test_the_preview_of_an_activation_is_what_the_activation_writes(world):
    change = manage.activation(BOT, GUILD, member_role=ROLE, members_profile="members")
    preview = manage.preview(BOT, change, root=world.root)
    assert any("ctx_discord_policy:catch-all" in line for line in preview.lines())
    assert manage.store(world.root).read().guild(BOT, GUILD) is None
    done = activate(world)
    assert done.lines() == preview.lines() and done.pending == preview.pending
    stored = manage.store(world.root).read()
    document = {"schema": 2, "bots": {}, "audit": []}
    change(document)
    made = document["bots"][BOT]["guilds"][GUILD]
    real = stored.guild(BOT, GUILD)

    def chosen(profiles):
        return {k: v for k, v in profiles.items() if k not in ("set_by", "set_at")}

    assert made["state"] == real["state"] == "pending" and made["admission"] == real["admission"]
    assert chosen(made["profiles"]) == chosen(real["profiles"])
    assert document["bots"][BOT]["general_profile"] == stored.data["bots"][BOT]["general_profile"] == "members"


def test_preview_of_no_change_is_the_dry_run_of_the_store_as_it_is(world):
    admitted(world)
    assert manage.preview(BOT, root=world.root).lines() == []
    assert manage.preview(BOT, None, root=world.root).admitted == [GUILD]


def test_preview_refuses_on_a_package_managed_hermes_where_a_dry_run_alone_does_not(world):
    activate(world)
    world.managed = "nix"
    assert manage.reconcile(BOT, root=world.root, dry_run=True).dry_run          # the dry run does not look
    with pytest.raises(Refused, match="managed by nix"):
        manage.preview(BOT, _set_conversation, root=world.root)
    with pytest.raises(Refused, match="managed by nix"):
        manage.set_channels(BOT, GUILD, by=OP, conversation=[CHAN], root=world.root)


def test_preview_refuses_an_unreadable_store_and_a_change_the_schema_refuses(world):
    activate(world)

    def bad(data):
        data["bots"][BOT]["guilds"][GUILD]["state"] = "everywhere"

    from dsp.store.schema import SchemaError
    with pytest.raises(SchemaError):
        manage.preview(BOT, bad, root=world.root)
    manage.store_path(world.root).write_text("{not json", encoding="utf-8")
    with pytest.raises(Refused, match="policy store is"):
        manage.preview(BOT, root=world.root)


def test_policy_changes_hermes_configuration_only_through_dsp_manage():
    """``dsp/ui`` neither runs the configuration manager itself (``dsp.managed.apply.apply``) nor writes the
    store's config-effective fields next to it: ``ops.update_fields`` only in ``Ctx.write`` (plain settings,
    whose guard refuses every config-effective setting)."""
    offenders = []
    for path in sorted((PLUGIN_DIR / "dsp" / "ui").rglob("*.py")):
        tree = ast.parse(path.read_text(encoding="utf-8"))
        for node in ast.walk(tree):
            if isinstance(node, ast.ImportFrom) and (node.module or "").endswith("managed.apply"):
                names = {a.name for a in node.names}
                if names - {"Refused", "Report"}:
                    offenders.append(f"{path.name}: imports {sorted(names)} from managed.apply")
            if isinstance(node, ast.FunctionDef) or isinstance(node, ast.AsyncFunctionDef):
                for call in ast.walk(node):
                    if (isinstance(call, ast.Call) and isinstance(call.func, ast.Attribute)
                            and call.func.attr in ("update_fields", "plan_for")
                            and not (path.name == "panels.py" and node.name == "write"
                                     and call.func.attr == "update_fields")):
                        offenders.append(f"{path.name}:{call.lineno} {node.name}: {call.func.attr}")
    assert not offenders, offenders


# ── no open intermediate state ───────────────────────────────────────────────────────────────────────


MEMBER = "100000000000000002"


def _gate(world):
    from dsp.instance import Instance
    from dsp.policy import hooks

    hooks.checker.forget()
    gate = hooks.make_pre_gateway_dispatch(Instance(plugin_id="ctx_discord_policy", profile="default",
                                                    home=world.root, root=world.root))
    return lambda **kwargs: asyncio.run(gate(**kwargs))       # awaited, as the gateway does


def _member_event():
    from types import SimpleNamespace

    return SimpleNamespace(internal=False, source=SimpleNamespace(
        platform=SimpleNamespace(value="discord"), user_id=MEMBER, profile="members", scope_id=GUILD,
        guild_id=GUILD))


def test_activation_and_finish_that_cannot_write_keep_the_intent_and_let_nobody_in_until_the_route_is_in_force(
        world):
    world.fail_write.add("default")
    with pytest.raises(hermes_api.ConfigNotWritable):
        activate(world)
    assert guild(world)["state"] == "pending" and guild(world)["admission"]["member_role"] == ROLE   # intent kept
    assert roles(world) == ["999"] and "profile_routes" not in world.read("default")
    world.restart()                       # a restart while nothing could be written proves nothing
    with pytest.raises(hermes_api.ConfigNotWritable):
        manage.finish(BOT, GUILD, by=OP, root=world.root)
    assert guild(world)["state"] == "active" and roles(world) == ["999"]
    preview = manage.reconcile(BOT, root=world.root, dry_run=True)
    assert preview.lines() and preview.admitted == []     # the status shows what is still to write

    world.fail_write.clear()
    first = manage.reconcile(BOT, root=world.root)        # the routes are written now ...
    assert any(r.get("name") == "ctx_discord_policy:catch-all" for r in world.read("default")["profile_routes"])
    assert first.admitted == [] and "restart" in first.pending[GUILD] and roles(world) == ["999"]
    world.tick()
    assert manage.reconcile(BOT, root=world.root).admitted == [] and roles(world) == ["999"]   # same gateway
    world.restart()                                       # ... and in force once the gateway started after them
    assert manage.reconcile(BOT, root=world.root).admitted == [GUILD] and ROLE in roles(world)


def test_finish_that_cannot_write_reaches_the_caller_and_the_next_run_lets_members_in_through_the_live_route(world):
    activate(world)
    world.restart()
    world.fail_write.add("default")
    with pytest.raises(hermes_api.ConfigNotWritable):
        manage.finish(BOT, GUILD, by=OP, root=world.root)
    assert guild(world)["state"] == "active" and roles(world) == ["999"] and free(world) == []
    status = manage.reconcile(BOT, root=world.root, dry_run=True)
    assert any(c.key == "discord.allowed_roles" for c in status.changes)
    world.fail_write.clear()
    assert manage.reconcile(BOT, root=world.root).admitted == [GUILD] and ROLE in roles(world)


def test_a_member_role_change_that_cannot_write_admits_no_new_role(world):
    activate(world)
    world.fail_write.add("default")
    manage.set_member_role(BOT, GUILD, ROLE2, by=OP, root=world.root)   # pending: no role is written yet
    assert guild(world)["admission"]["member_role"] == ROLE2 and roles(world) == ["999"]
    world.fail_write.clear()
    world.restart()
    manage.finish(BOT, GUILD, by=OP, root=world.root)
    assert roles(world) == ["999", ROLE2]
    world.fail_write.add("default")
    with pytest.raises(hermes_api.ConfigNotWritable):
        manage.set_member_role(BOT, GUILD, ROLE, by=OP, root=world.root)
    assert guild(world)["admission"]["member_role"] == ROLE              # the intent is kept
    assert roles(world) == ["999", ROLE2]                                # the new role is not let in, the old stays
    status = manage.reconcile(BOT, root=world.root, dry_run=True)
    assert {(c.kind, tuple(c.after or c.before)) for c in status.changes if c.key == "discord.allowed_roles"} == \
        {("add", (ROLE,)), ("remove", (ROLE2,))}
    world.fail_write.clear()
    manage.reconcile(BOT, root=world.root)
    assert roles(world) == ["999", ROLE]                                 # the next run reaches the intent


@pytest.mark.parametrize("action", ["pause", "deactivate", "purge"])
def test_taking_members_out_that_cannot_write_reaches_the_caller_and_the_next_run_takes_them_out(world, action):
    admitted(world)
    manage.set_channels(BOT, GUILD, by=OP, conversation=[CHAN], root=world.root)
    assert free(world) == [CHAN]
    world.fail_write.add("default")
    with pytest.raises(hermes_api.ConfigNotWritable):
        if action == "pause":
            manage.pause(BOT, GUILD, by=OP, root=world.root)
        else:
            manage.deactivate(BOT, GUILD, by=OP, purge=action == "purge", root=world.root)
    stored = guild(world)
    assert (stored is None) if action == "purge" else stored["state"] == ("paused" if action == "pause"
                                                                            else "unbound")
    assert ROLE in roles(world)                           # not written: the error said so
    # With the plugin loaded, its second line drops the members' messages at once.
    assert _gate(world)(event=_member_event())["action"] == "skip"
    status = manage.reconcile(BOT, root=world.root, dry_run=True)
    assert any(c.key == "discord.allowed_roles" and c.kind == "remove" for c in status.changes), status.lines()
    world.fail_write.clear()
    report = manage.reconcile(BOT, root=world.root)
    assert report.admitted == [] and roles(world) == ["999"] and free(world) == []
    with_routes = any(r["name"].startswith("ctx_discord_policy:")
                      for r in world.read("default").get("profile_routes") or [])
    assert with_routes is (action == "pause")             # paused: routes stay; deactivated: they go with the role


def test_a_take_out_that_fails_again_on_the_retry_is_still_owed(world):
    admitted(world)
    world.fail_write.add("default")
    with pytest.raises(hermes_api.ConfigNotWritable):
        manage.pause(BOT, GUILD, by=OP, root=world.root)
    with pytest.raises(hermes_api.ConfigNotWritable):                    # still to write, not forgotten
        manage.reconcile(BOT, root=world.root)
    world.fail_write.clear()
    world.restart()
    manage.reconcile(BOT, root=world.root)
    assert roles(world) == ["999"]


def test_after_a_failed_deactivation_the_routes_never_go_while_the_member_role_stays(world):
    """The worst intermediate state: a member role in Discord's allowlist and no route, so members run in the
    default profile. Whatever fails in between, a run that takes the routes out takes the role out with them."""
    admitted(world)
    world.fail_write.add("default")
    with pytest.raises(hermes_api.ConfigNotWritable):
        manage.deactivate(BOT, GUILD, by=OP, root=world.root)
    world.fail_write.clear()
    manage.reconcile(BOT, root=world.root)
    config_now = world.read("default")
    assert not [r for r in config_now.get("profile_routes") or [] if r["name"].startswith("ctx_discord_policy:")]
    assert roles(world) == ["999"]


def test_a_failed_finish_does_not_count_as_letting_members_in_when_the_route_changes_later(world):
    """Members count as let in only once that was written: after a finish that could not write, changing the
    member profile (a new route) waits for the new route to be in force like a first admission."""
    world.make_profile("members2", member_profile_config())
    activate(world)
    world.restart()
    world.fail_write.add("default")
    with pytest.raises(hermes_api.ConfigNotWritable):
        manage.finish(BOT, GUILD, by=OP, root=world.root)
    world.fail_write.clear()
    report = manage.set_profiles(BOT, GUILD, by=OP, members="members2", root=world.root)
    assert report.admitted == [] and "restart" in report.pending[GUILD] and roles(world) == ["999"]
    world.restart()
    assert manage.reconcile(BOT, root=world.root).admitted == [GUILD] and ROLE in roles(world)


def test_policy_shows_what_hermes_configuration_holds_after_a_failed_pause_and_a_failed_finish(world):
    """``/policy``'s members line follows Hermes' configuration (the ledger's ``let_in``), not the store: a pause
    whose write failed shows the members still let in, a finish whose write failed shows them not let in yet,
    each with **Apply configuration**; after a successful run the line follows again."""
    from dsp.ui import managed_view

    admitted(world)
    world.fail_write.add("default")
    with pytest.raises(hermes_api.ConfigNotWritable):
        manage.pause(BOT, GUILD, by=OP, root=world.root)
    status = manage.reconcile(BOT, root=world.root, dry_run=True)
    assert status.let_in == [GUILD] and status.admitted == [] and ROLE in roles(world)
    line = managed_view.members_line(status, GUILD, "paused")
    assert line.startswith("⚠️ still let in by Hermes' configuration") and "Apply configuration" in line
    world.fail_write.clear()
    done = manage.reconcile(BOT, root=world.root)
    assert done.let_in == [] and manage.reconcile(BOT, root=world.root, dry_run=True).let_in == []
    assert managed_view.members_line(done, GUILD, "paused") == "not let in: the policy is paused here"

    world.fail_write.add("default")
    with pytest.raises(hermes_api.ConfigNotWritable):
        manage.finish(BOT, GUILD, by=OP, root=world.root)
    status = manage.reconcile(BOT, root=world.root, dry_run=True)
    assert status.let_in == [] and status.admitted == [GUILD] and ROLE not in roles(world)
    line = managed_view.members_line(status, GUILD, "active")
    assert line.startswith("not let in yet: Hermes' configuration does not hold it yet") and "Apply" in line
    world.fail_write.clear()
    assert managed_view.members_line(manage.reconcile(BOT, root=world.root), GUILD, "active") == "let in"


def test_server_state_reads_the_store_and_fails_closed(world):
    assert manage.server_state(GUILD, world.root) is None
    activate(world)
    assert manage.server_state(GUILD, world.root) == "pending"
    world.restart()
    manage.finish(BOT, GUILD, by=OP, root=world.root)
    assert manage.server_state(GUILD, world.root) == "active"
    manage.deactivate(BOT, GUILD, by=OP, purge=True, root=world.root)
    assert manage.server_state(GUILD, world.root) == "purged"
    manage.store_path(world.root).write_text("{damaged", encoding="utf-8")
    with pytest.raises(Exception):
        manage.server_state(GUILD, world.root)


# ── two operator actions at once ─────────────────────────────────────────────────────────────────────


def test_a_run_that_read_the_store_before_a_pause_cannot_undo_the_pause(world, monkeypatch):
    """Two operator actions at once (the CLI and ``/policy``, or two operators), on real threads: a run that
    reads the store and then waits, and a pause that completes meanwhile. The store and the operators are read
    under the configuration lock, so the pause's run waits for the first one and writes last: the paused
    server's members stay out."""
    import threading

    admitted(world)
    read_done, go = threading.Event(), threading.Event()
    real_plan_for = manage.plan_for

    def slow_plan_for(snapshot, bot_id, **kw):
        if threading.current_thread().name == "first":
            read_done.set()
            go.wait(10)
        return real_plan_for(snapshot, bot_id, **kw)

    monkeypatch.setattr(manage, "plan_for", slow_plan_for)
    out: dict = {}
    first = threading.Thread(target=lambda: out.setdefault("first", manage.reconcile(BOT, root=world.root)),
                             name="first")
    first.start()
    assert read_done.wait(10)
    pause = threading.Thread(target=lambda: out.setdefault("pause", manage.pause(BOT, GUILD, by=OP,
                                                                                 root=world.root)), name="pause")
    pause.start()
    pause.join(2.0)                          # either done (no lock around the first run's read) or waiting for it
    go.set()
    first.join(10)
    pause.join(10)
    assert not first.is_alive() and not pause.is_alive() and "pause" in out
    assert guild(world)["state"] == "paused"
    assert ROLE not in roles(world)


@pytest.mark.parametrize("where", ["owner", "members"])
def test_a_pause_takes_members_out_while_a_profile_of_the_server_cannot_be_prepared(world, where):
    """Drift in the operators' or the member profile that the plugin cannot write around does not stop a pause
    or a deactivation: the default profile's file is still written."""
    world.make_profile("owner", {"approvals": {"approvers": []}})
    admitted(world)
    manage.set_profiles(BOT, GUILD, by=OP, operators="owner", root=world.root)
    cfg = world.read(where)
    cfg["approvals" if where == "owner" else "gateway"] = "off" if where == "owner" else "strict"
    world.write(where, cfg)
    report = manage.pause(BOT, GUILD, by=OP, root=world.root)
    assert guild(world)["state"] == "paused" and ROLE not in roles(world)
    assert any(f"{where!r}" in p for p in report.problems)
    manage.deactivate(BOT, GUILD, by=OP, root=world.root)
    assert ROLE not in roles(world)


# ── a member role in Hermes' allowlist that the plugin did not write ─────────────────────────────────


def _role_by_hand(world, present: bool) -> None:
    cfg = world.read("default")
    cfg["discord"]["allowed_roles"] = ["999", ROLE] if present else ["999"]
    world.write("default", cfg)


def test_a_member_role_already_in_the_allowlist_keeps_the_server_pending_and_is_named_everywhere(world):
    """The member role was in ``discord.allowed_roles`` before the plugin (written by hand): the plugin never owns
    that entry and a pause could not take it out. The finish stays pending and says so; the status, the pause
    notice and the members line say from the file that Hermes lets the members in, not from the ledger that it
    does not."""
    from dsp.ui import managed_view

    _role_by_hand(world, True)
    activate(world)
    world.restart()
    report = manage.finish(BOT, GUILD, by=OP, root=world.root)
    assert report.admitted == [] and report.allowlisted == {GUILD: [ROLE]}
    assert "already in discord.allowed_roles and was not written by the plugin" in report.pending[GUILD]
    status = manage.reconcile(BOT, root=world.root, dry_run=True)
    line = managed_view.members_line(status, GUILD, "active")
    assert line.startswith("⚠️ Hermes lets the members in") and ROLE in line
    paused = manage.pause(BOT, GUILD, by=OP, root=world.root)
    assert ROLE in roles(world) and paused.allowlisted == {GUILD: [ROLE]}
    assert any(ROLE in p and "by hand" in p for p in paused.problems)
    notice = managed_view.pause_notice(paused, GUILD)
    assert "left Hermes' allowlist" not in notice and ROLE in notice
    assert managed_view.members_line(paused, GUILD, "paused").startswith("⚠️ Hermes lets the members in")

    _role_by_hand(world, False)                       # the operator takes it out by hand, then resumes
    assert manage.finish(BOT, GUILD, by=OP, root=world.root).admitted == [GUILD] and ROLE in roles(world)
    paused = manage.pause(BOT, GUILD, by=OP, root=world.root)
    assert ROLE not in roles(world) and paused.allowlisted == {}
    assert managed_view.pause_notice(paused, GUILD).startswith("⏸️ Paused. The member role left Hermes' allowlist")
    assert managed_view.members_line(paused, GUILD, "paused") == "not let in: the policy is paused here"


def _own_routes(world) -> list:
    return [r["name"] for r in world.read("default").get("profile_routes") or []
            if str(r.get("name", "")).startswith("ctx_discord_policy:")]


@pytest.mark.parametrize("action", ["deactivate", "uninstall"])
def test_with_the_ledger_lost_the_routes_stay_while_a_member_role_the_store_knows_is_in_the_allowlist(world, action):
    """The ledger is lost (deleted, or replaced by an empty one): the plugin no longer owns its member role's
    entry and cannot take it out. Deactivating (or uninstalling) must then not take the routes out either, or the
    role's holders would run in the default profile after the next restart. The routes and the base stay, the
    report names the role, and once the role is out by hand the next run takes the routes out."""
    from dsp.policy import hooks

    admitted(world)
    (hermes_api.plugin_data_dir(world.root) / "managed.json").unlink()
    if action == "deactivate":
        report = manage.deactivate(BOT, GUILD, by=OP, root=world.root)
    else:
        report = manage.uninstall(BOT, by=OP, root=world.root)
    assert guild(world)["state"] == "unbound" and ROLE in roles(world)
    own = _own_routes(world)
    assert "ctx_discord_policy:catch-all" in own and f"ctx_discord_policy:server:{GUILD}:members" in own, own
    assert world.read("default")["multiplex_profiles"] is True
    assert any(ROLE in p and "by hand" in p for p in report.problems), report.problems
    assert report.allowlisted == {GUILD: [ROLE]}
    world.restart()
    assert hooks.managing(world.root)
    assert _gate(world)(event=_member_event())["action"] == "skip"

    _role_by_hand(world, False)
    manage.reconcile(BOT, root=world.root)
    assert _own_routes(world) == [] and ROLE not in roles(world)


def test_the_hooks_count_the_configuration_as_managed_while_it_holds_the_plugins_routes_or_a_known_member_role(
        world):
    """With the ledger lost and the server no longer configured in the store, Hermes' configuration itself says
    the plugin manages it: its routes, or a member role the store knows in the allowlist."""
    from dsp.policy import hooks
    from dsp.store import ops

    admitted(world)
    (hermes_api.plugin_data_dir(world.root) / "managed.json").unlink()
    ops.set_state(manage.store(world.root), BOT, GUILD, "unbound", by=OP)       # the store only
    assert hooks.managing(world.root)                                          # the plugin's routes
    cfg = world.read("default")
    cfg["profile_routes"] = [r for r in cfg["profile_routes"] if not r["name"].startswith("ctx_discord_policy:")]
    world.write("default", cfg)
    assert hooks.managing(world.root)                                          # the member role
    _role_by_hand(world, False)
    assert not hooks.managing(world.root)


def test_a_configuration_that_cannot_be_read_counts_as_managed_where_the_plugin_was_set_up(world):
    """With the ledger lost and no server configured, only ``config.yaml`` says whether the plugin's routes stand: one that
    does not parse said no. Red before. A Hermes the plugin was never set up in is left alone, its file broken or not."""
    import shutil

    from dsp.policy import hooks
    from dsp.store import ops

    admitted(world)
    (hermes_api.plugin_data_dir(world.root) / "managed.json").unlink()
    ops.set_state(manage.store(world.root), BOT, GUILD, "unbound", by=OP)
    path = hermes_api.config_path(world.root)
    path.write_text("a: [\n", encoding="utf-8")
    assert hooks.managing(world.root)
    for nothing in ("", "# only a comment\n\n"):                                # read, and it holds none
        path.write_text(nothing, encoding="utf-8")
        assert not hooks.managing(world.root)
    path.write_text("a: [\n", encoding="utf-8")
    shutil.rmtree(hermes_api.plugin_data_dir(world.root))
    assert not hooks.managing(world.root)
    path.unlink()
    assert not hooks.managing(world.root)


@pytest.mark.parametrize("action, where", [("uninstall", "file"), ("apply", "file"), ("apply", "environment"),
                                           ("apply", "administrator")])
def test_with_the_store_and_the_ledger_lost_the_routes_stay_while_the_allowlist_holds_an_entry_the_plugin_did_not_write(
        world, monkeypatch, action, where):
    """The plugin's data directory is lost (``policy.json`` and ``managed.json`` together): nobody knows the member
    role any more, and its entry in Hermes' allowlist is foreign now. The plugin's routes in config.yaml, which the
    ledger does not know, stay then, with the catch-all route and multiplexing, run after run, or the role's
    holders would run in the default profile after the next restart; the report says why and the hooks count the
    configuration as managed. Once the allowlist holds no entry the plugin did not write, the routes go."""
    import shutil

    from dsp.policy import hooks

    admitted(world)
    shutil.rmtree(hermes_api.plugin_data_dir(world.root))
    if where in ("environment", "administrator"):    # the file holds no foreign entry; one of these does
        cfg = world.read("default")
        cfg["discord"]["allowed_roles"] = []
        world.write("default", cfg)
    managed = {"administrator": [ROLE]}.get(where, [])
    if where == "environment":
        world.env["DISCORD_ALLOWED_ROLES"] = ROLE
    elif where == "administrator":                   # Hermes lays the administrator's list over the file's
        monkeypatch.setattr(hermes_api, "effective_config", lambda config, distinct=True: {
            **config, "discord": {**(config.get("discord") or {}), **({"allowed_roles": list(managed)} if managed else {})}})
    for _ in range(2):
        if action == "uninstall":
            report = manage.uninstall(BOT, by=OP, root=world.root)
        else:
            report = manage.reconcile(BOT, root=world.root)
        assert ROLE in {"file": roles(world), "environment": [world.env.get("DISCORD_ALLOWED_ROLES")]}.get(where, managed)
        own = _own_routes(world)
        assert "ctx_discord_policy:catch-all" in own and f"ctx_discord_policy:server:{GUILD}:members" in own, own
        assert world.read("default")["multiplex_profiles"] is True
        assert any("managed.json" in p and "by hand" in p for p in report.problems), report.problems
        world.restart()
        assert hooks.managing(world.root)

    cfg = world.read("default")
    cfg["discord"]["allowed_roles"] = []
    world.write("default", cfg)
    world.env.pop("DISCORD_ALLOWED_ROLES", None)
    managed.clear()
    report = manage.reconcile(BOT, root=world.root)
    assert _own_routes(world) == [] and not any("managed.json" in p for p in report.problems)


@pytest.mark.parametrize("loss", ["restored from an older backup", "lost, then a server came and went"])
def test_a_forgotten_servers_member_role_keeps_its_holders_out_of_the_default_profile_when_the_last_known_server_goes(
        world, tmp_path, loss):
    """Server A's members are let in; then the plugin's data directory is lost, or restored from a backup that
    predates A, so neither the store nor the ledger knows A, while A's member role stays in Hermes' allowlist (an
    entry the plugin no longer owns). When the last server the store knows goes, the role's holders must not run in
    the default profile after the next restart: the routes that take them to the member profile stay, the hooks count
    the configuration as managed, and the report says to take the role out by hand."""
    import shutil

    from dsp.policy import hooks

    guild_a, role_a = "200000000000000003", "300000000000000003"
    data = hermes_api.plugin_data_dir(world.root)
    if loss.startswith("restored"):
        admitted(world)                                                # server GUILD, known to the backup
        shutil.copytree(data, tmp_path / "backup")
    manage.activate(BOT, guild_a, by=OP, member_role=role_a, members_profile="members", root=world.root)
    world.restart()
    assert guild_a in manage.finish(BOT, guild_a, by=OP, root=world.root).admitted and role_a in roles(world)
    shutil.rmtree(data)
    if loss.startswith("restored"):
        shutil.copytree(tmp_path / "backup", data)
    else:
        manage.reconcile(BOT, root=world.root)
        manage.activate(BOT, GUILD, by=OP, member_role=ROLE, members_profile="members", root=world.root)
        world.restart()
        assert GUILD in manage.finish(BOT, GUILD, by=OP, root=world.root).admitted
    report = manage.deactivate(BOT, GUILD, by=OP, root=world.root)   # the last server the store knows goes
    world.restart()
    assert role_a in roles(world)
    own = _own_routes(world)
    assert "ctx_discord_policy:catch-all" in own and world.read("default").get("multiplex_profiles") is True, own
    assert hooks.managing(world.root)
    assert any("by hand" in p for p in report.problems), report.problems


def test_with_the_data_lost_and_no_server_let_in_the_catch_all_route_stays_while_the_allowlist_holds_a_foreign_entry(
        world):
    """No server's members are let in yet (none has a route of its own), and the plugin's data directory is lost:
    the catch-all route is the only trace of the plugin's routing. While Hermes' allowlist holds an entry the plugin
    did not write (here "999"), it stays, with multiplexing and the operator routes, run after run, as that entry
    may be a member role whose holders the catch-all route takes to the member profile; once none is left, it goes."""
    import shutil

    from dsp.policy import hooks

    activate(world)                                                  # pending: no member role written
    shutil.rmtree(hermes_api.plugin_data_dir(world.root))
    for _ in range(2):
        report = manage.reconcile(BOT, root=world.root)
        own = _own_routes(world)
        assert own == ["ctx_discord_policy:catch-all", f"ctx_discord_policy:operator:{OP}"], own
        assert world.read("default")["multiplex_profiles"] is True and hooks.managing(world.root)
        assert any("the catch-all route stays" in p and "by hand" in p for p in report.problems), report.problems
        world.restart()
    cfg = world.read("default")
    cfg["discord"]["allowed_roles"] = []
    world.write("default", cfg)
    manage.reconcile(BOT, root=world.root)
    assert _own_routes(world) == []


def test_a_damaged_ledger_is_to_be_restored_not_removed(world):
    from dsp.managed import ledger

    admitted(world)
    (hermes_api.plugin_data_dir(world.root) / "managed.json").write_text("{", encoding="utf-8")
    with pytest.raises(ledger.LedgerError) as exc:
        manage.reconcile(BOT, root=world.root)
    text = str(exc.value)
    assert "restore" in text and "or removed" not in text and "removing it" not in text
