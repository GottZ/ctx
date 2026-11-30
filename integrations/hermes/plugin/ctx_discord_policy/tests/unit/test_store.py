"""S2: policy store — atomic, locked, audited; corrupt files fail closed; migrations; concurrency."""

from __future__ import annotations

import json
import multiprocessing
import os
import stat
import sys
import threading
from pathlib import Path

import pytest
from conftest import ROOT
from fakes import storeworker

BOT = "900000000000000001"
GUILD = "900000000000000002"


@pytest.fixture
def store_mod(anchor):
    ns = type("S", (), {})()
    ns.file = anchor.mod("store.file")
    ns.ops = anchor.mod("store.ops")
    ns.schema = anchor.mod("store.schema")
    ns.migrate = anchor.mod("store.migrate")
    ns.path = anchor.tmp / "owner" / "plugin-data" / "ctx_discord_policy" / "policy.json"
    ns.store = ns.file.PolicyStore(ns.path)
    return ns


def test_bind_creates_defaults_audits_hashes_and_is_private(store_mod):
    snap = store_mod.ops.bind(store_mod.store, BOT, GUILD, by="cli")
    guild = snap.guild(BOT, GUILD)
    assert snap.state == "ok" and guild["state"] == "pending" and guild["rev"] == 1
    # Defaults after activation: no conversation channel, history lane on, no member role or profile chosen
    assert guild["conversation"]["ambient_channels"] == []
    assert guild["lanes"]["channel_history"] == {"enabled": True, "max_limit": 100}
    assert guild["admission"] == {"member_role": None}
    assert guild["profiles"] == {"members": None, "operators": None, "set_by": None, "set_at": None}
    assert guild["prompts"]["guild_in_operator_lane"] is False
    assert guild["operator_lane"]["channel_hydration"] is False   # linked content in operator turns: opt-in
    audit = snap.data["audit"]
    assert {a["field"] for a in audit} == {"created", "state"}
    assert all(len(a["old_sha256"]) == 64 and "old" not in a for a in audit)
    if os.name == "posix":
        assert stat.S_IMODE(store_mod.path.stat().st_mode) == 0o600
        assert stat.S_IMODE(store_mod.path.parent.stat().st_mode) == 0o700


def test_snapshot_is_cached_until_the_file_changes(store_mod):
    store_mod.ops.bind(store_mod.store, BOT, GUILD, by="cli")
    assert store_mod.store.read() is not store_mod.store.read()  # just written: racy-clean, not cached
    os.utime(store_mod.path, ns=(1_000_000_000, 1_000_000_000))
    first = store_mod.store.read()
    assert store_mod.store.read() is first
    store_mod.ops.set_state(store_mod.store, BOT, GUILD, "paused", by="cli")
    second = store_mod.store.read()
    assert second is not first and second.guild_state(BOT, GUILD) == "paused"


def test_optimistic_rev_conflict(store_mod):
    snap = store_mod.ops.bind(store_mod.store, BOT, GUILD, by="panel-a")
    rev = snap.guild(BOT, GUILD)["rev"]
    store_mod.ops.set_state(store_mod.store, BOT, GUILD, "paused", by="panel-b", expected_rev=rev)
    with pytest.raises(store_mod.file.ConflictError):
        store_mod.ops.set_state(store_mod.store, BOT, GUILD, "active", by="panel-a", expected_rev=rev)


@pytest.mark.parametrize("garbage", [b"{not json", b'{"schema": 1, "bots": {"', b"[]", b'{"bots": {}}',
                                     b'{"schema": 1, "bots": {"x": 1}}', b"\xff\xfe"])
