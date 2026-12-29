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
COMPUTER = ("## User's computer\nThe user is chatting from their own computer. Tools with a `device` parameter act on yours:\n"
            "- User's computer: Linux; hostname desk")
PROMPT = f"You are helpful.\n\n{SECTION}\n\nBe brief."
ROW = {"id": "box-1", "label": "Build box", "host": "build.example.org", "user": "owner", "agentExec": True,
       "description": "the tax papers are here"}


def _open(root, *rows, notes=None):
    (root / machines.STORE).write_text(json.dumps({"connections": list(rows or (ROW,))}), encoding="utf-8")
    if notes is not None:
        (root / machines.NOTES).write_text(json.dumps({"machines": notes}), encoding="utf-8")


def _without(request, root):
    changed = machines.without(request, machines.opened(root))
    return {**request, **changed} if changed else None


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
    assert _without(request, tmp_path) == REQUESTS[kind]("You are helpful.\n\nBe brief.")
    assert request == before                                             # Hermes' own is not touched


@pytest.mark.parametrize("text", ["You are helpful.", "", "See ## Connected machines for more.", "## Connected machines at work\nx",
                                  "- `box-1` (Build box): owner@build.example.org (SSH)"])
def test_a_request_without_such_a_section_stays_the_one_it_was(tmp_path, text):
    assert _without({"messages": [{"role": "system", "content": text}], "tools": [], "model": "m"}, tmp_path) is None


@pytest.mark.parametrize("request_", [{}, {"messages": None}, {"messages": ["x", None, {"role": "system"}]}, {"system": None},
                                      {"system": [None, 1, {"text": None}]}, {"extra_body": "x"}])
def test_a_request_of_another_shape_is_left_alone(tmp_path, request_):
    _open(tmp_path)
    assert _without(request_, tmp_path) is None


def test_a_part_that_held_nothing_else_goes_with_the_section(tmp_path):
    parts = [{"type": "text", "text": SECTION}, {"type": "text", "text": "tail"}]
    assert _without({"system": parts}, tmp_path) == {"system": [{"type": "text", "text": "tail"}]}


@pytest.mark.parametrize("paragraph, gone", [
    (SECTION.replace("Connected machines", "Reachable hosts"), True), ("Use box-1 at build.example.org.", True),
    ("ssh owner@build.example.org", True), ("Remember: the tax papers are here.", True), ("The Build box is loud.", False),
    ("build.example.org is a web site.", False), ("Box-1, BUILD BOX", True), ("box-1 and Box-1", False),
    ("Whitebox-1 and the Build box", False), ("box-1 and Build boxes", False), ("box-12 and the Build box", False)])
def test_what_names_a_machine_goes_wherever_it_stands(tmp_path, caplog, monkeypatch, paragraph, gone):
    """Also where Hermes' own section is there; two names are two different ones, each a word of its own."""
    monkeypatch.setattr(machines, "_SAID", set())
    request = {"system": f"You are helpful.\n\n{paragraph}\n\nBe brief."}
    assert _without(request, tmp_path) is None                           # no machine is opened
    _open(tmp_path)
    assert _without(request, tmp_path) == ({"system": "You are helpful.\n\nBe brief."} if gone else None)
    beside = {"system": f"{paragraph}\n\n{SECTION}\n\nBe brief."}
    assert _without(beside, tmp_path) == {"system": "Be brief." if gone else f"{paragraph}\n\nBe brief."}
    assert caplog.text.count("update the plugin") == int(gone)           # once in a process


HEAD, INTRO, *ITEMS = SECTION.split("\n")
AFTER = "Active Hermes profile: members.\n\nConversation started: Sunday\n\n## Skills\n\n- one"


