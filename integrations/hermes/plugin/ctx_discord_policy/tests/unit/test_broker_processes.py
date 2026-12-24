"""The broker with its real processes (broker, keeper, limits) and a stand-in for the second Hermes
(``tests/fakes/second_hermes.py``). The same with a real Hermes: ``tests/second_hermes``."""

import json
import os
import signal
import subprocess
import sys
import time
from pathlib import Path

import pytest

pytest.importorskip("aiohttp")
pytestmark = pytest.mark.skipif(not sys.platform.startswith("linux"), reason="reads /proc")

from fakes.broker_world import KEY, World, _children, below, gone, processes  # noqa: E402

TESTS = Path(__file__).resolve().parents[1]
FAKE = str(TESTS / "fakes" / "second_hermes.py")
QUICK = {"member_turn_seconds": 5, "member_start_seconds": 5, "member_silence_seconds": 5, "member_stop_seconds": 0.5,
         "member_end_seconds": 1, "member_restart_pause_seconds": 1}


@pytest.fixture
def make(tmp_path):
    made = []

    def _make(settings=None, start="", files=None, name="broker", **member) -> World:
        world = World(tmp_path / name, {**QUICK, **(settings or {})}, path=FAKE, code=(str(TESTS),), files=files or {},
                      **member)
        world.home.mkdir(parents=True, exist_ok=True)
        if start:
            (world.home / "start").write_text(start)
        made.append(world)
        return world

    yield _make
    for world in made:
        every = below(world.broker.process.pid) if world.broker.process else set()
        world.broker.stop(10)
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
    assert json.loads((world.member.folder / "runs.json").read_text()) == {}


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


def test_an_answer_that_does_not_stop(world):
    """Its own refusal comes in time; the other conversation's answer in the same process is interrupted, and both go
    on in the next one with what they knew."""
    before = world.status()
    world.ask("one", "hang")
    hanging = world.ask_meanwhile("HANG", "hang")
    time.sleep(2)
    beside = world.ask_meanwhile("SLOW 60", "beside")
    first, second = hanging.answer(10), beside.answer(10)
    assert "took too long" in first["text"] and first["seconds"] < 6.5
    assert "interrupted" in second["text"] and second["done"]
    assert world.until("up", 10, starts=2)["pid"] != before["pid"]
    assert world.ask("two", "hang")["text"] == "heard 3"
    assert world.ask("two", "beside")["text"] == "heard 2"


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
    world.until("up", 20, starts=2)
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
    """T13: it works for longer than a member waits and longer than it may stand still."""
    world = make({"member_turn_seconds": 60}, start="slow 8")
    world.broker.start()
    said = world.ask("hello")
    assert "not available" in said["text"] and 4.5 < said["seconds"] < 6.5
    assert world.until("up", 20)["starts"] == 1
    assert world.ask("hello")["text"] == "heard 1"


@pytest.mark.parametrize("start", ["stuck", "exit"])
def test_a_folder_it_does_not_start_in_is_replaced_once(make, start):
    """T12. Once: a second folder that does not help is kept, the conversations of a third would be lost for nothing."""
    world = make({"member_lives_before_new_folder": 2}, start=start)
    world.broker.start()
    world.until("up", 40)
    assert world.status()["starts"] == 3
    aside = world.member.folder / "run.set-aside" / "hermes" / "start"
    assert aside.read_text() == start
    assert world.ask("hello")["text"] == "heard 1"


def test_the_pauses_grow_and_a_new_folder_that_does_not_help_stays(make):
    world = make({"member_lives_before_new_folder": 1, "member_restart_pause_seconds": 2}, files={"start": "exit"})
    world.broker.start()
    world.until("paused", 20, starts=4)
    said = world.ask("hello")
    assert "not available" in said["text"]
    assert world.broker.running()
    log = world.log()
    assert log.count("its folder is made anew") == 1 and "exit 4" in log


def test_something_else_on_its_port_is_not_taken_for_it(make):
    world = make(files={"start": "port"})
    world.broker.start()
    world.until("paused", 20, starts=2)
    assert "something else answers on its port" in world.log()
    assert "made anew" not in world.log()


def test_after_a_quiet_time_it_ends_and_the_next_message_starts_it(make):
    world = make({"member_idle_minutes": 0.02})
    world.broker.start()
    world.until("asleep", 30)
    assert _no_second(world)
    assert world.ask("hello")["text"] == "heard 1"
    assert world.status()["starts"] == 2