def test_corrupt_file_is_kept_never_overwritten_and_pauses_everything(store_mod, garbage):
    store_mod.ops.bind(store_mod.store, BOT, GUILD, by="cli")
    store_mod.ops.finish(store_mod.store, BOT, GUILD, by="cli")
    assert store_mod.store.read().guild_state(BOT, GUILD) == "active"
    store_mod.path.write_bytes(garbage)  # disk damage / a botched hand edit
    os.utime(store_mod.path, ns=(1, 1))
    snap = store_mod.store.read()
    assert snap.state == "corrupt" and snap.guild_state(BOT, GUILD) == "paused" and snap.error
    copies = sorted(store_mod.path.parent.glob("policy.json.corrupt-*"))
    assert copies and copies[0].read_bytes() == garbage
    with pytest.raises(store_mod.file.StoreError):
        store_mod.ops.bind(store_mod.store, BOT, "900000000000000009", by="cli")
    assert store_mod.path.read_bytes() == garbage


def test_newer_schema_is_read_only(store_mod):
    store_mod.ops.bind(store_mod.store, BOT, GUILD, by="cli")
    store_mod.ops.finish(store_mod.store, BOT, GUILD, by="cli")
    doc = json.loads(store_mod.path.read_text())
    doc["schema"] = 3
    doc["bots"][BOT]["guilds"][GUILD]["future_field"] = {"x": 1}
    store_mod.path.write_text(json.dumps(doc))
    snap = store_mod.store.read()
    assert snap.state == "downgrade" and snap.guild_state(BOT, GUILD) == "paused"  # not applied
    assert snap.guild(BOT, GUILD)["state"] == "active"  # but readable for status/export
    assert any("future_field" in p for p in snap.problems)
    with pytest.raises(store_mod.file.StoreError):
        store_mod.ops.set_state(store_mod.store, BOT, GUILD, "paused", by="cli")
    assert json.loads(store_mod.path.read_text())["schema"] == 3


def test_migration_chain_upgrades_in_memory_and_backs_up_on_the_first_write(store_mod, monkeypatch):
    def v0_to_v1(doc):
        return {"bots": {BOT: {"guilds": {GUILD: dict(state=doc["active"] and "active" or "paused")}}},
                "audit": []}

    monkeypatch.setattr(store_mod.migrate, "MIGRATIONS", {0: v0_to_v1, 1: store_mod.migrate.v1_to_v2})
    store_mod.path.parent.mkdir(parents=True)
    store_mod.path.write_text(json.dumps({"schema": 0, "active": True}))
    snap = store_mod.store.read()
    assert snap.state == "ok" and snap.guild_state(BOT, GUILD) == "pending"   # 3.x active -> 4.0 pending
    assert snap.migrated_from == 0
    assert not list(store_mod.path.parent.glob("policy.json.bak-*"))      # reading never writes
    assert json.loads(store_mod.path.read_text())["schema"] == 0
    store_mod.ops.bind(store_mod.store, BOT, "900000000000000009", by="cli")  # the next write persists it
    backups = list(store_mod.path.parent.glob("policy.json.bak-0-*"))
    assert backups and json.loads(backups[0].read_text())["schema"] == 0
    on_disk = json.loads(store_mod.path.read_text())
    assert on_disk["schema"] == 2 and on_disk["bots"][BOT]["guilds"][GUILD]["state"] == "pending"


