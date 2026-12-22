"""``access provision --replace`` rotates the key of the same group only (PR review of the plugin layer).
What ctx stores of a key cannot tell its group: the label names server and profile, the home scope the
group's name with ``_`` as ``-`` (``a_b`` and ``a-b`` share both). So the profile home records, when
ctx answers a set, which platform, server and group (its name as given) the key was made for
(``ctx_state/access-provision.keys``), and a rotation goes ahead only for keys recorded for this group,
or explained by the note of this group's own stopped run. A key without such a record is refused, with
the way to check and replace it by hand."""

from __future__ import annotations

import pytest
from fakes import access_host as ah

_PKG = ah.load_plugin("ctx_checkpoint_access_seam_provision_identity")
cli = ah.plugin_module(_PKG, "memory.access_cli")

ADMIN_KEY = "ctx_admin_MARKED_FAKE_KEY_identity"
LABEL = "hermes:discord:111:members"
VAR = "CTX_KEY_111_MEMBERS"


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


def _provision(home, group, *extra, server="discord:111"):
    argv = ["provision", "--server", server, "--profile", "members", "--group", group]
    return cli.run_access([*argv, "--admin-key-env", "CTX_ADMIN", *extra], hermes_home=str(home))


def _labelled(fake, label=LABEL):
    return [key for key in fake.keys.values() if key.label == label]


def _active(fake, label=LABEL):
    return [key for key in _labelled(fake, label) if key.active]


def _sets(fake):
    """What ctx decoded; an older ctx refuses the set that names ``replace_ids`` first (400), nothing done."""
    return [r.body for r in fake.requests("/api/manage") if r.action == "keyset-provision" and r.status != 400]


def _env(home):
    return (home / ".env").read_text(encoding="utf-8")


def _stop_before_the_env_line(monkeypatch, home, group, *extra):
    real = cli._write_env_line

    def broken(home, name, value):
        raise OSError("disk full")

    monkeypatch.setattr(cli, "_write_env_line", broken)
    assert _provision(home, group, *extra) == 1
    monkeypatch.setattr(cli, "_write_env_line", real)


# -- finding 4816373535: the group's name as given, not its scope, ties a key to it ---------------


@pytest.mark.parametrize("replace", [(), ("--replace",)])
def test_a_group_whose_name_maps_to_another_group_s_scope_is_refused(ctx, tmp_path, capsys, replace):
    """``a_b`` holds the key; ``a-b`` has the same scope and label. Neither a repeat nor ``--replace``
    may take ``a_b``'s key for ``a-b``'s."""
    home = _home(tmp_path)
    assert _provision(home, "a_b") == 0
    (first,) = _active(ctx)
    before = _env(home)
    capsys.readouterr()
    assert _provision(home, "a-b", *replace) == 1
    out = capsys.readouterr().out
    assert "a_b" in out and "another name" in out and "Nothing was created" in out, out
    assert first.active and len(_sets(ctx)) == 1 and _env(home) == before


def test_replace_of_a_key_this_home_has_no_record_of_is_refused_with_the_way_by_hand(ctx, tmp_path, capsys):
    """Another machine with a profile of this name made the key: nothing here ties it to this group."""
    host_a, host_b = _home(tmp_path / "host-a"), _home(tmp_path / "host-b")
    assert _provision(host_b, "members") == 0
    (b_key,) = _active(ctx)
    capsys.readouterr()
    assert _provision(host_a, "members", "--replace") == 1
    out = capsys.readouterr().out
    assert b_key.id in out and "no record" in out and "api-key-update" in out and "without --replace" in out, out
    assert b_key.active and len(_sets(ctx)) == 1 and not (host_a / ".env").exists()
    b_key.active = False  # the way by hand: this group's key, deactivated at ctx, then a run without --replace
    assert _provision(host_a, "members") == 0
    (a_key,) = _active(ctx)
    assert _env(host_a) == f"{VAR}={a_key.secret}\n"


