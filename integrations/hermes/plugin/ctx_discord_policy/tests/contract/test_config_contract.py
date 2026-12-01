"""Operators come from the default profile's config.yaml as Hermes writes it, in every profile, and an edit
applies to the next read without a restart (the plugin's reader, ``dsp.config``, against real Hermes files)."""

from __future__ import annotations

import os
import time

import pytest
from fakes.hermes_homes import PLUGIN, install_plugin

from dsp import config as plugin_config

OP_A = "900000000000000011"
OP_B = "900000000000000012"
OP_ROUTED = "900000000000000013"


def _config(home, operators):
    ops = ", ".join(f'"{o}"' for o in operators)
    text = (f"plugins:\n  enabled: [{PLUGIN}]\n  entries:\n    {PLUGIN}:\n      settings:\n"
            f"        operators: [{ops}]\n")
    path = home / "config.yaml"
    before = path.stat().st_mtime_ns if path.exists() else 0
    path.write_text(text, encoding="utf-8")
    # Make the edit visible to a signature cache even on coarse-mtime filesystems.
    os.utime(path, ns=(max(time.time_ns(), before + 1_000_000), max(time.time_ns(), before + 1_000_000)))


class Homes:
    def __init__(self, base):
        self.root = base / "root"
        (self.root / "plugins").mkdir(parents=True)
        install_plugin(self.root / "plugins" / PLUGIN)

    def profile(self, name):
        home = self.root / "profiles" / name
        home.mkdir(parents=True)
        return home


@pytest.fixture
def homes(hermes, tmp_path, monkeypatch):
    monkeypatch.setenv("HERMES_HOME", str(tmp_path / "root"))
    monkeypatch.setattr(plugin_config, "_reader", None)
    return Homes(tmp_path)


def test_operator_edit_applies_without_restart_and_the_default_profile_decides(homes):
    from hermes_constants import reset_hermes_home_override, set_hermes_home_override

    routed = homes.profile("routed")
    _config(homes.root, [OP_A])
    _config(routed, [OP_ROUTED])
    assert plugin_config.operators(homes.root) == {OP_A}
    _config(homes.root, [OP_B])
    assert plugin_config.operators(homes.root) == {OP_B}  # same process, no reload
    # A hook runs under the routed profile's scope: the default profile's list still decides.
    token = set_hermes_home_override(str(routed))
    try:
        assert plugin_config.operators(routed) == {OP_B}
    finally:
        reset_hermes_home_override(token)


def test_unreadable_config_yields_no_operator(homes):
    """A broken config.yaml means no operator at all (Hermes would serve its last good copy; an operator
    removed in the edit that broke the file must not keep authority from it)."""
    _config(homes.root, [OP_A, OP_B])
    assert plugin_config.operators(homes.root) == {OP_A, OP_B}
    path = homes.root / "config.yaml"
    path.write_text(f"plugins:\n  enabled: [{PLUGIN}]\n  entries: [unclosed\n", encoding="utf-8")
    os.utime(path, ns=(time.time_ns() + 2_000_000, time.time_ns() + 2_000_000))
    assert plugin_config.operator_list(homes.root) == (frozenset(), False)


# ── #268: what Hermes' settings form shows and saves for these settings ──────────────────────────────

FRAME = ("\n\nYou speak for {operator_label}: keep it short.\n# not a comment\n  {braces} [x] key: value, \"quoted\"\n"
         "\ttab and trailing space \n\n")


def _js_string(value) -> str:
    """``String(value)`` in the Desktop form (apps/desktop/src/app/settings/plugin-settings-form.tsx
    ``INITIAL_TEXT.string``): an array joins its items with commas. Read, not executed."""
    if value is None:
        return ""
    if isinstance(value, (list, tuple)):
        return ",".join(_js_string(v) for v in value)
    return str(value)


