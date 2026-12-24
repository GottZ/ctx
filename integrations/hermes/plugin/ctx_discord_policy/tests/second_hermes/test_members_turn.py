"""A member's message on its whole way: Hermes' own gateway and Discord adapter, the plugin's front, relay and broker, a
second Hermes as a process of its own, and back (``gateway.py`` beside this file runs it once; every test reads what came of
it). Whatever is missing or changed on the way, no agent begins in the gateway."""

from __future__ import annotations

import json
import os
import shutil
import socket
import subprocess
import sys
import tempfile
from pathlib import Path

import pytest

HERE = Path(__file__).resolve().parent
LATER = "This server's members are answered in their own profile, and this message did not reach it."


def _python(source: Path, folder: Path, *what: str) -> subprocess.CompletedProcess:
    env = {name: os.environ[name] for name in ("PATH", "LANG", "PYTHONPATH", "TMPDIR") if name in os.environ}
    return subprocess.run([sys.executable, str(HERE / "gateway.py"), str(folder), *what], capture_output=True, text=True,
                          timeout=900, env={**env, "HERMES_SRC": str(source), "PYTHONDONTWRITEBYTECODE": "1"})


@pytest.fixture(scope="module")
def run(source):
    folder = Path(tempfile.mkdtemp(prefix="dsp-", dir=os.environ.get("TMPDIR")))
    with socket.socket() as sock:
        sock.bind(("127.0.0.1", 0))
        port = str(sock.getsockname()[1])
    built = _python(source, folder, "build", port)
    assert built.returncode == 0, built.stdout[-3000:] + built.stderr[-3000:]
    ran = _python(source, folder, "run", port)
    steps = {step["name"]: step for step in map(json.loads, (line for line in ran.stdout.splitlines() if line[:1] == "{"))}
    log = folder / "gateway.log"
    print(ran.stdout[-2000:], ran.stderr[-3000:], log.read_text(encoding="utf-8")[-6000:] if log.exists() else "")
    assert ran.returncode == 0 and "status" in steps, "the gateway did not get to the end of its messages"
    yield steps
    shutil.rmtree(folder, ignore_errors=True)


def test_a_members_turn_runs_in_the_second_hermes_with_the_profiles_model(run):
    first, second = run["the first message"], run["the second one knows the first"]
    assert first["said"] == ["heard 1"] and second["said"] == ["heard 2"]               # the conversation goes on
    asked = first["asked"][-1]
    assert asked["key"] == "sk-of-the-member-profile" and "Speak like a pirate." in asked["system"]
    assert asked["tools"] == [] and asked["users"][-1].endswith("one")


def test_nothing_of_the_plugins_mark_reaches_the_model_or_discord(run):
    for step in run.values():
        assert "dsp." not in json.dumps([step.get("said"), [call["users"] for call in step.get("asked", ())]])


def test_no_agent_ever_begins_in_the_gateway(run):
    assert {name: step["here"] for name, step in run.items() if step.get("here", 0)} == {}
    assert all(call["key"] == "sk-of-the-member-profile" for step in run.values() for call in step.get("asked", ()))
    assert {place for step in run.values() for place in step.get("routed", ())} == {"members-front"}


def test_each_message_is_its_senders(run):
    users = [call["users"][-1] for call in run["two members in one conversation with the same text"]["asked"]]
    assert [text.split("]")[1].strip() for text in users] == ["same", "same"] and users[0] != users[1]
    kept = run["a dropped message between two"]
    assert [call["users"][-1].split("]")[1].strip() for call in kept["asked"]] == ["before", "after"]
    assert "url" not in json.dumps([call["users"] for call in kept["asked"]])
    systems = [call["system"] for call in run["the author of each is named"]["asked"]]
    assert ["asked by Ann" in s for s in systems] == [True, False] and ["asked by Ben" in s for s in systems] == [False, True]


def test_messages_that_come_in_while_a_turn_runs_are_answered_too(run):
    step = run["while a turn runs"]
    said = "\n".join(call["users"][-1] for call in step["asked"])
    assert "SLOW" in said and "meanwhile" in said and step["said"] and LATER not in "".join(step["said"])


@pytest.mark.parametrize("what", ["no relay", *(f"loaded, {n}" for n in ("no config.yaml", "no .env", "neither", "a wrong key")),
                                  "not loaded", *(f"not loaded, {n}" for n in ("no config.yaml", "no .env", "a wrong key"))])
def test_whatever_is_missing_the_member_is_told_to_try_later(run, what):
    step = run[what]
    assert step["asked"] == [] and step["here"] == 0
    assert len(step["said"]) == 1 and step["said"][0].startswith(LATER)


@pytest.mark.parametrize("what", ["not loaded, neither", "a turn in the background", "a side question",
                                  "not loaded, in the background"])
def test_where_nothing_of_the_plugin_is_left_there_is_nothing_to_run_a_turn_with(run, what):
    step = run[what]
    assert step["asked"] == [] and step["here"] == 0


def test_the_relay_opens_again_and_the_front_is_what_was_written(run):
    assert run["the relay is back"]["said"][0].startswith("heard")
    assert run["the front"]["problems"] == []                      # Hermes itself wrote nothing into it


def test_the_second_hermes_is_what_status_says(run):
    state = run["status"]["state"]["members"]
    assert state["state"] == "up" and state["answered"] >= 1
    assert any("members: up since" in line for line in run["status"]["lines"])
