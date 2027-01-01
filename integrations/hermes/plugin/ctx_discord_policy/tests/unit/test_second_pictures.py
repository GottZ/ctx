"""What becomes of a picture the model does not take (``dsp.second.pictures``), of what failed turns leave behind
(``dsp.second.leftovers``), and what the relay does for both. Hermes is stood in for by :class:`Hermes`, which asks the plugin at
the places it does; with a real one: ``tests/second_hermes/test_refused_pictures.py``."""

from __future__ import annotations

import base64
import contextlib
import copy
import json
import logging
import os
import struct
import sys
import threading
import time
from types import ModuleType, SimpleNamespace

import pytest
from unit.test_second_brings import ANN, BEN, facts, marked, second  # noqa: F401  (fixtures)
from unit.test_second_hermes import running, said, world  # noqa: F401  (fixtures)

from dsp.broker.turns import REFUSALS
from dsp.second import attachments, history_tool, leftovers, memory, pictures, profiles, relay, smaller

posix = pytest.mark.skipif(os.name != "posix", reason="links as POSIX has them")


def chunk(kind, data):
    return len(data).to_bytes(4, "big") + kind + data + b"crc!"


def png(*sizes, colours=2, more=b""):
    return b"\x89PNG\r\n\x1a\n" + b"".join(chunk(b"IHDR", struct.pack(">IIBBBBB", *size, 8, colours, 0, 0, 0)) for size in sizes) + chunk(
        b"tEXt", b"IDAT" + more) + chunk(b"IDAT", b"") + chunk(b"IEND", b"")


A, B, C = ("data:image/png;base64," + base64.b64encode(png((9, 9), more=letter * 215)).decode() for letter in (b"A", b"B", b"C"))


class Refused(Exception):
    def __init__(self, status_code=None):
        super().__init__(f"HTTP {status_code}")
        self.status_code = status_code


class Downstream(Exception):
    """What Hermes makes of an exception on its way through a middleware."""


def good(text="fine", **more):
    return SimpleNamespace(choices=[SimpleNamespace(finish_reason="stop", message=SimpleNamespace(content=text)), ], **more)


def user(text, *urls):
    return {"role": "user", "content": [{"type": "text", "text": text},
                                        *({"type": "image_url", "image_url": {"url": url}} for url in urls)] if urls else text}


def urls(request):
    return [part["image_url"]["url"] for message in request["messages"] if isinstance(message["content"], list)
            for part in message["content"] if part["type"] == "image_url"]


def words(request):
    return json.dumps(request["messages"])


class Hermes:
    """One conversation in Hermes, as far as the plugin has to do with it: ``conversation_loop`` and what it calls."""

    def __init__(self, home, provider, said=None):
        self.home, self.provider, self.said, self.model = home, provider, dict(said or {}), "m"
        self.gives_up, self.waits, self.shrinks = 3, lambda: None, False
        self.history, self.number = [], 0
        self.restart()

    def restart(self):
        self.plugin = pictures.Pictures(self.home, lambda: self.said)
        self.plugin.apart.there = True                  # a Hermes that the plugin knows

    def ask(self, *message, calls=1, ends=True):
        """What the member reads; None where it fails for good, and then ``self.dumped`` is the request Hermes writes down."""
        self.number, self.sent, self.dumped = self.number + 1, [], None
        self.said["pictures"] = len(message) - 1
        if self.history and self.history[-1]["role"] == "user":         # that one got no answer: Hermes makes one of them
            parts = [m["content"] if isinstance(m["content"], list) else [{"type": "text", "text": m["content"]}]
                     for m in (self.history.pop(), user(*message))]
            self.history.append({"role": "user", "content": parts[0] + parts[1]})
        else:
            self.history.append(user(*message))
        turn = {"turn_id": f"t{self.number}", "session_id": "s", "provider": "p", "base_url": "u", "model": self.model}
        for call in range(calls):
            answer = self._call(turn, call)
            if answer is None:
                return None
        self.history.append({"role": "assistant", "content": "fine"})
        text = self.plugin.answer(response_text="fine", turn_id=turn["turn_id"]) or "fine"
        if ends:
            self.plugin.end(turn_id=turn["turn_id"])
        return text

    def _call(self, turn, call):
        messages, failures, tried = copy.deepcopy(self.history), 0, not self.shrinks
        while True:
            request = {"messages": copy.deepcopy(messages)}
            changed = self.plugin.request(request=request, api_call_count=call, **turn)
            request = changed["request"] if changed else request
            self.sent.append(request)

            def next_call(asked):
                try:
                    return self.provider(asked)
                except Refused as exc:
                    raise Downstream() from exc
            try:
                return self.plugin.execution(request=request, next_call=next_call, api_call_count=call, **turn)
            except Downstream as exc:
                error = exc.__cause__
            verdict = self.plugin.classify(error=error, status_code=error.status_code)
            if verdict == {"reason": "image_corrupt"} and any(isinstance(m["content"], list) for m in messages):
                for message in messages:
                    if isinstance(message["content"], list):
                        message["content"] = [part for part in message["content"] if part["type"] == "text"]
                continue
            if verdict is None and not tried:           # once for each request, as Hermes does it
                tried = True
                if self.plugin.smaller(messages, max_dimension=8000):
                    continue
            failures += 1
            self.waits()
            if failures == self.gives_up or error.status_code and error.status_code < 500 and error.status_code not in (408, 429):
                self.dumped = request
                return None


def refusing(*bad, status=400):
    def provider(request):
        if [url for url in urls(request) if not bad or url in bad]:
            raise Refused(status)
        return good()
    return provider


# ── a picture that is refused ────────────────────────────────────────────────────────────────────────

@pytest.mark.parametrize("status", [400, 401, 402, 403, 404, 413, 415, 422])
def test_a_refused_picture_costs_one_answer_nothing_and_no_other_anything(tmp_path, status):
    hermes = Hermes(tmp_path, refusing(status=status))
    answer = hermes.ask("look", A)
    assert answer == f"fine\n\n{pictures.told(1)}" and urls(hermes.sent[-1]) == []
    assert pictures.WITHOUT in words(hermes.sent[-1]) and "look" in words(hermes.sent[-1])
    assert len(hermes.sent) == 2
    for number in range(3):
        assert hermes.ask(f"text {number}") == "fine" and len(hermes.sent) == 1 and urls(hermes.sent[0]) == []
        assert words(hermes.sent[0]).count(pictures.OUT) == 1 and "look" in words(hermes.sent[0])


@pytest.mark.parametrize("status", [500, 503, 529, 429, 408, None])
def test_trouble_that_may_pass_takes_out_none_for_good(tmp_path, status):
    """An outage of a few seconds can look the same. So this answer is without it, and the next message has it again. Where that
    goes on, it is left out of more and more answers: such a picture costs a request now and then, and no longer each time."""
    hermes = Hermes(tmp_path, refusing(status=status))
    assert hermes.ask("look", A) == f"fine\n\n{pictures.for_now(1)}"
    assert [len(urls(request)) for request in hermes.sent] == [1, 1, 1, 0]                  # as often as Hermes would try
    tried = []
    for number in range(1, 16):
        answer = hermes.ask(f"text {number}")
        if urls(hermes.sent[0]):
            tried.append(number)
            assert answer == f"fine\n\n{pictures.for_now(1, number)}" and [len(urls(r)) for r in hermes.sent] == [1, 0]
        else:
            assert answer == "fine" and len(hermes.sent) == 1 and pictures.OUT in words(hermes.sent[0])
    assert tried == [1, 3, 7, 15]
    hermes.provider = lambda request: good()
    for number in range(15):
        hermes.ask("text")
    assert hermes.ask("text") == "fine" and urls(hermes.sent[0]) == [A] and "left out" not in words(hermes.sent[0])
    hermes.provider = refusing(status=status)                           # months later: it begins anew
    assert hermes.ask("text").endswith(pictures.for_now(1))


@pytest.mark.parametrize("status", [429, 503])
def test_an_outage_never_takes_out_what_was_taken_before(tmp_path, status):
    hermes = Hermes(tmp_path, lambda request: good())
    hermes.ask("look", A)
    hermes.provider = refusing(status=status)
    assert hermes.ask("and at this", B).endswith(pictures.for_now(2))
    for _ in range(9):                          # it says so each time, and asks no more than once
        assert pictures.for_now(1) in hermes.ask("text") and A in urls(hermes.sent[0]) and urls(hermes.sent[1]) == []
        assert len(hermes.sent) == 2
    hermes.provider = lambda request: good()
    hermes.ask("text")
    assert len(hermes.sent) == 1 and A in urls(hermes.sent[0])


def test_after_an_outage_everything_is_there_again(tmp_path):
    hermes = Hermes(tmp_path, lambda request: good())
    hermes.ask("look", A)
    hermes.provider = refusing(status=503)
    assert hermes.ask("and at this", B).endswith(pictures.for_now(2))
    hermes.provider = lambda request: good()
    assert hermes.ask("text") == "fine" and urls(hermes.sent[0]) == [A, B]


def test_it_stays_out_after_a_restart_and_whoever_sends_it_again_is_told_again(tmp_path):
    hermes = Hermes(tmp_path, refusing())
    hermes.ask("look", A)
    hermes.restart()
    assert hermes.ask("text") == "fine" and urls(hermes.sent[0]) == []
    assert hermes.ask("look again", A) == f"fine\n\n{pictures.told(1)}"          # it is tried again, once
    assert [urls(request) for request in hermes.sent] == [[A, A], []]
    assert hermes.ask("text") == "fine" and [urls(request) for request in hermes.sent] == [[]]
    hermes.model = "another"                                                    # which may take it
    hermes.provider = lambda request: good()
    assert hermes.ask("and you") == "fine" and urls(hermes.sent[0]) == [A, A]


def test_the_one_before_it_stays(tmp_path):
    hermes = Hermes(tmp_path, refusing(B))
    assert hermes.ask("look", A) == "fine"
    assert hermes.ask("and at this", B) == f"fine\n\n{pictures.told(1)}\n\n{pictures.for_now(1)}"      # which that one was without
    assert hermes.ask("text") == "fine" and urls(hermes.sent[0]) == [A]
    assert hermes.ask("and at that", C) == "fine" and urls(hermes.sent[0]) == [A, C]


def test_two_in_one_message_are_out_together(tmp_path):
    hermes = Hermes(tmp_path, refusing(B))
    assert hermes.ask("look", A, B).endswith(pictures.told(2)) and "2 pictures" in pictures.told(2)
    assert hermes.ask("text") == "fine" and urls(hermes.sent[0]) == []


@pytest.mark.parametrize("status", [400, None])
def test_those_that_were_taken_before_are_tried_again_less_and_less_often(tmp_path, status):
    """A provider that took them and takes them no more, or no more of them together; or that says nothing to them any more."""
    hermes = Hermes(tmp_path, lambda request: good())
    hermes.ask("look", A)
    hermes.ask("and at this", B)
    hermes.provider = refusing(status=status)
    said_ = [hermes.ask("text") for _ in range(8)]
    assert said_ == [f"fine\n\n{pictures.for_now(2, more)}" if more is not None else "fine" for more in (0, 1, None, 3, *[None] * 3, 7)]
    hermes.provider = lambda request: good()
    assert hermes.ask("text") == "fine" and urls(hermes.sent[0]) == []
    assert hermes.ask("look again", B) == "fine" and urls(hermes.sent[0]) == [B, B]         # sooner, if somebody wants that one


def test_in_a_turn_of_several_requests_it_is_refused_once(tmp_path):
    hermes = Hermes(tmp_path, refusing())
    assert hermes.ask("look", A, calls=3).count("left out") == 1
    assert [len(urls(request)) for request in hermes.sent] == [1, 0, 0, 0]


# ── whose messages come to nothing ───────────────────────────────────────────────────────────────────

def ask(hermes, by, text, *new):
    """What ``by`` reads, as the gateway tells the plugin of it; None where there was no answer."""
    before, along = hermes.said.get("silent", ""), hermes.said.get("failed", [])
    hermes.said = {"by": by, "unanswered": before, "along": along}
    try:
        answer = hermes.ask(f"{by}: {text}", *new)
    except Stopped:
        hermes.said["silent"], answer = by, None
    hermes.said["failed"] = [] if answer is not None else [*along, by]
    return answer


def newest(request):
    """What was written last: Hermes puts a message that got no answer to the next one."""
    content = request["messages"][-1]["content"]
    return content if isinstance(content, str) else [part["text"] for part in content if part["type"] == "text"][-1]


def with_a_picture(then):
    return lambda request: then() if urls(request) and "evil" in newest(request) else good()


def fails(error):
    def then():
        raise error()
    return then


EVIL = {"refused": fails(lambda: Refused(400)), "an outage": fails(lambda: Refused(503)), "no word": fails(lambda: Refused(None)),
        "silence": fails(lambda: Stopped()), "the filter": lambda: SimpleNamespace(choices=[SimpleNamespace(
            finish_reason="content_filter", message=SimpleNamespace(content=None))]), "empty": lambda: good("")}


