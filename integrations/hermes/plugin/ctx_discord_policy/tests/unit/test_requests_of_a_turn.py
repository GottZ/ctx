"""What is remembered of the requests of a member's turn, and which answer they can be (``dsp.policy.hooks._Requests``)."""

from __future__ import annotations

import gc
import random
import re

import pytest
from fakes import gave_rule
from unit.test_hooks import world  # noqa: F401
from unit.test_machines import _came_back, _open, _request, _sent, members  # noqa: F401
from unit.test_second_memory import chain

from dsp.policy import hooks
from dsp.turn import homes

_CLOSED = re.compile(r"<(think|tool_call)>.*?</\1>", re.DOTALL)
_OPEN = re.compile(r"(?:^|\n)[ \t]*<think>.*$|</?(?:think|tool_call)>", re.DOTALL)


def _visible(text: str) -> str:
    """A stand-in for Hermes' cleaning (``hermes_api.visible_text``), with what makes the pieces of a text and the whole differ."""
    return _OPEN.sub("", _CLOSED.sub("", text))


@pytest.fixture
def requests(monkeypatch):
    monkeypatch.setattr(hooks.hermes_api, "visible_text", _visible)
    return hooks._Requests()


CLEANERS = (hooks._as_it_is, hooks._without_thoughts, _visible)
PARTS = ("hello ", "there", ".", "\n", " ", "<think>", "</think>", "<tool_call>", "</tool_call>", "a < b", "x", "<thought>",
         "</thought>")


def _turn(requests, rng, turn_id: str):
    """One turn as Hermes makes it: texts that were cut off, which the next request shows, texts that came back whole beside a tool
    call (or a tool call without one), and the last one. ``(those since the last whole one, those Hermes joins to the answer)``."""
    texts, pieces, whole = [], [], False
    for number in reversed(range(rng.randint(1, 7))):
        text = "".join(rng.choices(PARTS, k=rng.randint(1, 7)))
        requests.went_out(turn_id, str(number), True)
        cut_off = number and rng.random() < 0.5
        if cut_off:
            if rng.random() < 0.7:                                          # (else nobody told what the model wrote)
                requests.wrote(turn_id, str(number), text)
            requests.came_back(turn_id, _visible(text).strip() if requests._turns[turn_id].wrote else text)
            pieces.append(text)
        elif number and rng.random() < 0.3:
            requests.came_back(turn_id, "", str(number))
            continue
        else:
            requests.came_back(turn_id, text, str(number))
            pieces += [] if number else [text]
        texts, whole = [*([] if whole else texts), text], not cut_off
    return texts, pieces


def test_which_answer_a_turn_can_have_is_what_the_rule_says(requests):
    rng, found = random.Random(421), {True: 0, False: 0}
    for number in range(6000):
        texts, pieces = _turn(requests, rng, f"t{number}")
        some = texts[rng.randrange(len(texts)):]
        whole = hooks._joined(pieces)
        for answer in (_visible(whole), "".join(map(_visible, some)), "".join(some), _visible("".join(some)), whole + "box-1",
                       "".join(map(hooks._without_thoughts, some)), "".join(rng.choices(PARTS, k=3))):
            said = requests.gave(f"t{number}", answer)
            assert (said is not None) == gave_rule.gave(texts, pieces, answer, CLEANERS), (texts, pieces, answer)
            assert said is None or said.split() and "".join(said.split()) == "".join(answer.split()), (said, answer)
            assert said == requests.gave(f"t{number}", "\u2003".join(answer)), (said, answer)      # (its white space says nothing)
            found[said is not None] += 1
        assert requests.gave(f"t{number}", _visible(whole)) == (_visible(whole).strip() or None), (texts, pieces)   # Hermes' goes out
    assert min(found.values()) > 3000, found


def test_a_text_beside_a_tool_call_between_the_pieces_of_an_answer_does_not_hold_it_back(requests):
    for number, (text, cut_off) in enumerate((("It was a <think>da", True), ("I look it up.", False), ("rk</think>stormy", True),
                                              ("night.", False))):
        requests.went_out("t", str(number), True)
        requests.came_back("t", text, None if cut_off else str(number))
    assert requests.gave("t", "It was a \nstormy\nnight.") and requests.gave("t", "night.")
    assert not requests.gave("t", "It was a \nstormy") and not requests.gave("t", "stormy night. box-1")
    requests.went_out("t", "4", True)
    assert not requests.gave("t", "night.")                                 # (nothing came back for the last one)


