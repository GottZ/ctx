"""``access provision`` against runs that interleave (PR review of the plugin layer). The interleavings
are made with event barriers around the manage call that changes ctx, never by guessing with sleeps.

A first run never deactivates a key: only ``--replace`` names keys to replace (``replace_ids``; at an older
ctx ``replace_label``). ctx refuses a set while the label has an active key the set does not replace (409
with ``labels``, under the tenant lock, nothing made; a deactivated key does not count —
go:internal/store/keyset.go ``keysetLabelsTakenTx``), so of two machines that provision one label at once,
one gets the key and the other the refusal. A run that stopped between ctx and its ``.env`` line is
repeated without a switch: the profile home noted that it sent the set, with the X-Request-ID it sent it
with (and the key's id once ctx answered), and the repeat deactivates by id the key the note explains — the
noted id, or without one the key that carries the noted request id as its ``client_ref`` or in its create
row in ctx's audit trail — then sends a set that replaces none; any other key of the label is another
machine's and refused without ``--replace``. Every test runs against a ctx that takes ``replace_ids`` and
an older one.

In one profile home, runs take turns under a lock that fails closed, held from the key check through
the requests that change ctx to the ``.env`` line: a second run sees what the first committed, and the
``.env`` ends with the key ctx committed last. A run that cannot have the lock sends nothing."""

from __future__ import annotations

import errno
import threading
from datetime import datetime, timedelta, timezone

import pytest
from fakes import access_host as ah

_PKG = ah.load_plugin("ctx_checkpoint_access_seam_provision_race")
cli = ah.plugin_module(_PKG, "memory.access_cli")

ADMIN_KEY = "ctx_admin_MARKED_FAKE_KEY_race"
LABEL = "hermes:discord:111:members"
WAIT_S = 10.0  # the most a barrier waits: a run that never reaches it fails the test, it does not hang


@pytest.fixture(params=[False, True], ids=["ctx", "older ctx"])
def ctx(fake_ctx, monkeypatch, tmp_path, request):
    fake_ctx.without_replace_ids = request.param  # before 5.103.57: the run then sends what 0.21.1 sent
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
    """What ctx decoded; an older ctx refuses the set that names ``replace_ids`` first (400), nothing done."""
    return [r.body for r in fake.requests("/api/manage") if r.action == action and r.status != 400]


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
    real = cli._write_env_line

    def broken(home, name, value):
        raise OSError("disk full")

    monkeypatch.setattr(cli, "_write_env_line", broken)
    assert _provision(home, group) == 1
    monkeypatch.setattr(cli, "_write_env_line", real)


# -- finding 4815624939: a first run deactivates no key -------------------------------------------


def _replaces(call):
    """What a set replaces: the ids it names, or (at an older ctx) every active key of the label."""
    (key,) = call["data"]["keys"]
    assert ("replace_ids" in key) is not ("replace_label" in key)
    return key["replace_ids"] if "replace_ids" in key else key["replace_label"]


def test_a_first_run_replaces_no_key_and_replace_does(ctx, tmp_path):
    home = _home(tmp_path)
    assert _provision(home, "members") == 0
    (first,) = _labelled(ctx)
    assert _provision(home, "members", "--replace") == 0
    sent = [_replaces(call) for call in _sent(ctx, "keyset-provision")]
    assert sent == ([False, True] if ctx.without_replace_ids else [[], [first.id]])


