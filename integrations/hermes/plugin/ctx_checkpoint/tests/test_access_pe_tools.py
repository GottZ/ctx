"""P-E (design 02 §3.6, §4.7): per-binding status files and ``hermes ctx_checkpoint access ...``.
Red on S1: ``record_access``/``read_access`` and ``access_cli`` are stubs. ``provision`` runs against
the fake ctx server's ``keyset-provision`` (C-3)."""

from __future__ import annotations

import re

import pytest
from fakes import access_host as ah

pytestmark = pytest.mark.access_cluster("P-E")

_PKG = ah.load_plugin("ctx_checkpoint_access_pe")
st = ah.plugin_module(_PKG, "memory.status")
cli = ah.plugin_module(_PKG, "memory.access_cli")
acc = ah.plugin_module(_PKG, "memory.access")

ADMIN_KEY = "ctx_admin_MARKED_FAKE_KEY_do_not_store"
OFF_RESULT = {
    "state": "off: E4",
    "rules": {"E4": "label hermes:discord:111:members"},
    "key_digest": "0123456789abcdef",
    "tenant_slug": "t",
    "read": ["t:d111-k"],
    "write": "t:d111-members",
}


def _files_text(root):
    return "\n".join(p.read_text(encoding="utf-8", errors="replace") for p in root.rglob("*") if p.is_file())


def test_record_access_is_read_back_without_a_key_value(tmp_path):
    st.record_access(str(tmp_path), "discord", "111", "members", {**OFF_RESULT, "key": "ctx_secret_value"})
    rows = st.read_access(str(tmp_path))
    assert len(rows) == 1 and rows[0].get("state") == "off: E4"
    assert (tmp_path / "ctx_state" / "access" / "discord-111-members.json").is_file()
    assert "ctx_secret_value" not in _files_text(tmp_path)


def test_access_status_names_an_off_binding(tmp_path, capsys):
    st.record_access(str(tmp_path), "discord", "111", "members", OFF_RESULT)
    assert cli.run_access(["status"], hermes_home=str(tmp_path)) == 0
    out = capsys.readouterr().out
    assert "111" in out and "off: E4" in out and "api-key-update" in out


def test_reset_marker_lowers_the_markers(tmp_path):
    home = str(tmp_path)
    acc.raise_markers(home, restricted_seen=True, governed_seen=True)
    assert acc.read_markers(home) == acc.Markers(True, True)
    assert cli.run_access(["reset-marker", "--profile", "members", "--restricted"], hermes_home=home) == 0
    assert acc.read_markers(home) == acc.Markers(False, True)


def test_scope_names_fit_the_ctx_pattern_and_refuse_collisions():
    layout = cli.scope_layout("1234567890123456789", ["members", "Mod_Team_With_A_Long_Name"])
    assert layout.get(cli.KNOWLEDGE, "").endswith("-k")
    assert set(layout) == {cli.KNOWLEDGE, "members", "Mod_Team_With_A_Long_Name"}
    for name in layout.values():
        assert cli.SCOPE_NAME.match(name) and "_" not in name, name
    assert layout["members"].startswith("d") and len(layout["members"]) <= 24
    with pytest.raises(ValueError):
        cli.scope_layout("111", ["a_b", "a-b"])


def test_key_variable_name_is_bounded():
    name = cli.key_env_name("1234567890123456789", "members-eu")
    assert name == "CTX_KEY_1234567890123456789_MEMBERS_EU"
    long_name = cli.key_env_name("1234567890123456789", "p" * 80)
    assert (
        len(long_name) <= 64 and cli.ENV_NAME.match(long_name) and long_name.startswith("CTX_KEY_1234567890123456789_")
    )


def _provision_world(fake_ctx, monkeypatch, home):
    fake_ctx.add_key(secret=ADMIN_KEY, tenant="t", home="t:main", role="admin")
    host = ah.install(monkeypatch, v8=True, secrets={"CTX_BASE_URL": fake_ctx.url, "CTX_ADMIN": ADMIN_KEY})
    monkeypatch.setenv("CTX_ADMIN", ADMIN_KEY)
    monkeypatch.setenv("CTX_BASE_URL", fake_ctx.url)
    return host


def _provision(home, *extra):
    argv = ["provision", "--server", "discord:111", "--profile", "members", "--group", "members"]
    return cli.run_access([*argv, "--admin-key-env", "CTX_ADMIN", *extra], hermes_home=str(home))


def test_provision_at_the_key_limit_writes_no_env_line(fake_ctx, monkeypatch, tmp_path, caplog, capsys):
    _provision_world(fake_ctx, monkeypatch, tmp_path)
    fake_ctx.max_keys = 1
    assert _provision(tmp_path) != 0
    assert fake_ctx.count("/api/manage", "keyset-provision") == 1
    env = tmp_path / ".env"
    assert not env.exists() or "CTX_KEY_111" not in env.read_text(encoding="utf-8")
    assert ADMIN_KEY not in caplog.text + capsys.readouterr().out + _files_text(tmp_path)


def test_provision_twice_leaves_one_active_key_per_label(fake_ctx, monkeypatch, tmp_path, capsys):
    _provision_world(fake_ctx, monkeypatch, tmp_path)
    assert _provision(tmp_path, "--emit-yaml") == 0
    assert _provision(tmp_path, "--replace") == 0  # rotating the group's key is asked for (fresh review, finding 2)
    calls = [r.body for r in fake_ctx.requests("/api/manage") if r.action == "keyset-provision"]
    # Only the rotation names a key to replace: a first run deactivates none (PR review, 4815624939).
    first = next(k for k in fake_ctx.keys.values() if k.label.startswith("hermes:"))
    assert [k["replace_ids"] for c in calls for k in c["data"]["keys"]] == [[], [first.id]] and not first.active
    labels = [k.label for k in fake_ctx.keys.values() if k.active and k.label.startswith("hermes:")]
    assert labels == ["hermes:discord:111:members"]
    out = capsys.readouterr().out
    assert "members" in out and "ctx_checkpoint" in out
    assert ADMIN_KEY not in out + _files_text(tmp_path)
    assert re.search(r"^CTX_KEY_111_MEMBERS=", (tmp_path / ".env").read_text(encoding="utf-8"), re.M)
