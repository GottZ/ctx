"""A member's message on its whole way: Hermes' own gateway and Discord adapter, the plugin's front, relay and broker, a
second Hermes as a process of its own, and back (``gateway.py`` beside this file runs it once; every test reads what came of
it). Whatever is missing or changed on the way, the gateway asks no model."""

from __future__ import annotations

import base64
import json
import os
import re
import shutil
import socket
import subprocess
import sys
import tempfile
from pathlib import Path

import pytest
from fakes import stacks

HERE = Path(__file__).resolve().parent
PICTURE = base64.b64decode("iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mNk+M9QDwADhgGAWjR9awAAAABJRU5ErkJggg==")
LATER = "This server's members are answered in their own profile, and this message did not reach it."


def _python(source: Path, folder: Path, *what: str) -> subprocess.CompletedProcess:
    env = {name: os.environ[name] for name in ("PATH", "LANG", "PYTHONPATH", "TMPDIR") if name in os.environ}
    return stacks.run([sys.executable, str(HERE / "gateway.py"), str(folder), *what], 900, {
        **env, "HERMES_SRC": str(source), "PYTHONDONTWRITEBYTECODE": "1"}, folder / "root")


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
    print(ran.stdout[-2000:], ran.stderr[-3000 if not ran.returncode else -60_000:], log.read_text(encoding="utf-8")[-6000:] if log.exists() else "")
    assert ran.returncode == 0 and "status" in steps, "the gateway did not get to the end of its messages"
    yield steps
    shutil.rmtree(folder, ignore_errors=True)


def test_a_members_turn_runs_in_the_second_hermes_with_the_profiles_model(run):
    first, second = run["the first message"], run["the second one knows the first"]
    assert first["said"] == ["heard 1"] and second["said"] == ["heard 2"]               # the conversation goes on
    asked = first["asked"][-1]
    assert asked["key"] == "sk-of-the-member-profile" and "Speak like a pirate." in asked["system"]
    assert asked["tools"] == ["policy_channel_history"] and asked["users"][-1].endswith("one")
    assert "Tools available: policy_channel_history:" in asked["system"]


def test_nothing_of_the_plugins_mark_reaches_the_model_or_discord(run):
    for step in run.values():
        assert "dsp." not in json.dumps([step.get("said"), [call["users"] for call in step.get("asked", ())]])


def test_no_model_is_ever_asked_by_the_gateway(run):
    """With a login of the operator's there for the taking, and with the plugin's copy in the front not loaded."""
    assert {name: step["here"] for name, step in run.items() if step.get("here") and "not loaded" not in name} == {}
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


def test_each_message_that_comes_in_while_a_turn_runs_reaches_the_model_and_gets_one_answer(run):
    step = run["while a turn runs"]
    assert [call["users"][-1].split("]")[1].strip() for call in step["asked"]] == [
        "SLOW 4", "meanwhile one", "meanwhile two", "meanwhile three", "meanwhile four"]
    assert [message for message, _ in step["answers"]] == step["messages"] and len(step["messages"]) == 5
    assert all(text.startswith("heard") for _, text in step["answers"])


@pytest.mark.parametrize("what", ["Ann's and Ben's pictures in one", "Ben's and Ann's pictures in one"])
def test_what_hermes_joined_of_two_members_is_nobodys(run, what):
    step = run[what]
    assert len(step["messages"]) == len(step["asked"]) == 1 and step["said"][0].startswith("heard")
    text = step["asked"][0]["users"][-1]
    assert "mine" in text and "mine too" in text and "asked by" not in step["asked"][0]["system"]


@pytest.mark.parametrize("what", ["no relay", *(f"loaded, {n}" for n in ("no config.yaml", "no .env", "neither", "a wrong key")),
                                  "not loaded", *(f"not loaded, {n}" for n in ("no config.yaml", "no .env", "a wrong key"))])
def test_whatever_is_missing_the_member_is_told_to_try_later(run, what):
    step = run[what]
    assert step["asked"] == [] and step["here"] == []
    assert len(step["said"]) == 1 and step["said"][0].startswith(LATER)


