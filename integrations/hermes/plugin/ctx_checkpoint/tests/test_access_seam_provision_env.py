"""``access provision`` and Hermes' own ``.env`` writers (PR review of the plugin layer). Hermes saves a
profile's variables with ``hermes_cli.config.save_env_value``: it reads the ``.env``, changes one line and
replaces the file under its ``.env`` lock. ``provision`` writes its key line through that same writer
(pointed at the profile home), so a variable Hermes saves while ``provision`` is between its read and its
replace is neither lost nor overwrites the key line. The interleaving is made with event barriers (the
writer that waits for the lock reports it), never by guessing with sleeps."""

from __future__ import annotations

import os
import stat
import threading

import hermes_cli.auth as hermes_auth
import hermes_cli.config as hermes_config
import hermes_constants
import pytest
from agent.secret_scope import load_env_file
from fakes import access_host as ah
from hermes_constants import reset_hermes_home_override, set_hermes_home_override

_PKG = ah.load_plugin("ctx_checkpoint_access_seam_provision_env")
cli = ah.plugin_module(_PKG, "memory.access_cli")

ADMIN_KEY = "ctx_admin_MARKED_FAKE_KEY_env"
LABEL = "hermes:discord:111:members"
VAR = "CTX_KEY_111_MEMBERS"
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


def _note(home):
    """The one note of a run of *home* that sent its set and wrote no ``.env`` line."""
    (note,) = cli._stopped_runs(str(home)).values()
    assert note["label"] == LABEL
    return note


def _provision(home, *extra):
    argv = ["provision", "--server", "discord:111", "--profile", "members", "--group", "members"]
    return cli.run_access([*argv, "--admin-key-env", "CTX_ADMIN", *extra], hermes_home=str(home))


def _active(fake):
    return [key for key in fake.keys.values() if key.label == LABEL and key.active]


def _hermes_saves(home, name, value):
    token = set_hermes_home_override(str(home))
    try:
        hermes_config.save_env_value(name, value)
    finally:
        reset_hermes_home_override(token)


# -- finding 4816373523: a variable Hermes saves meanwhile is kept --------------------------------


def test_a_variable_hermes_saves_between_provision_s_read_and_replace_is_kept(ctx, tmp_path, monkeypatch):
    """``provision`` has read the ``.env`` and is about to replace it; Hermes saves another variable of
    the profile then. Whichever writer goes second must start from the other's file."""
    home = _home(tmp_path)
    (home / ".env").write_text("FIRST=1\n", encoding="utf-8")
    provisioner, other, progress = threading.current_thread(), {}, threading.Event()

    def hermes_writer():
        try:
            _hermes_saves(home, "SAVED_BY_HERMES", "1")
        finally:
            progress.set()

    real_contention = hermes_auth._is_lock_contention

    def contention(exc):  # Hermes' writer found the .env lock held: it waits for it
        if threading.current_thread() is other.get("thread"):
            progress.set()
        return real_contention(exc)

    def between_read_and_replace(real):
        def replace(*args, **kwargs):
            if threading.current_thread() is provisioner and "thread" not in other:
                other["thread"] = threading.Thread(target=hermes_writer, daemon=True)
                other["thread"].start()
                assert progress.wait(WAIT_S), "Hermes' writer neither wrote nor waited for the .env lock"
            return real(*args, **kwargs)

        return replace

    monkeypatch.setattr(hermes_auth, "_is_lock_contention", contention)
    monkeypatch.setattr(hermes_config, "_write_env_lines", between_read_and_replace(hermes_config._write_env_lines))
    assert _provision(home) == 0
    assert "thread" in other, "provision never replaced the .env"
    other["thread"].join(WAIT_S)
    assert not other["thread"].is_alive()
    (key,) = _active(ctx)
    values = cli._env_values(str(home))
    assert values.get("SAVED_BY_HERMES") == "1", "the variable Hermes saved meanwhile was lost"
    assert values.get(VAR) == key.secret and values.get("FIRST") == "1"


def test_a_new_env_is_0600_and_an_existing_one_keeps_its_lines_and_mode(ctx, tmp_path, capsys):
    home = _home(tmp_path)
    assert _provision(home) == 0
    if not hermes_constants._container_or_chmod_skipped():  # Hermes' rule: no chmod inside a container
        assert stat.S_IMODE((home / ".env").stat().st_mode) == 0o600
    other = _home(tmp_path / "second", "members")
    (other / ".env").write_text("FOO=bar\n# a comment\nexport OTHER='x y'\n", encoding="utf-8")
    os.chmod(other / ".env", 0o640)
    for key in _active(ctx):  # revoked by hand: the second home is a first run of the label
        key.active = False
    assert _provision(other) == 0
    (key,) = _active(ctx)
    text = (other / ".env").read_text(encoding="utf-8")
    assert text == f"FOO=bar\n# a comment\nexport OTHER='x y'\n{VAR}={key.secret}\n"
    assert stat.S_IMODE((other / ".env").stat().st_mode) == 0o640, "Hermes' writer keeps an existing file's mode"
    assert "readable beyond its owner (mode 640" in capsys.readouterr().out


