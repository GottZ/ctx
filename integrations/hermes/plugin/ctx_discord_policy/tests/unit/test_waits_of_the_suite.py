"""The waits of ``tests/second_hermes`` for a process (``fakes.stacks``): one that lives and never says what it is waited for ends
the run, red, with where its threads stand. With processes of its own that do just that."""

from __future__ import annotations

import json
import os
import subprocess
import sys
import time
from pathlib import Path

import pytest
from fakes import stacks

pytestmark = pytest.mark.skipif(os.name != "posix", reason="a signal asks for the stacks")

TESTS = Path(__file__).resolve().parents[1]
STANDS = """
import faulthandler, pathlib, signal, sys, threading, time
def never_says_it():
    time.sleep(600)
file = pathlib.Path(sys.argv[1]).joinpath("logs", "gateway_faulthandler.log")
file.parent.mkdir(parents=True)
faulthandler.register(signal.SIGUSR2, file=open(file, "a"), all_threads=True, chain=False)
threading.Thread(target=never_says_it, daemon=True).start()
print("there", flush=True)
time.sleep(600)
"""
GATEWAY = """
import asyncio, pathlib, sys
sys.path[:0] = [sys.argv[2]]
from fakes import stacks
stacks.of_this_one()
async def forever():
    while True:
        try:
            await asyncio.sleep(3600)
        except asyncio.CancelledError:          # nor does it give up when it is told to
            pass
async def main():
    print('{"scenario": "how far it came"}', flush=True)
    await (forever() if sys.argv[3] == "no end" else stacks.within(0.5, forever(), "it was to say so", pathlib.Path(sys.argv[1])))
asyncio.run(main())
"""


@pytest.fixture
def root(tmp_path):
    """A Hermes root with a second Hermes that stands still, as its broker writes it down."""
    there = tmp_path / "plugin-data" / "ctx_discord_policy"
    home = there / "members" / "members" / "run" / "hermes"
    home.mkdir(parents=True)
    with subprocess.Popen([sys.executable, "-c", STANDS, str(home)], stdout=subprocess.PIPE, text=True) as process:
        assert process.stdout.readline() == "there\n"
        (there / "broker").mkdir()
        (there / "broker" / "broker.json").write_text(json.dumps({"members": {"members": {"state": "up", "pid": process.pid}}}))
        (there / "broker" / "broker.log").write_text("what the broker said")
        yield tmp_path
        assert process.poll() is None                       # it was asked, and not ended
        process.kill()


@pytest.mark.parametrize("ends", ["by itself", "no end"])
def test_a_wait_that_nothing_comes_of_ends_with_where_everybody_stands(root, ends):
    began = time.monotonic()
    done = stacks.run([sys.executable, "-c", GATEWAY, str(root), str(TESTS), ends], 3 if ends == "no end" else 60, os.environ, root)
    assert time.monotonic() - began < 30 and done.returncode
    assert "how far it came" in done.stdout and "in never_says_it" in done.stderr and "what the broker said" in done.stderr
    assert ("it was to say so: nothing after 0.5 s" if ends == "by itself" else "had not ended after 3 s") in done.stderr


def test_one_that_ends_while_it_is_asked_has_not_ended_in_time(tmp_path):
    done = stacks.run([sys.executable, "-c", "import signal, time; signal.signal(signal.SIGUSR2, lambda *_: None); time.sleep(1.5)"],
                      1, os.environ, tmp_path)
    assert done.returncode == 3 and "had not ended after 1 s" in done.stderr


def test_no_signal_goes_to_one_that_has_got_its_number(root):
    """The file with the stacks is still there, and the process that wrote it is not."""
    home = root / "plugin-data" / "ctx_discord_policy" / "members" / "members" / "run" / "hermes"
    with subprocess.Popen([sys.executable, "-c", "import time; print(1, flush=True); time.sleep(600)"], stdout=subprocess.PIPE) as other:
        other.stdout.readline()
        assert "no stacks" in stacks.of(home, other.pid) and other.poll() is None
        other.kill()


def test_no_signal_goes_to_one_that_does_not_know_it(tmp_path):
    with subprocess.Popen([sys.executable, "-c", "import time; print(1, flush=True); time.sleep(600)"], stdout=subprocess.PIPE) as other:
        other.stdout.readline()
        assert "no stacks" in stacks.of(tmp_path, other.pid) and other.poll() is None
        other.kill()
