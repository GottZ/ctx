"""P-B beyond the S1 red tests (design 02 §7.3 row P-B, negatives S1 could not state): what each
protective row decides when its evidence is partial or malformed, the field forms the hook and the
binding share, the bounded settings, the markers under concurrency, the E7 inputs, and the core
imports ``hermes plugins validate`` reports."""

from __future__ import annotations

import json
import logging
import threading
import time
from pathlib import Path

import pytest
from fakes import access_host as ah

pytestmark = pytest.mark.access_cluster("P-B")

_PKG = ah.load_plugin("ctx_checkpoint_access_pb")
acc = ah.plugin_module(_PKG, "memory.access")

K, M = "t:d111-k", "t:d111-members"
RESTRICTED_FIELDS = {"key": "CTX_KEY_111_MEMBERS", "tenant": "t", "read": [K], "write": M, "base_blocks": ["b1"]}
OPS_FIELDS = {"key": "CTX_KEY_OPS", "read": [K], "write": "t:d111-ops"}
OPS_NO_KEY = {"read": [K], "write": "t:d111-ops"}


def _settings(**overrides):
    return {**dict(acc.SETTINGS_DEFAULTS), **overrides}


def _init(platform="discord", agent_context="primary", **v5):
    return {"platform": platform, "agent_context": agent_context, "hermes_home": "/h/profiles/members", **v5}


def _decide(init, *, current=None, parent=None, markers=None, v8=True, **settings):
    return acc.decide(init, current, parent, _settings(**settings), markers or acc.Markers(), v8)


def _group_init(fields, *, restricted=True, truth_filter=False, restricted_profile=False):
    return _init(
        **ah.v5_kwargs(
            scope_id="111",
            group="members",
            group_restricted=restricted,
            fields=fields,
            truth_filter=truth_filter,
            restricted_profile=restricted_profile,
        )
    )


# -- register(ctx) ------------------------------------------------------------------------------


def test_registered_schema_is_plain_dicts_the_core_accepts(monkeypatch):
    host = ah.install(monkeypatch, v8=True)
    collector = host.collector()
    _PKG.register(collector)
    (schema,) = collector.access_fields
    assert type(schema) is dict and all(type(spec) is dict for spec in schema.values())
    for name, spec in schema.items():
        # hermes_cli/access_fields.py: description up to MAX_TEXT (512) characters
        assert len(spec["description"]) <= 512, name


def test_a_failing_field_registration_costs_neither_provider_nor_skill(monkeypatch, caplog):
    host = ah.install(monkeypatch, v8=True)
    collector = host.collector()

    def refuse(schema):
        collector.calls.append(("register_access_fields", (schema,), {}))
        raise ValueError("access group fields of ctx_checkpoint: refused")

    collector.register_access_fields = refuse
    with caplog.at_level(logging.WARNING):
        _PKG.register(collector)
    assert collector.called("register_access_fields") == 1
    assert collector.called("register_memory_provider") == 1
    assert collector.called("register_skill") == 1
    # named: without the fields the core refuses every restricted group on this provider's profiles
    warnings = [r.getMessage() for r in caplog.records if r.levelno >= logging.WARNING]
    assert len(warnings) == 1 and "access-group fields" in warnings[0]


@pytest.mark.s1_green
def test_access_supported_is_false_when_the_public_class_cannot_be_imported(monkeypatch):
    ah.install(monkeypatch, v8=True)
    monkeypatch.setitem(__import__("sys").modules, "hermes_cli.plugins", None)
    assert acc.access_supported() is False


# -- current_access and the init kwargs ---------------------------------------------------------


def test_current_access_hands_out_a_copy_of_its_namespace(monkeypatch):
    ah.install(monkeypatch, v8=True)
    fields = {"read": [K], "write": M}
    access = ah.make_access(fields=fields)
    with ah.turn(access):
        got = acc.current_access()
    access.fields["ctx_checkpoint"]["read"].append("t:d222-k")  # the core's copy changes later
    assert got is not None and list(got.fields["read"]) == [K]
    assert got.admin is False and got.profile == "members"


@pytest.mark.s1_green
def test_current_access_is_none_when_the_core_raises(monkeypatch):
    host = ah.install(monkeypatch, v8=True)

    def broken():
        raise RuntimeError("table unreadable")

    monkeypatch.setattr(host.module, "current_access", broken)
    assert acc.current_access() is None


