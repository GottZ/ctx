"""P-E beyond the S1 tests (design 02 §3.6, §4.7, §7.3 row P-E): the per-binding status files and what
``hermes memory status`` makes of them, ``access status``/``check``/``provision``/``reset-marker``
against the fake ctx server and the fake host surface, and the record of messaging sessions without an
access group (formerly DP-23)."""

from __future__ import annotations

import json
import os
import re
import stat
import time

import hermes_yaml
import pytest
from fakes import access_host as ah

pytestmark = pytest.mark.access_cluster("P-E")

_PKG = ah.load_plugin("ctx_checkpoint_access_pe_rules")
st = ah.plugin_module(_PKG, "memory.status")
cli = ah.plugin_module(_PKG, "memory.access_cli")
acc = ah.plugin_module(_PKG, "memory.access")
nar = ah.plugin_module(_PKG, "memory.narrowing")
Provider = _PKG.CtxCheckpointMemoryProvider

ADMIN_KEY = "ctx_admin_MARKED_FAKE_KEY_do_not_store"
PROFILE_KEY = "ctx_profile_key_of_the_operator"
MEMBER_KEY = "ctx_member_key_of_server_111"
A_K, A_MEMBERS = "t:d111-k", "t:d111-members"
LABEL = "hermes:discord:111:members"
BOUND = {
    "state": "bound",
    "rules": {},
    "key_digest": "0123456789abcdef",
    "tenant_slug": "t",
    "read": [A_K],
    "write": A_MEMBERS,
}
OFF = {**BOUND, "state": "off: E4", "rules": {"E4": f"label {LABEL}"}}


def _text(root):
    return "\n".join(p.read_text(encoding="utf-8", errors="replace") for p in root.rglob("*") if p.is_file())


def _home(tmp_path, name="members", *, config="platform_toolsets:\n  discord: [web]\n"):
    home = tmp_path / "profiles" / name
    home.mkdir(parents=True)
    (home / "config.yaml").write_text(config, encoding="utf-8")
    return home


def _run(home, *argv):
    return cli.run_access(list(argv), hermes_home=str(home))


# -- status files ---------------------------------------------------------------------------------


def test_a_binding_s_file_is_rewritten_only_when_its_state_changes(tmp_path):
    st.record_access(str(tmp_path), "discord", "111", "members", OFF)
    path = tmp_path / "ctx_state" / "access" / "discord-111-members.json"
    first = path.stat()
    assert stat.S_IMODE(first.st_mode) == 0o600
    st.record_access(str(tmp_path), "discord", "111", "members", dict(OFF))
    assert path.stat().st_ino == first.st_ino and path.stat().st_mtime_ns == first.st_mtime_ns
    st.record_access(str(tmp_path), "discord", "111", "members", BOUND)
    assert path.stat().st_ino != first.st_ino
    (row,) = st.read_access(str(tmp_path))
    assert row["state"] == "bound" and row["rules"] == {}


def test_the_status_file_keeps_only_display_fields(tmp_path):
    st.record_access(
        str(tmp_path),
        "discord",
        "111",
        "members",
        {**OFF, "key_digest": "ctx_not_a_digest_but_a_key", "api_key": "ctx_api_key_value", "token": PROFILE_KEY},
    )
    (row,) = st.read_access(str(tmp_path))
    text = _text(tmp_path)
    assert "ctx_api_key_value" not in text and PROFILE_KEY not in text and "ctx_not_a_digest" not in text
    assert row["key_digest"] == "" and row["platform"] == "discord" and row["scope_id"] == "111"


@pytest.mark.parametrize("scope_id", ["../../escape", "a/b", "..", ""])
def test_a_status_file_never_leaves_the_access_directory(tmp_path, scope_id):
    st.record_access(str(tmp_path / "home"), "discord", scope_id, "members", OFF)
    files = [p for p in tmp_path.rglob("*") if p.is_file() and p.suffix == ".json"]
    assert len(files) == 1 and files[0].parent == tmp_path / "home" / "ctx_state" / "access"
    (row,) = st.read_access(str(tmp_path / "home"))
    assert row["scope_id"] == scope_id