def test_two_first_runs_on_two_machines_end_with_one_key_and_ctx_s_refusal(ctx, tmp_path, monkeypatch, capsys):
    """Two machines serve server 111 with a profile named ``members`` each (one label, no shared lock).
    Run A (group members) passed its key check and is about to send its set; run B (group mods) runs
    whole meanwhile. A's set must neither deactivate B's key nor add a second active key of the label:
    ctx refuses it (409, the label taken), and A says what to do and writes nothing."""
    host_a, host_b = _home(tmp_path / "host-a"), _home(tmp_path / "host-b")
    gate = _Gate(monkeypatch, "before")
    result = gate.start(lambda: _provision(host_a, "members"))
    assert _provision(host_b, "mods") == 0
    capsys.readouterr()
    gate.finish()
    assert result == [1]
    out = capsys.readouterr().out
    assert "nothing was created" in out and LABEL in out and "--replace" in out and "another machine" in out, out
    (b_key,) = _labelled(ctx)
    assert b_key.active and b_key.home.endswith("-mods"), "a key nobody asked to replace was deactivated"
    assert _env(host_b) == f"CTX_KEY_111_MEMBERS={b_key.secret}\n" and not (host_a / ".env").exists()
    assert cli._stopped_runs(str(host_a)) == {}, "a refused set leaves no stopped run to repeat"


def test_a_key_of_this_group_that_another_machine_holds_is_not_replaced_without_replace(ctx, tmp_path, capsys):
    """ctx holds an active key of the label in the group's own scope and this profile's ``.env`` none,
    but this home never sent a set for it: another machine's key, not a stopped run of this one. Nothing
    here ties it to this group either, so ``--replace`` is refused as well (test_access_seam_provision_identity)."""
    host_a, host_b = _home(tmp_path / "host-a"), _home(tmp_path / "host-b")
    assert _provision(host_b, "members") == 0
    (b_key,) = _labelled(ctx)
    capsys.readouterr()
    assert _provision(host_a, "members") == 1
    out = capsys.readouterr().out
    assert "--replace" in out and LABEL in out, out
    assert b_key.active and len(_sent(ctx, "keyset-provision")) == 1 and not _sent(ctx, "api-key-update")
    assert not (host_a / ".env").exists()
    assert _provision(host_a, "members", "--replace") == 1  # no record ties B's key to this group here
    assert b_key.active and len(_sent(ctx, "keyset-provision")) == 1


def test_a_stopped_run_is_repeated_without_a_switch_and_retires_only_its_own_key(ctx, tmp_path, monkeypatch):
    home = _home(tmp_path)
    _stop_before_the_env_line(monkeypatch, home)
    (stopped,) = _labelled(ctx)
    assert stopped.active and not (home / ".env").exists()
    assert _provision(home, "members") == 0
    first, second = _sent(ctx, "keyset-provision")
    assert not _replaces(first) and not _replaces(second)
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


def test_a_repeat_whose_label_another_machine_takes_meanwhile_is_refused(ctx, tmp_path, monkeypatch, capsys):
    """The repeat of a stopped run deactivated that run's key by id; before it sends its new set, another
    machine (a profile of the same name, no shared lock) provisions the label. ctx refuses the repeat's
    set (409: a deactivated key does not count, the other machine's does), so one key of the label stays
    active. The repeat writes no line and forgets the stopped run, so a later repeat does not take the
    other machine's key for it."""
    host_a, host_b = _home(tmp_path / "host-a"), _home(tmp_path / "host-b")
    _stop_before_the_env_line(monkeypatch, host_a)
    (stopped,) = _labelled(ctx)
    real, other = cli._manage_once, {}

    def meanwhile(url, key, payload):
        answer = real(url, key, payload)
        if payload.get("action") == "api-key-update" and not other:
            other["started"] = True
            other["rc"] = _provision(host_b, "members")
        return answer

    monkeypatch.setattr(cli, "_manage_once", meanwhile)
    capsys.readouterr()
    assert _provision(host_a, "members") == 1
    out = capsys.readouterr().out
    assert other["rc"] == 0 and "nothing was created" in out and LABEL in out and "--replace" in out, out
    (b_key,) = [key for key in _labelled(ctx) if key.active]
    assert not stopped.active and b_key is not stopped and _env(host_b) == f"CTX_KEY_111_MEMBERS={b_key.secret}\n"
    assert not (host_a / ".env").exists()
    assert _provision(host_a, "members") == 1  # no stopped run any more: B's key is not retired
    assert b_key.active and len(_sent(ctx, "api-key-update")) == 1


