"""What is remembered of the requests of a member's turn, and which answer they can be (``dsp.policy.hooks._Requests``)."""

from __future__ import annotations

import random
import re

import pytest
from fakes import gave_rule
from unit.test_hooks import world  # noqa: F401
from unit.test_machines import _came_back, _open, _request, _sent, members  # noqa: F401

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
    call (or a tool call without one), and the last one. ``(those since the last whole one, those Hermes joins to the answer)``, each
    text as the model wrote it and as the plugin was shown it. What a stream ended with is told before the next request goes out,
    after it, when the turn is over, or never."""
    texts, pieces, whole, later = [], [], False, []
    for number in reversed(range(rng.randint(1, 7))):
        text = "".join(rng.choices(PARTS, k=rng.randint(1, 7)))
        requests.went_out(turn_id, str(number), True, number, "the text before")
        for late in [late for late in later if rng.random() < 0.5]:
            requests.wrote(*late)
            later.remove(late)
        cut_off, shown = number and rng.random() < 0.5, text
        if cut_off:
            if rng.random() < 0.7:                                          # (else nobody told what the model wrote)
                shown = _visible(text).strip()
                if rng.random() < 0.5:
                    requests.wrote(turn_id, number, text)
                else:
                    later.append((turn_id, number, text))
            requests.came_back(turn_id, shown)
            pieces.append((text, shown))
        elif number and rng.random() < 0.3:
            requests.came_back(turn_id, "", str(number))
            continue
        else:
            requests.came_back(turn_id, text, str(number))
            pieces += [] if number else [(text, text)]
        texts, whole = [*([] if whole else texts), (text, shown)], not cut_off
    for late in later:
        requests.wrote(*late)
    return texts, pieces


def test_which_answer_a_turn_can_have_is_what_the_rule_says(requests):
    """By the texts as the model wrote them, or as the plugin was shown them. The white space of the answer says one thing: where two
    pieces meet without any, whether Hermes put a new line between them."""
    rng, found, bare = random.Random(421), {True: 0, False: 0}, 0
    for number in range(6000):
        told = _turn(requests, rng, f"t{number}")
        texts, pieces = ([text for text, _shown in some] for some in told)
        shown = [[shown for _text, shown in some if shown] for some in told]
        some = texts[rng.randrange(len(texts)):]
        whole, *plain = hooks._joined(pieces)
        for answer in (_visible(whole), *map(_visible, plain), "".join(map(_visible, some)), "".join(some), _visible("".join(some)), whole + "box-1",
                       "".join(map(hooks._without_thoughts, some)), "".join(rng.choices(PARTS, k=3))):
            said = requests.gave(f"t{number}", answer)
            assert (said is not None) == any(gave_rule.gave(*these, answer, CLEANERS) for these in ((texts, pieces), shown)), \
                (told, answer)
            assert said is None or said.split() and "".join(said.split()) == "".join(answer.split()), (said, answer)
            spread = requests.gave(f"t{number}", "\u2003".join(answer))      # (white space everywhere: a new line where they meet)
            if said != spread:
                assert said.replace("\n", "") == spread.replace("\n", "") and said.count("\n") < spread.count("\n"), (said, spread)
                bare += 1
            found[said is not None] += 1
        for text in (whole, *plain):                                                      # Hermes' goes out as it is
            assert requests.gave(f"t{number}", _visible(text)) == (_visible(text).strip() or None), (texts, pieces)
    assert min(found.values()) > 3000 and bare > 300, (found, bare)


@pytest.mark.parametrize("seams", [("\n", "\n"), ("", ""), ("\n", ""), ("", "\n")], ids=repr)
@pytest.mark.parametrize("beside_a_tool", [False, True])
def test_two_pieces_without_white_space_meet_as_in_the_answer(requests, seams, beside_a_tool):
    """With a new line, or as one word, each place for itself (Hermes main 0120fc2c4f and 47bea3ee9c: some with one, some without). Nothing
    else of the answer's white space goes out, and no other text. Red on 4.2.24: a new line at every place."""
    pieces = ("The  wi", "nd blew ha", "rd. \n It rained.")
    for number, piece in enumerate(pieces[:-1]):
        _cut_off(requests, number, piece)
    if beside_a_tool:
        requests.went_out("t", "8", True)
        requests.came_back("t", "I look it up.", "8")
    requests.went_out("t", "9", True)
    requests.came_back("t", pieces[-1], "9")
    reads = pieces[0] + seams[0] + pieces[1] + seams[1] + pieces[2]
    assert requests.gave("t", reads) == reads
    assert requests.gave("t", reads.replace("  ", "\u2003").replace(" \n ", "\n\n")) == reads
    assert requests.gave("t", "".join(reads.split())) == "".join(pieces)
    assert requests.gave("t", "\u2003".join("".join(reads.split()))) == "\n".join(pieces)
    assert requests.gave("t", reads + "x") is None


