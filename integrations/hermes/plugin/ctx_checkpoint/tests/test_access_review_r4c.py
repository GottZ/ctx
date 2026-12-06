"""``access provision`` in the fourth review round of the plugin layer: a variable that more than one
line of the profile's ``.env`` sets, the size and the readability of the profile's provision records,
and the proof that ties a key whose answer was lost to the run that made it."""

from __future__ import annotations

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


def test_a_variable_one_line_sets_is_no_duplicate(ctx, tmp_path):
    """Guard: one assignment of the variable (an empty one), a comment that names it and another variable
    whose name begins with it are one line that sets it."""
    home = _home(tmp_path)
    (home / ".env").write_text(f"# {VAR}=old\n{VAR}_OLD=1\n{VAR}=\n", encoding="utf-8")
    assert _provision(home) == 0
    (key,) = _active(ctx)
    assert cli._env_values(str(home)) == {f"{VAR}_OLD": "1", VAR: key.secret}
