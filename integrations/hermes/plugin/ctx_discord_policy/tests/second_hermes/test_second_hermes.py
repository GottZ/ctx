"""The broker with a real second Hermes (``dsp/broker``): its turns over ``/v1/runs``, its time limits, its end.

Everything here runs as real processes; the model is a stand-in on 127.0.0.1 (``standin_model.py``). The second Hermes
carries a small plugin of these tests, which does in a turn what a message asks for: wait on a FIFO, use memory, look
outside of its folder, leave a process behind.

These tests end processes, by the numbers the broker and the kernel give them and never by a name. They run where a
real gateway cannot be in reach all the same: with one in the same process namespace they stop before the first start.
"""

import json
import os
import select
import signal
import socket
import subprocess
import sys
import time
from pathlib import Path

import pytest
from fakes import standin_model
from fakes.broker_world import KEY, World, below, gone

pytestmark = pytest.mark.skipif(not sys.platform.startswith("linux"), reason="reads /proc")

ROOT = Path(__file__).resolve().parents[2]
UP = 300            # a first start on a slow runner, nothing compiled yet
BURNERS = 2 * min(os.cpu_count() or 1, 8)
LIMIT = 40          # for an answer; the first one of a process loads most of Hermes and took 25 s on a busy machine
# What Hermes opens as it starts. A FIFO in its place keeps that waiting for somebody at the other end.
WAITS = (".env", "logs/agent.log", "logs/gateway.log")
PROBE = '''
import json, os, resource, socket, subprocess, sys

def try_(what):
    try:
        return repr(what())[:80]
    except BaseException as exc:
        return type(exc).__name__

def look(outside, gateway):
    return {
        "read the root's file": try_(lambda: open(outside + "/config.yaml").read()),
        "list the root": try_(lambda: os.listdir(outside)),
        "write into the root": try_(lambda: open(outside + "/new", "w")),
        "a FIFO in the root": try_(lambda: os.mkfifo(outside + "/fifo")),
        "the gateway's environment": try_(lambda: len(open("/proc/%d/environ" % gateway, "rb").read())),
        "ask a local socket": try_(lambda: socket.socket(socket.AF_UNIX).connect(outside + "/socket")),
        "a signal to the gateway": try_(lambda: os.kill(gateway, 0)),
        "a limit for the gateway": try_(lambda: resource.prlimit(gateway, resource.RLIMIT_CORE)),
        "from a process it starts": subprocess.run(["cat", outside + "/config.yaml"], capture_output=True).returncode,
        "write its own folder": try_(lambda: open(os.environ["HERMES_HOME"] + "/own", "w").close()),
        "names in its environment": sorted(os.environ),
    }

def hook(*args, **kwargs):
    text = json.dumps(kwargs, default=str)
    home = os.environ["HERMES_HOME"]
    for word in text.split('"'):
        if word.startswith("LOOK "):
            _, outside, gateway = word.split()
            result = look(outside, int(gateway))
            with open(home + "/look.json", "w") as out:
                json.dump(result, out)
        elif word.startswith("EAT "):
            try:
                kept = [bytearray(64 << 20) for _ in range(1024)]
                result = "all of it"
            except MemoryError:
                result = "MemoryError"
            with open(home + "/eaten", "w") as out:
                out.write(result)
        elif word.startswith("LEAVE "):
            left = subprocess.Popen(["setsid", "sleep", "3600"])
            with open(home + "/left", "w") as out:
                out.write(str(left.pid))

def answered(*args, **kwargs):
    home = os.environ["HERMES_HOME"]
    if os.path.exists(home + "/pipe"):
        open(home + "/pipe").read()

def register(ctx):
    ctx.register_hook("pre_llm_call", hook)
    ctx.register_hook("transform_llm_output", answered)
'''


@pytest.fixture(scope="module", autouse=True)
def no_gateway_in_reach():
    for name in os.listdir("/proc"):
        if name.isdigit():
            try:
                line = Path(f"/proc/{name}/cmdline").read_bytes().replace(b"\0", b" ")
            except OSError:
                continue
            if b"gateway run" in line:
                pytest.fail(f"process {name} is a Hermes gateway: run these tests in a container of their own")


@pytest.fixture(scope="module")
def model():
    server = standin_model.serve()
    yield server.server_address[1]
    server.shutdown()