def test_a_repeat_retires_only_the_key_ctx_named_to_its_stopped_run(ctx, tmp_path, monkeypatch, capsys):
    """The stopped run got ctx's answer (its key's id) and failed at the ``.env`` line. Its key is revoked
    by hand later and another machine provisions the label; the repeat here must not take that key for
    the stopped run's."""
    host_a, host_b = _home(tmp_path / "host-a"), _home(tmp_path / "host-b")
    _stop_before_the_env_line(monkeypatch, host_a)
    (stopped,) = _labelled(ctx)
    stopped.active = False  # revoked by hand (api-key-update active=false)
    assert _provision(host_b, "members") == 0
    (b_key,) = [key for key in _labelled(ctx) if key.active]
    capsys.readouterr()
    assert _provision(host_a, "members") == 1
    out = capsys.readouterr().out
    assert LABEL in out and "--replace" in out, out
    assert b_key.active and not _sent(ctx, "api-key-update") and not (host_a / ".env").exists()


def _lose_the_answer(monkeypatch):
    """ctx commits the set; its answer is lost on the way back (no key id reaches the run)."""
    real = cli._manage_once

    def lost(url, key, payload):
        answer = real(url, key, payload)
        if payload.get("action") == "keyset-provision":
            raise cli._client.CtxApiError("connection error: reset by peer")
        return answer

    monkeypatch.setattr(cli, "_manage_once", lost)
    return real


def test_a_run_whose_answer_was_lost_is_repeated_and_retires_the_key_its_request_made(ctx, tmp_path, monkeypatch):
    home = _home(tmp_path)
    real = _lose_the_answer(monkeypatch)
    assert _provision(home, "members") == 1
    monkeypatch.setattr(cli, "_manage_once", real)
    (stopped,) = _labelled(ctx)
    assert _provision(home, "members") == 0
    assert _sent(ctx, "api-key-update") == [{"action": "api-key-update", "data": {"id": stopped.id, "active": False}}]
    (active,) = [key for key in _labelled(ctx) if key.active]
    assert _env(home) == f"CTX_KEY_111_MEMBERS={active.secret}\n"


def test_a_note_without_a_key_id_retires_no_key_made_long_after_it(ctx, tmp_path, monkeypatch, capsys):
    """A run lost ctx's answer a day ago and was never repeated; its key was revoked by hand since, and
    another machine has just provisioned the label. That key's create row carries another request id."""
    host_a, host_b = _home(tmp_path / "host-a"), _home(tmp_path / "host-b")
    real = _lose_the_answer(monkeypatch)
    yesterday = (datetime.now(timezone.utc) - timedelta(days=1)).strftime("%Y-%m-%dT%H:%M:%SZ")
    with monkeypatch.context() as earlier:
        earlier.setattr(cli._status, "_now_text", lambda: yesterday)
        assert _provision(host_a, "members") == 1
    monkeypatch.setattr(cli, "_manage_once", real)
    (stopped,) = _labelled(ctx)
    stopped.active = False
    assert _provision(host_b, "members") == 0
    (b_key,) = [key for key in _labelled(ctx) if key.active]
    capsys.readouterr()
    assert _provision(host_a, "members") == 1
    assert "--replace" in capsys.readouterr().out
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