def test_context_from_init_reads_a_dropped_restriction_as_unknown():
    init = _group_init(OPS_FIELDS, restricted=False, truth_filter=True)
    assert "access_group_restricted" not in init and "restricted_profile" not in init
    ctx = acc.context_from_init({**init, "agent_identity": "ops"})
    assert ctx is not None and ctx.restricted is None and ctx.profile == "ops"
    decision = _decide(init)
    assert decision.kind == "off" and decision.strict is True  # the unrestricted-looking key fails E1


# -- the decision table: protective rows with partial or malformed evidence -----------------------


def test_decide_reads_no_secret_and_names_no_value(monkeypatch):
    host = ah.install(monkeypatch, v8=True, secrets={"CTX_KEY_111_MEMBERS": "ctx_member_secret"})
    bound = _decide(_group_init(RESTRICTED_FIELDS))
    broken = _decide(_group_init({**RESTRICTED_FIELDS, "key": "CTX_KEY_222_MEMBERS"}))
    assert bound.kind == "group" and broken.kind == "off"
    assert host.secrets.total_reads() == 0
    assert "key" in broken.reason and "222" not in broken.reason


@pytest.mark.parametrize(
    "malformed",
    [
        {"access_group": "ops", "access_fields": [["key", "CTX_KEY_OPS"]]},
        {"access_group": "ops", "access_fields": "key=CTX_KEY_OPS"},
        {"access_group": ["ops"], "access_fields": {}},
    ],
)
def test_row2_access_kwargs_of_an_unknown_form_are_off(malformed):
    """Even for a group known to be unrestricted, whose empty fields would follow
    ``governed_unbound``: fields that are no mapping are no proof of "no fields"."""
    init = _init(scope_id="111", access_group_restricted=False, restricted_profile=False, **malformed)
    assert _decide(init, governed_unbound="profile").kind == "off"
    well_formed = _init(scope_id="111", access_group_restricted=False, restricted_profile=False, access_group="ops")
    assert _decide({**well_formed, "access_fields": {}}, governed_unbound="profile").kind == "profile"


def test_row2_an_unknown_field_is_off():
    decision = _decide(_group_init({**OPS_FIELDS, "keys": "CTX_KEY_OPS"}, restricted=False))
    assert decision.kind == "off" and "keys" in decision.reason


def test_row2_unrestricted_group_with_a_key_binds_unstrict():
    decision = _decide(_group_init(OPS_FIELDS, restricted=False))
    assert decision.kind == "group" and decision.strict is False
    assert decision.fields is not None and decision.fields.store == "t:d111-ops"


def test_row4_a_turn_group_of_another_profile_is_off():
    current = acc.AccessContext("discord", "111", "ops", "ops", False, fields=OPS_FIELDS)
    decision = _decide(_init(**ah.v5_kwargs()), current=current, governed_unbound="profile")
    assert decision.kind == "off" and decision.context is current


def test_row4_a_turn_group_of_the_identity_profile_binds():
    current = acc.AccessContext("discord", "111", "ops", "ops", False, fields=OPS_FIELDS)
    init = {**_init(**ah.v5_kwargs()), "agent_identity": "ops", "hermes_home": "/srv/hermes"}
    assert _decide(init, current=current).kind == "group"


def test_row4_without_fields_restricted_off_unrestricted_governed_unbound():
    restricted = acc.AccessContext("discord", "111", "members", None, True)
    unrestricted = acc.AccessContext("discord", "111", "ops", None, False)
    init = _init(**ah.v5_kwargs())
    assert _decide(init, current=restricted, governed_unbound="profile").kind == "off"
    assert _decide(init, current=unrestricted).kind == "off"
    assert _decide(init, current=unrestricted, governed_unbound="profile").kind == "profile"


def test_row4_a_context_of_unknown_restriction_in_an_unknown_profile_is_strict():
    current = acc.AccessContext("discord", "111", "ops", None, None, fields=OPS_FIELDS)
    decision = _decide(_init(), current=current)
    assert decision.kind == "off" and decision.strict is True


def test_row5_comes_before_ungoverned_profile():
    init = _init(platform="cli", **ah.v5_kwargs(restricted_profile=True))
    assert _decide(init, ungoverned="profile").kind == "off"


