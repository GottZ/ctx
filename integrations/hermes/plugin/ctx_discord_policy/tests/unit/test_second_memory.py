"""The memory of the second Hermes (``dsp.second.memory``): what a request leaves is gone with it, and one that has none left
ends. With a real one: ``tests/second_hermes``."""

from __future__ import annotations

import errno
import gc
import logging
import weakref
from types import SimpleNamespace

import pytest

from dsp.broker import second_hermes
from dsp.second import attachments, memory, pictures

TURN = {"turn_id": "t", "session_id": "s", "provider": "p", "base_url": "u", "model": "m", "api_call_count": 1}


class Text(dict):
    """A request one can see go."""


class Failure(Exception):
    status_code = 503


@pytest.fixture(autouse=True)
def collector():
    """Off: what goes, goes by itself, or because the plugin asked for it."""
    gc.collect()
    gc.disable()
    yield
    gc.enable()


def chain(callback, asked, provider):
    """What of ``hermes_cli/middleware.py:_run_execution_chain`` (0.23.2 to 1.1.1) holds the request."""
    kwargs = {"request": asked, **TURN}

    def call_at(index, payload):
        if index:
            return provider(payload)
        used = False

        def next_call(next_payload=None):
            nonlocal used
            assert not used
            used = True
            return call_at(index + 1, payload if next_payload is None else next_payload)
        return callback(**{**kwargs, "request": payload, "next_call": next_call})
    return call_at(0, kwargs["request"])


def good(_request):
    return SimpleNamespace(choices=[SimpleNamespace(finish_reason="stop", message=SimpleNamespace(content="fine"))])


def bad(_request):
    raise Failure


def request():
    return Text(messages=[{"role": "user", "content": [{"type": "image_url", "image_url": {"url": "data:image/png;base64,A"}}]}])


@pytest.mark.parametrize("provider", [good, bad])
def test_hermes_own_function_does_not_hold_the_request(tmp_path, monkeypatch, provider):
    monkeypatch.setattr(pictures, "tidy", lambda: None)
    here, asked = pictures.Pictures(tmp_path), request()
    gone = weakref.ref(asked)
    try:
        chain(here.execution, asked, provider)
    except Failure:
        pass
    del asked
    assert gone() is None and here._turns


@pytest.mark.parametrize("provider", [good, bad])
def test_what_holds_itself_after_a_request_is_gone_with_it(tmp_path, provider):
    """As each answer and its stream do in httpx. Of one that failed that is with the next, whoever's that is: it is still on its
    way to Hermes."""
    here, left = pictures.Pictures(tmp_path), []

    def with_a_stream(asked):
        answer, stream = Text(request=asked), Text()
        answer["stream"], stream["answer"] = stream, answer
        left.append(weakref.ref(answer))
        return provider(asked)
    for _ in range(3):
        try:
            chain(here.execution, request(), with_a_stream)
        except Failure:
            pass
    chain(here.execution, request(), good)
    assert [one() for one in left] == [None] * 3


def test_where_the_plugin_itself_fails_hermes_can_still_go_on_without_it(tmp_path, monkeypatch):
    """Then it asks what comes after the plugin by itself, and that is what would have been taken apart."""
    def fails(*_args):
        raise ValueError
    monkeypatch.setattr(pictures, "_pictures", fails)

    def holds_itself(asked):
        return holds_itself, asked

    def used(asked):
        return holds_itself(asked)
    with pytest.raises(ValueError):
        pictures.Pictures(tmp_path).execution(request=request(), next_call=used, **TURN)
    assert used(1)[1] == 1


def test_a_turn_that_goes_on_does_not_hold_what_failed_in_it(tmp_path):
    """A failure holds where it came up, and that is the whole request. It is known again all the same."""
    here, failure = pictures.Pictures(tmp_path), Failure()

    def fails(_request):
        raise failure
    for _ in range(3):
        with pytest.raises(Failure):
            chain(here.execution, request(), fails)
    assert here.classify(error=Failure(), status_code=503) is None
    assert here.classify(error=failure, status_code=503) == {"reason": "image_corrupt"}
    gone = weakref.ref(failure)
    del failure, fails
    gc.collect()
    assert gone() is None and here._turns["t"].failed


def test_what_hermes_consists_of_is_looked_through_once(monkeypatch):
    calls = []
    monkeypatch.setattr(memory, "_first", memory.threading.Lock())
    monkeypatch.setattr(memory, "gc", SimpleNamespace(collect=lambda: calls.append("collect"), freeze=lambda: calls.append("freeze")))
    memory.tidy()
    memory.tidy()
    assert calls == ["collect", "freeze", "collect"]


def test_only_a_function_that_holds_itself_is_cut():
    def other():
        return 1

    def call():
        return other()
    empty = lambda: later  # noqa: E731, F821
    memory.cut(call)
    memory.cut(empty)
    memory.cut(None)
    assert call() == 1
    later = 2
    assert empty() == 2


# ── none left ────────────────────────────────────────────────────────────────────────────────────────

def caused(by, inner):
    try:
        try:
            raise inner
        except BaseException as exc:
            raise by from exc
    except BaseException as exc:
        return exc