def test_the_fake_refuses_a_set_whose_label_an_active_key_carries_as_ctx_does(ctx):
    """keyset-provision (go:internal/store/keyset.go ``keysetLabelsTakenTx``, handler ``writeKeysetError``):
    a key without ``replace_label`` whose label an active key of the tenant carries refuses the whole set
    with 409 ``{success, error, labels}`` (labels sorted bytewise, no ``code``), checked under the tenant
    lock before the scopes (403) and the quotas (429); nothing is made, no scope either. A deactivated key
    does not count, ``replace_label`` is not checked, another tenant's key does not count; the 409 of
    ``replace_label`` at an administrative key carries ``labels`` too."""
    ctx.add_key(secret="ctx_member_lab_b_000001", tenant="t", home="t:main", label="lab-b")
    ctx.add_key(secret="ctx_member_lab_c_000001", tenant="t", home="t:main", label="Lab-c")
    gone = ctx.add_key(secret="ctx_member_lab_d_000001", tenant="t", home="t:main", label="lab-d", active=False)
    ctx.add_key(secret="ctx_foreign_lab_e_00001", tenant="u", home="u:main", label="lab-e")
    ctx.add_key(secret="ctx_admin_lab_f_0000001", tenant="t", home="t:main", label="lab-f", role="admin")

    def provision(*keys, scopes=("s1",)):
        specs = [{"label": label, "home_scope": home, "replace_label": replace} for label, home, replace in keys]
        body = {"action": "keyset-provision", "data": {"scopes": list(scopes), "keys": specs}}
        status, answer, _echo = ctx._answer("POST", "/api/manage", "keyset-provision", body, ADMIN_KEY, [], [])
        return status, answer

    before = len(ctx.keys)
    status, answer = provision(("lab-b", "s1", False), ("Lab-c", "s1", False), ("lab-new", "s1", False))
    assert status == 409 and set(answer) == {"success", "error", "labels"} and answer["success"] is False
    assert answer["labels"] == ["Lab-c", "lab-b"] and "lab-b" in answer["error"]
    assert len(ctx.keys) == before and "t:s1" not in ctx.scopes
    assert provision(("lab-b", "u:main", False))[0] == 409, "the label is checked before the scopes (403)"
    ctx.max_scopes = 0
    assert provision(("lab-b", "s1", False))[0] == 409, "the label is checked before the quotas (429)"
    ctx.max_scopes = None
    assert provision(("lab-d", "s1", False))[0] == 200 and not gone.active, "a deactivated key does not count"
    assert provision(("lab-e", "s1", False))[0] == 200, "another tenant's key does not count"
    assert provision(("lab-b", "s1", True))[0] == 200, "replace_label replaces, it is not refused"
    status, answer = provision(("lab-f", "s1", True))
    assert status == 409 and answer["labels"] == ["lab-f"] and "not a member key" in answer["error"]


# -- finding 4815624942: one provision at a time per profile home, check to .env line ------------
# A run that cannot have the profile's lock within its wait (shortened here: the held run holds it until
# the test releases it, so the wait only bounds the test) returns before it sends anything.

LOCK_WAIT_S = 0.2


def test_two_rotations_in_one_profile_home_leave_the_active_key_in_the_env(ctx, tmp_path, monkeypatch, capsys):
    """Rotation A committed K1 at ctx and its answer is held; rotation B runs meanwhile. Without a lock
    around request and line, B would commit K2 (deactivating K1) and save it first, then A would save
    the inactive K1."""
    monkeypatch.setattr(cli, "PROVISION_LOCK_WAIT_S", LOCK_WAIT_S)
    home = _home(tmp_path)
    assert _provision(home, "members") == 0
    gate = _Gate(monkeypatch, "after")
    result = gate.start(lambda: _provision(home, "members", "--replace"))
    sent = ctx.count()
    capsys.readouterr()
    assert _provision(home, "members", "--replace") == 1
    out = capsys.readouterr().out
    assert "another provision runs in this profile" in out and "nothing was sent" in out, out
    assert ctx.count() == sent, "the run without the lock sent a request"
    gate.finish()
    assert result == [0]
    (active,) = [key for key in _labelled(ctx) if key.active]
    assert _env(home) == f"CTX_KEY_111_MEMBERS={active.secret}\n"