def test_row7_holds_on_a_host_that_drops_false_values():
    init = _init(platform="discord", **ah.v5_kwargs(truth_filter=True))
    assert "access_group" not in init
    assert _decide(init, markers=acc.Markers(governed_seen=True), ungoverned="profile").kind == "off"


@pytest.mark.parametrize(
    ("platform", "agent_context", "parent", "kind"),
    [
        ("subagent", "subagent", "discord", "off"),
        ("subagent", "subagent", None, "off"),
        ("curator", "subagent", "cli", "profile"),
        ("irc", "primary", None, "off"),
        ("", "primary", None, "off"),
        ("cron", "cron", None, "profile"),
        ("api_server", "primary", None, "profile"),
        ("webhook", "primary", None, "profile"),
    ],
)
def test_row7_closes_messaging_and_unknown_platforms_only(platform, agent_context, parent, kind):
    init = _init(platform=platform, agent_context=agent_context, **ah.v5_kwargs())
    decision = _decide(init, parent=parent, markers=acc.Markers(governed_seen=True), ungoverned="profile")
    assert decision.kind == kind, decision.reason


@pytest.mark.parametrize("parent", [None, "discord", "telegram"])
def test_ungoverned_local_keeps_forks_of_unknown_or_messaging_sessions_off(parent):
    init = _init(platform="subagent", agent_context="subagent", **ah.v5_kwargs())
    assert _decide(init, parent=parent, ungoverned="local").kind == "off"


def test_ungoverned_local_refuses_cron_on_a_local_platform_and_unknown_contexts():
    assert _decide(_init(platform="cli", agent_context="cron"), ungoverned="local").kind == "off"
    assert _decide(_init(platform="cli", agent_context="review"), ungoverned="local").kind == "off"
    assert _decide(_init(platform="cli", agent_context="flush"), ungoverned="local").kind == "profile"


@pytest.mark.parametrize("value", ["locl", "", None, True, "Profile "])
def test_an_unknown_ungoverned_mode_decides_off_never_profile(value):
    """``decide`` takes the settings as ``load_settings`` normalized them; anything else is off."""
    assert _decide(_init(platform="cli"), ungoverned=value).kind == "off"


def test_an_unknown_governed_unbound_mode_is_off():
    assert _decide(_group_init({}, restricted=False), governed_unbound="yes").kind == "off"


@pytest.mark.parametrize("platform", ["cli", "discord", "cron", "api_server"])
@pytest.mark.parametrize("v8", [True, False])
def test_without_access_kwargs_and_markers_the_defaults_keep_0_19_1(platform, v8):
    """No access context: a Hermes without the core PR passes no access kwargs, one with it passes
    them empty (``None``/``False``/``{}``, D5)."""
    init = {"platform": platform, "agent_context": "cron" if platform == "cron" else "primary", "hermes_home": "/h"}
    decision = _decide({**init, **(ah.v5_kwargs() if v8 else {})}, v8=v8)
    assert decision.kind == "profile" and decision.context is None


@pytest.mark.parametrize(("platform", "kind"), [("discord", "off"), ("irc", "off"), ("cli", "profile")])
def test_row7_a_host_with_fields_but_without_access_kwargs_closes_messaging(platform, kind):
    """A host that registers fields (the core then trusts this provider in restricted profiles) but
    tells ``initialize`` nothing about the group cannot have its messaging sessions placed."""
    init = {"platform": platform, "agent_context": "primary", "hermes_home": "/h"}
    assert _decide(init, ungoverned="profile").kind == kind


def test_row6_holds_with_the_explicit_false_the_core_passes():
    init = _init(platform="cli", **ah.v5_kwargs(restricted_profile=False))
    assert init["restricted_profile"] is False
    assert _decide(init, markers=acc.Markers(restricted_seen=True), ungoverned="profile").kind == "off"


