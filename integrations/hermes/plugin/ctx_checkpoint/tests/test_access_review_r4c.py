"""``access provision`` in the fourth review round of the plugin layer: a variable that more than one
line of the profile's ``.env`` sets, the size and the readability of the profile's provision records,
and the proof that ties a key whose answer was lost to the run that made it."""

from __future__ import annotations

import urllib.error
import urllib.request

import pytest
from fakes import access_host as ah

_PKG = ah.load_plugin("ctx_checkpoint_access_review_r4c")
cli = ah.plugin_module(_PKG, "memory.access_cli")

ADMIN_KEY = "ctx_admin_MARKED_FAKE_KEY_r4c"
LABEL = "hermes:discord:111:members"
VAR = "CTX_KEY_111_MEMBERS"


@pytest.fixture
def ctx(fake_ctx, monkeypatch, tmp_path):
    fake_ctx.add_key(secret=ADMIN_KEY, tenant="t", home="t:main", role="admin")
    ah.install(monkeypatch, v8=True, secrets={"CTX_BASE_URL": fake_ctx.url, "CTX_ADMIN": ADMIN_KEY})
    monkeypatch.setenv("CTX_ADMIN", ADMIN_KEY)
    monkeypatch.setenv("HERMES_HOME", str(tmp_path / "process-home"))
    return fake_ctx


def _home(root, profile="members"):
    home = root / "profiles" / profile
    home.mkdir(parents=True, exist_ok=True)
    return home


def _provision(home, group="members", *extra, server="discord:111"):
    argv = ["provision", "--server", server, "--profile", "members", "--group", group]
    return cli.run_access([*argv, "--admin-key-env", "CTX_ADMIN", *extra], hermes_home=str(home))


def _labelled(fake, label=LABEL):
    return [key for key in fake.keys.values() if key.label == label]


def _active(fake, label=LABEL):
    return [key for key in _labelled(fake, label) if key.active]


def _sent(fake, action):
    return [r.body for r in fake.requests("/api/manage") if r.action == action]


def _env(home):
    return (home / ".env").read_text(encoding="utf-8")


# -- finding 4816707261: a variable that more than one line sets -----------------------------------
# Hermes' writer replaces the first line that sets the variable, and a later line wins when the profile
# reads the file; the earlier writer of provision dropped the later lines. A run that made a key and then
# found the variable shadowed advised the same command again, and every repeat retired its key, made
# another one and found the same later line.


@pytest.mark.parametrize(
    "lines",
    [
        f"{VAR}=\nKEEP=1\n{VAR}=\n",  # two empty assignments
        f"{VAR}=ctx_hand_set_value_1234567890\nKEEP=1\nexport {VAR} = \n",  # a value, then an empty one
    ],
    ids=["two-empty", "value-then-empty"],
)
def test_a_variable_more_than_one_line_sets_sends_nothing_until_the_lines_are_one(ctx, tmp_path, capsys, lines):
    home = _home(tmp_path)
    (home / ".env").write_text(lines, encoding="utf-8")
    for _attempt in range(2):  # the repeat the run's message would advise
        rc = _provision(home)
        out = capsys.readouterr().out
        assert rc == 1 and VAR in out and "2 lines" in out and "nothing was sent" in out, out
    assert ctx.count() == 0 and not _labelled(ctx), "no request and no key while the variable is set twice"
    assert _env(home) == lines, "the operator's lines stay as they are"
    (home / ".env").write_text(f"KEEP=1\n{VAR}=\n", encoding="utf-8")  # the operator keeps one line
    assert _provision(home) == 0
    (key,) = _active(ctx)
    assert len(_labelled(ctx)) == 1 and cli._env_values(str(home)) == {"KEEP": "1", VAR: key.secret}


# -- finding 4816373535 (the reply 4816715862): a lost answer proves no key by its time --------------
# A run whose set got no clear answer is repeated; without the key's id (the answer never came) the
# repeat matched a key of the label by ctx's created_at within minutes of the note. Another machine with a
# profile of this name makes such a key when the first run's set never reached ctx, and the repeat retired
# it. The run now chooses the set's X-Request-ID before it sends and notes it; ctx records the request id
# in the audit row of every key the set makes, and only the key whose create row carries the noted id is
# the stopped run's.