def test_where_nothing_comes_behind_the_pieces_they_are_the_answer(requests):
    for number, (text, cut_off) in enumerate((("I look it up.", False), ("A <think>da", True), ("rk</think>night.", True), ("", False))):
        requests.went_out("t", str(number), True)
        requests.came_back("t", text, None if cut_off else str(number))
    assert requests.gave("t", "A night.") and not requests.gave("t", "A night. I look it up.")


@pytest.mark.parametrize("cut_off", [True, False])
@pytest.mark.parametrize("answer", ["another text", "x" * 3])
def test_the_work_grows_with_the_texts_of_the_turn_and_not_with_their_square(requests, monkeypatch, cut_off, answer):
    """Counted, not timed: how many characters the cleaning was given for an answer that is none of them."""
    given = []
    monkeypatch.setattr(hooks.hermes_api, "visible_text", lambda text: given.append(len(text)) or _visible(text))
    for number in range(300):
        requests.went_out("t", str(number), True)
        requests.came_back("t", "<think>a b c</think> x", None if cut_off else str(number))
    assert bool(requests.gave("t", answer)) is (cut_off and answer == "xxx")
    assert sum(given) <= 3 * 300 * len("<think>a b c</think> x")


def test_turns_that_fell_out_of_what_is_remembered_get_no_answer_and_leave_nothing(monkeypatch):
    monkeypatch.setattr(hooks, "CHECKED_KEEP", 3)
    requests = hooks._Requests()
    for number in (0, 1, 2, 0, 3, 4):                                       # (the first one asks again in between)
        requests.went_out(f"t{number}", "1", True)
        requests.came_back(f"t{number}", f"text {number}", "1")
        assert len(requests._turns) <= 3
    assert list(requests._turns) == ["t0", "t3", "t4"]
    assert [requests.gave(f"t{number}", f"text {number}") for number in range(5)] == ["text 0", None, None, "text 3", "text 4"]
    requests.came_back("t1", "text 1", "1")                                 # a text that comes late brings no turn back
    assert "t1" not in requests._turns and not requests.gave("t1", "text 1")


@pytest.mark.parametrize("cut_off", [True, False])
def test_the_texts_of_a_turn_are_one_answer_only_as_pieces_of_one(requests, cut_off):
    for number, text in enumerate(("I look.", "Once more.", "Here it is.")):
        requests.went_out("t", str(number), True)
        requests.came_back("t", text, None if cut_off and number < 2 else str(number))
    assert requests.gave("t", "Here it is.") == "Here it is."
    assert requests.gave("t", "Once more. Here it is.") == ("Once more.\nHere it is." if cut_off else None)
    assert requests.gave("t", "I look. Once more. Here it is.") == ("I look.\nOnce more.\nHere it is." if cut_off else None)


def _cut_off(requests, number: int, wrote: str, shown: str | None = None):
    requests.went_out("t", str(number), True)
    requests.wrote("t", str(number), wrote)
    requests.came_back("t", _visible(wrote).strip() if shown is None else shown)


@pytest.mark.parametrize("pieces, reads", [
    (("if x:\n", "    return 1"), "if x:\n    return 1"), (("if x:\n    ", "return 1"), "if x:\n    return 1"),
    (("if x:\n", "    y = 1\n", "\treturn y"), "if x:\n    y = 1\n\treturn y"), (("One.\n\n", "Two."), "One.\n\nTwo."),
    (("The wind ", "blew."), "The wind blew."), (("The wind", " blew."), "The wind blew."), (("The wi", "nd blew."), "The wi\nnd blew."),
    (("One.", "  ", "Two."), "One.  Two."), (("A\n<think>is", " it</think>\n  B"), "A\n\n  B")])
def test_the_pieces_of_an_answer_meet_with_the_white_space_the_model_wrote(requests, pieces, reads):
    for number, piece in enumerate(pieces[:-1]):
        _cut_off(requests, number, piece)
    requests.went_out("t", "9", True)
    requests.came_back("t", pieces[-1], "9")
    for answer in (reads, " ".join(reads.split()), "\u2003".join("".join(reads.split()))):
        assert requests.gave("t", answer) == reads, answer                  # (the white space of the answer says nothing)
    assert requests.gave("t", "7" + reads) is None


