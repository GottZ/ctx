"""The open review points of ``access provision`` (GottZ/ctx#600): what a run notes and records belongs to one
ctx server and tenant, only ctx's own refusal says that nothing was created, a rotation whose answer was
lost is told as what it is, and a ``.env`` nobody can replace is found before ctx makes a key for it."""

from __future__ import annotations

import os
import pathlib
import types

import pytest
import test_access_seam_provision_identity as pi
from fakes import access_host as ah
from fakes.ctx_server import FakeCtx

cli, LABEL, VAR, ADMIN_KEY = pi.cli, pi.LABEL, pi.VAR, pi.ADMIN_KEY
_provision, _active, _labelled, _env, _home = pi._provision, pi._active, pi._labelled, pi._env, pi._home


@pytest.fixture(params=[False, True], ids=["ctx", "older ctx"])
def two(fake_ctx, monkeypatch, tmp_path, request):
    """(ctx A, ctx B, use): two ctx servers the operator administers; ``use(ctx)`` points the profile to one."""
    other = FakeCtx().start()
    for server in (fake_ctx, other):
        server.without_replace_ids = request.param  # before 5.103.57: the run then sends what 0.21.1 sent
        server.add_key(secret=ADMIN_KEY, tenant="t", home="t:main", role="admin")
    host = ah.install(monkeypatch, v8=True, secrets={"CTX_BASE_URL": fake_ctx.url, "CTX_ADMIN": ADMIN_KEY})
    monkeypatch.setenv("CTX_ADMIN", ADMIN_KEY)
    monkeypatch.setenv("HERMES_HOME", str(tmp_path / "process-home"))

    def use(server):
        host.secrets.set_base({**host.secrets.var.get(), "CTX_BASE_URL": server.url})

    try:
        yield fake_ctx, other, use
    finally:
        other.stop()


def _refused_for_its_fields(fake, body):
    """Whether *fake* is an older ctx and *body* the set it refuses for the fields it does not know."""
    return fake.without_replace_ids and any("client_ref" in key for key in body["data"]["keys"])


def _answers(fake, status, payload, *, times=1, after_ctx=True):
    """The next ``times`` key sets are answered with ``status`` and ``payload`` by something between the client
    and ctx, after ctx made the key (``after_ctx``) or without asking it. The set an older ctx refuses for its
    fields is none of them."""
    real, left = fake._answer, [times]

    def answer(method, path, action, *rest):
        if action != "keyset-provision" or not left[0] or _refused_for_its_fields(fake, rest[0]):
            return real(method, path, action, *rest)
        left[0] -= 1
        if after_ctx:
            real(method, path, action, *rest)
        return status, payload, None

    fake._answer = answer


# -- a run against one ctx leaves the note and the records of another (r4819817470, r4819817474) ----


def test_a_run_against_another_ctx_keeps_the_note_of_a_stopped_run(two, tmp_path):
    """ctx A made the key and its answer never came. The profile is pointed at ctx B, whose refusal ends that
    run. Back at A, the repeat still knows its request id and retires the key A made."""
    a, b, use = two
    home = _home(tmp_path)
    _answers(a, 502, {"error": "bad gateway"})
    assert _provision(home, "members") == 1
    (stopped,) = _active(a)
    use(b)
    _answers(b, 429, {"success": False, "error": "tenant key quota exceeded"}, after_ctx=False)
    assert _provision(home, "members") == 1 and not _labelled(b)
    use(a)
    assert _provision(home, "members") == 0
    (active,) = _active(a)
    assert not stopped.active and _env(home) == f"{VAR}={active.secret}\n"
    assert cli._stopped_runs(str(home)) == {}


def test_a_note_explains_its_key_also_when_the_server_has_another_url(two, tmp_path, monkeypatch):
    """The run lost its answer; before the repeat the profile gets another URL of the same server."""
    a, _b, use = two
    home = _home(tmp_path)
    _answers(a, 502, {"error": "bad gateway"})
    assert _provision(home, "members") == 1
    (stopped,) = _active(a)
    use(types.SimpleNamespace(url=a.url.replace("127.0.0.1", "localhost")))
    assert _provision(home, "members") == 0
    assert not stopped.active and len(_active(a)) == 1
    assert cli._stopped_runs(str(home)) == {}, "the note is spent"


