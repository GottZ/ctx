"""The memory of the second Hermes (``dsp.second.memory``): what a request leaves is gone with it, and one that has none left
ends. With a real one: ``tests/second_hermes``."""

from __future__ import annotations

import _thread
import asyncio
import errno
import gc
import json
import logging
import math
import os
import subprocess
import sys
import threading
import time
import weakref
from pathlib import Path
from types import SimpleNamespace

import pytest

from dsp.broker import second_hermes
from dsp.second import attachments, history, memory, pictures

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


def no_thread(_request):
    raise RuntimeError(memory.NO_THREAD)


def request():
    return Text(messages=[{"role": "user", "content": [{"type": "image_url", "image_url": {"url": "data:image/png;base64,A"}}]}])


@pytest.mark.parametrize("provider", [good, bad, no_thread])
def test_hermes_own_function_does_not_hold_the_request(tmp_path, monkeypatch, provider):
    monkeypatch.setattr(pictures, "tidy", lambda: None)
    here, asked = pictures.Pictures(tmp_path), request()
    here.memory.look = lambda *_: None
    gone = weakref.ref(asked)
    try:
        chain(here.execution, asked, provider)
    except (Failure, RuntimeError):
        pass
    del asked
    assert gone() is None and here._turns


@pytest.mark.parametrize("provider", [good, bad])
def test_what_holds_itself_after_a_request_is_gone_with_it(tmp_path, monkeypatch, provider):
    """As each answer and its stream do in httpx. Of one that failed that is with the next, whoever's that is: it is still on its
    way to Hermes. (A look through everything sets that aside until the next such look, and when that is goes by the clock.)"""
    monkeypatch.setattr(memory, "_took", 1e9)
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


def test_there_is_no_second_copy_of_the_pictures_while_a_request_is_on_its_way(tmp_path):
    here, copies = pictures.Pictures(tmp_path), []

    def provider(asked):
        copies.append([one for one in gc.get_objects() if isinstance(one, pictures._Picture)])
        return good(asked)
    chain(here.execution, request(), provider)
    assert copies == [[]]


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


def test_everything_is_looked_through_only_as_often_as_the_short_looks_take_as_long(monkeypatch):
    """What Hermes consists of is set aside, what comes to it since is not, and the longer that takes the sooner it is as well."""
    now, looks, conversations = [0.0], [], [0]

    def collect():
        everything = calls[-1] == "unfreeze"
        looks.append(everything)
        now[0] += 0.5 + 0.001 * conversations[0] if everything else 0.001 * (conversations[0] - aside[0])
        calls.append("collect")

    def freeze():
        aside[0] = conversations[0]
        calls.append("freeze")
    calls, aside = [""], [0]
    monkeypatch.setattr(memory, "_took", 0.0)
    monkeypatch.setattr(memory, "_since", 0.0)
    monkeypatch.setattr(memory, "time", SimpleNamespace(perf_counter=lambda: now[0]))
    monkeypatch.setattr(memory, "gc", SimpleNamespace(collect=collect, freeze=freeze, unfreeze=lambda: calls.append("unfreeze")))
    for conversations[0] in range(1000):
        memory.tidy()
    assert calls[1:6] == ["unfreeze", "collect", "freeze", "collect", "collect"]
    of_everything, of_the_rest = (sum(1 for one in looks if one is which) for which in (True, False))
    assert of_everything < of_the_rest / 20
    assert now[0] < 1000 * 0.05                         # 0.5 to 1.5 each without that, and 0.5 on average with one freeze


def test_one_thread_looks_and_no_other_waits_for_it(monkeypatch):
    inside, on = threading.Event(), threading.Event()

    def collect():
        inside.set()
        assert on.wait(10)
    monkeypatch.setattr(memory, "gc", SimpleNamespace(collect=collect, freeze=lambda: None, unfreeze=lambda: None))
    first = threading.Thread(target=memory.tidy)
    first.start()
    assert inside.wait(10)
    memory.tidy()
    on.set()
    first.join()
    memory.tidy()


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
    here.done, here.room = [], False
    here.end = here.done.append
    monkeypatch.setattr(memory, "room_for", lambda size: here.room)
    return here


def test_one_that_gets_no_memory_ends_itself(full, capfd):
    full.look(ValueError())
    assert not full.done
    full.look(MemoryError())
    assert full.done == ["last", memory.NO_MEMORY]
    assert "used up the memory" in capfd.readouterr().err