def test_unreadable_and_foreign_status_files_are_skipped(tmp_path):
    st.record_access(str(tmp_path), "discord", "111", "members", BOUND)
    folder = tmp_path / "ctx_state" / "access"
    (folder / "broken.json").write_text("{not json", encoding="utf-8")
    (folder / "list.json").write_text("[1, 2]", encoding="utf-8")
    (folder / "huge.json").write_text(json.dumps({"state": "x" * 100_000}), encoding="utf-8")
    assert [row["scope_id"] for row in st.read_access(str(tmp_path))] == ["111"]


def test_bindings_are_listed_by_platform_server_and_profile(tmp_path):
    for platform, scope_id, profile in (("slack", "9", "a"), ("discord", "222", "b"), ("discord", "111", "c")):
        st.record_access(str(tmp_path), platform, scope_id, profile, BOUND)
    rows = st.read_access(str(tmp_path))
    assert [(r["platform"], r["scope_id"], r["profile"]) for r in rows] == [
        ("discord", "111", "c"),
        ("discord", "222", "b"),
        ("slack", "9", "a"),
    ]


# -- hermes memory status -----------------------------------------------------------------------------


@pytest.fixture
def operator(fake_ctx, monkeypatch, tmp_path):
    fake_ctx.add_key(secret=PROFILE_KEY, tenant="t", home="t:main", label="operator", role="admin")
    ah.install(monkeypatch, v8=True, secrets={"CTX_KEY": PROFILE_KEY, "CTX_BASE_URL": fake_ctx.url})
    home = _home(tmp_path, "operator")
    monkeypatch.setenv("HERMES_HOME", str(home))
    return fake_ctx, home


@pytest.mark.s1_green
def test_memory_status_without_access_groups_is_as_before(operator):
    _fake, _home = operator
    status = Provider(config={"transport": "rest"}).get_status_config({})
    assert status["ok"] is True and status["summary"].startswith("✓ Connected")
    assert not [key for key in status if key.startswith("access")]


def test_memory_status_is_not_connected_while_a_group_binding_is_off(operator):
    _fake, home = operator
    st.record_access(str(home), "discord", "111", "members", OFF)
    st.record_access(str(home), "discord", "222", "members", BOUND)
    status = Provider(config={"transport": "rest"}).get_status_config({})
    assert status["ok"] is False
    assert not status["summary"].startswith("✓") and "1 of 2" in status["summary"]
    assert "discord:111" in status["access_off"] and "E4" in status["access_off"]
    assert "1 bound" in status["access_groups"]


def test_memory_status_on_mcp_is_not_connected_while_a_group_binding_is_off(operator, monkeypatch):
    _fake, home = operator
    (home / "config.yaml").write_text(
        "memory:\n  ctx_checkpoint:\n    transport: mcp\nmcp_servers:\n  ctx:\n    url: http://127.0.0.1:1/mcp\n",
        encoding="utf-8",
    )
    monkeypatch.setattr(st, "probe_server", lambda name, entry, timeout: ["search", "get", "store"])
    provider = Provider(config={"transport": "mcp"})
    assert provider.get_status_config({})["ok"] is True
    st.record_access(str(home), "discord", "111", "members", OFF)
    status = provider.get_status_config({})
    assert status["ok"] is False and not status["summary"].startswith("✓")
    assert "discord:111" in status["access_off"]


def test_memory_status_does_not_count_a_group_without_ctx_by_its_fields_as_a_fault(operator):
    _fake, home = operator
    for row, reason in enumerate(
        ("enabled is false", "group without fields; governed_unbound off", "restricted group without fields"), start=2
    ):
        st.record_access(str(home), "discord", str(row), "members", {**BOUND, "state": f"off: row {row}: {reason}"})
    st.record_access(str(home), "discord", "111", "members", BOUND)
    status = Provider(config={"transport": "rest"}).get_status_config({})
    assert status["ok"] is True and status["summary"].startswith("✓")
    assert "1 bound" in status["access_groups"] and "3 without ctx" in status["access_groups"]