@pytest.mark.parametrize("again", [False, True])
@pytest.mark.parametrize("what", EVIL)
def test_what_one_member_writes_keeps_a_picture_out_of_nobody_elses_answers(tmp_path, what, again):
    """Ben writes something that comes to nothing with Ann's picture, as often as it goes along, and it is in every request of
    Ann's and of a third one's all the same. ``again``: with the very same picture of his own. It is his answers it is left out
    of, but for what says nothing about a picture. And where there was none, that text goes along with the next message; where
    that is answered with the picture, it was not that."""
    hermes = Hermes(tmp_path, with_a_picture(EVIL[what]))
    assert ask(hermes, "Ann", "look", A) == "fine"
    tried = []
    for number in range(1, 17):
        ask(hermes, "Ben", "evil", *[A] * again)
        if urls(hermes.sent[0]):
            tried.append(number)
        for by in ("Ann", "Cid"):
            assert ask(hermes, by, "text") == "fine" and urls(hermes.sent[0])[0] == A, (by, number)
        if number == 8:
            hermes.restart()
    assert tried == list(range(1, 17)) if again or what in ("an outage", "silence") else tried == [1, 2, 4, 8, 16]


def test_a_text_he_stopped_takes_her_none(tmp_path):
    """It goes along with her message, and nothing has come of it yet. What came of his others is his."""
    hermes = Hermes(tmp_path, with_a_picture(EVIL["refused"]))
    ask(hermes, "Ann", "look", A)
    for _ in range(9):
        ask(hermes, "Ben", "evil")
    assert urls(hermes.sent[0]) == []
    assert ask(hermes, "Ann Ben", "text") == "fine" and urls(hermes.sent[0]) == [A]


@pytest.mark.parametrize("what", ["silence", "the filter", "empty"])
def test_a_conversation_of_many_goes_on_as_soon_as_one_of_two(tmp_path, what):
    """What got no answer goes along with the next message, whoever writes that: so the second one in a row counts as the second."""
    hermes = Hermes(tmp_path, lambda request: EVIL[what]() if urls(request) else good())
    hermes.provider, evil = lambda request: good(), hermes.provider
    ask(hermes, "Ann", "look", A)
    hermes.provider, silent, dead, failed = evil, "", 0, []
    for number, name in enumerate(("Ben", "Cid", "Dan", "Eve", "Fay", "Gil")):
        hermes.said = {"by": " ".join([silent, name]).strip(), "unanswered": silent if what == "silence" else "", "pictures": 0,
                       "along": list(failed)}
        try:
            hermes.plugin.request(request=(request := {"messages": [user("look", A), user(name)]}), turn_id=name, session_id="s")
            answer = hermes.plugin.execution(request=request, next_call=evil, turn_id=name, session_id="s", api_call_count=number)
            answered = pictures._is_none(answer) == ""
        except Stopped:
            answered = False
        if answered:
            assert hermes.plugin.answer(response_text="fine", turn_id=name).endswith(pictures.for_now(1))
            break
        silent, dead = hermes.said["by"], dead + 1
        failed.append(silent)
        hermes.plugin.end(turn_id=name)
    assert dead == 2


def test_a_picture_that_was_never_taken_is_held_against_for_everybody_at_its_own_message_alone(tmp_path):
    """Where the model writes and writes at one, everybody would find that out again, twice each. So nobody's second is in vain."""
    def writes(request):
        if not urls(request):
            return good()
        hermes.plugin.heard(turn_id=next(iter(hermes.plugin._turns)), iteration=0)
        raise Stopped
    hermes = Hermes(tmp_path, writes)
    assert ask(hermes, "Ann", "look", A) is None
    dead = [ask(hermes, by, "text") is None for by in ("Ben", "Ben", "Cid", "Cid", "Dan", "Dan")]
    assert dead == [True, False] * 3
    hermes.provider = lambda request: good()
    assert ask(hermes, "Ann", "text") == "fine" and urls(hermes.sent[0]) == [A]


@pytest.mark.parametrize("again", [False, True])
@pytest.mark.parametrize("what", [what for what in EVIL if what != "silence"])
def test_one_whose_turn_was_stopped_is_not_out_for_what_somebody_else_writes(tmp_path, what, again):
    """Ann stopped the turn her picture came with, so nobody knows whether it is taken. It is new in her next one, not in his."""
    hermes = Hermes(tmp_path, stopped)
    assert ask(hermes, "Ann", "look", A) is None
    del hermes.said["silent"]                                           # it was she who stopped it
    hermes.provider = with_a_picture(EVIL[what])
    ask(hermes, "Ben", "evil", *[A] * again)
    assert urls(hermes.sent[0])[0] == A
    hermes.restart()
    assert not any(state.rests == pictures.UNTIL_SENT for state in hermes.plugin._known.values())
    hermes.provider = refusing()                                        # and now it is said to be the picture
    assert ask(hermes, "Ann", "text").endswith((pictures.told(1), pictures.told(2))) and urls(hermes.sent[0])[0] == A
    assert ask(hermes, "Ben", "text") == "fine" and urls(hermes.sent[0]) == []


def test_nor_for_a_provider_that_takes_nothing_meanwhile(tmp_path):
    hermes = Hermes(tmp_path, stopped)
    for provider, by in ((stopped, "Ann"), (lambda request: fails(lambda: Refused(503))(), "Ben")):
        hermes.provider = provider
        assert ask(hermes, by, "look", *[A] * (by == "Ann")) is None
        hermes.said.pop("silent", None)
    hermes.provider = refusing()
    assert ask(hermes, "Ann", "text").endswith(pictures.told(1))


def test_one_that_somebody_else_got_an_answer_with_is_waited_for_no_more(tmp_path):
    hermes = Hermes(tmp_path, stopped)
    ask(hermes, "Ann", "look", A)
    del hermes.said["silent"]
    hermes.provider = lambda request: good()
    assert hermes.plugin._on_the_way and ask(hermes, "Ben", "text") == "fine" and not hermes.plugin._on_the_way


@pytest.mark.parametrize("what", EVIL)
def test_a_picture_in_a_message_of_several_is_not_out_for_what_the_other_wrote(tmp_path, what):
    """Hermes makes one message of those that came while a turn ran, and puts one that got no answer to the next one."""
    hermes = Hermes(tmp_path, with_a_picture(EVIL[what]))
    ask(hermes, "Ann Ben", "evil", A)
    assert urls(hermes.sent[0]) == [A]
    ask(hermes, "Cid", "text")
    assert urls(hermes.sent[0]) == [A] and ask(hermes, "Ann", "text") == "fine" and urls(hermes.sent[0]) == [A]


def test_one_that_did_not_go_with_its_own_message_is_left_out_for_the_next_who_fails_with_it(tmp_path):
    """It was never taken, so what its own message says of it is for everybody."""
    hermes = Hermes(tmp_path, refusing(status=503))
    assert ask(hermes, "Ann", "look", A).endswith(pictures.for_now(1))
    assert ask(hermes, "Ben", "text").endswith(pictures.for_now(1, 1)) and ask(hermes, "Cid", "text").endswith(pictures.for_now(1, 1))
    assert ask(hermes, "Cid", "text") == "fine" and ask(hermes, "Cid", "text").endswith(pictures.for_now(1, 3))
    hermes.provider = lambda request: good()
    assert ask(hermes, "Ben", "text") == "fine" and urls(hermes.sent[0]) == []
    assert ask(hermes, "Ann", "text") == "fine" and urls(hermes.sent[0]) == [A]


@pytest.mark.parametrize("what", ["refused", "silence"])
def test_the_same_picture_from_somebody_else_makes_no_other_impatient(tmp_path, what):
    """Ann's was taken. Ben sends the very same one, with a text that comes to nothing: that is his."""
    hermes = Hermes(tmp_path, with_a_picture(EVIL[what]))
    ask(hermes, "Ann", "look", A)
    ask(hermes, "Ben", "evil", A)
    if what == "silence":                               # what had no answer goes along with the next
        hermes.provider = with_a_picture(EVIL["refused"])
        assert "without" in ask(hermes, "Cid", "evil")
    hermes.provider = once(Refused(503))
    assert ask(hermes, "Ann", "text") == "fine" and [len(urls(request)) for request in hermes.sent] == [2, 2]


def test_one_that_is_refused_as_too_large_and_is_not_costs_nobody_a_message(tmp_path, called):
    """Neither the first one: where all of them are as they should be, the provider refuses it all the same, and there is no other model,
    there is an answer without it."""
    called.reason, called.retryable = "image_too_large", False

    def refuses(request):
        if A in urls(request):
            raise Refused(400)
        return good()
    hermes = Hermes(tmp_path, refuses)
    hermes.shrinks, hermes.plugin.apart = True, Apart({A: "fine"})
    said_ = [ask(hermes, by, "text", *[A] * (number == 0)) for number, by in enumerate(("Ben", "Ann", "Cid", "Ben", "Ann", "Ann"))]
    assert None not in said_ and hermes.plugin.apart.asked == [A]


def test_one_message_counts_once_where_hermes_gives_up_after_an_answer_that_was_none(tmp_path, called):
    called.reason, called.retryable = "image_too_large", False
    here = pictures.Pictures(tmp_path, lambda: {"by": "Ben", "pictures": 0})
    turn = {"turn_id": "t", "session_id": "s", "api_call_count": 0}
    request = {"messages": [user("look", A), user("text")]}
    here.request(request=request, **turn)
    here.execution(request=request, next_call=lambda _: good(""), **turn)
    with pytest.raises(Downstream) as failed:
        here.execution(request=request, next_call=lambda _: (_ for _ in ()).throw(Downstream()), **turn)
    here.classify(error=failed.value, status_code=400)
    here.end(turn_id="t")
    (state,) = here._known.values()
    assert state.of["Ben"].failed == 1


def test_what_failed_for_one_makes_no_other_impatient(tmp_path):
    """After a turn that failed for good, or was answered only without the picture, the first failure is enough. For the same
    member: anybody else's request is tried as often as Hermes would."""
    for status in (503, 400):
        hermes = Hermes(tmp_path / str(status), lambda request: good())
        ask(hermes, "Ann", "look", A)
        hermes.provider, hermes.gives_up = with_a_picture(fails(lambda status=status: Refused(status))), 1
        assert (ask(hermes, "Ben", "evil") is None) == (status == 503)
        hermes.gives_up = 3
        hermes.provider = once(Refused(503))
        assert ask(hermes, "Ann", "text") == "fine" and [urls(request) for request in hermes.sent] == [[A], [A]]
        hermes.provider = once(Refused(503))
        assert ask(hermes, "Ben", "text").endswith(pictures.for_now(1)) and [urls(r) for r in hermes.sent] == [[A], []]


# ── and what is not the picture's fault ──────────────────────────────────────────────────────────────

@pytest.mark.parametrize("status", [400, 401, 402, 403, 429, 500, None])
def test_a_provider_that_refuses_everything_refuses_no_picture(tmp_path, status):
    def down(request):
        raise Refused(status)
    hermes = Hermes(tmp_path, down)
    assert hermes.ask("look", A) is None and hermes.ask("text") is None
    assert urls(hermes.dumped) == []            # what Hermes writes down of it is no larger than the text
    hermes.restart()
    hermes.provider = lambda request: good()
    assert hermes.ask("and now") == "fine" and urls(hermes.sent[0]) == [A]


def once(error):
    """A provider that fails so once, and is well then."""
    errors = [error]

    def provider(request):
        if errors:
            raise errors.pop()
        return good()
    return provider


def test_a_failure_is_known_by_itself_and_not_by_where_it_lay(tmp_path):
    here = pictures.Pictures(tmp_path)
    with pytest.raises(Downstream):
        here.execution(request={"messages": [user("look", A)]}, next_call=lambda asked: (_ for _ in ()).throw(Downstream()),
                       turn_id="1", session_id="s")
    assert here.classify(error=Refused(400), status_code=400) is None and here.classify(error=None, status_code=400) is None


def test_the_members_own_stop_makes_no_picture_suspect(tmp_path):
    """After a turn that failed for good with a picture the first failure is enough. Not after this."""
    hermes = Hermes(tmp_path, once(InterruptedError()))
    with pytest.raises(InterruptedError):
        hermes.ask("look", A)
    hermes.provider = once(Refused(503))
    assert hermes.ask("text") == "fine" and [urls(request) for request in hermes.sent] == [[A], [A]]


@pytest.mark.parametrize("status", [503, None])
def test_one_that_was_cleared_is_so_although_the_turn_went_on_until_its_limit(tmp_path, status):
    answers = [Refused(status)] * 4 + [Stopped()]                       # three with the picture, one without, and one more

    def provider(request):
        raise answers.pop(0)
    hermes = Hermes(tmp_path, provider)
    hermes.gives_up = 10                                                # it goes on longer than it says
    with pytest.raises(Stopped):
        hermes.ask("look", A)
    hermes.provider, hermes.said = lambda request: good(), {"unanswered": True}
    assert hermes.ask("text") == "fine" and urls(hermes.sent[0]) == [A]


def test_a_request_with_fewer_pictures_that_is_another_one_blames_none(tmp_path):
    here, turn = pictures.Pictures(tmp_path), {"turn_id": "t", "session_id": "s"}

    def fails(request):
        raise Downstream() from Refused(503)
    with pytest.raises(Downstream):
        here.execution(request={"messages": [user("look", A)]}, next_call=fails, api_call_count=1, **turn)
    here.execution(request={"messages": [user("look")]}, next_call=lambda request: good(), api_call_count=2, **turn)
    assert here.answer(response_text="fine", turn_id="t") is None and here._known == {}


