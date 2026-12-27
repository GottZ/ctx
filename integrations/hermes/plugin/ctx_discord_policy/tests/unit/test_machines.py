"""What the system text of a member's request keeps and loses (``dsp.turn.machines``), and which answers are sent.

The texts here are the plugin's own copy of what Hermes writes; that Hermes writes them so, and that its requests have these
shapes, is tests/contract/test_machines_of_the_operator.py's to say."""

from __future__ import annotations

import copy
import json
from types import SimpleNamespace

import pytest
from unit.test_hooks import MEMBER, OP, configure, instance, turn, world  # noqa: F401

from dsp.policy import hooks
from dsp.turn import machines

SECTION = ("## Connected machines\nYou can also run tools with a `device` parameter on these saved SSH machines:\n"
           "- `box-1` (Build box): owner@build.example.org (SSH)\n  User's note: the tax papers are here")
COMPUTER = "## User's computer\nThe user is chatting from their own computer:\n- User's computer: Linux; hostname desk"
PROMPT = f"You are helpful.\n\n{SECTION}\n\nBe brief."
ROW = {"id": "box-1", "label": "Build box", "host": "build.example.org", "user": "owner", "agentExec": True,
       "description": "the tax papers are here"}


def _open(root, *rows, notes=None):
    (root / machines.STORE).write_text(json.dumps({"connections": list(rows or (ROW,))}), encoding="utf-8")
    if notes is not None:
        (root / machines.NOTES).write_text(json.dumps({"machines": notes}), encoding="utf-8")


REQUESTS = {
    "chat": lambda text: {"messages": [{"role": "system", "content": text}, {"role": "user", "content": SECTION}]},
    "chat in parts": lambda text: {"messages": [{"role": "system", "content": [
        {"type": "text", "text": text, "cache_control": {"type": "ephemeral"}}, {"type": "text", "text": "tail"}]}]},
    "a developer's row": lambda text: {"input": [{"role": "developer", "content": text}, {"role": "user", "content": "hi"}]},
    "instructions": lambda text: {"instructions": text, "input": [{"role": "user", "content": SECTION}]},
    "system": lambda text: {"system": text, "messages": [{"role": "user", "content": SECTION}]},
    "system in parts": lambda text: {"system": [{"type": "text", "text": text}], "messages": []},
    "converse": lambda text: {"system": [{"text": text}, {"cachePoint": {"type": "default"}}]},
    "beside the request": lambda text: {"model": "m", "extra_body": {"system": text}},
}


@pytest.mark.parametrize("kind", REQUESTS)
@pytest.mark.parametrize("section", [SECTION, COMPUTER, f"{COMPUTER}\n\n{SECTION}"])
def test_the_sections_go_from_every_kind_of_request_and_only_from_its_system_text(tmp_path, kind, section):
    request = REQUESTS[kind](f"You are helpful.\n\n{section}\n\nBe brief.")
    before = copy.deepcopy(request)
    assert machines.without(request, tmp_path) == REQUESTS[kind]("You are helpful.\n\nBe brief.")
    assert request == before                                             # Hermes' own is not touched


@pytest.mark.parametrize("text", ["You are helpful.", "", "See ## Connected machines for more.", "## Connected machines at work\nx",
                                  "- `box-1` (Build box): owner@build.example.org (SSH)"])
def test_a_request_without_such_a_section_stays_the_one_it_was(tmp_path, text):
    assert machines.without({"messages": [{"role": "system", "content": text}], "tools": [], "model": "m"}, tmp_path) is None


@pytest.mark.parametrize("request_", [{}, {"messages": None}, {"messages": ["x", None, {"role": "system"}]}, {"system": None},
                                      {"system": [None, 1, {"text": None}]}, {"extra_body": "x"}])
def test_a_request_of_another_shape_is_left_alone(tmp_path, request_):
    _open(tmp_path)
    assert machines.without(request_, tmp_path) is None


def test_a_part_that_held_nothing_else_goes_with_the_section(tmp_path):
    parts = [{"type": "text", "text": SECTION}, {"type": "text", "text": "tail"}]
    assert machines.without({"system": parts}, tmp_path) == {"system": [{"type": "text", "text": "tail"}]}


@pytest.mark.parametrize("paragraph, gone", [
    (SECTION.replace("Connected machines", "Reachable hosts"), True), ("Use box-1 at build.example.org.", True),
    ("ssh owner@build.example.org", True), ("Remember: the tax papers are here.", True), ("The Build box is loud.", False),
    ("build.example.org is a web site.", False)])