def test_a_variable_set_twice_in_the_env_is_named_and_the_run_can_be_repeated(ctx, tmp_path, monkeypatch, capsys):
    """The last line that sets a variable wins when the profile reads its ``.env``. ``provision`` reads the file
    back after Hermes' writer: a second line that stands there then (an editor saved its copy; one set twice
    beforehand sends nothing, test_access_review_r4c) is named, the run counts as stopped, its repeat sends
    nothing while both lines stay, and once one is left the repeat retires the key the run made."""
    home = _home(tmp_path)
    (home / ".env").write_text(f"{VAR}=\nKEEP=1\n", encoding="utf-8")
    real = hermes_config.save_env_value

    def edited_after_the_write(name, value):
        real(name, value)
        with (home / ".env").open("a", encoding="utf-8") as handle:
            handle.write(f"{VAR}=\n")

    monkeypatch.setattr(hermes_config, "save_env_value", edited_after_the_write)
    rc = _provision(home)
    monkeypatch.setattr(hermes_config, "save_env_value", real)
    out = capsys.readouterr().out
    assert rc == 1 and VAR in out and f"remove every line that sets {VAR}" in out and "again" in out, out
    (made,) = _active(ctx)
    assert _note(home).get("id") == made.id
    assert _provision(home) == 1 and "nothing was sent" in capsys.readouterr().out
    assert made.active and len([key for key in ctx.keys.values() if key.label == LABEL]) == 1
    (home / ".env").write_text("KEEP=1\n", encoding="utf-8")
    assert _provision(home) == 0
    (active,) = _active(ctx)
    assert active is not made and cli._env_values(str(home)) == {"KEEP": "1", VAR: active.secret}


@pytest.mark.parametrize("line", [f"{VAR}=", f"export {VAR} = ctx_hand_set_value_1234567890"], ids=["empty", "a value"])
def test_a_run_succeeds_exactly_when_the_profile_reads_the_new_key(ctx, tmp_path, monkeypatch, capsys, line):
    """A second line that appears while ctx answers stands in the file before Hermes' writer does its work. What
    the profile reads from the file afterwards decides the run: exit code 0 and nothing left to repeat when it is
    the new key; any other value stops the run, and the variable is named."""
    home = _home(tmp_path)
    (home / ".env").write_text(f"{VAR}=\nKEEP=1\n", encoding="utf-8")
    real = cli._manage_once

    def edited_meanwhile(url, key, payload):
        answer = real(url, key, payload)
        if payload.get("action") == "keyset-provision":
            with (home / ".env").open("a", encoding="utf-8") as handle:
                handle.write(f"{line}\n")
        return answer

    monkeypatch.setattr(cli, "_manage_once", edited_meanwhile)
    rc = _provision(home)
    out = capsys.readouterr().out
    (made,) = _active(ctx)
    values = load_env_file(home / ".env")  # Hermes' reader itself, not the plugin's read-back
    assert values["KEEP"] == "1"
    if values[VAR] == made.secret:
        assert rc == 0 and not cli._stopped_runs(str(home)), out
    else:
        assert rc == 1 and f"remove every line that sets {VAR}" in out and "again" in out, out
        assert _note(home).get("id") == made.id


def test_a_variable_hermes_does_not_let_the_profile_set_creates_no_key(ctx, tmp_path, monkeypatch, capsys):
    """``save_env_value`` refuses a pinned variable by returning; the refusal is asked before ctx is."""

    def pinned(key, action):
        raise ValueError(f"Cannot {action} {key}: it is managed by your administrator")

    monkeypatch.setattr(hermes_config, "require_env_writable", pinned)
    home = _home(tmp_path)
    rc = _provision(home)
    out = capsys.readouterr().out
    assert rc == 1 and "managed by your administrator" in out and "nothing was sent" in out, out
    assert ctx.count() == 0 and not (home / ".env").exists()


def test_an_error_of_hermes_writer_of_its_own_counts_as_a_stopped_run(ctx, tmp_path, monkeypatch, capsys):
    """Hermes' writer may raise its own errors (a home it cannot set up): the key exists at ctx, so the run
    must end like any failed line, with its note, not with a traceback."""

    def broken(name, value):
        raise RuntimeError("the home cannot be set up")

    monkeypatch.setattr(hermes_config, "save_env_value", broken)
    home = _home(tmp_path)
    assert _provision(home) == 1
    out = capsys.readouterr().out
    assert "RuntimeError" in out and "again" in out, out
    (made,) = _active(ctx)
    assert _note(home).get("id") == made.id