def test_trouble_that_passes_is_waited_for(tmp_path):
    answers = iter([Refused(503), Refused(None), good()])

    def provider(request):
        answer = next(answers)
        if isinstance(answer, Exception):
            raise answer
        return answer
    hermes = Hermes(tmp_path, provider)
    assert hermes.ask("look", A) == "fine" and [urls(request) for request in hermes.sent] == [[A]] * 3


def test_hermes_gives_up_as_often_as_it_is_told_to(tmp_path):
    (tmp_path / "config.yaml").write_text(json.dumps({"agent": {"api_max_retries": 1}}), encoding="utf-8")
    hermes = Hermes(tmp_path, refusing(status=503))
    assert hermes.ask("look", A).endswith(pictures.for_now(1)) and len(hermes.sent) == 2


def test_one_that_hermes_made_smaller_is_not_out(tmp_path):
    hermes = Hermes(tmp_path, refusing(status=503))
    assert hermes.ask("look", A).endswith(pictures.for_now(1)) and hermes.plugin._known         # there is a doubt from before
    turn = {"turn_id": "t", "session_id": "s", "provider": "p", "base_url": "u", "model": "m", "api_call_count": 1}

    def fails(request):
        raise Downstream() from Refused(413)
    for url, next_call in ((A, fails), (A[:200], lambda request: good())):
        request = {"messages": [user("look", url), user("text")]}
        assert hermes.plugin.request(request=request, **turn) is None
        try:
            hermes.plugin.execution(request=request, next_call=next_call, **turn)
        except Downstream:
            pass
    assert hermes.plugin.answer(response_text="fine", turn_id="t") is None
    assert all(state == pictures.State(taken=True) for state in hermes.plugin._known.values()) and not hermes.plugin._on_the_way
    assert len(hermes.plugin._known) == 2       # Hermes before 1.0 sends the large one again with the next message


# ── nothing was heard ────────────────────────────────────────────────────────────────────────────────

class Stopped(BaseException):
    pass


def stopped(request):
    raise Stopped


def test_one_about_which_nothing_was_heard_is_out_with_the_next_message(tmp_path):
    """The turn was ended at its time limit, or this Hermes was killed: with that picture it would be the same again."""
    hermes = Hermes(tmp_path, stopped)
    with pytest.raises(Stopped):
        hermes.ask("look", A)
    hermes.restart()
    hermes.provider, hermes.said = lambda request: good(), {"unanswered": True}
    assert hermes.ask("text").endswith(pictures.told(1)) and urls(hermes.sent[0]) == []
    hermes.said = {}
    assert hermes.ask("text") == "fine" and urls(hermes.sent[0]) == []
    assert hermes.ask("look again", A) == "fine" and urls(hermes.sent[0]) == [A, A]     # which was not said to be bad
    assert hermes.ask("text") == "fine" and urls(hermes.sent[0]) == [A, A]


def test_where_it_is_as_silent_without_it_the_picture_was_not_the_reason(tmp_path):
    hermes = Hermes(tmp_path, stopped)
    for message, silent, sent in ((("look", A), False, [A]), (("text",), True, []), (("text",), True, [A])):
        hermes.said = {"unanswered": silent}
        with pytest.raises(Stopped):
            hermes.ask(*message)
        assert urls(hermes.sent[0]) == sent
    hermes.provider, hermes.said = lambda request: good(), {}
    assert hermes.ask("text") == "fine" and urls(hermes.sent[0]) == [A]


def test_silence_is_held_against_the_new_one_first_and_twice_against_one_that_was_taken(tmp_path):
    hermes = Hermes(tmp_path, lambda request: good())
    hermes.ask("look", A)
    hermes.provider = stopped
    sent = []
    for message in (("and at this", B), ("text",), ("text",)):
        with pytest.raises(Stopped):
            hermes.ask(*message)
        sent.append(urls(hermes.sent[0]))
        hermes.said = {"unanswered": True}
    assert sent == [[A, B], [A], [A]]
    hermes.provider = lambda request: good()
    assert hermes.ask("text") == f"fine\n\n{pictures.told(1)}\n\n{pictures.for_now(1)}" and urls(hermes.sent[0]) == []
    hermes.said = {}
    assert hermes.ask("text") == "fine" and urls(hermes.sent[0]) == [A]                     # and there it is again


def test_waiting_for_a_provider_that_said_when_to_come_back_is_no_silence(tmp_path):
    answers = [Refused(429)]

    def provider(request):
        if answers:
            raise answers.pop()
        assert False
    hermes = Hermes(tmp_path, provider)
    hermes.waits = lambda: (_ for _ in ()).throw(Stopped)              # until the time limit
    with pytest.raises(Stopped):
        hermes.ask("look", A)
    hermes.provider, hermes.waits, hermes.said = lambda request: good(), lambda: None, {"unanswered": True}
    assert hermes.ask("text") == "fine" and urls(hermes.sent[0]) == [A]


def test_nobody_is_told_of_one_that_is_sent_again_and_taken(tmp_path):
    hermes = Hermes(tmp_path, stopped)
    with pytest.raises(Stopped):
        hermes.ask("look", A)
    hermes.provider, hermes.said = lambda request: good(), {"unanswered": True}
    assert hermes.ask("look again", A) == "fine" and urls(hermes.sent[0]) == [A, A]


def test_one_whose_turn_the_member_stopped_is_not(tmp_path):
    hermes = Hermes(tmp_path, stopped)
    with pytest.raises(Stopped):
        hermes.ask("look", A)
    hermes.provider = lambda request: good()
    assert hermes.ask("text") == "fine" and urls(hermes.sent[0]) == [A]


@pytest.mark.parametrize("answer", [
    SimpleNamespace(choices=[SimpleNamespace(finish_reason="content_filter", message=SimpleNamespace(content="no"))]),
    SimpleNamespace(stop_reason="refusal", content=[]), {"stopReason": "guardrail_intervened"}])
def test_an_answer_that_is_none_is_not_one(tmp_path, answer):
    (tmp_path / "config.yaml").write_text(json.dumps({"fallback_model": {"model": "another"}}), encoding="utf-8")
    hermes = Hermes(tmp_path, lambda request: copy.deepcopy(answer) if urls(request) else good())
    assert hermes.ask("look", A) == "fine"
    assert hermes.ask("text").endswith(pictures.told(1)) and urls(hermes.sent[0]) == []
    assert hermes.ask("text") == "fine"


@pytest.mark.parametrize("answer", [good(""), good(None), good("half of i", id=pictures.CUT_OFF)])
def test_an_empty_answer_or_one_that_broke_off_has_to_come_twice(tmp_path, answer):
    hermes = Hermes(tmp_path, lambda request: copy.deepcopy(answer) if urls(request) else good())
    hermes.ask("look", A)
    hermes.ask("text")
    assert urls(hermes.sent[0]) == [A]
    assert hermes.ask("text").endswith(pictures.for_now(1)) and urls(hermes.sent[0]) == []
    hermes.ask("text")
    assert urls(hermes.sent[0]) == [A]
    assert hermes.ask("text").endswith(pictures.for_now(1, 2)) and urls(hermes.sent[0]) == []
    hermes.provider = lambda request: copy.deepcopy(answer) if len(hermes.sent) == 1 else good()
    hermes.ask("look", B, calls=2)                                      # Hermes asks once more by itself, and there it is
    assert hermes.ask("text") == "fine" and urls(hermes.sent[0]) == [B]


@pytest.mark.parametrize("answer", [good(""), good("half of i", id=pictures.CUT_OFF)])
def test_where_hermes_asks_again_by_itself_it_goes_without_in_the_same_turn(tmp_path, answer):
    hermes = Hermes(tmp_path, lambda request: copy.deepcopy(answer) if urls(request) else good())
    assert hermes.ask("look", A, calls=3) == f"fine\n\n{pictures.for_now(1, 1)}"
    assert [urls(request) for request in hermes.sent] == [[A], [A], []]
    assert hermes.ask("text") == "fine" and urls(hermes.sent[0]) == []
    assert hermes.ask("text", calls=2).endswith(pictures.for_now(1, 3)) and [urls(r) for r in hermes.sent] == [[A], []]


def test_an_old_picture_the_filter_stops_at_is_left_out_with_the_second_message_after(tmp_path):
    hermes = Hermes(tmp_path, lambda request: good())
    hermes.ask("look", A)
    hermes.provider = lambda request: SimpleNamespace(choices=[SimpleNamespace(
        finish_reason="content_filter", message=SimpleNamespace(content=None))]) if urls(request) else good()
    hermes.ask("something bad", calls=3)                                # that may have been the text
    hermes.ask("text")
    assert [urls(request) for request in hermes.sent] == [[A]]
    assert hermes.ask("text").endswith(pictures.for_now(1)) and urls(hermes.sent[0]) == []


def test_where_nobody_else_is_asked_the_member_reads_it_in_the_place_of_that_answer(tmp_path):
    answers = []

    def provider(request):
        answers.append(good(None) if urls(request) else good())
        answers[-1].choices[0].finish_reason = "content_filter" if urls(request) else "stop"
        return answers[-1]
    hermes = Hermes(tmp_path, provider)
    hermes.ask("look", A)
    assert answers[0].choices[0].message.content == pictures.told(1) and answers[0].choices[0].finish_reason == "stop"
    assert hermes.ask("text") == "fine" and urls(hermes.sent[0]) == []
    hermes.provider = lambda request: good()
    hermes.ask("look", B)
    hermes.provider = provider
    hermes.ask("something bad")                                 # of a text it is not said that it was the picture
    assert answers[-1].choices[0].message.content is None


# ── what one member writes costs the others no picture that was taken ────────────────────────────────

# Everything Hermes calls a failure (``agent/error_classifier.py:FailoverReason`` of 1.1.1), and what is none to it.
REASONS = """auth auth_permanent billing rate_limit upstream_rate_limit upstream_blocked region_blocked overloaded server_error
timeout ssl_cert_verification context_overflow payload_too_large image_too_large image_corrupt model_not_found
provider_policy_blocked data_policy_denied content_policy_blocked guardrail_blocked model_entitlement incomplete_response
format_error role_alternation invalid_encrypted_content multimodal_tool_content_unsupported reasoning_mandatory
reasoning_configuration thinking_signature long_context_tier oauth_long_context_beta_forbidden llama_cpp_grammar_pattern
unknown""".split()


@pytest.fixture
def called(monkeypatch):
    """What Hermes calls every failure, and whether it would try the same again."""
    verdict = SimpleNamespace(reason="unknown", retryable=False)
    module = ModuleType("agent.error_classifier")
    module.classify_api_error = lambda error, **_: verdict
    monkeypatch.setitem(sys.modules, "agent", ModuleType("agent"))
    monkeypatch.setitem(sys.modules, "agent.error_classifier", module)
    return verdict


def while_there_is(text, then):
    """A provider that does ``then`` to a request with a picture as long as the newest message has ``text`` in it."""
    def provider(request):
        content = request["messages"][-1]["content"]
        newest = content if isinstance(content, str) else [part for part in content if part["type"] == "text"][-1]["text"]
        return then(request) if urls(request) and text in newest else good()
    return provider


@pytest.mark.parametrize("reason", REASONS)
@pytest.mark.parametrize("status, retryable", [(400, False), (401, False), (403, False), (404, False), (413, False), (429, True),
                                               (400, True), (503, True), (None, True), (None, False)])
def test_no_failure_of_one_message_takes_a_picture_out_that_was_taken(tmp_path, called, reason, status, retryable):
    called.reason, called.retryable = reason, retryable
    hermes = Hermes(tmp_path, while_there_is("Ben", refusing(status=status)))
    hermes.gives_up = 10
    hermes.ask("look", A)
    answer = hermes.ask("Ben")
    if answer is not None:                      # else Hermes ended the turn, with what it knows to do about that failure
        assert answer == f"fine\n\n{pictures.for_now(1)}" and pictures.WITHOUT in words(hermes.sent[-1])
    assert hermes.ask("text") == "fine" and [urls(request) for request in hermes.sent] == [[A]]


@pytest.mark.parametrize("reason", sorted(set(REASONS) - pictures.ABOUT_IT))
def test_what_says_nothing_about_a_picture_does_not_however_often_it_comes(tmp_path, called, reason):
    called.reason = reason
    hermes = Hermes(tmp_path, while_there_is("Ben", refusing()))
    hermes.gives_up = 10
    hermes.ask("look", A)
    for number in range(6):
        assert hermes.ask(f"Ben {number}") in (f"fine\n\n{pictures.for_now(1)}", None) and urls(hermes.sent[0]) == [A]
    assert hermes.ask("text") == "fine" and urls(hermes.sent[0]) == [A]


@pytest.mark.parametrize("reason", ["context_overflow", "payload_too_large"])
def test_a_text_that_is_too_long_gets_an_answer(tmp_path, called, reason):
    """Hermes would shorten the conversation, and end the turn where that is no shorter."""
    called.reason = reason
    hermes = Hermes(tmp_path, while_there_is("Ben", refusing()))
    hermes.ask("look", A)
    assert hermes.ask("Ben") == f"fine\n\n{pictures.for_now(1)}" and [urls(request) for request in hermes.sent] == [[A], []]
    hermes.provider = refusing(status=400)
    called.reason = reason
    assert hermes.ask("text", B).endswith(pictures.for_now(2)) and hermes.ask("text").endswith(pictures.for_now(1, 1))


NONE = {"empty": good(""), "broken off": good("half of", id=pictures.CUT_OFF), "the filter's": SimpleNamespace(choices=[
    SimpleNamespace(finish_reason="content_filter", message=SimpleNamespace(content=None))])}