def test_the_status_classes_follow_the_decision_table_s_own_reasons():
    """The reasons ``access.decide`` gives a group that has no ctx by its fields are the ones the status
    counts as no fault; every other off is one."""
    context = acc.AccessContext("discord", "111", "members", "members", True)
    unbound = acc.AccessContext("discord", "111", "ops", "ops", False)
    settings = dict(acc.SETTINGS_DEFAULTS)
    reasons = [
        acc.decide(
            {
                "access_group": "members",
                "access_group_restricted": True,
                "access_fields": {},
                "scope_id": "111",
                "restricted_profile": True,
                "platform": "discord",
            },
            None,
            None,
            settings,
            acc.Markers(),
            True,
        ).reason,
        acc.decide(
            {
                "access_group": "ops",
                "access_group_restricted": False,
                "access_fields": {},
                "scope_id": "111",
                "restricted_profile": False,
                "platform": "discord",
            },
            None,
            None,
            settings,
            acc.Markers(),
            True,
        ).reason,
        acc.decide(
            {
                "access_group": "members",
                "access_group_restricted": True,
                "scope_id": "111",
                "platform": "discord",
                "access_fields": {"enabled": False},
                "restricted_profile": True,
            },
            None,
            None,
            settings,
            acc.Markers(),
            True,
        ).reason,
    ]
    assert context and unbound
    assert [st.access_class({"state": f"off: {reason}"}) for reason in reasons] == ["unset"] * 3
    assert st.access_class({"state": "bound"}) == "bound"
    for fault in (
        "off: E4",
        "off: proof pending: the ctx server gave no answer",
        "off: row 2: field read: x",
        "off: trip wire: …",
        "off: row 2: group without fields; a restricted group runs in this profile",
    ):
        assert st.access_class({"state": fault}) == "off", fault


def test_memory_status_of_a_profile_without_its_own_key_is_healthy_when_its_groups_are_bound(
    fake_ctx, monkeypatch, tmp_path
):
    ah.install(monkeypatch, v8=True, secrets={"CTX_BASE_URL": fake_ctx.url})
    home = _home(tmp_path, config="memory:\n  ctx_checkpoint:\n    ungoverned: local\n")
    monkeypatch.setenv("HERMES_HOME", str(home))
    st.record_access(str(home), "discord", "111", "members", BOUND)
    status = Provider(config={"transport": "rest"}).get_status_config({})
    assert status["ok"] is True and status["summary"].startswith("✓") and "1 bound" in status["summary"]
    st.record_access(str(home), "discord", "222", "members", OFF)
    status = Provider(config={"transport": "rest"}).get_status_config({})
    assert status["ok"] is False and not status["summary"].startswith("✓")


# -- access status ------------------------------------------------------------------------------------


def test_access_status_names_the_rules_the_file_and_filters_by_server(tmp_path, capsys):
    st.record_access(str(tmp_path), "discord", "111", "members", OFF)
    st.record_access(str(tmp_path), "discord", "222", "members", BOUND)
    assert _run(tmp_path, "status") == 0
    out = capsys.readouterr().out
    assert f"E4: expected label {LABEL}" in out and "discord-111-members.json" in out and "discord:222" in out
    assert _run(tmp_path, "status", "--server", "discord:222") == 0
    out = capsys.readouterr().out
    assert "discord:222" in out and "discord:111" not in out


def test_a_messaging_session_on_the_profile_connection_is_recorded_once_and_named(
    fake_ctx, monkeypatch, tmp_path, capsys
):
    """Formerly DP-23: a Discord session without an access group that ran over the profile's own
    connection (a server not governed, ``ungoverned: profile``) is named by ``access status``; a local
    CLI session is not."""
    fake_ctx.add_key(secret=PROFILE_KEY, tenant="t", home="t:main")
    ah.install(monkeypatch, v8=True, secrets={"CTX_KEY": PROFILE_KEY, "CTX_BASE_URL": fake_ctx.url})
    home = _home(tmp_path, "operator", config="memory:\n  ctx_checkpoint:\n    ungoverned: profile\n")
    for platform in ("cli", "discord", "discord"):
        provider = Provider(config={"transport": "rest"})
        provider.initialize("s", hermes_home=str(home), platform=platform, agent_context="primary", **ah.v5_kwargs())
    record = home / "ctx_state" / st.ACCESS_SESSIONS_FILE
    assert json.loads(record.read_text(encoding="utf-8")).keys() == {"discord"}
    assert _run(home, "status") == 0
    out = capsys.readouterr().out
    assert "discord" in out and "ungoverned: local" in out and "cli" not in out.split("profile's connection", 1)[-1]


