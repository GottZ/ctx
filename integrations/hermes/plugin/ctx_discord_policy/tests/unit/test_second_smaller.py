"""The process in which Hermes makes one picture smaller (``dsp.second.smaller``): what it may take, how it ends, and that this is about
nothing but that picture. The processes are real, and Hermes is the few lines of it that they need; with each real one, and pictures
that are made to do harm: ``tests/second_hermes``."""

from __future__ import annotations

import importlib
import logging
import os
import subprocess
import sys
import threading
import time
from types import SimpleNamespace

import pytest

from dsp.second import memory, smaller

HERMES = {
    "agent/__init__.py": "", "tools/__init__.py": "", "tools/vision_tools.py": "",
    # The method that all of Hermes calls, and what it leads to, which lies elsewhere in each version.
    "agent/vision_message_prep.py": """
import importlib
def forward(module, name):
    return staticmethod(lambda *args, **how: getattr(importlib.import_module(module), name)(*args, **how))
class Mixin:
    _try_shrink_image_parts_in_messages = forward("agent.somewhere", "try_shrink_image_parts_in_messages")
""",
    "agent/somewhere.py": """
import atexit, os, resource, signal, sys, time
def _shrink_data_url(url, *, max_dimension):
    print("a word that is no answer")
    what = url.partition(",")[2]
    has = int(open("/proc/self/statm").read().split()[0]) * resource.getpagesize()
    if what == "fine": return None, False
    if what == "cannot": return None, True
    if what == "without end":
        while True: pass
    if what == "too much":
        kept = bytearray(1 << 40)
    if what == "dies": os.kill(os.getpid(), signal.SIGSEGV)
    if what == "dies at its end": atexit.register(os._exit, 3)
    if what == "how": return f"{max_dimension} {os.nice(0)} {resource.getrlimit(resource.RLIMIT_AS)[0] - has} {sorted(os.environ)}", False
    return what + ", smaller", False
def try_shrink_image_parts_in_messages(messages, *, max_dimension=8000):
    if not messages: return False
    for message in messages:
        for number, part in enumerate(message["content"]):
            made, cannot = _shrink_data_url(part["image_url"]["url"], max_dimension=max_dimension)
            if made: message["content"][number] = {**part, "image_url": {"url": made}}
    return bool(made)
""",
    "agent/image_routing.py": "def _transcode_to_png(raw):\n    return None if raw == b'none' else b'png of ' + raw\n"}
SIZE = 200_000_000


@pytest.fixture
def hermes(tmp_path, monkeypatch):
    """It is there for this process and for those it begins."""
    for name, text in HERMES.items():
        (tmp_path / name).parent.mkdir(exist_ok=True)
        (tmp_path / name).write_text(text, encoding="utf-8")
    names = [name for name in sys.modules if name.split(".")[0] in ("agent", "tools")]
    kept = {name: sys.modules.pop(name) for name in names}
    monkeypatch.syspath_prepend(str(tmp_path))
    monkeypatch.setenv("PYTHONPATH", str(tmp_path))
    monkeypatch.setenv("OPENAI_API_KEY", "a key")
    yield
    for name in [name for name in sys.modules if name.split(".")[0] in ("agent", "tools")]:
        del sys.modules[name]
    sys.modules.update(kept)


@pytest.fixture
def apart(hermes):
    return smaller.Apart(memory.Memory(), lambda picture, at_most=True: SIZE)


def part(what):
    return {"type": "image_url", "image_url": {"url": "data:image/png;base64," + what}, "detail": "auto"}


def do(apart, what, over=lambda: False, seconds=60.0):
    return apart.smaller(part(what), what.encode(), {"max_dimension": 7000}, over, seconds)


def childless():
    """Whatever was begun has ended, and has been waited for."""
    try:
        os.waitpid(-1, os.WNOHANG)
    except ChildProcessError:
        return True
    return False