@pytest.mark.parametrize("what", ["a refusal", "nothing heard", "nothing heard, in time", *NONE])
def test_what_comes_to_nothing_again_and_again_leaves_it_out_for_a_while(tmp_path, what):
    """It is back by itself, and at the latest after as many answers as there were messages before."""
    def then(request):
        if what in NONE:
            return copy.deepcopy(NONE[what])
        raise {"a refusal": Refused(400), "nothing heard, in time": Refused(None), "nothing heard": Stopped()}[what]
    hermes = Hermes(tmp_path, while_there_is("Ben", then))
    hermes.ask("look", A)
    for often in (1, 2, 3, 6):
        asked = 0
        while asked < often:
            hermes.said, asked = {"unanswered": what == "nothing heard" and asked > 0}, asked + 1
            try:
                hermes.ask(f"Ben {asked}")
            except Stopped:
                pass
        hermes.said, without = {"unanswered": what == "nothing heard"}, 0
        while hermes.ask("text") and not urls(hermes.sent[0]):
            hermes.said, without = {}, without + 1
        assert without < often and "without" not in words({"messages": hermes.sent[0]["messages"][-1:]})
        hermes.said = {}
        assert hermes.ask("text") == "fine" and urls(hermes.sent[0]) == [A]


def test_a_model_that_writes_until_the_limit_kept_no_silence(tmp_path):
    hermes = Hermes(tmp_path, lambda request: good())
    hermes.ask("look", A)

    def writes(request):
        turn = next(iter(hermes.plugin._turns))
        for _ in range(3):
            hermes.plugin.heard(turn_id=turn, iteration=0, delta="word", kind="text", session_id="s")
        raise Stopped
    hermes.provider, hermes.said = writes, {}
    for message in (("Ben",), ("Ben",), ("and at this", B), ("Ben",)):
        with pytest.raises(Stopped):
            hermes.ask(*message)
        assert urls(hermes.sent[0])[0] == A
        hermes.said = {"unanswered": True}
    hermes.restart()                                                    # it is written down
    # The other was never taken, and it may be what keeps the model at it: twice, and then there is an answer without it.
    hermes.provider = lambda request: good()
    assert hermes.ask("text").endswith(pictures.for_now(1)) and urls(hermes.sent[0]) == [A]
    hermes.said = {}
    assert hermes.ask("text") == "fine" and urls(hermes.sent[0]) == [A, B]


@pytest.mark.parametrize("begins", [False, True])
def test_no_new_picture_keeps_a_conversation_from_its_answers(tmp_path, begins):
    """One at which the model keeps silent, or writes and writes; also where the member who sent it stopped that turn."""
    def goes_on(request):
        if not urls(request):
            return good()
        if begins:
            hermes.plugin.heard(turn_id=next(iter(hermes.plugin._turns)), iteration=0)
        raise Stopped
    hermes = Hermes(tmp_path, goes_on)
    with pytest.raises(Stopped):
        hermes.ask("look", A)                                           # and then: /stop
    dead = 0
    for _ in range(12):
        try:
            hermes.ask("text")
            hermes.said = {}
        except Stopped:
            hermes.said, dead = {"unanswered": True}, dead + 1
    assert dead == (4 if begins else 1)                                 # and the next only after seven answers more


@pytest.mark.parametrize("text", ["this model does not support images", "does not support images of type image/webp"])
def test_what_somebody_wrote_blinds_no_model(tmp_path, monkeypatch, text, caplog):
    """Hermes takes a refusal that reads so for the model's own word, and sends it no picture any more. The operator reads what
    the provider said: nobody else writes it down any more."""
    module = ModuleType("agent.message_sanitization")
    module._looks_like_image_content_rejection = lambda said: "not support images" in said
    monkeypatch.setitem(sys.modules, "agent", ModuleType("agent"))
    monkeypatch.setitem(sys.modules, "agent.message_sanitization", module)
    refusals = []

    def refuses(request):
        refusals.append(Refused(400))
        refusals[-1].body = {"message": f"Invalid content: {text}"}
        raise refusals[-1]
    hermes = Hermes(tmp_path, refuses)
    assert hermes.ask("look", A) is None and "not support images" in str(refusals[0].body)      # that may be so
    hermes.provider = lambda request: good()
    hermes.ask("text")
    refusals.clear()
    hermes.provider = refuses
    hermes.ask("Ben")
    assert urls(hermes.sent[0]) == [A] and "not support images" not in str(refusals[0].body)    # it has taken one
    assert [record.getMessage() for record in caplog.records if f"Invalid content: {text}" in record.getMessage()]
    hermes.provider = lambda request: good()
    assert hermes.ask("text") == "fine" and urls(hermes.sent[0]) == [A]


@pytest.fixture
def blindness(monkeypatch):
    """As Hermes reads a refusal. What it got to read of each one comes out."""
    module = ModuleType("agent.message_sanitization")
    module._looks_like_image_content_rejection = lambda said: "not support images" in said
    monkeypatch.setitem(sys.modules, "agent", ModuleType("agent"))
    monkeypatch.setitem(sys.modules, "agent.message_sanitization", module)
    read = []

    def refuses(request):
        read.append(Refused(400))
        read[-1].body = {"message": f"Invalid content: {newest(request)}"}
        raise read[-1]
    return SimpleNamespace(refuses=refuses, read=lambda: ["not support images" in str(one.body) for one in read])


def test_nor_with_the_first_picture_there_is(tmp_path, blindness):
    """Nothing says yet that the model takes any. But the words are in the request."""
    hermes = Hermes(tmp_path, blindness.refuses)
    ask(hermes, "Ben", "this model does not support images", A)
    assert blindness.read() == [False, False]           # with it, and without


def test_nor_with_one_of_his_own_while_the_others_rest(tmp_path, blindness):
    """What counts is that the model has taken one, not that one of those it has taken is in this request."""
    hermes = Hermes(tmp_path, lambda request: good())
    ask(hermes, "Ann", "look", A)
    hermes.restart()
    hermes.provider = with_a_picture(EVIL["refused"])
    for _ in range(2):
        ask(hermes, "Ben", "evil")
    said_ = []

    def refuses(request):
        said_.append(Refused(400))
        said_[-1].body = {"message": "Invalid image: it does not support images"}      # half of it his, and half the provider's
        raise said_[-1]
    hermes.provider = refuses
    ask(hermes, "Ben", "what of", B)
    assert urls(hermes.sent[0]) == [B] and "not support images" not in str(said_[0].body)


def test_nor_with_a_request_that_has_no_picture(tmp_path, blindness):
    """Hermes looks at what it keeps, where there are some the plugin has left out of the request."""
    hermes = Hermes(tmp_path, lambda request: said_.append(Refused(400)) or refuses(said_[-1]))
    said_ = []

    def refuses(error):
        error.body = {"message": "Invalid content: it does not support images"}
        raise error
    ask(hermes, "Ben", "text")
    assert "not support images" not in str(said_[0].body)


def test_a_model_that_takes_none_is_known_as_such(tmp_path, blindness):
    hermes = Hermes(tmp_path, blindness.refuses)
    said_ = []

    def refuses(request):
        said_.append(Refused(400))
        said_[-1].body = {"message": "this model does not support images"}
        raise said_[-1]
    hermes.provider = refuses
    ask(hermes, "Ben", "look", A)
    assert "not support images" in str(said_[0].body)


ONLY = {
    "thought": good(None), "white space": good(" \n"), "Anthropic's, empty": SimpleNamespace(stop_reason="end_turn", content=[]),
    "Anthropic's, thought": SimpleNamespace(stop_reason="end_turn", content=[SimpleNamespace(type="thinking", thinking="hm")]),
    "Bedrock's": {"stopReason": "end_turn", "output": {"message": {"content": []}}},
    "a response": SimpleNamespace(status="incomplete", incomplete_details=None, output=[SimpleNamespace(
        type="reasoning", content=[SimpleNamespace(type="reasoning_text", text="hm")])])}
ONLY["thought"].choices[0].message.reasoning_content = "hm"
SAYS = {
    "Anthropic's": SimpleNamespace(stop_reason="end_turn", content=[SimpleNamespace(type="text", text="yes")]),
    "Anthropic's call": SimpleNamespace(stop_reason="tool_use", content=[SimpleNamespace(type="tool_use", name="x")]),
    "Bedrock's": {"stopReason": "end_turn", "output": {"message": {"content": [{"text": "yes"}]}}},
    "Bedrock's call": {"stopReason": "tool_use", "output": {"message": {"content": [{"toolUse": {"name": "x"}}]}}},
    "a response": SimpleNamespace(output=[SimpleNamespace(type="reasoning"), SimpleNamespace(type="message", content=[
        SimpleNamespace(type="output_text", text="yes")])]),
    "a response's call": SimpleNamespace(output=[SimpleNamespace(type="function_call", name="x")]),
    "a call": SimpleNamespace(choices=[SimpleNamespace(finish_reason="tool_calls", message=SimpleNamespace(
        content=None, tool_calls=[1]))]), "something else": SimpleNamespace(new=1)}


@pytest.mark.parametrize("what", ONLY)
def test_an_answer_nobody_can_read_shows_no_picture_to_be_taken(tmp_path, what):
    assert pictures._is_none(ONLY[what]) == "empty"
    hermes = Hermes(tmp_path, lambda request: copy.deepcopy(ONLY[what]) if urls(request) else good())
    asked = []
    for number in range(12):
        hermes.ask("look", *[A] * (not number))
        asked.append(len(urls(hermes.sent[0])))
    assert sum(asked) == 4 and asked[:3] == [1, 1, 0]


@pytest.mark.parametrize("what", SAYS)
def test_and_one_somebody_can_does(what):
    assert pictures._is_none(SAYS[what]) == ""


def test_the_filter_of_a_response_is_one():
    answer = SimpleNamespace(status="incomplete", incomplete_details=SimpleNamespace(reason="content_filter"), output=[])
    assert pictures._is_none(answer) == "content_filter"


@pytest.mark.parametrize("reason", ["context_overflow", "payload_too_large"])
def test_no_other_model_is_waited_for_where_hermes_asks_none(tmp_path, called, reason):
    (tmp_path / "config.yaml").write_text(json.dumps({"fallback_model": {"model": "another"}}), encoding="utf-8")
    called.reason = reason
    hermes = Hermes(tmp_path, lambda request: good())
    hermes.ask("look", A)
    hermes.provider = refusing()
    assert all((hermes.ask("text") or "").endswith(pictures.for_now(1)) for _ in range(6))


def test_one_that_is_made_smaller_is_the_same_picture(tmp_path):
    """Hermes makes all of them smaller where one is too large, and keeps those from then on."""
    here = pictures.Pictures(tmp_path, lambda: {"pictures": came})

    def turn(number, *bodies, fails):
        for body in bodies:
            request = {"messages": [user("look", *body)]}
            about = {"turn_id": number, "session_id": "s", "model": "m"}
            changed = here.request(request=request, **about)
            request = changed["request"] if changed else request
            try:
                here.execution(request=request, **about, next_call=lambda _: (_ for _ in ()).throw(Downstream())
                               if urls(request) and fails else good())
            except Downstream:
                pass
        return urls(request), here.answer(response_text="fine", turn_id=number)
    came = 1
    turn("1", (A,), fails=False)
    turn("2", (A, B), (A[:90], B[:90]), (), fails=True)                 # Ben's, and nothing of it is taken
    assert sorted(state.taken for state in here._known.values()) == [False, False, True, True]
    came = 0
    assert turn("3", (A[:90],), (), fails=True)[1].endswith(pictures.for_now(1))
    assert turn("4", (A[:90],), fails=False)[0] == [A[:90]]


def test_one_message_counts_once_however_many_requests_it_takes(tmp_path):
    hermes = Hermes(tmp_path, while_there_is("Ben", refusing()))
    hermes.ask("look", A)
    assert hermes.ask("Ben", calls=4) == f"fine\n\n{pictures.for_now(1)}"
    assert [len(urls(request)) for request in hermes.sent] == [1, 0, 0, 0, 0]
    assert hermes.ask("text") == "fine" and urls(hermes.sent[0]) == [A]
    answers = [good("")]

    def provider(request):
        if answers:
            return answers.pop()
        return refusing()(request)
    hermes.provider = provider
    assert hermes.ask("Ben", calls=2) == f"fine\n\n{pictures.for_now(1)}"
    assert [len(urls(request)) for request in hermes.sent] == [1, 1, 0]
    hermes.provider = lambda request: good()
    assert hermes.ask("text") == "fine" and urls(hermes.sent[0]) == [A]


def test_a_new_one_is_new_until_somebody_knows(tmp_path):
    """The model kept silent with it, and then without it as well: it is tried again, once."""
    hermes = Hermes(tmp_path, stopped)
    sent = []
    for message in (("look", A), ("text",), ("text",)):
        with pytest.raises(Stopped):
            hermes.ask(*message)
        sent.append(urls(hermes.sent[0]))
        hermes.said = {"unanswered": True}
    hermes.provider = lambda request: good()
    assert sent == [[A], [], [A]] and hermes.ask("text").endswith(pictures.told(1))