# -- access check -----------------------------------------------------------------------------------------

MEMBER = ["--server", "discord:111", "--profile", "members", "--group", "members", "--restricted"]
FIELDS = [
    "--field",
    "key=CTX_KEY_111_MEMBERS",
    "--field",
    "tenant=t",
    "--field",
    f"read={A_K}",
    "--field",
    f"write={A_MEMBERS}",
]


@pytest.fixture
def member(fake_ctx, monkeypatch, tmp_path):
    def build(**key):
        spec = dict(
            secret=MEMBER_KEY, tenant="t", home=A_MEMBERS, allowed=(A_K,), scope_narrowing="required", label=LABEL
        )
        spec.update(key)
        fake_ctx.add_key(**spec)
        return fake_ctx

    host = ah.install(monkeypatch, v8=True, secrets={"CTX_BASE_URL": fake_ctx.url, "CTX_KEY_111_MEMBERS": MEMBER_KEY})
    home = _home(tmp_path)
    # check reads the group's key from the profile's own .env (fresh review, finding 16)
    (home / ".env").write_text(f"CTX_KEY_111_MEMBERS={MEMBER_KEY}\n", encoding="utf-8")
    monkeypatch.setenv("HERMES_HOME", str(home))
    nar.reset_proofs()
    yield build, host, home
    nar.reset_proofs()


def test_check_of_a_proper_restricted_binding_passes_without_warnings(member, capsys):
    build, _host, home = member
    build()
    assert _run(home, "check", *MEMBER, *FIELDS) == 0
    out = capsys.readouterr().out
    assert "✗" not in out and "⚠" not in out and "E2" in out and "E7" in out


@pytest.mark.parametrize(
    ("key", "rule", "expected"),
    [
        ({"label": "hermes:discord:999:members"}, "E4", f"label {LABEL}"),
        ({"role": "admin"}, "E2", "role member"),
        ({"scope_narrowing": "optional"}, "E2", "scope_narrowing required"),
        ({"allowed": (A_K, "t:d111-mods")}, "E3", f"read scopes exactly {A_K},{A_MEMBERS}"),
        ({"tenant": "u"}, "E2", "tenant t"),
    ],
)
def test_check_names_every_broken_rule_with_its_expected_value(member, capsys, key, rule, expected):
    build, _host, home = member
    build(**key)
    assert _run(home, "check", *MEMBER, *FIELDS) == 1
    out = capsys.readouterr().out
    assert re.search(rf"✗ {rule}\b.*expected .*{re.escape(expected)}", out), out
    assert MEMBER_KEY not in out


def test_check_refuses_a_broken_field_before_any_secret_or_request(member, capsys):
    build, host, home = member
    fake = build()
    host.secrets.reads.clear()
    assert (
        _run(
            home,
            "check",
            *MEMBER,
            "--field",
            "key=CTX_KEY",
            "--field",
            "tenant=t",
            "--field",
            f"read={A_K}",
            "--field",
            f"write={A_MEMBERS}",
        )
        == 1
    )
    out = capsys.readouterr().out
    assert "✗ E1" in out and "field key" in out and "CTX_KEY_<server id>" in out
    assert fake.count() == 0 and not [n for n, c in host.secrets.reads.items() if n.startswith("CTX_KEY") and c]


def test_check_warns_of_a_standard_key_in_a_restricted_profile(member, capsys):
    build, _host, home = member
    build()
    with open(home / ".env", "a", encoding="utf-8") as handle:
        handle.write("CTX_KEY=x\n")
    assert _run(home, "check", *MEMBER, *FIELDS) == 0
    assert re.search(r"⚠ .*standard key CTX_KEY", capsys.readouterr().out)


