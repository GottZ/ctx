"""Review finding: an agent the gateway builds for a messaging session without naming its platform is a
messaging session, not a local one. The gateway's hygiene agent (the compaction before a turn,
``gateway/run_turn_hygiene.py``) is built without ``platform``, so Hermes passes ``platform="cli"`` to
``initialize`` (``agent/agent_init_memory_provider.py``) and stamps its own platform only afterwards. Under
``ungoverned: local`` (or ``auto`` after a governed session) it took the profile's connection, and with
``compression.checkpoint_required`` the transcript of a direct message or of a server that is not governed
went into the operator's private ctx. The gateway binds the session's platform for the turn before it builds
that agent (``gateway/run_turn_prepare.py``): that bound value now comes before the one ``initialize``
names. A session the turn's context names no platform for (a CLI session) keeps its own; nothing is read
from ``os.environ``."""

from __future__ import annotations

import contextvars

import pytest
from fakes import access_host as ah
from gateway.session_context import clear_session_vars, set_session_vars

_PKG = ah.load_plugin("ctx_checkpoint_access_seam_session_platform")
acc = ah.plugin_module(_PKG, "memory.access")
_nar = ah.plugin_module(_PKG, "memory.narrowing")
Provider = _PKG.CtxCheckpointMemoryProvider

PROFILE_KEY = "ctx_profile_key_session_platform"


def _in_turn(platform, fn):
    """Run *fn* in a copy of the context with the gateway's session variables bound (``platform``)."""

    def run():
        tokens = set_session_vars(platform=platform) if platform else None
        try:
            return fn()
        finally:
            if tokens is not None:
                clear_session_vars(tokens)

    return contextvars.copy_context().run(run)


@pytest.mark.parametrize(("mode", "governed_seen"), [("local", False), ("auto", True)])
def test_the_bound_session_platform_comes_before_the_one_initialize_names(tmp_path, mode, governed_seen):
    init = {"platform": "cli", "agent_context": "primary", "hermes_home": str(tmp_path), **ah.v5_kwargs()}
    settings = {**acc.SETTINGS_DEFAULTS, "ungoverned": mode}
    markers = acc.Markers(governed_seen=governed_seen)
    decision = _in_turn(
        "discord", lambda: acc.decide(init, None, acc.fork_parent_platform(init), settings, markers, True)
    )
    assert decision.kind == "off", decision
    alone = acc.decide(init, None, _in_turn(None, lambda: acc.fork_parent_platform(init)), settings, markers, True)
    assert alone.kind == "profile", "a CLI session without a bound platform stays local"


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


def _session(home, bound_platform, *, v5=True):
    def build():
        provider = Provider(config={"transport": "rest", "memory": True})
        kwargs = {"platform": "cli", "agent_context": "primary", **(ah.v5_kwargs() if v5 else {})}
        provider.initialize("s-hygiene", hermes_home=str(home), **kwargs)
        return provider._decision.kind, provider._client is not None

    return _in_turn(bound_platform, build)


@pytest.mark.parametrize(
    ("mode", "v8", "governed_seen"),
    [("local", True, False), ("local", False, False), ("auto", True, True)],
    ids=["local, core PR", "local, no core PR", "auto after a governed session"],
)
def test_the_hygiene_agent_of_a_discord_session_gets_no_profile_connection(profile, mode, v8, governed_seen):
    home = profile(mode, v8=v8, governed_seen=governed_seen)
    assert _session(home, "discord", v5=v8) == ("off", False)
    assert _session(home, None, v5=v8) == ("profile", True), "the CLI session itself keeps the profile"
