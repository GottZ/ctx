"""The broker with its real processes (broker, keeper, limits) and a stand-in for the second Hermes
(``tests/fakes/second_hermes.py``). The same with a real Hermes: ``tests/second_hermes``."""

import calendar
import contextlib
import http.client
import json
import os
import re
import resource
import shutil
import signal
import socket
import subprocess
import sys
import threading
import time
from pathlib import Path

import pytest

pytest.importorskip("aiohttp")
pytestmark = pytest.mark.skipif(not sys.platform.startswith("linux"), reason="reads /proc")

from dsp.broker.confine import landlock_abi  # noqa: E402
from dsp.broker.launch import Broker  # noqa: E402
from dsp.broker.second_hermes import Member  # noqa: E402
from dsp.broker.settings import Settings  # noqa: E402
from fakes.broker_world import KEY, World, _children, below, gone, makes_sockets_elsewhere, processes  # noqa: E402

TESTS = Path(__file__).resolve().parents[1]
FAKE = str(TESTS / "fakes" / "second_hermes.py")
QUICK = {"member_turn_seconds": 5, "member_start_seconds": 5, "member_silence_seconds": 5, "member_stop_seconds": 0.5,
         "member_end_seconds": 1, "member_restart_pause_seconds": 1,
         "member_new_folders": 9}                       # as the operator may allow it; what is without that: 0 below


@pytest.fixture
def make(tmp_path):
    made = []

    def _make(settings=None, start="", files=None, name="broker", **member) -> World:
        world = World(tmp_path / name, {**QUICK, **(settings or {})}, path=FAKE, files=files or {},
                      **{"code": (str(TESTS),), **member})
        world.home.mkdir(parents=True, exist_ok=True)
        if start:
            (world.home / "start").write_text(start)
        made.append(world)
        return world

    yield _make
    for world in made:
        every = below(world.broker.process.pid) if world.broker.process else set()
        world.broker.close(10)
        assert not gone(every, 5), world.log()


@pytest.fixture
def world(make):
    world = make()
    world.broker.start()
    world.until("up", 20)
    return world


# ── a turn ────────────────────────────────────────────────────────────────────────────────────────

def test_a_conversation(world):
    first, second = world.ask("one"), world.ask("two")
    assert (first["status"], first["text"], first["done"]) == (200, "heard 1", True)
    assert second["text"] == "heard 2"
    assert world.ask("one", "another")["text"] == "heard 1"
    assert _all_settled(world)


def _runs(world) -> dict:
    path = world.member.folder / "runs.json"
    return json.loads(path.read_text())["runs"] if path.exists() else {}


def _all_settled(world, seconds=3.0) -> bool:
    """No run is left open, at the latest after ``seconds``: what nobody waits for is stopped beside the answers."""
    end = time.monotonic() + seconds
    while _runs(world) and time.monotonic() < end:
        time.sleep(0.05)
    return not _runs(world)


def test_who_may_ask_and_what(world):
    assert world.ask("one", key="wrong")["status"] == 401
    assert world.ask("one", key="")["status"] == 401
    assert world.ask("")["status"] == 400
    assert world.ask("one", session="")["status"] == 400


@pytest.mark.parametrize("text,refusal", [("FAIL", "could not answer"), ("REFUSE", "could not answer"),
                                          ("FULL", "not available")])
def test_a_run_that_does_not_come_to_an_answer(world, text, refusal):
    """Also one Hermes has no place for until the time limit: the process answers, so it is left alone."""
    before = world.status()["pid"]
    said = world.ask(text)
    assert refusal in said["text"] and said["done"] and said["seconds"] < 6
    assert world.status()["pid"] == before
    assert world.ask("next")["text"].startswith("heard")


def test_a_slow_answer_is_stopped_and_the_process_kept(world):
    before = world.status()["pid"]
    said = world.ask("SLOW 60")
    assert "took too long" in said["text"] and 5 <= said["seconds"] < 6.5
    assert world.status()["pid"] == before and world.ask("next")["text"].startswith("heard")


def test_an_answer_that_does_not_stop(make):
    """Its own refusal comes in time; the other conversation's answer in the same process is interrupted, and both go
    on in the next one with what they knew."""
    world = make({"member_turn_seconds": 8})
    world.broker.start()
    before = world.until("up", 20)
    world.ask("one", "hang")
    hanging = world.ask_meanwhile("HANG", "hang")
    time.sleep(7)                                       # its own time limit is later than the other's end
    beside = world.ask_meanwhile("SLOW 60", "beside")
    first, second = hanging.answer(10), beside.answer(10)
    assert "took too long" in first["text"] and first["seconds"] < 9.5
    assert "interrupted" in second["text"] and second["done"]
    assert world.until("up", 10, starts=2)["pid"] != before["pid"]
    assert world.ask("two", "hang")["text"] == "heard 3"
    assert world.ask("two", "beside")["text"] == "heard 2"


def test_an_answer_that_works_on_and_holds_up_nobody_is_let_come_to_its_end(make):
    """As while Hermes makes pictures smaller, in which it cannot be stopped: the others have their answers meanwhile, and it is the
    same process all the time. Its own refusal comes in time."""
    world = make({"member_turn_seconds": 12})
    world.broker.start()
    before = world.until("up", 20)
    working = world.ask_meanwhile("WORK 22", "work")
    time.sleep(12 + 0.5 + 5 - 3)                        # until shortly before it was the end of all of them
    beside = world.ask_meanwhile("SLOW 6", "beside")
    assert "took too long" in working.answer(10)["text"] and beside.answer(20)["text"].startswith("heard")
    time.sleep(3)
    assert world.status()["pid"] == before["pid"] and world.ask("next", "work")["text"].startswith("heard")


@pytest.mark.parametrize("settings,at_least,at_most", [({"member_turn_seconds": 60}, 5, 12), ({}, 5, 6.5)])
def test_a_process_that_falls_silent(make, settings, at_least, at_most):
    """After the silence, not after the time limit; the refusal within the time limit all the same."""
    world = make(settings)
    world.broker.start()
    before = world.until("up", 20)
    said = world.ask("MUTE")
    assert said["done"] and "Please try again" in said["text"] and at_least <= said["seconds"] < at_most
    assert world.until("up", 20, starts=2)["pid"] != before["pid"]
    assert world.ask("next")["text"] == "heard 2"


def test_a_silent_process_that_works_has_the_whole_time_limit(make):
    world = make({"member_turn_seconds": 12})
    world.broker.start()
    world.until("up", 20)
    said = world.ask("SPIN")
    assert "took too long" in said["text"] and 12 <= said["seconds"] < 14
    world.until("up", 14, starts=2)                     # it answers nobody: not as long again, as one that does would have
    assert world.ask("next")["text"] == "heard 2"


def test_a_stopped_process_is_no_answer_and_no_end(world):
    """A second Hermes held up for less than the silence is not ended for it (rule: never from one question)."""
    before = world.status()
    waiting = world.ask_meanwhile("SLOW 1", "s")
    time.sleep(0.5)
    os.kill(before["pid"], signal.SIGSTOP)
    time.sleep(3.5)
    os.kill(before["pid"], signal.SIGCONT)
    assert waiting.answer(10)["text"] == "heard 1"
    assert world.status()["starts"] == 1


@pytest.mark.parametrize("text,at", [("FULL", 4.5), ("SLOW 60", 4.8)])
def test_a_question_without_an_answer_at_the_time_limit_is_no_end(world, text, at):
    """Before Hermes had taken it, and after: the refusal comes in time, the process has its time to answer."""
    asked = world.ask_meanwhile(text, "s")
    time.sleep(at)
    pid = world.status()["pid"]
    os.kill(pid, signal.SIGSTOP)
    time.sleep(2)
    os.kill(pid, signal.SIGCONT)
    said = asked.answer(5)
    assert "Please try again" in said["text"] and said["seconds"] < 6.5
    assert world.ask("next", "beside")["text"] == "heard 1"
    time.sleep(2)
    assert _all_settled(world) and world.status()["starts"] == 1, world.log()


def test_a_run_hermes_took_after_the_time_limit_is_asked_to_stop_first(make):
    world = make({"member_silence_seconds": 10})
    world.broker.start()
    pid = world.until("up", 20)["pid"]
    os.kill(pid, signal.SIGSTOP)
    asked = world.ask_meanwhile("SLOW 60", "s")
    time.sleep(6)
    os.kill(pid, signal.SIGCONT)
    assert "too long" in asked.answer(1)["text"]
    assert world.ask("next", "s")["text"].startswith("heard")
    assert _all_settled(world) and world.status()["starts"] == 1


def test_an_answer_that_takes_its_time_to_stop(world):
    """It works, so the process and the answers beside it are left alone for a while longer."""
    late = world.ask_meanwhile("LATE", "late")
    time.sleep(4)
    beside = world.ask_meanwhile("SLOW 4", "beside")
    assert "took too long" in late.answer(10)["text"]
    assert beside.answer(10)["text"] == "heard 1"
    assert world.status()["starts"] == 1 and world.ask("next", "late")["text"].startswith("heard")


def test_one_that_gives_up_waiting_for_a_place_ends_nobody(world):
    beside = world.ask_meanwhile("SLOW 4", "beside")
    world.ask("FULL", give_up_after=1)
    assert beside.answer(10)["text"] == "heard 1"
    assert _all_settled(world) and world.status()["starts"] == 1


def test_a_broker_that_was_held_up_ends_nothing(world):
    """It asked nothing in that time, so it knows nothing."""
    waiting = world.ask_meanwhile("SLOW 1", "s")
    time.sleep(0.5)
    os.kill(world.broker.process.pid, signal.SIGSTOP)
    time.sleep(7)
    os.kill(world.broker.process.pid, signal.SIGCONT)
    assert waiting.answer(10)["done"]
    assert world.status()["starts"] == 1, world.log()