def test_a_note_of_an_older_version_is_still_read(two, tmp_path):
    """Up to 0.21.0 the note stood under the label and named no server."""
    a, _b, _use = two
    home = _home(tmp_path)
    _answers(a, 502, {"error": "bad gateway"})
    assert _provision(home, "members") == 1
    (stopped,) = _active(a)
    (note,) = cli._stopped_runs(str(home)).values()
    old = {key: note[key] for key in ("sent", "group", "request")}
    cli._write_state(str(home), cli.PENDING_FILE, {LABEL: old})
    assert _provision(home, "members") == 0 and not stopped.active
    assert cli._stopped_runs(str(home)) == {}


def test_a_key_made_at_another_ctx_keeps_the_record_of_this_one(two, tmp_path):
    """The profile's key at ctx A stays active; its line is removed and the profile gets a key at ctx B. Later
    it goes back: ``--replace`` still knows that A's key is this group's."""
    a, b, use = two
    home = _home(tmp_path)
    assert _provision(home, "members") == 0
    (first,) = _active(a)
    (home / ".env").write_text("", encoding="utf-8")
    use(b)
    assert _provision(home, "members") == 0
    (at_b,) = _active(b)
    assert set(cli._made_keys(str(home))) == {first.id, at_b.id}
    (home / ".env").write_text("", encoding="utf-8")
    use(a)
    assert _provision(home, "members", "--replace") == 0
    (second,) = _active(a)
    assert not first.active and at_b.active
    assert set(cli._made_keys(str(home))) == {second.id, at_b.id}, "a rotation replaces its own ctx's record only"


def test_a_set_ctx_commits_after_a_later_run_looked_is_still_retired(two, tmp_path):
    """The first run gives up; ctx has not taken its set yet. The second run finds no key and sends its own;
    ctx takes the first one now and refuses the second (the label is taken). The third run knows the first
    request and retires the key it made."""
    a, _b, _use = two
    home = _home(tmp_path)
    real, late = a._answer, []

    def answer(method, path, action, *rest):
        if action != "keyset-provision" or _refused_for_its_fields(a, rest[0]):
            return real(method, path, action, *rest)
        if not late:
            late.append((a._request.id, (method, path, action, *rest)))
            return 504, {"error": "gateway timeout"}, None
        if len(late) == 1:
            own, a._request.id = a._request.id, late[0][0]
            late.append(real(*late[0][1]))
            a._request.id = own
        return real(method, path, action, *rest)

    a._answer = answer
    assert _provision(home, "members") == 1 and not _labelled(a)
    assert _provision(home, "members") == 1
    (orphan,) = _active(a)
    assert _provision(home, "members") == 0
    (active,) = _active(a)
    assert not orphan.active and _env(home) == f"{VAR}={active.secret}\n"
    assert cli._stopped_runs(str(home)) == {}


def test_a_written_line_ends_the_notes_of_its_label_at_this_ctx_only(two, tmp_path):
    """Two runs never reached their ctx, one at each server. The key now written at A is A's only one."""
    a, b, use = two
    home = _home(tmp_path)
    for server in (b, a):
        use(server)
        _answers(server, 502, {"error": "bad gateway"}, after_ctx=False)
        assert _provision(home, "members") == 1
    assert _provision(home, "members") == 0 and len(_active(a)) == 1
    (note,) = cli._stopped_runs(str(home)).values()
    assert note["url"] == b.url


def test_the_records_of_another_tenant_of_the_same_ctx_stay(tmp_path):
    record = {"label": LABEL, "platform": "discord", "server": "111", "group": "members", "variable": VAR}
    record |= {"digest": "d", "url": "https://ctx.example", "tenant": "t"}
    cli._record_key(str(tmp_path), "key-u", {**record, "tenant": "u"}, last=True, live=set())
    cli._record_key(str(tmp_path), "key-t", record, last=True, live=set())
    cli._record_key(str(tmp_path), "key-t2", {**record, "url": "https://ctx.example/"}, last=True, live=set())
    assert set(cli._made_keys(str(tmp_path))) == {"key-u", "key-t2"}


