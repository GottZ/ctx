"""Seam S3-B1: the fork of a local session is local. A ``delegate_task`` child of a CLI session was ``off``
under ``ungoverned: local`` (the operator recipe), because Hermes binds ``HERMES_SESSION_PLATFORM`` only in
gateway sessions (``gateway/run.py``) and the plugin knew no other sign of the parent's platform.

The sign used now: the agent whose turn builds the fork. Hermes binds it per turn
(``agent.subagent_lifecycle.bind_subagent_parent`` in ``agent/turn_facade.py``, a ContextVar the tool
executor copies into the tool's thread) and publishes the reader (``get_active_subagent_parent``,
``plugin_api.json``). It counts only when its ``session_id`` is the fork's ``parent_session_id`` (what
``delegate_task`` passes, ``agent/agent_init_memory_provider.py``): a parent of another fork, no parent,
or a fork without ``parent_session_id`` stays unknown, and unknown stays strict. A gateway session's
variable comes first; nothing is read from ``os.environ``. A fork of a fork names ``subagent``: not local.
"""

from __future__ import annotations

import contextvars

import pytest
from agent.subagent_lifecycle import bind_subagent_parent
from fakes import access_host as ah

_PKG = ah.load_plugin("ctx_checkpoint_access_seam_cli_fork")
acc = ah.plugin_module(_PKG, "memory.access")
_nar = ah.plugin_module(_PKG, "memory.narrowing")
Provider = _PKG.CtxCheckpointMemoryProvider

PROFILE_KEY = "ctx_profile_key_cli_fork"


class _Agent:
    """Stands for the AIAgent whose turn runs ``delegate_task`` (what the plugin reads of it)."""

    def __init__(self, platform, session_id="s-parent"):
        self.platform = platform
        self.session_id = session_id


def _fork_init(parent_session_id="s-parent", **extra):
    init = {"platform": "subagent", "agent_context": "subagent", **extra}
    if parent_session_id is not None:
        init["parent_session_id"] = parent_session_id
    return init


def _isolated(fn):
    """Run *fn* in a copy of the context: nothing it binds outlives the test."""
    return contextvars.copy_context().run(fn)


def _under(parent, fn):
    def run():
        with bind_subagent_parent(parent):
            return fn()

    return _isolated(run)


@pytest.mark.parametrize("platform", ["cli", "tui", "discord", "cron", "subagent"])
def test_the_parent_whose_turn_builds_the_fork_names_its_platform(platform):
    assert _under(_Agent(platform), lambda: acc.fork_parent_platform(_fork_init())) == platform


@pytest.mark.parametrize(
    ("parent", "init"),
    [
        (None, _fork_init()),
        (_Agent("cli", "s-other"), _fork_init()),
        (_Agent("cli"), _fork_init(parent_session_id=None)),
        (_Agent("cli"), {"platform": "discord", "agent_context": "primary", "parent_session_id": "s-parent"}),
        (_Agent(None), _fork_init()),
        (_Agent(" "), _fork_init()),
    ],
    ids=["no parent bound", "another session's parent", "no parent_session_id", "no fork", "no platform", "blank"],
)
def test_a_parent_that_is_not_proven_stays_unknown(parent, init):
    if parent is None:
        assert _isolated(lambda: acc.fork_parent_platform(init)) is None
    else:
        assert _under(parent, lambda: acc.fork_parent_platform(init)) is None


def test_the_gateway_session_variable_comes_first():
    from gateway.session_context import clear_session_vars, set_session_vars

    def run():
        tokens = set_session_vars(platform="discord")
        try:
            return acc.fork_parent_platform(_fork_init())
        finally:
            clear_session_vars(tokens)

    assert _under(_Agent("cli"), run) == "discord"


def test_the_process_environment_makes_no_parent(monkeypatch):
    """``HERMES_SESSION_PLATFORM`` in ``os.environ`` is process state any session could have set."""
    monkeypatch.setenv("HERMES_SESSION_PLATFORM", "cli")
    assert _isolated(lambda: acc.fork_parent_platform(_fork_init())) is None


# -- the real entrance: initialize of a fork ----------------------------------------------------------


@pytest.fixture
def profile(fake_ctx, monkeypatch, tmp_path):
    fake_ctx.add_key(secret=PROFILE_KEY, tenant="t", home="t:ops")
    _nar.reset_proofs()

    def make(mode, *, v8=True, governed_seen=False):
        ah.install(monkeypatch, v8=v8, secrets={"CTX_BASE_URL": fake_ctx.url, "CTX_KEY": PROFILE_KEY})
        home = tmp_path / mode / str(v8) / str(governed_seen) / "profiles" / "ops"
        home.mkdir(parents=True)
        (home / "config.yaml").write_text(f"memory:\n  ctx_checkpoint:\n    ungoverned: {mode}\n", encoding="utf-8")
        if governed_seen:
            acc.raise_markers(str(home), governed_seen=True)
        return home

    yield make
    _nar.reset_proofs()


def _fork_session(home, parent, *, v5=True):
    def build():
        provider = Provider(config={"transport": "rest", "memory": True})
        kwargs = dict(_fork_init(), **(ah.v5_kwargs() if v5 else {}))
        provider.initialize("s-child", hermes_home=str(home), **kwargs)
        return provider

    provider = _under(parent, build) if parent is not None else _isolated(build)
    return provider._decision.kind, provider._client is not None


@pytest.mark.parametrize(
    ("mode", "v8", "governed_seen"),
    [("local", True, False), ("local", False, False), ("auto", True, True)],
    ids=["local, core PR", "local, no core PR", "auto after a governed session"],
)
def test_a_fork_of_a_cli_session_keeps_the_profile(profile, mode, v8, governed_seen):
    home = profile(mode, v8=v8, governed_seen=governed_seen)
    assert _fork_session(home, _Agent("cli"), v5=v8) == ("profile", True)


@pytest.mark.parametrize(
    "parent",
    [None, _Agent("discord"), _Agent("cli", "s-other"), _Agent("cron"), _Agent("subagent")],
    ids=["no parent", "gateway parent", "another session", "cron parent", "fork of a fork"],
)
@pytest.mark.parametrize(("mode", "governed_seen"), [("local", False), ("auto", True)])
def test_a_fork_of_any_other_session_stays_off(profile, parent, mode, governed_seen):
    home = profile(mode, governed_seen=governed_seen)
    assert _fork_session(home, parent) == ("off", False)