@pytest.mark.parametrize("more", ["", ", in the background", ", a picture"])
def test_the_connection_loads_the_plugin_into_the_front_before_a_message_comes(run, more):
    """Without it, and with both files gone, Hermes would run the turn in the gateway: with a login of the operator's, and
    with the tools it gives a profile that has no configuration."""
    step = run["nothing but the connection loaded it, neither" + more]
    assert step["asked"] == [] and step["here"] == []
    assert len(step["said"]) == 1 and step["said"][0].startswith("This server's members are answered in their own profile")


@pytest.mark.parametrize("what", ["a turn in the background", "the same by its long name", "a side question"])
def test_a_command_that_asks_a_model_is_not_available(run, what):
    step = run[what]
    assert step["asked"] == [] and step["here"] == [] and "not available here" in step["said"][0]


@pytest.mark.parametrize("what", ["in the background", "a side question", "a picture"])
def test_without_the_plugin_a_front_has_no_model_to_ask(run, what):
    assert run[f"not loaded, {what}"]["asked"] == []


@pytest.mark.parametrize("what, pictures", [("a picture", 1), ("two pictures", 2), ("a text file", 0), ("a document", 0),
                                            ("a picture that is gone", 0)])
def test_the_model_sees_what_is_attached_or_is_told_that_it_is_there(run, what, pictures):
    asked = run[what]["asked"]
    assert len(asked) == 1 and run[what]["said"][0].startswith("heard") and run[what]["here"] == []
    last = asked[0]["users"][-1]
    assert "what is this" in last and [last.count(base64.b64encode(data).decode()) for data in (
        PICTURE + b"another", PICTURE[:-1])] == [int(pictures == 2), pictures]
    assert ("what the notes say" in last) is (what == "a text file")
    assert ("cannot be read here: plan.pdf (application/pdf).]" in last) is (what == "a document")
    assert ("not there any more" in last) is (what == "a picture that is gone")


def test_the_model_reads_the_channels_history_with_the_tool(run):
    first, second = run["the history"]["asked"]
    assert first["tools"] == second["tools"] == ["policy_channel_history"]
    found = json.loads(second["results"][-1])
    assert found["count"] == 2 and "> line 2" in found["content"] and "> line 3" in found["content"]
    assert "line 1" not in found["content"] and run["the history"]["said"][0].startswith("heard")


@pytest.mark.parametrize("why, says", [("nothing written down", "it was not prepared"), ("of another channel", "is not the channel"),
                                       ("and Ben may not read it", "not everybody here may read it")])
def test_where_there_is_none_the_tool_says_so(run, why, says):
    step = run[f"the history, and {why}" if why.startswith("nothing") else f"the history, {why}"]
    found = json.loads(step["asked"][-1]["results"][-1])
    assert says in json.dumps(found) and "content" not in found and step["said"][0].startswith("heard")


def test_no_history_stays_behind(run):
    assert [name for name, step in run.items() if step.get("left")] == []


def test_a_front_whose_plugins_are_loaded_anew_without_its_files_has_both_again(run):
    """Hermes unloads the copy that is there before it reads which plugins the profile has. Without that copy, the turn would
    run in the gateway, with a login of the operator's and tools for the host."""
    step = run["its plugins loaded anew, neither"]
    assert step["here"] == [] and step["said"][0].startswith("heard") and len(step["asked"]) == 1
    assert run["after that"]["same"] == {"config.yaml": True, ".env": True}


def test_hermes_own_limits_are_what_the_plugin_says_they_are(source):
    from dsp.second import attachments

    def number(file, name):
        text = (source / file).read_text(encoding="utf-8")
        return int(re.search(rf"^{name} = ([\d_]+)", text, re.MULTILINE)[1])
    assert number("gateway/platforms/api_server.py", "MAX_REQUEST_BYTES") == attachments.REQUEST_BYTES
    assert number("gateway/session_api_media.py", "_IMAGE_LIMIT") == attachments.PICTURES


def test_the_relay_opens_again_and_the_front_is_what_was_written(run):
    assert run["the relay is back"]["said"][0].startswith("heard")
    assert run["written again, and loaded with it"]["said"][0].startswith("heard")
    assert run["the front"]["problems"] == []                      # Hermes itself wrote nothing into it


def test_the_second_hermes_is_what_status_says(run):
    state = run["status"]["state"]["members"]
    assert state["state"] == "up" and state["folder"].endswith("/members/members/run")
    assert any("members: up since" in line for line in run["status"]["lines"])
