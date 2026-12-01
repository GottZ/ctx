"""/policy without discord.py: custom_id schema, the store operations the interface writes through, the
interface probe, install, the activation drafts, the request throttle, and the read-only preview of a
configuration change (nothing written)."""

from __future__ import annotations

import json
import re
import sys
import types

import pytest
from fakes.managed_world import World, member_profile_config

BOT = "900000000000000001"
GUILD = "900000000000000002"
OP = "900000000000000011"
ROLE = "900000000000000051"


# ── custom_id ────────────────────────────────────────────────────────────────────────────────────────


def test_custom_id_roundtrip_and_limit(anchor):
    items = anchor.mod("ui.items")
    cid = items.encode(GUILD, "ln_limit", "25", 7)
    assert cid == f"dsp:2:{GUILD}:ln_limit:25:7"
    assert items.parse(cid) == items.Ref(GUILD, "ln_limit", "25", 7)
    longest = items.encode("9" * 20, "a" * 16, "b" * 32, 10 ** 12 - 1)
    assert len(longest) <= items.MAX_LEN
    assert re.fullmatch(items.TEMPLATE, longest)
    token = items.token()
    assert re.fullmatch(r"[0-9a-f]{10}", token) and items.encode(GUILD, "act_ok", f"{token}.3", 0)


@pytest.mark.parametrize("bad", [
    "dsp:1:900000000000000002:pause::1",                                     # a 3.x control
    "dsp:3:900000000000000002:pause::1", "dsp:2:900000000000000002:pause::", "dsp:2:x:pause::1",
    "dsp:2:900000000000000002:pause:a b:1", "dsp:2:900000000000000002:pause", "other:2:2:pause::1",
    "dsp:2:0900000000000000002:pause::1", "dsp:2:900000000000000002:pause::01", None, "dsp:" + "9" * 120,
])
def test_custom_id_parse_refuses_anything_else(anchor, bad):
    items = anchor.mod("ui.items")
    with pytest.raises(items.BadId) as exc:
        items.parse(bad)
    assert "run /policy again" in str(exc.value)


@pytest.mark.parametrize(("args", "field"), [
    (("abc", "pause"), "guild"), ((GUILD, "Pause"), "action"), ((GUILD, "x" * 17), "action"),
    ((GUILD, "nav", "a:b"), "arg"), ((GUILD, "nav", "", -1), "rev"), ((GUILD, "nav", "", True), "rev"),
])
def test_custom_id_encode_validates(anchor, args, field):
    with pytest.raises(ValueError, match=field):
        anchor.mod("ui.items").encode(*args)


def test_clean_strips_line_breaks_mentions_and_markdown(anchor):
    clean = anchor.mod("ui.panels").clean
    assert clean("a\nb\r\n**c** <@1> @everyone #x", 100) == "a b \\*\\*c\\*\\* \\<\\@1\\> \\@everyone \\#x"
    assert len(clean("x" * 500, 40)) == 40
    assert clean("Name Next\x85End ", 100, escape=False) == "Name Next End"


# ── the store operations the interface writes through ───────────────────────────────────────────────


@pytest.fixture
def store(anchor):
    return anchor.mod("manage").store(anchor.home)


def test_update_fields_validates_and_audits(anchor, store):
    ops, schema = anchor.mod("store.ops"), anchor.mod("store.schema")
    ops.bind(store, BOT, GUILD, by="cli")
    snap = ops.update_fields(store, BOT, GUILD, {"identity.bot_name": "Nova"}, by=OP, expected_rev=1)
    guild = snap.guild(BOT, GUILD)
    assert guild["identity"]["bot_name"] == "Nova" and guild["rev"] == 2 and guild["updated_by"] == OP
    assert snap.data["audit"][-1]["field"] == "identity.bot_name"
    with pytest.raises(schema.SchemaError):
        ops.update_fields(store, BOT, GUILD, {"identity.bot_name": "x" * 40}, by=OP)
    for path in ("state", "rev", "bound_by", "updated_by", "operators", "identity", "nope.x",
                 "admission.member_role", "profiles.members", "profiles.operators"):
        with pytest.raises(schema.SchemaError, match="not a setting"):
            ops.update_fields(store, BOT, GUILD, {path: "x"}, by=OP)
    with pytest.raises(schema.SchemaError, match="not configured"):
        ops.update_fields(store, BOT, "900000000000000003", {"identity.bot_name": "Nova"}, by=OP)
    assert store.read().guild(BOT, GUILD)["rev"] == 2