@pytest.mark.parametrize(
    ("fields", "restricted_profile", "markers"),
    [
        ({}, True, acc.Markers()),
        (OPS_NO_KEY, True, acc.Markers()),
        ({}, False, acc.Markers(restricted_seen=True)),
        ({}, None, acc.Markers()),
    ],
)
def test_governed_unbound_never_opens_a_profile_that_serves_restricted_groups(fields, restricted_profile, markers):
    """V6: in a profile a restricted group runs in, the provider reads and writes nothing without the
    group's own fields; an unrestricted group there gets no profile connection either."""
    init = _group_init(fields, restricted=False)
    if restricted_profile is None:
        init.pop("restricted_profile")
    else:
        init["restricted_profile"] = restricted_profile
    assert _decide(init, markers=markers, governed_unbound="profile").kind == "off"
    open_init = {**_group_init(fields, restricted=False), "restricted_profile": False}
    assert _decide(open_init, governed_unbound="profile").kind == "profile"


@pytest.mark.parametrize(
    ("current", "parent", "platform"),
    [
        (acc.AccessContext("discord", "111", "members", "members", True), None, "discord"),
        (None, "discord", "discord"),
        (None, None, ""),
        (acc.AccessContext("telegram", "999", "other", "members", True), "discord", "discord"),
    ],
)
def test_a_fork_binds_with_the_groups_platform_not_its_own(current, parent, platform):
    """``delegate_task`` builds its child with ``platform="subagent"``; the access kwargs name none."""
    init = {**_group_init(RESTRICTED_FIELDS), "platform": "subagent", "agent_context": "subagent"}
    decision = _decide(init, current=current, parent=parent)
    assert decision.context is not None and decision.context.platform == platform
    primary = _decide(_group_init(RESTRICTED_FIELDS), current=current, parent=parent)
    assert primary.context is not None and primary.context.platform == "discord"


def test_row1_a_host_with_access_kwargs_but_without_fields_binds_nothing():
    """A core that passes the access kwargs but registers no fields (VB-13 "11a"): V8 is false."""
    restricted = _group_init(RESTRICTED_FIELDS, restricted=True)
    unrestricted = _group_init(OPS_FIELDS, restricted=False)
    assert _decide(restricted, v8=False, governed_unbound="profile").kind == "off"
    assert _decide(unrestricted, v8=False).kind == "off"
    assert _decide(unrestricted, v8=False, governed_unbound="profile").kind == "profile"
    profile_only = _init(platform="cli", **ah.v5_kwargs(restricted_profile=True))
    assert _decide(profile_only, v8=False, ungoverned="profile").kind == "off"


def test_row1_auto_after_governed_seen_closes_messaging_on_a_host_without_v8():
    seen = acc.Markers(governed_seen=True)
    assert _decide(_init(platform="discord"), v8=False, markers=seen).kind == "off"
    assert _decide(_init(platform="cli"), v8=False, markers=seen).kind == "profile"


# -- the markers a build raises ---------------------------------------------------------------------


@pytest.mark.parametrize(
    ("init", "current", "expected"),
    [
        (_group_init(RESTRICTED_FIELDS), None, {"governed_seen": True, "restricted_seen": True}),
        (_group_init({}, restricted=True), None, {"governed_seen": True, "restricted_seen": True}),
        (_group_init(OPS_FIELDS, restricted=False), None, {"governed_seen": True}),
        (_init(platform="cli", **ah.v5_kwargs(restricted_profile=True)), None, {"restricted_seen": True}),
        (_init(platform="cli", **ah.v5_kwargs(restricted_profile=False)), None, {}),
        (
            _init(**ah.v5_kwargs()),
            acc.AccessContext("discord", "111", "ops", "ops", False, fields=OPS_FIELDS),
            {"governed_seen": True},
        ),
    ],
)
def test_seen_markers_follow_the_session_never_lower(init, current, expected):
    decision = _decide(init, current=current)
    assert acc.seen_markers(init, decision) == expected
    assert all(value is True for value in acc.seen_markers(init, decision).values())


# -- field forms ------------------------------------------------------------------------------------


def test_an_empty_read_list_is_no_unset_read():
    """``read: []`` would read the key's whole read set if taken as "not set"."""
    parsed = acc.parse_fields({"key": "CTX_KEY_OPS", "read": []}, scope_id="111", strict=False)
    assert isinstance(parsed, acc.FieldError) and parsed.field == "read"


@pytest.mark.parametrize("name", ["CTX_KEY", "CTX_API_KEY", "CTX_KEY_OPS", "CTX_KEY_111_OPS_2"])
def test_unrestricted_key_names(name):
    assert isinstance(acc.parse_fields({"key": name}, scope_id="111", strict=False), acc.GroupFields)