def test_each_is_told_apart(apart):
    done = do(apart, "large")
    assert done == ({**part("large"), "image_url": {"url": "large, smaller"}}, False, False)
    assert do(apart, "fine") == (None, False, False) and do(apart, "cannot") == (None, True, False)
    assert apart.memory._unpacking == {} and childless()


@pytest.mark.skipif(not sys.platform.startswith("linux"), reason="how much a process has, as Linux says it")
def test_the_process_has_what_the_picture_takes_and_the_lowest_priority_and_no_key(apart):
    dimension, nice, left, names = do(apart, "how").made["image_url"]["url"].split(" ", 3)
    assert (dimension, nice) == ("7000", "19") and SIZE - 5_000_000 < int(left) <= SIZE
    assert "PYTHONPATH" in names and "KEY" not in names
    assert 10_000_000 < apart.memory.beside < 200_000_000       # and what it has before that counts from the next one on


@pytest.mark.parametrize("what", ["too much", "dies", "dies at its end"])
def test_one_that_brings_its_process_down_is_one_that_cannot_be_made_smaller(apart, what, caplog):
    assert do(apart, what) == (None, True, False)
    assert "could not be made smaller (exit" in caplog.text and apart.memory._unpacking == {} and childless()
    assert do(apart, "large").made


@pytest.mark.parametrize("why", ["it took all of its time", "nobody waits any more"])
def test_one_that_computes_without_end_is_ended(apart, why, caplog):
    began = time.monotonic()
    over = (lambda: False) if "time" in why else (lambda: time.monotonic() - began > 1)
    assert do(apart, "without end", over, 1.0 if "time" in why else 60.0) == (None, True, False)
    assert 1 <= time.monotonic() - began < 5 and why in caplog.text and childless() and apart.memory._unpacking == {}


def test_others_go_on_meanwhile(apart):
    """This is what it is about: this process computes nothing."""
    began, done = time.process_time(), []
    thread = threading.Thread(target=lambda: done.append(do(apart, "without end", seconds=2.0)))
    thread.start()
    others = [do(apart, "large").made is not None for _ in range(3)]
    thread.join()
    assert others == [True] * 3 and done[0].failed and time.process_time() - began < 1


def test_one_that_others_are_in_the_way_of_waits_for_them(apart, monkeypatch):
    monkeypatch.setattr(memory, "room_for", lambda size, beside=0: beside < 1.5 * SIZE + apart.memory.beside)
    assert apart.memory.takes("another", SIZE) is True
    assert do(apart, "large", seconds=0.5) == (None, True, True)
    threading.Timer(0.5, lambda: apart.memory.gives_back("another")).start()
    assert do(apart, "large").made
    assert apart.memory.takes("another", SIZE) is True
    assert do(apart, "large", over=lambda: True).crowded


@pytest.mark.parametrize("over, seconds", [(True, 60.0), (False, 0.0), (False, -1.0)])
def test_nothing_is_begun_where_nobody_waits_or_the_time_is_over(apart, monkeypatch, over, seconds):
    """The ones before it took that, which says nothing about this one."""
    monkeypatch.setattr(subprocess, "Popen", None)
    apart.memory.takes = None
    assert do(apart, "large", lambda: over, seconds) == (None, True, True)


def test_one_that_does_not_fit_by_itself_waits_for_nobody(apart, monkeypatch):
    monkeypatch.setattr(memory, "room_for", lambda size, beside=0: beside < SIZE)
    apart.memory._unpacking["another"] = 1
    monkeypatch.setattr(subprocess, "Popen", None)      # and nothing is begun
    assert do(apart, "large") == (None, True, False)
    apart.unpacks = lambda picture, at_most=True: float("inf")
    monkeypatch.undo()
    assert do(apart, "large") == (None, True, False)