def test_one_that_no_model_takes_is_out_for_all_of_them(tmp_path):
    here = pictures.Pictures(tmp_path, lambda: {"pictures": came})
    here.others = 1

    def turn(number, *requests):
        for model, body, fails in requests:
            about = {"turn_id": number, "session_id": "s", "model": model}
            request = {"messages": [user("look", *body)]}
            changed = here.request(request=request, **about)
            request = changed["request"] if changed else request
            try:
                here.execution(request=request, **about, next_call=lambda _, fails=fails: (_ for _ in ()).throw(Downstream())
                               if fails else good())
            except Downstream:
                pass
        return urls(request), here.answer(response_text="fine", turn_id=number)
    came = 1
    turn("1", ("one", (A,), False))
    said_ = turn("2", ("one", (A, B), True), ("two", (A, B), True), ("two", (), False))[1]
    assert said_ == f"fine\n\n{pictures.told(1)}\n\n{pictures.for_now(1)}"
    assert sum(state.taken for state in here._known.values()) == 1      # what the one takes says nothing of the other
    came = 0
    assert turn("3", ("one", (A, B), False))[0] == [A] == turn("4", ("two", (A, B), False))[0]


def test_a_message_with_pictures_of_its_own_blames_no_other(tmp_path):
    """Neither one that nobody knows anything of yet, nor one that was taken, although it comes a second time."""
    def down(request):
        raise Refused(503)
    hermes = Hermes(tmp_path, down)
    assert hermes.ask("look", A) is None
    hermes.provider = refusing(B, C)
    for one in (B, C):
        assert hermes.ask("Ben", one).startswith(f"fine\n\n{pictures.told(1)}")
    assert hermes.ask("text") == "fine" and urls(hermes.sent[0]) == [A]
    hermes.provider = while_there_is("Ben", refusing())
    assert hermes.ask("Ben", A).endswith(pictures.for_now(1))
    assert hermes.ask("text") == "fine" and urls(hermes.sent[0]) == [A, A]


def test_one_that_was_never_taken_is_not_out_for_what_somebody_else_wrote(tmp_path):
    def down(request):
        raise Refused(503)
    hermes = Hermes(tmp_path, down)
    assert hermes.ask("look", A) is None
    hermes.provider = while_there_is("Ben", refusing())
    assert hermes.ask("Ben").endswith(pictures.for_now(1))
    assert hermes.ask("text") == "fine" and urls(hermes.sent[0]) == [A]


@pytest.mark.parametrize("of", [{"turn_id": "t1", "iteration": 5}, {"turn_id": "another", "iteration": 0}, {}])
def test_what_is_heard_of_another_request_says_nothing_of_this_one(tmp_path, of):
    def silent(request):
        hermes.plugin.heard(**of)
        raise Stopped
    hermes = Hermes(tmp_path, silent)
    with pytest.raises(Stopped):
        hermes.ask("look", A)
    hermes.provider, hermes.said = lambda request: good(), {"unanswered": True}
    assert hermes.ask("text").endswith(pictures.told(1))


@pytest.mark.parametrize("what, waits, failed", [
    ("fine", {}, 0), ("a refusal", {}, 0), ("an outage", {}, 0), *((none, {}, 1) for none in NONE),
    ("the connection breaks", {pictures.BEGUN: "Ann"}, 1), ("the time limit", {pictures.BEGUN: "Ann"}, 1)])
def test_it_is_all_the_same_when_the_plugin_hears_what_the_model_wrote(tmp_path, what, waits, failed):
    """Hermes tells it in a thread of its own, so that can be when the request is over. Once there is an answer, or a word from the
    provider, no picture is on its way, and what came of it is held against it once. Where nothing came, the model has begun all the same:
    the picture is not out for good. ``waits``: what is written down as on its way; ``failed``: how often it came to nothing, for a
    Hermes that hears that the turn had no answer."""
    ends = {"a refusal": Refused(400), "an outage": Refused(503), "the connection breaks": Refused(None), "the time limit": Stopped()}

    def told(late):
        home, asked = tmp_path / str(late), {"turn_id": "t", "session_id": "s", "provider": "p", "model": "m"}

        def hears():
            here.heard(turn_id="t", iteration=0, delta="half of")

        def next_call(request):
            if not late:
                hears()
            if what in ends:
                raise ends[what]
            return copy.deepcopy(NONE.get(what)) or good()
        here = pictures.Pictures(home, lambda: {"pictures": 1, "by": "Ann"})
        here.request(request=(request := {"messages": [user("look", A)]}), **asked)
        with contextlib.suppress(Refused, Stopped):
            here.execution(request=request, next_call=next_call, api_call_count=0, **asked)
        if late:
            hears()
        on_the_way = json.loads(here.file.read_text(encoding="utf-8"))["on_the_way"]
        here = pictures.Pictures(home, lambda: {"pictures": 0, "by": "Ben", "unanswered": "Ann"})
        here.request(request={"messages": [user("look", A), user("text")]}, **{**asked, "turn_id": "t2"})
        return {sign[0]: by for sign, by in on_the_way.items()}, [*here._known.values()]
    assert told(late=True) == (in_time := told(late=False))
    assert in_time[0] == waits and sum(state.failed for state in in_time[1]) == failed


def test_one_there_was_no_answer_to_is_no_reason_where_a_text_is_met_with_silence(tmp_path):
    """It came while the provider was down: nobody knows yet whether it is taken. Silence after another message is not its own."""
    def down(request):
        raise Refused(503)
    hermes = Hermes(tmp_path, down)
    assert hermes.ask("look", A) is None
    hermes.provider = stopped
    with pytest.raises(Stopped):
        hermes.ask("Ben")
    hermes.provider, hermes.said = lambda request: copy.deepcopy(NONE["the filter's"]), {"unanswered": True}
    hermes.ask("Ben")                           # nor is what a filter says to it
    assert urls(hermes.sent[0]) == [A]
    hermes.provider, hermes.said = lambda request: good(), {}
    assert hermes.ask("text").endswith(pictures.for_now(1)) and hermes.ask("text") == "fine" and urls(hermes.sent[0]) == [A]


def test_the_second_hermes_is_told_to_let_the_plugin_hear_that_the_model_thinks():
    from dsp.second import home

    assert home.SET["plugins", "stream_reasoning_deltas"] is True and home.HISTORY_PLUGIN in home.SET["plugins", "enabled"]


def test_a_provider_that_fails_until_the_limit_keeps_no_conversation_waiting_for_good(tmp_path):
    """It says when to come back, or takes its time to say that it cannot: each time something was heard."""
    hermes = Hermes(tmp_path, lambda request: good())
    hermes.ask("look", A)
    hermes.provider = refusing(status=504)
    went_on = []
    for number in range(8):
        hermes.waits = lambda: (_ for _ in ()).throw(Stopped)
        hermes.plugin.classify = lambda **_: None                       # the limit is there before Hermes asks
        try:
            assert hermes.ask("text").startswith("fine")
            went_on.append(number)
            hermes.said = {}
        except Stopped:
            hermes.said = {"unanswered": True}
    assert went_on == [2, 4, 5, 6]


def test_an_answer_without_pictures_says_so_whatever_came_between(tmp_path):
    """The provider is down for a moment longer than Hermes tries it with them."""
    hermes = Hermes(tmp_path, lambda request: good())
    hermes.gives_up = 10
    hermes.ask("look", A)
    answers = [Refused(503)] * 5

    def provider(request):
        if answers:
            raise answers.pop()
        return good()
    hermes.provider = provider
    assert hermes.ask("and at this", B) == f"fine\n\n{pictures.for_now(2)}"
    assert [len(urls(request)) for request in hermes.sent] == [2, 2, 2, 0, 0, 0] and pictures.WITHOUT in words(hermes.sent[-1])
    assert hermes.ask("text") == "fine" and urls(hermes.sent[0]) == [A, B]


def test_what_hermes_says_in_the_place_of_an_answer_tells_nobody(tmp_path):
    hermes = Hermes(tmp_path, refusing())
    hermes.ask("look", A)
    hermes.model = "another"
    hermes.provider = stopped
    with pytest.raises(Stopped):
        hermes.ask("and at this", B)
    hermes.provider, hermes.said = stopped, {"unanswered": True}
    with pytest.raises(Stopped):
        hermes.ask("text")
    assert hermes.plugin.answer(response_text="Operation interrupted.", turn_id="t3") is None
    hermes.provider, hermes.said = lambda request: good(), {}
    assert hermes.ask("text").endswith(pictures.told(1))


# ── Hermes gives up earlier than it says ─────────────────────────────────────────────────────────────

def test_the_turn_after_one_that_failed_for_good_with_a_picture_goes_without(tmp_path, monkeypatch):
    """Whatever Hermes makes of a failure: the conversation is stuck for no more than one turn."""
    hermes = Hermes(tmp_path, refusing(status=500))
    verdict = pictures.Pictures.classify
    monkeypatch.setattr(pictures.Pictures, "classify", lambda self, **_: None)
    assert hermes.ask("look", A) is None
    monkeypatch.setattr(pictures.Pictures, "classify", verdict)
    assert hermes.ask("text").endswith(pictures.for_now(1)) and [len(urls(request)) for request in hermes.sent] == [1, 0]


@pytest.mark.parametrize("retryable, requests", [(False, 2), (True, 4), (None, 4)])
def test_hermes_is_asked_whether_it_would_try_again(tmp_path, monkeypatch, retryable, requests):
    hermes = Hermes(tmp_path, refusing(status=500))
    package, module = ModuleType("agent"), ModuleType("agent.error_classifier")

    seen = []

    def classify_api_error(error, *, provider="", model="", **_):
        seen.append(error)
        assert hermes.plugin.classify(error=error, status_code=500) is None         # it asks the plugins as well
        return SimpleNamespace(reason=SimpleNamespace(value="format_error"), retryable=retryable)
    if retryable is not None:                   # None: a Hermes that has no such function
        module.classify_api_error = classify_api_error
    monkeypatch.setitem(sys.modules, "agent", package)
    monkeypatch.setitem(sys.modules, "agent.error_classifier", module)
    assert hermes.ask("look", A).endswith((pictures.for_now if retryable is not False else pictures.told)(1))
    assert len(hermes.sent) == requests and len(seen) == {False: 1, True: 3, None: 0}[retryable]


@pytest.fixture
def says(monkeypatch):
    """What Hermes calls a failure, by its status."""
    reasons: dict = {}
    module = ModuleType("agent.error_classifier")
    module.classify_api_error = lambda error, **_: SimpleNamespace(reason=SimpleNamespace(value=reasons[error.status_code]),
                                                                   retryable=error.status_code >= 429)
    monkeypatch.setitem(sys.modules, "agent", ModuleType("agent"))
    monkeypatch.setitem(sys.modules, "agent.error_classifier", module)
    return reasons


def test_what_hermes_has_a_remedy_for_it_may_try_once(tmp_path, says):
    """It makes the picture smaller, or leaves out something else the provider does not know."""
    says.update({400: "image_too_large", 422: "reasoning_mandatory", 403: "auth"})
    hermes = Hermes(tmp_path, None)
    turn = {"turn_id": "t", "session_id": "s", "provider": "p", "base_url": "u", "model": "m", "api_call_count": 1}
    verdicts = []
    for status in (400, 422, 400, 403):
        request, error = {"messages": [user("look", A)]}, Refused(status)

        def fails(asked, error=error):
            raise Downstream() from error
        hermes.plugin.request(request=request, **turn)
        with pytest.raises(Downstream):
            hermes.plugin.execution(request=request, next_call=fails, **turn)
        verdicts.append(hermes.plugin.classify(error=error, status_code=status))
    assert verdicts == [None, None, {"reason": "image_corrupt"}, {"reason": "image_corrupt"}]


def test_another_model_is_asked_before_the_picture_goes(tmp_path, says):
    says.update({400: "format_error"})
    (tmp_path / "config.yaml").write_text(json.dumps({"fallback_providers": [{"model": "two"}]}), encoding="utf-8")
    here, verdicts = pictures.Pictures(tmp_path), []
    for model in ("one", "two"):
        request, error = {"messages": [user("look", A)]}, Refused(400)

        def fails(asked, error=error):
            raise Downstream() from error
        with pytest.raises(Downstream):
            here.execution(request=request, next_call=fails, turn_id="t", session_id="s", model=model, api_call_count=model)
        verdicts.append(here.classify(error=error, status_code=400))
    assert verdicts == [None, {"reason": "image_corrupt"}]


@pytest.mark.parametrize("second", ["another model", "made smaller"])
def test_a_new_picture_is_new_under_every_name_it_gets(tmp_path, second):
    """The one that was there before is not blamed for it."""
    here = pictures.Pictures(tmp_path, lambda: {"pictures": 1})
    here.others = int(second == "another model")

    def turn(number, model, *bodies, fails=()):
        about = {"turn_id": number, "session_id": "s", "model": model}
        for body in bodies:
            request = {"messages": [user("look", *body)]}
            changed = here.request(request=request, **about)
            request = changed["request"] if changed else request
            if body in fails:
                with pytest.raises(Downstream):
                    here.execution(request=request, next_call=lambda _: (_ for _ in ()).throw(Downstream()), **about)
            else:
                here.execution(request=request, next_call=lambda _: good(), **about)
        return urls(request)
    turn("1", "one", (A,))
    if second == "another model":
        turn("2", "one", (A, B), fails=[(A, B)])
        turn("2", "two", (A, B), (), fails=[(A, B)])
        assert turn("3", "two", (A, B, C)) == [A, C]
    else:
        turn("2", "one", (A, B), (A, B[:99]), (), fails=[(A, B), (A, B[:99])])
        assert turn("3", "one", (A, B[:99], C)) == [A, C]