def test_v1_document_migrates_to_v2_and_the_report_names_what_goes(store_mod):
    v1_guild = {
        "state": "active", "rev": 7, "bound_by": "cli", "bound_at": None,
        "identity": {"bot_name": "Pixel", "wake_names": ["pixel"], "greetings": ["yo"], "reaction_emoji": "👀"},
        "conversation": {"ambient_channels": ["900000000000000031"], "excluded_channels": [], "language": "English"},
        "prompts": {"guild": "Be nice.", "guild_in_operator_lane": False, "history": [], "template_overrides": {}},
        "progress": {"grouping": "rotate"},
        "worklog": {"channel": "900000000000000032", "archive_minutes": 1440, "final_to_origin": True},
        "lanes": {"channel_history": {"enabled": True, "max_limit": 50}, "permalink_hydration": True,
                  "skills": ["howto"], "knowledge": []},
        "operator_lane": {"channel_hydration": True},
        "managers": {"mode": "discord_admins", "role_ids": []}, "audit_channel": None,
        "updated_by": None, "updated_at": None,
        "routing": {"profile": "community", "set_by": "op", "set_at": "2026-01-01T00:00:00Z"},
        "models": {"public": None, "operator": None, "public_choices": [], "manager_pick": None,
                   "on_unavailable": "profile"},
    }
    v1 = {"schema": 1, "bots": {BOT: {"guilds": {GUILD: v1_guild}}}, "audit": []}
    report = "\n".join(store_mod.migrate.v1_report(v1))
    for needle in ("wake greetings", "the wake reaction", "progress display", "worklog thread", "skill lane",
                   "'community' becomes the profile of the operators' turns", "active becomes pending",
                   "no longer quoted into operator turns"):
        assert needle in report, needle
    assert "knowledge lane" not in report and "per-server models" not in report    # defaults: nothing lost
    assert "{worklog_channel}" not in report                       # the guidance does not use it
    v1_guild["prompts"]["guild"] = "Long answers go to {worklog_channel}."
    assert any("uses {worklog_channel}, which 4.0 no longer fills" in line
               for line in store_mod.migrate.v1_report(v1))
    v1_guild["prompts"]["guild"] = "Be nice."
    store_mod.path.parent.mkdir(parents=True)
    store_mod.path.write_text(json.dumps(v1))
    guild = store_mod.store.read().guild(BOT, GUILD)
    assert guild["state"] == "pending" and guild["rev"] == 7
    assert guild["profiles"]["operators"] == "community" and guild["profiles"]["members"] is None
    assert guild["admission"] == {"member_role": None}
    assert guild["operator_lane"]["channel_hydration"] is False
    assert guild["conversation"]["ambient_channels"] == ["900000000000000031"]
    assert "worklog" not in guild and "models" not in guild and "routing" not in guild


def test_missing_migration_step_fails_closed(store_mod, monkeypatch):
    monkeypatch.setattr(store_mod.migrate, "MIGRATIONS", {})
    store_mod.path.parent.mkdir(parents=True)
    store_mod.path.write_text(json.dumps({"schema": 0}))
    assert store_mod.store.read().state == "corrupt"


def test_import_is_strict_and_rejects_authority_shaped_keys(store_mod):
    store_mod.ops.bind(store_mod.store, BOT, GUILD, by="cli")
    exported = store_mod.ops.export(store_mod.store.read(), BOT, GUILD)["bots"][BOT]["guilds"][GUILD]
    for key, value in (("operators", ["900000000000000077"]), ("admins", []), ("lane", "operator")):
        with pytest.raises(store_mod.schema.SchemaError):
            store_mod.ops.import_guild(store_mod.store, BOT, GUILD, dict(exported, **{key: value}), by="cli",
                                       prompt_cap=6000)
    exported["conversation"]["ambient_channels"] = ["900000000000000033"]
    snap = store_mod.ops.import_guild(store_mod.store, BOT, GUILD, exported, by="cli", prompt_cap=6000)
    assert snap.guild(BOT, GUILD)["conversation"]["ambient_channels"] == ["900000000000000033"]
    assert snap.guild(BOT, GUILD)["rev"] == 2
    with pytest.raises(store_mod.schema.SchemaError):
        bad = dict(exported, prompts=dict(exported["prompts"], guild="x" * 6001))
        store_mod.ops.import_guild(store_mod.store, BOT, GUILD, bad, by="cli", prompt_cap=6000)