def test_a_failure_that_only_says_so_ends_nothing(full):
    """A picture with a million columns and one row is a MemoryError to what makes it smaller, with all the memory there is."""
    full.room = True
    for _ in range(9):
        full.look(MemoryError())
    assert not full.done and not full.short


def test_it_is_looked_when_nobody_else_can_have_it(full):
    """Several turns at once can take all there is, and give it back, also between two of their requests: nobody's answer is lost
    for that."""
    full.begins("a")
    full.begins("b")
    full.look(MemoryError())                            # a message that could not be taken in, say
    full.sent("a", MemoryError(), 5)
    full.sent("b", None, 6)
    full.ends("a")
    full.look(None)
    assert not full.done and full.short
    full.room = True
    full.ends("b")
    assert not full.done and not full.short
    full.begins("c")
    full.room = False
    full.ends("c")
    assert not full.done                                # nobody has said anything since
    full.begins("d")
    full.sent("d", MemoryError(), memory.MOST + 1)      # it is the only one, and nothing of its own is on its way
    assert full.done and full.largest == memory.MOST + 1


def test_it_does_not_end_while_a_turn_is_at_work_that_began_meanwhile(full, monkeypatch):
    """It began while it was tried whether there is room, and took it."""
    monkeypatch.setattr(memory, "room_for", lambda size: full.begins("a"))
    full.look(MemoryError())
    assert not full.done and full.short
    monkeypatch.setattr(memory, "room_for", lambda size: False)
    full.ends("a")
    assert full.done == ["last", memory.NO_MEMORY]


def no_memory():
    raise MemoryError


@pytest.mark.parametrize("still", [lambda: False, no_memory])
def test_a_turn_that_nobody_waits_for_keeps_nothing_from_ending(full, still):
    """Hermes before 1.0 does not say of a turn that failed on the way that it is over."""
    full.begins("a", still)
    full.look(MemoryError())
    assert full.done == ["last", memory.NO_MEMORY]


def test_the_turns_of_a_conversation_are_at_work_until_their_end(tmp_path):
    here, there = pictures.Pictures(tmp_path, lambda: {"still": lambda: there[0]}), [True]
    here.request(request=request(), **TURN)
    chain(here.execution, request(), good)
    assert here.memory.at_work() == 1                   # Hermes does its own work now
    here.request(request=request(), **{**TURN, "turn_id": "t2"})
    assert here.memory.at_work() == 1                   # the first is over, whether Hermes says so or not
    here.request(request=request(), **{**TURN, "turn_id": "u", "session_id": "another"})
    assert here.memory.at_work() == 2 and here.memory.at_work(but=here._turns["u"]) == 1
    there[0] = False
    assert here.memory.at_work() == 0
    there[0] = True
    here.end(turn_id="t2")
    here.end(turn_id="u")
    here.end(turn_id="u")
    assert here.memory.at_work() == 0


def test_what_is_done_last_can_say_something_in_the_log(full):
    full.last = lambda: full.look(MemoryError())
    full.end = lambda code: full.done.append(code) or setattr(full, "last", lambda: None)
    done = threading.Thread(target=full.look, args=(MemoryError(),), daemon=True)
    done.start()
    done.join(10)
    assert not done.is_alive() and full.done == [memory.NO_MEMORY]


def test_a_request_is_over_although_there_is_no_memory_to_look_with(tmp_path, monkeypatch):
    here, seen = pictures.Pictures(tmp_path), []

    def fails():
        raise MemoryError
    monkeypatch.setattr(pictures, "tidy", fails)
    monkeypatch.setattr(here.memory, "look", lambda error, turn: seen.append((here.memory.at_work(but=turn), type(error))))
    assert chain(here.execution, request(), good).choices
    assert seen == [(0, MemoryError)]


@pytest.mark.parametrize("says", [
    lambda log: log.warning("a run failed: %s", MemoryError()),
    lambda log: log.warning("a run failed: %s", caused(ValueError(), RuntimeError(memory.NO_THREAD))),
    lambda log: log.error("Error handling request", exc_info=MemoryError())])
