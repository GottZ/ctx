"""DP-04 (red until the wave lands): the plugin's own copy is part of a member profile.

Without the plugin installed in the member profile's home and enabled there, nothing of the plugin checks members'
turns (``pre_gateway_dispatch``, ``pre_llm_call``, ``pre_tool_call`` and the answer filter run in the profile a message
is routed to; ``README``: install it in every profile). Today the check neither requires it nor reports its absence
(``allowed.py`` ``plugins.enabled`` only refuses other plugins; ``restricted._folder_problems`` only refuses other
folders). Contract: ``restricted.second_line_problems(home, config)`` names it, the member-profile check includes it,
and the finding says how to install or enable the plugin (``hermes -p <profile> plugins install …`` /
``… plugins enable ctx_discord_policy``).
"""

from __future__ import annotations

import pytest
from fakes.hermes_homes import install_plugin
from unit.test_restricted import check, world  # noqa: F401  (fixture)

from dsp.managed import restricted

pytestmark = pytest.mark.red("DP-04")
PLUGIN = "ctx_discord_policy"


def _install(world, name="members"):
    install_plugin(world.home(name) / "plugins" / PLUGIN)


def test_a_member_profile_without_the_plugin_installed_fails_with_how_to_install_it(world):
    result = check(world)                      # the fixture enables the plugin but never installs it
    assert not result.ok, "a member profile without the plugin's copy passes the check"
    assert any("plugins install" in p for p in result.problems), result.problems
    assert restricted.second_line_problems(world.home("members"), world.read("members"))
    # negative: installed and enabled, it passes
    _install(world)
    assert check(world).ok, check(world).problems
    assert restricted.second_line_problems(world.home("members"), world.read("members")) == []


def test_a_member_profile_with_the_plugin_installed_but_not_enabled_fails(world):
    _install(world)
    doc = world.read("members")
    doc["plugins"]["enabled"] = []
    world.write("members", doc)
    result = check(world)
    assert not result.ok and any("plugins enable" in p or PLUGIN in p for p in result.problems), result.problems