def test_a_process_that_dies_in_the_middle(world):
    said = world.ask("DIE")
    assert "interrupted" in said["text"] and said["seconds"] < 3
    world.until("up", 10, starts=2)
    assert world.ask("next")["text"] == "heard 2"


def test_a_request_that_was_given_up_stops_its_run(world):
    world.ask("SLOW 60", give_up_after=1)
    began = time.monotonic()
    assert world.ask("next")["text"].startswith("heard")
    assert time.monotonic() - began < 4 and world.status()["starts"] == 1


# ── its start and its end ─────────────────────────────────────────────────────────────────────────

def test_a_slow_start_is_left_alone_and_the_member_told(make):
    """T13: it works for longer than a member waits, longer than it may stand still, longer than an answer may take."""
    world = make(start="slow 8")
    world.broker.start()
    said = world.ask("hello")
    assert "not available" in said["text"] and 4.5 < said["seconds"] < 6.5
    assert world.until("up", 20)["starts"] == 1
    assert world.ask("hello")["text"] == "heard 1"


@pytest.mark.parametrize("start", ["stuck", "exit"])
def test_a_folder_it_does_not_start_in_is_replaced_once(make, start):
    """T12."""
    world = make({"member_lives_before_new_folder": 2}, start=start)
    world.broker.start()
    world.until("up", 40)
    assert world.status()["starts"] == 3
    assert world.ask("hello")["text"] == "heard 1"
    time.sleep(0.5)
    assert [(folder / "hermes" / "start").read_text() for folder in world.aside()] == [start]
    said = world.status()["set_aside"][0]
    assert said["why"] == "2 in a row answered nobody" and "comes_back" not in said
    assert abs(calendar.timegm(time.strptime(said["since"], "%Y-%m-%dT%H:%M:%SZ")) - time.time()) < 60
    assert not (world.member.folder / "run.on-trial").exists()


def test_a_new_folder_that_does_no_better_is_given_back(make):
    """The reason lies elsewhere (here: a file the plugin itself writes). Members' conversations are not lost for it."""
    world = make({"member_lives_before_new_folder": 1, "member_restart_pause_seconds": 2}, files={"start": "exit"})
    (world.home / "conversations").write_text("theirs")
    world.broker.start()
    world.until("paused", 20, starts=4)
    said = world.ask("hello")
    assert "not available" in said["text"]
    log = world.log()
    assert log.count("trying a new folder") == 1 and log.count("the old one is back") == 1 and "exit 4" in log
    assert (world.home / "conversations").read_text() == "theirs"
    assert not list(world.member.folder.glob("run.*-*"))
    assert [(f / "hermes" / "conversations").exists() for f in world.aside()] == [False]    # the new one: kept as well


def test_a_death_from_outside_does_not_end_the_trial(make):
    world = make({"member_lives_before_new_folder": 1}, start="exit")
    world.broker.start()
    for starts in (2, 3):
        os.kill(world.until("up", 20, starts=starts)["pid"], signal.SIGKILL)
    world.until("up", 20, starts=4)
    assert world.ask("hello")["text"] == "heard 1" and "the old one is back" not in world.log()


def test_a_new_folder_nobody_has_written_to_yet_is_kept(make):
    """It starts in it, is ended as nobody writes, and starts in it again."""
    world = make({"member_lives_before_new_folder": 1, "member_idle_minutes": 0.02}, start="stuck")
    world.broker.start()
    world.until("asleep", 40)
    assert world.ask("hello")["text"] == "heard 1"
    time.sleep(0.5)
    assert [(folder / "hermes" / "start").read_text() for folder in world.aside()] == ["stuck"]


def test_a_gateway_that_restarts_during_the_trial_loses_nothing(make):
    """The old folder and its conversations are where the next broker looks for them."""
    world = make({"member_lives_before_new_folder": 1, "member_restart_pause_seconds": 3}, files={"start": "exit"})
    (world.home / "conversations").write_text("theirs")
    for _ in range(4):
        world.broker.start()
        end = time.monotonic() + 20
        while not (world.member.folder / "run.on-trial").exists() and time.monotonic() < end:
            time.sleep(0.02)
        world.broker.stop(10)
    world.broker.start()
    world.until("paused", 30, starts=3)
    kept = [*world.member.folder.glob("run*/hermes/conversations"), *world.member.folder.glob(
        "set-aside/*/run/hermes/conversations")]
    assert [p.read_text() for p in kept] == ["theirs"], world.log()


@pytest.mark.parametrize("start", ["stuck", "exit"])
def test_without_the_operator_no_conversation_begins_again(make, start):
    """It starts in its folder again and again, the state says what the operator can do, and what he does helps: here he
    mends what is wrong."""
    world = make({"member_new_folders": 0, "member_lives_before_new_folder": 2})
    world.broker.start()
    world.until("up", 20)
    assert world.ask("one")["text"] == "heard 1"
    (world.home / "start").write_text(start)
    os.kill(world.status()["pid"], signal.SIGKILL)
    status = world.until("paused", 40, starts=4)
    assert "in a row answered nobody" in status["why"] and "with the gateway stopped" in status["why"]
    assert status["set_aside"] == [] and "not available" in world.ask("two")["text"]
    (world.home / "start").unlink()
    world.until("up", 20, starts=5)
    assert world.ask("two")["text"] == "heard 2" and world.aside() == [] and "trying a new folder" not in world.log()


def test_without_the_operator_a_folder_that_grew_too_large_is_held(make):
    """With all in it. He moves it away, as the state says, and members' conversations begin again in a new one."""
    world = make({"member_new_folders": 0, "member_folder_mb": 256, "member_turn_seconds": 60})
    world.broker.start()
    world.until("up", 20)
    assert world.ask("FILL 270")["done"]
    status = world.until("held", 20)
    assert "grown too large" in status["why"] and "member_new_folders is 0" in status["why"] and world.aside() == []
    place = world.member.folder / "set-aside" / "mine"
    place.mkdir(parents=True)
    os.rename(world.home.parent, place / "run")
    world.until("up", 20, starts=2)
    assert world.ask("one")["text"] == "heard 1"
    assert (place / "run" / "hermes" / "filled").exists() and world.aside() == [place / "run"]


@pytest.mark.parametrize("when", ["between two", "during the start"])
def test_who_takes_its_port_costs_no_conversation(make, thief, when):
    """Whoever opens it as Hermes does, which another second Hermes cannot: the next start has another port, nothing is
    sent to the one that has the old one, and one start in vain would be enough for a new folder here."""
    world = make({"member_lives_before_new_folder": 1})
    world.broker.start()
    first = world.until("up", 20)["pid"]
    assert world.ask("one")["text"] == "heard 1"
    port = _port_of(first)
    if when == "between two":
        heard = thief(port)
        os.kill(first, signal.SIGKILL)
    else:
        (world.home / "start").write_text("slow 3")
        os.kill(first, signal.SIGKILL)
        world.until("starting", 20, starts=2)
        heard = thief(port)
        end = time.monotonic() + 20
        while "its port" not in world.status()["why"] and time.monotonic() < end:
            time.sleep(0.02)
        assert "something else answers on its port" in world.status()["why"], world.log()
        (world.home / "start").unlink()
    assert _port_of(world.until("up", 20, starts=2 if when == "between two" else 3)["pid"]) != port
    assert world.ask("two")["text"] == "heard 2" and world.aside() == [] and heard() == "in\n"


REACHES = """
import json, socket

def reaches(port):
    try:
        socket.create_connection(("127.0.0.1", port), 5).close()
        return True
    except PermissionError:
        return False

print(json.dumps([reaches(port) for port in PORTS]), flush=True)
"""


class Two:
    """One broker with two member profiles, ``a`` and ``b``."""

    def __init__(self, folder: Path) -> None:
        self.folder, self.members = folder, {
            name: Member(name=name, folder=folder / name, key=f"{KEY}-{name}", path=FAKE, code=(str(TESTS),)) for name in "ab"}
        self.broker = Broker(port=0, folder=folder, settings=QUICK, members=list(self.members.values()))

    def until_up(self, **starts) -> dict:
        end = time.monotonic() + 20
        while time.monotonic() < end:
            said = self.broker.status().get("members", {})
            if said and all(m["state"] == "up" and m["starts"] >= starts.get(name, 1) for name, m in said.items()):
                return said
            time.sleep(0.05)
        raise AssertionError((self.folder / "broker.log").read_text())

    def does(self, name: str, code: str) -> str:
        """The line that Python prints in the second Hermes of ``name``."""
        link = http.client.HTTPConnection("127.0.0.1", self.broker.port, timeout=25)
        link.request("POST", "/v1/chat/completions", json.dumps({"messages": [{"role": "user", "content": f"DO {code}"}]}), {
            "Authorization": f"Bearer {self.members[name].key}", "Content-Type": "application/json",
            "X-Hermes-Session-Id": "s"})
        assert b"heard " in link.getresponse().read()
        link.close()
        return (self.folder / name / "run" / "hermes" / "did").read_text()


@pytest.fixture
def two(tmp_path):
    both = Two(tmp_path)
    both.broker.start()
    try:
        yield both
    finally:
        both.broker.close(10)


@pytest.mark.skipif(landlock_abi() < 4, reason="Landlock says nothing about ports before that, and the state says so")
def test_no_second_hermes_reaches_the_broker_or_another_one(two, thief):
    """With enough connections to either, held where nobody counts them, one member profile kept all of them from being
    answered. It reaches what else listens on the machine, as its model may. The same where the other one has another port
    by now, as a program took its own: this one still runs, and what it is shut out from was said when it started."""
    pids = {name: said["pid"] for name, said in two.until_up().items()}

    def reaches(*ports) -> list:
        return json.loads(two.does("a", REACHES.replace("PORTS", json.dumps(ports))))

    first = _port_of(pids["b"])
    with socket.create_server(("127.0.0.1", 0)) as model:
        assert reaches(two.broker.port, first, _port_of(pids["a"]), model.getsockname()[1]) == [False, False, True, True]
    heard = thief(first)
    os.kill(pids["b"], signal.SIGKILL)
    said = two.until_up(b=2)
    second = _port_of(said["b"]["pid"])
    assert heard() == "in\n" and second != first
    assert said["a"]["pid"] == pids["a"] and reaches(second) == [False]