def test_it_hears_of_it_from_the_log(full, says):
    log = logging.getLogger("dsp-test-memory")
    log.addHandler(full)
    try:
        log.error("nothing of the kind: %s", ValueError("MemoryError"), exc_info=ValueError("can't start new thread"))
        log.error("nor %s", "MemoryError")
        assert not full.done
        says(log)
        assert full.done
    finally:
        log.removeHandler(full)


def test_it_ends_whatever_goes_wrong_meanwhile(full, monkeypatch):
    def fails(*_args):
        raise MemoryError
    full.last = fails
    monkeypatch.setattr(memory, "room_for", fails)
    full.look(MemoryError())
    assert full.done == [memory.NO_MEMORY]


@pytest.mark.parametrize("error", [None, RuntimeError(memory.NO_THREAD), Failure()])
def test_what_a_request_leaves_is_gone_before_anybody_looks(tmp_path, monkeypatch, error):
    here, seen = pictures.Pictures(tmp_path), []
    monkeypatch.setattr(pictures, "tidy", lambda: seen.append("tidy"))
    monkeypatch.setattr(here.memory, "look", lambda error, turn: seen.append((here.memory.at_work(but=turn), error)))
    here.memory.largest = 0

    def provider(asked):
        seen.append(here.memory.at_work())
        if error is not None:
            raise error
        return good(asked)
    try:
        chain(here.execution, request(), provider)
    except (RuntimeError, Failure):
        pass
    assert seen == [1, "tidy", (0, error if isinstance(error, RuntimeError) else None)]
    assert here.memory.largest == len("userimage_urldata:image/png;base64,A")


def test_room_is_held_until_it_is_given_back(monkeypatch):
    """Whatever becomes of the turn: a process has what it has until it has ended. One that is too large by itself waits for nobody."""
    monkeypatch.setattr(memory, "room_for", lambda size, beside=0: beside <= 10)
    here = memory.Memory()
    here.begins("a")
    assert here.takes("a", 6) is True and here.takes("b", 6) is None and here.takes("b", 11) is False
    here.ends("a")
    assert here.takes("b", 6) is None and here.takes("b", 4) is True and here.takes("c", math.inf) is False
    here.gives_back("a")
    here.gives_back("b")
    here.beside = 5
    assert here.takes("b", 6) is False and here.takes("b", 5) is True


def test_it_is_tried_whether_there_is_room(monkeypatch):
    assert memory.Memory().largest == attachments.REQUEST_BYTES         # what may come next
    assert memory.room_for(0) and memory.room_for(1000)

    def none(*_args):
        raise RuntimeError(memory.NO_THREAD)
    monkeypatch.setattr(memory, "_thread", SimpleNamespace(start_new_thread=none))
    assert not memory.room_for(0)
    monkeypatch.undo()
    assert not memory.room_for(1 << 60) and memory.room_for(1000, beside=1 << 62)          # this process may have what it likes


@pytest.mark.skipif(not sys.platform.startswith("linux"), reason="how much a process has, as Linux says it")
def test_the_look_whether_there_is_room_makes_no_process_full():
    """It asks for nothing that it would not get. Else one that had been asked for a picture that just fits would be a full one to its
    broker for ever after, and whatever ends it later an end for want of memory."""
    child = subprocess.Popen([sys.executable, "-c", """
import resource, sys
from dsp.second import memory
has = lambda: int(open("/proc/self/statm").read().split()[0]) * resource.getpagesize()
limit = has() + (1 << 30)
resource.setrlimit(resource.RLIMIT_AS, (limit, limit))
here = memory.Memory()
said = [here.takes("a", (1 << 30) - 45_000_000), here.takes("b", 1 << 30), memory.room_for(0, 1 << 70)]
print(limit, said, flush=True)
sys.stdin.readline()
kept = bytes(limit - has() - 5_000_000)
print("full", flush=True)
sys.stdin.readline()
"""], stdin=subprocess.PIPE, stdout=subprocess.PIPE, text=True, cwd=Path(memory.__file__).parents[2])
    try:
        limit, _, said = child.stdout.readline().partition(" ")
        assert said == "[True, False, False]\n"
        assert not second_hermes.was_full(child.pid, int(limit))
        child.stdin.write("\n")
        child.stdin.flush()
        assert child.stdout.readline() == "full\n" and second_hermes.was_full(child.pid, int(limit))
    finally:
        child.kill()
        child.communicate()