def test_what_the_model_wrote_counts_for_its_request_and_only_where_the_next_one_shows_it(requests):
    _cut_off(requests, 0, "the key is abc \n", shown="the key is ***")     # Hermes shows it in another way: that is what counts
    requests.went_out("t", "1", True)
    requests.wrote("t", "0", "late\n\n")                                   # of a request that is over
    requests.came_back("t", "late")
    requests.went_out("t", "2", True)
    requests.wrote("t", "2", "failed\n\n")
    requests.went_out("t", "3", True)                                       # asked again, and nobody says what came back
    requests.came_back("t", "failed")
    requests.wrote("t", "3", "x\n")
    requests.wrote("t9", "3", "x\n")                                       # and of no turn at all
    requests.went_out("t", "4", True)
    requests.wrote("t", "4", " whole \n")
    requests.came_back("t", "whole", "4")                                   # a text that came back whole is there as it is
    assert requests.gave("t", "the key is *** late failed whole") == "the key is ***\nlate\nfailed\nwhole"
    assert not requests.gave("t", "the key is abc late failed whole") and "t9" not in requests._turns


def test_what_the_model_wrote_is_kept_only_while_it_can_count(requests):
    requests.went_out("t", "0", True)
    requests.wrote("t", "0", "One.\n")
    assert requests._turns["t"].wrote == ("One.", "One.\n")
    requests.came_back("t", "One.\n", "0")
    assert requests._turns["t"].wrote is None
    requests.went_out("t", "1", False)                                      # a turn that gets no answer: one the plugin leaves alone
    requests.wrote("t", "1", "Two.\n")
    assert requests._turns["t"].wrote is None


def test_a_request_that_failed_between_two_pieces_brings_no_text_of_its_own(requests):
    """The next request shows the piece before it once more, or an answer of an earlier turn."""
    requests.went_out("t", "0", True)
    requests.wrote("t", "0", "")
    requests.came_back("t", "an earlier answer")
    _cut_off(requests, 1, "if x:\n")
    for number in (2, 3):
        _cut_off(requests, number, "", shown="if x:")
    _cut_off(requests, 4, "  ", shown="if x:")                              # (nothing but white space: that counts)
    requests.went_out("t", "5", True)
    requests.came_back("t", "  return 1", "5")
    assert requests.gave("t", "if x: return 1") == "if x:\n    return 1"
    assert not requests.gave("t", "an earlier answer if x: return 1") and not requests.gave("t", "if x: if x: return 1")


def test_an_answer_is_compared_with_its_case(requests):
    _cut_off(requests, 0, "I look ")
    requests.went_out("t", "1", True)
    requests.came_back("t", "once more.", "1")
    assert requests.gave("t", "I look once more.") == "I look once more." and requests.gave("t", "once more.") == "once more."
    for other in ("i look once more.", "I LOOK ONCE MORE.", "Once more.", "ONCE MORE."):
        assert requests.gave("t", other) is None, other


def _answered(inst, response, monkeypatch, *, number=1, turn_id="t1", request=None):
    """A request on its way through the middleware around it: what Hermes gets for it."""
    monkeypatch.setattr(hooks.hermes_api, "response_text", lambda response, api_mode: response[api_mode])
    return chain(lambda **asked: hooks.make_llm_execution(inst)(**{
        **asked, "turn_id": turn_id, "api_request_id": f"{turn_id}:api:{number}", "api_mode": "chat"}), request, response if callable(response) else lambda _asked: response)


class Down(Exception):
    pass


def _down(_asked):
    raise Down


SHOWN = [{"role": "assistant", "content": "if x:"}, {"role": "user", "content": "go on"}]


@pytest.mark.parametrize("text, reads", [("if x:\n    ", "if x:\n    return 1"), ([{"type": "text", "text": "if x:\n    "}], "if x:\n    return 1"),
                                         (None, "if x:\nreturn 1")], ids=["text", "parts", "nobody_can_say"])
def test_a_member_reads_the_white_space_at_which_an_answer_was_cut_off(world, members, monkeypatch, text, reads):  # noqa: F811
    _open(world.root)
    _request(members)
    response = {"chat": text}
    assert _answered(members, response, monkeypatch) is response
    _request(members, number=2, rows=SHOWN)
    with pytest.raises(Down):
        _answered(members, _down, monkeypatch, number=2)                    # it is asked again
    _request(members, number=3, rows=SHOWN)
    _came_back(members, "return 1", number=3)
    assert _sent(members, "if x: return 1") == reads


