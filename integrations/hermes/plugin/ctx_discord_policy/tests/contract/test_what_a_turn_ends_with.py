"""What a member's turn ends with that is no plain answer of the model, on real Hermes: an interrupted turn, a turn out of rounds, and
a long answer whose pieces have a tool call between them. And what ``check-profile`` and Hermes say about the part of the plugin that
looks at it."""

from __future__ import annotations

import argparse
import contextlib
import io
import json
import logging
import os
import re
import sqlite3
import time

import pytest

from contract.test_home_channels import DEN, PHONE, _world
from contract.test_machines_of_the_operator import _asked, _loaded, _open_a_machine
from contract.test_member_profile import _fake_llm, _member_source, _turn_tools
from contract.test_member_profile_reach import _home, _member_agent
from contract.test_with_plugin import _loaded_plugin
from contract.test_without_plugin import GUILD
from fakes.hermes_homes import gateway_says

ENDS = "Operation interrupted: waiting for model response (0.0s elapsed)."


def _waiting_text(hermes) -> str:
    """Hermes' text, from where it is made."""
    from agent import conversation_loop

    made = re.findall(r'f"\{INTERRUPT_WAITING_FOR_MODEL_PREFIX\}\{[^{}]*(?:\([^()]*\))?[^{}]*:\.1f\}(.*?)"',
                      "".join(path.read_text(encoding="utf-8") for path in sorted((hermes.src / "agent").glob("*.py"))))
    assert len(made) == 2 and len(set(made)) == 1, made
    return f"{conversation_loop.INTERRUPT_WAITING_FOR_MODEL_PREFIX}{time.time() % 1000:.1f}{made[0]}"


@pytest.mark.parametrize("machine", [True, False])
def test_an_interrupted_turn_ends_with_one_fixed_text_which_nobody_is_sent(hermes, tmp_path, monkeypatch, machine):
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
    assert said == ENDS and hooks.INTERRUPTED.fullmatch(_waiting_text(hermes)), said
    assert _sanitize_gateway_final_response(Platform.DISCORD, said) == ""
    assert _sanitize_gateway_final_response(Platform.DISCORD, hooks.ANSWER_WITHHELD) == hooks.ANSWER_WITHHELD


@contextlib.contextmanager
def _a_members_turns(w, home, srv):
    """A function that asks in a member's turn, each a session's first, and says what the turn ends with."""
    from gateway.run import _profile_runtime_scope
    from gateway.session_context import clear_session_vars, set_session_vars

    source = _member_source(w, 481)
    _turn_tools(w, source, with_copy=True)
    store, agent = _member_agent(w, source, srv, home)
    gateway_says(w.runner)
    with contextlib.closing(store), contextlib.closing(agent), _profile_runtime_scope(home):
        tokens = set_session_vars(platform="discord", chat_id=str(source.chat_id), user_id=str(source.user_id), scope_id=GUILD,
                                  message_id="1")
        try:
            yield lambda text: agent.run_conversation(text, conversation_history=[], task_id="contract")["final_response"]
        finally:
            clear_session_vars(tokens)


def _two_turns(w, home, srv, rounds: int):
    """A turn that has ``rounds``, and the next one of its session: ``(what each ended with, what the session keeps of the first,
    what the model was sent for the second)``."""
    from gateway.run import _profile_runtime_scope
    from gateway.session_context import clear_session_vars, set_session_vars

    source = _member_source(w, 481)
    _turn_tools(w, source, with_copy=True)
    store, agent = _member_agent(w, source, srv, home)
    gateway_says(w.runner)
    full = agent.max_iterations, agent.iteration_budget.max_total
    with _profile_runtime_scope(home):
        tokens = set_session_vars(platform="discord", chat_id=str(source.chat_id), user_id=str(source.user_id), scope_id=GUILD,
                                  message_id="1")
        try:
            agent.max_iterations = agent.iteration_budget.max_total = rounds
            first = agent.run_conversation("read the channel", conversation_history=[], task_id="contract")
            keeps = json.dumps(first["messages"], ensure_ascii=False, default=str)
            for path in sorted(w.root.rglob("*.db")):
                with contextlib.closing(sqlite3.connect(f"file:{path}?mode=ro", uri=True)) as db:
                    if db.execute("select 1 from sqlite_master where name = 'messages'").fetchone():
                        keeps += "".join(map(str, db.execute("select * from messages where role = 'assistant'")))
            agent.max_iterations, agent.iteration_budget.max_total = full
            asked = len(srv.requests)
            second = agent.run_conversation("what did you say?", conversation_history=first["messages"], task_id="contract")
        finally:
            clear_session_vars(tokens)
    agent.close()
    store.close()
    return (first["final_response"], second["final_response"]), keeps, json.dumps(
        [record["body"] for record in list(srv.requests)[asked:]], ensure_ascii=False)


