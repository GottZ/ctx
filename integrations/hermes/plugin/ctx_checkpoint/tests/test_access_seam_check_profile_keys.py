"""``access check`` reads the group's key (and its ``base_url`` variable) from the profile only — its
``.env`` and secret sources, the mapping Hermes binds for the profile's turns — never from the
environment of the shell it runs in, which may carry another profile's values (fresh review of the
plugin layer, finding 16). A key that is not in the profile is a broken check that says so, before any
request."""

from __future__ import annotations

import pytest
from fakes import access_host as ah

_PKG = ah.load_plugin("ctx_checkpoint_access_seam_check_profile_keys")
cli = ah.plugin_module(_PKG, "memory.access_cli")
_nar = ah.plugin_module(_PKG, "memory.narrowing")

A_K, A_MEMBERS = "t:d111-k", "t:d111-members"
MEMBER_KEY = "ctx_member_111_check_secrets"
ARGS = ["check", "--server", "discord:111", "--profile", "members", "--group", "members", "--restricted"]
FIELDS = ["--field", "key=CTX_KEY_111_MEMBERS", "--field", "tenant=t", "--field", f"read={A_K}"]


@pytest.fixture
def world(fake_ctx, monkeypatch, tmp_path):
    label = "hermes:discord:111:members"
    fake_ctx.add_key(
        secret=MEMBER_KEY, tenant="t", home=A_MEMBERS, allowed=(A_K,), scope_narrowing="required", label=label
    )
    home = tmp_path / "profiles" / "members"
    home.mkdir(parents=True)
    (home / "config.yaml").write_text("platform_toolsets:\n  discord: [web]\n", encoding="utf-8")
    monkeypatch.setenv("HERMES_HOME", str(home))
    _nar.reset_proofs()
    yield fake_ctx, home
    _nar.reset_proofs()


def _check(home, *extra):
    return cli.run_access([*ARGS, *FIELDS, "--field", f"write={A_MEMBERS}", *extra], hermes_home=str(home))


def test_a_key_only_in_the_shell_s_environment_is_not_the_profile_s(world, monkeypatch, capsys):
    fake, home = world
    ah.install(monkeypatch, v8=True, secrets={"CTX_BASE_URL": fake.url, "CTX_KEY_111_MEMBERS": MEMBER_KEY})
    monkeypatch.setenv("CTX_KEY_111_MEMBERS", MEMBER_KEY)
    assert _check(home) == 1
    out = capsys.readouterr().out
    assert "CTX_KEY_111_MEMBERS" in out and "not in the profile" in out, out
    assert fake.count() == 0 and MEMBER_KEY not in out


def test_the_key_in_the_profile_s_env_is_checked(world, monkeypatch, capsys):
    fake, home = world
    ah.install(monkeypatch, v8=True, secrets={"CTX_BASE_URL": fake.url})
    (home / ".env").write_text(f"CTX_KEY_111_MEMBERS={MEMBER_KEY}\n", encoding="utf-8")
    assert _check(home) == 0, capsys.readouterr().out


def test_a_base_url_variable_only_in_the_shell_s_environment_is_not_the_profile_s(world, monkeypatch, capsys):
    fake, home = world
    ah.install(monkeypatch, v8=True, secrets={"CTX_BASE_URL_111": "https://ctx.example"})
    monkeypatch.setenv("CTX_BASE_URL_111", "https://ctx.example")
    (home / ".env").write_text(f"CTX_KEY_111_MEMBERS={MEMBER_KEY}\n", encoding="utf-8")
    assert _check(home, "--field", "base_url=CTX_BASE_URL_111") == 1
    out = capsys.readouterr().out
    assert "CTX_BASE_URL_111" in out and "not in the profile" in out, out
    assert fake.count() == 0