@pytest.mark.parametrize("room, given", [(3 * SIZE, 2 * SIZE), (2 * SIZE, SIZE), (SIZE, None)])
def test_one_with_something_transparent_is_tried_with_less_where_there_is_no_room_for_more(apart, monkeypatch, room, given):
    """What is enough for a Hermes that does not lay it on a ground. It gets no more than there was room for, and where there is not even
    that nothing is begun; it is all given back."""
    monkeypatch.setattr(memory, "room_for", lambda size, beside=0: beside < room)
    apart.unpacks, runs = lambda picture, at_most=True: SIZE * (1 + at_most), []
    monkeypatch.setattr(apart, "_run", lambda order, over, until: runs.append((order["bytes"], sum(apart.memory._unpacking.values()))) or smaller.Done("made", False))
    assert do(apart, "large").made == ("made" if given else None)
    assert runs == ([(given, given)] if given else []) and apart.memory._unpacking == {}


@pytest.mark.parametrize("error", [MemoryError(), BlockingIOError(11, "no more processes"), RuntimeError("can't start new thread")])
def test_where_there_is_no_process_to_be_had_that_is_not_the_pictures_fault(apart, monkeypatch, error):
    def none(*args, **how):
        raise error
    monkeypatch.setattr(subprocess, "Popen", none)
    assert do(apart, "large") == (None, True, True) and apart.memory._unpacking == {}


def test_it_is_put_in_the_place_of_what_hermes_has(apart):
    cls = importlib.import_module("agent.vision_message_prep").Mixin
    assert not apart.there
    apart.take_over(lambda messages, **how: ("ours", how), lambda raw: b"ours")
    assert apart.there and cls()._try_shrink_image_parts_in_messages([], max_dimension=1) == ("ours", {"max_dimension": 1})
    assert importlib.import_module("agent.image_routing")._transcode_to_png(b"") == b"ours"
    assert do(apart, "large").made                      # in the other process Hermes has its own


@pytest.mark.parametrize("missing", ["agent.vision_message_prep", "agent.image_routing", "the method"])
def test_a_hermes_that_has_it_elsewhere_is_said_to(apart, monkeypatch, missing, caplog):
    if missing == "the method":
        del importlib.import_module("agent.vision_message_prep").Mixin._try_shrink_image_parts_in_messages
    else:
        monkeypatch.setitem(sys.modules, missing, None)
    with caplog.at_level(logging.ERROR):
        apart.take_over(lambda *_: True, lambda raw: raw)
    assert not apart.there and "makes pictures smaller in another way" in caplog.text


@pytest.mark.parametrize("says", ["(False, 0)", "None", "messages[0]"])
def test_a_hermes_that_wants_another_answer_is_another_one_as_well(apart, monkeypatch, says, caplog):
    """What the plugin says in the place of Hermes' function is what that says. It is asked where there is nothing to be done."""
    monkeypatch.setattr(importlib.import_module("agent.vision_message_prep").Mixin, smaller.METHOD,
                        staticmethod(eval(f"lambda messages, **how: {says}")))
    with caplog.at_level(logging.ERROR):
        apart.take_over(lambda *_: True, lambda raw: raw)
    assert not apart.there and "makes pictures smaller in another way" in caplog.text


def test_a_picture_becomes_a_png_there_as_well(apart):
    assert apart.as_png(b"\x00webp", lambda: False, 60.0) == b"png of \x00webp"
    assert apart.as_png(b"none", lambda: False, 60.0) is None and apart.as_png(b"x", lambda: True, 60.0) is None


def test_the_plugin_asks_for_that_before_there_is_a_turn(tmp_path):
    from dsp.second import pictures

    here, asked = pictures.Pictures(tmp_path, lambda: {"seconds": 100, "still": lambda: False}), []
    here.apart = SimpleNamespace(as_png=lambda picture, over, seconds: asked.append((picture, over(), round(seconds))) or b"png")
    assert here.as_png(b"webp") == b"png" and asked == [(b"webp", True, 50)]
    here.apart.as_png = None                            # and where that goes wrong, or is asked for in another way, there is none
    assert here.as_png(b"webp") is None and here.as_png(b"webp", "image/webp", quality=1) is None