def test_check_warns_of_a_ctx_mcp_entry_in_a_restricted_profile(member, capsys):
    build, _host, home = member
    build()
    with open(home / "config.yaml", "a", encoding="utf-8") as handle:
        handle.write("mcp_servers:\n  ctx:\n    url: https://ctx.example/mcp\n")
    assert _run(home, "check", *MEMBER, *FIELDS) == 0
    assert re.search(r"⚠ .*mcp_servers\.ctx", capsys.readouterr().out)


def test_check_warns_of_a_tenant_grant(member, capsys):
    build, _host, home = member
    build(grants=("u:shared-k",))
    assert _run(home, "check", *MEMBER, *FIELDS) == 1  # E3 fails as well: the key reads more than the group
    out = capsys.readouterr().out
    assert re.search(r"⚠ .*u:shared-k.*tenant grant", out), out


def test_check_warns_of_sessions_without_an_access_group_in_a_restricted_profile(member, capsys):
    build, _host, home = member
    build()
    st.record_session_without_access(str(home), "discord", "primary", "off")
    assert _run(home, "check", *MEMBER, *FIELDS) == 0
    assert re.search(r"⚠ .*without an access group", capsys.readouterr().out)


def test_check_warns_of_ungoverned_profile_in_a_governed_profile(member, capsys):
    build, _host, home = member
    build()
    with open(home / "config.yaml", "a", encoding="utf-8") as handle:
        handle.write("memory:\n  ctx_checkpoint:\n    ungoverned: profile\n")
    acc.raise_markers(str(home), governed_seen=True)
    assert _run(home, "check", *MEMBER, *FIELDS) == 0
    assert re.search(r"⚠ .*ungoverned: profile", capsys.readouterr().out)


def test_check_of_an_unrestricted_group_in_an_open_profile_warns_of_no_standard_key(
    fake_ctx, monkeypatch, tmp_path, capsys
):
    fake_ctx.add_key(secret=PROFILE_KEY, tenant="t", home="t:d111-ops", allowed=(A_K,))
    ah.install(monkeypatch, v8=True, secrets={"CTX_BASE_URL": fake_ctx.url, "CTX_KEY_111_OPS": PROFILE_KEY})
    home = _home(tmp_path, "ops")
    (home / ".env").write_text(f"CTX_KEY=x\nCTX_KEY_111_OPS={PROFILE_KEY}\n", encoding="utf-8")
    nar.reset_proofs()
    argv = ["--server", "discord:111", "--profile", "ops", "--group", "ops", "--unrestricted"]
    assert _run(home, "check", *argv, "--field", "key=CTX_KEY_111_OPS", "--field", f"read={A_K}") == 0
    assert "⚠" not in capsys.readouterr().out


def test_check_of_a_group_without_read_never_narrows_to_the_keys_home_scope(fake_ctx, monkeypatch, tmp_path, capsys):
    """The provider's rule (test_access_review_r3): a group without ``read`` reads the key's read set
    without its home scope and without the group's write scope, also when ``write`` names another scope
    than the home. ``check`` proves the same read set: its narrowed ``whoami`` names neither."""
    write = "t:d111-ops"
    fake_ctx.add_key(secret=PROFILE_KEY, tenant="t", home="t:private", allowed=(write, A_K))
    ah.install(monkeypatch, v8=True, secrets={"CTX_BASE_URL": fake_ctx.url, "CTX_KEY_111_OPS": PROFILE_KEY})
    home = _home(tmp_path, "ops")
    (home / ".env").write_text(f"CTX_KEY_111_OPS={PROFILE_KEY}\n", encoding="utf-8")
    nar.reset_proofs()
    argv = ["--server", "discord:111", "--profile", "ops", "--group", "ops", "--unrestricted"]
    fields = ["--field", "key=CTX_KEY_111_OPS", "--field", f"write={write}", "--field", "capture=false"]
    assert _run(home, "check", *argv, *fields) == 1  # E3: the write scope is not the key's home
    narrowed = [row.read_header for row in fake_ctx.requests("/api/whoami") if row.read_header is not None]
    assert narrowed == [A_K], narrowed
    out = capsys.readouterr().out
    assert "✗ E3: expected home scope t:d111-ops" in out, out
    assert "✗ read" not in out and PROFILE_KEY not in out


# -- access provision -------------------------------------------------------------------------------------