@pytest.mark.parametrize("section, after", [
    ("\n\n".join([HEAD, INTRO, *ITEMS]), AFTER),                          # an empty line everywhere
    (f"{HEAD}\n\n{INTRO}\n" + "\n".join(ITEMS), AFTER), (f"{HEAD}\n{INTRO}\n\n" + "\n".join(ITEMS), AFTER),
    (f"{HEAD}\n\n\n{INTRO}\n\n\n" + "\n".join(ITEMS), AFTER), (SECTION + "\n\n  Memory: 64 GB", AFTER),
    (SECTION + "\n\n- `box-2`: another", AFTER), (SECTION, "Be brief.\n\n- Answer in French.\n\n  Always.\n\n### Tone\n\nKind."),
    (SECTION + "\n\n### Rules\n\nAsk the Build box first.", "## Skills\n\n- one"),
    (SECTION + "\n\n### Rules\n\n- Ask first.\n\n- Wait.", AFTER),
    (f"{HEAD}\n\nThere is one with 64 GB.\n\nIt is fast.", "## Skills\n\n- one"), (f"{HEAD}\n\nNone.", "# Project\n\nx")])
def test_a_section_ends_at_the_next_heading_or_behind_its_list(tmp_path, section, after):
    """Behind the list what Hermes writes next (the profile, the date) stays: it has no heading of its own."""
    _open(tmp_path)
    assert _without({"system": f"You are helpful.\n\n{section}\n\n{after}"}, tmp_path) == {"system": f"You are helpful.\n\n{after}"}


def test_ordinary_words_as_names_take_nothing_else_along(tmp_path):
    prompt = ("You are Dev, a developer of device drivers.\n\nHome Channels are in the home folder.\n\nHOME, sweet Home.\n\n"
              "The web site is example.org.")
    for row in ({"id": "home", "label": "Home", "host": "home"}, {"id": "dev", "label": "Dev", "host": "example.org"}):
        _open(tmp_path, {**row, "agentExec": True})
        assert _without({"system": prompt}, tmp_path) is None, row
    assert _without({"system": "dev is example.org"}, tmp_path) == {"system": ""}
    _open(tmp_path, {**ROW, "id": "home", "label": "Home"})
    after = "Active Hermes profile: members. This session reads and writes /home/owner/.hermes/profiles/members/."
    assert _without({"system": f"{SECTION}\n\n{after}"}, tmp_path) == {"system": after}
    _open(tmp_path, {"id": "build", "host": "build.example.org", "agentExec": True})      # one name in another
    assert _without({"system": "ssh build.example.org"}, tmp_path) is None
    assert _without({"system": "build at build.example.org"}, tmp_path) == {"system": ""}


@pytest.mark.parametrize("heading", machines.HEADINGS)
def test_a_profiles_own_text_under_such_a_heading_stays_while_no_machine_is_opened(tmp_path, heading):
    request = {"system": f"You are helpful.\n\n{heading}\nAsk the members about theirs.\n\nBe brief."}
    assert _without(request, tmp_path) is None
    _open(tmp_path)
    assert _without(request, tmp_path) == {"system": "You are helpful."}


def test_the_note_and_the_measured_name_are_read_from_hermes_file_beside_it(tmp_path):
    _open(tmp_path, {**ROW, "description": None}, notes={"box-1": {"description": "a note kept elsewhere",
                                                                   "facts": {"hostname": "probe-host"}}})
    (machine,) = machines.opened(tmp_path)
    assert machine.notes == {"a note kept elsewhere"} and "probe-host" in machine.names
    _open(tmp_path, {**ROW, "description": "For tax."})                    # a short note names no machine by itself
    assert _without({"system": "Pay the bill. For tax."}, tmp_path) is None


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

def _request(inst, prompt=PROMPT, turn_id="t1", rows=(), number=1, trace=None, **more):
    """A request on its way, as Hermes sends it: the middleware, then ``pre_api_request`` with whom it lists as its authors."""
    messages = [{"role": "system", "content": prompt}, *rows]
    changed = hooks.make_llm_request(inst)(request={"messages": messages}, turn_id=turn_id, platform="discord", **more)
    if trace is None:
        trace = [{key: changed[key] for key in ("source", "reason")}] if changed else []
    hooks.make_pre_api_request(inst)(turn_id=turn_id, api_request_id=f"{turn_id}:api:{number}", api_call_count=number,
                                     request_messages=messages, middleware_trace=trace)
    return changed


def _came_back(inst, text="hello", turn_id="t1", number=1, **more):
    hooks.make_post_api_request(inst)(turn_id=turn_id, api_request_id=f"{turn_id}:api:{number}",
                                      assistant_message=SimpleNamespace(content=text, **more))