@pytest.mark.parametrize("name", ["CTX_KEYX", "CTX_KEY_", "ctx_key", "OPENAI_API_KEY", "DISCORD_BOT_TOKEN", 7])
def test_key_names_outside_ctx_are_refused(name):
    parsed = acc.parse_fields({"key": name}, scope_id="111", strict=False)
    assert isinstance(parsed, acc.FieldError) and parsed.field == "key"


@pytest.mark.parametrize(
    ("scope_id", "key"),
    [("111", "CTX_KEY_111_"), ("111", "CTX_KEY_1111_MEMBERS"), ("111", "CTX_KEY_MEMBERS"), ("a:b", "CTX_KEY_A_B_X")],
)
def test_restricted_key_must_name_its_own_server(scope_id, key):
    parsed = acc.parse_fields({**RESTRICTED_FIELDS, "key": key}, scope_id=scope_id, strict=True)
    assert isinstance(parsed, acc.FieldError) and parsed.field == "key"


@pytest.mark.parametrize("name", ["CTX_BASE_URL", "CTX_BASE_URL_EU"])
def test_base_url_names(name):
    assert isinstance(acc.parse_fields({"base_url": name}, scope_id="111", strict=False), acc.GroupFields)


@pytest.mark.parametrize("name", ["CTX_BASE_URLX", "CTX_KEY", "HOME_URL", "ctx_base_url"])
def test_base_url_names_outside_ctx_are_refused(name):
    parsed = acc.parse_fields({"base_url": name}, scope_id="111", strict=False)
    assert isinstance(parsed, acc.FieldError) and parsed.field == "base_url"


@pytest.mark.parametrize(
    ("change", "field"),
    [
        ({"read": [K, K]}, "read"),
        ({"read": []}, "read"),
        ({"read": ["u:d111-k"]}, "read"),
        ({"write": "u:d111-members"}, "write"),
        ({"tenant": None}, "tenant"),
        ({"write": None}, "write"),
        ({"base_blocks": ["b1", "b1"]}, "base_blocks"),
        ({"base_blocks": ["bad id"]}, "base_blocks"),
        ({"base_max_chars": True}, "base_max_chars"),
        ({"base_max_chars": 8001}, "base_max_chars"),
        ({"base_rev": -1}, "base_rev"),
        ({"enabled": "no"}, "enabled"),
        ({"recall": 1}, "recall"),
        ({"capture": "true"}, "capture"),
    ],
)
def test_restricted_forms_name_the_broken_field(change, field):
    parsed = acc.parse_fields({**RESTRICTED_FIELDS, **change}, scope_id="111", strict=True)
    assert isinstance(parsed, acc.FieldError) and parsed.field == field, parsed


def test_restricted_groups_never_store_and_unset_values_stay_unset():
    parsed = acc.parse_fields({**RESTRICTED_FIELDS, "store": K}, scope_id="111", strict=True)
    assert isinstance(parsed, acc.GroupFields)
    assert parsed.store == "" and parsed.recall is None and parsed.capture is None and parsed.base_rev == 0
    open_parsed = acc.parse_fields({"key": "CTX_KEY_OPS"}, scope_id="111", strict=False)
    assert isinstance(open_parsed, acc.GroupFields) and open_parsed.read == () and open_parsed.store == ""


@pytest.mark.parametrize(
    ("url", "ok"),
    [
        ("https://ctx.example.org", True),
        ("https://ctx.example.org:8443/base", True),
        ("http://ctx.example.org", False),
        ("https://user:pass@ctx.example.org", False),
        ("https://ctx.example.org/?k=v", False),
        ("https://ctx.example.org/#x", False),
        (" https://ctx.example.org", False),
        ("https://", False),
        ("https://ctx.example.org:0", False),
        ("", False),
    ],
)
def test_valid_base_url(url, ok):
    assert acc.valid_base_url(url) is ok


# -- settings ---------------------------------------------------------------------------------------


def _config(home: Path, body: str) -> str:
    (home / "config.yaml").write_text("memory:\n  ctx_checkpoint:\n" + body, encoding="utf-8")
    return str(home)