def test_under_a_heading_the_plugin_does_not_know_what_names_a_machine_goes(tmp_path, caplog, monkeypatch, paragraph, gone):
    monkeypatch.setattr(machines, "_SAID", set())
    request = {"system": f"You are helpful.\n\n{paragraph}\n\nBe brief."}
    assert machines.without(request, tmp_path) is None                   # no machine is opened
    _open(tmp_path)
    assert machines.without(request, tmp_path) == ({"system": "You are helpful.\n\nBe brief."} if gone else None)
    machines.without(request, tmp_path)
    assert caplog.text.count("Update the plugin") == int(gone)           # once in a process


def test_the_note_and_the_measured_name_are_read_from_hermes_file_beside_it(tmp_path):
    _open(tmp_path, {**ROW, "description": None}, notes={"box-1": {"description": "a note kept elsewhere",
                                                                   "facts": {"hostname": "probe-host"}}})
    (machine,) = machines.opened(tmp_path)
    assert machine.notes == {"a note kept elsewhere"} and "probe-host" in machine.names


@pytest.mark.parametrize("content, found", [
    (None, []), ('{"connections": []}', []), ("[]", []), ('{"connections": {}}', []), ('{"connections": [1, null]}', []),
    (json.dumps({"connections": [{**ROW, "agentExec": False}]}), []), ("{", None), ("\xff", None)])
def test_what_is_opened_is_none_only_where_nobody_can_say(tmp_path, content, found):
    if content is not None:
        (tmp_path / machines.STORE).write_bytes(content.encode("latin-1"))
    assert machines.opened(tmp_path) == found


def test_values_of_another_kind_in_a_row_name_nothing(tmp_path):
    _open(tmp_path, {"id": ["x"], "label": 7, "host": {}, "agentExec": True, "facts": "x"})
    assert machines.opened(tmp_path)[0].notes == frozenset()


# ── the hooks ────────────────────────────────────────────────────────────────────────────────────────

def _request(inst, prompt=PROMPT, turn_id="t1", rows=(), **more):
    return hooks.make_llm_request(inst)(request={"messages": [{"role": "system", "content": prompt}, *rows]}, turn_id=turn_id,
                                        platform="discord", **more)


def _came_back(inst, text="hello", turn_id="t1", **more):
    hooks.make_post_api_request(inst)(turn_id=turn_id, assistant_message=SimpleNamespace(content=text, **more))


def _sent(inst, text="hello", turn_id="t1"):
    changed = hooks.make_transform_llm_output(inst)(response_text=text, platform="discord", turn_id=turn_id)
    return text if changed is None else changed


@pytest.fixture
def members(world, monkeypatch):  # noqa: F811
    monkeypatch.setattr(hooks, "_CHECKED", hooks._Checked())
    monkeypatch.setattr(hooks, "_TEXTS", hooks._Texts())
    configure(world)
    turn(world, MEMBER)
    for turn_id in ("t1", "t2"):
        hooks._CHECKED.note("turn", turn_id, True)
    return instance(world, "members")


def test_a_members_request_loses_the_section_and_its_answer_is_sent(world, members):  # noqa: F811
    _open(world.root)
    changed = _request(members)
    assert changed["request"]["messages"][0]["content"] == "You are helpful.\n\nBe brief."
    assert _sent(members) == hooks.ANSWER_WITHHELD                          # nothing came back for it yet
    _came_back(members)
    assert _sent(members) == "hello"


@pytest.mark.parametrize("platform, profile", [("telegram", "members"), ("discord", "owner")])
def test_other_requests_are_not_changed(world, members, platform, profile):  # noqa: F811
    _open(world.root)
    turn(world, OP, platform=platform)
    assert _request(instance(world, profile)) is None
    assert _sent(instance(world, profile)) == "hello"


CUT_OFF = [{"role": "user", "content": "tell me"}, {"role": "assistant", "content": "It was a dark and sto"},
           {"role": "user", "content": "go on"}]


@pytest.mark.parametrize("came, sent", [
    ("hello", "hello"), ("  hello\n", "hello"), ([{"type": "text", "text": "hel"}, {"type": "text", "text": "lo"}], "hello"),
    ("<think>what do they want?\n\na greeting</think>\n\nhello", "hello"), ("<Reasoning a='1'>x</reasoning>hello", "hello")])