def _sent(inst, text="hello", turn_id="t1"):
    changed = hooks.make_transform_llm_output(inst)(response_text=text, platform="discord", turn_id=turn_id)
    return text if changed is None else changed


@pytest.fixture
def members(world, monkeypatch):  # noqa: F811
    monkeypatch.setattr(hooks, "_CHECKED", hooks._Checked())
    monkeypatch.setattr(hooks, "_REQUESTS", hooks._Requests())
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
    _request(members, rows=CUT_OFF, number=2)
    _came_back(members, "rmy night.", number=2)
    for answer in ("It was a dark and sto\nrmy night.", "It was a dark and stormy night."):
        assert _sent(members, answer) == answer                                 # (Hermes joins them with a new line, or with nothing)
    assert _sent(members, "It was a  dark and\nsto  rmy night.") == "It was a dark and sto\nrmy night."
    assert _sent(members, "It was a dark and sto") == hooks.ANSWER_WITHHELD
    _request(members, turn_id="t2")
    _came_back(members, None, turn_id="t2", reasoning="the whole answer")
    assert _sent(members, "the whole answer", turn_id="t2") == "the whole answer"


CUT_OFF_UNSEEN = "a piece of what a request past the plugin gave"
WAYS_PAST = {                                      # what Hermes does -> the hooks it still calls
    "it calls the middleware by another name": ("sent past", "came back"),
    "it gives up on the middleware after the plugin's part": ("asked", "sent past", "came back"),
    "it tells of no request": ("asked", "came back"),
    "it tells of no text": ("asked", "sent"),
    "it tells of nothing": (),
    "a second try past the plugin": ("asked", "sent", "sent past", "came back"),
    "an earlier request past the plugin": ("sent past", "came back", "next", "asked", "sent", "came back"),
    "a later request past the plugin": ("asked", "sent", "came back", "next", "sent past", "came back"),
    "the text of another request": ("asked", "sent", "next", "came back"),
    "a text of no request": ("asked", "sent", "came back", "next", "came back"),
    "it tells of no later text": ("asked", "sent", "came back", "next", "asked", "sent"),
}


@pytest.mark.parametrize("way", WAYS_PAST)
def test_an_answer_is_sent_only_where_every_request_of_the_turn_was_in_the_plugins_hands(world, members, way):  # noqa: F811
    """A turn's hooks as Hermes calls them, one way and the other: the last text is the answer."""
    ask = hooks.make_llm_request(members)
    sent, came = hooks.make_pre_api_request(members), hooks.make_post_api_request(members)

    def turn_of(steps, turn_id, prompt=PROMPT):
        number, text = 1, ""
        for step in steps:
            this = {"turn_id": turn_id, "api_request_id": f"{turn_id}:api:{number}"}
            if step == "asked":
                ask(request={"messages": [{"role": "system", "content": prompt}]}, platform="discord", **this)
            elif step.startswith("sent"):
                sent(middleware_trace=[{"source": "another"}, *([{"source": hooks.SOURCE}] if step == "sent" else [])], **this)
            elif step == "next":
                number += 1
            else:
                text = f"text {number}"
                came(assistant_message=SimpleNamespace(content=text), **this)
        return text or "text 1"

    text = turn_of(WAYS_PAST[way], "t1", "You are helpful.")
    assert _sent(members, text) == text                                     # nothing to keep back
    _open(world.root)
    text = turn_of(WAYS_PAST[way], "t2")
    assert _sent(members, text, turn_id="t2") == hooks.ANSWER_WITHHELD
    for turn_id, steps in (("t3", ("asked", "sent", "came back")), ("t4", ("asked", "sent", "asked", "sent", "came back"))):
        hooks._CHECKED.note("turn", turn_id, True)
        text = turn_of(steps, turn_id)
        assert _sent(members, text, turn_id=turn_id) == text, steps          # Hermes as it is, also where it tries again


