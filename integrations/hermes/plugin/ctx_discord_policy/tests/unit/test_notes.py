"""What ``check-profile`` says beside its findings (``dsp.turn.notes``)."""

from __future__ import annotations

import pytest

from dsp import hermes_api
from dsp.turn import notes


@pytest.fixture
def said(tmp_path, monkeypatch):
    """``said(config, chain=(), **environment)``: the notes about a member profile with this configuration."""
    def ask(config, chain=(), **environment):
        monkeypatch.setattr(hermes_api, "read_config_plain", lambda home: config if home.name == "members" else {"moa": 1})
        monkeypatch.setattr(hermes_api, "fallback_providers", lambda _config: list(chain))
        monkeypatch.setattr(hermes_api, "env_values", lambda home, keys: {key: environment[key] for key in keys if key in environment})
        return notes.notes("members", tmp_path)
    return ask


@pytest.mark.parametrize("config", [None, {}, {"display": None}, {"display": "x", "model": "x"}, {"display": {"platforms": ["x"]}},
                                    {"display": {"show_reasoning": False}}, {"display": {"show_reasoning": "off"}},
                                    {"display": {"show_reasoning": True, "platforms": {"discord": {"show_reasoning": False}}}},
                                    {"display": {"platforms": {"telegram": {"show_reasoning": True}}}},
                                    {"model": {"provider": "custom"}, "moa": {"presets": {}}}])
def test_a_profile_that_shows_nothing_past_the_plugin_has_no_note(said, config):
    assert said(config, HERMES_ENVIRONMENT_HINT="  ") == []


@pytest.mark.parametrize("display", [{"show_reasoning": True}, {"show_reasoning": "Yes"},
                                     {"show_reasoning": False, "platforms": {"discord": {"show_reasoning": True}}}])
def test_thoughts_members_would_see_are_named(said, display):
    (note,) = said({"display": display})
    assert "display.show_reasoning is on" in note and "also where it withholds the answer" in note


@pytest.mark.parametrize("config, chain", [({"model": {"provider": " MoA"}}, ()), ({"model": {"provider": "custom"}}, ("x", "moa"))])
def test_a_mixture_of_agents_is_named(said, config, chain):
    (note,) = said(config, chain)
    assert "mixture of agents" in note and "withheld" in note


def test_a_text_of_the_gateways_environment_is_named_and_not_shown(said):
    (note,) = said({}, HERMES_ENVIRONMENT_HINT="a secret", HERMES_PREFILL_MESSAGES_FILE="/x")
    assert note.startswith("HERMES_ENVIRONMENT_HINT, HERMES_PREFILL_MESSAGES_FILE are set") and "secret" not in note
    (note,) = said({}, HERMES_EPHEMERAL_SYSTEM_PROMPT="a secret")
    assert note.startswith("HERMES_EPHEMERAL_SYSTEM_PROMPT is set")


def test_where_hermes_cannot_say_what_is_set_nothing_is_said_about_it(said, monkeypatch, tmp_path):
    said({})

    def unavailable(*_):
        raise hermes_api.HermesUnavailable("x")
    monkeypatch.setattr(hermes_api, "env_values", unavailable)
    assert notes.notes("members", tmp_path) == []