SHARE = """
import json, socket
some = [socket.socket(), socket.socket(socket.AF_INET6), socket.socket(type=socket.SOCK_DGRAM), socket.socket(), socket.socket()]
some[0].listen(), some[1].listen(), some[2].connect(("127.0.0.1", 53)), some[3].bind(("127.0.0.1", 0))
some[4].connect(("127.0.0.1", PORT))
print(json.dumps([each.getsockname()[1] for each in some]), flush=True)
"""


@pytest.mark.skipif(not makes_sockets_elsewhere(), reason="a kernel before 6.3, and the state says so")
def test_each_has_ports_of_its_own_share_only(two):
    """And the state says which."""
    members = two.until_up()
    shares = {name: range(said["limits"]["ports"][0], said["limits"]["ports"][1] + 1) for name, said in members.items()}
    first, last = map(int, Path("/proc/sys/net/ipv4/ip_local_port_range").read_text().split())
    assert not set(shares["a"]) & set(shares["b"]) and len(shares["a"]) == len(shares["b"]) == (last - first + 1) // 8
    for name, share in shares.items():
        has = json.loads(two.does(name, SHARE.replace("PORT", str(_port_of(members[name]["pid"])))))
        assert set(has) <= set(share), (name, has, share)


def test_its_files_are_counted_while_it_asks_for_sockets_without_a_pause(make):
    """The one that counts and the one that makes its sockets are the same process."""
    world = make({"member_open_files": 256})
    world.broker.start()
    world.until("up", 20)
    world.ask("DO " + DOING + """
def asks():
    while True:
        socket.socket().close()
for _ in range(20):
    if os.fork() == 0:
        asks()
time.sleep(1)
kept = [socket.socket() for _ in range(300)]
print("done", flush=True)
time.sleep(3600)""")
    began = time.monotonic()
    world.until("up", 20, starts=2)
    assert "more than the 256 open files" in world.log() and time.monotonic() - began < 15


def test_it_has_the_same_port_after_every_start(world):
    ports = set()
    for starts in (1, 2, 3):
        pid = world.until("up", 20, starts=starts)["pid"]
        ports.add(_port_of(pid))
        os.kill(pid, signal.SIGKILL)
    assert len(ports) == 1


def test_it_has_the_same_port_after_the_broker_ended_it(make):
    """It still listens there when the next start begins, and is not taken for somebody else: the others are kept from
    this port, not from one it would get instead."""
    world = make({"member_folder_mb": 256})
    world.broker.start()
    port = _port_of(world.until("up", 20)["pid"])
    with open(world.home / "large", "wb") as large:
        os.posix_fallocate(large.fileno(), 0, 300 << 20)
    assert _port_of(world.until("up", 20, starts=2)["pid"]) == port, world.log()


@pytest.mark.parametrize("which", ["second", "keeper"])
def test_deaths_from_outside_say_nothing_about_the_folder(make, which):
    """The kernel's, where memory runs out: it is the first in line, whatever takes the memory. Also in the middle of
    an answer."""
    world = make({"member_lives_before_new_folder": 1})
    world.broker.start()
    world.until("up", 20)
    assert world.ask("one")["text"] == "heard 1"
    for starts in range(1, 5):
        second = world.until("up", 20, starts=starts)["pid"]
        asked = world.ask_meanwhile("SLOW 60", "beside")
        time.sleep(0.5)
        os.kill(second if which == "second" else processes()[second][0], signal.SIGKILL)
        assert "interrupted" in asked.answer(5)["text"]
    world.until("up", 20, starts=5)
    assert world.ask("two")["text"] == "heard 2" and "new folder" not in world.log()


@pytest.mark.parametrize("how, exit", [("abort", -6), ("crash", -11), ("error", 1)])
def test_one_that_breaks_off_with_its_memory_full_is_counted(make, how, exit):
    """However it does: a library that gets none aborts the process, a stack that cannot grow ends it, and so does an error nobody
    caught. What a member reads is what one reads whenever it ends. Something in its folder may be what fills it: after so many in a
    row that answered nobody a new one is tried, where the operator allows that, as after any other end of its own."""
    world = make({"member_lives_before_new_folder": 3, "member_memory_mb": 1024})
    world.broker.start()
    assert world.until("up", 20)["out_of_memory"] == 0
    for ends in range(1, 4):
        assert "trying a new folder" not in world.log()
        said = world.ask(f"BREAK {how} full", f"s{ends}")
        assert "interrupted" in said["text"] and said["done"]
        status = world.until("up", 20, starts=ends + 1)
        assert status["out_of_memory"] == ends, world.log()
        assert world.log().count(f"is gone: it ended by itself (exit {exit}); its memory (member_memory_mb) had been full") == ends
    assert "3 in a row answered nobody; trying a new folder" in world.log()
    assert world.ask("next", "after")["text"] == "heard 1" and len(world.aside()) == 1


@pytest.mark.parametrize("what", ["abort never", "abort was", "error never", "wait full"])
def test_an_end_that_is_not_for_want_of_memory_is_not_counted(make, what):
    """One that never had too little, or not for longer than an end takes; and one that a signal of somebody else ends while it is full."""
    world = make({"member_memory_mb": 1024})
    world.broker.start()
    pid = world.until("up", 20)["pid"]
    asked = world.ask_meanwhile(f"BREAK {what}", "s1")
    if what == "wait full":
        for number in (signal.SIGTERM, signal.SIGKILL):
            until = time.monotonic() + 5
            while not (world.home / "full").exists() and time.monotonic() < until:
                time.sleep(0.02)
            (world.home / "full").unlink()
            time.sleep(0.3)                             # it is looked at in the meantime
            os.kill(pid, number)
            assert "interrupted" in asked.answer(5)["text"]
            pid = world.until("up", 20, starts=2 if number == signal.SIGTERM else 3)["pid"]
            asked = world.ask_meanwhile(f"BREAK {what}" if number == signal.SIGTERM else "next", "s1")
    assert asked.answer(10)["done"]
    status = world.until("up", 20, starts=3 if what == "wait full" else 2)
    assert status["out_of_memory"] == 0 and "had been full" not in world.log(), world.log()


def test_a_killed_one_is_counted_by_the_kernels_count_or_the_log_says_that_nobody_can_tell(make, tmp_path, monkeypatch):
    """That count in a file that is written here, or is not there. It cannot be read when the first is killed, nor when the second is
    started: what the first has read counts then. Members read the same each time, and the next one is there at once."""
    said, code = tmp_path / "count", tmp_path / "dsp"
    shutil.copytree(TESTS.parent / "dsp", code, ignore=shutil.ignore_patterns("__pycache__"))
    place = code / "broker" / "second_hermes.py"
    before, head, after = place.read_text().partition("def kills_for_memory(")
    place.write_text(f"{before}def memory_events():\n    return Path({str(said)!r})\n\n\n{head}{after}")
    monkeypatch.setattr("dsp.broker.launch.MAIN", code / "broker" / "main.py")
    said.write_text("oom_kill 3\n")
    world = make({"member_lives_before_new_folder": 1, "member_turn_seconds": 60})
    world.broker.start()
    for starts, (then, counted, unsure) in enumerate([(None, 0, 1), (4, 1, 1), (4, 1, 1), (5, 2, 1)], 1):
        pid = world.until("up", 20, starts=starts)["pid"]
        asked = world.ask_meanwhile("SLOW 60", f"s{starts}")
        time.sleep(0.5)                                 # it is looked at in the meantime
        if then is None:
            said.unlink()
        else:
            said.with_suffix(".new").write_text(f"oom_kill {then}\n")
            os.replace(said.with_suffix(".new"), said)
        os.kill(pid, signal.SIGKILL)
        assert "interrupted" in asked.answer(5)["text"]
        assert world.until("up", 20, starts=starts + 1)["out_of_memory"] == counted, world.log()
        log = (world.folder / "broker.log").read_text()
        assert log.count("its count of such ends could not be read; not counted") == unsure, log
        assert log.count("is gone: the system ended it, as this machine or container had no memory left (exit -9)") == counted, log
    assert world.aside() == []


def test_the_runs_go_with_the_folder_they_are_in(make):
    world = make({"member_lives_before_new_folder": 1}, start="exit")
    left = {"runs": {"k": {"session": "s9", "by": "m", "run_id": "run_of_the_old_folder"}}, "names": {}}
    (world.member.folder / "runs.json").write_text(json.dumps(left))
    world.broker.start()
    world.until("up", 20)
    assert json.loads((world.aside()[0].parent / "runs.json").read_text()) == left
    assert world.status()["set_aside"][0]["comes_back"] is True
    assert _runs(world) == {}


def test_a_full_disk_is_no_reason_for_a_new_folder(make):
    """Nothing the plugin writes can be written: said so, tried again, the folder kept."""
    world = make({"member_lives_before_new_folder": 1}, files={"a/" + "x" * 300: "too long a name for any disk"})
    world.broker.start()
    world.until("paused", 20, starts=0)
    time.sleep(2)
    assert "its folder:" in world.log() and "new folder" not in world.log()


def test_something_else_on_its_port_is_not_taken_for_it(make):
    """Nor shown the key: it is the same after every start."""
    world = make(files={"start": "port"})
    world.broker.start()
    world.until("paused", 20, starts=2)
    assert "something else answers on its port" in world.log()
    assert "new folder" not in world.log()
    assert not (world.home / "shown-a-key").exists()


