"""DP-04 (red until the wave lands) on real Hermes: a member profile the plugin prepared but whose home has no
copy of the plugin (``test_without_plugin.build_world``: Hermes' ``create_profile``, the plugin's writer) fails the
member-profile check, with the install command; installed and enabled through Hermes' own writer, it passes."""

from __future__ import annotations

import shutil

import pytest
from fakes.hermes_homes import install_plugin

from contract.test_with_plugin import _enable
from contract.test_without_plugin import build_world

pytestmark = pytest.mark.red("DP-04")


def test_hermes_member_profile_without_the_plugins_copy_fails_the_check(hermes, tmp_path, monkeypatch):
    w = build_world(hermes, tmp_path, monkeypatch)
    from dsp import manage

    member_home = w.root / "profiles" / "members"
    shutil.rmtree(member_home / "plugins" / "ctx_discord_policy", ignore_errors=True)   # whatever build_world installs
    result = manage.check_member_profile("members", w.root)
    assert not result.ok, "a member profile without the plugin's copy passes the check"
    assert any("plugins install" in p for p in result.problems), result.problems
    # negative: with the plugin installed in the profile's home and enabled there, it passes
    install_plugin(member_home / "plugins" / "ctx_discord_policy")
    _enable(member_home)
    result = manage.check_member_profile("members", w.root)
    assert result.ok, result.problems