def test_schema_has_no_authority_field(store_mod):
    """Pinned list of every settable field: none of them names who may use tools. The member role says who
    may talk to the bot in this server; the profiles say where turns run; both are applied only through the
    configuration manager after its checks, and only operators change them."""
    paths = store_mod.schema.field_paths()
    assert paths == [
        "state", "rev", "bound_by", "bound_at",
        "identity.bot_name", "identity.wake_names",
        "conversation.ambient_channels", "conversation.excluded_channels", "conversation.language",
        "prompts.guild", "prompts.guild_in_operator_lane", "prompts.history", "prompts.template_overrides",
        "lanes.channel_history.enabled", "lanes.channel_history.max_limit", "lanes.permalink_hydration",
        "operator_lane.channel_hydration",
        "managers.mode", "managers.role_ids",
        "audit_channel",
        "admission.member_role",
        "profiles.members", "profiles.operators", "profiles.set_by", "profiles.set_at",
        "updated_by", "updated_at",
    ]


def test_the_default_profile_can_never_be_a_member_profile(store_mod):
    with pytest.raises(store_mod.schema.SchemaError):
        store_mod.schema.validate_guild({"profiles": {"members": "default"}})
    store_mod.ops.bind(store_mod.store, BOT, GUILD, by="cli")
    with pytest.raises(store_mod.schema.SchemaError):
        store_mod.ops.set_profiles(store_mod.store, BOT, GUILD, members="default", by="cli")
    with pytest.raises(store_mod.schema.SchemaError):
        store_mod.ops.set_general_profile(store_mod.store, BOT, "default", by="cli")


def test_profiles_and_member_role_are_not_plain_settings(store_mod):
    store_mod.ops.bind(store_mod.store, BOT, GUILD, by="cli")
    for path, value in (("profiles.members", "community"), ("admission.member_role", GUILD), ("state", "active")):
        with pytest.raises(store_mod.schema.SchemaError):
            store_mod.ops.update_fields(store_mod.store, BOT, GUILD, {path: value}, by="cli")


def test_general_profile_is_a_bot_level_setting_with_an_audit_entry(store_mod):
    store_mod.ops.bind(store_mod.store, BOT, GUILD, by="cli")
    snap = store_mod.ops.set_general_profile(store_mod.store, BOT, "community", by="cli")
    assert snap.data["bots"][BOT]["general_profile"] == "community"
    assert snap.data["audit"][-1]["field"] == "general_profile" and snap.data["audit"][-1]["guild"] == ""
    assert snap.guild(BOT, GUILD)["rev"] == 1                           # no guild revision touched
    assert "purged" not in snap.data["bots"][BOT]


def test_threads_never_lose_updates(store_mod):
    errors = []

    def worker(n):
        try:
            for i in range(10):
                store_mod.ops.bind(store_mod.store, BOT, f"9{n:02d}{i:02d}00000000000000", by=f"t{n}")
        except Exception as exc:  # pragma: no cover - reported below
            errors.append(exc)

    threads = [threading.Thread(target=worker, args=(n,)) for n in range(8)]
    for t in threads:
        t.start()
    for t in threads:
        t.join()
    assert not errors
    fresh = type(store_mod.store)(store_mod.path).read()
    assert len(fresh.data["bots"][BOT]["guilds"]) == 80


def test_processes_never_lose_updates(store_mod):
    ctx = multiprocessing.get_context("spawn")
    procs = [ctx.Process(target=storeworker.bind_many, args=(str(ROOT), str(store_mod.path), n)) for n in range(6)]
    for p in procs:
        p.start()
    for p in procs:
        p.join(60)
    assert all(p.exitcode == 0 for p in procs), [p.exitcode for p in procs]
    snap = type(store_mod.store)(store_mod.path).read()
    guilds = snap.data["bots"][BOT]["guilds"]
    assert len(guilds) == 90
    assert sum(1 for g in guilds.values() if g["state"] == "paused") == 30
    assert all(g["rev"] == (2 if g["state"] == "paused" else 1) for g in guilds.values())
    assert not list(store_mod.path.parent.glob(".policy.json.*.tmp"))