TOLD = "It was a dark night and nobody was there to look."                # more than Hermes takes for a text sent again


@pytest.mark.parametrize("told", [True, False])
@pytest.mark.parametrize("seam", ["\n", ""], ids=repr)
@pytest.mark.parametrize("again", [TOLD[-32:], TOLD, TOLD[-31:]], ids=["32", "all", "31"])
def test_what_a_piece_repeats_of_the_text_in_front_of_it_may_be_left_out(requests, again, seam, told):
    """Hermes leaves it out where the model did not go on at the place it was cut off, from 32 characters on; the answer says whether
    it did. Red on 4.2.24: such an answer was held back."""
    requests.went_out("t", "0", True, 0)
    if told:                                                                     # what the stream ended with; none that broke
        requests.wrote("t", 0, TOLD)
    requests.came_back("t", TOLD)
    requests.went_out("t", "9", True)
    requests.came_back("t", again + "A dog  barked.", "9")
    both, once = TOLD + seam + again + "A dog  barked.", TOLD + seam + "A dog  barked."
    assert requests.gave("t", both) == both
    assert requests.gave("t", once) == (once if len(again) >= 32 else None)
    assert requests.gave("t", TOLD + again[1:] + "A dog barked.") is None and requests.gave("t", once[1:]) is None


def test_a_text_said_twice_stays_twice_where_hermes_keeps_both_also_behind_a_thought_over_two_pieces(requests):
    for number, piece in enumerate(("A <think>da", "rk</think>" + TOLD)):
        _cut_off(requests, number, piece)
    requests.went_out("t", "9", True)
    requests.came_back("t", TOLD + " A dog barked.", "9")
    for reads in (f"A {TOLD}\n{TOLD} A dog barked.", f"A {TOLD} A dog barked."):
        assert requests.gave("t", reads) == reads


@pytest.mark.parametrize("repeats", [1, 2, 4])
def test_what_is_left_out_is_the_most_a_piece_repeats_of_the_text_in_front_of_it(monkeypatch, repeats):
    """Beside the rule written down plainly, for texts that repeat themselves."""
    monkeypatch.setattr(hooks, "REPEATS", repeats)
    rng, left_out = random.Random(964), 0
    for _ in range(3000):
        pieces, before = ["".join(rng.choices("aab", k=rng.randint(0, 9))) for _ in range(rng.randint(1, 4))], ""
        for piece, kept in zip(pieces, hooks._once(pieces), strict=True):
            most = max((n for n in range(repeats, len(piece) + 1) if before.endswith(piece[:n])), default=0)
            assert kept == piece[most:], (pieces, before)
            before, left_out = before + kept, left_out + most
    assert left_out > 1000


def test_the_look_for_a_repeated_text_reads_each_piece_once():
    """Counted, not timed: the characters looked at, for texts that nearly repeat everywhere."""
    looked = []

    class Text(str):
        def __eq__(self, other):
            looked.append(1)
            return str.__eq__(self, other)

        def __ne__(self, other):
            return not self == other

        __hash__ = str.__hash__

    class Piece(str):
        def __getitem__(self, at):
            return Piece(str.__getitem__(self, at))

        def __iter__(self):
            return map(Text, str.__iter__(self))

        def __add__(self, other):
            return Piece(str.__add__(self, other))

        def __radd__(self, other):
            return Piece(other + str(self))

    counted = []
    for size in (400, 1600):
        looked.clear()
        assert [len(piece) for piece in hooks._once([Piece(("a" * 33 + "b") * size), Piece("a" * 33 * size)])] == [34 * size, 33 * size]
        counted.append(len(looked))
    assert counted[1] <= 4.2 * counted[0] and counted[0] <= 6 * 34 * 400, counted


@pytest.mark.parametrize("seam, reads", [("\n", "The wi"), ("", "The wind blew.")], ids=repr)
def test_an_opening_tag_where_two_pieces_meet_is_read_as_in_the_answer(requests, seam, reads):
    """One that begins a line and is never closed hides what follows it, and one in a line does not."""
    _cut_off(requests, 0, "The wi")
    requests.went_out("t", "9", True)
    requests.came_back("t", "<think>nd blew.", "9")
    assert _visible(f"The wi{seam}<think>nd blew.") == reads and requests.gave("t", reads) == reads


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