def test_yaml_off_is_off_not_unknown(tmp_path, caplog):
    with caplog.at_level(logging.WARNING):
        settings = acc.load_settings(_config(tmp_path, "    ungoverned: off\n    governed_unbound: off\n"))
    assert (settings["ungoverned"], settings["governed_unbound"]) == ("off", "off")
    assert not caplog.records


def test_an_unknown_mode_is_off_with_one_warning(tmp_path, caplog):
    home = _config(tmp_path, "    ungoverned: locl-typo\n")
    with caplog.at_level(logging.WARNING):
        assert acc.load_settings(home)["ungoverned"] == "off"
        assert acc.load_settings(home)["ungoverned"] == "off"
    assert len([r for r in caplog.records if "ungoverned" in r.getMessage()]) == 1


def test_restricted_allow_keeps_only_recall_and_capture(tmp_path):
    settings = acc.load_settings(_config(tmp_path, "    restricted_allow: [CAPTURE, bogus, recall]\n"))
    assert settings["restricted_allow"] == ("recall", "capture")
    scalar = tmp_path / "scalar"
    scalar.mkdir()
    assert acc.load_settings(_config(scalar, "    restricted_allow: recall\n"))["restricted_allow"] == ()


def test_numbers_are_clamped_and_non_numbers_are_defaults(tmp_path):
    settings = acc.load_settings(
        _config(tmp_path, "    base_workers: 0\n    base_cache_s: 'soon'\n    verify_timeout_s: true\n")
    )
    assert settings["base_workers"] == 1
    assert settings["base_cache_s"] == acc.SETTINGS_DEFAULTS["base_cache_s"]
    assert settings["verify_timeout_s"] == acc.SETTINGS_DEFAULTS["verify_timeout_s"]


def test_a_missing_config_gives_the_defaults(tmp_path):
    assert dict(acc.load_settings(str(tmp_path))) == dict(acc.SETTINGS_DEFAULTS)


def test_an_unreadable_config_gives_the_strict_settings(tmp_path):
    (tmp_path / "config.yaml").write_text("memory: [unclosed\n", encoding="utf-8")
    settings = acc.load_settings(str(tmp_path))
    assert (settings["ungoverned"], settings["governed_unbound"], settings["restricted_allow"]) == ("off", "off", ())


@pytest.mark.parametrize(
    ("text", "strict"),
    [
        ("memory:\n  ctx_checkpoint: local\n", True),
        ("memory:\n  ctx_checkpoint: [ungoverned, profile]\n", True),
        ("memory: ctx_checkpoint\n", True),
        ("memory:\n  ctx_checkpoint:\n", False),
        ("memory:\n", False),
    ],
)
def test_a_settings_section_of_another_form_gives_the_strict_settings(tmp_path, text, strict):
    (tmp_path / "config.yaml").write_text(text, encoding="utf-8")
    settings = acc.load_settings(str(tmp_path))
    assert settings["ungoverned"] == ("off" if strict else "auto")


def test_the_plugins_form_and_ctx_json_set_nothing(tmp_path):
    (tmp_path / "config.yaml").write_text(
        "plugins:\n  entries:\n    ctx_checkpoint:\n      settings:\n        ungoverned: profile\n", encoding="utf-8"
    )
    (tmp_path / "ctx.json").write_text(json.dumps({"governed_unbound": "profile"}), encoding="utf-8")
    settings = acc.load_settings(str(tmp_path))
    assert (settings["ungoverned"], settings["governed_unbound"]) == ("auto", "off")


def test_the_current_home_is_read_through_hermes_config(_isolated_hermes_home):
    home = _config(_isolated_hermes_home, "    ungoverned: local\n    base_workers: 99\n")
    settings = acc.load_settings(home)
    assert settings["ungoverned"] == "local" and settings["base_workers"] == 32


# -- markers ----------------------------------------------------------------------------------------


def test_raising_a_set_marker_writes_nothing(tmp_path):
    home = str(tmp_path)
    acc.raise_markers(home)
    assert not (tmp_path / "ctx_state").exists()
    acc.raise_markers(home, governed_seen=True)
    path = tmp_path / "ctx_state" / "access-mode.json"
    first = path.read_text(encoding="utf-8")
    time.sleep(1.1)
    acc.raise_markers(home, governed_seen=True)
    assert path.read_text(encoding="utf-8") == first
    assert json.loads(first)["governed_seen"] is True and json.loads(first)["restricted_seen"] is False