def test_the_look_whether_there_is_room_waits_for_no_thread(monkeypatch):
    """One that is begun with no memory left never gets as far as to say that it is there, and ``Thread.start`` waits for that.
    Here every new thread is like that."""
    monkeypatch.setattr(threading.Thread, "_bootstrap_inner", lambda self: None)
    came = []
    _thread.start_new_thread(lambda: came.append(memory.room_for(10)), ())
    until = time.monotonic() + 10
    while not came and time.monotonic() < until:
        time.sleep(0.01)
    assert came == [True]


def test_no_file_of_the_plugin_waits_for_a_thread_in_the_second_hermes():
    """``Thread.start`` waits, ``_thread.start_new_thread`` does not."""
    assert not [name for name, text in history.plugin_files().items() if "Thread(" in text]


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
    second.starts, second.ran_out = 3, 1
    second._after = lambda life, outside: after.append((life.why, outside))
    for code in (second_hermes.NO_MEMORY, 1):
        second.life = life = second_hermes.Life(second.member, second.settings, 0, None, 0)
        life.exit = code
        second._ended_by_itself(life)
    assert after == [("it had used up the memory it may have (member_memory_mb), 1 of 3 did", True),
                     ("it ended by itself (exit 1)", False)]


@pytest.mark.parametrize("ended", [False, True])
def test_each_end_for_want_of_memory_is_counted_once(tmp_path, ended):
    """Also of one that the broker was ending just then, for something else: where it says so itself, and not because it was full."""
    second = second_hermes.SecondHermes(second_hermes.Member(name="m", folder=tmp_path, key="k"), second_hermes.Settings())
    second._after = lambda life, outside: None

    async def lives(code):
        lines = [json.dumps({"exit": code}).encode() + b"\n", b""]

        async def line():
            return lines.pop(0)

        async def nothing():
            return 0
        life = second_hermes.Life(second.member, second.settings, 0,
                                  SimpleNamespace(stdout=SimpleNamespace(readline=line), wait=nothing, pid=0), 0)
        if ended:
            life.ended.set()
            life._full_at = time.monotonic()
        await second._listen(life)
    for code in (second_hermes.NO_MEMORY, 1, second_hermes.NO_MEMORY):
        asyncio.run(lives(code))
    assert second.ran_out == 2


def of_this_process():
    with open("/proc/self/status", encoding="ascii") as said:
        return next(int(line.split()[1]) << 10 for line in said if line.startswith("VmPeak:"))


@pytest.mark.skipif(not sys.platform.startswith("linux"), reason="how much a process has, as Linux says it")
@pytest.mark.parametrize("left, how, counts", [
    (memory.MOST, {}, True), (100 * memory.MOST, {}, False), (None, {}, False), (memory.MOST, {"hard": False}, False),
    (memory.MOST, {"from_outside": True}, False)])
def test_one_that_is_ended_for_its_silence_with_its_memory_full_is_counted_as_well(tmp_path, monkeypatch, left, how, counts):
    """That is how most of them end then: Hermes waits for a thread of its own that never comes to be, and can end itself no more.
    Full is one that had less left than :mod:`dsp.second.memory` asks for before it says that there is room."""
    assert memory.MOST == attachments.REQUEST_BYTES and memory.takes_of() == 2 * memory.MOST
    second = second_hermes.SecondHermes(second_hermes.Member(name="m", folder=tmp_path, key="k"), second_hermes.Settings())
    second._after = lambda life, outside=False: None
    monkeypatch.setattr(second, "_insist", lambda life, hard: asyncio.sleep(0))
    written = []

    async def lives():
        said, lines = asyncio.Event(), [json.dumps({"exit": -9}).encode() + b"\n", b""]

        async def line():
            await said.wait()
            return lines.pop(0)

        async def nothing():
            return 0
        life = second_hermes.Life(second.member, second.settings, 0, SimpleNamespace(
            stdout=SimpleNamespace(readline=line), stdin=SimpleNamespace(write=written.append), wait=nothing, pid=0), os.getpid())
        life.limits = {} if left is None else {"memory_bytes": of_this_process() + left}
        listens = asyncio.ensure_future(second._listen(life))
        second.end(life, "it neither answered nor worked for 30 s", **{"hard": True, **how})
        second.end(life, "again", hard=True)            # said once is enough
        said.set()
        await listens
        return life.why
    why = asyncio.run(lives())
    assert second.ran_out == counts and why.startswith("it neither answered nor worked for 30 s") and len(written) == 1
    assert ("member_memory_mb" in why) is counts


