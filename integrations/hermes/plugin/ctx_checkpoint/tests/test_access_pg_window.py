"""P-G (design 02 §7.3, CC-7): the chain's writes per rate window follow the write limit the
server reports for the key (``whoami.rate_limit_write``). Red on S1: ``window_writes`` ignores it."""

from __future__ import annotations

import pytest
from fakes import access_host as ah

pytestmark = pytest.mark.access_cluster("P-G")

_PKG = ah.load_plugin("ctx_checkpoint_access_pg")
cp = ah.plugin_module(_PKG, "memory.checkpoint")


def test_reported_limit_bounds_the_window():
    assert cp.window_writes(cp.MAX_PARTS_CEILING, 40) <= 40
    assert cp.window_writes(10, 40) == 12


@pytest.mark.s1_green
def test_server_without_the_field_keeps_todays_window():
    assert cp.window_writes(cp.MAX_PARTS_CEILING, None) == cp.MAX_PARTS_CEILING + 2
    assert cp.window_writes(10) == 12


@pytest.mark.s1_green
def test_reported_limit_over_100_never_raises_the_window():
    assert cp.window_writes(500, 1000) == min(500, cp.MAX_PARTS_CEILING) + 2
    assert cp.window_writes(cp.MAX_PARTS_CEILING, 101) == cp.MAX_PARTS_CEILING + 2
