"""``access provision`` and the fields it prints (PR review of the plugin layer): what it sends to ctx
must give a group whose fields bind. ``--read`` takes a scope as ``<name>`` or ``<tenant>:<name>``;
once ``whoami`` names the tenant, every scope is qualified and the restricted fields the command will
print (``key``, ``tenant``, ``read``, ``write``, ``base_url``) are checked the way the binding parses
them (``access.parse_fields``, strict) before ``keyset-provision`` is sent: a scope named twice in its
two forms, the group's own or the knowledge scope named again, or a scope of another tenant are refused
with nothing created."""

from __future__ import annotations

import pytest
from fakes import access_host as ah

_PKG = ah.load_plugin("ctx_checkpoint_access_seam_provision_fields")
cli = ah.plugin_module(_PKG, "memory.access_cli")
acc = ah.plugin_module(_PKG, "memory.access")

ADMIN_KEY = "ctx_admin_MARKED_FAKE_KEY_fields"


@pytest.fixture
def ctx(fake_ctx, monkeypatch, tmp_path):
    fake_ctx.add_key(secret=ADMIN_KEY, tenant="t", home="t:main", role="admin")
    fake_ctx.add_scope("t:d33-faq")
    fake_ctx.add_scope("t:d33-rules")
    fake_ctx.add_scope("u:d33-faq")
    ah.install(monkeypatch, v8=True, secrets={"CTX_BASE_URL": fake_ctx.url, "CTX_ADMIN": ADMIN_KEY})
    monkeypatch.setenv("CTX_ADMIN", ADMIN_KEY)
    monkeypatch.setenv("HERMES_HOME", str(tmp_path / "process-home"))
    return fake_ctx


def _home(root, profile="members"):
    home = root / "profiles" / profile
    home.mkdir(parents=True, exist_ok=True)
    return home


def _provision(home, *extra):
    argv = ["provision", "--server", "discord:111", "--profile", "members", "--group", "members"]
    return cli.run_access([*argv, "--admin-key-env", "CTX_ADMIN", *extra], hermes_home=str(home))


def _sets(fake):
    return [r.body for r in fake.requests("/api/manage") if r.action == "keyset-provision"]


def _fields(out):
    """The fields of the ``/policy field`` line the command printed."""
    (line,) = [line for line in out.splitlines() if line.strip().startswith("/policy field ")]
    fields = {}
    for pair in line.split()[4:]:
        name, _eq, value = pair.partition("=")
        name = name.removeprefix("ctx_checkpoint.")
        fields[name] = value.split(",") if name == "read" else value
    return fields


# -- finding 4816373524: --read is checked after the names are qualified --------------------------


@pytest.mark.parametrize(
    "read",
    [
        ["t:d33-k"],  # the knowledge scope, qualified: read twice
        ["t:d33-members"],  # the group's own scope, qualified: write within read
        ["d33-faq", "t:d33-faq"],  # one scope in its two forms
        ["d33-faq", "d33-faq"],  # one scope twice
        ["u:d33-faq"],  # a scope of another tenant
    ],
)
def test_a_read_scope_the_bound_fields_would_refuse_creates_nothing(ctx, tmp_path, capsys, read):
    home = _home(tmp_path)
    rc = _provision(home, "--read", *read)
    out = capsys.readouterr().out
    assert rc != 0 and "--read" in out and "nothing was" in out, out
    assert _sets(ctx) == [], "a key set whose fields cannot bind was sent"
    assert not (home / ".env").exists()
    assert "hermes:discord:111:members" not in cli._stopped_runs(str(home))


def test_distinct_read_scopes_in_either_form_give_fields_that_bind(ctx, tmp_path, capsys):
    home = _home(tmp_path)
    assert _provision(home, "--read", "d33-faq", "t:d33-rules") == 0
    fields = _fields(capsys.readouterr().out)
    assert fields["read"] == ["t:d33-k", "t:d33-faq", "t:d33-rules"] and fields["write"] == "t:d33-members"
    parsed = acc.parse_fields(fields, scope_id="111", strict=True)
    assert isinstance(parsed, acc.GroupFields), parsed


# -- finding 4816373530: --base-url-env is read where the binding reads it ------------------------


@pytest.fixture
def plain_http(monkeypatch):
    """The fake serves plain http on 127.0.0.1; a ``base_url`` value must be https. This seam lets the
    fake stand for the other ctx server so the test can see where the command sends its set."""
    monkeypatch.setattr(acc, "valid_base_url", lambda url: url.startswith(("http://", "https://")))


def test_a_base_url_variable_only_the_shell_holds_sends_nothing(ctx, tmp_path, monkeypatch, plain_http, capsys):
    """``access check`` and the gateway read ``base_url`` from the profile's ``.env`` and secret sources;
    a key made at the server a shell variable names would give a binding that cannot connect."""
    monkeypatch.setenv("CTX_BASE_URL_OTHER", ctx.url)
    home = _home(tmp_path)
    rc = _provision(home, "--base-url-env", "CTX_BASE_URL_OTHER")
    out = capsys.readouterr().out
    assert rc == 1 and "CTX_BASE_URL_OTHER" in out and ".env" in out and "nothing was sent" in out, out
    assert ctx.count() == 0 and not (home / ".env").exists()


def test_the_base_url_variable_of_the_profile_wins_over_the_shell(ctx, tmp_path, monkeypatch, plain_http, capsys):
    monkeypatch.setenv("CTX_BASE_URL_OTHER", "https://shell.invalid")
    home = _home(tmp_path)
    (home / ".env").write_text(f"CTX_BASE_URL_OTHER={ctx.url}\n", encoding="utf-8")
    assert _provision(home, "--base-url-env", "CTX_BASE_URL_OTHER") == 0
    assert len(_sets(ctx)) == 1
    assert _fields(capsys.readouterr().out)["base_url"] == "CTX_BASE_URL_OTHER"


def test_the_admin_key_is_still_taken_from_the_shell(ctx, tmp_path, monkeypatch, capsys):
    """Only ``--base-url-env`` moves to the profile: the tenant-admin key belongs in the shell."""
    ah.install(monkeypatch, v8=True, secrets={"CTX_BASE_URL": ctx.url})
    home = _home(tmp_path)
    assert _provision(home) == 0 and len(_sets(ctx)) == 1