def test_update_fields_conflict_and_noop(anchor, store):
    ops, file = anchor.mod("store.ops"), anchor.mod("store.file")
    ops.bind(store, BOT, GUILD, by="cli")
    with pytest.raises(file.ConflictError):
        ops.update_fields(store, BOT, GUILD, {"identity.bot_name": "Nova"}, by=OP, expected_rev=0)
    snap = ops.update_fields(store, BOT, GUILD, {"identity.bot_name": ""}, by=OP, expected_rev=0)
    assert snap.guild(BOT, GUILD)["rev"] == 1  # unchanged value: nothing to conflict with, no new revision


def test_activate_is_pending_and_respects_rev(anchor, store):
    ops, file = anchor.mod("store.ops"), anchor.mod("store.file")
    with pytest.raises(file.ConflictError):
        ops.activate(store, BOT, GUILD, by=OP, expected_rev=3)
    assert store.read().guild(BOT, GUILD) is None
    snap = ops.activate(store, BOT, GUILD, by=OP, expected_rev=0)
    assert snap.guild(BOT, GUILD)["state"] == "pending" and snap.guild(BOT, GUILD)["bound_by"] == OP
    with pytest.raises(file.ConflictError):
        ops.purge_checked(store, BOT, GUILD, by=OP, expected_rev=0)
    assert ops.purge_checked(store, BOT, GUILD, by=OP, expected_rev=1).guild(BOT, GUILD) is None


def test_ui_writes_are_refused_on_a_corrupt_store(anchor, store):
    ops, file = anchor.mod("store.ops"), anchor.mod("store.file")
    ops.bind(store, BOT, GUILD, by="cli")
    raw = json.loads(store.path.read_text())
    raw["bots"][BOT]["guilds"][GUILD]["state"] = "sleeping"
    store.path.write_text(json.dumps(raw))
    with pytest.raises(file.StoreError):
        ops.update_fields(store, BOT, GUILD, {"identity.bot_name": "Nova"}, by=OP)


# ── interface probe and install ──────────────────────────────────────────────────────────────────────


class _Tree:
    def add_command(self, *a, **k): ...
    def remove_command(self, *a, **k): ...
    def get_commands(self, *a, **k): return []
    async def sync(self, *, guild=None): return []


class _Native:
    def __init__(self, tree=None, dynamic=True):
        self.tree = tree or _Tree()
        if dynamic:
            self.add_dynamic_items = lambda *items: None


def _fake_discord(*, parts=("Label", "FileUpload", "RadioGroup", "Checkbox", "DynamicItem"), command=True):
    ui = types.SimpleNamespace(**{name: type(name, (), {}) for name in parts})
    app = types.SimpleNamespace(**({"Command": type("Command", (), {})} if command else {}))
    return types.SimpleNamespace(ui=ui, app_commands=app)


@pytest.mark.parametrize(("discord", "native", "mode"), [
    (_fake_discord(), _Native(), "full"),
    (_fake_discord(parts=("Label", "DynamicItem")), _Native(), "classic"),
    (_fake_discord(), _Native(dynamic=False), "views"),
    (_fake_discord(parts=("Label",)), _Native(), "views"),
    (_fake_discord(command=False), _Native(), "off"),
    (None, _Native(), "off"),
], ids=["full", "no-modern-parts", "no-add-dynamic-items", "no-dynamic-item-class", "no-command", "no-discord"])
def test_probe_strategies(anchor, discord, native, mode):
    caps = anchor.mod("ui.commands").probe(discord, native)
    assert caps.mode == mode
    assert caps.reason


def test_probe_needs_guild_sync(anchor):
    class OldTree(_Tree):
        async def sync(self):
            return []

    assert anchor.mod("ui.commands").probe(_fake_discord(), _Native(OldTree())).mode == "off"


def test_install_takes_native_bot_id_and_root_and_never_raises(anchor, monkeypatch, caplog):
    import inspect

    commands = anchor.mod("ui.commands")
    assert list(inspect.signature(commands.install).parameters)[:3] == ["native", "bot_id", "root"]
    monkeypatch.setitem(sys.modules, "discord", None)
    caplog.set_level("WARNING", logger="ctx_discord_policy")
    assert commands.install(_Native(), BOT, anchor.home) is None
    assert "discord.py is not importable" in caplog.text

    class Broken(_Native):
        @property
        def guilds(self):
            raise RuntimeError("client in a strange state")

    broken = Broken()
    assert commands.install(broken, BOT, anchor.home, discord_module=_fake_discord()) is None
    assert anchor.mod("ui.items").binding_for(broken) is None