def test_two_first_runs_in_one_profile_home_do_not_share_the_variable(ctx, tmp_path, monkeypatch, capsys):
    """Run A (group members) passed its key check and is about to send its set; run B (group mods) runs in
    the same profile home meanwhile. Both would pass the check and write the one variable of the server and
    profile, the later line naming the other group's key."""
    monkeypatch.setattr(cli, "PROVISION_LOCK_WAIT_S", LOCK_WAIT_S)
    home = _home(tmp_path)
    gate = _Gate(monkeypatch, "before")
    result = gate.start(lambda: _provision(home, "members"))
    sent = ctx.count()
    capsys.readouterr()
    assert _provision(home, "mods") == 1
    assert "another provision runs in this profile" in capsys.readouterr().out
    assert ctx.count() == sent
    gate.finish()
    assert result == [0]
    (key,) = _labelled(ctx)
    assert key.active and key.home.endswith("-members") and _env(home) == f"CTX_KEY_111_MEMBERS={key.secret}\n"


def test_the_lock_is_held_until_the_env_line_is_written(ctx, tmp_path, monkeypatch, capsys):
    """Rotation A has its answer and is about to write its ``.env`` line (held at the write); rotation B
    runs meanwhile. A lock released with the answer would let B commit and save its key, and A would
    then save its own, deactivated one."""
    monkeypatch.setattr(cli, "PROVISION_LOCK_WAIT_S", LOCK_WAIT_S)
    home = _home(tmp_path)
    assert _provision(home, "members") == 0
    reached, release, held = threading.Event(), threading.Event(), {}
    real = cli._write_env_line

    def writing(home, name, value):
        if threading.current_thread() is held.get("thread"):
            reached.set()
            assert release.wait(WAIT_S), "the write was never released"
        return real(home, name, value)

    monkeypatch.setattr(cli, "_write_env_line", writing)
    result: list = []
    run_a = threading.Thread(target=lambda: result.append(_provision(home, "members", "--replace")), daemon=True)
    held["thread"] = run_a
    run_a.start()
    try:
        assert reached.wait(WAIT_S), "rotation A never reached its .env line"
        sent = ctx.count()
        capsys.readouterr()
        rc_b = _provision(home, "members", "--replace")
        out_b = capsys.readouterr().out
    finally:
        release.set()
        run_a.join(WAIT_S)
    assert rc_b == 1 and "another provision runs in this profile" in out_b, out_b
    assert ctx.count() == sent and result == [0]
    (active,) = [key for key in _labelled(ctx) if key.active]
    assert _env(home) == f"CTX_KEY_111_MEMBERS={active.secret}\n"


def test_a_second_run_that_gets_the_lock_within_its_wait_goes_on(ctx, tmp_path, monkeypatch):
    """The lock is held elsewhere when the run starts and freed while it waits (the barrier: its first
    wait step); the run then takes it and provisions."""
    fcntl = pytest.importorskip("fcntl")
    home = _home(tmp_path)
    (home / "ctx_state").mkdir()
    waiting, runner = threading.Event(), {}
    real_sleep = cli.time.sleep

    def sleep(seconds):
        if threading.current_thread() is runner.get("thread"):
            waiting.set()
        real_sleep(seconds)

    monkeypatch.setattr(cli.time, "sleep", sleep)
    result: list = []
    with open(home / "ctx_state" / "access-provision.lock", "w") as other:
        fcntl.flock(other, fcntl.LOCK_EX)
        runner["thread"] = threading.Thread(target=lambda: result.append(_provision(home, "members")), daemon=True)
        runner["thread"].start()
        assert waiting.wait(WAIT_S), "the run never waited for the lock"
        assert ctx.count() == 0
    runner["thread"].join(WAIT_S)
    assert result == [0] and len(_sent(ctx, "keyset-provision")) == 1


def test_a_provision_lock_another_process_holds_changes_nothing_at_ctx(ctx, tmp_path, monkeypatch, capsys):
    fcntl = pytest.importorskip("fcntl")
    monkeypatch.setattr(cli, "PROVISION_LOCK_WAIT_S", LOCK_WAIT_S)
    home = _home(tmp_path)
    (home / "ctx_state").mkdir()
    with open(home / "ctx_state" / "access-provision.lock", "w") as held:
        fcntl.flock(held, fcntl.LOCK_EX)
        assert _provision(home, "members") == 1
        assert "another provision runs in this profile" in capsys.readouterr().out
        assert ctx.count() == 0 and not (home / ".env").exists()
    assert _provision(home, "members") == 0