BESIDE = ("I look into the channel.", "I look once more.")                 # what the model writes beside its tool calls


@pytest.mark.parametrize("last, ends", [
    ("Operation interrupted: waiting for model response (12345678901.0s elapsed).", ENDS),
    (BESIDE[1].replace(" ", "   "), BESIDE[1]), ("\u2003".join(BESIDE[1].split()), BESIDE[1]), (" ".join(BESIDE), None)],
    ids=["interrupted", "spaces", "wide_spaces", "joined"])
def test_a_turn_out_of_rounds_ends_with_a_text_of_the_plugins_and_the_next_reads_no_other(hermes, tmp_path, monkeypatch, last, ends):
    from dsp.policy import hooks

    w = _loaded(hermes, tmp_path, monkeypatch)
    _open_a_machine(w.root)
    fake, asked = _fake_llm(hermes, monkeypatch), []

    def answer(_request):
        asked.append(1)
        return fake.ToolCall("policy_channel_history", {"limit": 4 + len(asked)}, text=BESIDE[len(asked) - 1]) if len(asked) < 3 \
            else fake.Text(last if len(asked) == 3 else "I said it.")
    with fake.FakeLLMServer(answer, aux=lambda _request: fake.Text("title")) as srv:
        (said, then), keeps, sent = _two_turns(w, _home(w), srv, rounds=2)
    assert said == (ends or hooks.ANSWER_WITHHELD) and then == "I said it.", (said, then)
    assert last not in keeps and json.dumps(last)[1:-1] not in keeps and last not in sent, (keeps, sent)
    assert said in keeps and said in sent, (keeps, sent)


PIECES = ("It was a dark night. " * 12 + "The wind", "I look into the channel.", "blew. " * 30)


def _seam() -> str:
    """What this Hermes puts between two pieces of an answer where the model wrote no white space: a new line, or nothing since
    0120fc2c4f (main after 1.1.2). Asked with two pieces of its own, so that the texts of these tests are held to one of the two."""
    from agent.conversation_loop import _join_truncated_parts

    met = _join_truncated_parts([("a", False), ("b", False)])
    assert met in ("a\nb", "ab"), met
    return met[1:-1]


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
    assert said == PIECES[0] + "\n" + PIECES[2].strip(), said                              # (a new line on every Hermes)


def test_pieces_in_front_of_a_tool_call_and_behind_it_meet_each_as_hermes_joins_them(hermes, tmp_path, monkeypatch):
    """A word that was cut in two, and in the same answer two pieces with a tool call between them, where every Hermes puts a new
    line. Red on 4.2.24 with a Hermes that puts nothing into the word: a new line at both."""
    w = _loaded(hermes, tmp_path, monkeypatch)
    _open_a_machine(w.root)
    fake, asked = _fake_llm(hermes, monkeypatch), []
    cut = (PIECES[0].removesuffix("nd"), "nd was cold")

    def answer(_request):
        asked.append(1)
        return fake.Text(cut[len(asked) - 1], finish_reason="length") if len(asked) < 3 else \
            fake.ToolCall("policy_channel_history", {"limit": 5}, text=PIECES[1]) if len(asked) == 3 else fake.Text(PIECES[2])
    with fake.FakeLLMServer(answer, aux=lambda _request: fake.Text("title")) as srv:
        said, _prompt, _bodies = _asked(w, _home(w), srv)
    hermes.write_report("pieces-around-a-tool-call", {"said": said, "a word that was cut": _seam() or "nothing"})
    assert said == cut[0] + _seam() + cut[1] + "\n" + PIECES[2].strip(), said


@pytest.mark.parametrize("cut", ["a tool call in between", "a stream that broke"])
def test_an_answer_whose_second_piece_repeats_the_end_of_the_first_goes_out_as_hermes_joins_it(hermes, tmp_path, monkeypatch, cut):
    """Once where Hermes leaves the repeated text out, and else as the model wrote it. Red on 4.2.24 where it leaves it out: a note came
    instead of the answer."""
    from agent import turn_truncation
    from agent.conversation_loop import _join_truncated_parts

    w = _loaded(hermes, tmp_path, monkeypatch)
    _open_a_machine(w.root)
    monkeypatch.setattr("time.sleep", lambda seconds, _sleep=time.sleep: _sleep(min(seconds, 0.05)))         # before it asks again
    fake = _fake_llm(hermes, monkeypatch)
    first, again = START + "The wind blew over the dark hills and the river", "over the dark hills and the river, and far away."
    if cut == "a stream that broke":
        script, loose = [fake.DropMidStream(first + ", and", after_chars=len(first)), fake.Text(again)], True
    else:
        script = [fake.Text(first, finish_reason="length"), fake.ToolCall("policy_channel_history", {"limit": 5}, text=PIECES[1]),
                  fake.Text(again)]
        loose = hasattr(turn_truncation, "loosen_open_seam")                        # (47bea3ee9c, main after 1.1.2)
    with fake.FakeLLMServer(lambda _request: script.pop(0), aux=lambda _request: fake.Text("title")) as srv:
        said, _prompt, _bodies = _asked(w, _home(w), srv)
    joined = _join_truncated_parts([(first, loose), (again, False)])
    hermes.write_report(f"a-piece-that-repeats-{'broke' if loose else 'cut'}", {"said": said, "joined": joined, "how": cut})
    assert ("".join(joined.split()) == "".join((START + "The wind blew " + again).split())) == loose, joined
    assert said == joined, said