@pytest.fixture
def admin(fake_ctx, monkeypatch, tmp_path):
    fake_ctx.add_key(secret=ADMIN_KEY, tenant="t", home="t:main", role="admin")
    ah.install(monkeypatch, v8=True, secrets={"CTX_BASE_URL": fake_ctx.url, "CTX_ADMIN": ADMIN_KEY})
    monkeypatch.setenv("CTX_ADMIN", ADMIN_KEY)
    home = _home(tmp_path)
    monkeypatch.setenv("HERMES_HOME", str(home))
    return fake_ctx, home


def _provision(home, *extra):
    argv = ["provision", "--server", "discord:111", "--profile", "members", "--group", "members"]
    return _run(home, *argv, "--admin-key-env", "CTX_ADMIN", *extra)


def _new_keys(fake):
    return [k for k in fake.keys.values() if k.label.startswith("hermes:")]


def test_provision_writes_one_env_line_and_keeps_every_other_line(admin, capsys):
    """Through Hermes' own .env writer: the line that sets the variable is replaced in place (a variable
    set twice is test_access_seam_provision_env's), every other line and the file's mode stay."""
    fake, home = admin
    before = "FOO=bar\n# a comment\nCTX_KEY_111_MEMBERS=\nexport OTHER='x y'\n"
    (home / ".env").write_text(before, encoding="utf-8")
    os.chmod(home / ".env", 0o640)
    assert _provision(home) == 0
    (key,) = [k for k in _new_keys(fake) if k.active]
    after = (home / ".env").read_text(encoding="utf-8")
    assert after == f"FOO=bar\n# a comment\nCTX_KEY_111_MEMBERS={key.secret}\nexport OTHER='x y'\n"
    assert stat.S_IMODE((home / ".env").stat().st_mode) == 0o640
    out = capsys.readouterr().out
    assert key.secret not in out and ADMIN_KEY not in out


def test_provision_after_an_abort_between_ctx_and_the_env_is_repeatable(admin, monkeypatch, capsys):
    fake, home = admin
    real = cli._write_env_line

    def broken(home, name, value):
        raise OSError("disk full")

    monkeypatch.setattr(cli, "_write_env_line", broken)
    assert _provision(home) == 1
    assert not (home / ".env").exists()
    assert "again" in capsys.readouterr().out
    monkeypatch.setattr(cli, "_write_env_line", real)
    assert _provision(home) == 0
    active = [k for k in _new_keys(fake) if k.active]
    assert len(active) == 1 and len(_new_keys(fake)) == 2
    assert (home / ".env").read_text(encoding="utf-8") == f"CTX_KEY_111_MEMBERS={active[0].secret}\n"


def test_provision_sends_only_what_ctx_decodes(admin):
    fake, home = admin
    fake.add_scope("t:d111-extra")  # ctx refuses a scope its tenant does not have (403)
    assert _provision(home, "--read", "t:d111-extra") == 0
    (call,) = [r.body for r in fake.requests("/api/manage") if r.action == "keyset-provision"]
    assert set(call) == {"action", "data"} and set(call["data"]) == {"scopes", "keys"}
    (spec,) = call["data"]["keys"]
    rights = {"home_scope", "allowed_scopes", "write_scopes", "scope_narrowing"}
    assert set(spec) == {"label", *rights, "replace_ids", "client_ref"}
    assert spec["label"] == LABEL and spec["scope_narrowing"] == "required" and spec["write_scopes"] == []
    assert spec["replace_ids"] == [] and spec["home_scope"] in call["data"]["scopes"]  # a first run
    assert spec["allowed_scopes"][1:] == ["t:d111-extra"]
    assert all(cli.SCOPE_NAME.match(name) for name in call["data"]["scopes"])


def test_provision_sets_ungoverned_local_in_its_own_profile_and_keeps_off(admin):
    _fake, home = admin
    assert _provision(home) == 0
    assert acc.load_settings(str(home))["ungoverned"] == "local"
    (home / "config.yaml").write_text("memory:\n  ctx_checkpoint:\n    ungoverned: 'off'\n", encoding="utf-8")
    assert _provision(home, "--replace") == 0
    assert acc.load_settings(str(home))["ungoverned"] == "off"