def test_the_kernel_says_how_many_it_ended_for_want_of_memory(tmp_path):
    """Of the container or service this process is in, or the first one around it that has such a count. Where it cannot be read that is
    not said to be none."""
    (tmp_path / "mine").write_text("12:cpu:/x\n0::/a.slice/b.service\n")
    here = tmp_path / "groups" / "a.slice" / "b.service"
    here.mkdir(parents=True)

    def kills():
        return second_hermes.kills_for_memory(second_hermes.memory_events(str(tmp_path / "mine"), str(tmp_path / "groups")))
    assert kills() is None
    (here.parent / "memory.events").write_text("low 0\noom 7\noom_kill 2\noom_group_kill 1\n")
    assert kills() == 2
    (here / "memory.events").write_text("oom 0\noom_kill 1\n")
    assert kills() == 1
    (here / "memory.events").write_text("oom 0\noom_kill 0\n")
    assert kills() == 0
    for text in ("oom 1\n", "oom_kill many\n", ""):
        (here / "memory.events").write_text(text)
        assert kills() is None
    (tmp_path / "mine").write_text("12:memory:/x\n")
    assert kills() is None and second_hermes.memory_events(str(tmp_path / "none")) is None


def test_it_is_full_for_as_long_as_it_is_and_an_end_takes(tmp_path, monkeypatch):
    """Also where it was for a moment between two looks, as one that gives everything back on its way out. The most it ever had says
    nothing later on: one that has room again and ends for something else did not end for that."""
    now, said, may = [1000.0], [(100, 100)], 1000 * memory.MOST
    monkeypatch.setattr(second_hermes, "address_space", lambda pid: said[0])
    monkeypatch.setattr(second_hermes, "time", SimpleNamespace(monotonic=lambda: now[0]))

    def after(seconds, *has, exit=None):
        now[0] += seconds
        said[0] = has or None
        life.look()
        life.exit, before = exit or -6, life.exit
        full = life.broke_off_full()
        life.exit = before
        return full
    life = second_hermes.Life(second_hermes.Member(name="m", folder=tmp_path, key="k"), second_hermes.Settings(), 0, None, 0)
    assert life.settings.member_end_seconds == 10
    assert not after(0, may, may)                       # nobody has said yet how much it may have
    life.limits["memory_bytes"] = may
    assert not after(1, 100, 100) and not after(1, may - 3 * memory.MOST, may - 3 * memory.MOST)
    assert after(1, 100, may - memory.MOST)             # for a moment
    assert after(9, 100, may - memory.MOST) and not after(2, 100, may - memory.MOST)
    assert after(60, may, may) and after(60, may, may) and after(9) and not after(2)
    assert after(1, may, may) and not after(0, may, may, exit=-15) and not after(0, may, may, exit=-9)


@pytest.mark.parametrize("exit, kernel, ago, counts", [
    (-9, True, 0, True), (-9, True, 20, False), (-9, False, 0, False), (-15, True, 0, False), (-6, True, 0, False)])
def test_one_that_the_kernel_ended_for_want_of_memory_is_counted(tmp_path, monkeypatch, exit, kernel, ago, counts):
    """The machine's or the container's: this one need not have had much itself. Anybody can end one the same way, so it is one only
    where the kernel says that it has just done that."""
    kills, now = [3], [1000.0]
    monkeypatch.setattr(second_hermes, "kills_for_memory", lambda events: kills[0])
    monkeypatch.setattr(second_hermes, "time", SimpleNamespace(monotonic=lambda: now[0]))
    life = second_hermes.Life(second_hermes.Member(name="m", folder=tmp_path, key="k"), second_hermes.Settings(), 0, None, 0)
    life.look()
    kills[0] += kernel
    if ago:
        life.look()
        now[0] += ago
    life.exit = exit
    assert life.broke_off_full() is counts


