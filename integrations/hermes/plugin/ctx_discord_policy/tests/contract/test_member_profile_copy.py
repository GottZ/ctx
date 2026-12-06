"""The plugin's copy in a member profile on real Hermes: the member-profile check counts a copy where Hermes' own
plugin manager (``hermes_cli.plugins``, the loader the gateway runs for the profile a message is routed to) loads the
plugin in that profile's home, and names each way the copy is there but Hermes would not load it. The home is the one
``test_without_plugin.build_world`` builds (the copy installed into the member profile and enabled through Hermes'
writer, the profile prepared and its members let in by the plugin's manager)."""

from __future__ import annotations

import pytest
from fakes.hermes_homes import PLUGIN, load_in

from contract.test_without_plugin import build_world


def _edit(home, change):
    from hermes_cli.config import atomic_config_replace, read_user_config_raw
    from hermes_constants import reset_hermes_home_override, set_hermes_home_override

    path = home / "config.yaml"
    token = set_hermes_home_override(str(home))
    try:
        doc = read_user_config_raw(path)
        change(doc)
        atomic_config_replace(path, doc)
    finally:
        reset_hermes_home_override(token)


def _hermes_runs_the_copy(home) -> bool:
    return any(p.get("name") == PLUGIN and p.get("enabled") and not p.get("error") and p.get("hooks")
               for p in load_in(home).list_plugins())


@pytest.mark.parametrize("spoil, needle", [
    (lambda home: _edit(home, lambda doc: doc["plugins"].__setitem__("disabled", [PLUGIN])),
     "plugins.disabled names the plugin"),
    (lambda home: _edit(home, lambda doc: doc["plugins"].__setitem__("enabled", [])), "not in its plugins.enabled"),
    (lambda home: _edit(home, lambda doc: doc["plugins"].__setitem__("enabled", [f" {PLUGIN}"])),
     "not in its plugins.enabled"),                         # Hermes compares the entries as written
    (lambda home: (home / "plugins" / PLUGIN / "plugin.yaml").unlink(), "holds no plugin.yaml"),
])
def test_the_check_counts_the_copy_where_hermes_loads_it(hermes, tmp_path, monkeypatch, spoil, needle):
    w = build_world(hermes, tmp_path, monkeypatch)
    from dsp import manage

    home = w.root / "profiles" / "members"
    assert _hermes_runs_the_copy(home)
    assert manage.check_member_profile("members", w.root).ok
    spoil(home)
    assert not _hermes_runs_the_copy(home), "Hermes still loads the plugin's copy in the member profile"
    result = manage.check_member_profile("members", w.root)
    assert not result.ok and any(needle in p for p in result.problems), result.problems
