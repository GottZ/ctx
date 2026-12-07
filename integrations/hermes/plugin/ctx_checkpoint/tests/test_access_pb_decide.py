"""P-B (design 02 §3.1, §3.2, §3.6, §4.1 steps 1-2, §4.2 table): detection, the field schema, the
decision table and the markers. Red on S1: ``access_supported``/``decide``/``parse_fields``/markers
are stubs and ``register`` registers no fields. Aligned to the core PR's code: ``initialize`` always
gets the five access kwargs, ``access_group_restricted`` is the group's (the draft had no
restriction in V5, VB-11)."""

from __future__ import annotations

import json
import logging
import re

import pytest
from fakes import access_host as ah

pytestmark = pytest.mark.access_cluster("P-B")

_PKG = ah.load_plugin("ctx_checkpoint_access_pb")
acc = ah.plugin_module(_PKG, "memory.access")

K, M = "t:d111-k", "t:d111-members"
RESTRICTED_FIELDS = {"key": "CTX_KEY_111_MEMBERS", "tenant": "t", "read": [K], "write": M, "base_blocks": ["b1"]}
OPS_FIELDS = {"key": "CTX_KEY_OPS", "read": [K], "write": "t:d111-ops"}


def _settings(**overrides):
    return {**dict(acc.SETTINGS_DEFAULTS), **overrides}


def _init(platform="discord", agent_context="primary", **v5):
    return {"platform": platform, "agent_context": agent_context, "hermes_home": "/h/profiles/members", **v5}


def _decide(init, *, current=None, parent=None, markers=None, v8=True, **settings):
    return acc.decide(init, current, parent, _settings(**settings), markers or acc.Markers(), v8)


def _group_init(fields, *, restricted=True, truth_filter=False):
    return _init(
        **ah.v5_kwargs(
            scope_id="111", group="members", group_restricted=restricted, fields=fields, truth_filter=truth_filter
        )
    )


# -- register(ctx): detection (V8b), fields (V3) -------------------------------------------------


def test_register_on_a_host_with_v8_registers_the_schema(monkeypatch):
    host = ah.install(monkeypatch, v8=True)
    collector = host.collector()
    _PKG.register(collector)
    assert collector.access_fields == [acc.SCHEMA]
    assert collector.called("register_memory_provider") == 1


@pytest.mark.s1_green
def test_register_on_a_host_without_v8_calls_nothing_new_and_warns_nothing(monkeypatch, caplog):
    """Guard: the collector answers every ``register_*``; detection reads the class, so a pre-PR
    host sees no call and no WARNING."""
    host = ah.install(monkeypatch, v8=False)
    collector = host.collector()
    with caplog.at_level(logging.WARNING):
        _PKG.register(collector)
    assert collector.called("register_access_fields") == 0
    assert collector.called("register_hook") == 0
    assert collector.called("register_memory_provider") == 1
    assert not [r for r in caplog.records if r.levelno >= logging.WARNING]


def test_access_supported_reads_the_public_class(monkeypatch):
    ah.install(monkeypatch, v8=True)
    assert acc.access_supported() is True
    ah.install(monkeypatch, v8=False)
    assert acc.access_supported() is False


@pytest.mark.s1_green
def test_schema_fits_the_core_rules():
    assert 0 < len(acc.SCHEMA) <= ah.MAX_FIELDS
    for name, spec in acc.SCHEMA.items():
        assert re.match(ah.FIELD_NAME, name), name
        assert set(spec) <= ah.SPEC_KEYS - {"default"}, (name, spec)
        assert spec["type"] in ah.FIELD_TYPES, (name, spec)
        assert "Not set" in spec.get("description", ""), name


# -- current_access (V6a) and the init kwargs (V5) -----------------------------------------------


def test_current_access_gives_this_plugins_namespace(monkeypatch):
    ah.install(monkeypatch, v8=True)
    access = ah.make_access(fields=RESTRICTED_FIELDS)
    with ah.turn(access):
        got = acc.current_access()
    assert got is not None
    assert (got.platform, got.scope_id, got.group, got.profile, got.restricted) == (
        "discord",
        "111",
        "members",
        "members",
        True,
    )
    assert dict(got.fields) == RESTRICTED_FIELDS


@pytest.mark.s1_green
def test_current_access_is_none_outside_a_turn_and_without_the_core(monkeypatch):
    ah.install(monkeypatch, v8=True)
    assert acc.current_access() is None
    ah.install(monkeypatch, v8=False)
    assert acc.current_access() is None


