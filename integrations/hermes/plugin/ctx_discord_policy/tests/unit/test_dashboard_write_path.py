"""The store write path the settings page relies on (4.0).

* audit origin ``via`` (``cli`` | ``discord`` | ``dashboard``) on every audit entry a write produces;
* ``import_guild_checked`` — an import with the optimistic ``rev`` check; it takes the file's state as given,
  which is why the page hands it a merge of the stored server and the file's plain settings
  (``web.routes.merge_import``);
* ``checks.environment`` for the ids the page writes (roles, the audit channel): warnings from the directory.
"""

from __future__ import annotations

import threading
from types import SimpleNamespace

import pytest

BOT = "900000000000000001"
GUILD = "900000000000000002"
OP = "900000000000000011"
ROLE = "900000000000000041"
CHANNEL = "900000000000000051"
OTHER_CHANNEL = "900000000000000052"


@pytest.fixture
def store_mod(anchor):
    ns = SimpleNamespace()
    ns.file = anchor.mod("store.file")
    ns.ops = anchor.mod("store.ops")
    ns.schema = anchor.mod("store.schema")
    ns.routes = anchor.mod("web.routes")
    ns.store = ns.file.PolicyStore(anchor.tmp / "owner" / "plugin-data" / "ctx_discord_policy" / "policy.json")
    return ns


def _audit(snapshot):
    return snapshot.data["audit"]


# ── audit origin ────────────────────────────────────────────────────────────────────────────────


def test_update_records_the_origin_of_a_write_on_every_audit_entry(store_mod):
    snap = store_mod.ops.activate(store_mod.store, BOT, GUILD, by="cli")
    assert all("via" not in entry for entry in _audit(snap))  # older entries keep their shape
    with store_mod.ops.origin("dashboard"):
        snap = store_mod.ops.update_fields(store_mod.store, BOT, GUILD, {"identity.bot_name": "Lamp"},
                                           by="dashboard", expected_rev=1)
    last = _audit(snap)[-1]
    assert (last["field"], last["by"], last["via"]) == ("identity.bot_name", "dashboard", "dashboard")
    assert snap.guild(BOT, GUILD)["updated_by"] == "dashboard"


def test_explicit_origin_wins_and_unknown_origins_are_refused(store_mod):
    store_mod.ops.activate(store_mod.store, BOT, GUILD, by="cli")

    def mutate(document):
        document["bots"][BOT]["guilds"][GUILD]["identity"]["bot_name"] = "Lamp"
        return [{"bot": BOT, "guild": GUILD, "field": "identity.bot_name", "old": "", "new": "Lamp"}]

    with store_mod.ops.origin("cli"):
        snap = store_mod.store.update(mutate, by=OP, via="discord")
    assert _audit(snap)[-1]["via"] == "discord"
    with pytest.raises(ValueError):
        store_mod.store.update(mutate, by=OP, via="browser")
    with pytest.raises(ValueError):
        with store_mod.ops.origin("somewhere"):
            pass


def test_origin_is_context_local_and_restored(store_mod):
    file = store_mod.file
    assert file.AUDIT_VIA.get() is None
    with store_mod.ops.origin("dashboard"):
        assert file.AUDIT_VIA.get() == "dashboard"
        with store_mod.ops.origin("discord"):
            assert file.AUDIT_VIA.get() == "discord"
        assert file.AUDIT_VIA.get() == "dashboard"
    assert file.AUDIT_VIA.get() is None


def test_origin_does_not_leak_into_a_write_on_another_thread(store_mod):
    store_mod.ops.activate(store_mod.store, BOT, GUILD, by="cli")
    inside, release = threading.Event(), threading.Event()

    def holder():
        with store_mod.ops.origin("dashboard"):
            inside.set()
            release.wait(5)

    thread = threading.Thread(target=holder)
    thread.start()
    try:
        assert inside.wait(5)
        snap = store_mod.ops.update_fields(store_mod.store, BOT, GUILD, {"identity.bot_name": "Lamp"}, by=OP,
                                           expected_rev=1)
    finally:
        release.set()
        thread.join(5)
    assert "via" not in _audit(snap)[-1]


def test_origin_applies_to_every_entry_of_a_write(store_mod):
    with store_mod.ops.origin("dashboard"):
        snap = store_mod.ops.activate(store_mod.store, BOT, GUILD, by="dashboard")
    entries = _audit(snap)
    assert len(entries) == 2 and {e["via"] for e in entries} == {"dashboard"}


# ── import with rev ─────────────────────────────────────────────────────────────────────────────