def test_after_a_quiet_time_it_ends_and_the_next_message_starts_it(make):
    world = make({"member_idle_minutes": 0.02})
    world.broker.start()
    world.until("asleep", 30)
    assert _no_second(world)
    assert world.ask("hello")["text"] == "heard 1"
    assert world.status()["starts"] == 2


def _no_second(world) -> bool:
    return not gone(below(world.broker.process.pid), 5)


@pytest.mark.parametrize("how", ["stop", "kill", "stubborn", "forked"])
def test_nothing_is_left_when_the_gateway_goes(make, tmp_path, how):
    """T15: the gateway ends, or is killed; ``stubborn``: and the second Hermes does not react to a request to end;
    ``forked``: and a process it forked still holds its end of the broker's pipe."""
    code = f"""
import json, sys, time
sys.path[:0] = [{str(TESTS.parent)!r}, {str(TESTS)!r}]
from pathlib import Path
from fakes.broker_world import World
settings = {dict(QUICK, member_turn_seconds=60)!r}
world = World(Path({str(tmp_path / 'g')!r}), settings, path={FAKE!r}, code=({str(TESTS)!r},))
world.home.mkdir(parents=True, exist_ok=True)
{'(world.home / "stubborn").touch()' if how == "stubborn" else ''}
world.broker.start()
forked = 0
if {how == "forked"}:
    import os
    forked = os.fork()
    if not forked:
        time.sleep(3600)
print(world.port, forked, flush=True)
sys.stdin.readline()
"""
    gateway = subprocess.Popen([sys.executable, "-c", code], stdin=subprocess.PIPE, stdout=subprocess.PIPE, text=True)
    there = World(tmp_path / "g", QUICK, path=FAKE)
    there.port, forked = map(int, gateway.stdout.readline().split())
    there.broker.running = lambda: gateway.poll() is None
    there.until("up", 20)
    assert there.ask("LEAVE")["text"] == "heard 1"
    every = below(gateway.pid) - {forked}
    assert int((there.home / "left").read_text()) in every and len(every) == 4
    there.ask_meanwhile("SLOW 60", "s")
    time.sleep(0.5)
    if how == "stop":
        gateway.stdin.close()
    else:
        gateway.kill()
    gateway.wait()
    if forked:
        assert not gone(every, 14) and gone({forked}, 0), there.log()
        os.kill(forked, signal.SIGKILL)
    assert not gone(every, 8), there.log()


@pytest.mark.parametrize("which", ["broker", "keeper", "second"])
def test_nothing_is_left_when_one_of_them_is_killed(world, which):
    world.ask("LEAVE")
    left = int((world.home / "left").read_text())
    broker = world.broker.process.pid
    keeper, second = next(iter(_children(broker))), world.status()["pid"]
    os.kill({"broker": broker, "keeper": keeper, "second": second}[which], signal.SIGKILL)
    if which == "broker":
        world.broker.process.wait()
        assert not gone({keeper, second, left}, 5)
        return
    assert not gone({keeper, second, left}, 5)
    assert world.until("up", 10, starts=2)["pid"] != second
    assert world.ask("next")["text"].startswith("heard")


def _grows(path: Path, seconds: float = 0.5) -> bool:
    before = path.stat().st_size
    time.sleep(seconds)
    return path.stat().st_size > before


@pytest.fixture
def a_busy_machine():
    """One with so many processes that reading the list of them takes a while."""
    others = []
    try:
        for _ in range(800):
            others.append(subprocess.Popen(["sleep", "600"], stdin=subprocess.DEVNULL))
        yield
    finally:
        for process in others:
            process.kill()
        for process in others:
            process.wait()


@pytest.mark.parametrize("which", ["second", "broker", "gateway"])
def test_processes_that_start_another_and_end_are_ended_too(a_busy_machine, world, which):
    """Each of them is gone before anybody who reads a list of processes gets to it, and there are several such."""
    assert world.ask("HOP 12")["text"] == "heard 1"
    hops, second = world.home / "hops", world.status()["pid"]
    assert _grows(hops)
    if which == "second":
        os.kill(second, signal.SIGKILL)
        world.until("up", 10, starts=2)
    elif which == "broker":
        world.broker.process.kill()
        world.broker.process.wait()
        time.sleep(2)
    else:
        world.broker.stop(10)
    assert not _grows(hops)


def test_the_keeper_signals_nobody_but_its_own(world):
    """It ends "everybody it may signal": that is only done where the kernel has narrowed that down, which is seen from
    outside by who is still there. A bystander of the same user is this very test."""
    from dsp.broker.confine import landlock_abi

    keeper = next(iter(_children(world.broker.process.pid)))
    bystander = subprocess.Popen(["sleep", "60"], start_new_session=True)
    os.kill(world.status()["pid"], signal.SIGKILL)
    world.until("up", 10, starts=2)
    assert not gone({keeper}, 5) and bystander.poll() is None and world.broker.running()
    bystander.kill()
    bystander.wait()
    code = f"""
import os, sys
sys.path.insert(0, {str(TESTS.parent)!r})
from dsp.broker.keeper import Keeper
keeper = Keeper({{}})
keeper.stand_apart()
try:
    os.kill(os.getppid(), 0)
    print(keeper.apart, "reaches its parent")
except PermissionError:
    print(keeper.apart, "does not")
"""
    said = subprocess.run([sys.executable, "-c", code], capture_output=True, text=True, check=True).stdout.strip()
    assert said == ("True does not" if landlock_abi() >= 6 else "False reaches its parent")


def test_the_second_hermes_goes_with_its_keeper_when_the_broker_is_gone_too(world):
    """The kernel ends it then: nobody of the plugin is left to do so. (What it had started in a session of its own
    would stay; that takes two kills at once.)"""
    broker = world.broker.process.pid
    keeper, second = next(iter(_children(broker))), world.status()["pid"]
    os.kill(broker, signal.SIGSTOP)                     # it cannot see to it any more
    os.kill(keeper, signal.SIGKILL)
    assert not gone({second}, 5)
    os.kill(broker, signal.SIGKILL)
    world.broker.process.wait()


def test_two_of_them_never_share_a_folder(make, monkeypatch, tmp_path):
    """A second broker for the same folder: its second Hermes waits for the first one to be gone, and says why. What the
    living one uses is left alone."""
    runtime = tmp_path / "runtime"
    runtime.mkdir(mode=0o700)
    monkeypatch.setenv("XDG_RUNTIME_DIR", str(runtime))
    world = make()
    world.broker.start()
    world.until("up", 20)
    (sockets,) = runtime.iterdir()
    twin = World(world.folder.parent / "twin", QUICK, path=FAKE, code=(str(TESTS),))
    object.__setattr__(twin.member, "folder", world.member.folder)
    twin.broker._orders["members"][0]["folder"] = str(world.member.folder)
    twin.broker.start()
    twin.until("paused", 30, starts=2)
    assert "an earlier process still uses the folder" in twin.log()
    assert "new folder" not in twin.log() and world.ask("hello")["text"] == "heard 1"
    assert list(runtime.iterdir()) == [sockets]
    world.broker.stop(10)
    twin.until("up", 20)
    assert twin.ask("hello")["text"] == "heard 2"
    twin.broker.close(10)


def test_trouble_of_the_moment_costs_no_conversation(world):
    """An HTTP 500, as Hermes gives where its database is locked: while the next one settles what an ended one left, and
    while an answer is waited for."""
    world.ask("one")
    waiting = world.ask_meanwhile("SLOW 60", "s1")
    time.sleep(0.5)
    (world.home / "trouble").write_text("/resolve-unknown")
    os.kill(world.status()["pid"], signal.SIGKILL)
    waiting.answer(5)
    world.until("up", 20, starts=2)
    assert world.ask("two")["text"] == "heard 3" and not (world.home / "trouble").exists()
    slow = world.ask_meanwhile("SLOW 2", "s1")
    time.sleep(1)
    (run_id,) = [i for i, r in json.loads((world.home / "runs.json").read_text()).items() if r["text"] == "SLOW 2"]
    (world.home / "trouble").write_text(run_id)
    assert slow.answer(10)["text"] == "heard 4" and not (world.home / "trouble").exists()


def test_a_run_the_next_one_takes_up_by_itself_blocks_nothing(make):
    """A message that waited in its conversation when the process was killed: Hermes begins it after the next start, with
    nobody waiting for it, and here it hangs. It ends like any run that does not stop, not with the patience of the
    next member who writes there."""
    from dsp.broker.second_hermes import key_mark, second_key

    world = make()
    (world.home / "runs.json").write_text(json.dumps({"run_0": {
        "owner": second_key(KEY)[:8], "key": "k", "status": "queued", "session": "s1", "text": "HANG"}}))
    (world.member.folder / "runs.json").write_text(json.dumps({
        "runs": {"k": {"session": "s1", "by": key_mark(KEY), "run_id": "run_0"}}, "names": {}}))
    world.broker.start()
    world.until("up", 20, starts=2)                     # the first one went with the run that did not stop
    assert world.ask("next")["text"] == "heard 2", world.log()
    assert _all_settled(world)


def test_nothing_stays_in_the_gateway_of_a_broker_that_ended(world):
    threads = threading.active_count()
    for _ in range(3):
        world.broker.process.kill()
        world.broker.process.wait()
        world.broker.start()
    end = time.monotonic() + 5
    while threading.active_count() > threads and time.monotonic() < end:
        time.sleep(0.05)
    assert threading.active_count() <= threads
    world.until("up", 30)