def test_a_key_of_another_ctx_in_the_env_is_named_as_such(two, tmp_path, capsys):
    """The ``.env`` holds the key of ctx A and the profile points to B: ``--replace`` cannot deactivate it."""
    a, b, use = two
    home = _home(tmp_path)
    assert _provision(home, "members") == 0
    (first,) = _active(a)
    use(b)
    capsys.readouterr()
    assert _provision(home, "members") == 1
    out = capsys.readouterr().out
    assert f"key {first.id} of another ctx ({a.url}, tenant t)" in out and "stays active there" in out, out


# -- only ctx says that nothing was created ----------------------------------------------------------


@pytest.mark.parametrize("payload", [{"message": "Request Timeout"}, {"error": "rate limited by the proxy"}])
def test_a_refusal_of_something_before_ctx_is_no_word_on_what_ctx_made(two, tmp_path, capsys, payload):
    """A proxy answers 408 after ctx committed the set. The run says that the outcome is unknown and keeps its
    note; the repeat retires the key."""
    a, _b, _use = two
    home = _home(tmp_path)
    _answers(a, 408, payload)
    assert _provision(home, "members") == 1
    out = capsys.readouterr().out
    assert "is unknown" in out and "nothing was created" not in out, out
    (stopped,) = _active(a)
    assert _provision(home, "members") == 0
    assert not stopped.active and len(_active(a)) == 1


def test_a_refusal_of_ctx_itself_ends_the_run(two, tmp_path, capsys):
    a, _b, _use = two
    home = _home(tmp_path)
    _answers(a, 400, {"success": False, "error": "tenant key quota exceeded"}, after_ctx=False)
    assert _provision(home, "members") == 1
    assert "ctx refused the key set, nothing was created" in capsys.readouterr().out
    assert cli._stopped_runs(str(home)) == {}


# -- a repeat without --replace after a lost rotation --------------------------------------------------


def test_after_a_lost_rotation_the_key_in_the_env_is_not_called_active(two, tmp_path, capsys):
    """``--replace``: ctx made the new key and deactivated the earlier one, its answer was lost. A run without
    ``--replace`` names the earlier key, which the ``.env`` still holds, as inactive and the new one as the
    active one."""
    a, _b, _use = two
    home = _home(tmp_path)
    assert _provision(home, "members") == 0
    (first,) = _active(a)
    _answers(a, 502, {"error": "bad gateway"})
    assert _provision(home, "members", "--replace") == 1
    (second,) = _active(a)
    capsys.readouterr()
    assert _provision(home, "members") == 1
    out = capsys.readouterr().out
    assert f"that key, {first.id}, is inactive at ctx" in out and f"is {second.id}" in out, out
    assert "--replace" in out
    assert _provision(home, "members", "--replace") == 0
    (active,) = _active(a)
    assert not second.active and _env(home) == f"{VAR}={active.secret}\n"


# -- a .env nobody can replace ---------------------------------------------------------------------


@pytest.mark.skipif(not os.path.exists("/proc/version"), reason="needs a folder no account can write (procfs)")
def test_a_env_that_cannot_be_replaced_sends_nothing(two, tmp_path, capsys):
    """Every run made a key and deactivated the one before while the line could not be written."""
    a, _b, _use = two
    home = _home(tmp_path)
    (home / ".env").symlink_to("/proc/version")  # its folder takes no file, from root neither
    for _ in range(2):
        assert _provision(home, "members") == 1
        out = capsys.readouterr().out
        assert "cannot be replaced" in out and "nothing was sent" in out, out
    assert a.count() == 0 and not _labelled(a)


