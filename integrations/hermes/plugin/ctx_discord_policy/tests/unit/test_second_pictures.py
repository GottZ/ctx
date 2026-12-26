"""What becomes of a picture the model does not take (``dsp.second.pictures``), of what failed turns leave behind
(``dsp.second.leftovers``), and what the relay does for both. Hermes is stood in for by :class:`Hermes`, which asks the plugin at
the places it does; with a real one: ``tests/second_hermes/test_refused_pictures.py``."""

from __future__ import annotations

import copy
import json
import os
import sys
import threading
import time
from types import ModuleType, SimpleNamespace

import pytest
from unit.test_second_brings import ANN, facts, marked, second  # noqa: F401  (fixtures)
from unit.test_second_hermes import running, said, world  # noqa: F401  (fixtures)

from dsp.broker.turns import REFUSALS
from dsp.second import attachments, history_tool, leftovers, pictures, profiles, relay

posix = pytest.mark.skipif(os.name != "posix", reason="links as POSIX has them")
A, B, C = ("data:image/png;base64," + letter * 400 for letter in "ABC")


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
        self.gives_up, self.waits = 3, lambda: None
        self.history, self.number = [], 0
        self.restart()

    def restart(self):
        self.plugin = pictures.Pictures(self.home, lambda: self.said)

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
        messages, failures = copy.deepcopy(self.history), 0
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
def test_trouble_that_may_pass_has_to_come_twice(tmp_path, status):
    """An outage of a few seconds can look the same. So this answer is without it, and the next message has it again."""
    hermes = Hermes(tmp_path, refusing(status=status))
    assert hermes.ask("look", A) == f"fine\n\n{pictures.for_now(1)}"
    assert [len(urls(request)) for request in hermes.sent] == [1, 1, 1, 0]                  # as often as Hermes would try
    assert hermes.ask("text") == f"fine\n\n{pictures.told(1)}" and len(hermes.sent) == 4
    assert hermes.ask("text") == "fine" and [len(urls(request)) for request in hermes.sent] == [0]


def test_the_second_time_it_is_the_one_that_was_there_the_first_time(tmp_path):
    hermes = Hermes(tmp_path, lambda request: good())
    hermes.ask("look", A)
    hermes.provider = refusing(B, status=503)
    assert hermes.ask("and at this", B).endswith(pictures.for_now(1))
    assert hermes.ask("text") == f"fine\n\n{pictures.told(1)}"
    assert hermes.ask("text") == "fine" and [urls(request) for request in hermes.sent] == [[A]]


def test_after_an_outage_everything_is_there_again(tmp_path):
    hermes = Hermes(tmp_path, lambda request: good())
    hermes.ask("look", A)
    hermes.provider = refusing(status=503)
    assert hermes.ask("and at this", B).endswith(pictures.for_now(1))
    hermes.provider = lambda request: good()
    assert hermes.ask("text") == "fine" and urls(hermes.sent[0]) == [A, B]
    hermes.provider = refusing(status=503)                              # months later: it does not count as the second time
    assert hermes.ask("text").endswith(pictures.for_now(2))


def test_it_stays_out_after_a_restart_and_whoever_sends_it_again_is_told_again(tmp_path):
    hermes = Hermes(tmp_path, refusing())
    hermes.ask("look", A)
    hermes.restart()
    assert hermes.ask("text") == "fine" and urls(hermes.sent[0]) == []
    assert hermes.ask("look again", A) == f"fine\n\n{pictures.told(1)}" and len(hermes.sent) == 1
    hermes.model = "another"                                                    # which may take it
    hermes.provider = lambda request: good()
    assert hermes.ask("and you") == "fine" and urls(hermes.sent[0]) == [A, A]


def test_the_one_before_it_stays(tmp_path):
    hermes = Hermes(tmp_path, refusing(B))
    assert hermes.ask("look", A) == "fine"
    assert hermes.ask("and at this", B).endswith(pictures.told(1))
    assert hermes.ask("text") == "fine" and urls(hermes.sent[0]) == [A]
    assert hermes.ask("and at that", C) == "fine" and urls(hermes.sent[0]) == [A, C]


def test_two_in_one_message_are_out_together(tmp_path):
    hermes = Hermes(tmp_path, refusing(B))
    assert hermes.ask("look", A, B).endswith(pictures.told(2)) and "2 pictures" in pictures.told(2)
    assert hermes.ask("text") == "fine" and urls(hermes.sent[0]) == []


def test_those_that_were_taken_before_are_out_where_nothing_else_can_be_the_reason(tmp_path):
    hermes = Hermes(tmp_path, lambda request: good())
    hermes.ask("look", A)
    hermes.ask("and at this", B)
    hermes.provider = refusing()
    assert hermes.ask("text").endswith(pictures.told(2)) and hermes.ask("text") == "fine" and urls(hermes.sent[0]) == []