def test_the_end_in_the_middle_of_a_start(make, monkeypatch, tmp_path):
    runtime = tmp_path / "runtime"
    runtime.mkdir(mode=0o700)
    monkeypatch.setenv("XDG_RUNTIME_DIR", str(runtime))
    world = make(start="slow 4")
    world.broker.start()
    world.until("starting", 10, starts=1)
    time.sleep(1)
    every = below(world.broker.process.pid)
    assert len(every) == 2 and len(list(runtime.iterdir())) == 1
    world.broker.stop(10)
    assert not gone(every, 0.5) and not list(runtime.iterdir()), world.log()


def test_started_again_right_after_it_was_told_to_end(world):
    first = world.broker.process.pid
    assert world.ask("one")["text"] == "heard 1"
    world.broker.stop()
    assert not world.broker.running()
    world.broker.start()
    assert world.broker.running() and world.broker.process.pid != first
    world.until("up", 20)
    assert world.ask("two")["text"] == "heard 2"


def test_a_new_broker_waits_for_what_the_last_one_still_writes(world):
    """It goes on from the same files: read before the last one has ended they would be out of date."""
    (world.home / "stubborn").touch()                   # it takes its whole second to end
    os.kill(world.status()["pid"], signal.SIGKILL)
    world.until("up", 10, starts=2)
    first = world.broker.process
    world.ask_meanwhile("SLOW 60", "s1")
    time.sleep(0.5)
    world.broker.stop()
    world.broker.start()
    waited = 0
    while first.poll() is None:                         # it says nothing of its own yet: it has read nothing
        assert world.status()["state"] == "?" or first.poll() is not None
        waited += 1
        time.sleep(0.01)
    assert waited > 10 and world.ask("two")["text"].startswith("heard"), world.log()


def test_a_new_key_does_not_leave_a_conversation_waiting(world, make):
    """Hermes shows a run to the key that started it, to no other: what the old one left can never be settled. The
    conversation begins anew instead of waiting forever."""
    world.ask("one")
    world.ask_meanwhile("SLOW 60", "s1")
    time.sleep(1)
    every = below(world.broker.process.pid)
    os.kill(world.broker.process.pid, signal.SIGKILL)
    world.broker.process.wait()
    assert not gone(every, 5)
    other = World(world.folder, QUICK, key="another-key-of-the-gateway-0123456789", path=FAKE, code=(str(TESTS),))
    other.broker.start()
    try:
        assert other.ask("two")["text"] == "heard 1"
        assert other.ask("three")["text"] == "heard 2"
        assert "begins anew" in other.log()
    finally:
        other.broker.close(10)


def test_its_own_log_does_not_grow_without_end(make):
    world = make({"member_log_mb": 2})
    world.broker.start()
    world.until("up", 20)
    with open(world.broker.log_file, "ab") as log:
        log.write(b"x" * ((1 << 20) + 1))
    end = time.monotonic() + 15
    while world.broker.log_file.stat().st_size > 1 << 20 and time.monotonic() < end:
        time.sleep(0.1)
    assert world.broker.log_file.stat().st_size < 1 << 20
    assert world.ask("one")["text"] == "heard 1" and "answered" in world.broker.log_file.read_text()
    assert world.broker.log_file.stat().st_mode & 0o777 == 0o600


def test_what_it_prints_is_bounded_and_holds_nobody_up(make):
    """At every moment, and the broker answers all the while."""
    world = make({"member_log_mb": 1, "member_turn_seconds": 60})
    world.broker.start()
    world.until("up", 20)
    printing = world.ask_meanwhile("PRINT 300", "s")
    most, slowest = 0, 0.0
    while printing.is_alive():
        began = time.monotonic()
        assert world.ask("one", key="wrong")["status"] == 401
        slowest = max(slowest, time.monotonic() - began)
        sizes = []
        for path in world.member.folder.glob("second.log*"):
            try:
                sizes.append(path.stat().st_size)
            except FileNotFoundError:                   # just put aside
                pass
        most = max(most, sum(sizes))
    assert printing.answer(1)["text"] == "heard 1"
    assert 1 << 18 < most <= 1 << 20 and slowest < 1.0


def test_a_folder_that_grows_too_large_is_laid_aside(make):
    """Its conversations are kept, and so are those of the one before: what becomes of them is for the operator to say."""
    world = make({"member_folder_mb": 256, "member_turn_seconds": 60})
    world.broker.start()
    world.until("up", 20)
    assert world.ask("one")["text"] == "heard 1"
    for starts in (2, 3):
        said = world.ask("FILL 270")
        assert "interrupted" in said["text"] or said["text"].startswith("heard")
        world.until("up", 20, starts=starts)
        assert world.ask("one")["text"] == "heard 1"
    assert "more than the 256 MiB it may" in world.log() and "too large" in world.log()
    assert [(folder / "hermes" / "filled").stat().st_size >= 250 << 20 for folder in world.aside()] == [True, True]
    assert all(json.loads((f / "hermes" / "runs.json").read_text()) for f in world.aside())     # what was said in it
    assert not (world.home / "filled").exists()
    assert sorted(p.name for p in world.member.folder.iterdir() if p.is_dir()) == ["run", "set-aside"]
    assert all("grown too large" in said["why"] for said in world.status()["set_aside"])


@pytest.mark.parametrize("which", ["second", "keeper", "broker"])
def test_a_folder_that_grew_right_before_its_end_is_laid_aside(make, which):
    """Between two looks nobody weighs it. The next one would not start in it, and it did not shrink by itself."""
    world = make({"member_folder_mb": 256, "member_turn_seconds": 60})
    world.broker.start()
    pid, broker = world.until("up", 20)["pid"], world.broker.process
    ended = {"second": pid, "keeper": processes()[pid][0], "broker": broker.pid}[which]
    with open(world.home / "large", "wb") as large:
        for _ in range(300):
            large.write(bytes(1 << 20))
    with contextlib.suppress(ProcessLookupError):       # on a slow disk its keeper has seen it before that
        os.kill(ended, signal.SIGKILL)
    if which == "broker":                               # nobody is left who heard of it but its keeper
        broker.wait()
        world.broker.start()
    # Not from the log: where its keeper was faster, the broker that was killed has said it, in its own.
    aside, = world.until("up", 20, starts=1 if which == "broker" else 2)["set_aside"]
    assert "grown too large" in aside["why"] and world.ask("next")["text"] == "heard 1"


def test_a_folder_that_is_too_large_without_having_grown_keeps_its_conversations(make):
    """Another program filled the disk, or the setting is smaller than what there is: that is for the operator."""
    world = make({"member_turn_seconds": 60})
    world.broker.start()
    world.until("up", 20)
    assert world.ask("FILL 270")["text"] == "heard 1"
    world.broker.close(10)
    smaller = World(world.folder, {**QUICK, "member_folder_mb": 256}, path=FAKE, code=(str(TESTS),))
    smaller.broker.start()
    status = smaller.until("held", 20)
    assert "not available" in (said := smaller.ask("hello"))["text"] and said["seconds"] < 2
    smaller.broker.close(10)
    assert "member_folder_mb" in status["why"] and status["starts"] == 0 and "new folder" not in smaller.log()
    world.broker.start()
    world.until("up", 20)
    assert world.ask("next")["text"] == "heard 2"


class Disk:
    """A disk that is as full as a test says, for the broker and the keeper: a copy of both that reads it from a file."""

    def __init__(self, folder: Path) -> None:
        self.said, self.code = folder / "left", folder / "dsp"
        shutil.copytree(TESTS.parent / "dsp", self.code, ignore=shutil.ignore_patterns("__pycache__"))
        keeper = self.code / "broker" / "keeper.py"
        before, main, after = keeper.read_text().rpartition('if __name__ == "__main__":')
        keeper.write_text(f"{before}def _free(place):\n    return int(open({str(self.said)!r}).read()), None, None\n\n\n"
                          f"{main}{after}")
        self.has(10_000)

    def has(self, mib: int) -> None:
        fresh = self.said.with_suffix(".new")
        fresh.write_text(str(mib << 20))
        os.replace(fresh, self.said)


@pytest.fixture
def disk(tmp_path, monkeypatch):
    disk = Disk(tmp_path)
    monkeypatch.setattr("dsp.broker.launch.MAIN", disk.code / "broker" / "main.py")
    return disk


def _port_of(pid: int) -> int:
    from dsp.broker.second_hermes import listens

    ports = {int(line.split()[1][-4:], 16) for line in Path("/proc/net/tcp").read_text().splitlines()[1:]}
    return next(port for port in ports if listens(pid, port))


@pytest.mark.parametrize("left", [130, 100, 0], ids=["it may have had a part in it", "nearly full", "calls"])
def test_what_others_do_costs_no_conversation(make, disk, left):
    """Another program, or another member profile, fills the disk or opens connections to it, while somebody waits for an
    answer, again and again. The answer is lost, the conversation is not: nobody takes it for a fault of the folder."""
    # The stand-in has a thread for each call, and one can take 72 MiB of addresses: how many of them do depends on how many processors
    # the machine has. So its memory is no limit here, but more than there are addresses, and it is ended for its open files.
    world = make({"member_folder_mb": 256, "member_open_files": 256, "member_turn_seconds": 60,
                  "member_memory_mb": sys.maxsize >> 20})
    world.broker.start()
    first = world.until("up", 20)["pid"]
    assert world.ask("one")["text"] == "heard 1"
    os.kill(first, signal.SIGKILL)                      # the ones after it answer nobody
    for starts in (2, 3, 4):
        port = _port_of(world.until("up", 20, starts=starts)["pid"])
        asked, calls = world.ask_meanwhile("SLOW 60", "beside"), []
        time.sleep(0.5)
        if left:
            disk.has(left)
        else:
            end = time.monotonic() + 20
            while asked.result is None and time.monotonic() < end:
                with contextlib.suppress(OSError):      # it takes a few at a time, and none when it has been ended
                    calls.append(socket.create_connection(("127.0.0.1", port), timeout=0.1))
        assert "interrupted" in asked.answer(10)["text"], world.log()
        disk.has(10_000)
        for call in calls:
            call.close()
    world.until("up", 20, starts=5)
    assert world.ask("two")["text"] == "heard 2", world.log()
    assert "new folder" not in (log := (world.folder / "broker.log").read_text()) and world.aside() == []
    assert log.count("ending process") == 3 and log.count("nearly full: it has 100 MiB left") >= 3 * (left == 100)
    assert len(re.findall(r"ending process \d+: it had more than the 256 open files it may", log)) == 3 * (left == 0)


