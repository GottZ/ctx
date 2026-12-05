"""Test isolation for the ctx_checkpoint umbrella suite.

The provider resolves the Hermes home through ``hermes_constants.get_hermes_home()`` when a
test does not pass ``hermes_home=``; point it at a temporary directory so no test reads or
writes the real profile (``ctx.json``, ``state.db``, ``ctx_state/``).
"""

from __future__ import annotations

import os
import sys

import pytest
from fakes.s1_pending import S1_PENDING


@pytest.fixture(autouse=True)
def _isolated_hermes_home(tmp_path, monkeypatch):
    home = tmp_path / "isolated-hermes-home"  # test_setup's own fixture uses "hermes-home"
    home.mkdir(exist_ok=True)
    # hermes_constants.get_hermes_home() reads the env var at call time (override → env →
    # default); test_setup's own ``hermes_home`` fixture re-points it the same way.
    monkeypatch.setenv("HERMES_HOME", str(home))
    yield home


@pytest.fixture(autouse=True)
def _fresh_entry_states():
    """Each test starts with the server-entry states of a fresh process (GottZ/ctx#299): the test
    modules load the plugin under names of their own, each copy with its own registry."""

    def reset() -> None:
        for name, module in list(sys.modules.items()):
            if name.endswith(".memory.checkpoint") and callable(getattr(module, "reset_entry_states", None)):
                module.reset_entry_states()

    reset()
    yield
    reset()


# -- access groups (S1): cluster shield and shared fakes -----------------------------------------
# Red S1 tests carry ``pytestmark = pytest.mark.access_cluster("<P-x>")``. While their cluster is
# listed in ``fakes/s1_pending.py`` each test gets a strict xfail that only an assertion about the
# missing behaviour satisfies (a TypeError or an import error stays an error); ``s1_green`` marks a
# guard that already holds on the stubs. ``CTX_S1_UNSHIELD=1`` lifts the shield (the red proof).


def pytest_configure(config):
    config.addinivalue_line("markers", "access_cluster(name): red S1 test of an access-group plugin cluster")
    config.addinivalue_line("markers", "s1_green: S1 guard that already holds on the stubs")


def pytest_collection_modifyitems(config, items):
    if os.environ.get("CTX_S1_UNSHIELD") == "1":
        return
    for item in items:
        marker = item.get_closest_marker("access_cluster")
        if marker is None or item.get_closest_marker("s1_green") is not None:
            continue
        cluster = marker.args[0] if marker.args else ""
        if cluster in S1_PENDING:
            item.add_marker(
                pytest.mark.xfail(
                    strict=True,
                    raises=(AssertionError, pytest.fail.Exception),
                    reason=f"S1 red: {cluster} not built yet",
                )
            )


@pytest.fixture
def fake_ctx(monkeypatch):
    """A running fake ctx server (``fakes/ctx_server.py``); requests to it on 127.0.0.1 never go
    through a proxy of the environment."""
    from fakes.ctx_server import FakeCtx

    monkeypatch.setenv("no_proxy", "127.0.0.1,localhost")
    monkeypatch.setenv("NO_PROXY", "127.0.0.1,localhost")
    server = FakeCtx().start()
    try:
        yield server
    finally:
        server.stop()
