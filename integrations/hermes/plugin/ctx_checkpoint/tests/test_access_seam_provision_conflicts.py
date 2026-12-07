"""``access provision`` replaces nothing silently (fresh review of the plugin layer, finding 2). A key
serves one group per server and profile (its label and variable name the server and the profile, not the
group), and two group names that differ only in ``_`` and ``-`` map to one scope. Asked of ctx before the
set is made (``api-key-list`` with the tenant-admin key), across runs and hosts:

- a second group for a server and profile whose key another group's scope homes is refused, naming it;
- a group whose scope is the home of a key of another server/profile (another group) is refused;
- the same group again is refused while its key is in the profile's ``.env``; ``--replace`` rotates it.

A run that stopped before it wrote the ``.env`` line repeats without ``--replace``: ctx holds the key of
the same label in the same scope, the ``.env`` holds none, the home recorded the run, and the repeat
deactivates that key by id (``test_access_seam_provision_race.py``). The one-call collision of
``a_b``/``a-b`` (S1, L-PE-3) is unchanged and tested where it was."""

from __future__ import annotations

import pytest
from fakes import access_host as ah

_PKG = ah.load_plugin("ctx_checkpoint_access_seam_provision_conflicts")
cli = ah.plugin_module(_PKG, "memory.access_cli")

ADMIN_KEY = "ctx_admin_MARKED_FAKE_KEY_conflicts"


@pytest.fixture
def ctx(fake_ctx, monkeypatch, tmp_path):
    fake_ctx.add_key(secret=ADMIN_KEY, tenant="t", home="t:main", role="admin")
    ah.install(monkeypatch, v8=True, secrets={"CTX_BASE_URL": fake_ctx.url, "CTX_ADMIN": ADMIN_KEY})
    monkeypatch.setenv("CTX_ADMIN", ADMIN_KEY)
    monkeypatch.setenv("HERMES_HOME", str(tmp_path / "process-home"))
    return fake_ctx


def _home(tmp_path, profile):
    home = tmp_path / "profiles" / profile
    home.mkdir(parents=True, exist_ok=True)
    return home


def _provision(home, profile, group, *extra, server="111"):
    argv = ["provision", "--server", f"discord:{server}", "--profile", profile, "--group", group]
    return cli.run_access([*argv, "--admin-key-env", "CTX_ADMIN", *extra], hermes_home=str(home))


def _sets(fake):
    return fake.count("/api/manage", "keyset-provision")


def _active(fake):
    return sorted((key.label, key.home) for key in fake.keys.values() if key.active and key.label.startswith("hermes:"))


def test_the_fake_lists_the_tenant_s_active_keys_as_ctx_does(ctx):
    ctx.add_key(secret="ctx_other_tenant_key_0001", tenant="u", home="u:main", label="foreign")
    ctx.add_key(secret="ctx_inactive_key_000001", tenant="t", home="t:old", label="old", active=False)
    status, body, _echo = ctx._answer(
        "POST", "/api/manage", "api-key-list", {"action": "api-key-list"}, ADMIN_KEY, [], []
    )
    assert status == 200 and body["success"] is True
    assert {key["label"] for key in body["keys"]} == {""}  # the admin key itself; no foreign, no inactive one
    assert set(body["keys"][0]) == {
        "id",
        "label",
        "home_scope",
        "allowed_scopes",
        "tenant_role",
        "write_scopes",
        "scope_narrowing",
        "active",
        "created_at",
    }


def test_a_second_group_of_the_same_server_and_profile_is_refused_naming_the_first(ctx, tmp_path, capsys):
    home = _home(tmp_path, "members")
    assert _provision(home, "members", "members") == 0
    before = (home / ".env").read_text(encoding="utf-8")
    capsys.readouterr()
    assert _provision(home, "members", "mods") == 1
    out = capsys.readouterr().out
    assert "hermes:discord:111:members" in out and "-members" in out and "another profile" in out, out
    assert _sets(ctx) == 1 and len(_active(ctx)) == 1
    assert (home / ".env").read_text(encoding="utf-8") == before


def test_the_second_group_is_refused_with_replace_as_well(ctx, tmp_path):
    home = _home(tmp_path, "members")
    assert _provision(home, "members", "members") == 0
    assert _provision(home, "members", "mods", "--replace") == 1
    assert _sets(ctx) == 1