def _cut_off(requests, number: int, wrote: str, shown: str | None = None, after: str = ""):
    requests.went_out("t", str(number), True, number, after)
    requests.wrote("t", number, wrote)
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
        assert requests.gave("t", answer) == reads, answer                  # (compared without white space)
    assert requests.gave("t", "7" + reads) is None


@pytest.mark.parametrize("wrote", ["One.\n\nOr", "One.\n\n(cut", "", "One.\n\n<b>", "one.\n\n"])
@pytest.mark.parametrize("shown", ["One.", "One.\n\nOr so", "***"])
def test_a_text_that_is_not_the_one_the_next_request_shows_does_not_count(requests, wrote, shown):
    """Neither one that begins with it or that it begins with, nor nothing where the next request shows a new one."""
    _cut_off(requests, 0, wrote, shown=shown)
    requests.went_out("t", "1", True, 1)
    requests.came_back("t", "Two.", "1")
    assert requests.gave("t", f"{shown} Two.") == f"{shown}\nTwo."
    assert requests.gave("t", "One. Or Two.") is None and (not wrote or requests.gave("t", f"{wrote} Two.") is None)


@pytest.mark.parametrize("turn_id, number", [("t9", 0), ("t", 1), ("t", None), ("t", "0"), ("", 0), (None, None), ("t0", 0)])
def test_what_the_model_wrote_counts_for_its_own_request_only(requests, turn_id, number):
    for other in ("t0", "t"):
        requests.went_out(other, "0", True, 0)
        requests.came_back(other, "One.")
    requests.wrote(turn_id, number, "One.\n\n")
    requests.went_out("t", "2", True, 2)
    requests.came_back("t", "Two.", "2")
    assert requests.gave("t", "One. Two.") == "One.\nTwo." and "t9" not in requests._turns
    requests.wrote("t", 0, "One.\n\n")
    assert requests.gave("t", "One. Two.") == "One.\n\nTwo."


def test_what_the_model_wrote_is_kept_only_while_it_can_count(requests):
    requests.went_out("t", "0", True, 0)
    requests.wrote("t", 0, "One.\n")
    assert requests._turns["t"].waiting.wrote == ["One.\n"]
    requests.came_back("t", "One.\n", "0")                                 # it came back whole: it is there as it came
    requests.wrote("t", 0, "One.\n")
    (whole,) = requests._turns["t"].texts
    assert not whole.wrote and not requests._turns["t"].sent
    requests.went_out("t", "1", False, 1)                                   # a turn that gets no answer: one the plugin leaves alone
    requests.wrote("t", 1, "Two.\n")
    requests.wrote("t", 0, "One.\n")
    assert not requests._turns["t"].sent and not requests._turns["t"].waiting.wrote and not whole.wrote


def test_a_request_that_failed_between_two_pieces_brings_no_text_of_its_own(requests):
    """The next request shows the piece before it once more, or an answer of an earlier turn."""
    _cut_off(requests, 0, "", shown="an earlier answer", after="an earlier answer")
    _cut_off(requests, 1, "if x:\n", after="an earlier answer")
    for number in (2, 3):
        _cut_off(requests, number, "", shown="if x:", after="if x:")
    _cut_off(requests, 4, " ", shown="if x:", after="if x:")                # (nothing but white space: that counts)
    _cut_off(requests, 6, " ", shown="[words of Hermes']", after="if x:")
    requests.went_out("t", "5", True, 5, "if x:")
    requests.came_back("t", "  return 1", "5")
    assert requests.gave("t", "if x: return 1") == "if x:\n    return 1"
    assert not requests.gave("t", "an earlier answer if x: return 1")


@pytest.mark.parametrize("wrote", [[], [""], ["", "thrown away"], ["thrown away", ""], ["thrown away\n"]], ids=repr)
def test_a_request_behind_which_the_next_shows_the_same_text_brings_none(requests, wrote):
    """Whatever its streams ended with, and also where a provider does not stream."""
    for number, text in enumerate(("One.\n\n", "Two.\n  ")):
        _cut_off(requests, number, text, after="" if not number else "One.")
    requests.went_out("t", "2", True, 2, "Two.")
    for text in wrote:
        requests.wrote("t", 2, text)
    requests.came_back("t", "Two.")
    requests.went_out("t", "3", True, 3, "Two.")
    requests.came_back("t", "Three.", "3")
    assert requests.gave("t", "One. Two. Three.") == "One.\n\nTwo.\n  Three."
    assert requests.gave("t", "One. Two. thrown away Three.") is None