def test_provision_emits_a_group_entry_the_core_and_the_plugin_take(admin, capsys):
    _fake, home = admin
    assert _provision(home, "--emit-yaml", "--roles", "222,333") == 0
    out = capsys.readouterr().out
    fragment = out.split("--- yaml", 1)[1]
    (group,) = hermes_yaml.safe_load(fragment)
    assert set(group) == {"name", "profile", "restricted", "roles", "fields"}, "only what gateway.access_groups takes"
    assert group["name"] == "members" and group["profile"] == "members" and group["restricted"] is True
    assert group["roles"] == ["222", "333"]
    fields = group["fields"]["ctx_checkpoint"]
    parsed = acc.parse_fields(fields, scope_id="111", strict=True)
    assert isinstance(parsed, acc.GroupFields), parsed
    assert parsed.key == "CTX_KEY_111_MEMBERS" and parsed.tenant == "t" and parsed.write.startswith("t:d")
    assert "/policy field members server=111 ctx_checkpoint.key=CTX_KEY_111_MEMBERS" in out


@pytest.mark.parametrize(
    ("argv", "why"),
    [
        (["--server", "discord:1-1", "--group", "members"], "--server"),
        (["--server", "discord", "--group", "members"], "--server"),
        (["--server", "discord:111", "--group", "Members!"], "--group"),
        (["--server", "discord:111", "--group", "k", "--per-community"], "same ctx scope"),
    ],
)
def test_provision_refuses_what_it_cannot_name_before_any_request(admin, argv, why, capsys):
    fake, home = admin
    assert _run(home, "provision", *argv, "--profile", "members", "--admin-key-env", "CTX_ADMIN") == 2
    assert why in capsys.readouterr().out
    assert fake.count() == 0 and not (home / ".env").exists()


def test_provision_without_the_admin_key_sends_nothing(admin, monkeypatch, capsys):
    fake, home = admin
    monkeypatch.delenv("CTX_ADMIN")
    ah.install(monkeypatch, v8=True, secrets={"CTX_BASE_URL": fake.url})
    assert _provision(home) == 1
    assert fake.count() == 0 and "CTX_ADMIN" in capsys.readouterr().out


def test_provision_per_community_names_k_and_the_group(admin):
    fake, home = admin
    assert _provision(home, "--per-community") == 0
    (call,) = [r.body for r in fake.requests("/api/manage") if r.action == "keyset-provision"]
    assert call["data"]["scopes"] == ["k", "members"]


# -- reset-marker -------------------------------------------------------------------------------------------


def test_reset_marker_needs_a_marker_named(tmp_path):
    acc.raise_markers(str(tmp_path), restricted_seen=True, governed_seen=True)
    assert _run(tmp_path, "reset-marker", "--profile", "members") == 2
    assert acc.read_markers(str(tmp_path)) == acc.Markers(True, True)
    assert _run(tmp_path, "reset-marker", "--profile", "members", "--governed") == 0
    assert acc.read_markers(str(tmp_path)) == acc.Markers(True, False)


def test_provision_sends_no_admin_key_over_plain_http_to_another_host(admin, monkeypatch, capsys):
    _fake, home = admin
    ah.install(monkeypatch, v8=True, secrets={"CTX_BASE_URL": "http://ctx.invalid", "CTX_ADMIN": ADMIN_KEY})
    assert _provision(home) == 1
    out = capsys.readouterr().out
    assert "https" in out and "nothing was sent" in out


# -- fresh review --------------------------------------------------------------------------------------------


def test_provision_without_an_answer_says_the_set_may_exist_and_a_rerun_heals(admin, monkeypatch, capsys):
    """No answer in time (the set may be committed, the earlier key of the label already inactive): the
    output must not claim nothing was created, and the same command heals it."""
    fake, home = admin
    fake.latency["manage:keyset-provision"] = 1.5
    monkeypatch.setattr(cli, "REQUEST_TIMEOUT_S", 0.5)
    assert _provision(home) == 1
    out = capsys.readouterr().out
    assert "nothing was created" not in out and "unknown" in out and "again" in out
    time.sleep(1.3)  # the fake's answer to the first call is on its way
    fake.latency.clear()
    monkeypatch.setattr(cli, "REQUEST_TIMEOUT_S", 30.0)
    assert _provision(home) == 0
    (key,) = [k for k in _new_keys(fake) if k.active]
    assert (home / ".env").read_text(encoding="utf-8") == f"CTX_KEY_111_MEMBERS={key.secret}\n"