def _unsent(monkeypatch):
    """The set never reaches ctx and no answer comes (a proxy's 502 before ctx, a timeout): nothing made."""
    real = cli._manage_once

    def unsent(url, key, payload):
        if payload.get("action") == "keyset-provision":
            raise cli._client.CtxApiError("connection error: timed out")
        return real(url, key, payload)

    monkeypatch.setattr(cli, "_manage_once", unsent)
    return real


def _lost(monkeypatch):
    """ctx commits the set; its answer is lost on the way back (no key id reaches the run)."""
    real = cli._manage_once

    def lost(url, key, payload):
        answer = real(url, key, payload)
        if payload.get("action") == "keyset-provision":
            raise cli._client.CtxApiError("connection error: reset by peer")
        return answer

    monkeypatch.setattr(cli, "_manage_once", lost)
    return real


@pytest.mark.parametrize("replace", [(), ("--replace",)], ids=["repeat", "replace"])
@pytest.mark.parametrize("other_group", ["a-b", "a_b"])
def test_a_set_that_never_reached_ctx_retires_no_key_another_machine_made_since(
    ctx, tmp_path, monkeypatch, capsys, replace, other_group
):
    """Machine A's set for ``a_b`` never reached ctx; machine B (a profile of the same name, no shared
    lock) provisions ``a-b`` or ``a_b`` of the same server right after: same label, same scope, a key made
    within the note's minutes. A's repeat, with or without ``--replace``, must not take it for its own."""
    host_a, host_b = _home(tmp_path / "host-a"), _home(tmp_path / "host-b")
    real = _unsent(monkeypatch)
    assert _provision(host_a, "a_b") == 1
    monkeypatch.setattr(cli, "_manage_once", real)
    assert not _labelled(ctx) and cli._stopped_runs(str(host_a))[LABEL].get("group") == "a_b"
    assert _provision(host_b, other_group) == 0
    (b_key,) = _active(ctx)
    capsys.readouterr()
    assert _provision(host_a, "a_b", *replace) == 1
    out = capsys.readouterr().out
    assert b_key.id in out and "no run of this profile left it" in out and "Nothing was created" in out, out
    assert b_key.active and not _sent(ctx, "api-key-update") and len(_sent(ctx, "keyset-provision")) == 1
    assert _env(host_b) == f"{VAR}={b_key.secret}\n" and not (host_a / ".env").exists()


@pytest.mark.parametrize("replace", [(), ("--replace",)], ids=["repeat", "replace"])
def test_a_lost_answer_is_tied_to_its_key_by_the_request_id_ctx_recorded(ctx, tmp_path, monkeypatch, replace):
    """Guard and form: the run notes the request id it sends the set with, ctx keeps it in the key's create
    row, and the repeat (with or without ``--replace``) retires exactly that key."""
    home = _home(tmp_path)
    real = _lost(monkeypatch)
    assert _provision(home, "members") == 1
    monkeypatch.setattr(cli, "_manage_once", real)
    (stopped,) = _active(ctx)
    note = cli._stopped_runs(str(home))[LABEL]
    assert "id" not in note and len(note.get("request", "")) == 32, note
    assert stopped.request_id == note["request"], "the set carried the noted X-Request-ID"
    noted = [
        (row["action"], row["entity_key"]) for row in ctx.audit if row["metadata"]["request_id"] == note["request"]
    ]
    assert noted == [("create", stopped.id)]
    assert _provision(home, "members", *replace) == 0
    (active,) = _active(ctx)
    assert not stopped.active and active is not stopped and _env(home) == f"{VAR}={active.secret}\n"
    assert cli._stopped_runs(str(home)) == {}


def test_a_request_id_a_proxy_replaced_proves_no_key(ctx, tmp_path, monkeypatch, capsys):
    """A proxy in front of ctx sets its own X-Request-ID: the key's create row carries another id, so the
    lost answer's key is not tied to the run; the repeat names it with the way by hand, deactivates
    nothing and makes nothing."""
    ctx.keeps_request_ids = False
    home = _home(tmp_path)
    real = _lost(monkeypatch)
    assert _provision(home, "members") == 1
    monkeypatch.setattr(cli, "_manage_once", real)
    (stopped,) = _active(ctx)
    capsys.readouterr()
    assert _provision(home, "members") == 1
    out = capsys.readouterr().out
    assert stopped.id in out and "api-key-update" in out and "Nothing was created" in out, out
    assert stopped.active and not _sent(ctx, "api-key-update") and len(_sent(ctx, "keyset-provision")) == 1