def test_concurrent_raises_lose_no_marker(tmp_path, monkeypatch):
    home = str(tmp_path)
    real = acc.read_markers
    calls = {"n": 0}

    def slow_read(path_home):
        markers = real(path_home)
        calls["n"] += 1
        time.sleep(0.05)  # widen the read-modify-write window
        return markers

    monkeypatch.setattr(acc, "read_markers", slow_read)
    threads = [
        threading.Thread(target=acc.raise_markers, args=(home,), kwargs={"restricted_seen": True}),
        threading.Thread(target=acc.raise_markers, args=(home,), kwargs={"governed_seen": True}),
    ]
    for thread in threads:
        thread.start()
    for thread in threads:
        thread.join()
    assert real(home) == acc.Markers(restricted_seen=True, governed_seen=True)


def test_an_unknown_marker_name_is_a_programming_error(tmp_path):
    with pytest.raises(ValueError):
        acc.raise_markers(str(tmp_path), restricted=True)


@pytest.mark.parametrize(
    "content",
    ["{}", '{"restricted_seen": "no", "governed_seen": 0}', "[]", '"x"', "{" + " " * 70_000 + "}"],
)
def test_marker_files_of_unknown_form_count_as_set(tmp_path, content):
    (tmp_path / "ctx_state").mkdir()
    (tmp_path / "ctx_state" / "access-mode.json").write_text(content, encoding="utf-8")
    assert acc.read_markers(str(tmp_path)) == acc.Markers(restricted_seen=True, governed_seen=True)


def test_a_marker_path_that_is_no_file_counts_as_set(tmp_path):
    (tmp_path / "ctx_state" / "access-mode.json").mkdir(parents=True)
    assert acc.read_markers(str(tmp_path)) == acc.Markers(restricted_seen=True, governed_seen=True)


def test_an_unwritable_marker_is_a_warning_not_an_error(tmp_path, caplog, monkeypatch):
    def full_disk(path, markers):
        raise OSError(28, "No space left on device")

    monkeypatch.setattr(acc, "_write_markers", full_disk)
    with caplog.at_level(logging.WARNING):
        acc.raise_markers(str(tmp_path), restricted_seen=True)
    assert any("marker" in r.getMessage() for r in caplog.records)
    assert acc.read_markers(str(tmp_path)) == acc.Markers()


def test_a_marker_file_that_cannot_be_read_needs_no_raise(tmp_path, monkeypatch):
    """An unreadable file already counts as both set: raising writes nothing over it."""
    (tmp_path / "ctx_state").write_text("a file where the directory belongs", encoding="utf-8")
    monkeypatch.setattr(acc, "_write_markers", lambda path, markers: pytest.fail("no write expected"))
    acc.raise_markers(str(tmp_path), restricted_seen=True, governed_seen=True)


@pytest.mark.skipif(acc.fcntl is None, reason="process lock only on this platform")
def test_a_busy_marker_lock_writes_nothing_unserialized(tmp_path, monkeypatch, caplog):
    import fcntl

    monkeypatch.setattr(acc, "_MARKERS_LOCK_WAIT_S", 0.2)
    (tmp_path / "ctx_state").mkdir()
    holder = open(tmp_path / "ctx_state" / "access-mode.lock", "a+")  # noqa: SIM115 - held across the calls
    try:
        fcntl.flock(holder.fileno(), fcntl.LOCK_EX)
        with caplog.at_level(logging.WARNING):
            acc.raise_markers(str(tmp_path), restricted_seen=True)
        assert not (tmp_path / "ctx_state" / "access-mode.json").exists()
        assert any("marker" in r.getMessage() for r in caplog.records)
        with pytest.raises(OSError):
            acc.reset_markers(str(tmp_path), governed=True)
    finally:
        holder.close()
    acc.raise_markers(str(tmp_path), restricted_seen=True)
    assert acc.read_markers(str(tmp_path)).restricted_seen is True


def test_reset_lowers_only_the_named_marker_even_from_an_unreadable_file(tmp_path):
    (tmp_path / "ctx_state").mkdir()
    (tmp_path / "ctx_state" / "access-mode.json").write_text("{broken", encoding="utf-8")
    acc.reset_markers(str(tmp_path), restricted=True)
    assert acc.read_markers(str(tmp_path)) == acc.Markers(restricted_seen=False, governed_seen=True)
    acc.reset_markers(str(tmp_path), governed=True)
    assert acc.read_markers(str(tmp_path)) == acc.Markers()


