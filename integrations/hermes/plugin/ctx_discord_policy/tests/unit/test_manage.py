"""``dsp.manage``, the one door for operator actions, on files (no Hermes).

* :func:`dsp.manage.set_channels` and :func:`dsp.manage.preview`, which ``/policy`` uses instead of writing the
  store and running the configuration manager itself.

Hermes' reader/writer and the running gateway are stood in by ``tests/fakes/managed_world.py`` (``fail_write``
makes writing a profile's ``config.yaml`` fail; ``restart`` starts a new gateway process).
"""

from __future__ import annotations

import ast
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
