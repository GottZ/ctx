"""``access provision`` against runs that interleave (PR review of the plugin layer). The interleavings
are made with event barriers around the manage call that changes ctx, never by guessing with sleeps.

A first run never deactivates a key: only ``--replace`` sends ``replace_label``. A run that stopped
between ctx and its ``.env`` line is repeated without a switch: the profile home recorded that it sent
the set, and the repeat deactivates exactly the keys of that run (by id, ``api-key-update``), never a
key of the label another machine made. ctx itself mints a key of a label that an active key already
carries when ``replace_label`` is not sent (go:internal/store/keyset.go ``keysetReplaceTx`` returns
before any check without it; ``context_api_keys.label`` is not unique, go:migrations/113_baseline.sql
around line 5221), so two machines that serve one server with a profile of the same name can end with
two active keys of that label; neither run deactivates the other's."""

from __future__ import annotations

import threading

import pytest
from fakes import access_host as ah

_PKG = ah.load_plugin("ctx_checkpoint_access_seam_provision_race")
cli = ah.plugin_module(_PKG, "memory.access_cli")

ADMIN_KEY = "ctx_admin_MARKED_FAKE_KEY_race"
LABEL = "hermes:discord:111:members"
WAIT_S = 10.0  # the most a barrier waits: a run that never reaches it fails the test, it does not hang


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


def _provision(home, group, *extra):
    argv = ["provision", "--server", "discord:111", "--profile", "members", "--group", group]
    return cli.run_access([*argv, "--admin-key-env", "CTX_ADMIN", *extra], hermes_home=str(home))


def _labelled(fake):
    return [key for key in fake.keys.values() if key.label == LABEL]


def _env(home):
    return (home / ".env").read_text(encoding="utf-8")


def _sent(fake, action):
    return [r.body for r in fake.requests("/api/manage") if r.action == action]


class _Gate:
    """Holds the run of one thread at its ``keyset-provision`` call: ``before`` (the call not sent yet,
    the key check passed) or ``after`` (ctx committed, the answer not handed back yet), until
    ``finish``. Runs of other threads pass."""

    def __init__(self, monkeypatch, where: str) -> None:
        self.reached = threading.Event()
        self.release = threading.Event()
        self.thread: threading.Thread | None = None
        real = cli._manage_once

        def gated(url, key, payload):
            mine = threading.current_thread() is self.thread and payload.get("action") == "keyset-provision"
            if mine and where == "before":
                self.reached.set()
                assert self.release.wait(WAIT_S), "the gate was never released"
            answer = real(url, key, payload)
            if mine and where == "after":
                self.reached.set()
                assert self.release.wait(WAIT_S), "the gate was never released"
            return answer

        monkeypatch.setattr(cli, "_manage_once", gated)

    def start(self, run) -> list:
        result: list = []
        self.thread = threading.Thread(target=lambda: result.append(run()), daemon=True)
        self.thread.start()
        assert self.reached.wait(WAIT_S), "the held run never reached its keyset-provision call"
        return result

    def finish(self) -> None:
        self.release.set()
        assert self.thread is not None
        self.thread.join(WAIT_S)
        assert not self.thread.is_alive()


def _stop_before_the_env_line(monkeypatch, home, group="members"):
    """One run that made its key at ctx and stopped before its ``.env`` line (the disk refused it)."""
    real = cli._atomic_write

    def broken(path, data):
        raise OSError("disk full")

    monkeypatch.setattr(cli, "_atomic_write", broken)
    assert _provision(home, group) == 1
    monkeypatch.setattr(cli, "_atomic_write", real)


# -- finding 4815624939: a first run deactivates no key -------------------------------------------


def test_a_first_run_sends_no_replace_label_and_replace_sends_it(ctx, tmp_path):
    home = _home(tmp_path)
    assert _provision(home, "members") == 0
    assert _provision(home, "members", "--replace") == 0
    sent = [call["data"]["keys"][0]["replace_label"] for call in _sent(ctx, "keyset-provision")]
    assert sent == [False, True]


def test_two_first_runs_on_two_machines_deactivate_no_key(ctx, tmp_path, monkeypatch):
    """Two machines serve server 111 with a profile named ``members`` each (one label, no shared lock).
    Run A (group members) passed its key check and is about to send its set; run B (group mods) runs
    whole meanwhile. A's commit must not deactivate B's key, which nobody asked to replace."""
    host_a, host_b = _home(tmp_path / "host-a"), _home(tmp_path / "host-b")
    gate = _Gate(monkeypatch, "before")
    result = gate.start(lambda: _provision(host_a, "members"))
    assert _provision(host_b, "mods") == 0
    gate.finish()
    assert result == [0]
    (b_key,) = [key for key in _labelled(ctx) if key.home.endswith("-mods")]
    assert b_key.active, "the first run of another machine deactivated a key nobody asked to replace"
    assert _env(host_b) == f"CTX_KEY_111_MEMBERS={b_key.secret}\n"
    # ctx refuses no second active key of a label without replace_label: both stay (the named gap).
    assert sorted(key.home.rsplit("-", 1)[-1] for key in _labelled(ctx) if key.active) == ["members", "mods"]


def test_a_key_of_this_group_that_another_machine_holds_is_not_replaced_without_replace(ctx, tmp_path, capsys):
    """ctx holds an active key of the label in the group's own scope and this profile's ``.env`` none,
    but this home never sent a set for it: another machine's key, not a stopped run of this one."""
    host_a, host_b = _home(tmp_path / "host-a"), _home(tmp_path / "host-b")
    assert _provision(host_b, "members") == 0
    (b_key,) = _labelled(ctx)
    capsys.readouterr()
    assert _provision(host_a, "members") == 1
    out = capsys.readouterr().out
    assert "--replace" in out and LABEL in out, out
    assert b_key.active and len(_sent(ctx, "keyset-provision")) == 1 and not _sent(ctx, "api-key-update")
    assert not (host_a / ".env").exists()
    assert _provision(host_a, "members", "--replace") == 0  # asked for: replaced
    assert not b_key.active