def test_a_file_system_that_refuses_the_lock_lets_provision_send_nothing(ctx, tmp_path, monkeypatch, capsys):
    real = pytest.importorskip("fcntl")

    class NoLocks:
        LOCK_EX, LOCK_NB = real.LOCK_EX, real.LOCK_NB

        @staticmethod
        def flock(fd, operation):
            raise OSError(errno.ENOLCK, "No locks available")

    monkeypatch.setattr(cli, "fcntl", NoLocks)
    home = _home(tmp_path)
    assert _provision(home, "members") == 1
    assert "cannot be locked" in capsys.readouterr().out
    assert ctx.count() == 0 and not (home / ".env").exists()


def test_without_a_file_lock_provision_sends_nothing(ctx, tmp_path, monkeypatch, capsys):
    monkeypatch.setattr(cli, "fcntl", None)
    home = _home(tmp_path)
    assert _provision(home, "members") == 1
    assert "no file lock" in capsys.readouterr().out
    assert ctx.count() == 0 and not (home / ".env").exists()


# -- finding 4816373581: a rotation's repeat deactivates no key it cannot place ------------------


def test_a_rotation_s_repeat_does_not_deactivate_the_key_another_machine_made_since(ctx, tmp_path, monkeypatch, capsys):
    """Machine A's rotation made key K and stopped before its line. On machine B the operator replaced
    the group's key by hand since (K deactivated, a first run made K'). The same command again on A,
    ``--replace`` included, must not deactivate K' by the label."""
    host_a, host_b = _home(tmp_path / "host-a"), _home(tmp_path / "host-b")
    assert _provision(host_a, "members") == 0
    real = cli._write_env_line

    def broken(home, name, value):
        raise OSError("disk full")

    monkeypatch.setattr(cli, "_write_env_line", broken)
    assert _provision(host_a, "members", "--replace") == 1
    monkeypatch.setattr(cli, "_write_env_line", real)
    (stopped,) = [key for key in _labelled(ctx) if key.active]
    stopped.active = False  # by hand on machine B, then its first run
    assert _provision(host_b, "members") == 0
    (b_key,) = [key for key in _labelled(ctx) if key.active]
    capsys.readouterr()
    assert _provision(host_a, "members", "--replace") == 1
    out = capsys.readouterr().out
    assert b_key.id in out and "no record" in out, out
    assert b_key.active and _env(host_b) == f"CTX_KEY_111_MEMBERS={b_key.secret}\n"


def test_two_rotations_of_a_label_no_key_carries_are_decided_by_ctx(ctx, tmp_path, monkeypatch, capsys):
    """Two machines rotate a label whose key is gone (no active key, nothing to prove). Rotation A passed
    its check and is about to send; rotation B runs whole meanwhile. A found no key to replace, so its set
    replaces none: ctx refuses it (the label is taken now) instead of deactivating B's key."""
    host_a, host_b = _home(tmp_path / "host-a"), _home(tmp_path / "host-b")
    gate = _Gate(monkeypatch, "before")
    result = gate.start(lambda: _provision(host_a, "members", "--replace"))
    assert _provision(host_b, "members", "--replace") == 0
    capsys.readouterr()
    gate.finish()
    assert result == [1]
    out = capsys.readouterr().out
    assert "nothing was created" in out and LABEL in out and "made after this run's check" in out, out
    (b_key,) = [key for key in _labelled(ctx) if key.active]
    assert _env(host_b) == f"CTX_KEY_111_MEMBERS={b_key.secret}\n" and not (host_a / ".env").exists()
    # B's set and, refused after it, A's
    assert not any(_replaces(call) for call in _sent(ctx, "keyset-provision"))