# ── whose it is ──────────────────────────────────────────────────────────────────────────────────────

def test_what_was_refused_in_one_conversation_is_found_out_and_said_in_another(tmp_path):
    hermes = Hermes(tmp_path, refusing(), {"conversation": "one"})
    hermes.ask("look", A)
    other = Hermes(tmp_path, refusing(), {"conversation": "two"})
    other.plugin = hermes.plugin
    other.plugin.said = lambda: other.said
    other.number = 50
    assert other.ask("look", A).endswith(pictures.told(1)) and len(other.sent) == 2


def test_new_ones_that_hermes_takes_out_by_itself_are_not_lost_in_silence(tmp_path):
    """Once a provider said that the model sees no pictures at all, Hermes takes them out before anybody is asked."""
    here, said_ = pictures.Pictures(tmp_path), {"pictures": 1}
    here.said = lambda: said_
    with pytest.raises(Downstream):
        here.execution(request={"messages": [user("look", A)]}, next_call=lambda _: (_ for _ in ()).throw(Downstream()),
                       turn_id="1", session_id="s")
    here.execution(request={"messages": [user("look")]}, next_call=lambda _: good(), turn_id="1", session_id="s")
    here._turns["1"].new, _ = {"x"}, here.answer(response_text="fine", turn_id="1")
    changed = here.request(request={"messages": [user("and at this")]}, turn_id="2", session_id="s")
    assert pictures.WITHOUT in words(changed["request"])
    here.execution(request={"messages": [user("look")]}, next_call=lambda _: good(), turn_id="2", session_id="s")
    assert here.answer(response_text="fine", turn_id="2").endswith(pictures.for_now(1))
    said_["pictures"] = 0
    assert here.request(request={"messages": [user("text")]}, turn_id="3", session_id="s") is None
    # Where another model describes them to this one, there is none in the request either, and all is well.
    other = pictures.Pictures(tmp_path / "other", lambda: {"pictures": 1})
    assert other.request(request={"messages": [user("look")]}, turn_id="1", session_id="s") is None
    assert other.answer(response_text="fine", turn_id="1") is None


def test_one_there_was_no_room_for_the_second_time_is_not_to_blame(tmp_path):
    room = {"room": 2 * len(A), "pictures": 0}
    here = pictures.Pictures(tmp_path, lambda: room)
    turn = {"turn_id": "t", "session_id": "s"}

    def fails(request):
        raise Downstream() from Refused(503)
    request = {"messages": [user("look", A, B)]}
    assert here.request(request=request, **turn) is None
    with pytest.raises(Downstream):
        here.execution(request=request, next_call=fails, **turn)
    here._carried = len(A)                                              # another conversation's
    changed = here.request(request=request, **turn)["request"]
    assert len(urls(changed)) == 1
    here.execution(request=changed, next_call=lambda _: good(), **turn)
    assert here.answer(response_text="fine", turn_id="t") == f"fine\n\n{pictures.for_now(1)}"           # and it says so
    assert list(here._known.values()) == [pictures.State(taken=True)]


# ── room ─────────────────────────────────────────────────────────────────────────────────────────────

def test_no_more_goes_out_than_a_failed_request_may_take(tmp_path):
    hermes = Hermes(tmp_path, lambda request: good(), {"room": 3 * len(A)})
    for number, picture in enumerate((A, B, C)):
        hermes.ask(f"look {number}", picture)
    assert urls(hermes.sent[0]) == [A, B, C]
    hermes.said = {"room": 2 * len(A)}
    assert hermes.ask("text") == f"fine\n\n{pictures.for_now(1)}" and urls(hermes.sent[0]) == [B, C]
    assert pictures.NO_ROOM in words(hermes.sent[0])
    others = Hermes(tmp_path, None)
    others.plugin = hermes.plugin
    at_once = {}

    def provider(request):                      # while it is asked, another conversation asks
        others.provider = lambda request: good()
        at_once["text"] = others.ask("and look", A)
        return good()
    hermes.provider = provider
    hermes.said = {"room": 2 * len(A) + 10}
    hermes.ask("text")
    assert at_once["text"].endswith(pictures.for_now(1)) and urls(others.sent[0]) == []
    assert pictures.NO_ROOM in words(others.sent[0])
    hermes.provider, hermes.said = lambda request: good(), {}
    assert hermes.ask("text") == "fine" and urls(hermes.sent[0]) == [A, B, C]           # none of them is out


# ── what a request looks like ────────────────────────────────────────────────────────────────────────

SHAPES = {
    "chat completions": lambda url: {"messages": [{"role": "user", "content": [
        {"type": "text", "text": "look"}, {"type": "image_url", "image_url": {"url": url}}]}]},
    "responses": lambda url: {"input": [{"role": "user", "content": [
        {"type": "input_text", "text": "look"}, {"type": "input_image", "image_url": url}]}]},
    "anthropic": lambda url: {"messages": [{"role": "user", "content": [
        {"type": "text", "text": "look"},
        {"type": "image", "source": {"type": "base64", "media_type": "image/png", "data": url[22:]}}]}]},
    "bedrock": lambda url: {"messages": [{"role": "user", "content": [
        {"text": "look"}, {"image": {"format": "png", "source": {"bytes": url.encode()}}}]}]},
}


@pytest.mark.parametrize("shape", SHAPES)
def test_every_kind_of_request_loses_the_picture_and_keeps_the_text(tmp_path, shape):
    here, route = pictures.Pictures(tmp_path), {"provider": "p", "base_url": "u", "model": "m"}
    first = SHAPES[shape](A)
    assert here.request(request=first, turn_id="1", session_id="s", **route) is None

    def fails(request):
        raise Downstream() from Refused(400)
    with pytest.raises(Downstream) as failed:
        here.execution(request=first, next_call=fails, turn_id="1", session_id="s", **route)
    assert here.classify(error=failed.value.__cause__, status_code=400) == {"reason": "image_corrupt"}
    here.execution(request={"messages": []}, next_call=lambda request: good(), turn_id="1", session_id="s", **route)
    after = {**SHAPES[shape](A), "max_tokens": 5}
    (after.get("messages") or after["input"]).append({"role": "user", "content": "text"})
    changed = here.request(request=after, turn_id="2", session_id="s", **route)["request"]
    message, _ = changed.get("messages") or changed["input"]
    (part,) = message["content"]
    assert part["text"] == f"look\n\n{pictures.OUT}" and changed["max_tokens"] == 5
    assert here.request(request=SHAPES[shape](B), turn_id="3", session_id="s", **route) is None


@pytest.mark.parametrize("request_", [None, {}, {"messages": None}, {"messages": [1, {"role": "user"}, {"role": "user", "content": [
    None, "x", {"type": "tool_result", "content": "y"}, {"type": "image_url"}, {"type": "file", "image": "z"}]}]}])
def test_what_is_no_picture_is_none(tmp_path, request_):
    here = pictures.Pictures(tmp_path)
    assert here.request(request=copy.deepcopy(request_), turn_id="1", session_id="s") is None
    assert here.execution(request=request_, next_call=lambda request: "x", turn_id="1", session_id="s") == "x"
    assert here.classify(error=ValueError(), status_code=400) is None and here.answer(response_text="x", turn_id="1") is None


@pytest.mark.parametrize("lies", ["not JSON", "[]", '{"a": 1}'])
def test_what_it_wrote_down_can_be_spoiled_and_unwritable(tmp_path, lies):
    file = tmp_path.joinpath(*pictures.PLACE)
    file.parent.mkdir(parents=True)
    file.write_text(lies, encoding="utf-8")
    hermes = Hermes(tmp_path, refusing())
    assert hermes.ask("look", A).endswith(pictures.told(1)) and hermes.ask("text") == "fine"
    file.unlink()
    file.mkdir()                                                        # now nothing can take its place
    assert hermes.ask("look", B).endswith(pictures.told(1)) and hermes.ask("text") == "fine"


def test_turns_that_hermes_does_not_end_do_not_pile_up(tmp_path):
    hermes = Hermes(tmp_path, lambda request: good())
    for number in range(5):
        hermes.ask(f"look {number}", A, ends=False)
    assert len(hermes.plugin._turns) == 1


def test_hermes_has_the_plugin_ask_for_the_room_of_this_very_turn(second):  # noqa: F811
    """Registered with the names Hermes has for it, and told by the relay what is so in the turn that asks."""
    assert set(second.hooks) == {"llm_request", "llm_execution", "transform_api_error_classification", "transform_llm_output",
                                 "on_session_end", "on_stream_delta"}
    limit = second.run.with_name("run.limit.json")
    limit.write_text(json.dumps([100 << 20, 1000]), encoding="utf-8")
    left = []

    def ask():
        request = {"messages": [user("look", "data:image/png;base64," + "x" * (99 << 20))]}
        with second.in_hermes():
            left.append(second.hooks["llm_request"](request=request, turn_id=str(len(left)), session_id="its own"))
    second.running.broker.meanwhile = ask
    second.turn(marked("look", key=second.running.key))
    assert left == [None]
    (second.run / "hermes" / "large").write_bytes(b"x" * (2 << 20))
    second.turn(marked("look", id="m2", key=second.running.key))
    assert pictures.NO_ROOM in left[1]["request"]["messages"][0]["content"][0]["text"]


def test_a_picture_is_known_for_the_conversation_the_turn_is_in(second):  # noqa: F811
    asked = {"request": {"messages": [user("look", A)]}, "session_id": "whatever Hermes calls it"}
    for number, session in enumerate(("s1", "s2", "s1")):
        with second.in_hermes(session), pytest.raises(Stopped):
            second.hooks["llm_request"](**asked, turn_id=str(number))
            second.hooks["llm_execution"](**asked, turn_id=str(number), next_call=stopped)
    assert len(json.loads((second.run / "hermes").joinpath(*pictures.PLACE).read_text(encoding="utf-8"))["on_the_way"]) == 2


# ── what turns leave ─────────────────────────────────────────────────────────────────────────────────

FAILED = ("hermes/sessions/request_dump_s_20261226_003030_1.json", "hermes/sessions/.request_dump_s_20261226_003030_1_ab12cd.tmp")
PASSING = ("hermes/cache/images/api_" + "0" * 32 + ".png", "hermes/cache/images/api_" + "0" * 32 + ".png.17.tmp",
           "hermes/image_cache/api_" + "1" * 32 + ".jpg", "hermes/cache/documents/native-inputs/.capture-ab12",
           "hermes/document_cache/native-inputs/.capture-ab12", "hermes/cache/vision/temp_image_1.img", "tmp/hermes_shrink_1.jpg",
           "tmp/anthropic_image_1.png")
KEPT = ("hermes/state.db", "hermes/state.db-wal", "hermes/sessions/sessions.json", "hermes/sessions/s.jsonl",
        "hermes/sessions/my_request_dump_s.json", "hermes/cache/documents/native-inputs/" + "a" * 64 + "/api_" + "0" * 32 + ".png",
        "hermes/cache/images/img_1.png", "hermes/config.yaml", "tmp/other", "hermes/logs/agent.log")


def laid(run, *names):
    for name in names:
        (run / name).parent.mkdir(parents=True, exist_ok=True)
        (run / name).write_text(name, encoding="utf-8")


def lies(run, names):
    return [name for name in names if os.path.lexists(run / name)]


def test_what_nobody_reads_is_taken_away_and_nothing_else(tmp_path, caplog):
    laid(tmp_path, *FAILED, *PASSING, *KEPT)
    (tmp_path / "hermes/sessions/request_dump_folder.json").mkdir()
    leftovers.clear(tmp_path)
    assert lies(tmp_path, FAILED) == [] and lies(tmp_path, PASSING) == list(PASSING)
    leftovers.clear(tmp_path, nobody_at_work=True)
    assert lies(tmp_path, PASSING) == [] and lies(tmp_path, KEPT) == list(KEPT)
    assert (tmp_path / "hermes/sessions/request_dump_folder.json").is_dir() and not caplog.records


def test_nothing_is_made_where_there_is_nothing(tmp_path, caplog):
    leftovers.clear(tmp_path / "run", nobody_at_work=True)
    (tmp_path / "run").mkdir()
    leftovers.clear(tmp_path / "run", nobody_at_work=True)
    assert list((tmp_path / "run").iterdir()) == [] and not caplog.records


@posix
@pytest.mark.parametrize("which", [".", "hermes", "hermes/sessions", "hermes/cache", "hermes/cache/images"])
def test_no_link_leads_it_out_of_the_folder(tmp_path, which):
    outside, run = tmp_path / "outside", tmp_path / "run"
    laid(outside, *FAILED, *PASSING)
    link = run / which
    link.parent.mkdir(parents=True, exist_ok=True)
    link.symlink_to(outside / which)
    leftovers.clear(run, nobody_at_work=True)
    assert lies(outside, FAILED + PASSING) == [*FAILED, *PASSING]


@posix
def test_a_link_in_the_place_of_such_a_file_goes_and_what_it_leads_to_stays(tmp_path):
    laid(tmp_path, "the operator's")
    (tmp_path / "run/hermes/sessions").mkdir(parents=True)
    (tmp_path / "run/hermes/sessions/request_dump_x.json").symlink_to(tmp_path / "the operator's")
    leftovers.clear(tmp_path / "run")
    assert lies(tmp_path, ["the operator's"]) and not lies(tmp_path / "run/hermes/sessions", ["request_dump_x.json"])