def test_a_group_whose_scope_another_group_homes_is_refused_across_runs(ctx, tmp_path, capsys):
    """``a_b`` and ``a-b`` in two runs (two profiles): the second would share the first one's scope."""
    first, second = _home(tmp_path, "first"), _home(tmp_path, "second")
    assert _provision(first, "first", "a_b") == 0
    capsys.readouterr()
    assert _provision(second, "second", "a-b") == 1
    out = capsys.readouterr().out
    assert "hermes:discord:111:first" in out and "-a-b" in out, out
    assert _sets(ctx) == 1 and not (second / ".env").exists()


def test_the_same_group_again_needs_replace_while_its_key_is_in_the_env(ctx, tmp_path, capsys):
    home = _home(tmp_path, "members")
    assert _provision(home, "members", "members") == 0
    first = (home / ".env").read_text(encoding="utf-8")
    capsys.readouterr()
    assert _provision(home, "members", "members") == 1
    out = capsys.readouterr().out
    assert "CTX_KEY_111_MEMBERS" in out and "--replace" in out, out
    assert _sets(ctx) == 1 and (home / ".env").read_text(encoding="utf-8") == first
    assert _provision(home, "members", "members", "--replace") == 0
    assert _sets(ctx) == 2 and len(_active(ctx)) == 1
    (key,) = [k for k in ctx.keys.values() if k.active and k.label == "hermes:discord:111:members"]
    assert (home / ".env").read_text(encoding="utf-8") == f"CTX_KEY_111_MEMBERS={key.secret}\n"


def test_a_key_in_the_env_without_its_key_at_ctx_is_replaced_by_hand(ctx, tmp_path, capsys):
    """A line this profile has no record of (set by hand): neither a run nor ``--replace`` overwrites it
    (test_access_seam_provision_identity); removed by hand, the group is provisioned."""
    home = _home(tmp_path, "members")
    (home / ".env").write_text("CTX_KEY_111_MEMBERS=ctx_key_nobody_holds_any_more\n", encoding="utf-8")
    assert _provision(home, "members", "members") == 1
    assert "without --replace" in capsys.readouterr().out and _sets(ctx) == 0
    assert _provision(home, "members", "members", "--replace") == 1 and _sets(ctx) == 0
    (home / ".env").write_text("", encoding="utf-8")
    assert _provision(home, "members", "members") == 0


def test_a_run_that_stopped_before_its_env_line_repeats_without_replace(ctx, tmp_path, monkeypatch):
    home = _home(tmp_path, "members")
    real = cli._write_env_line

    def broken(home, name, value):
        raise OSError("disk full")

    monkeypatch.setattr(cli, "_write_env_line", broken)
    assert _provision(home, "members", "members") == 1
    monkeypatch.setattr(cli, "_write_env_line", real)
    assert _provision(home, "members", "members") == 0
    assert _sets(ctx) == 2 and len(_active(ctx)) == 1


def test_another_server_of_the_same_profile_is_its_own_key(ctx, tmp_path):
    home = _home(tmp_path, "members")
    assert _provision(home, "members", "members") == 0
    assert _provision(home, "members", "members", server="222") == 0
    assert len(_active(ctx)) == 2


def test_a_ctx_server_admin_key_weighs_only_the_keys_of_its_own_tenant(fake_ctx, monkeypatch, tmp_path):
    """A ctx server admin's ``api-key-list`` names every tenant's keys; a key of the same label in another
    tenant (another operator's bot in the same Discord server) is not this tenant's group."""
    server_admin = "ctx_server_admin_MARKED_FAKE_KEY"
    fake_ctx.add_key(secret=server_admin, tenant="t", home="t:main", role="owner", admin=True)
    fake_ctx.add_key(
        secret="ctx_other_operator_key_00001",
        tenant="u",
        home="u:d2ix-mods",
        label="hermes:discord:111:members",
        scope_narrowing="required",
    )
    ah.install(monkeypatch, v8=True, secrets={"CTX_BASE_URL": fake_ctx.url, "CTX_ADMIN": server_admin})
    monkeypatch.setenv("CTX_ADMIN", server_admin)
    monkeypatch.setenv("HERMES_HOME", str(tmp_path / "process-home"))
    home = _home(tmp_path, "members")
    assert _provision(home, "members", "members") == 0
    assert _sets(fake_ctx) == 1
