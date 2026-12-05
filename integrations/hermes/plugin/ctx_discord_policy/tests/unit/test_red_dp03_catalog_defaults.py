"""DP-03 (red until the wave lands): a default platform plugin counts only when Hermes' catalog says so.

Today ``restricted.default_platform_plugins`` takes the names from the checked profile's own
``_default_plugins_installed``: a folder ``plugins/x`` whose ``plugin.yaml`` says ``name: x``, ``kind: platform`` and
declares nothing passes once the profile lists ``x`` there and in ``plugins.enabled``, and its ``register()`` may
still register hooks (Hermes stores them without comparing the manifest). Whoever writes that has write
access to the profile's home, so this is a hardening: the list must come from Hermes, not from the object checked.
Contract: a name counts only when Hermes' shipped catalog (``<Hermes>/plugin-catalog/<name>.yaml``) lists it as a
platform default (``category: platform``, ``default:`` set) and the profile's install record
(``plugins/.install-metadata.json``, its ``catalog`` block) names the same catalog entry and repository; a default
only in the live catalog fails closed, with a finding.
"""

from __future__ import annotations

import json

import pytest
from unit.test_restricted import _default_platform, check, world  # noqa: F401  (fixture)

from dsp import hermes_api
from dsp.managed import restricted

pytestmark = pytest.mark.red("DP-03")
REPO = "https://github.com/NousResearch/hermes-official-plugins"
SHA = "d491bd91ef74d7e8791b1dda7d9600ca1a26add5"


def _catalog(tmp_path, monkeypatch, *names):
    """A Hermes checkout whose shipped catalog lists ``names`` as platform defaults (fields as in
    ``plugin-catalog/weixin.yaml`` on Hermes main)."""
    project = tmp_path / "hermes-src"
    (project / "plugin-catalog").mkdir(parents=True)
    for name in names:
        (project / "plugin-catalog" / f"{name}.yaml").write_text(
            f"name: {name}\nrepo: {REPO}\nsha: {SHA}\nsubdir: {name}\ntier: official\ndefault: \">=0.24.0\"\n"
            "category: platform\n", encoding="utf-8")
    monkeypatch.setattr(hermes_api, "project_root", lambda: project)
    return project


def _record(world, *names):
    path = world.home("members") / "plugins" / ".install-metadata.json"
    path.write_text(json.dumps({n: {"catalog": {"name": n, "repo": REPO, "tier": "official", "pin": SHA, "sha": SHA}}
                                for n in names}) + "\n", encoding="utf-8")


def test_a_platform_plugin_the_profile_names_itself_is_no_default_without_hermes_catalog(world, tmp_path,
                                                                                         monkeypatch):
    _catalog(tmp_path, monkeypatch, "qqbot")
    _default_platform(world, "lookalike", env=())             # quiet platform manifest, listed by the profile itself
    result = check(world)
    assert "lookalike" not in restricted.default_platform_plugins(world.home("members")), \
        "a name from the checked profile's own list counts as Hermes' default platform plugin"
    assert not result.ok and any("lookalike" in p for p in result.problems), result.problems
    # negative: a name Hermes' catalog lists as a platform default, with a matching install record, still passes
    _default_platform(world, "qqbot")
    _record(world, "qqbot")
    assert "qqbot" in restricted.default_platform_plugins(world.home("members"))
    # negative: the same name installed from another repository is no default
    record = world.home("members") / "plugins" / ".install-metadata.json"
    record.write_text(record.read_text(encoding="utf-8").replace(REPO, "https://example.invalid/fork"),
                      encoding="utf-8")
    assert "qqbot" not in restricted.default_platform_plugins(world.home("members"))
