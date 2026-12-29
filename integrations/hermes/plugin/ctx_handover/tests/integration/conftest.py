"""Fixtures of the integration suite: two homes, a listener process for home A, pairing (see harness.py).

``fault_world``: home A behind a supervised listener with listener-side fault rules, home B paired with
it — ``harness.FaultWorld``. The full cross matrix (marker ``slow``, ``test_int_fault_matrix_full.py``) is deselected
unless ``CTXH_RUN_SLOW=1`` or a ``-m`` expression is given. ``CTXH_SHARD`` (``tests/conftest.py``) splits what is left.
"""

from __future__ import annotations

import os
from pathlib import Path

import pytest

from ctx_handover.engine import jobs
from ctx_handover.tests.conftest import require_upstream
from ctx_handover.tests.fakes import FakeClock
from ctx_handover.tests.fakes.sessiondb import SessionBuilder
from ctx_handover.tests.integration.harness import FaultWorld, Home, Listener, pair

_HERE = Path(__file__).resolve().parent


def pytest_configure(config):
    config.addinivalue_line("markers", "slow: full fault cross matrix; deselected unless CTXH_RUN_SLOW=1")


def pytest_collection_modifyitems(config, items):
    if os.environ.get("CTXH_RUN_SLOW") == "1" or bool(config.getoption("markexpr", default="")):
        return
    slow = [i for i in items if Path(str(i.path)).parent == _HERE and i.get_closest_marker("slow") is not None]
    if slow:
        config.hook.pytest_deselected(items=slow)
        items[:] = [i for i in items if i not in slow]


@pytest.fixture
def homes(tmp_path):
    require_upstream()
    jobs._reset_for_tests()
    server, laptop = Home(tmp_path, "server"), Home(tmp_path, "laptop")
    yield server, laptop
    jobs._reset_for_tests()


@pytest.fixture
def online(homes):
    """``(server, laptop, listener, peer)``: home A served by a real listener process, home B paired with it."""
    server, laptop = homes
    server.identity()
    listener = Listener(server)
    try:
        peer = pair(server, laptop, listener)
        yield server, laptop, listener, peer
    finally:
        listener.stop()


@pytest.fixture
def fault_world(homes, tmp_path):
    """``harness.FaultWorld``: home A behind a supervised, fault-armed listener, home B paired with it."""
    server, laptop = homes
    server.identity()
    listener = Listener(server, faults=True, supervise=True)
    try:
        peer = pair(server, laptop, listener)
        yield FaultWorld(server, laptop, listener, peer, tmp_path / "matrix")
    finally:
        listener.stop()


def builder(home: Home) -> SessionBuilder:
    return SessionBuilder(home.db(), clock=FakeClock())
