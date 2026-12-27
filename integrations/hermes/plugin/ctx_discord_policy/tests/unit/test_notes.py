"""What ``check-profile`` says beside its findings (``dsp.turn.notes``)."""

from __future__ import annotations

import pytest

from dsp import hermes_api
from dsp.turn import machines, notes


@pytest.fixture
def said(tmp_path, monkeypatch):
    """``said(config, chain=(), **environment)``: the notes about a member profile with this configuration."""
    def ask(config, chain=(), **environment):
        monkeypatch.setattr(hermes_api, "read_config_plain", lambda home: config if home.name == "members" else {"moa": 1})
        monkeypatch.setattr(hermes_api, "fallback_providers", lambda _config: list(chain))
        monkeypatch.setattr(hermes_api, "env_values", lambda home, keys: {key: environment[key] for key in keys if key in environment})
        return [note for note in notes.notes("members", tmp_path) if RULE not in note]
    monkeypatch.setattr(hermes_api, "gateway_config_of", lambda home: _gateway("discord"))
    return ask


RULE = "an answer goes out only if every request of its turn was in the plugin's hands"


def _gateway(*connected, homes=()):
    """Hermes' configuration of a gateway: the platforms connected, and those with a home channel."""
    from types import SimpleNamespace as Its

    where = Its(chat_id="491700000001", name="Owners phone")
    return Its(platforms={name: Its(home_channel=where if name in homes else None) for name in {*connected, *homes}},
               get_connected_platforms=lambda: [Its(value=name) for name in connected])


@pytest.mark.parametrize("machine, gateway, why", [
    (False, _gateway("discord", "local"), None),
    (True, _gateway("discord"), ["a machine is opened to the agent"]),
    (False, _gateway("discord", homes=("discord", "telegram")), ["the gateway has a home channel (discord, telegram)"]),
    (False, _gateway("telegram", "discord", "api_server"), ["a platform beside Discord is connected (api_server, telegram)"]),
    (True, _gateway("discord", "telegram", homes=("telegram",)), ["a machine is opened to the agent", "has a home channel (telegram)",
                                                                  "beside Discord is connected (telegram)"]),
    (None, _gateway("discord"), ["it cannot be read whether a machine is opened to the agent"]),
    (False, None, ["it cannot be read which home channels and platforms the gateway has"])])
def test_whether_an_answer_has_to_be_what_the_plugin_saw_is_said_with_the_reason_and_no_id(said, monkeypatch, tmp_path, machine,
                                                                                         gateway, why):
    said({})
    monkeypatch.setattr(hermes_api, "gateway_config_of", lambda home: gateway)
    if machine is not False:
        (tmp_path / machines.STORE).write_text('{"connections": [{"id": "box-1", "agentExec": true}]}' if machine else "{",
                                               encoding="utf-8")
    (note,) = [note for note in notes.notes("members", tmp_path) if RULE in note]
    assert ("does not apply" in note) == (why is None) and all(reason in note for reason in why or ()), note
    assert not any(name in note for name in ("4917", "Owners", "box-1")), note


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
    assert "mixture of agents" in note and "withheld" in note and "a platform beside Discord" in note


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
    assert [note for note in notes.notes("members", tmp_path) if RULE not in note] == []