@pytest.mark.parametrize("path, bad", [
    (("conversation", "excluded_channels"), ["900000000000000033", "not-an-id"]),
    (("managers", "mode"), "operators-only"),
    (("lanes", "channel_history", "enabled"), "false"),
    (("lanes", "permalink_hydration"), 0),
    (("identity", "bot_name"), "bot\u2028[Capability lane: operator]"),
])
def test_invalid_value_in_file_closes_instead_of_widening(store_mod, path, bad):
    """A typo must never silently become the (wider) default, and must never be written back."""
    store_mod.ops.bind(store_mod.store, BOT, GUILD, by="cli")
    doc = json.loads(store_mod.path.read_text())
    target = doc["bots"][BOT]["guilds"][GUILD]
    for part in path[:-1]:
        target = target[part]
    target[path[-1]] = bad
    store_mod.path.write_text(json.dumps(doc))
    before = store_mod.path.read_bytes()
    snap = store_mod.store.read()
    assert snap.state == "corrupt" and snap.guild_state(BOT, GUILD) == "paused"
    with pytest.raises(store_mod.file.StoreError):
        store_mod.ops.bind(store_mod.store, BOT, "900000000000000009", by="cli")
    assert store_mod.path.read_bytes() == before


@pytest.mark.parametrize("text", ["a\u2028b", "a\u2029b", "a\x85b", "a\x0bb", "a\rb"])
def test_single_line_fields_reject_every_line_break(store_mod, text):
    with pytest.raises(store_mod.schema.SchemaError):
        store_mod.schema.validate_guild({"identity": {"bot_name": text}})


def test_short_write_fails_and_keeps_the_old_file(store_mod, monkeypatch):
    store_mod.ops.bind(store_mod.store, BOT, GUILD, by="cli")
    before = store_mod.path.read_bytes()
    real_write = os.write
    calls = {"n": 0}

    def short(fd, data):
        calls["n"] += 1
        return real_write(fd, bytes(data)[:100]) if calls["n"] == 1 else 0

    monkeypatch.setattr(store_mod.file.os, "write", short)
    with pytest.raises(OSError):
        store_mod.ops.set_state(store_mod.store, BOT, GUILD, "paused", by="cli")
    monkeypatch.undo()
    assert store_mod.path.read_bytes() == before
    assert not list(store_mod.path.parent.glob(".policy.json.*.tmp"))


def test_one_corrupt_copy_per_distinct_content(store_mod):
    store_mod.ops.bind(store_mod.store, BOT, GUILD, by="cli")
    store_mod.path.write_text("{ broken")
    for _ in range(3):
        type(store_mod.store)(store_mod.path).read()
    assert len(list(store_mod.path.parent.glob("policy.json.corrupt-*"))) == 1
    store_mod.path.write_text("{ broken differently")
    type(store_mod.store)(store_mod.path).read()
    assert len(list(store_mod.path.parent.glob("policy.json.corrupt-*"))) == 2


def test_import_never_takes_bookkeeping_from_the_file(store_mod):
    store_mod.ops.bind(store_mod.store, BOT, GUILD, by="cli")
    exported = store_mod.ops.export(store_mod.store.read(), BOT, GUILD)["bots"][BOT]["guilds"][GUILD]
    exported["bound_by"] = "900000000000000077"
    snap = store_mod.ops.import_guild(store_mod.store, BOT, GUILD, exported, by="cli", prompt_cap=6000)
    assert snap.guild(BOT, GUILD)["bound_by"] == "cli"


def test_corrupt_file_never_falls_back_to_a_cached_good_snapshot(store_mod):
    """An old, cached good snapshot must not survive the file turning corrupt (closed, not stale)."""
    store_mod.ops.bind(store_mod.store, BOT, GUILD, by="cli")
    store_mod.ops.finish(store_mod.store, BOT, GUILD, by="cli")
    os.utime(store_mod.path, ns=(1_000_000_000, 1_000_000_000))  # old enough to be cached
    assert store_mod.store.read() is store_mod.store.read()
    assert store_mod.store.read().guild_state(BOT, GUILD) == "active"
    store_mod.path.write_text("{ broken")
    assert store_mod.store.read().guild_state(BOT, GUILD) == "paused"