def test_an_audit_trail_ctx_does_not_answer_retires_nothing(ctx, tmp_path, monkeypatch, capsys):
    """The repeat cannot read the key's audit row (ctx answers 503): it neither retires nor rotates, and
    sends no set; once the trail answers, the repeat goes on."""
    home = _home(tmp_path)
    real = _lost(monkeypatch)
    assert _provision(home, "members") == 1
    monkeypatch.setattr(cli, "_manage_once", real)
    (stopped,) = _active(ctx)
    real_audit = ctx._audit
    monkeypatch.setattr(ctx, "_audit", lambda caller, query: (503, {"success": False, "error": "busy"}))
    capsys.readouterr()
    assert _provision(home, "members") == 1
    out = capsys.readouterr().out
    assert "audit" in out and "HTTP 503" in out and "nothing was created" in out, out
    assert stopped.active and not _sent(ctx, "api-key-update") and len(_sent(ctx, "keyset-provision")) == 1
    monkeypatch.setattr(ctx, "_audit", real_audit)
    assert _provision(home, "members") == 0 and not stopped.active


def test_the_fake_keeps_a_valid_request_id_and_serves_a_tenant_its_key_rows(ctx):
    """``X-Request-ID`` (go:middleware.go:186-212): a valid id is kept, any other replaced; the key's
    create row carries it (migration 160); ``GET /api/audit`` serves a tenant-admin its own tenant's rows
    and a member key nothing (go:middleware.go RequireAdminOrTenantAdmin)."""
    member = ctx.add_key(secret="ctx_member_key_r4c_fake_1", tenant="t", home="t:d2ix-members", label=LABEL)
    foreign = ctx.add_key(secret="ctx_foreign_key_r4c_fake_1", tenant="u", home="u:main", label=LABEL)
    body = {
        "action": "keyset-provision",
        "data": {"scopes": ["d2ix-k"], "keys": [{"label": "x", "home_scope": "d2ix-k", "allowed_scopes": []}]},
    }
    _status, made, _echo = ctx._answer(
        "POST", "/api/manage", "keyset-provision", body, ADMIN_KEY, [], [], request_id="0a1b-2c3d"
    )
    key_id = made["keys"][0]["id"]

    def audit(secret, key_id):
        return ctx._answer("GET", "/api/audit", "", {"entity": "api_key", "id": key_id}, secret, [], [])[:2]

    status, trail = audit(ADMIN_KEY, key_id)
    assert status == 200 and [(r["action"], r["metadata"]["request_id"]) for r in trail["rows"]] == [
        ("create", "0a1b-2c3d")
    ]
    assert audit(ADMIN_KEY, foreign.id) == (200, {"success": True, "entity": "api_key", "rows": []})
    assert audit(member.secret, key_id)[0] == 403
    for sent, kept in (("0a1b-2c3d", True), ("not-hex", False), ("a" * 65, False)):
        request = urllib.request.Request(f"{ctx.url}/api/whoami", headers={"X-Request-ID": sent})  # noqa: S310
        with pytest.raises(urllib.error.HTTPError) as answer:  # no key: 401, with the request's id
            urllib.request.urlopen(request, timeout=5)  # noqa: S310 — the fake on 127.0.0.1
        assert (answer.value.headers.get("X-Request-ID") == sent) is kept


def test_a_variable_one_line_sets_is_no_duplicate(ctx, tmp_path):
    """Guard: one assignment of the variable (an empty one), a comment that names it and another variable
    whose name begins with it are one line that sets it."""
    home = _home(tmp_path)
    (home / ".env").write_text(f"# {VAR}=old\n{VAR}_OLD=1\n{VAR}=\n", encoding="utf-8")
    assert _provision(home) == 0
    (key,) = _active(ctx)
    assert cli._env_values(str(home)) == {f"{VAR}_OLD": "1", VAR: key.secret}