def test_provision_keeps_a_line_another_writer_added_while_ctx_answered(admin, monkeypatch):
    _fake, home = admin
    (home / ".env").write_text("FIRST=1\n", encoding="utf-8")
    real = cli._manage_once

    def answer_while_another_writes(url, key, payload):
        answer = real(url, key, payload)
        if payload.get("action") == "keyset-provision":
            with open(home / ".env", "a", encoding="utf-8") as handle:
                handle.write("WRITTEN_MEANWHILE=1\n")
        return answer

    monkeypatch.setattr(cli, "_manage_once", answer_while_another_writes)
    assert _provision(home) == 0
    text = (home / ".env").read_text(encoding="utf-8")
    assert text.startswith("FIRST=1\nWRITTEN_MEANWHILE=1\nCTX_KEY_111_MEMBERS="), text


def test_provision_refuses_another_profile_than_the_one_it_runs_in(fake_ctx, monkeypatch, tmp_path, capsys):
    fake_ctx.add_key(secret=ADMIN_KEY, tenant="t", home="t:main", role="admin")
    ah.install(monkeypatch, v8=True, secrets={"CTX_BASE_URL": fake_ctx.url, "CTX_ADMIN": ADMIN_KEY})
    home = _home(tmp_path, "operator", config="memory:\n  ctx_checkpoint:\n    ungoverned: profile\n")
    argv = ["provision", "--server", "discord:111", "--profile", "members", "--group", "members"]
    assert _run(home, *argv, "--admin-key-env", "CTX_ADMIN") == 2
    assert "hermes -p members" in capsys.readouterr().out
    assert fake_ctx.count() == 0 and not (home / ".env").exists()
    assert acc.load_settings(str(home))["ungoverned"] == "profile"


def test_provision_of_a_url_the_client_does_not_take_sends_nothing(admin, monkeypatch, capsys):
    _fake, home = admin
    ah.install(monkeypatch, v8=True, secrets={"CTX_BASE_URL": "ctx.example.com", "CTX_ADMIN": ADMIN_KEY})
    assert _provision(home) == 1
    assert "nothing was sent" in capsys.readouterr().out and not (home / ".env").exists()


def test_provision_takes_only_the_key_it_asked_for(admin, monkeypatch, capsys):
    _fake, home = admin
    real = cli._manage_once

    def loose(url, key, payload):
        answer = real(url, key, payload)
        answer["keys"][0]["scope_narrowing"] = "optional"
        return answer

    monkeypatch.setattr(cli, "_manage_once", loose)
    assert _provision(home) == 1
    assert "again" in capsys.readouterr().out and not (home / ".env").exists()


def test_provision_warns_of_the_admin_key_in_the_profile_s_env_and_of_running_sessions(admin, capsys):
    _fake, home = admin
    (home / ".env").write_text(f"CTX_ADMIN={ADMIN_KEY}\n", encoding="utf-8")
    assert _provision(home) == 0
    out = capsys.readouterr().out
    assert re.search(r"⚠ .*CTX_ADMIN", out) and ADMIN_KEY not in out
    assert "base_rev" in out


def test_memory_status_is_not_ok_with_a_status_file_it_cannot_read(operator):
    _fake, home = operator
    st.record_access(str(home), "discord", "111", "members", BOUND)
    (home / "ctx_state" / "access" / "discord-222-members.json").write_text("{broken", encoding="utf-8")
    status = Provider(config={"transport": "rest"}).get_status_config({})
    assert status["ok"] is False and "discord-222-members.json" in status["access_unreadable"]


def test_check_names_what_it_does_not_prove(member, capsys):
    build, _host, home = member
    build()
    assert _run(home, "check", *MEMBER, *FIELDS, "--field", "base_blocks=abc") == 0
    assert "not checked here" in capsys.readouterr().out