def _hermes_fields(home):
    from hermes_cli.plugins_settings import plugin_settings_fields
    from hermes_constants import reset_hermes_home_override, set_hermes_home_override

    token = set_hermes_home_override(str(home))
    try:
        return {f["key"]: f for f in plugin_settings_fields(PLUGIN, homes_plugin_dir(home))}
    finally:
        reset_hermes_home_override(token)


def homes_plugin_dir(home):
    return home / "plugins" / PLUGIN


def _hermes_save(home, values):
    from hermes_cli.plugins_settings import save_plugin_settings
    from hermes_constants import reset_hermes_home_override, set_hermes_home_override

    token = set_hermes_home_override(str(home))
    try:
        written = save_plugin_settings(PLUGIN, homes_plugin_dir(home), values)
    finally:
        reset_hermes_home_override(token)
    path = home / "config.yaml"
    os.utime(path, ns=(time.time_ns() + 2_000_000, time.time_ns() + 2_000_000))
    return written


def test_hermes_form_edits_the_list_settings_as_text(homes):
    """Hermes renders ``list`` as a JSON editor; the two list settings must reach it as text fields."""
    fields = _hermes_fields(homes.root)
    assert fields["operators"]["type"] == "string"
    assert "locked_profiles" not in fields and "bot_messages" not in fields     # gone in 4.0
    assert fields["frame_prompt"]["type"] == "string"        # Hermes' form has no multi-line text field
    assert fields["member_profile_keys"]["type"] == "string"


def test_the_additional_member_profile_keys_go_through_hermes_form_and_count_where_they_may(homes):
    """What Hermes' own settings form saves for ``member_profile_keys`` (text) is what the plugin reads; a
    locked entry counts for nothing."""
    config = plugin_config
    _hermes_save(homes.root, {"member_profile_keys": "curator, hooks , env:MY_PROVIDER_REGION,"})
    keys = config.member_profile_key_list(homes.root)
    assert keys.entries == ("curator", "env:MY_PROVIDER_REGION") and keys.readable
    assert [entry for entry, _why in keys.ignored] == ["hooks"]
    _hermes_save(homes.root, {"member_profile_keys": ""})
    assert config.member_profile_keys(homes.root) == ()


def test_an_existing_yaml_list_survives_the_form_unchanged_and_edited(homes):
    """Round trip: a YAML list (every install today) shown in Hermes' form, saved unchanged (the form sends
    only changed fields, plugin-settings-form.tsx collectChanges: nothing is written), then edited."""
    _config(homes.root, [OP_A, OP_B])
    config = plugin_config
    shown = _js_string(_hermes_fields(homes.root)["operators"]["value"])
    assert shown == f"{OP_A},{OP_B}"
    assert config.operators(homes.root) == {OP_A, OP_B}       # unchanged: nothing saved, same operators

    _hermes_save(homes.root, {"operators": shown + f", {OP_ROUTED} "})
    from hermes_cli.config import load_config

    stored = load_config()["plugins"]["entries"][PLUGIN]["settings"]["operators"]
    assert isinstance(stored, str)
    assert config.operators(homes.root) == {OP_A, OP_B, OP_ROUTED}
    assert _js_string(_hermes_fields(homes.root)["operators"]["value"]) == shown + f", {OP_ROUTED} "

    _hermes_save(homes.root, {"operators": OP_A})              # one ID, as the form saves it
    assert config.operators(homes.root) == {OP_A}
    _hermes_save(homes.root, {"operators": ""})                # cleared
    assert config.operators(homes.root) == frozenset()


def test_a_multi_line_frame_goes_through_hermes_writer_unchanged(homes):
    """What the plugin's own frame editor saves (through the same Hermes writer) comes back byte for byte:
    line breaks, leading and trailing blank lines, YAML characters and placeholders."""
    config = plugin_config
    _hermes_save(homes.root, {"frame_prompt": FRAME})
    assert config.setting(homes.root, "frame_prompt") == FRAME