# -- E7 inputs --------------------------------------------------------------------------------------


def _profile(home: Path, toolsets: str, env: str | None) -> str:
    (home / "config.yaml").write_text(f"platform_toolsets:\n  discord: {toolsets}\n", encoding="utf-8")
    if env is not None:
        (home / ".env").write_text(env, encoding="utf-8")
    return str(home)


def test_e7_inputs_are_names_and_the_saved_list(tmp_path):
    env = "CTX_KEY_111_MEMBERS=ctx_secret_one\nexport CTX_KEY_222_MEMBERS='ctx_secret_two'\n# CTX_KEY_333_X=y\n"
    got = acc.e7_inputs(_profile(tmp_path, "[web, file]", env), "discord")
    assert got == (("CTX_KEY_111_MEMBERS", "CTX_KEY_222_MEMBERS"), ("web", "file"))
    assert "ctx_secret" not in repr(got)


def test_e7_inputs_read_the_text_form_older_hermes_saved(tmp_path):
    got = acc.e7_inputs(_profile(tmp_path, '\'["web", "terminal"]\'', ""), "discord")
    assert got == ((), ("web", "terminal"))


def test_e7_inputs_without_a_saved_list_or_a_readable_config_fail(tmp_path):
    assert acc.e7_inputs(_profile(tmp_path, "[web]", None), "telegram") is None
    assert acc.e7_inputs(_profile(tmp_path, "hermes-discord", None), "discord") is None
    broken = tmp_path / "broken"
    broken.mkdir()
    (broken / "config.yaml").write_text("platform_toolsets: [unclosed\n", encoding="utf-8")
    assert acc.e7_inputs(str(broken), "discord") is None


def test_e7_inputs_with_an_unreadable_env_fail(tmp_path):
    """Hermes' tokenizer answers an unreadable ``.env`` with no names; E7 must not see "no keys"."""
    home = _profile(tmp_path, "[web]", None)
    (tmp_path / ".env").mkdir()
    assert acc.e7_inputs(home, "discord") is None


def test_e7_inputs_without_an_env_file_have_no_names(tmp_path):
    assert acc.e7_inputs(_profile(tmp_path, "[web]", None), "discord") == ((), ("web",))


# -- the core imports hermes plugins validate reports ------------------------------------------------

# ``hermes plugins validate`` for ctx_checkpoint 0.19.1 (pinned Hermes): these private core modules
# and nothing else. Access groups reach the host through the published plugin API only. Since
# 0.20.1 the one function of tools.mcp_tool_registration (``_connection_identity``) is imported from
# its two later homes too, newest first, each as a literal import the validator sees (GottZ/ctx#579):
# two more findings, no other name. Likewise the one name of tools.interrupt (``acting_for_tid``,
# memory/mcp_client.py) is imported from its later home tools.context first, so the engine does not
# depend on Hermes' compat finder: one more finding, no other name. Since 0.21.8 the function Hermes
# names its MCP tools with (``mcp_prefixed_tool_name``, memory/mcp_client.py) is asked instead of
# copied, from its two homes (GottZ/ctx#965): two more findings, one more name.
BASELINE_PRIVATE_IMPORT_MODULES = frozenset(
    {
        "tools.mcp.handlers",
        "tools.mcp.registration",
        "tools.mcp_tool_registration",
        "plugins.memory.config_schema",
        "tools.context",
        "tools.interrupt",
        "tools.mcp.schema",
        "tools.mcp_tool_schema",
        "hermes_cli.mcp_config",
    }
)


@pytest.mark.s1_green
def test_validate_reports_no_private_core_import_beyond_0_19_1():
    private_imports = pytest.importorskip("hermes_cli.plugin_validate_private_imports")
    findings = private_imports.private_import_findings(ah.PLUGIN_DIR)
    assert len(findings) <= 17, findings
    modules = {line.split(" ", 1)[1].rsplit(".", 1)[0] for line in findings}
    assert modules <= BASELINE_PRIVATE_IMPORT_MODULES, findings