def test_a_request_goes_out_and_comes_back_whatever_becomes_of_the_note(world, members, monkeypatch):  # noqa: F811
    noted = []
    monkeypatch.setattr(hooks._REQUESTS, "wrote", lambda *note: noted.append(note) or 1 / 0)
    response = {"chat": "text"}
    assert _answered(members, response, monkeypatch) is response and not noted           # nothing a member is not told: nothing noted
    _open(world.root)
    assert _answered(members, response, monkeypatch) is response
    assert noted == [("t1", "t1:api:1", ""), ("t1", "t1:api:1", "text")]
    with pytest.raises(Down):
        _answered(members, _down, monkeypatch)


def test_nothing_of_a_request_stays_behind_when_it_is_over(world, members, monkeypatch):  # noqa: F811
    class Request(dict):
        pass

    def left():
        return sum(type(thing) is Request for thing in gc.get_objects())
    _open(world.root)
    gc.collect()
    gc.disable()
    try:
        before = left()
        for number in range(5):
            _answered(members, {"chat": "text"}, monkeypatch, number=number, request=Request(messages=[]))
        assert left() == before
    finally:
        gc.enable()


INTERRUPTED = "Operation interrupted: waiting for model response (12.3s elapsed)."          # the contract suite asks Hermes
ENDS = "Operation interrupted: waiting for model response (0.0s elapsed)."


def _a_machine(world, monkeypatch):  # noqa: F811
    _open(world.root)


def _a_home_channel(world, monkeypatch):  # noqa: F811
    monkeypatch.setattr(homes, "_KNOWN", [homes.Home("telegram", "491700000001", "Owners phone")])


def _nothing(world, monkeypatch):  # noqa: F811
    pass


@pytest.mark.parametrize("there_is", [_a_machine, _a_home_channel, _nothing])
@pytest.mark.parametrize("seconds", ["12.3", "0.0", "12345678901.0"])
def test_an_interrupted_turn_ends_with_one_fixed_text(world, members, monkeypatch, there_is, seconds):  # noqa: F811
    there_is(world, monkeypatch)
    _request(members)
    assert _sent(members, INTERRUPTED.replace("12.3", seconds)) == ENDS


@pytest.mark.parametrize("there_is", [_a_machine, _a_home_channel])
def test_no_other_text_is_that_of_an_interrupted_turn(world, members, monkeypatch, there_is):  # noqa: F811
    there_is(world, monkeypatch)
    _request(members)
    for other in (INTERRUPTED + " box-1", "box-1 " + INTERRUPTED, INTERRUPTED + "\n", INTERRUPTED.replace("12.3", "box-1"),
                  INTERRUPTED.replace("12.3", "\u0661\u0662.\u0663"), "Operation interrupted: handling API error (x: box-1).",
                  "Operation interrupted: retrying API call after error (retry 1/3)."):
        assert _sent(members, other) == hooks.ANSWER_WITHHELD, other


CAME_BACK = "One.\n\n```\n  a  b\n```\nTwo\tthree."


@pytest.mark.parametrize("there_is", [_a_machine, _a_home_channel])
def test_an_answer_goes_out_with_the_white_space_it_came_back_with(world, members, monkeypatch, there_is):  # noqa: F811
    there_is(world, monkeypatch)
    _request(members)
    _came_back(members, CAME_BACK + "\n")
    assert hooks.make_transform_llm_output(members)(response_text=CAME_BACK, platform="discord", turn_id="t1") is None
    for other in (" ".join(CAME_BACK.split()), "\u2003".join(CAME_BACK.split()), CAME_BACK.replace("\n", "\n\n"), f"\n{CAME_BACK}  "):
        assert _sent(members, other) == CAME_BACK, other
    for none in (" ", "\n\u2003\n"):
        assert _sent(members, none) == hooks.ANSWER_WITHHELD


def test_an_interrupted_turn_nobody_checked_ends_as_any_such_turn(world, members):  # noqa: F811
    assert _sent(members, INTERRUPTED, turn_id="t3") == hooks.TURN_REFUSED