def test_in_a_turn_of_several_requests_it_is_refused_once(tmp_path):
    hermes = Hermes(tmp_path, refusing())
    assert hermes.ask("look", A, calls=3).count("left out") == 1
    assert [len(urls(request)) for request in hermes.sent] == [1, 0, 0, 0]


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
        here.execution(request={"messages": [user("look", A)]}, next_call=lambda _: (_ for _ in ()).throw(Downstream()),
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
    hermes.provider, hermes.said = lambda request: good(), {"silent": True}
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
        request = {"messages": [user("look", url)]}
        assert hermes.plugin.request(request=request, **turn) is None
        try:
            hermes.plugin.execution(request=request, next_call=next_call, **turn)
        except Downstream:
            pass
    assert hermes.plugin.answer(response_text="fine", turn_id="t") is None
    assert hermes.plugin._known == {} and not hermes.plugin._on_the_way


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
    hermes.provider, hermes.said = lambda request: good(), {"silent": True}
    assert hermes.ask("text").endswith(pictures.told(1)) and urls(hermes.sent[0]) == []
    hermes.said = {}
    assert hermes.ask("text") == "fine" and urls(hermes.sent[0]) == []
    assert hermes.ask("look again", A) == "fine" and urls(hermes.sent[0]) == [A, A]     # which was not said to be bad
    assert hermes.ask("text") == "fine" and urls(hermes.sent[0]) == [A, A]


def test_where_it_is_as_silent_without_it_the_picture_was_not_the_reason(tmp_path):
    hermes = Hermes(tmp_path, stopped)
    for message, silent, sent in ((("look", A), False, [A]), (("text",), True, []), (("text",), True, [A])):
        hermes.said = {"silent": silent}
        with pytest.raises(Stopped):
            hermes.ask(*message)
        assert urls(hermes.sent[0]) == sent
    hermes.provider, hermes.said = lambda request: good(), {}
    assert hermes.ask("text") == "fine" and urls(hermes.sent[0]) == [A]


def test_those_that_were_there_before_are_out_after_silence_where_no_new_one_was(tmp_path):
    hermes = Hermes(tmp_path, lambda request: good())
    hermes.ask("look", A)
    hermes.provider = stopped
    with pytest.raises(Stopped):
        hermes.ask("and at this", B)
    hermes.provider, hermes.said = stopped, {"silent": True}
    with pytest.raises(Stopped):
        hermes.ask("text")
    assert urls(hermes.sent[0]) == [A]
    hermes.provider = lambda request: good()
    assert hermes.ask("text").endswith(pictures.told(2)) and urls(hermes.sent[0]) == []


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
    hermes.provider, hermes.waits, hermes.said = lambda request: good(), lambda: None, {"silent": True}
    assert hermes.ask("text") == "fine" and urls(hermes.sent[0]) == [A]


def test_nobody_is_told_of_one_that_is_sent_again_and_taken(tmp_path):
    hermes = Hermes(tmp_path, stopped)
    with pytest.raises(Stopped):
        hermes.ask("look", A)
    hermes.provider, hermes.said = lambda request: good(), {"silent": True}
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
    assert hermes.ask("text").endswith(pictures.told(1)) and urls(hermes.sent[0]) == []
    hermes.provider = lambda request: copy.deepcopy(answer) if len(hermes.sent) == 1 else good()
    hermes.ask("look", B, calls=2)                                      # Hermes asks once more by itself, and there it is
    assert hermes.ask("text") == "fine" and urls(hermes.sent[0]) == [B]


def test_an_old_picture_the_filter_stops_at_is_out_with_the_second_message_after(tmp_path):
    hermes = Hermes(tmp_path, lambda request: good())
    hermes.ask("look", A)
    hermes.provider = lambda request: SimpleNamespace(choices=[SimpleNamespace(
        finish_reason="content_filter", message=SimpleNamespace(content=None))]) if urls(request) else good()
    hermes.ask("something bad", calls=3)                                # that may have been the text
    hermes.ask("text")
    assert [urls(request) for request in hermes.sent] == [[A]]
    assert hermes.ask("text").endswith(pictures.told(1)) and urls(hermes.sent[0]) == []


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
    assert here.answer(response_text="fine", turn_id="2").endswith(pictures.told(1))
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
    assert here.answer(response_text="fine", turn_id="t") is None and here._known == {}


# ── room ─────────────────────────────────────────────────────────────────────────────────────────────

def test_no_more_goes_out_than_a_failed_request_may_take(tmp_path):
    hermes = Hermes(tmp_path, lambda request: good(), {"room": 3 * len(A)})
    for number, picture in enumerate((A, B, C)):
        hermes.ask(f"look {number}", picture)
    assert urls(hermes.sent[0]) == [A, B, C]
    hermes.said = {"room": 2 * len(A)}
    assert hermes.ask("text") == "fine" and urls(hermes.sent[0]) == [B, C] and pictures.NO_ROOM in words(hermes.sent[0])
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
    assert at_once["text"] == "fine" and urls(others.sent[0]) == [] and pictures.NO_ROOM in words(others.sent[0])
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
    changed = here.request(request={**SHAPES[shape](A), "max_tokens": 5}, turn_id="2", session_id="s", **route)["request"]
    (message,) = changed.get("messages") or changed["input"]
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
                                 "on_session_end"}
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
        return told[-1]["silent"]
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
    assert [said_["silent"] for said_ in told] == [silent]


def test_it_hears_how_many_pictures_came_with_the_message(second, monkeypatch):  # noqa: F811
    told = []
    second.running.broker.meanwhile = lambda: told.append(json.loads(
        (second.place / history_tool.file_name("s1")).read_text(encoding="utf-8")))
    monkeypatch.setattr(attachments, "content", lambda text, attached, beside: [user(text, A, B)])
    second.turn(marked("look", key=second.running.key))
    assert told[0]["pictures"] == 2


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