def test_ui_package_imports_without_discord_and_hermes(anchor, monkeypatch):
    monkeypatch.setitem(sys.modules, "discord", None)
    for name in ("ui.perms", "ui.items", "ui.modals", "ui.managed_view", "ui.panels", "ui.pages", "ui.commands",
                 "ui.notify"):
        assert anchor.mod(name)
    panels, perms = anchor.mod("ui.panels"), anchor.mod("ui.perms")
    assert [p.key for p in panels.registered_panels()] == ["identity", "guidance", "channels", "role", "profile",
                                                           "lanes", "operator_lane", "managers"]
    for act in panels.ACTIONS.values():          # every action names a known setting (or derives one)
        assert callable(act.setting) or act.setting in perms.SETTINGS
    for act in panels.MODAL_ACTIONS.values():
        assert act.setting in perms.SETTINGS
        # Forms do not change Hermes' configuration, with one exception: wake words are free text that becomes
        # Hermes' mention patterns, so their form is the operators' and writes through dsp.manage (config_write).
        assert act.setting not in perms.CONFIG_SETTINGS or (act.name, act.setting) == ("m_id_wake", "wake_names")
    removed = {"prog_edit", "prog_set", "wl_channel", "wl_final", "wl_archive", "ln_skills", "ln_knowledge",
               "id_emoji", "id_emoji_std", "id_emoji_off", "id_page", "prof_apply", "prof_adopt", "md_set",
               "activate_ok", "unbind", "unbind_ok", "purge_ok"}
    assert not removed & set(panels.ACTIONS)


def test_every_action_on_a_configuration_setting_mutates(anchor):
    """Every control of a setting that changes Hermes' configuration is refused when the panel's revision is
    stale (the dispatcher checks ``rev`` only for mutating actions)."""
    panels, perms = anchor.mod("ui.panels"), anchor.mod("ui.perms")
    items = anchor.mod("ui.items")
    for act in panels.ACTIONS.values():
        if act.name == "nav":
            continue
        settings = {act.setting(items.Ref(GUILD, act.name, arg)) for arg in ("m.0", "o.0", "g.0")} \
            if callable(act.setting) else {act.setting}
        if settings & perms.CONFIG_SETTINGS:
            assert act.mutates, act.name


# ── activation drafts ────────────────────────────────────────────────────────────────────────────────


def test_drafts_belong_to_one_server_and_one_operator_and_expire(anchor, monkeypatch):
    panels = anchor.mod("ui.panels")
    drafts = panels.Drafts()
    draft = drafts.new(GUILD, OP, role=ROLE)
    assert drafts.get(draft.token, GUILD, OP) is draft
    assert drafts.get(draft.token, "900000000000000003", OP) is None
    assert drafts.get(draft.token, GUILD, "900000000000000012") is None
    assert drafts.get("0000000000", GUILD, OP) is None
    clock = [panels.time.monotonic() + panels.DRAFT_TTL + 1]
    monkeypatch.setattr(panels.time, "monotonic", lambda: clock[0])
    assert drafts.get(draft.token, GUILD, OP) is None
    for _ in range(panels.DRAFT_MAX + 5):
        drafts.new(GUILD, OP)
    assert len(drafts._drafts) <= panels.DRAFT_MAX


# ── the preview of a configuration change writes nothing ────────────────────────────────────────────


@pytest.fixture
def world(anchor, tmp_path, monkeypatch):
    from dsp import config, hermes_api

    w = World(root=tmp_path / "root")
    w.root.mkdir()
    w.write("default", {"model": {"default": "m"}})
    w.make_profile("members", member_profile_config())
    w.make_profile("wide", {"plugins": {"enabled": ["another_plugin"]}})
    w.install(monkeypatch, hermes_api)
    config.set_reader(lambda home, key, default: {"operators": [OP]}.get(key, default))
    yield w
    config.set_reader(None)


def _binding(anchor, world):
    return types.SimpleNamespace(bot_id=BOT, root=world.root, store=anchor.mod("manage").store(world.root))


def test_preview_of_an_activation_writes_nothing_and_reports_phase_a(anchor, world):
    view = anchor.mod("ui.managed_view")
    binding = _binding(anchor, world)
    before = (world.text("default"), world.text("members"))
    report = view.preview(binding, view.activation(BOT, GUILD, role=ROLE, members="members"))
    assert any(f"ctx_discord_policy:server:{GUILD}:members" in line for line in report.lines())
    assert report.pending[GUILD] == "waiting for an operator to finish the activation"
    assert report.checks["members"].ok
    assert (world.text("default"), world.text("members")) == before
    assert not binding.store.path.exists() and world.writes == []