def test_a_stopped_run_is_repeated_without_a_switch_and_retires_only_its_own_key(ctx, tmp_path, monkeypatch):
    home = _home(tmp_path)
    _stop_before_the_env_line(monkeypatch, home)
    (stopped,) = _labelled(ctx)
    assert stopped.active and not (home / ".env").exists()
    assert _provision(home, "members") == 0
    first, second = _sent(ctx, "keyset-provision")
    assert first["data"]["keys"][0]["replace_label"] is False and second["data"]["keys"][0]["replace_label"] is False
    assert _sent(ctx, "api-key-update") == [{"action": "api-key-update", "data": {"id": stopped.id, "active": False}}]
    (active,) = [key for key in _labelled(ctx) if key.active]
    assert not stopped.active and active is not stopped
    assert _env(home) == f"CTX_KEY_111_MEMBERS={active.secret}\n"


def test_a_stopped_run_s_key_ctx_keeps_active_stops_the_repeat_before_a_new_set(ctx, tmp_path, monkeypatch, capsys):
    home = _home(tmp_path)
    _stop_before_the_env_line(monkeypatch, home)
    (stopped,) = _labelled(ctx)
    real = cli._manage_once

    def refusing(url, key, payload):
        if payload.get("action") == "api-key-update":
            return {"success": False, "error": "key not found"}
        return real(url, key, payload)

    monkeypatch.setattr(cli, "_manage_once", refusing)
    capsys.readouterr()
    assert _provision(home, "members") == 1
    out = capsys.readouterr().out
    assert stopped.id in out and "key not found" in out and "nothing was created" in out, out
    assert len(_sent(ctx, "keyset-provision")) == 1 and stopped.active and not (home / ".env").exists()


def test_the_repeat_retires_no_key_of_the_label_that_is_not_a_member_key(ctx, tmp_path, monkeypatch, capsys):
    """provision makes member keys only (as ctx's replace_label spares every other key): an admin key that
    carries the label in the group's scope is not a stopped run's key, whoever runs the repeat."""
    home = _home(tmp_path)
    _stop_before_the_env_line(monkeypatch, home)
    (stopped,) = _labelled(ctx)
    admin = ctx.add_key(secret="ctx_admin_key_with_label_1", tenant="t", home=stopped.home, label=LABEL, role="admin")
    capsys.readouterr()
    assert _provision(home, "members") == 1
    out = capsys.readouterr().out
    assert admin.id in out and "api-key-delete" in out, out
    assert admin.active and stopped.active and not _sent(ctx, "api-key-update")
    assert len(_sent(ctx, "keyset-provision")) == 1


def test_a_key_whose_env_line_the_operator_removed_is_not_taken_for_a_stopped_run(ctx, tmp_path, capsys):
    """A run that wrote its line forgets that it sent the set: the key is no stopped run's any more."""
    home = _home(tmp_path)
    assert _provision(home, "members") == 0
    (key,) = _labelled(ctx)
    (home / ".env").write_text("", encoding="utf-8")
    capsys.readouterr()
    assert _provision(home, "members") == 1
    assert "--replace" in capsys.readouterr().out
    assert key.active and len(_sent(ctx, "keyset-provision")) == 1 and not _sent(ctx, "api-key-update")


def test_a_set_ctx_refused_leaves_no_stopped_run_behind(ctx, tmp_path, capsys):
    """ctx refused the set (its key quota): nothing was made, so a key of the label that another
    machine makes afterwards is not this home's stopped run."""
    host_a, host_b = _home(tmp_path / "host-a"), _home(tmp_path / "host-b")
    ctx.max_keys = len([key for key in ctx.keys.values() if key.active])
    assert _provision(host_a, "members") == 1
    assert "nothing was created" in capsys.readouterr().out
    ctx.max_keys = None
    assert _provision(host_b, "members") == 0
    (b_key,) = _labelled(ctx)
    assert _provision(host_a, "members") == 1
    assert b_key.active and not _sent(ctx, "api-key-update")


def test_the_fake_deactivates_a_key_by_id_as_ctx_does(ctx):
    """``api-key-update`` (go:internal/handler/context_manage.go handleApiKeyUpdate): ``{id, active}``,
    the caller's tenant only; another tenant's key or no key answers 200 ``key not found``."""
    member = ctx.add_key(secret="ctx_member_key_for_update_1", tenant="t", home="t:d2ix-members", label=LABEL)
    foreign = ctx.add_key(secret="ctx_foreign_key_for_update_1", tenant="u", home="u:main", label=LABEL)

    def update(data):
        body = {"action": "api-key-update", "data": data}
        return ctx._answer("POST", "/api/manage", "api-key-update", body, ADMIN_KEY, [], [])[:2]

    status, body = update({"id": foreign.id, "active": False})
    assert (status, body) == (200, {"success": False, "error": "key not found"}) and foreign.active
    status, body = update({"id": member.id})
    assert status == 400 and body["success"] is False and member.active
    status, body = update({"id": member.id, "active": "false"})
    assert (status, body["error"]) == (400, "Invalid data: expected {id, tenant_role?, active?}") and member.active
    status, body = update({"id": member.id, "active": False})
    assert status == 200 and body["success"] is True and body["key"]["id"] == member.id
    assert body["key"]["active"] is False and not member.active