@pytest.mark.parametrize("wrote", [["\n\n"], ["", "\n\n"], ["\n\n", ""], ["<b>", "\n\n"]], ids=repr)
@pytest.mark.parametrize("shown", ["One.", "", "[words of Hermes']"])
def test_a_piece_of_which_nothing_is_to_be_seen_counts_as_it_is(requests, wrote, shown):
    """Whatever the next request shows in its place, and whatever else was told under its number."""
    _cut_off(requests, 0, "One.")
    requests.went_out("t", "1", True, 1, "One.")
    for text in wrote:
        requests.wrote("t", 1, text)
    requests.came_back("t", shown)
    requests.went_out("t", "2", True, 2, shown)
    requests.came_back("t", "Two.", "2")
    assert requests.gave("t", "One. Two.") == "One.\n\nTwo."


def test_a_piece_of_white_space_that_is_shown_as_it_is_counts(requests):
    for number, text in enumerate(("One.", " \n  ")):
        requests.went_out("t", str(number), True, number)
        requests.came_back("t", text)
    requests.went_out("t", "2", True, 2)
    requests.came_back("t", "Two.", "2")
    assert requests.gave("t", "One. Two.") == "One. \n  Two."


def test_a_request_asked_twice_brings_the_text_of_the_second_time(requests):
    """Hermes counts both as one call of the turn: the first one failed, and nothing or a part of a text was there."""
    _cut_off(requests, 0, "One.\n\n")
    _cut_off(requests, 1, "", shown="One.", after="One.")
    _cut_off(requests, 1, "Two. \n    ", after="One.")
    requests.went_out("t", "2", True, 2, "Two.")
    requests.came_back("t", "Three.", "2")
    assert requests.gave("t", "One. Two. Three.") == "One.\n\nTwo. \n    Three."


def test_a_text_that_was_there_when_its_stream_failed_counts_as_it_is_shown(requests):
    _cut_off(requests, 0, "One.\n\n")
    _cut_off(requests, 1, "", shown="Two", after="One.")
    _cut_off(requests, 2, "", shown="Two", after="Two")                     # nothing new, or the same once more: nobody can say
    requests.went_out("t", "3", True, 3, "Two")
    requests.came_back("t", "three.", "3")
    assert requests.gave("t", "One. Two three.") == "One.\n\nTwo\nthree."
    assert requests.gave("t", "One. Two Two three.") == "One.\nTwo\nTwo\nthree."


def test_an_answer_is_compared_with_its_case(requests):
    _cut_off(requests, 0, "I look ")
    requests.went_out("t", "1", True)
    requests.came_back("t", "once more.", "1")
    assert requests.gave("t", "I look once more.") == "I look once more." and requests.gave("t", "once more.") == "once more."
    for other in ("i look once more.", "I LOOK ONCE MORE.", "Once more.", "ONCE MORE."):
        assert requests.gave("t", other) is None, other


SHOWN = [{"role": "assistant", "content": "if x:"}, {"role": "user", "content": "go on"}]


@pytest.mark.parametrize("texts, reads", [(["if x:\n    "], "if x:\n    return 1"), ([[{"type": "text", "text": "if x:\n    "}]], "if x:\n    return 1"),
                                          (["", "if x:\n    "], "if x:\n    return 1"), ([], "if x:\nreturn 1"), ([None], "if x:\nreturn 1")],
                         ids=["text", "parts", "asked_twice", "does_not_stream", "no_text"])
@pytest.mark.parametrize("late", [False, True])
def test_a_member_reads_the_white_space_at_which_an_answer_was_cut_off(world, members, texts, reads, late):  # noqa: F811
    def told(texts, number):
        for text in texts:
            hooks.on_stream_end(turn_id="t1", iteration=number, final_text=text, finished=bool(text), session_id="s")
    _open(world.root)
    _request(members)
    _ = late or told(texts, 1)
    _request(members, number=2, rows=SHOWN)                                  # this one fails, and is asked again
    _ = late or told([""] if texts else [], 2)
    _request(members, number=3, rows=SHOWN)
    _came_back(members, "return 1", number=3)
    if late:                                                                 # both come when the turn is nearly over
        told(texts, 1)
        told([""] if texts else [], 2)
    assert _sent(members, "if x: return 1") == reads


def test_the_end_of_a_stream_nobody_waits_for_leaves_nothing(world, members):  # noqa: F811
    _request(members, "You are helpful.")                                    # nothing a member is not told: nothing is remembered
    hooks.on_stream_end(turn_id="t1", iteration=1, final_text="text")
    hooks.on_stream_end()
    assert not hooks._REQUESTS._turns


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