def test_preview_refuses_what_the_real_run_refuses(anchor, world):
    view = anchor.mod("ui.managed_view")
    apply = anchor.mod("managed.apply")
    binding = _binding(anchor, world)
    with pytest.raises(apply.Refused, match="wide"):
        view.preview(binding, view.activation(BOT, GUILD, role=ROLE, members="wide"))
    world.managed = "a package manager"
    with pytest.raises(apply.Refused, match="managed by a package manager"):
        view.preview(binding, view.nothing)
    world.managed = None
    with pytest.raises(anchor.mod("store.schema").SchemaError):
        view.preview(binding, view.guild_fields(BOT, GUILD, {"admission.member_role": ROLE}))   # not configured
    assert world.writes == []


def test_members_line_and_check_line(anchor):
    view = anchor.mod("ui.managed_view")
    apply = anchor.mod("managed.apply")
    restricted = anchor.mod("managed.restricted")
    report = apply.Report(admitted=[GUILD], let_in=[GUILD],
                          pending={"900000000000000003": "restart the gateway, then finish"})
    assert view.members_line(report, GUILD, "active") == "let in"
    assert view.members_line(report, "900000000000000003", "pending") == "not let in yet: restart the gateway, then finish"
    assert view.members_line(apply.Report(), GUILD, "paused").startswith("not let in: the policy is paused")
    assert view.members_line(None, GUILD, "active").startswith("unknown")
    # What Hermes' configuration holds decides, not the policy file: a pause whose write failed ...
    held = view.members_line(apply.Report(let_in=[GUILD]), GUILD, "paused")
    assert held.startswith("⚠️ still let in by Hermes' configuration, although the policy is paused here")
    assert "Apply configuration" in held
    # ... and a finish whose write failed.
    owed = view.members_line(apply.Report(admitted=[GUILD]), GUILD, "active")
    assert owed.startswith("not let in yet: Hermes' configuration does not hold it yet") and "Apply configuration" in owed
    assert view.check_line(restricted.ProfileCheck("x")) == "passes the member-profile check"
    line = view.check_line(restricted.ProfileCheck("x", ("a" * 200, "b")))
    assert line.startswith("2 findings: a") and len(line) == 100
    assert view.problem_text(apply.Refused(["one", "two"])) == "one; two"


def test_a_damaged_ledger_is_answered_with_what_to_do_not_as_an_unexpected_error(anchor, tmp_path):
    """A damaged ``managed.json`` stops every write of Hermes' configuration: ``/policy`` answers that with the
    reason and the next step (restore it), like any other expected refusal, without the host's path."""
    view = anchor.mod("ui.managed_view")
    ledger = anchor.mod("managed.ledger")
    (tmp_path / ledger.FILENAME).write_text("{", encoding="utf-8")
    with pytest.raises(view.EXPECTED) as caught:
        ledger.load(tmp_path)
    text = view.problem_text(caught.value)
    assert "managed.json" in text and "restore" in text and str(tmp_path) not in text
    assert "nothing" in text


# ── activation request throttle ──────────────────────────────────────────────────────────────────────


def test_activation_requests_once_per_day_per_server(anchor, tmp_path):
    requests = anchor.mod("ui.commands").ActivationRequests(tmp_path / "requests.json")
    assert requests.claim(BOT, GUILD, now=1000.0) == (True, None)
    assert requests.claim(BOT, GUILD, now=1000.0 + 3600) == (False, 1000.0)
    assert requests.claim(BOT, "900000000000000003", now=1001.0)[0]       # another server
    assert requests.claim(BOT, GUILD, now=1000.0 + 86400)[0]               # a day later
    requests.release(BOT, GUILD)
    assert requests.claim(BOT, GUILD, now=1000.0 + 86401)[0]
    assert oct((tmp_path / "requests.json").stat().st_mode & 0o777) == "0o600"
    (tmp_path / "requests.json").write_text("not json")
    assert requests.claim(BOT, GUILD, now=5.0)[0]                          # damaged file: start over


def test_activation_request_claims_are_exclusive_across_threads(anchor, tmp_path):
    import threading

    commands = anchor.mod("ui.commands")
    for round_ in range(30):
        requests = commands.ActivationRequests(tmp_path / f"r{round_}.json")
        barrier = threading.Barrier(4)
        results = []

        def claim(guild):
            barrier.wait()
            results.append((guild, requests.claim(BOT, guild, now=1000.0)[0]))

        threads = [threading.Thread(target=claim, args=(g,)) for g in (GUILD, GUILD, "900000000000000003",
                                                                       "900000000000000003")]
        for t in threads:
            t.start()
        for t in threads:
            t.join()
        assert sorted(results) == sorted([(GUILD, True), (GUILD, False), ("900000000000000003", True),
                                          ("900000000000000003", False)]), results
        stored = json.loads((tmp_path / f"r{round_}.json").read_text())
        assert set(stored) == {f"{BOT}:{GUILD}", f"{BOT}:900000000000000003"}   # no lost entry