def test_the_same_group_rotates_and_its_record_follows_the_key(ctx, tmp_path):
    home = _home(tmp_path)
    assert _provision(home, "members") == 0
    (first,) = _active(ctx)
    assert _provision(home, "members", "--replace") == 0
    (second,) = _active(ctx)
    assert not first.active and _env(home) == f"{VAR}={second.secret}\n"
    records = cli._made_keys(str(home))
    assert set(records) == {second.id}
    assert {name: records[second.id][name] for name in ("platform", "server", "group", "label", "variable")} == {
        "platform": "discord",
        "server": "111",
        "group": "members",
        "label": LABEL,
        "variable": VAR,
    }
    assert second.secret not in (home / "ctx_state" / cli.KEYS_FILE).read_text(encoding="utf-8")


def test_a_stopped_rotation_is_repeated_with_replace(ctx, tmp_path, monkeypatch):
    """The rotation made its key and stopped before its line (the earlier key already inactive): the same
    command again rotates the key the run recorded, and the .env ends with the one active key."""
    home = _home(tmp_path)
    assert _provision(home, "members") == 0
    _stop_before_the_env_line(monkeypatch, home, "members", "--replace")
    assert _provision(home, "members", "--replace") == 0
    (active,) = _active(ctx)
    assert _env(home) == f"{VAR}={active.secret}\n" and len(_labelled(ctx)) == 3


def test_a_stopped_run_of_another_group_of_the_scope_is_not_repeated_for_this_one(ctx, tmp_path, monkeypatch, capsys):
    home = _home(tmp_path)
    _stop_before_the_env_line(monkeypatch, home, "a_b")
    (stopped,) = _active(ctx)
    capsys.readouterr()
    assert _provision(home, "a-b") == 1
    assert "a_b" in capsys.readouterr().out
    assert stopped.active and len(_sets(ctx)) == 1
    assert _provision(home, "a_b") == 0  # its own group repeats it
    assert not stopped.active and len(_active(ctx)) == 1


@pytest.mark.parametrize("replace", [(), ("--replace",)])
def test_a_lost_answer_of_another_group_of_the_scope_is_not_taken_for_this_one(
    ctx, tmp_path, monkeypatch, capsys, replace
):
    """ctx made ``a_b``'s key and its answer never came (no id, no record): only the note's group ties
    the key to ``a_b``, so ``a-b`` neither retires nor rotates it."""
    home = _home(tmp_path)
    real = cli._manage_once

    def lost(url, key, payload):
        answer = real(url, key, payload)
        if payload.get("action") == "keyset-provision":
            raise cli._client.CtxApiError("connection error: reset by peer")
        return answer

    monkeypatch.setattr(cli, "_manage_once", lost)
    assert _provision(home, "a_b") == 1
    monkeypatch.setattr(cli, "_manage_once", real)
    (stopped,) = _active(ctx)
    capsys.readouterr()
    assert _provision(home, "a-b", *replace) == 1
    assert "no run of this profile left it" in capsys.readouterr().out
    assert stopped.active and len(_sets(ctx)) == 1
    assert _provision(home, "a_b") == 0 and not stopped.active  # its own group repeats it


# -- finding 4816377057: the variable belongs to one binding -------------------------------------
# The variable names the server id and the profile, not the platform or the group: ``discord:111`` and
# ``slack:111`` served by one profile both name ``CTX_KEY_111_MEMBERS``.


@pytest.mark.parametrize("replace", [(), ("--replace",)])
def test_the_variable_of_another_platform_s_group_is_not_overwritten(ctx, tmp_path, capsys, replace):
    home = _home(tmp_path)
    assert _provision(home, "members") == 0
    (discord,) = _active(ctx)
    before = _env(home)
    capsys.readouterr()
    assert _provision(home, "mods", *replace, server="slack:111") == 1
    out = capsys.readouterr().out
    assert VAR in out and "group members of discord:111" in out and "profile of its own" in out, out
    assert _env(home) == before and discord.active
    assert len(_sets(ctx)) == 1 and not _active(ctx, "hermes:slack:111:members")