def test_every_turn_ends_with_nothing_left(second):  # noqa: F811
    second.running.broker.meanwhile = lambda: laid(second.run, *FAILED, *PASSING, *KEPT)
    assert second.turn(marked("hello", key=second.running.key)) == "heard: hello"
    assert lies(second.run, FAILED + PASSING) == [] and lies(second.run, KEPT) == list(KEPT)
    second.running.broker.breaks = True                                 # the broker ends in the middle
    second.turn(marked("hello", id="m2", key=second.running.key))
    assert lies(second.run, FAILED + PASSING) == []


def test_what_a_turn_at_work_needs_stays_for_as_long(second):  # noqa: F811
    at_work, over = threading.Event(), threading.Event()

    def slowly():
        second.running.broker.meanwhile = None
        laid(second.run, *FAILED, *PASSING)
        at_work.set()
        assert over.wait(30)
    second.running.broker.meanwhile = slowly
    first = threading.Thread(target=second.turn, args=(marked("slow", key=second.running.key),))
    first.start()
    assert at_work.wait(30)
    second.turn(marked("quick", id="m2", key=second.running.key), session="s2")
    assert lies(second.run, FAILED) == [] and lies(second.run, PASSING) == list(PASSING)
    over.set()
    first.join(30)
    assert lies(second.run, PASSING) == []


def test_what_a_killed_gateway_left_is_gone_before_the_profile_is_weighed(world, monkeypatch):  # noqa: F811
    from unit.test_second_hermes import applied

    applied(world)
    run = profiles.member_folder(world.root, "members") / "run"
    laid(run, *FAILED, *PASSING)
    seen = threading.Event()
    left = []
    monkeypatch.setattr(relay.Hold, "keep", lambda self, asked=None: (left.append(lies(run, FAILED + PASSING)), seen.set(), {})[2])
    monkeypatch.setattr(relay.withdraw, "INTERVAL", 0.05)
    here = relay.start(world.root)
    try:
        assert seen.wait(10) and left[0] == []
        laid(run, *FAILED)                                              # a turn that nobody waited for any more
        until = time.monotonic() + 10
        while lies(run, FAILED) and time.monotonic() < until:
            time.sleep(0.05)
        assert lies(run, FAILED) == []
    finally:
        relay.stop(world.root)
        here.thread.join(10)


# ── what the relay says of a turn ────────────────────────────────────────────────────────────────────

def test_the_plugin_there_hears_of_a_turn_that_ended_without_a_word(second):  # noqa: F811
    told = []
    second.running.broker.meanwhile = lambda: told.append(json.loads(
        (second.place / history_tool.file_name("s1")).read_text(encoding="utf-8")))
    turns = iter(range(100))

    def turn(answer):
        second.running.broker.answer = answer
        assert second.turn(marked("hello", id=f"n{next(turns)}", key=second.running.key))
        assert told[-1]["unanswered"] in ("", told[-1]["by"])
        return bool(told[-1]["unanswered"])
    assert turn(REFUSALS["too_long"]) is False and turn(REFUSALS["ended"]) is True and turn(REFUSALS["failed"]) is True
    assert turn("heard") is False and turn("heard") is False
    assert told[0]["room"] is None and told[0]["pictures"] == 0         # nobody has said yet how much it may hold


@pytest.mark.parametrize("ends, silent", [(relay.GivenUp, False), (RuntimeError, True)])
def test_a_turn_somebody_gave_up_was_not_silent(second, monkeypatch, ends, silent):  # noqa: F811
    told = []
    second.running.broker.meanwhile = lambda: told.append(json.loads(
        (second.place / history_tool.file_name("s1")).read_text(encoding="utf-8")))

    async def over(*_args):
        raise ends
    with monkeypatch.context() as first:
        first.setattr(relay.Relay, "_ask", over)
        try:
            second.turn(marked("hello", key=second.running.key))
        except Exception:  # noqa: BLE001 -- of GivenUp the one who asked gets no end of the answer
            pass
    second.turn(marked("hello", id="m2", key=second.running.key))
    assert [said_["unanswered"] for said_ in told] == [told[0]["by"] if silent else ""]


def test_a_turn_somebody_stopped_goes_along_and_has_not_failed(second, monkeypatch):  # noqa: F811
    told = []
    second.running.broker.meanwhile = lambda: told.append(json.loads(
        (second.place / history_tool.file_name("s1")).read_text(encoding="utf-8")))

    async def over(*_args):
        raise relay.GivenUp
    with monkeypatch.context() as first:
        first.setattr(relay.Relay, "_ask", over)
        try:
            second.turn(marked("hello", user=BEN, key=second.running.key))
        except Exception:  # noqa: BLE001 -- the one who asked gets no end of the answer
            pass
    second.turn(marked("hello", id="m2", key=second.running.key))
    assert [(len(said_["by"].split()), said_["along"], said_["unanswered"]) for said_ in told] == [(2, [], "")]


def test_the_plugin_there_hears_who_wrote_what_the_model_is_asked(second):  # noqa: F811
    """Under a name that is always the same and tells nobody who it is. Hermes puts a message that got no answer to the next one,
    so what comes of that is both of theirs."""
    told = []
    second.running.broker.meanwhile = lambda: told.append(json.loads(
        (second.place / history_tool.file_name("s1")).read_text(encoding="utf-8")))
    turns = iter(range(100))

    def turn(user_, answer="heard"):
        second.running.broker.answer = answer
        assert second.turn(marked("hello", user=user_, id=f"n{next(turns)}", key=second.running.key))
        return told[-1]["by"]
    ann, ben = turn(ANN), turn(BEN)
    assert ann and ben and ann != ben and (turn(ANN), turn(BEN)) == (ann, ben)
    assert not any(user_ in json.dumps(told) for user_ in (ANN, BEN))
    assert turn(BEN, REFUSALS["failed"]) == ben
    both = turn(ANN, REFUSALS["too_long"])
    assert both == " ".join(sorted((ann, ben))) and turn(BEN) == both == told[-1]["unanswered"]
    assert told[-1]["along"] == [ben, both]
    turn(ANN)
    assert turn(BEN, REFUSALS["not_ready"]) == ben and turn(ANN) == ann         # that one never reached Hermes
    assert told[-1]["along"] == [] and turn(BEN, REFUSALS["failed"]) == ben and turn(ANN, REFUSALS["not_ready"]) == both
    assert turn("970000000000000123").count(" ") == 1 and told[-1]["along"] == [ben]        # and that one leaves what was
    assert (turn(ANN), turn(BEN)) == (ann, ben) and told[-1]["unanswered"] == "" and told[-1]["along"] == []


def test_it_hears_how_many_pictures_came_with_the_message_and_how_long_a_turn_may_take(second, monkeypatch):  # noqa: F811
    told = []
    second.running.broker.meanwhile = lambda: told.append(json.loads(
        (second.place / history_tool.file_name("s1")).read_text(encoding="utf-8")))
    monkeypatch.setattr(attachments, "content", lambda text, attached, beside: [user(text, A, B)])
    second.turn(marked("look", key=second.running.key))
    assert told[0]["pictures"] == 2 and told[0]["seconds"] == 300
    monkeypatch.setattr(relay, "broker_settings", lambda root: {"member_turn_seconds": 77})
    second.turn(marked("look", key=second.running.key))
    assert told[1]["seconds"] == 77


def test_the_history_is_there_beside_it(second):  # noqa: F811
    second.facts["m1"] = facts(author=ANN)
    second.turn(marked("hello", key=second.running.key))
    assert second.answers[0]["count"] == 3


def test_half_for_new_pictures_and_all_for_those_on_their_way(tmp_path):
    run = tmp_path / "run"
    assert attachments.space(run) is None
    laid(run, "file")
    run.with_name("run.limit.json").write_text("[100000000, 10]", encoding="utf-8")
    space = attachments.space(run)
    assert 0 < space.has < 100_000 and space.spare == 100_000_000 - space.has
    assert space.room == (50_000_000 - space.has) // attachments.KEPT
    run.with_name("run.limit.json").write_text("spoiled", encoding="utf-8")
    assert (attachments.space(run).room, attachments.space(run).spare) == (0, 0)


# ── a picture that Hermes would have to unpack, to make it smaller ───────────────────────────────────

class Apart:
    """In the place of the processes (:mod:`dsp.second.smaller`): what comes of each picture is up to the test. ``asked``: which ones, and
    how much time each had."""

    def __init__(self, comes):
        self.comes, self.asked, self.seconds, self.there, self.then = comes, [], [], True, lambda: None

    def smaller(self, part, picture, how, over, seconds):
        url = picture.decode()
        self.asked.append(url)
        self.seconds.append(seconds)
        self.then()
        assert how == {"max_dimension": 8000}
        came = self.comes.get(url, "smaller")
        if came == "smaller":
            return smaller.Done({**part, "image_url": {"url": url + "smaller"}}, False)
        return smaller.Done(failed=came != "fine", crowded=came == "crowded")


@pytest.fixture
def shrinks(tmp_path, called):
    """A conversation with a model that refuses each of A, B and C as too large until it is smaller."""
    called.reason, called.retryable = "image_too_large", False
    hermes = Hermes(tmp_path, refusing(A, B, C), {"seconds": 300})
    hermes.shrinks, hermes.plugin.apart = True, Apart({})
    return hermes


def test_one_that_cannot_be_made_smaller_costs_itself_and_no_other(shrinks):
    shrinks.plugin.apart.comes = {B: "failed"}
    answer = shrinks.ask("look", A, B, C)
    assert [urls(sent) for sent in shrinks.sent] == [[A, B, C], [A + "smaller", C + "smaller"]] and pictures.OUT in words(shrinks.sent[1])
    assert answer == f"fine\n\n{pictures.too_large(1)}" and "with fewer pixels" in answer
    del shrinks.plugin.apart.asked[:]
    assert shrinks.ask("and now") == "fine"             # Hermes keeps them as they came, and begins with these each time
    assert [urls(sent) for sent in shrinks.sent] == [[A, C], [A + "smaller", C + "smaller"]]
    assert shrinks.plugin.apart.asked == [A, C]         # and not the one that is out, which takes as long each time


def test_where_none_can_be_made_smaller_there_is_an_answer_without_any(shrinks):
    shrinks.plugin.apart.comes = dict.fromkeys((A, B), "failed")
    assert shrinks.ask("look", A, B) == f"fine\n\n{pictures.too_large(2)}"
    assert [len(urls(sent)) for sent in shrinks.sent] == [2, 0]
    assert shrinks.ask("and now") == "fine" and [len(urls(sent)) for sent in shrinks.sent] == [0]


def test_one_that_cannot_be_made_smaller_is_out_though_the_others_are_refused_as_well(shrinks):
    """What the request after it comes to says nothing about that one. Else it would be tried with every message, and take its time."""
    shrinks.plugin.apart.comes = {A: "failed", B: "fine"}
    assert shrinks.ask("look", A, B, C) == f"fine\n\n{pictures.told(2)}\n\n{pictures.too_large(1)}"
    assert [len(urls(sent)) for sent in shrinks.sent] == [3, 2, 0]
    assert shrinks.ask("and now") == "fine" and [len(urls(sent)) for sent in shrinks.sent] == [0]


def test_after_that_its_sender_is_as_patient_as_before(shrinks, called):
    """It was this picture. Where the provider is down for a moment then, Hermes gets to wait and to try it again, with the others."""
    shrinks.plugin.apart.comes = {B: "failed"}
    shrinks.ask("look", A, B)
    shrinks.provider, called.reason, called.retryable = once(Refused(503)), "overloaded", True
    assert shrinks.ask("text") == "fine" and [len(urls(sent)) for sent in shrinks.sent] == [1, 1]


def test_one_that_others_had_no_room_for_is_there_with_the_next_message(shrinks):
    shrinks.plugin.apart.comes = {A: "crowded", B: "failed"}
    assert shrinks.ask("look", A, B, C) == f"fine\n\n{pictures.too_large(1)}\n\n{pictures.for_now(1)}"
    shrinks.plugin.apart.comes = {}
    assert shrinks.ask("and now") == "fine" and urls(shrinks.sent[-1]) == [A + "smaller", C + "smaller"]


def test_one_that_was_taken_before_is_not_out_for_good(shrinks):
    """Whatever it is that keeps it from being made smaller this time."""
    shrinks.ask("look", A)
    shrinks.plugin.apart.comes = {A: "failed"}
    assert shrinks.ask("and this") == f"fine\n\n{pictures.for_now(1)}"
    shrinks.plugin.apart.comes = {}
    assert shrinks.ask("again") == "fine" and urls(shrinks.sent[-1]) == [A + "smaller"]


def test_the_same_picture_twice_is_one(shrinks):
    shrinks.plugin.apart.comes = {A: "failed"}
    assert shrinks.ask("look", A, A) == f"fine\n\n{pictures.too_large(1)}"


def test_where_all_are_as_they_should_be_hermes_does_what_it_does_then(shrinks):
    """It asks another model, where there is one. Else there is an answer without them, as where the smaller ones are refused as well."""
    shrinks.plugin.apart.comes, shrinks.plugin.others = {A: "fine"}, 1
    assert shrinks.ask("look", A) is None
    shrinks.plugin.others = 0
    assert shrinks.ask("look", A) == f"fine\n\n{pictures.told(1)}" and urls(shrinks.sent[-1]) == []
    shrinks.provider = refusing()
    shrinks.plugin.apart.comes = {}
    assert shrinks.ask("look", B) == f"fine\n\n{pictures.told(1)}" and urls(shrinks.sent[-1]) == []


