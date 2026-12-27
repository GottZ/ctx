"""What a member's turn ends with that is no plain answer of the model, on real Hermes: an interrupted turn, and a long answer whose
pieces have a tool call between them. And what ``check-profile`` and Hermes say about the part of the plugin that looks at it."""

from __future__ import annotations

import argparse
import contextlib
import io
import json
import logging
import os
import re
import time

import pytest

from contract.test_home_channels import DEN, PHONE, _world
from contract.test_machines_of_the_operator import _asked, _loaded, _open_a_machine
from contract.test_member_profile import _fake_llm
from contract.test_member_profile_reach import _home
from contract.test_with_plugin import _loaded_plugin


def _waiting_text(hermes) -> str:
    """Hermes' text, from where it is made."""
    from agent import conversation_loop

    made = re.findall(r'f"\{INTERRUPT_WAITING_FOR_MODEL_PREFIX\}\{[^{}]*(?:\([^()]*\))?[^{}]*:\.1f\}(.*?)"',
                      "".join(path.read_text(encoding="utf-8") for path in sorted((hermes.src / "agent").glob("*.py"))))
    assert len(made) == 2 and len(set(made)) == 1, made
    return f"{conversation_loop.INTERRUPT_WAITING_FOR_MODEL_PREFIX}{time.time() % 1000:.1f}{made[0]}"


@pytest.mark.parametrize("machine", [True, False])
def test_an_interrupted_turn_ends_with_hermes_own_text_which_nobody_is_sent(hermes, tmp_path, monkeypatch, machine):
    from dsp.policy import hooks
    from gateway.config import Platform
    from gateway.run import _sanitize_gateway_final_response

    w = _loaded(hermes, tmp_path, monkeypatch)
    if machine:
        _open_a_machine(w.root)
    fake, agents = _fake_llm(hermes, monkeypatch), []

    def answer(_request):
        agents[0].interrupt("the gateway stops")
        time.sleep(1.5)                                                    # the turn ends before this is there
        return fake.Text("too late")
    with fake.FakeLLMServer(answer, aux=lambda _request: fake.Text("title")) as srv:
        said, _prompt, _bodies = _asked(w, _home(w), srv, during=agents)
    assert hooks.INTERRUPTED.fullmatch(said) and hooks.INTERRUPTED.fullmatch(_waiting_text(hermes)), said
    assert _sanitize_gateway_final_response(Platform.DISCORD, said) == ""
    assert _sanitize_gateway_final_response(Platform.DISCORD, hooks.ANSWER_WITHHELD) == hooks.ANSWER_WITHHELD


PIECES = ("It was a dark night. " * 12 + "The wind", "I look into the channel.", "blew. " * 30)


def test_a_long_answer_with_a_tool_call_between_its_pieces_goes_out(hermes, tmp_path, monkeypatch):
    w = _loaded(hermes, tmp_path, monkeypatch)
    _open_a_machine(w.root)
    fake, asked = _fake_llm(hermes, monkeypatch), []

    def answer(_request):
        asked.append(1)
        return fake.Text(PIECES[0], finish_reason="length") if len(asked) == 1 else \
            fake.ToolCall("policy_channel_history", {"limit": 5}, text=PIECES[1]) if len(asked) == 2 else fake.Text(PIECES[2])
    with fake.FakeLLMServer(answer, aux=lambda _request: fake.Text("title")) as srv:
        said, _prompt, _bodies = _asked(w, _home(w), srv)
    assert said.split() == (PIECES[0] + " " + PIECES[2]).split(), said


def _notes(root) -> str:
    from dsp import cli

    parser = argparse.ArgumentParser()
    cli.setup(parser)
    with contextlib.redirect_stdout(io.StringIO()) as out:
        cli.handler(parser.parse_args(["check-profile", "members"]))
    (note,) = [line for line in out.getvalue().splitlines() if "every request of its turn was in the plugin's hands" in line]
    return note


def test_check_profile_says_whether_answers_are_held_back_here_and_why(hermes, tmp_path, monkeypatch):
    """The gateway's configuration as Hermes loads it, what the bot's ``.env`` sets included; no id and no name of a channel."""
    w = _world(hermes, tmp_path, monkeypatch, homes=False)
    for name in ("TELEGRAM_BOT_TOKEN", "DISCORD_HOME_CHANNEL"):
        monkeypatch.delenv(name, raising=False)
    before = dict(os.environ)
    said = [_notes(w.root)]
    assert "does not apply" in said[0], said
    environment = (w.root / ".env").read_text(encoding="utf-8") if (w.root / ".env").exists() else ""
    (w.root / ".env").write_text(environment + f"\nDISCORD_HOME_CHANNEL={DEN['chat_id']}\n", encoding="utf-8")
    said.append(_notes(w.root))
    assert "the gateway has a home channel (discord)" in said[1] and "beside Discord" not in said[1], said
    (w.root / ".env").write_text(environment + "\nTELEGRAM_BOT_TOKEN=123456:not-a-token\n", encoding="utf-8")
    said.append(_notes(w.root))
    assert "a platform beside Discord is connected (telegram)" in said[2] and "home channel" not in said[2], said
    (w.root / ".env").write_text(environment, encoding="utf-8")
    document = json.loads((w.root / "config.yaml").read_text(encoding="utf-8"))
    document["platforms"]["telegram"] = {"enabled": True, "token": "123456:not-a-token", "home_channel": PHONE}
    (w.root / "config.yaml").write_text(json.dumps(document), encoding="utf-8")
    _open_a_machine(w.root)
    said.append(_notes(w.root))
    assert all(why in said[3] for why in ("a machine is opened to the agent", "a home channel (telegram)", "is connected (telegram)")), said
    assert not any(name in "".join(said) for name in (DEN["chat_id"], PHONE["chat_id"], PHONE["name"], "build-box")), said
    assert dict(os.environ) == before


def test_the_middleware_works_whether_hermes_knows_its_field_of_the_manifest_or_not(hermes, tmp_path, monkeypatch, caplog):
    """README, "Compatibility": where Hermes does not know ``provides_middleware`` it says so in its log, and that is all."""
    from hermes_cli import plugins_manifest

    with caplog.at_level(logging.WARNING):
        w = _loaded(hermes, tmp_path, monkeypatch)
    ignored = [record.getMessage() for record in caplog.records if "unknown manifest field" in record.getMessage()]
    knows = "provides_middleware" in plugins_manifest._KNOWN_MANIFEST_FIELDS
    hermes.write_report("manifest-fields", {"knows provides_middleware": knows, "said": sorted(set(ignored))})
    assert all("ctx_discord_policy: unknown manifest field(s) ignored: provides_middleware (" in line for line in ignored), ignored
    assert bool(ignored) != knows, ignored
    assert not _loaded_plugin(w.member_manager).get("error")
    assert w.member_manager._middleware["llm_request"] and not w.root_manager._middleware.get("llm_request")