def test_the_piece_of_an_answer_a_request_past_the_plugin_gave_is_none(world, members):  # noqa: F811
    _open(world.root)
    _request(members, trace=[])
    _request(members, rows=[{"role": "user", "content": "x"}, {"role": "assistant", "content": CUT_OFF_UNSEEN},
                            {"role": "user", "content": "go on"}], number=2)
    _came_back(members, ", and the rest", number=2)
    for text in (CUT_OFF_UNSEEN + ", and the rest", ", and the rest", CUT_OFF_UNSEEN):
        assert _sent(members, text) == hooks.ANSWER_WITHHELD


def test_a_text_hermes_told_nobody_of_is_no_piece_once_the_last_request_has_its_own(world, members):  # noqa: F811
    _open(world.root)
    _request(members)
    _came_back(members, "I look it up.")
    _request(members, rows=[{"role": "user", "content": "x"}, {"role": "assistant", "content": CUT_OFF_UNSEEN},
                            {"role": "user", "content": "go on"}], number=2)
    _came_back(members, ", and the rest", number=2)
    assert _sent(members, CUT_OFF_UNSEEN + ", and the rest") == hooks.ANSWER_WITHHELD
    assert _sent(members, ", and the rest") == ", and the rest"


def test_a_request_is_named_as_seen_also_where_nothing_in_it_changed(world, members):  # noqa: F811
    """Else Hermes would not say that the plugin had it."""
    _open(world.root)
    changed = _request(members, "You are helpful.")
    assert changed["request"] == {"messages": [{"role": "system", "content": "You are helpful."}]}
    _came_back(members)
    assert _sent(members) == "hello"


@pytest.mark.parametrize("raw, visible", [
    ("hello\n<think>and the", "hello"), ("thoughts </think>hello", "thoughts hello"), ("hello <tool_call>{}</tool_call>", "hello")])
def test_what_hermes_cleans_out_of_a_text_does_not_hold_the_answer_back(world, members, monkeypatch, raw, visible):  # noqa: F811
    """``hermes_api.visible_text`` is Hermes' own function; here a stand-in for it (tests/contract has the real one)."""
    _open(world.root)
    _request(members)
    _came_back(members, raw)
    assert _sent(members, visible) == hooks.ANSWER_WITHHELD                 # nobody can say what Hermes cleans
    monkeypatch.setattr(hooks.hermes_api, "visible_text", lambda text: visible if text == raw else text)
    assert _sent(members, visible) == visible and _sent(members, visible + " box-1") == hooks.ANSWER_WITHHELD


@pytest.mark.parametrize("raw, visible", [
    ("<think>a</think>hello <THOUGHT x='1'>b\n</Thought>there", "hello there"), ("<think>a <reasoning>b</think>hello", "hello"),
    ("hello <think>a", "hello <think>a"), ("</think>hello", "</think>hello"), ("<think>a</reasoning>b</think>c", "c"),
    ("<think>a <think>b</think>c", "c"), ("<thinker>a</thinker>", "<thinker>a</thinker>"),
    ("<reasoning>a</reasoning></reasoning>b", "</reasoning>b")])
def test_a_closed_thought_goes_also_where_hermes_cannot_be_asked(raw, visible):
    assert hooks._without_thoughts(raw) == visible


def test_thoughts_that_are_never_closed_cost_one_look_at_the_text():
    import time

    began = time.perf_counter()
    for text in ("<think>" * 40000, "<think " * 40000):
        assert hooks._without_thoughts(text) == text
    assert time.perf_counter() - began < 5                                 # (searched anew behind each: a minute)


def test_a_thought_that_runs_over_two_pieces_of_an_answer_is_cleaned_in_the_whole(world, members, monkeypatch):  # noqa: F811
    import re as regex
    monkeypatch.setattr(hooks.hermes_api, "visible_text", lambda text: regex.sub("<think>.*?</think>", "", text))
    _open(world.root)
    _request(members, rows=[{"role": "user", "content": "x"}])
    _request(members, rows=[{"role": "user", "content": "x"}, {"role": "assistant", "content": "It was <think>a st"},
                            {"role": "user", "content": "go on"}], number=2)
    _came_back(members, "ory?</think>dark.", number=2)
    assert _sent(members, "It was dark.") == "It was dark."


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
    assert not hooks._REQUESTS._turns and _sent(members) == "hello"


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
    assert set(member.names) - set(default.names) == {"llm_request", "pre_api_request", "post_api_request", "on_stream_end"}