def test_from_how_many_characters_on_a_text_was_sent_again_is_one_number_for_hermes_and_the_plugin(hermes):
    """``hooks.REPEATS`` is a number of Hermes' own. What each leaves out is asked for every length around it, so that the number
    is held in both directions and by what it does; where Hermes has a name for it, that says the same."""
    from agent import conversation_loop
    from dsp.policy import hooks

    lengths, letters = range(1, 101), "".join(map(chr, range(0x4E00, 0x4E00 + 300)))              # no two alike: nothing else repeats
    left_out = {"hermes": [], "plugin": []}
    for length in lengths:
        again = letters[100:100 + length]
        first, second = letters[:100] + again, again + letters[200:]
        joined = {"hermes": conversation_loop._join_truncated_parts([(first, True), (second, False)]).replace("\n", ""),
                  "plugin": "".join(hooks._once([first, second]))}
        for who, text in joined.items():
            assert text in (first + second, first + letters[200:]), (who, length, text)
            if text != first + second:
                left_out[who].append(length)
    named = getattr(conversation_loop, "_MIN_CONTINUATION_OVERLAP", None)
    hermes.write_report("sent-again", {"hermes_from": min(left_out["hermes"], default=None), "hermes_names_it": named})
    assert left_out["hermes"] == left_out["plugin"] == list(range(hooks.REPEATS, 101)), left_out
    assert named in (hooks.REPEATS, None), named


def _until(there, seconds: float = 20.0) -> None:
    """Hermes tells of the end of a stream on a thread of its own."""
    end = time.monotonic() + seconds
    while not there() and time.monotonic() < end:
        time.sleep(0.01)


START = "It was a dark night and nobody was there to see it. A dog barked behind the mill. "
MEET = {                                              # the pieces of an answer, and what the member reads
    "code": (("```\ndef f(x):\n    if x:\n", "        return 1\n```\nDone."), "```\ndef f(x):\n    if x:\n        return 1\n```\nDone."),
    "code, cut behind its indentation": (("```\ndef f(x):\n    ", "return x\n```"), "```\ndef f(x):\n    return x\n```"),
    "code in three": (("```\nif x:\n", "    y = 1\n", "    return y\n```"), "```\nif x:\n    y = 1\n    return y\n```"),
    "a list": (("- a\n", "  - b\n- c"), "- a\n  - b\n- c"),
    "a list, tabs": (("- a\n", "\t- b"), "- a\n\t- b"),
    "a paragraph": (("One.\n\n", "Two."), "One.\n\nTwo."),
    "a new line on both sides": (("One.\n", "\n    Two."), "One.\n\n    Two."),
    "a new line in front": (("One.", "\n\nTwo."), "One.\n\nTwo."),
    "a space behind": (("The wind ", "blew."), "The wind blew."),
    "a space in front": (("The wind", " blew."), "The wind blew."),
    "a word": (("The wi", "nd blew."), ("The wi", "nd blew.")),               # one word, or two lines: _seam()
    "two spaces in one line": (("a |", "  b |"), "a |  b |"),
    "thoughts": (("<think>plan</think>- a\n", "<think>go on</think>\n  - b"), "- a\n\n  - b"),
    "a request that failed in between": (("```\nif x:\n    ", None, "return 1\n```"), "```\nif x:\n    return 1\n```"),
    "a request that failed and was sent again": (("```\nif x:\n    ", None, None, "return 1\n```"), "```\nif x:\n    return 1\n```"),
    "the same behind two pieces": (("```\nif x:\n", "    y = 1\n", None, None, "    return y\n```"), "```\nif x:\n    y = 1\n    return y\n```"),
    "nothing but white space in between": (("One.", "\n\n", "Two."), "One.\n\nTwo."),
    "the same, twice": (("- a", "\n", "  ", "- b"), "- a\n  - b"),
    "a thought over both": (("The wind\n<think>is it", " cold?</think>\n  blew."), "The wind\n\n  blew."),
}