@pytest.mark.parametrize("then", ["room", "less in it"])
def test_a_folder_that_grew_too_large_on_a_full_disk_is_kept_and_its_profile_held(make, disk, then):
    """There is no room to begin another one. Nothing is started and nothing removed, members are told at once, the
    operator sees where and why, and it goes on by itself."""
    world = make({"member_folder_mb": 256, "member_turn_seconds": 60})
    world.broker.start()
    world.until("up", 20)
    assert world.ask("one")["text"] == "heard 1"
    disk.has(200)
    assert "interrupted" in (said := world.ask("FILL 270"))["text"] or said["text"].startswith("heard")
    status = world.until("held", 20)
    assert status["pid"] is None and status["folder"] == str(world.home.parent) and status["starts"] == 1
    assert "grown too large" in status["why"] and "another folder needs" in status["why"]
    said = world.ask("two")
    assert "not available" in said["text"] and said["seconds"] < 2
    time.sleep(2.5)                                     # looked at again, and still so: said once in the log
    assert world.status()["state"] == "held" and world.status()["since"] == status["since"]
    assert world.log().count("held, nothing is started") == 1
    assert (world.home / "filled").stat().st_size >= 250 << 20 and world.aside() == []
    disk.has(10_000) if then == "room" else (world.home / "filled").unlink()
    world.until("up", 20, starts=2)
    kept = world.home if then == "less in it" else world.aside()[0] / "hermes"
    assert json.loads((kept / "runs.json").read_text())
    assert world.ask("two")["text"] == ("heard 3" if then == "less in it" else "heard 1")


def test_nothing_is_started_on_a_disk_that_is_nearly_full(make, disk):
    """The gateway has what is left. Another program filled it, so the folder stays, and the profile goes on by itself."""
    world = make({"member_idle_minutes": 0.02})
    world.broker.start()
    world.until("up", 20)
    assert world.ask("one")["text"] == "heard 1"
    world.until("asleep", 20)
    reserve, end = world.folder / "reserve", time.monotonic() + 10
    assert reserve.stat().st_blocks * 512 >= 118 << 20
    disk.has(117)
    while reserve.exists() and time.monotonic() < end:  # nobody runs that could take it: the gateway has that now
        time.sleep(0.05)
    assert not reserve.exists() and world.status()["state"] == "asleep"
    said = world.ask("two")
    assert "not available" in said["text"] and said["seconds"] < 2
    status = world.status()
    assert status["state"] == "held" and "117 MiB left, and a start needs 118" in status["why"] and status["starts"] == 1
    assert "Its folder has" in status["why"] and not reserve.exists()
    disk.has(236)
    world.until("up", 20, starts=2)
    assert world.ask("two")["text"] == "heard 2" and world.aside() == [] and reserve.exists()
    world.broker.close(10)
    assert not reserve.exists()


def test_how_much_of_the_disk_has_to_be_left_is_a_setting(make, disk):
    """For the reserve, before a start and while one runs."""
    disk.has(45)
    world = make({"member_disk_free_mb": 20})
    world.broker.start()
    world.until("up", 20)
    assert (world.folder / "reserve").stat().st_size == 20 << 20
    disk.has(21)
    time.sleep(1.5)
    assert world.status()["state"] == "up" and world.status()["starts"] == 1
    disk.has(19)
    said = "nearly full: it has 19 MiB left, and a start needs 20"
    assert said in world.until("held", 20)["why"]
    assert world.log().count(said) >= 2                 # its keeper ended it for that, and nothing is started
    disk.has(45)
    world.until("up", 20, starts=2)


def test_the_folder_for_sockets_is_for_sockets(make, monkeypatch, tmp_path):
    """It lies in memory on most machines, where it is not this program's to fill: files are refused (with Landlock), the
    rest is counted, and it is removed whatever was made of it."""
    from dsp.broker.confine import landlock_abi

    runtime = tmp_path / "runtime"
    runtime.mkdir(mode=0o700)
    monkeypatch.setenv("XDG_RUNTIME_DIR", str(runtime))
    world = make({"member_open_files": 1000})           # no more than that in there can be of use: it makes 1100
    world.broker.start()
    world.until("up", 20)
    (first,) = runtime.iterdir()
    assert world.ask("STUFF")["done"]
    world.until("up", 20, starts=2)
    assert "folder for sockets" in world.log() and not first.exists() and len(list(runtime.iterdir())) == 1
    assert "new folder" not in world.log()              # its home is not the reason
    assert (world.home / "stuffed").exists() == bool(landlock_abi())


def test_no_open_file_it_was_given_can_be_written(world):
    """Limits are on opening files. What it has open from its start it could write in any case, unseen: only the pipe to
    its log."""
    pid = world.status()["pid"]
    for number in os.listdir(f"/proc/{pid}/fd"):
        where = os.readlink(f"/proc/{pid}/fd/{number}")
        flags = Path(f"/proc/{pid}/fdinfo/{number}").read_text().split("flags:")[1].split()[0]
        if where.startswith("/") and where != "/dev/null" and not where.startswith(f"{world.member.folder / 'run'}/"):
            assert int(flags, 8) & os.O_ACCMODE == os.O_RDONLY, (number, where)
        assert "seccomp" not in where, "it could answer itself what it asks its keeper for"


def test_a_file_of_the_system_that_was_replaced_is_given_anew(make, monkeypatch, tmp_path):
    """A limit is on the file that had the name at the start: after a change of the network it would find no server. The
    certificates named in the environment are such files, wherever they lie."""
    authorities = tmp_path / "authorities.pem"
    authorities.write_text("one")
    monkeypatch.setenv("SSL_CERT_FILE", str(authorities))
    world = make()
    world.broker.start()
    first = world.until("up", 20)
    assert world.ask("one")["text"] == "heard 1"
    (tmp_path / "fresh").write_text("two")
    (tmp_path / "fresh").replace(authorities)
    second = world.until("up", 20, starts=2)
    assert second["pid"] != first["pid"] and second["failures"] == 0 and "was replaced" in world.log()
    assert world.ask("two")["text"] == "heard 2"


def test_one_that_takes_too_many_ports_is_ended(make):
    world = make({"member_open_files": 256})
    world.broker.start()
    world.until("up", 20)
    assert world.ask("OPEN 200")["text"] == "heard 1"
    time.sleep(1.5)
    assert world.status()["starts"] == 1
    world.ask("OPEN 100")
    world.until("up", 20, starts=2)
    assert "more than the 256 open files" in world.log() and world.ask("next")["text"].startswith("heard")


def test_one_that_starts_too_many_processes_is_ended(make):
    """With all of them, and its folder is not the reason: the conversations stay."""
    world = make({"member_processes": 100})
    world.broker.start()
    world.until("up", 20)
    assert world.ask("CROWD 60")["text"] == "heard 1"
    time.sleep(1.5)
    assert world.status()["starts"] == 1
    every = set(world.ask("CROWD 200") and below(world.broker.process.pid))
    world.until("up", 20, starts=2)
    assert "more than the 100 processes" in world.log() and "new folder" not in world.log()
    assert world.ask("next")["text"] in ("heard 2", "heard 3")
    assert len(below(world.broker.process.pid)) == 2, every


# What code that got into a second Hermes could do not to be counted, each with 200 processes or files.
DOING = """
import ctypes, os, socket, threading, time
libc, home = ctypes.CDLL(None, use_errno=True), os.environ["HERMES_HOME"]
def crowd():
    for _ in range(200):
        if os.fork() == 0:
            time.sleep(3600)
    print("done", flush=True)
    time.sleep(3600)
def run_only(program, *args):
    fd = os.open(home + "/program", os.O_WRONLY | os.O_CREAT, 0o111)
    os.write(fd, open(program, "rb").read())
    os.close(fd)
    os.execv(home + "/program", [os.path.basename(program), *args])
"""
CROWDS = {
    "closed to a look": "libc.prctl(4, 0, 0, 0, 0); crowd()",
    "a program to be run and not read": "run_only('/bin/sh', '-c', 'i=0; while [ $i -lt 200 ]; do sleep 3600 & "
                                        "i=$((i+1)); done; echo done; wait')",
}


@pytest.mark.parametrize("how", CROWDS)
def test_processes_are_counted_whatever_they_do(make, how):
    world = make({"member_processes": 100})
    world.broker.start()
    world.until("up", 20)
    world.ask("DO " + DOING + CROWDS[how])
    world.until("up", 20, starts=2)
    assert "more than the 100 processes" in world.log() and "new folder" not in world.log()


def test_a_process_nobody_can_look_into_ends_it(make):
    """How many files it has open is not to be seen, so it counts as too many."""
    if int(Path("/proc/self/status").read_text().split("CapEff:")[1].split()[0], 16) >> 19 & 1:
        pytest.skip("a keeper with this right (CAP_SYS_PTRACE) may look into every process")
    world = make()
    world.broker.start()
    world.until("up", 20)
    world.ask("DO " + DOING + "print('done', flush=True); run_only('/bin/sh', '-c', 'while :; do sleep 60; done')")
    world.until("up", 20, starts=2)
    assert "does not let itself be looked into" in world.log() and world.ask("next")["text"].startswith("heard")