def test_import_checked_refuses_a_stale_revision_and_keeps_the_guild(store_mod):
    ops, store = store_mod.ops, store_mod.store
    ops.activate(store, BOT, GUILD, by="cli")
    ops.update_fields(store, BOT, GUILD, {"identity.bot_name": "Lamp"}, by=OP, expected_rev=1)
    payload = store_mod.schema.guild_defaults()
    payload["identity"]["bot_name"] = "Imported"
    with pytest.raises(store_mod.file.ConflictError):
        ops.import_guild_checked(store, BOT, GUILD, payload, by="dashboard", prompt_cap=6000, expected_rev=1)
    assert store.read().guild(BOT, GUILD)["identity"]["bot_name"] == "Lamp"
    with ops.origin("dashboard"):
        snap = ops.import_guild_checked(store, BOT, GUILD, payload, by="dashboard", prompt_cap=6000,
                                        expected_rev=2)
    guild = snap.guild(BOT, GUILD)
    assert guild["identity"]["bot_name"] == "Imported" and guild["rev"] == 3
    assert {a.get("via") for a in _audit(snap)[-2:]} == {"dashboard"}


def test_the_store_import_takes_the_files_state_so_the_page_hands_it_a_merge(store_mod):
    """``import_guild_checked`` replaces the whole server, state and member role included (the host CLI's
    restore); the page therefore never hands it a file, only ``merge_import(stored, file)``."""
    ops, store = store_mod.ops, store_mod.store
    ops.activate(store, BOT, GUILD, by="cli")
    ops.set_member_role(store, BOT, GUILD, ROLE, by=OP)
    stored = store.read().guild(BOT, GUILD)
    file = store_mod.schema.guild_defaults()
    file["state"] = "active"
    file["identity"]["bot_name"] = "Imported"
    merged, ignored = store_mod.routes.merge_import(stored, file)
    assert ignored == ["state", "admission.member_role"]
    snap = ops.import_guild_checked(store, BOT, GUILD, merged, by="dashboard", prompt_cap=6000,
                                    expected_rev=stored["rev"])
    guild = snap.guild(BOT, GUILD)
    assert guild["state"] == "pending" and guild["admission"]["member_role"] == ROLE
    assert guild["identity"]["bot_name"] == "Imported"


def test_import_checked_validates_strictly(store_mod):
    store_mod.ops.activate(store_mod.store, BOT, GUILD, by="cli")
    with pytest.raises(store_mod.schema.SchemaError):
        store_mod.ops.import_guild_checked(store_mod.store, BOT, GUILD, {"operators": [OP]}, by="dashboard",
                                           prompt_cap=6000, expected_rev=1)


def test_a_no_op_import_with_a_stale_revision_is_still_a_conflict(store_mod):
    ops, store = store_mod.ops, store_mod.store
    ops.activate(store, BOT, GUILD, by="cli")
    ops.update_fields(store, BOT, GUILD, {"identity.bot_name": "Lamp"}, by=OP, expected_rev=1)
    same = store.read().guild(BOT, GUILD)
    with pytest.raises(store_mod.file.ConflictError):
        ops.import_guild_checked(store, BOT, GUILD, same, by="dashboard", prompt_cap=6000, expected_rev=1)
    snap = ops.import_guild_checked(store, BOT, GUILD, same, by="dashboard", prompt_cap=6000, expected_rev=2,
                                    via="dashboard")
    assert _audit(snap)[-1]["field"] == "import" and _audit(snap)[-1]["via"] == "dashboard"


# ── checks.environment for the ids the page writes ──────────────────────────────────────────────


@pytest.fixture
def checks(anchor):
    return anchor.mod("store.checks")


def _codes(findings):
    return {(f.level, f.field, f.code) for f in findings}


def test_ids_missing_from_the_directory_are_warnings(checks):
    env = checks.Environment(channels={CHANNEL: "text"}, roles=frozenset({ROLE}),
                             directory_source="directory of 2026-11-14T01:12:00Z")
    findings = checks.environment({"audit_channel": OTHER_CHANNEL, "managers.role_ids": [ROLE, "900000000000000049"]},
                                  env)
    assert _codes(findings) == {("warning", "audit_channel", "channel_unknown"),
                                ("warning", "managers.role_ids", "role_unknown")}
    assert not checks.has_errors(findings)
    assert all("directory of 2026-11-14T01:12:00Z" in f.message for f in findings)


def test_an_audit_channel_that_cannot_carry_messages_is_warned(checks):
    env = checks.Environment(channels={CHANNEL: "voice"})
    assert _codes(checks.environment({"audit_channel": CHANNEL}, env)) == {("warning", "audit_channel", "channel_kind")}


def test_without_a_directory_nothing_is_claimed_about_ids(checks):
    assert checks.environment({"audit_channel": CHANNEL, "managers.role_ids": [ROLE]}, checks.Environment()) == []


def test_integer_ids_from_discord_compare_as_text(checks):
    env = checks.Environment(roles=frozenset({int(ROLE)}), channels={int(CHANNEL): "text"})
    assert checks.environment({"managers.role_ids": [ROLE], "audit_channel": CHANNEL}, env) == []


def test_findings_serialise_for_both_interfaces(checks):
    (finding,) = checks.environment({"audit_channel": CHANNEL}, checks.Environment(channels={}))
    assert finding.as_dict() == {"level": "warning", "field": "audit_channel", "code": "channel_unknown",
                                 "message": finding.message}
