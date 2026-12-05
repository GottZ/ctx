"""DP-01, README part (red until the integrator lands the README of the release; issue #584 of this
repository, point 1, and DP-26).

* "Hermes ignores every route without it" (the table of keys the plugin writes, row ``multiplex_profiles: true``)
  is not what Hermes does: a missing key and an explicit ``false`` go through Hermes' boot guards and multiplex
  when none of them applies (``hermes_cli/gateway_multiplex_mode.py``); ``true`` skips that preflight. The plugin
  writes ``true`` all the same (a later restart with a blocker would otherwise start the gateway standalone).
* "Waiting on Hermes" names a closed pull request (hermes-agent#151982) as the shared-session change it waits for;
  the open request is the issue hermes-agent#151983 (``gh``, 2026-12-06: #151982 CLOSED, #151983 OPEN).
"""

from __future__ import annotations

import pytest
from docs.test_docs import ROOT, _readme_section

pytestmark = pytest.mark.red("DP-01")


def test_the_readme_does_not_say_hermes_ignores_every_route_without_multiplex_profiles():
    text = " ".join((ROOT / "README.md").read_text(encoding="utf-8").split())
    assert "Hermes ignores every route without it" not in text
    # negative: the key the plugin writes stays named in the table of written keys
    assert "`multiplex_profiles: true`" in _readme_section("What the plugin writes into Hermes' configuration")


def test_waiting_on_hermes_names_the_open_shared_session_request():
    text = (ROOT / "README.md").read_text(encoding="utf-8")
    assert "#151982" not in text, "the README names the closed hermes-agent#151982"
    section = _readme_section("Waiting on Hermes")
    assert "#151983" in section, section
    # negative: the row and its key stay
    assert "`discord.shared_session_channels`" in section