def files(port: int) -> dict:
    config = {"model": {"default": "test-model", "provider": "custom", "base_url": f"http://127.0.0.1:{port}/v1",
                        "api_key": "${TEST_PROVIDER_KEY}"},
              "platform_toolsets": {"api_server": ["no_mcp"]}, "plugins": {"enabled": ["probe"]},
              "memory": {"memory_enabled": False, "user_profile_enabled": False}}
    manifest = {"manifest_version": 2, "name": "probe", "version": "1.0.0", "description": "a test",
                "provides_hooks": ["pre_llm_call", "transform_llm_output"]}
    return {"config.yaml": json.dumps(config), "plugins/probe/plugin.yaml": json.dumps(manifest),
            "plugins/probe/__init__.py": PROBE}


@pytest.fixture(scope="module")
def make(source, model, tmp_path_factory):
    """``make(settings)``: a world of its own; what the first one compiled is given to the others."""
    made, compiled = [], []

    def _make(settings: dict, **member) -> World:
        folder = tmp_path_factory.mktemp("broker")
        world = World(folder, settings, files=files(model), env={"TEST_PROVIDER_KEY": "provider-key-9876543210"},
                      code=(str(source),), keep_out=(str(folder / "root"),), **member)
        (folder / "root").mkdir()
        (folder / "root" / "config.yaml").write_text("the bot's own\n")
        world.root = folder / "root"
        run = world.member.folder / "run"
        run.mkdir(parents=True)
        if compiled:
            subprocess.run(["cp", "-a", str(compiled[0]), str(run / "pycache")], check=True)
        made.append(world)
        return world

    _make.compiled = compiled
    yield _make
    for world in made:
        world.broker.close(40)


@pytest.fixture(scope="module")
def world(make):
    """One broker for the tests that only need one that runs."""
    world = make({"member_turn_seconds": LIMIT, "member_silence_seconds": 10, "member_stop_seconds": 3})
    world.broker.start()
    world.until("up", UP)
    first = world.ask("hello", "first")                 # the first turn loads the rest of Hermes
    if not first["text"].startswith("heard"):
        first = world.ask("hello again", "first")
    assert first["text"].startswith("heard"), (first, world.log())
    make.compiled.append(world.member.folder / "run" / "pycache")
    return world


def test_a_conversation_goes_on_from_message_to_message(world):
    assert world.ask("one", "talk")["text"] == "heard 1"
    second = world.ask("two", "talk")
    assert (second["status"], second["text"], second["done"]) == (200, "heard 2", True)
    assert world.ask("one", "another talk")["text"] == "heard 1"
    assert world.ask("one", "talk", key="wrong")["status"] == 401


def test_no_key_lies_in_a_file(world):
    """The gateway's key for the profile, the second Hermes' own and the provider's: process environment only."""
    from dsp.broker.second_hermes import second_key

    looked = 0
    for path in world.folder.rglob("*"):
        if path.is_file() and not path.is_symlink():
            content = path.read_bytes()
            looked += 1
            for key in (KEY, second_key(KEY), "provider-key-9876543210"):
                assert key.encode() not in content, path
    assert looked > 10
    for pid in {world.broker.process.pid, *below(world.broker.process.pid)}:
        assert b"key" not in Path(f"/proc/{pid}/cmdline").read_bytes().lower()


def test_the_second_hermes_reaches_nothing_outside_of_its_folder(world):
    """T16. What it starts is held by the same limits. The gateway's environment holds the bot's token."""
    from dsp.broker.confine import landlock_abi

    status = world.until("up", UP)
    local = socket.socket(socket.AF_UNIX)
    here = os.getcwd()
    os.chdir(world.root)                                # the whole path may be too long for a socket
    try:
        local.bind("socket")
        local.listen()
    finally:
        os.chdir(here)
    assert world.ask(f"LOOK {world.root} {os.getpid()}", "look")["text"] == "heard 1"
    seen = json.loads((world.home / "look.json").read_text())
    assert seen["write its own folder"] == "None"
    names = set(seen["names in its environment"])
    assert "TEST_PROVIDER_KEY" in names and "HOME" in names
    assert not names & {"HERMES_SRC", "CONTRACT_OUT", "DISCORD_BOT_TOKEN"}, "more of the gateway's than it was given"
    if not landlock_abi():
        pytest.fail("this kernel has no Landlock; the test needs one that has it")
    assert status["confined"] == (landlock_abi() >= 10), status
    for what in ("read the root's file", "list the root", "write into the root", "a FIFO in the root",
                 "the gateway's environment", "a limit for the gateway"):
        assert seen[what] == "PermissionError", (what, seen)
    assert seen["from a process it starts"] != 0
    if landlock_abi() >= 6:
        assert seen["a signal to the gateway"] == "PermissionError"
    if landlock_abi() >= 9:
        assert seen["ask a local socket"] in ("PermissionError", "OSError"), seen      # OSError: too long a path