def test_context_from_init_takes_the_groups_restriction():
    ctx = acc.context_from_init(_group_init(RESTRICTED_FIELDS, restricted=False))
    assert ctx is not None
    assert (ctx.scope_id, ctx.group, ctx.restricted) == ("111", "members", False)
    assert dict(ctx.fields) == RESTRICTED_FIELDS
    assert acc.context_from_init(_init(**ah.v5_kwargs())) is None


def test_is_strict_follows_the_group_then_profile_then_marker():
    open_group = acc.AccessContext("discord", "111", "ops", "ops", False)
    unknown = acc.AccessContext("discord", "111", "ops", "ops", None)
    assert acc.is_strict(open_group, restricted_profile=False, markers=acc.Markers()) is False
    assert acc.is_strict(unknown, restricted_profile=True, markers=acc.Markers()) is True
    assert acc.is_strict(unknown, restricted_profile=False, markers=acc.Markers(restricted_seen=True)) is True


# -- the decision table (§4.2), one case per row --------------------------------------------------


def test_row1_v8_false_with_restricted_seen_is_off():
    decision = _decide(_init(platform="cli"), v8=False, markers=acc.Markers(restricted_seen=True))
    assert decision.kind == "off"


@pytest.mark.s1_green
def test_row1_v8_false_without_marker_is_the_profile_connection():
    assert _decide(_init(platform="cli"), v8=False).kind == "profile"


def test_row2_group_with_fields_binds_the_group():
    decision = _decide(_group_init(RESTRICTED_FIELDS))
    assert decision.kind == "group"
    assert decision.strict is True
    assert decision.fields is not None
    assert (decision.fields.read, decision.fields.write, decision.fields.tenant) == ((K,), M, "t")


def test_row2_enabled_false_is_off():
    assert _decide(_group_init({**RESTRICTED_FIELDS, "enabled": False})).kind == "off"


def test_row2_without_key_restricted_off_unrestricted_governed_unbound():
    no_key = {k: v for k, v in OPS_FIELDS.items() if k != "key"}
    restricted_no_key = {k: v for k, v in RESTRICTED_FIELDS.items() if k != "key"}
    assert _decide(_group_init(restricted_no_key, restricted=True)).kind == "off"
    assert _decide(_group_init(no_key, restricted=False)).kind == "off"
    assert _decide(_group_init(no_key, restricted=False), governed_unbound="profile").kind == "profile"


def test_row3_group_without_fields_restricted_off_unrestricted_governed_unbound():
    assert _decide(_group_init({}, restricted=True)).kind == "off"
    assert _decide(_group_init({}, restricted=False)).kind == "off"
    assert _decide(_group_init({}, restricted=False), governed_unbound="profile").kind == "profile"


@pytest.mark.parametrize("profile", ["members", None])
def test_row4_background_with_a_turn_context_binds_its_group(profile):
    current = acc.AccessContext("discord", "111", "members", profile, True, fields=RESTRICTED_FIELDS)
    decision = _decide(_init(platform="discord", agent_context="primary", **ah.v5_kwargs()), current=current)
    assert decision.kind == "group" and decision.strict is True


def test_row5_restricted_profile_is_off():
    assert _decide(_init(platform="cli", **ah.v5_kwargs(restricted_profile=True))).kind == "off"


def test_row6_restricted_seen_is_off_even_when_the_host_drops_false_values():
    init = _init(platform="cli", **ah.v5_kwargs(restricted_profile=False, truth_filter=True))
    assert "restricted_profile" not in init
    assert _decide(init, markers=acc.Markers(restricted_seen=True)).kind == "off"


def test_row7_messaging_session_without_context_after_governed_seen_is_off():
    init = _init(platform="discord", **ah.v5_kwargs())
    assert _decide(init, markers=acc.Markers(governed_seen=True), ungoverned="profile").kind == "off"


def test_parent_platform_comes_from_the_session_never_from_the_process_env(monkeypatch):
    """Row 7 and ``ungoverned: local`` for forks read the copied ``HERMES_SESSION_PLATFORM`` only
    through ``get_session_env`` and only while the name is not in ``os.environ`` (where
    ``get_session_env`` would answer with the process value)."""
    import gateway.session_context as session_context

    def session_env(name, default=""):
        return "discord" if name == "HERMES_SESSION_PLATFORM" else default

    monkeypatch.setattr(session_context, "get_session_env", session_env)
    monkeypatch.delenv("HERMES_SESSION_PLATFORM", raising=False)
    assert acc.session_parent_platform() == "discord"
    monkeypatch.setenv("HERMES_SESSION_PLATFORM", "discord")
    assert acc.session_parent_platform() is None