@pytest.mark.parametrize("error, so", [
    (MemoryError(), True), (RuntimeError("can't start new thread"), True), (OSError(errno.ENOMEM, "Cannot allocate memory"), True),
    (caused(ValueError("connection error"), MemoryError()), True), (ExceptionGroup("two", [ValueError(), MemoryError()]), True),
    (RuntimeError("Invalid content: can't start new thread"), False), (ValueError("can't start new thread"), False),
    (caused(Failure("MemoryError: can't start new thread"), OSError(errno.EPIPE, "x")), False), (None, False), ("MemoryError", False)])
def test_it_ran_out_where_python_says_so_and_not_where_a_text_does(error, so):
    """A provider can say back what a member wrote, and nobody may end this Hermes for everybody."""
    assert (memory.ran_out(error) is not None) is so


@pytest.fixture
def full(monkeypatch):
    here = memory.Memory(lambda: here.done.append("last"))
    here.done, here.room = [], True
    here.end = here.done.append
    monkeypatch.setattr(memory, "room_for", lambda size: here.room)
    return here


def test_one_that_gets_no_memory_ends_itself(full, capfd):
    full.room = False
    assert full.look(MemoryError()) and full.done == ["last", memory.NO_MEMORY] == ["last", second_hermes.NO_MEMORY]
    assert "used up the memory" in capfd.readouterr().err


def test_one_that_has_room_again_goes_on_unless_the_next_message_fails_as_well(full):
    assert full.look(MemoryError()) and not full.done
    full.answered(1)
    assert full.look(MemoryError()) and not full.done
    assert full.look(RuntimeError(memory.NO_THREAD)) and full.done


def test_one_failure_counts_once_wherever_it_is_written_down(full):
    error, log = MemoryError(), logging.getLogger("dsp-test-memory")
    log.addHandler(full)
    try:
        try:
            raise error
        except MemoryError:
            log.exception("Error handling request")
        assert full.before
        log.warning("a run failed: %s", error)
        log.error("nothing of the kind: %s", ValueError("MemoryError"), exc_info=True)
        assert full.look(error) and full.before and not full.done
        log.warning("a run failed: %s", caused(ValueError(), MemoryError()))
        assert full.done
    finally:
        log.removeHandler(full)


def test_it_ends_whatever_goes_wrong_meanwhile(full, monkeypatch):
    def fails(*_args):
        raise MemoryError
    full.last = fails
    monkeypatch.setattr(memory, "room_for", fails)
    assert full.look(MemoryError()) and full.done == [memory.NO_MEMORY]


def test_a_failed_request_is_looked_at(tmp_path):
    here = pictures.Pictures(tmp_path)
    looked = []
    here.memory.look = looked.append

    def no_thread(_request):
        raise RuntimeError(memory.NO_THREAD)
    with pytest.raises(RuntimeError):
        chain(here.execution, request(), no_thread)
    assert [str(error) for error in looked] == [memory.NO_THREAD]
    here.memory.before, here.memory.largest = True, 0
    chain(here.execution, request(), good)
    assert not here.memory.before and here.memory.largest == len("userimage_urldata:image/png;base64,A")


def test_it_is_tried_whether_there_is_room(monkeypatch):
    assert memory.Memory().largest == attachments.REQUEST_BYTES         # what may come next
    assert memory.room_for(0) and memory.room_for(1000)

    class NoThread(memory.threading.Thread):
        def start(self):
            raise RuntimeError(memory.NO_THREAD)
    monkeypatch.setattr(memory, "threading", SimpleNamespace(Thread=NoThread))
    assert not memory.room_for(0)
    monkeypatch.undo()
    assert not memory.room_for(1 << 60)


@pytest.mark.parametrize("begun", [False, True])
def test_a_picture_that_was_on_its_way_then_is_not_out_for_good(tmp_path, begun):
    """The next turn hears that this one had no answer, as after one in which nothing was heard."""
    here = pictures.Pictures(tmp_path, lambda: {"pictures": 1, "by": "Ann"})

    def ends(asked):
        if begun:
            here.heard(turn_id="t", iteration=1)
        here.lost()
        raise SystemExit
    asked = request()
    here.request(request=asked, **TURN)
    with pytest.raises(SystemExit):
        chain(here.execution, asked, ends)
    said = {"pictures": 0, "by": "Ben", "unanswered": "Ann"}
    here = pictures.Pictures(tmp_path, lambda: said)
    assert here.request(request=request(), **{**TURN, "turn_id": "t2"}) is None
    (state,) = here._known.values()
    assert (state.failed, state.rests, dict(state.of)) == (1, 0, {})


def test_the_log_is_heard_of(tmp_path):
    ctx = SimpleNamespace(register_middleware=lambda *_: None, register_hook=lambda *_: None)
    here = pictures.register(ctx, tmp_path, dict)
    try:
        assert here.memory in logging.getLogger().handlers and here.memory.last == here.lost
    finally:
        logging.getLogger().removeHandler(here.memory)


def test_the_broker_knows_what_that_exit_means(tmp_path):
    second = second_hermes.SecondHermes(second_hermes.Member(name="m", folder=tmp_path, key="k"), second_hermes.Settings())
    after = []
    second._after = lambda life, outside: after.append((life.why, outside))
    for code in (second_hermes.NO_MEMORY, 1):
        life = SimpleNamespace(ended=SimpleNamespace(is_set=lambda: False, set=lambda: None), exit=code, why="", watch=None)
        life.killed = lambda life=life: second_hermes.Life.killed(life)
        second.life = life
        second._ended_by_itself(life)
    assert after == [("it had used up the memory it may have (member_memory_mb)", True), ("it ended by itself (exit 1)", False)]