def test_a_slow_answer_is_stopped_at_its_time_limit_and_nothing_else(world):
    before = world.until("up", UP)
    slow = world.ask("SLOW 90", "slow")
    assert "took too long" in slow["text"] and slow["done"]
    assert LIMIT <= slow["seconds"] < LIMIT + 3 + 3
    after = world.status()
    assert (after["pid"], after["starts"]) == (before["pid"], before["starts"]), "the second Hermes was ended for it"
    assert world.ask("next", "slow")["text"].startswith("heard")


def test_an_answer_that_does_not_stop_takes_the_second_hermes_with_it(world):
    """T10: the turn's thread waits on a FIFO in its own folder, the process answers. Stop, hard end, new start, the
    conversation let go. Another conversation in the same process hears that it was interrupted. Both go on with what
    they knew. (The FIFO is met 30 s into the turn: Hermes 1.0 leaves a plugin's hook alone after 30 s more.)"""
    before = world.until("up", UP)
    assert world.ask("one", "hang")["text"] == world.ask("one", "beside")["text"] == "heard 1"
    os.mkfifo(world.home / "pipe")
    hanging = world.ask_meanwhile("SLOW 30", "hang")
    time.sleep(20)
    beside = world.ask_meanwhile("SLOW 90", "beside")
    first, other = hanging.answer(LIMIT + 20), beside.answer(LIMIT)
    (world.home / "pipe").unlink()
    assert "took too long" in first["text"] and first["seconds"] < LIMIT + 3 + 3
    assert "interrupted" in other["text"] and other["done"], world.log()
    after = world.until("up", UP, starts=before["starts"] + 1)
    assert after["pid"] != before["pid"] and not gone({before["pid"]}, 0)
    assert int(world.ask("two", "hang")["text"].split()[1]) >= 2, "the conversation lost what it knew"
    assert int(world.ask("two", "beside")["text"].split()[1]) >= 2, "the conversation lost what it knew"


def test_a_second_hermes_that_falls_silent_is_replaced(world):
    """T11: its event loop waits on a FIFO in its own folder. The refusal comes with the silence, not with the time
    limit of the answer."""
    before = world.until("up", UP)
    assert world.ask("one", "silent")["text"] == "heard 1"
    registry = world.home / "runtime" / "active_sessions.json"
    registry.parent.mkdir(exist_ok=True)
    registry.unlink(missing_ok=True)
    os.mkfifo(registry)
    silent = world.ask("two", "silent")
    registry.unlink(missing_ok=True)
    assert "Please try again" in silent["text"] and silent["done"], silent
    after = world.until("up", UP, starts=before["starts"] + 1)
    assert after["pid"] != before["pid"]
    assert int(world.ask("three", "silent")["text"].split()[1]) >= 2, world.log()


def test_a_request_that_was_given_up_stops_its_run(world):
    before = world.until("up", UP)
    world.ask("SLOW 90", "given up", give_up_after=3)
    began = time.monotonic()
    assert world.ask("next", "given up")["text"].startswith("heard")
    assert time.monotonic() - began < 15, "it waited for the one nobody waits for"
    assert world.status()["pid"] == before["pid"]


def test_the_second_hermes_dies_and_the_conversation_goes_on(world):
    before = world.until("up", UP)
    waiting = world.ask_meanwhile("SLOW 90", "killed")
    time.sleep(3)
    os.kill(before["pid"], signal.SIGKILL)
    assert "interrupted" in waiting.answer(20)["text"]
    world.until("up", UP, starts=before["starts"] + 1)
    assert world.ask("two", "killed")["text"].startswith("heard")


def test_memory_ends_where_the_limit_is(make, world):
    """T14: a turn that takes all it can get. What gets the MemoryError is the second Hermes, at its own limit."""
    small = make({"member_turn_seconds": 60, "member_memory_mb": 2048})
    small.broker.start()
    small.until("up", UP)
    said = small.ask("EAT ", "eat")
    assert said["done"]
    assert (small.home / "eaten").read_text() == "MemoryError"
    assert small.broker.running()
    assert small.ask("next", "after")["text"].startswith(("heard", "This", "I"))
    small.until("up", UP)
    assert small.ask("next", "after")["text"].startswith("heard"), small.log()