def test_an_immutable_env_sends_nothing(two, tmp_path, monkeypatch, capsys):
    """The folder takes files, the file itself cannot be changed (EPERM: an immutable file; EROFS: a file
    mounted read-only)."""
    import errno

    a, _b, _use = two
    home = _home(tmp_path)
    (home / ".env").write_text("KEEP=1\n", encoding="utf-8")
    real = os.open

    def refused(path, flags, *args, **kwargs):
        if str(path).endswith("/.env") and flags & os.O_WRONLY:
            raise OSError(errno.EROFS, "Read-only file system", str(path))
        return real(path, flags, *args, **kwargs)

    monkeypatch.setattr(os, "open", refused)
    assert _provision(home, "members") == 1
    assert "Read-only file system" in capsys.readouterr().out and a.count() == 0


def test_a_env_without_the_write_bit_is_replaced_as_hermes_replaces_it(two, tmp_path):
    """Hermes renames a new file over the ``.env``: the old file's mode does not stand in the way."""
    a, _b, _use = two
    home = _home(tmp_path)
    (home / ".env").write_text("KEEP=1\n", encoding="utf-8")
    (home / ".env").chmod(0o400)
    assert _provision(home, "members") == 0
    (key,) = _active(a)
    assert _env(home) == f"KEEP=1\n{VAR}={key.secret}\n"
    assert sorted(path.name for path in home.iterdir() if path.name.startswith("tmp")) == []


def test_a_env_bound_into_a_container_needs_its_write_bit(two, tmp_path, monkeypatch, capsys):
    """No rename goes over a file that is a mount of its own; Hermes then writes into it, which its mode has
    to allow (root ignores it, so the refusal is made here)."""
    import errno

    a, _b, _use = two
    home = _home(tmp_path)
    (home / ".env").write_text("KEEP=1\n", encoding="utf-8")
    real = os.open

    def refused(path, flags, *args, **kwargs):
        if str(path).endswith("/.env") and flags & os.O_WRONLY:
            raise PermissionError(errno.EACCES, "Permission denied", str(path))
        return real(path, flags, *args, **kwargs)

    monkeypatch.setattr(os, "open", refused)
    assert cli._env_refusal(home / ".env") == "", "a rename does not ask for the file's mode"
    monkeypatch.setattr(cli, "_mounted", lambda path: path == home / ".env")
    assert _provision(home, "members") == 1
    assert "Permission denied" in capsys.readouterr().out and a.count() == 0


def test_a_mount_point_is_told_from_a_plain_file(tmp_path):
    plain = tmp_path / "plain"
    plain.write_text("", encoding="utf-8")
    assert cli._mounted(pathlib.Path("/proc")) and not cli._mounted(plain)


@pytest.mark.parametrize("fits", [True, False])
def test_the_folder_has_to_take_a_file_of_the_env_s_size(tmp_path, monkeypatch, fits):
    import errno
    import io

    env = tmp_path / ".env"
    env.write_text("K=" + "v" * 5_000, encoding="utf-8")
    room = 10_000 if fits else 4_000

    class Small(io.BytesIO):
        def write(self, data):
            if self.tell() + len(data) > room:
                raise OSError(errno.ENOSPC, "No space left on device")
            return super().write(data)

    monkeypatch.setattr(cli.tempfile, "TemporaryFile", lambda dir: Small())
    assert ("No space left" in cli._env_refusal(env)) is not fits


@pytest.mark.parametrize("beside_the_link", [True, False])
def test_a_link_whose_target_s_folder_refuses_is_staged_beside_the_link(tmp_path, monkeypatch, beside_the_link):
    """As Hermes' writer does it (``mkstemp_beside``)."""
    import errno

    target, link = tmp_path / "store" / "env", tmp_path / "home" / ".env"
    for path in (target, link):
        path.parent.mkdir()
    target.write_text("K=1\n", encoding="utf-8")
    link.symlink_to(target)
    real = cli.tempfile.TemporaryFile

    def temporary(dir):
        if dir == target.parent or not beside_the_link:
            raise PermissionError(errno.EACCES, "Permission denied")
        return real(dir=dir)

    monkeypatch.setattr(cli.tempfile, "TemporaryFile", temporary)
    assert (cli._env_refusal(link) == "") is beside_the_link