def test_the_pieces_of_a_long_answer_meet_as_hermes_joins_them(hermes, tmp_path, monkeypatch):
    """Each line, space and indentation as the model wrote it, and where it wrote nothing in between what this Hermes puts there
    (:func:`_seam`). And Hermes tells for each request what its stream ended with, under the number it sent the request with."""
    from agent.agent_runtime_helpers import strip_think_blocks
    from agent.conversation_loop import _join_truncated_parts

    w = _loaded(hermes, tmp_path, monkeypatch)
    _open_a_machine(w.root)
    monkeypatch.setattr("time.sleep", lambda seconds, _sleep=time.sleep: _sleep(min(seconds, 0.05)))         # before it asks again
    fake, script, sent, ended = _fake_llm(hermes, monkeypatch), [], [], []
    with fake.FakeLLMServer(lambda _request: script.pop(0), aux=lambda _request: fake.Text("title")) as srv:
        said, told = {}, {}
        with _a_members_turns(w, _home(w), srv) as ask:
            w.member_manager._hooks["pre_api_request"].append(lambda *, turn_id, api_call_count, **_: sent.append((turn_id, api_call_count)))
            w.member_manager._hooks["on_stream_end"].append(lambda *, turn_id, iteration, final_text, finished, **_: ended.append(
                (turn_id, iteration, final_text, finished)))
            for name, (pieces, _reads) in MEET.items():
                first, *more = (START + pieces[0], *pieces[1:])
                script[:] = [*(fake.Text(piece, finish_reason="length") if piece else fake.Error(500, "down") for piece in (first, *more[:-1])),
                             fake.Text(more[-1])]
                sent.clear(), ended.clear()
                said[name] = ask(name)
                _until(lambda: sum(end[3] for end in ended) == len([first, *filter(None, more)]))
                told[name] = list(sent), list(ended)
    seam = _seam()
    hermes.write_report("pieces-meet", {"said": said, "told": told, "a word that was cut": seam or "nothing"})
    for name, (pieces, _reads) in MEET.items():
        (requests, ends), wrote = told[name], [START + pieces[0], *filter(None, pieces[1:])]
        assert [end[1:3] for end in ends if end[3]] == list(enumerate(wrote, start=1)), (name, told[name])
        assert all(end[2] == "" for end in ends if not end[3]) and any(not end[3] for end in ends) is (None in pieces), (name, told[name])
        assert {end[:2] for end in ends} == set(requests) and requests == sorted(requests), (name, told[name])
    joined = {name: strip_think_blocks(None, _join_truncated_parts([(START + pieces[0], False), *((piece, False) for piece in pieces[1:] if piece)]))
              for name, (pieces, _reads) in MEET.items()}
    reads = {name: START + (text if isinstance(text, str) else seam.join(text)) for name, (_pieces, text) in MEET.items()}
    assert [name for name, (_pieces, text) in MEET.items() if not isinstance(text, str)] == ["a word"]      # every other is fixed
    assert joined == reads
    assert said == reads, json.dumps({name: said[name].removeprefix(START) for name in MEET if said[name] != reads[name]})


def test_what_a_stream_ends_with_is_the_text_hermes_goes_on_with_for_each_kind_of_answer_that_can_be_cut_off(hermes):
    from types import SimpleNamespace as Said

    from agent.bedrock_adapter import normalize_converse_response
    from agent.chat_completion_helpers import _stream_final_text
    from agent.transports import get_transport
    from agent.turn_truncation import _CONTINUABLE_MODES

    text = "  if x:\n    "
    kinds = {"chat_completions": Said(choices=[Said(message=Said(content=text, tool_calls=None), finish_reason="length")], usage=None),
             "anthropic_messages": Said(content=[Said(type="text", text=text)], stop_reason="max_tokens", usage=None),
             "bedrock_converse": normalize_converse_response({"output": {"message": {"role": "assistant", "content": [{"text": text}]}},
                                                              "stopReason": "max_tokens", "usage": {}}),
             "codex_responses": Said(status="incomplete", incomplete_details=None, output=[Said(
                 type="message", role="assistant", status="incomplete", content=[Said(type="output_text", text=text)])])}
    assert set(kinds) == set(_CONTINUABLE_MODES)
    said = {kind: (_stream_final_text(answer), get_transport(kind).normalize_response(answer).content) for kind, answer in kinds.items()}
    assert said == {**dict.fromkeys(kinds, (text, text)), "codex_responses": ("", text.strip())}, said     # (it goes on without the ends)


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


def test_the_plugin_listens_for_the_end_of_a_stream_in_member_profiles_only_and_asks_hermes_for_no_call(hermes, tmp_path, monkeypatch):
    w = _loaded(hermes, tmp_path, monkeypatch)
    assert w.member_manager._hooks["on_stream_end"] and not w.root_manager._hooks.get("on_stream_end")
    for manager in (w.member_manager, w.root_manager):
        assert not manager._middleware.get("llm_execution") and not manager._hooks.get("on_stream_start") \
            and not manager._hooks.get("on_stream_delta")