def test_row8_auto_is_profile_before_and_local_after_governed_seen():
    discord = _init(platform="discord", **ah.v5_kwargs())
    cli = _init(platform="cli", **ah.v5_kwargs())
    assert _decide(discord).kind == "profile"
    assert _decide(discord, markers=acc.Markers(governed_seen=True)).kind == "off"
    assert _decide(cli, markers=acc.Markers(governed_seen=True)).kind == "profile"


@pytest.mark.parametrize(
    ("platform", "agent_context", "parent", "kind"),
    [
        ("cli", "primary", None, "profile"),
        ("tui", "primary", None, "profile"),
        ("cron", "cron", None, "off"),
        ("api_server", "primary", None, "off"),
        ("discord", "primary", None, "off"),
        ("cli", "subagent", "cli", "profile"),
        ("discord", "subagent", "discord", "off"),
    ],
)
def test_ungoverned_local_admits_local_sessions_only(platform, agent_context, parent, kind):
    init = _init(platform=platform, agent_context=agent_context, **ah.v5_kwargs())
    assert _decide(init, parent=parent, ungoverned="local").kind == kind
    assert _decide(init, parent=parent, ungoverned="off").kind == "off"


# -- fields: forms before any secret --------------------------------------------------------------


def test_parse_fields_accepts_the_restricted_layout():
    parsed = acc.parse_fields(RESTRICTED_FIELDS, scope_id="111", strict=True)
    assert isinstance(parsed, acc.GroupFields), parsed
    assert parsed.recall is None or parsed.recall is False
    assert parsed.base_blocks == ("b1",) and parsed.base_max_chars == 4000 and parsed.enabled is True


@pytest.mark.parametrize(
    ("change", "field", "strict"),
    [
        ({"key": "OPENAI_API_KEY"}, "key", False),
        ({"key": "CTX_KEY_222_MEMBERS"}, "key", True),
        ({"base_url": "HOME_URL"}, "base_url", False),
        ({"read": ["no scope"]}, "read", False),
        ({"read": [f"t:s{i}" for i in range(9)]}, "read", False),
        ({"write": "t:d111-k"}, "write", True),
        ({"tenant": "Bad_Slug"}, "tenant", False),
        ({"base_blocks": [f"b{i}" for i in range(17)]}, "base_blocks", False),
        ({"base_max_chars": 100}, "base_max_chars", False),
    ],
)
def test_parse_fields_names_the_broken_field(change, field, strict):
    assert isinstance(acc.parse_fields(RESTRICTED_FIELDS, scope_id="111", strict=True), acc.GroupFields)
    parsed = acc.parse_fields({**RESTRICTED_FIELDS, **change}, scope_id="111", strict=strict)
    assert isinstance(parsed, acc.FieldError) and parsed.field == field, parsed
    assert str(change[field]) not in parsed.reason


# -- settings and markers (§3.2, §3.6) ------------------------------------------------------------


def test_settings_come_from_config_yaml_never_from_ctx_json(tmp_path):
    (tmp_path / "config.yaml").write_text(
        "memory:\n  ctx_checkpoint:\n    governed_unbound: profile\n    base_timeout_s: 99\n", encoding="utf-8"
    )
    (tmp_path / "ctx.json").write_text(json.dumps({"ungoverned": "off"}), encoding="utf-8")
    settings = acc.load_settings(str(tmp_path))
    assert settings["governed_unbound"] == "profile"
    assert settings["ungoverned"] == "auto"
    assert settings["base_timeout_s"] == 10


def test_markers_only_rise(tmp_path):
    home = str(tmp_path)
    acc.raise_markers(home, restricted_seen=True)
    assert acc.read_markers(home).restricted_seen is True
    acc.raise_markers(home, restricted_seen=False, governed_seen=True)
    assert acc.read_markers(home) == acc.Markers(restricted_seen=True, governed_seen=True)


def test_unreadable_marker_file_counts_as_both_set(tmp_path):
    state = tmp_path / "ctx_state"
    state.mkdir()
    (state / "access-mode.json").write_text("{not json", encoding="utf-8")
    assert acc.read_markers(str(tmp_path)) == acc.Markers(restricted_seen=True, governed_seen=True)