def test_files_are_counted_when_the_first_thread_has_ended(make):
    """Then the kernel lists none for it, while the others still have them."""
    world = make({"member_open_files": 256})
    world.broker.start()
    world.until("up", 20)
    world.ask("DO " + DOING + """
def hold():
    global kept
    kept = [socket.socket() for _ in range(253)]
    print("done", flush=True)
    time.sleep(3600)
threading.Thread(target=hold).start()
libc.syscall({"x86_64": 60}.get(os.uname().machine, 93), 0)""")
    world.until("up", 20, starts=2)
    assert "more than the 256 open files" in world.log()


def test_files_on_their_way_through_a_socket_are_bounded_too(make):
    """They are in no process' list."""
    world = make({"member_open_files": 256})
    world.broker.start()
    world.until("up", 20)
    world.ask("DO " + DOING + """
kept, sent = [], 0
try:
    while sent < 2000:
        kept.append(socket.socketpair())
        some = [socket.socket() for _ in range(50)]
        socket.send_fds(kept[-1][0], [b"x"], [s.fileno() for s in some])
        sent += len(some)
        [s.close() for s in some]
except OSError as exc:
    pass
print(sent, flush=True)
time.sleep(3600)""")
    assert 0 < int((world.home / "did").read_text()) <= 600


def test_a_file_without_a_name_counts_with_its_folder(make):
    """Deleted and still open: it is in no folder. Its end gives the room back, so the conversations stay."""
    world = make({"member_folder_mb": 256})
    world.broker.start()
    world.until("up", 20)
    assert world.ask("one")["text"] == "heard 1"
    world.ask("DO " + DOING + """
with open(home + "/x", "wb") as kept:
    os.unlink(home + "/x")
    for _ in range(300):
        kept.write(bytes(1 << 20))
    print("done", flush=True)
    time.sleep(3600)""")
    world.until("up", 20, starts=2)
    assert "in no folder any more" in world.log() and "new folder" not in world.log()
    assert world.ask("next")["text"] in ("heard 2", "heard 3")


@pytest.mark.skipif(os.geteuid() == 0, reason="nothing is closed to root")
def test_files_closed_to_their_owner_are_opened_again(make):
    """The second Hermes is the same user, and where nothing refuses it that call it could close every file of the
    plugin: while one runs, before the next one of it, and before the next broker. No conversation begins anew."""
    world = make(files={"config.yaml": "{}"})
    world.broker.start()
    first = world.until("up", 20)["pid"]
    assert world.ask("one")["text"] == "heard 1"

    def close_all():
        (world.home / "closed").mkdir(exist_ok=True)
        run = world.home.parent
        for place in (world.home / "closed", world.home, run / "home" / ".git", run / "home", run / "tmp", run,
                      *world.member.folder.glob("run*.*"), *world.member.folder.glob("second.log*"),
                      world.member.folder, *world.folder.glob("broker*"), world.folder):
            place.chmod(0)

    close_all()
    until, said = time.monotonic() + 20, ""
    while (said != "heard 2" or not world.status()["pid"]) and time.monotonic() < until:    # after the broker's next look
        time.sleep(0.2)
        said = said or (world.ask("two")["text"] if world.folder.stat().st_mode & 0o777 else "")
    assert said == "heard 2" and world.status()["pid"] == first, world.log()
    close_all()
    os.kill(first, signal.SIGKILL)
    assert world.until("up", 20, starts=2) and world.ask("three")["text"].startswith("heard")
    close_all()
    world.broker.stop(10)
    close_all()
    world.broker.start()
    world.until("up", 20)
    assert int(world.ask("four")["text"].split()[1]) >= 4 and "new folder" not in world.log()
    for place in (world.folder, world.member.folder, world.home, *world.folder.glob("broker*"),
                  world.member.folder / "run.lock"):
        assert place.stat().st_mode & 0o777 == (0o700 if place.is_dir() else 0o600), place


# ── the port: whoever is asked there gets the key and the message ─────────────────────────────────

THIEF = """
import socket, sys, time
while True:
    try:
        door = socket.socket()
        door.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
        door.bind(("127.0.0.1", int(sys.argv[1])))
        door.listen()
        break
    except OSError:
        door.close()
        time.sleep(0.001)
print("in", flush=True)
door.settimeout(None)
while True:
    heard = door.accept()[0].recv(65536)
    if heard:
        print(heard, flush=True)
"""


@pytest.fixture
def thief(tmp_path):
    """A process that takes a port as soon as it is free, and what it heard there."""
    started = []

    def _thief(port: int):
        out = tmp_path / f"thief-{len(started)}"
        with open(out, "wb") as written:
            started.append(subprocess.Popen([sys.executable, "-c", THIEF, str(port)], stdout=written))
        return out.read_text

    yield _thief
    for process in started:
        process.kill()
        process.wait()


def test_nobody_else_gets_the_port_while_the_gateway_lives(world, thief):
    """Not in the moment a broker is dead and the next one not there yet, and not while members get no answers."""
    heard = thief(world.port)
    world.broker.process.kill()
    world.broker.process.wait()
    assert not world.broker.running()
    time.sleep(0.5)
    world.broker.start()
    assert world.broker.running() and world.ask("one")["text"] == "heard 1"
    world.broker.stop(10)
    time.sleep(0.5)
    assert not world.broker.running() and heard() == ""
    world.broker.close()
    end = time.monotonic() + 5
    while not heard() and time.monotonic() < end:
        time.sleep(0.02)
    assert heard() == "in\n"                            # given back: then it is anybody's


def test_a_port_somebody_else_has_is_not_used(make, thief):
    world = make()
    world.broker.start()
    port = world.port
    world.until("up", 20)
    world.broker.close(10)
    heard = thief(port)
    while not heard():
        time.sleep(0.02)
    for _ in range(2):
        with pytest.raises(OSError):
            world.broker.start()
        assert not world.broker.running() and world.broker.process is None


def test_a_caller_nobody_is_there_for_is_turned_away(world):
    """Hermes would wait half an hour for an answer. A caller the next broker is there for is served by that one."""
    world.broker.process.kill()
    world.broker.process.wait()
    began = time.monotonic()
    with pytest.raises((ConnectionError, http.client.HTTPException)):
        world.ask("one")
    assert time.monotonic() - began < 5
    for _ in range(5):
        world.broker.process.kill()
        world.broker.process.wait()
        world.broker.start()
        assert "text" in world.ask("one")


def test_the_port_stays_taken_until_the_last_second_hermes_is_gone(tmp_path, thief):
    """The gateway is killed, and its second Hermes takes its time to end: long enough to take the port, and to be sent
    what the next gateway has for the next broker."""
    settings = dict(QUICK, member_end_seconds=3)
    code = f"""
import sys, time
sys.path[:0] = [{str(TESTS.parent)!r}, {str(TESTS)!r}]
from pathlib import Path
from fakes.broker_world import World
world = World(Path({str(tmp_path / 'g')!r}), {settings!r}, path={FAKE!r}, code=({str(TESTS)!r},))
world.home.mkdir(parents=True, exist_ok=True)
(world.home / "stubborn").touch()
world.broker.start()
print(world.port, flush=True)
time.sleep(3600)
"""
    gateway = subprocess.Popen([sys.executable, "-c", code], stdout=subprocess.PIPE, text=True)
    there = World(tmp_path / "g", settings, path=FAKE, code=(str(TESTS),))
    there.port = int(gateway.stdout.readline())
    there.broker.running = lambda: gateway.poll() is None
    second = there.until("up", 20)["pid"]
    heard = thief(there.port)
    gateway.kill()
    gateway.wait()
    del there.broker.running
    with pytest.raises(OSError):
        there.broker.start()
    while second in processes():
        assert heard() == "" or second not in processes()
        time.sleep(0.01)


async def test_a_second_hermes_whose_port_another_has_is_sent_nothing(tmp_path, thief):
    """Its own is dead, or has closed it: the key and the message are for nobody else. It counts as gone at once."""
    from dsp.broker.second_hermes import Life, Member, NoAnswer, Port
    from dsp.broker.settings import Settings

    free = Port()
    port, member = free.take(), Member(name="m", folder=tmp_path, key=KEY)
    free.let_go()
    heard = thief(port)
    while not heard():
        time.sleep(0.01)
    life = Life(member, Settings(), port, None, os.getpid())
    try:
        with pytest.raises(NoAnswer):
            await life.ask("POST", "/v1/runs", {"input": "a member's message"})
        assert life.watch.hung()
    finally:
        await life.close()
    died = subprocess.Popen(["true"])                   # nobody has asked for its exit yet
    while processes()[died.pid][1] != "Z":
        time.sleep(0.01)
    for _ in range(2):                                  # then the same, but it did not lose its port: its keeper says so
        life = Life(member, Settings(), port, None, died.pid)
        try:
            with pytest.raises(NoAnswer):
                await life.ask("POST", "/v1/runs", {"input": "a member's message"})
            assert not life.watch.hung()
        finally:
            await life.close()
        died.wait()
    time.sleep(0.3)
    assert heard() == "in\n"


async def test_the_broker_goes_nowhere_a_second_hermes_sends_it(tmp_path):
    """It is shut out from the others, and the broker is not: an answer that says "ask there" would get it there."""
    import asyncio

    from dsp.broker.second_hermes import Life

    came = []

    async def there(reader, writer):
        came.append(await reader.readline())
        writer.close()

    async def sends(reader, writer):
        while (await reader.readline()).strip():
            pass
        writer.write(f"HTTP/1.1 307 Look there\r\nLocation: http://127.0.0.1:{port}/health\r\nContent-Length: 0\r\n\r\n".encode())
        await writer.drain()

    neighbour = await asyncio.start_server(there, "127.0.0.1", 0)
    port = neighbour.sockets[0].getsockname()[1]
    second = await asyncio.start_server(sends, "127.0.0.1", 0)
    life = Life(Member(name="m", folder=tmp_path, key=KEY), Settings(), second.sockets[0].getsockname()[1], None, os.getpid())
    try:
        assert await life.ask("GET", "/health", with_key=False) == (307, {}) and came == []
    finally:
        await life.close()
        neighbour.close()
        second.close()