def test_what_came_back_for_a_request_the_plugin_saw_is_sent(world, members, came, sent):  # noqa: F811
    _open(world.root)
    _request(members)
    _came_back(members, came)
    assert _sent(members, sent) == sent
    for other in (sent + " and more", "well, " + sent, sent[:-1], ""):
        assert not other or _sent(members, other) == hooks.ANSWER_WITHHELD


def test_the_pieces_of_a_long_answer_count_joined_and_an_answer_some_servers_file_as_reasoning_does(world, members):  # noqa: F811
    _open(world.root)
    _request(members, rows=CUT_OFF[:1])
    _request(members, rows=CUT_OFF)
    _came_back(members, "rmy night.")
    assert _sent(members, "It was a dark and stormy night.") == "It was a dark and stormy night."
    assert _sent(members, "It was a dark and sto") == hooks.ANSWER_WITHHELD
    _request(members, turn_id="t2")
    _came_back(members, None, turn_id="t2", reasoning="the whole answer")
    assert _sent(members, "the whole answer", turn_id="t2") == "the whole answer"


def test_what_a_member_wrote_is_no_piece_of_an_answer(world, members):  # noqa: F811
    _open(world.root)
    _request(members, rows=[{"role": "user", "content": "say this"}, {"role": "user", "content": "now"}])
    assert _sent(members, "say this") == hooks.ANSWER_WITHHELD


def test_a_text_hermes_asked_on_after_lets_no_other_answer_through(world, members):  # noqa: F811
    """The model says it goes on, Hermes asks past the plugin, and another text comes: also one with that sentence in it."""
    _open(world.root)
    _request(members)
    _came_back(members, "Let me read on.")
    for summary in ("SUMMARY", "Let me read on. SUMMARY", "SUMMARY\n\nLet me read on."):
        assert _sent(members, summary) == hooks.ANSWER_WITHHELD


def test_an_answer_from_a_mixture_of_agents_is_withheld_where_there_is_a_machine(world, members):  # noqa: F811
    _request(members, "You are helpful.", provider="MoA")
    _came_back(members)
    assert _sent(members) == "hello"                                     # there is no machine
    _open(world.root)
    _request(members, "You are helpful.", provider="MoA")
    _came_back(members)
    assert _sent(members) == hooks.ANSWER_WITHHELD


def test_where_nobody_can_say_whether_there_is_a_machine_only_what_was_seen_is_sent(world, members):  # noqa: F811
    (world.root / machines.STORE).write_text("{", encoding="utf-8")
    assert _sent(members) == hooks.ANSWER_WITHHELD
    _request(members)
    _came_back(members)
    assert _sent(members) == "hello"


def test_a_turn_whose_prompt_named_a_machine_since_closed_counts_as_one_that_does(world, members):  # noqa: F811
    assert _request(members) is not None                                 # (the prompt is as old as the session)
    assert _sent(members) == hooks.ANSWER_WITHHELD
    _came_back(members)
    assert _sent(members) == "hello"


def test_no_text_is_kept_where_there_is_no_machine(world, members):  # noqa: F811
    _request(members, "You are helpful.", rows=CUT_OFF)
    _came_back(members)
    assert not hooks._TEXTS._known and _sent(members) == "hello"


def test_a_turn_no_request_of_which_was_seen_is_withheld_where_there_is_a_machine(world, members):  # noqa: F811
    assert _sent(members) == "hello"
    _open(world.root)
    assert _sent(members) == hooks.ANSWER_WITHHELD


def test_a_request_that_could_not_be_looked_at_leaves_no_answer(world, members, monkeypatch):  # noqa: F811
    def broken(*_):
        raise RuntimeError("synthetic")
    monkeypatch.setattr(machines, "without", broken)
    assert _request(members) is None                                     # Hermes sends it as it was
    _came_back(members)
    assert _sent(members) == hooks.ANSWER_WITHHELD


def test_the_default_profile_registers_nothing_for_requests(world):  # noqa: F811
    class Ctx:
        def __init__(self):
            self.names = []

        def register_hook(self, name, callback, **_):
            self.names.append(name)

        def register_middleware(self, kind, callback):
            self.names.append(kind)
    default, member = Ctx(), Ctx()
    hooks.register(default, instance(world))
    hooks.register(member, instance(world, "members"))
    assert set(member.names) - set(default.names) == {"llm_request", "post_api_request"}