def test_replace_of_a_variable_this_home_has_no_record_of_is_refused_with_the_way_by_hand(ctx, tmp_path, capsys):
    """A key set by hand: nothing here says which group it belongs to."""
    home = _home(tmp_path)
    (home / ".env").write_text(f"{VAR}=ctx_key_set_by_hand_0123456789\n", encoding="utf-8")
    assert _provision(home, "members", "--replace") == 1
    out = capsys.readouterr().out
    assert VAR in out and "no record" in out and "without --replace" in out, out
    assert _sets(ctx) == [] and _env(home) == f"{VAR}=ctx_key_set_by_hand_0123456789\n"
    (home / ".env").write_text("", encoding="utf-8")  # the way by hand: the line removed
    assert _provision(home, "members") == 0


def test_a_variable_this_home_recorded_for_the_group_rotates(ctx, tmp_path):
    home = _home(tmp_path)
    assert _provision(home, "members") == 0
    assert _provision(home, "members", "--replace") == 0
    assert _provision(home, "members", "--replace") == 0
    (active,) = _active(ctx)
    assert _env(home) == f"{VAR}={active.secret}\n" and set(cli._made_keys(str(home))) == {active.id}


def test_a_key_set_by_hand_over_this_group_s_line_is_not_taken_for_its_own(ctx, tmp_path, capsys):
    """The record names this group for the variable, but the line holds another key now (by its digest)."""
    home = _home(tmp_path)
    assert _provision(home, "members") == 0
    (home / ".env").write_text(f"{VAR}=ctx_key_set_by_hand_0123456789\n", encoding="utf-8")
    capsys.readouterr()
    assert _provision(home, "members", "--replace") == 1
    assert "no record" in capsys.readouterr().out
    assert len(_sets(ctx)) == 1 and _env(home) == f"{VAR}=ctx_key_set_by_hand_0123456789\n"


# -- a fresh review of the above ------------------------------------------------------------------


def test_a_rotation_whose_answer_was_lost_and_whose_repeat_ctx_refused_is_repeated_again(ctx, tmp_path, monkeypatch):
    """The rotation's key is proven by the note alone (its answer was lost); the repeat's set is refused
    (nothing made, the note goes). The proof must survive for the next repeat."""
    home = _home(tmp_path)
    assert _provision(home, "members") == 0
    real = cli._manage_once

    def lost(url, key, payload):
        answer = real(url, key, payload)
        if payload.get("action") == "keyset-provision":
            raise cli._client.CtxApiError("connection error: reset by peer")
        return answer

    def refused(url, key, payload):
        if payload.get("action") == "keyset-provision":
            raise cli._client.CtxApiError("HTTP 429: tenant key quota exceeded", status=429, from_ctx=True)
        return real(url, key, payload)

    monkeypatch.setattr(cli, "_manage_once", lost)
    assert _provision(home, "members", "--replace") == 1
    monkeypatch.setattr(cli, "_manage_once", refused)
    assert _provision(home, "members", "--replace") == 1
    monkeypatch.setattr(cli, "_manage_once", real)
    assert _provision(home, "members", "--replace") == 0
    (active,) = _active(ctx)
    assert _env(home) == f"{VAR}={active.secret}\n"


def test_a_group_that_follows_a_gone_one_is_told_to_remove_its_line(ctx, tmp_path, capsys):
    home = _home(tmp_path)
    assert _provision(home, "members") == 0
    (gone,) = _active(ctx)
    gone.active = False  # the group is gone: its key deactivated by hand
    capsys.readouterr()
    assert _provision(home, "users", "--replace") == 1
    out = capsys.readouterr().out
    assert "if group members is gone" in out and f"remove {VAR}" in out and gone.id in out, out
    (home / ".env").write_text("", encoding="utf-8")
    assert _provision(home, "users") == 0


def test_a_key_the_record_misses_is_named(ctx, tmp_path, monkeypatch, capsys):
    def unwritable(*args, **kwargs):
        raise OSError("read-only file system")

    monkeypatch.setattr(cli, "_record_key", unwritable)
    home = _home(tmp_path)
    assert _provision(home, "members") == 0
    assert f"{cli.KEYS_FILE} does not record this key" in capsys.readouterr().out