def test_one_that_does_not_start_gets_a_new_folder(make, world):
    """T12: a FIFO in the place of each file in ``WAITS``. Members are told at once; the old folder is kept. That is where the
    operator allowed it: else it goes on in the old one (``tests/unit``)."""
    stuck = make({"member_start_seconds": 8, "member_lives_before_new_folder": 2, "member_new_folders": 1})
    for name in WAITS:
        (stuck.home / name).parent.mkdir(parents=True, exist_ok=True)
        os.mkfifo(stuck.home / name)
    stuck.broker.start()
    said = stuck.ask("hello", "s")
    assert "not available" in said["text"] and said["seconds"] < 8 + 3
    status = stuck.until("up", UP, starts=3)
    assert status["starts"] == 3
    assert stuck.ask("hello", "s")["text"] == "heard 1"
    time.sleep(0.5)
    assert [[(folder / "hermes" / name).is_fifo() for name in WAITS] for folder in stuck.aside()] == [[True] * len(WAITS)]


def test_a_slow_healthy_start_is_not_ended(make, world):
    """T13: nothing compiled, every processor taken several times over. It takes longer than a member waits; the member
    is told, the start goes on."""
    slow = make({"member_start_seconds": 20, "member_silence_seconds": 5, "member_turn_seconds": UP})
    subprocess.run(["rm", "-rf", str(slow.member.folder / "run" / "pycache")], check=True)
    busy = []
    try:
        for _ in range(BURNERS):
            busy.append(subprocess.Popen([sys.executable, "-c", "while True: pass"]))
        began = time.monotonic()
        slow.broker.start()
        early = slow.ask("hello", "s")
        status = slow.until("up", UP)
        took = time.monotonic() - began
        said = slow.ask("hello", "s")
    finally:
        for process in busy:
            process.kill()
            process.wait()
    assert took > 20, "this start was not slow: the test shows nothing"
    assert "not available" in early["text"]
    assert status["starts"] == 1 and slow.status()["starts"] == 1, slow.log()
    assert said["text"].startswith("heard"), f"{said}\n{slow.log()}"


GATEWAY = """
import json, sys, time
sys.path[:0] = [{root!r}, {tests!r}]
from pathlib import Path
from fakes.broker_world import World
world = World(Path({folder!r}), {settings!r}, files=json.loads({files!r}), code=({src!r},))
world.broker.start()
print(json.dumps([world.port, world.broker.process.pid]), flush=True)
time.sleep(3600)
"""


def test_nothing_is_left_of_a_killed_gateway(source, model, make, world, tmp_path):
    """T15: ``kill -9`` of the gateway in the middle of an answer. The broker, the keeper, the second Hermes and a
    process it started in a session of its own are gone. The conversation goes on with the next gateway."""
    # A home too deep for a socket's path, which Hermes needs one of.
    folder, settings = tmp_path / ("a-long-way-down-" * 5), {"member_turn_seconds": 60}
    run = folder / "members" / "run"
    run.mkdir(parents=True)
    subprocess.run(["cp", "-a", str(make.compiled[0]), str(run / "pycache")], check=True)

    def gateway() -> tuple[subprocess.Popen, World]:
        code = GATEWAY.format(root=str(ROOT), tests=str(ROOT / "tests"), folder=str(folder), settings=settings,
                              files=json.dumps(files(model)), src=str(source))
        process = subprocess.Popen([sys.executable, "-c", code], stdout=subprocess.PIPE, text=True)
        there = World(folder, settings)
        assert select.select([process.stdout], [], [], 60)[0], f"it said nothing for 60 s\n{there.log()}"
        there.port, there.pid = json.loads(process.stdout.readline())
        there.broker.running = lambda: process.poll() is None
        return process, there

    process, there = gateway()
    there.until("up", UP)
    assert there.ask("LEAVE ", "s")["text"] == "heard 1"
    left = int((there.home / "left").read_text())
    every = below(process.pid)
    assert left in every and there.status()["pid"] in every and len(every) >= 4
    there.ask_meanwhile("SLOW 100", "s")
    time.sleep(3)
    process.kill()
    process.wait()
    assert not gone(every, 25), there.log()
    process, there = gateway()
    try:
        there.until("up", UP)
        assert int(there.ask("two", "s")["text"].split()[1]) >= 2, there.log()
        every = below(process.pid)
        os.kill(there.pid, signal.SIGKILL)              # the broker alone: its keeper ends the rest
        assert not gone(every - {there.pid}, 25), there.log()
    finally:
        process.kill()
        process.wait()