def _no_second(world) -> bool:
    return not gone(below(world.broker.process.pid), 5)


@pytest.mark.parametrize("how", ["stop", "kill", "stubborn"])
def test_nothing_is_left_when_the_gateway_goes(make, tmp_path, how):
    """T15: the gateway ends, or is killed; ``stubborn``: and the second Hermes does not react to a request to end."""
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
print(world.port, flush=True)
sys.stdin.readline()
"""
    gateway = subprocess.Popen([sys.executable, "-c", code], stdin=subprocess.PIPE, stdout=subprocess.PIPE, text=True)
    there = World(tmp_path / "g", QUICK, path=FAKE)
    there.port = int(gateway.stdout.readline())
    there.broker.running = lambda: gateway.poll() is None
    there.until("up", 20)
    assert there.ask("LEAVE")["text"] == "heard 1"
    every = below(gateway.pid)
    assert int((there.home / "left").read_text()) in every and len(every) == 4
    there.ask_meanwhile("SLOW 60", "s")
    time.sleep(0.5)
    if how == "stop":
        gateway.stdin.close()
    else:
        gateway.kill()
    gateway.wait()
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
    # What had left its group outlives a killed keeper: nothing is left that knows it.
    assert not gone({keeper, second} | ({left} if which == "second" else set()), 5)
    if which == "keeper":
        os.kill(left, signal.SIGKILL)
    assert world.until("up", 10, starts=2)["pid"] != second
    assert world.ask("next")["text"].startswith("heard")


def test_two_of_them_never_share_a_folder(world, make):
    """A second broker for the same folder: its second Hermes waits for the first one to be gone, and says why."""
    twin = World(world.folder.parent / "twin", QUICK, path=FAKE, code=(str(TESTS),))
    object.__setattr__(twin.member, "folder", world.member.folder)
    twin.broker._orders["members"][0]["folder"] = str(world.member.folder)
    twin.broker.start()
    twin.until("paused", 30, starts=2)
    assert "an earlier process still uses the folder" in twin.log()
    assert "made anew" not in twin.log() and world.ask("hello")["text"] == "heard 1"
    world.broker.stop(10)
    twin.until("up", 20)
    assert twin.ask("hello")["text"] == "heard 2"
    twin.broker.stop(10)


def test_the_port_of_a_broker_on_its_way_out(world, make):
    """A gateway that was killed is back at once; its new broker waits for the port of the old one."""
    second = make(name="next")
    second.port = second.broker._orders["port"] = world.port
    second.broker.start()
    time.sleep(1)
    assert second.broker.running()
    world.broker.stop(10)
    second.until("up", 10)
    assert second.ask("hello")["text"] == "heard 1"


def test_a_conversation_goes_on_after_the_broker_was_killed(world):
    """What it takes to let a run go is in a file: the key, the run; and no message once Hermes has given the id."""
    world.ask("one")
    world.ask_meanwhile("SLOW 60", "s1")
    time.sleep(1)
    stored = json.loads((world.member.folder / "runs.json").read_text())
    assert [set(v) for v in stored.values()] == [{"session", "run_id"}]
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


def test_its_limits(make):
    world = make({"member_memory_mb": 3000})
    world.broker.start()
    status = world.until("up", 20)
    pid = status["pid"]
    limits = Path(f"/proc/{pid}/limits").read_text()
    assert str(3000 << 20) in next(line for line in limits.splitlines() if line.startswith("Max address space"))
    assert Path(f"/proc/{pid}/oom_score_adj").read_text().strip() == "1000"
    assert Path(f"/proc/{world.broker.process.pid}/oom_score_adj").read_text().strip() != "1000"
    assert "Max core file size        0" in limits
    assert processes()[pid][0] in _children(world.broker.process.pid)


@pytest.mark.parametrize("required", [False, True])
def test_where_it_cannot_be_confined(make, tmp_path, required):
    """A Hermes root that Landlock would leave readable, as it lies in a folder Hermes is imported from: it runs and
    says so, or does not run."""
    world = make({"member_confinement_required": required}, keep_out=(str(TESTS / "docs"),))
    world.broker.start()
    status = world.until("paused" if required else "up", 20, starts=2 if required else 1)
    assert not status["confined"]
    if required:
        assert "cannot be confined" in world.log() and "made anew" not in world.log()
    else:
        assert status["limits"]["left_open"] == [str(TESTS / "docs")]