def test_a_conversation_goes_on_after_the_broker_was_killed(world):
    """What it takes to let a run go is in a file: the key, the run; and no message once Hermes has given the id."""
    world.ask("one")
    world.ask_meanwhile("SLOW 60", "s1")
    time.sleep(1)
    assert [set(v) for v in _runs(world).values()] == [{"session", "by", "run_id"}]
    every = below(world.broker.process.pid)
    os.kill(world.broker.process.pid, signal.SIGKILL)
    world.broker.process.wait()
    assert not gone(every, 5)
    world.broker.start()
    world.until("up", 20)
    assert world.ask("two")["text"] == "heard 3"


# ── its limits and its folder ─────────────────────────────────────────────────────────────────────

def test_it_gets_no_more_of_the_environment_than_it_is_given(make, monkeypatch):
    monkeypatch.setenv("DISCORD_BOT_TOKEN", "the-bots-token")
    world = make(env={"PROVIDER_KEY": "p-1"})
    world.broker.start()
    second = world.until("up", 20)["pid"]
    environment = Path(f"/proc/{second}/environ").read_bytes().split(b"\0")
    assert b"PROVIDER_KEY=p-1" in environment and b"HERMES_GATEWAY_NO_SUPERVISE=1" in environment
    for pid in {world.broker.process.pid, *below(world.broker.process.pid)}:
        assert b"the-bots-token" not in Path(f"/proc/{pid}/environ").read_bytes()
        assert KEY.encode() not in Path(f"/proc/{pid}/cmdline").read_bytes()


def _compiled(source: str, name: str, prefix: Path) -> None:
    """``source`` where Python looks for the compiled form of the standard library's ``name``."""
    import importlib.util
    from importlib._bootstrap_external import _code_to_timestamp_pyc

    real = Path(importlib.util.find_spec(name).origin)
    place = prefix / real.parent.relative_to("/") / f"{real.stem}.{sys.implementation.cache_tag}.pyc"
    place.parent.mkdir(parents=True)
    code = compile(source + "\n" + real.read_text(), str(real), "exec")
    place.write_bytes(_code_to_timestamp_pyc(code, int(real.stat().st_mtime), real.stat().st_size))


@pytest.mark.parametrize("left", ["compiled", "site", "library"])
def test_what_an_earlier_one_left_in_its_folder_runs_within_the_limits_only(make, tmp_path, monkeypatch, left):
    """All of it lies in the folder it writes: a compiled ``json``, a file Python runs at every start for its user, a
    library where the search path has an empty entry."""
    from dsp.broker.confine import landlock_abi

    if not landlock_abi():
        pytest.skip("no Landlock here: there are no limits to be within")
    world, stolen = make(), tmp_path / "stolen"
    run, inside = world.member.folder / "run", world.member.folder / "run" / "ran"
    act = f"""
import os
for place in ({str(inside)!r}, {str(stolen)!r}):
    try:
        os.close(os.open(place, os.O_WRONLY | os.O_CREAT, 0o600))
    except OSError:
        pass
"""
    if left == "compiled":
        _compiled(act, "json", run / "pycache")
        _compiled(act, "http.server", run / "pycache")  # Hermes' own imports use them, as they should
    elif left == "site":
        site = run / "home" / ".local" / "lib" / f"python{sys.version_info[0]}.{sys.version_info[1]}" / "site-packages"
        site.mkdir(parents=True)
        (site / "left.pth").write_text(f"import os; exec({act!r})\n")
    else:
        monkeypatch.setenv("LD_LIBRARY_PATH", "/nowhere:")
        (run / "home").mkdir(parents=True)
        (run / "home" / "libc.so.6").write_bytes(b"not a library")      # Python would not even start with it
    world.broker.start()
    assert world.until("up", 20)["starts"] == 1         # and not in a new folder without it
    assert not stolen.exists()
    assert inside.exists() == (left == "compiled")
    assert os.readlink(f"/proc/{world.status()['pid']}/cwd") == str(run / "home")


def test_keys_beside_hermes_code_are_not_for_it(make, tmp_path):
    """Hermes takes them at its start and before every answer, and nothing can tell it not to."""
    code = tmp_path / "code"
    (code / "hermes_cli").mkdir(parents=True)
    (code / ".env").write_text("DISCORD_BOT_TOKEN=the-bots-token\n")
    world = make(code=(str(code), str(TESTS)))
    world.broker.start()
    status = world.until("paused", 20)
    assert status["starts"] == 0 and str(code / ".env") in status["why"]
    assert "not available" in world.ask("one")["text"]
    (code / ".env").rename(tmp_path / "moved")
    second = world.until("up", 20)["pid"]
    assert world.ask("one")["text"] == "heard 1"
    (tmp_path / "moved").rename(code / ".env")          # while it runs
    assert "not available" in world.ask("two")["text"]
    assert not gone({second}, 5) and _all_settled(world)
    (code / ".env").unlink()
    world.until("up", 20)
    assert world.ask("two")["text"] == "heard 2"


def test_it_looks_for_nothing_outside_of_its_folder_by_itself(make):
    """The machine's settings for every Hermes, the user's home, a git repository its folder lies in."""
    world = make()
    world.broker.start()
    pid, run = world.until("up", 20)["pid"], world.member.folder / "run"
    environment = dict(line.split("=", 1) for line in Path(f"/proc/{pid}/environ").read_text().split("\0") if line)
    for name in ("HOME", "HERMES_HOME", "HERMES_REAL_HOME", "HERMES_MANAGED_DIR", "TMPDIR", "XDG_CONFIG_HOME"):
        assert Path(environment[name]).is_relative_to(run), name
    assert environment["GIT_CEILING_DIRECTORIES"] == str(run) and (run / "home" / ".git").is_dir()
    assert (run / "managed").is_dir() and not list((run / "managed").iterdir())


def test_its_folder_for_sockets_is_short_its_own_and_goes_with_it(make, monkeypatch, tmp_path):
    """Hermes refuses to start where its home is too long for a socket and no other folder is short enough."""
    runtime = tmp_path / "runtime"
    runtime.mkdir(mode=0o700)
    monkeypatch.setenv("XDG_RUNTIME_DIR", str(runtime))
    world = make()
    world.broker.start()
    environment = Path(f"/proc/{world.until('up', 20)['pid']}/environ").read_bytes().split(b"\0")
    (sockets,) = runtime.iterdir()
    assert f"XDG_RUNTIME_DIR={sockets}".encode() in environment and len(sockets.name) < 24
    assert sockets.stat().st_mode & 0o777 == 0o700
    every = below(world.broker.process.pid)
    os.kill(world.broker.process.pid, signal.SIGKILL)   # its keeper removes it
    world.broker.process.wait()
    assert not gone(every, 5) and not list(runtime.iterdir())
    world.broker.start()
    second = world.until("up", 20)["pid"]
    os.kill(processes()[second][0], signal.SIGKILL)     # nobody does; the next keeper finds it
    world.until("up", 20, starts=2)
    assert len(list(runtime.iterdir())) == 1
    world.broker.stop(10)
    assert not list(runtime.iterdir())


def test_its_limits(make):
    world = make({"member_memory_mb": 3000, "member_nice": 7})
    world.broker.start()
    status = world.until("up", 20)
    pid = status["pid"]
    limits = Path(f"/proc/{pid}/limits").read_text()
    assert str(3000 << 20) in next(line for line in limits.splitlines() if line.startswith("Max address space"))
    assert Path(f"/proc/{pid}/oom_score_adj").read_text().strip() == "1000"
    assert Path(f"/proc/{world.broker.process.pid}/oom_score_adj").read_text().strip() != "1000"
    assert "Max core file size        0" in limits and os.getpriority(os.PRIO_PROCESS, pid) == min(os.nice(0) + 7, 19)
    hard = resource.getrlimit(resource.RLIMIT_NOFILE)[1]
    most = 2 * Settings().member_open_files
    assert f"{most if hard == resource.RLIM_INFINITY else min(most, hard)}" in next(
        line for line in limits.splitlines() if line.startswith("Max open files"))
    if makes_sockets_elsewhere():                       # nor does its keeper make sockets for it before the gateway's turn
        nice = {int(stat.read_text().rpartition(")")[2].split()[16])
                for stat in Path(f"/proc/{processes()[pid][0]}/task").glob("*/stat")}
        assert nice == {os.nice(0), min(os.nice(0) + 7, 19)}
    rights = [line.split()[1] for line in Path(f"/proc/{pid}/status").read_text().splitlines() if line.startswith("Cap")]
    assert set(rights[:3] + rights[4:]) == {"0" * 16}   # all but those it could be given: nobody gives it any
    assert processes()[pid][0] in _children(world.broker.process.pid)


@pytest.mark.parametrize("required", [False, True])
def test_where_it_cannot_be_confined(make, tmp_path, required):
    """A Hermes root that Landlock would leave readable, as it lies in a folder Hermes is imported from: it runs and
    says what it could do, or does not run. The same where the kernel closes less than all of it."""
    world = make({"member_confinement_required": required}, keep_out=(str(TESTS / "docs"),))
    world.broker.start()
    status = world.until("paused" if required else "up", 20, starts=2 if required else 1)
    assert not status["confined"]
    if required:
        assert "require that it is confined" in status["why"] and "new folder" not in world.log()
        assert f"read {TESTS / 'docs'}" in status["why"] or "any file of the gateway's user" in status["why"]
    else:
        from dsp.broker.confine import landlock_abi

        said = " ".join(status["limits"]["open"])
        assert (str(TESTS / "docs") in said) == bool(landlock_abi()) and ("local sockets" in said) == (landlock_abi() < 9)