def test_where_all_are_as_they_should_be_they_are_not_sent_once_more_as_they_are(shrinks):
    shrinks.plugin.apart.comes = {A: "fine"}
    assert shrinks.ask("look", A) == f"fine\n\n{pictures.told(1)}" and [urls(sent) for sent in shrinks.sent] == [[A], []]


def test_pictures_have_half_of_what_is_left_of_the_turn_and_each_its_part(shrinks, monkeypatch):
    """What one does not need goes to those after it, and what they all take is never all there is: an answer is to be written after
    that."""
    now = [1000.0]
    monkeypatch.setattr(pictures, "time", SimpleNamespace(monotonic=lambda: now[0]))
    refuses = shrinks.provider

    def slow(request):
        now[0] += 100
        return refuses(request)

    def takes():
        now[0] += 10
    shrinks.provider, shrinks.plugin.apart.then = slow, takes
    shrinks.ask("look", A, B, C)
    assert shrinks.plugin.apart.seconds == [100 / 3, 90 / 2, 80]        # of 200 that are left of 300
    shrinks.said.pop("seconds")
    del shrinks.plugin.apart.seconds[:]
    shrinks.ask("look")
    assert shrinks.plugin.apart.seconds == [float("inf")] * 3           # nobody has said how long one may take


def test_nobody_waits_any_more_so_nothing_is_said_of_the_pictures(shrinks):
    waits = [True]
    shrinks.said["still"], shrinks.plugin.apart.then = lambda: waits[0], lambda: waits.__setitem__(0, False)
    shrinks.plugin.apart.comes = {A: "failed"}
    assert shrinks.ask("look", A, B) is None and shrinks.plugin.apart.asked == [A]
    waits[0], shrinks.plugin.apart.then = True, lambda: None
    shrinks.plugin.apart.comes = {}
    assert shrinks.ask("once more") == "fine" and len(urls(shrinks.sent[-1])) == 2


def test_a_picture_that_its_provider_fetches_is_not_looked_at(shrinks):
    messages = [user("look", "https://example.com/a.png", A)]
    assert shrinks.plugin.smaller(messages, max_dimension=8000) is True
    assert shrinks.plugin.apart.asked == [A] and urls({"messages": messages}) == ["https://example.com/a.png", A + "smaller"]


def test_whoever_else_asks_hears_as_from_hermes_that_it_is_no_use(shrinks):
    """Without a turn there is nobody to leave a picture out for."""
    shrinks.plugin.apart.comes = {A: "failed"}
    assert shrinks.plugin.smaller([user("look", A)], max_dimension=8000) is False
    assert shrinks.plugin.smaller([user("look", A, B)], max_dimension=8000) is True


def test_where_it_is_not_known_which_is_which_it_is_those_that_look_as_before(shrinks):
    """Hermes sends another number of pictures than it has in the conversation."""
    shrinks.plugin.apart.comes = {B: "failed"}
    smaller_ = shrinks.plugin.smaller
    shrinks.plugin.smaller = lambda messages, **how: smaller_([user("x", C), *messages], **how)
    assert shrinks.ask("look", A, B) == f"fine\n\n{pictures.too_large(1)}" and urls(shrinks.sent[-1]) == [A + "smaller"]


def test_it_takes_the_place_of_hermes_own_where_hermes_loads_it(tmp_path, monkeypatch):
    put = []
    monkeypatch.setattr(smaller.Apart, "take_over", lambda self, *both: put.append(both))
    here = pictures.register(SimpleNamespace(register_middleware=lambda *_: None, register_hook=lambda *_: None), tmp_path, dict)
    logging.getLogger().removeHandler(here.memory)
    assert put == [(here.smaller, here.as_png)]


def test_a_hermes_that_does_it_in_another_way_does_not_get_to_do_it(shrinks):
    shrinks.plugin.apart.there = False
    assert shrinks.ask("look", A) == f"fine\n\n{pictures.too_large(1)}"
    assert [len(urls(sent)) for sent in shrinks.sent] == [1, 0] and not shrinks.plugin.apart.asked


@pytest.mark.parametrize("asks", [
    lambda smaller_, messages: smaller_(messages, {"max_dimension": 8000}),             # as it does not know them
    lambda smaller_, messages: smaller_(max_dimension=8000),
    lambda smaller_, messages: smaller_(messages, max_dimension=8000, notify=print)])   # nothing that can be handed on
def test_a_hermes_that_asks_for_it_in_another_way_gets_an_answer_without_the_pictures(shrinks, monkeypatch, asks, caplog):
    """And no failure of the plugin's, which would be all that whoever wrote gets. What it was is in the log."""
    smaller_, shrinks.plugin.apart = shrinks.plugin.smaller, smaller.Apart(memory.Memory(), lambda picture, at_most=True: 1)
    shrinks.plugin.apart.there = True
    monkeypatch.setattr(smaller.subprocess, "Popen", None)
    shrinks.plugin.smaller = lambda messages, **how: asks(smaller_, messages)
    assert shrinks.ask("look", A, B) == f"fine\n\n{pictures.too_large(2)}"
    assert [len(urls(sent)) for sent in shrinks.sent] == [2, 0] and "Error" in caplog.text
    assert shrinks.ask("and now") == "fine" and [len(urls(sent)) for sent in shrinks.sent] == [0]


def test_what_goes_wrong_with_one_costs_none_that_is_smaller_already(shrinks):
    shrinks.plugin.apart.comes = type("", (dict,), {"get": lambda self, url, other: other if url == A else 1 / 0})()
    assert shrinks.ask("look", A, B, C) == f"fine\n\n{pictures.too_large(2)}"
    assert [urls(sent) for sent in shrinks.sent] == [[A, B, C], [A + "smaller"]]


@pytest.mark.parametrize("error", [(MemoryError,), (RuntimeError, "can't start new thread")])
def test_where_there_is_no_memory_left_that_is_not_the_pictures_fault(shrinks, error):
    def then():
        raise error[0](*error[1:])                      # a new one each time, as it holds the pictures for as long as it is there
    shrinks.plugin.apart.then = then
    assert shrinks.ask("look", A) == f"fine\n\n{pictures.for_now(1)}"
    shrinks.plugin.apart.then = lambda: None
    assert shrinks.ask("and now") == "fine" and urls(shrinks.sent[-1]) == [A + "smaller"]


def test_without_a_turn_that_is_no_use_either(shrinks):
    assert shrinks.plugin.smaller("nothing", 1) is False


@pytest.mark.parametrize("webp, pixels, more", [
    (b"RIFF\0\0\0\0WEBPVP8X\x0a\0\0\0\0\0\0\0" + (16382).to_bytes(3, "little") + (99).to_bytes(3, "little") + b"VP8 ", 16383 * 100, 2),
    (b"RIFF\0\0\0\0WEBPVP8X\x0a\0\0\0\x10\0\0\0" + (16382).to_bytes(3, "little") + (99).to_bytes(3, "little"), 16383 * 100, 5),
    (b"RIFF\0\0\0\0WEBPVP8L\0\0\0\0\x2f" + (16382 | 99 << 14).to_bytes(4, "little") + b"\0" * 5, 16383 * 100, 2),
    (b"RIFF\0\0\0\0WEBPVP8L\0\0\0\0\x2f" + (16382 | 99 << 14 | 1 << 28).to_bytes(4, "little") + b"\0" * 5, 16383 * 100, 5),
    (b"RIFF\0\0\0\0WEBPVP8 \0\0\0\0\0\0\0\x9d\x01\x2a" + (16383 | 1 << 14).to_bytes(2, "little") + (100).to_bytes(2, "little"),
     16383 * 100, 2)])
def test_a_webp_is_measured_without_its_decoder(webp, pixels, more):
    """That takes eight bytes for each pixel to say how many there are."""
    assert memory.unpacks(webp, False) == pixels * memory.WEBP + len(webp) * memory.WRITTEN == pixels * 17 + len(webp) * 16
    assert memory.unpacks(webp) == memory.unpacks(webp, False) + pixels * more + (1 << 20)
    text = b"data:image/webp;base64," + base64.b64encode(webp)
    assert memory.unpacks(text) == memory.unpacks(base64.b64encode(webp)) == memory.unpacks(webp)


def test_one_that_cannot_even_be_read_for_want_of_memory_does_not_fit(monkeypatch):
    def none(_text):
        raise MemoryError
    monkeypatch.setattr(memory.base64, "b64decode", none)
    assert memory.unpacks(A.encode()) == float("inf")


def takes(data):
    """What each pixel takes, and how many there are, of what the plugin says."""
    head = memory._beginning(data)
    return head.width * head.height, head.each


def test_a_thin_picture_counts_as_what_hermes_makes_of_it():
    """It halves both sides, and none below 64: so it makes a column of pixels wider, and as much higher."""
    each = memory.PNG + memory.WRITTEN
    for size, there in (((1, 1000), 64 * 64_000 * each), ((1000, 32), 64 * 2000 * each), ((64, 1000), 64_000 * memory.PNG),
                        ((8000, 8000), 64_000_000 * memory.PNG)):
        data = png(size)
        assert memory.unpacks(data) == there + len(data) * memory.WRITTEN, size
        assert isinstance(memory.unpacks(data), int)


def test_a_file_that_says_its_size_twice_or_not_is_not_measured():
    """Which of them counts is up to whoever reads it."""
    for sizes in ((5, 5), (9000, 9000)), ((9000, 9000), (5, 5)), (), ((0, 5),), ((5, 0),):
        assert memory.unpacks(png(*sizes)) == float("inf"), sizes
    small, large = frame(0xc0, 10, 10), frame(0xc0, 9000, 9000)
    for frames in small + large, large + small, small + small, b"", frame(0xc0, 0, 10), frame(0xc0, 10, 0):
        assert memory.unpacks(b"\xff\xd8" + frames + PASS) == float("inf"), frames


def test_how_transparent_a_png_is_and_how_large_the_first_picture_of_a_gif():
    assert takes(png((100, 100), colours=6)) == (10_000, memory.WITH_ALPHA) == takes(png((100, 100), colours=4))
    assert takes(png((100, 100), colours=0)) == takes(png((100, 100), colours=3)) == (10_000, memory.PNG)
    assert memory.unpacks(png((100, 100), colours=5)) == float("inf")
    gif = b"GIF89a" + struct.pack("<HHBBB", 10, 20, 0x80, 0, 0) + b"\1" * 6 + b"\x21\xfe\x02ab\x01c\0" + b"\x21\xf9\x04abcd\0" + b"\x2c"
    assert takes(gif + struct.pack("<HHHHB", 5, 6, 7000, 8000, 0)) == (7005 * 8006, memory.OTHER)
    assert takes(gif + struct.pack("<HHHHB", 0, 0, 1, 1, 0)) == (200, memory.OTHER)


def part(kind, data=b"ab"):
    return bytes([0xff, kind]) + (len(data) + 2).to_bytes(2, "big") + data


def frame(kind, wide=100, high=50):
    return part(kind, struct.pack(">BHHB", 8, high, wide, 3) + b"\1\x11\0" * 3)


PASS = part(0xda) + b"\x01\xff\x00\xff\xd0\x02"


def test_the_passes_of_a_jpeg_are_counted_as_its_decoder_does():
    """Not one in a table or a remark, nor what a phone puts behind the picture."""
    start, end, remark = b"\xff\xd8", b"\xff\xd9", part(0xfe, b"\xff\xda\xff\xd9\xff\xc0")
    assert takes(start + remark + frame(0xc0) + remark + PASS + end + b"\0\2" + PASS * 500 + frame(0xc2)) == (5000, memory.OTHER)
    assert takes(start + frame(0xc0) + PASS + remark + PASS + end) == (5000, memory.IN_PASSES)
    assert takes(start + frame(0xc2) + PASS + end)[1] == takes(start + frame(0xca) + PASS)[1] == memory.IN_PASSES
    assert takes(start + frame(0xc1, 200, 200) + PASS) == takes(start + frame(0xc9, 200, 200) + PASS) == (40_000, memory.OTHER)
    assert takes(start + frame(0xc2) + PASS * memory.PASSES + end)[1] == memory.IN_PASSES
    assert memory.unpacks(start + frame(0xc2) + PASS * (memory.PASSES + 1) + end) == float("inf")


def test_a_jpeg_full_of_small_parts_is_measured_at_once_and_not_unpacked():
    """Pillow puts those together one by one, and took 25 seconds for each such file, in which nobody could stop it."""
    began = time.monotonic()
    full = b"\xff\xd8" + part(0xe1, b"Exif\0\0" + b"\0" * 10) * 365_000 + frame(0xc0, 16, 16) + PASS
    assert memory.unpacks(full) == float("inf") and time.monotonic() - began < 5
    assert memory.unpacks(b"\xff\xd8" + part(0xe2, b"x" * 60_000) * 100 + frame(0xc0, 16, 16) + PASS) < 1 << 30


@pytest.mark.parametrize("none", [b"https://example.org/a.png", b"data:image/png;base64,AAAA", b"data:image/png;base64,A", b"", b"\x89PNG", b"GIF89a", b"\xff\xd8\xff\xe0"])
def test_what_is_not_understood_does_not_fit(none):
    """However little of a picture there seems to be in it: what is said to take nothing is unpacked."""
    assert memory.unpacks(none) == float("inf")