@pytest.mark.parametrize("then, counts", [(3, False), (4, True)])
def test_a_count_that_cannot_be_read_for_a_moment_is_no_end_for_want_of_memory(tmp_path, monkeypatch, then, counts):
    """Where the kernel's count cannot be read it says nothing: that it is back is no end it has just made, and one more is."""
    kills, now = [3], [1000.0]
    monkeypatch.setattr(second_hermes, "kills_for_memory", lambda events: kills[0])
    monkeypatch.setattr(second_hermes, "time", SimpleNamespace(monotonic=lambda: now[0]))
    life = second_hermes.Life(second_hermes.Member(name="m", folder=tmp_path, key="k"), second_hermes.Settings(), 0, None, 0)
    life.look()
    kills[0] = None                                     # what kills_for_memory answers where the file cannot be read
    life.look()
    life.exit = -9
    assert not life.broke_off_full()
    kills[0] = then
    assert life.broke_off_full() is counts


NOT = None                      # the kernel's count cannot be read at that look


@pytest.mark.parametrize("last, read, counts, said", [
    ([], [NOT, 3, 3], False, True), ([], [NOT, NOT, 3], False, False), ([], [3, 3, NOT], False, False), ([], [NOT, NOT, NOT], False, False),
    ([], [3, NOT, 3], False, True), ([], [3, NOT, 4], True, True), ([], [NOT, 3, 4], True, True), ([], [3, 4, NOT], True, True),
    ([], [3, 0, 0, 1], True, True), ([], [3, 1], True, True), ([], [3, 0, 0], False, True), ([], [0, NOT, 0], False, True),
    ([], [NOT, 4], False, False), ([3, 3], [NOT, 4], True, True), ([3, 3], [NOT, NOT, 3], False, True), ([3, NOT], [NOT, NOT], False, False)])
def test_only_two_counts_that_could_be_read_say_whether_the_kernel_ended_one(tmp_path, monkeypatch, caplog, last, read, counts, said):
    """``read``: at its start, at each look and once it is gone, killed; ``last``: the same of the one before it. The count can begin again,
    and then it says what has been since. Where nobody can say it, it is not counted, and the log says so. For the rest it ends like any
    other that is killed: the state says the same, and its folder is not blamed."""
    second = second_hermes.SecondHermes(second_hermes.Member(name="m", folder=tmp_path, key="k"), second_hermes.Settings())
    after, kills = [], []
    second._after = lambda life, outside: after.append(outside)
    monkeypatch.setattr(second_hermes, "memory_events", lambda: tmp_path)
    monkeypatch.setattr(second_hermes, "kills_for_memory", lambda events: kills.pop(0))

    async def lives(counted, before):
        lines = [json.dumps({"exit": -9}).encode() + b"\n", b""]

        async def line():
            return lines.pop(0)

        async def nothing():
            return 0
        kills[:] = counted
        second.life = life = second_hermes.Life(second.member, second.settings, 0, SimpleNamespace(
            stdout=SimpleNamespace(readline=line), wait=nothing, pid=0), 0, before)
        while len(kills) > 1:
            life.look()
        await second._listen(life)
        return life
    before = asyncio.run(lives(last, None)) if last else None
    second.ran_out = 0
    caplog.clear()
    with caplog.at_level(logging.WARNING):
        why = asyncio.run(lives(read, before)).why
    assert second.ran_out == counts and ("its count of such ends could not be read; not counted" in caplog.text) is not said
    assert why == ("the system ended it, as this machine or container had no memory left (exit -9)" if counts else "it ended by itself (exit -9)")
    assert after == [True] * (1 + bool(last)) and kills == []


@pytest.mark.parametrize("before, counts", [("none", True), ("there", True), ("elsewhere", False)])
def test_a_count_that_could_not_be_found_at_the_start_is_looked_for_again(tmp_path, monkeypatch, before, counts):
    """As where this process has no file left to open just then. ``before``: where the one before it had found one and read 3. What was
    read of another container's or service's says nothing here."""
    found = {"none": [None, tmp_path], "there": [tmp_path, None], "elsewhere": [tmp_path / "other", tmp_path]}[before]
    count = {tmp_path: 3, tmp_path / "other": 3}
    monkeypatch.setattr(second_hermes, "memory_events", lambda: found.pop(0))
    monkeypatch.setattr(second_hermes, "kills_for_memory", count.get)

    def one(*last):
        return second_hermes.Life(second_hermes.Member(name="m", folder=tmp_path, key="k"), second_hermes.Settings(), 0, None, 0, *last)
    if before == "none":
        life = one()
        life.look()                                     # this is the first it reads
    else:
        last = one()
        del count[tmp_path]
        life = one(last)
    count[tmp_path], life.exit = 4, -9
    assert life.broke_off_full() is counts and life.unsure is not counts and found == []
